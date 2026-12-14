package app

import (
	"bytes"
	"fmt"
	"image/color"
	"image/png"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/richtext"
	"github.com/fsnotify/fsnotify"

	"github.com/wangshi/scratchpad/internal/store"
)

var (
	iconPinFilled = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16" fill="currentColor"><path d="M9.828 1.586a1 1 0 0 1 1.414 0l3.172 3.172a1 1 0 0 1-.232 1.61l-2.36 1.049-.582 2.91a1 1 0 0 1-1.688.511L7.414 8.702 3.707 12.41a.75.75 0 0 1-1.06-1.06l3.707-3.708-2.136-2.136a1 1 0 0 1 .511-1.688l2.91-.582 1.049-2.36a1 1 0 0 1 1.14-.29Z"/></svg>`))
	iconPinOff    = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.4" stroke-linecap="round" stroke-linejoin="round"><path d="M9.8 2.2 13.8 6.2 11.4 7.3 10.6 10.6 5.4 5.4 8.7 4.6 9.8 2.2Z"/><path d="M8 8 3 13"/></svg>`))
	iconPlus      = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round"><path d="M8 3.5v9M3.5 8h9"/></svg>`))
	iconClose     = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round"><path d="M4.5 4.5l7 7M11.5 4.5l-7 7"/></svg>`))
)

type scratchApp struct {
	store *store.Store
	win   *mygo.Window
	tray  *mygo.Tray

	mu          sync.Mutex
	ioMu        sync.Mutex
	notes       []string
	metas       []store.NoteMeta
	activeNote  string
	gen         uint64
	fontSize    float32
	pinned      bool
	quitting    bool
	dirty       bool
	lastVersion uint64
	lastHash    [32]byte

	doc            *richtext.Document
	cachedVer      uint64
	cachedStyles   []richtext.ParagraphStyle
	cachedTotal    int
	cachedDone     int
	cachedChars    int
	focusEditor      bool
	slashActive      bool
	slashStart       int
	slashIdx         int
	slashScrollToSel bool
	slashLastDocVer  uint64
	switcherOpen     bool
	switcherQuery  string
	switcherIdx    int
	confirmDelete  string
	renamingTitle  bool
	renameDraft    string
	renameHadFocus bool
	toolbarOpen      bool
	toolbarPop       toolbarPopup
	linkInput        string
	selMenuOpen      bool
	selMenuDismissed bool
	selMenuView      selMenuView
	selLastAnchor    int
	selLastCaret     int
	selChangedAt     time.Time
	selTimer         *time.Timer
	selLinkInput     string
	recentSwatch     recentSwatch
	historyOpen      bool
	historyItems     []store.Snapshot
	historyIdx       int
	historyPreview   string
	historyCopied    bool
	saveTimer        *time.Timer
	gitTimer       *time.Timer
	watcher        *fsnotify.Watcher
	stopWatch      chan struct{}
}

func Run(s *store.Store) error {
	prefs := s.LoadPrefs()
	a := &scratchApp{
		store:      s,
		activeNote: store.DefaultNote,
		fontSize:   prefs.FontSize,
		pinned:     true,
		stopWatch:  make(chan struct{}),
	}

	notes, err := s.ListNotes()
	if err != nil {
		return err
	}
	a.notes = notes
	if metas, err := s.ListNoteMetas(); err == nil {
		a.metas = metas
	}

	initial, err := s.Read(a.activeNote)
	if err != nil {
		return err
	}
	a.lastHash = store.HashContent(initial)
	a.doc = richtext.NewDocument(a.parseMarkdownWithAssets(initial))
	a.lastVersion = a.doc.Version()
	a.slashLastDocVer = a.lastVersion

	if !mygo.App.RequestSingleInstanceLock() {
		return nil
	}

	mygo.App.OnSecondInstance(func(args []string, workingDir string) {
		a.showAndFocus()
	})
	mygo.App.OnActivate(func(hasVisibleWindows bool) {
		a.showAndFocus()
	})
	mygo.App.OnBeforeQuit(func(e *mygo.QuitEvent) {
		a.mu.Lock()
		a.quitting = true
		a.mu.Unlock()
	})
	mygo.App.OnWindowAllClosed(func() {
		// Keep resident so Alt+N, Tray icon, or Spotlight re-summons instantly.
	})

	mygo.App.WhenReady(func() {
		a.win = mygo.NewWindow(mygo.WindowOptions{
			Title:           "Vellum",
			Width:           480,
			Height:          560,
			MinWidth:        320,
			MinHeight:       240,
			Frameless:       true,
			Transparent:     true,
			AlwaysOnTop:     true,
			DisableMaximize: true,
			Vibrancy:        mygo.VibrancyGlass,
			CornerRadius:    20,
			StateKey:        "scratchpad-main",
			Content:         ui.View(a.render),
		})
		a.win.SetVisibleOnAllWorkspaces(true)

		a.win.OnBlur(func() {
			a.flushNow("autosave")
		})
		a.win.OnClose(func(e *mygo.CloseEvent) {
			a.mu.Lock()
			quitting := a.quitting
			a.mu.Unlock()
			if !quitting {
				// macOS menu bar Cmd+W triggers native window close before OnWindowShortcut.
				// Prevent destruction and hide instead so Tray / Alt+N / Spotlight can reopen it.
				e.PreventDefault()
				a.hideWindow()
				return
			}
			_ = a.flushNow("quit")
		})

		_ = mygo.GlobalShortcut.Register("Alt+N", func() {
			a.toggleVisibility()
		})

		a.setupMenu()
		a.setupTray()
		a.startWatcher()
	})

	err = mygo.App.Run()
	a.cleanup()
	return err
}

type palette struct {
	surface      ui.Color
	outerBorder  ui.Color
	hairline     ui.Color
	textPrimary  ui.Color
	textMuted    ui.Color
	textSubtle   ui.Color
	pillActiveBg ui.Color
	pillHoverBg  ui.Color
	accent       ui.Color
	accentBg     ui.Color
	richTheme    *richtext.Theme
}

func raycastPalette(dark bool) palette {
	headings := [6]richtext.HeadingStyle{
		{Size: 1.50, Weight: 700, Top: 0.45, Bottom: 0.30, LineHeight: 1.30},
		{Size: 1.28, Weight: 650, Top: 0.50, Bottom: 0.25, LineHeight: 1.35},
		{Size: 1.12, Weight: 600, Top: 0.42, Bottom: 0.20, LineHeight: 1.40},
		{Size: 1.02, Weight: 600, Top: 0.35, Bottom: 0.15, LineHeight: 1.45},
		{Size: 0.96, Weight: 600, Top: 0.30, Bottom: 0.12, LineHeight: 1.50},
		{Size: 0.92, Weight: 600, Top: 0.28, Bottom: 0.10, LineHeight: 1.50},
	}

	if dark {
		accent := ui.Hex("#FF6363")
		textPrimary := ui.RGBA(255, 255, 255, 0.94)
		textMuted := ui.RGBA(235, 235, 245, 0.56)
		return palette{
			// Balanced frost veil over Liquid Glass: keeps subtle adaptive tinting without background distraction.
			surface:      ui.RGBA(28, 28, 32, 0.58),
			outerBorder:  ui.RGBA(255, 255, 255, 0.14),
			hairline:     ui.RGBA(255, 255, 255, 0.08),
			textPrimary:  textPrimary,
			textMuted:    textMuted,
			textSubtle:   ui.RGBA(235, 235, 245, 0.42),
			pillActiveBg: ui.RGBA(255, 255, 255, 0.12),
			pillHoverBg:  ui.RGBA(255, 255, 255, 0.07),
			accent:       accent,
			accentBg:     ui.RGBA(255, 99, 99, 0.18),
			richTheme: &richtext.Theme{
				Text:                textPrimary,
				Muted:               textMuted,
				Link:                accent,
				Caret:               accent,
				Selection:           ui.RGBA(255, 99, 99, 0.24),
				CodeFont:            "SF Mono, Menlo, monospace",
				CodeSize:            0.88,
				Code:                ui.RGBA(255, 166, 158, 0.95),
				CodeBackground:      ui.RGBA(255, 255, 255, 0.09),
				CodeBlockBackground: ui.RGBA(0, 0, 0, 0.22),
				CodeBlockRadius:     0.45,
				CodeBlockPadding:    [2]float32{0.85, 0.60},
				Headings:            headings,
				ParagraphSpacing:    0.55,
				Indent:              1.75,
				Marker:              accent,
				Checkbox:            accent,
				Checkmark:           ui.RGB(255, 255, 255),
				QuoteBar:            ui.RGBA(255, 255, 255, 0.22),
				QuoteText:           textMuted,
				QuoteBarWidth:       2.5,
			},
		}
	}

	accent := ui.Hex("#FF4F47")
	textPrimary := ui.RGBA(0, 0, 0, 0.92)
	textMuted := ui.RGBA(0, 0, 0, 0.48)
	return palette{
		// Balanced frost veil over Liquid Glass: keeps subtle adaptive color transition while staying clean to read.
		surface:      ui.RGBA(255, 255, 255, 0.56),
		outerBorder:  ui.RGBA(255, 255, 255, 0.55),
		hairline:     ui.RGBA(0, 0, 0, 0.07),
		textPrimary:  textPrimary,
		textMuted:    textMuted,
		textSubtle:   ui.RGBA(0, 0, 0, 0.38),
		pillActiveBg: ui.RGBA(0, 0, 0, 0.08),
		pillHoverBg:  ui.RGBA(0, 0, 0, 0.045),
		accent:       accent,
		accentBg:     ui.RGBA(255, 79, 71, 0.14),
		richTheme: &richtext.Theme{
			Text:                textPrimary,
			Muted:               textMuted,
			Link:                accent,
			Caret:               accent,
			Selection:           ui.RGBA(255, 79, 71, 0.18),
			CodeFont:            "SF Mono, Menlo, monospace",
			CodeSize:            0.88,
			Code:                ui.Hex("#C7363B"),
			CodeBackground:      ui.RGBA(0, 0, 0, 0.06),
			CodeBlockBackground: ui.RGBA(0, 0, 0, 0.05),
			CodeBlockRadius:     0.45,
			CodeBlockPadding:    [2]float32{0.85, 0.60},
			Headings:            headings,
			ParagraphSpacing:    0.55,
			Indent:              1.75,
			Marker:              accent,
			Checkbox:            accent,
			Checkmark:           ui.RGB(255, 255, 255),
			QuoteBar:            ui.RGBA(0, 0, 0, 0.18),
			QuoteText:           textMuted,
			QuoteBarWidth:       2.5,
		},
	}
}

func (a *scratchApp) render(c *ui.Context) {
	if c.Vibrancy() {
		c.Root().Background(ui.Transparent)
	}
	a.handleShortcuts(c)
	a.checkDocEdited()

	pal := raycastPalette(c.Theme().Dark)

	a.mu.Lock()
	active := a.activeNote
	pinned := a.pinned
	switcherOpen := a.switcherOpen
	renamingTitle := a.renamingTitle
	bodyFontSize := a.fontSize
	a.mu.Unlock()
	if bodyFontSize == 0 {
		bodyFontSize = store.DefaultFontSize
	}

	txt := a.doc.Text()
	ver := a.doc.Version()
	if ver != a.cachedVer || a.cachedStyles == nil {
		styles := make([]richtext.ParagraphStyle, 0, txt.ParagraphCount())
		total, done := 0, 0
		for _, para := range txt.Paragraphs() {
			styles = append(styles, para.Style)
			if para.Style.List == richtext.Tasks {
				total++
				if para.Style.Checked {
					done++
				}
			}
		}
		a.cachedVer = ver
		a.cachedStyles = styles
		a.cachedTotal = total
		a.cachedDone = done
		a.cachedChars = utf8.RuneCountInString(strings.TrimSpace(txt.PlainText()))
	}
	paraStyles := a.cachedStyles
	totalTasks, doneTasks, charCount := a.cachedTotal, a.cachedDone, a.cachedChars
	var slash slashMatch
	if !switcherOpen {
		slash = a.detectSlash()
	}

	capsuleBg := ui.RGBA(255, 255, 255, 0.12)
	capsuleShadow := ui.RGBA(0, 0, 0, 0.18)
	mutedDot := ui.RGBA(255, 255, 255, 0.18)
	if !c.Theme().Dark {
		capsuleBg = ui.RGBA(255, 255, 255, 0.58)
		capsuleShadow = ui.RGBA(0, 0, 0, 0.10)
		mutedDot = ui.RGBA(0, 0, 0, 0.16)
	}
	closeDot := ui.Hex("#FF5F57")
	if !c.WindowActive() {
		closeDot = mutedDot
	}

	ui.Column(c).
		Fill().
		Background(pal.surface).
		Radius(20).
		Children(func() {
			// 1:1 Raycast Notes header: traffic-light dots left, title center, frosted capsule right
			ui.Row(c).
				FillWidth().
				Height(46).
				Padding(0, 16).
				AlignItems(ui.Center).
				DragWindow().
				Children(func() {
					// Left: Raycast-style macOS window dots (same width as right capsule so title is dead-center)
					ui.Row(c).
						Width(96).
						Gap(8).
						AlignItems(ui.Center).
						Children(func() {
							ui.Box(c).
								Width(12).
								Height(12).
								Radius(6).
								Background(closeDot).
								OnClick(func() {
									a.hideWindow()
								})
							ui.Box(c).
								Width(12).
								Height(12).
								Radius(6).
								Background(mutedDot)
							ui.Box(c).
								Width(12).
								Height(12).
								Radius(6).
								Background(mutedDot)
						})

					ui.Spacer(c)

					// Center: active note title (click to rename inline; blur or Enter commits, Esc cancels)
					if renamingTitle {
						c.OnWindowShortcut(0, ui.KeyEscape, func() {
							a.cancelRenameTitle()
						})
						ui.Row(c).
							Width(168).
							Height(26).
							Padding(0, 8).
							Radius(7).
							Background(pal.pillActiveBg).
							Border(1, pal.outerBorder).
							AlignItems(ui.Center).
							Children(func() {
								inp := ui.TextInputBase(c, &a.renameDraft).
									FillWidth().
									AutoFocus().
									FontSize(13).
									TextColor(pal.textPrimary).
									OnSubmit(func() {
										a.commitRenameTitle()
									})
								if inp.Focused() {
									a.renameHadFocus = true
								} else if a.renameHadFocus || inp.FocusLeft() {
									a.commitRenameTitle()
								}
							})
					} else {
						titleBtn := ui.Row(c).
							Padding(4, 10).
							Radius(7).
							AlignItems(ui.Center).
							OnClick(func() {
								a.startRenameTitle()
							})
						applyTactile(titleBtn, ui.RGBA(0, 0, 0, 0), pal.pillHoverBg).
							Cursor(ui.CursorText).
							Children(func() {
								ui.Text(c, active).
									FontSize(13.5).
									FontWeight(550).
									TextColor(pal.textMuted)
							})
					}

					ui.Spacer(c)

					// Right: Raycast frosted pill capsule [Pin | Notes List | New Note]
					ui.Row(c).
						Padding(4, 6).
						Gap(2).
						Radius(16).
						Background(capsuleBg).
						Border(1, pal.outerBorder).
						Shadow(0, 2, 10, 0, capsuleShadow).
						AlignItems(ui.Center).
						Children(func() {
							pinBtn := ui.Row(c).
								Width(26).
								Height(24).
								Radius(12).
								AlignItems(ui.Center).
								Justify(ui.Center).
								OnClick(func() {
									a.togglePin()
								})
							pinBase := ui.RGBA(0, 0, 0, 0)
							if pinned {
								pinBase = pal.accentBg
							}
							applyTactile(pinBtn, pinBase, pal.pillHoverBg).Children(func() {
								if pinned {
									ui.Icon(c, iconPinFilled).FontSize(12.5).TextColor(pal.accent)
								} else {
									ui.Icon(c, iconPinOff).FontSize(12.5).TextColor(pal.textMuted)
								}
							})

							listBtn := ui.Row(c).
								Width(26).
								Height(24).
								Radius(12).
								AlignItems(ui.Center).
								Justify(ui.Center).
								OnClick(func() {
									a.toggleSwitcher()
								})
							listBase := ui.RGBA(0, 0, 0, 0)
							if switcherOpen {
								listBase = pal.pillActiveBg
							}
							applyTactile(listBtn, listBase, pal.pillHoverBg).Children(func() {
								ui.Icon(c, iconNotes).FontSize(13).TextColor(pal.textPrimary)
							})

							newBtn := ui.Row(c).
								Width(26).
								Height(24).
								Radius(12).
								AlignItems(ui.Center).
								Justify(ui.Center).
								OnClick(func() {
									a.createQuickNote()
								})
							applyTactile(newBtn, ui.RGBA(0, 0, 0, 0), pal.pillHoverBg).Children(func() {
								ui.Icon(c, iconPlus).FontSize(13).TextColor(pal.textPrimary)
							})
						})
				})

			// Freeform Markdown WYSIWYG canvas inside full-width Scroll so scrollbar stays at window right edge
			var edRect ui.Rect
			const bodyLineHeight = float32(1.44)
			_, winH := c.Size()
			minEdH := winH - 116
			if minEdH < 120 {
				minEdH = 120
			}
			edH := minEdH
			if ch, ok := a.doc.ContentHeight(); ok && ch+24 > edH {
				edH = ch + 24
			}
			ui.Scroll(c).
				FillWidth().
				Grow(1).
				Children(func() {
					ui.Column(c).
						FillWidth().
						Padding(12, 24, 12, 24).
						Cursor(ui.CursorText).
						Children(func() {
							edEl := richtext.EditorBase(c, a.doc, richtext.EditorOptions{
								Font: ui.Font{
									// Empty Family invokes macOS NSFont.systemFont directly (exact same optical sizing & tracking as Raycast Notes).
									Family:     "",
									Size:       bodyFontSize,
									Weight:     400,
									LineHeight: bodyLineHeight,
									Thicken:    false,
								},
								Theme:       pal.richTheme,
								Placeholder: "Write a note… (type / for commands)",
								NoScrollbar: true,
								HideMarker: func(p int, st richtext.ParagraphStyle) bool {
									return st.List == richtext.Tasks || st.List == richtext.Bullets || st.List == richtext.Numbers
								},
								Space: func(p int) float32 {
									if p <= 0 || p >= len(paraStyles) {
										return 0
									}
									if paraStyles[p].List != richtext.NoList {
										return 7
									}
									return 6
								},
								OnKey: func(key ui.Key, mods ui.Modifiers) bool {
									if key == ui.KeyV && mods == primaryMod() {
										return a.handlePaste(c)
									}
									return a.handleEditorKey(key, mods)
								},
								OnCommand: func(name string) bool {
									if name == "paste" {
										return a.handlePaste(c)
									}
									return false
								},
							}).FillWidth().Height(edH).Cursor(ui.CursorText).DrawOver(func(p *ui.Painter, r ui.Rect) {
								paintRaycastMarkers(p, r, a.doc, txt, pal, bodyFontSize, bodyLineHeight)
							})
							if a.focusEditor {
								a.focusEditor = false
								edEl.Focus()
							}
							edRect = edEl.Bounds()
						})
				})

			// Clicking empty space below the last line moves the caret to the end of the note.
			if !switcherOpen && !slash.Active && edRect.H > 0 {
				var lastBottom float32
				for _, pb := range a.doc.VisibleParagraphs() {
					if b := pb.Top + pb.Height; b > lastBottom {
						lastBottom = b
					}
				}
				padTop := lastBottom + 8
				if padTop < edRect.H {
					ui.Box(c).
						Absolute().
						Left(edRect.X).
						Top(edRect.Y + padTop).
						Width(edRect.W).
						Height(edRect.H - padTop).
						Cursor(ui.CursorText).
						OnClick(func() {
							end := a.doc.Text().Len()
							a.doc.SetSelection(end, end)
							a.focusEditor = true
							if a.win != nil {
								a.win.Invalidate()
							}
						})
				}
			}

			a.renderFooter(c, pal, capsuleBg, capsuleShadow, charCount, doneTasks, totalTasks)
			a.renderSlashOverlay(c, pal, slash, edRect)
			if !switcherOpen && !a.historyOpen && !slash.Active && !renamingTitle {
				a.renderSelectionMenuOverlay(c, pal, edRect)
			}
		})

	a.renderToolbarPopupOverlay(c, pal)
	a.renderSwitcherOverlay(c, pal)
	a.renderHistoryOverlay(c, pal)
}

func paintRaycastMarkers(p *ui.Painter, r ui.Rect, doc *richtext.Document, txt richtext.Text, pal palette, fontSize, lineHeight float32) {
	indent := fontSize * pal.richTheme.Indent
	scale := fontSize / store.DefaultFontSize
	box := float32(14.5) * scale
	radius := float32(5.5) * scale
	bulletSize := float32(5.0) * scale
	firstLineH := fontSize * lineHeight

	// Compute 1-based ordered-list numbers per indent level for tabular-figure rendering.
	var numByPara map[int]int
	var counts []int
	paraIdx := 0
	for _, para := range txt.Paragraphs() {
		if para.Style.List == richtext.Numbers {
			lvl := para.Style.Indent
			for len(counts) <= lvl {
				counts = append(counts, 0)
			}
			counts = counts[:lvl+1]
			counts[lvl]++
			if numByPara == nil {
				numByPara = make(map[int]int)
			}
			numByPara[paraIdx] = counts[lvl]
		} else {
			counts = counts[:0]
		}
		paraIdx++
	}

	numFont := ui.Font{
		Family:     "",
		Size:       fontSize,
		Weight:     400,
		Features:   "tnum",
		LineHeight: lineHeight,
	}

	for _, pb := range doc.VisibleParagraphs() {
		st := txt.ParagraphStyleAt(pb.Start)
		if st.List != richtext.Tasks && st.List != richtext.Bullets && st.List != richtext.Numbers {
			continue
		}
		level := st.Indent + 1
		x := r.X + indent*float32(level)
		if st.List == richtext.Numbers {
			if pb.Top+firstLineH < 0 || pb.Top > r.H {
				continue
			}
			n := numByPara[pb.Index]
			if n <= 0 {
				n = 1
			}
			layout := ui.ShapeText(fmt.Sprintf("%d.", n), numFont, 0)
			mw, _ := layout.Size()
			mx := x - mw - indent*0.28
			p.TextLayout(layout, mx, r.Y+pb.Top, pal.accent)
			continue
		}
		if st.List == richtext.Bullets {
			dx := x - indent*0.56 - bulletSize/2
			dy := r.Y + pb.Top + (firstLineH-bulletSize)/2
			if dy+bulletSize < r.Y || dy > r.Y+r.H {
				continue
			}
			p.Fill(ui.Rect{X: dx, Y: dy, W: bulletSize, H: bulletSize}, pal.accent, bulletSize/2)
			continue
		}
		bx := x - indent + (indent-box)/2 - indent*0.08
		by := r.Y + pb.Top + (firstLineH-box)/2
		if by+box < r.Y || by > r.Y+r.H {
			continue
		}
		if st.Checked {
			p.Fill(ui.Rect{X: bx, Y: by, W: box, H: box}, pal.accent, radius)
			var path ui.Path
			path.MoveTo(bx+box*0.26, by+box*0.52).
				LineTo(bx+box*0.44, by+box*0.70).
				LineTo(bx+box*0.76, by+box*0.32)
			p.StrokePath(&path, 1.7, ui.RGB(255, 255, 255))
		} else {
			p.Stroke(ui.Rect{X: bx, Y: by, W: box, H: box}, pal.accent, radius, 1.6)
		}
	}
}

func countDocTasks(t richtext.Text) (total, done int) {
	for _, para := range t.Paragraphs() {
		if para.Style.List == richtext.Tasks {
			total++
			if para.Style.Checked {
				done++
			}
		}
	}
	return total, done
}

func primaryMod() ui.Modifiers {
	if runtime.GOOS == "darwin" {
		return ui.Super
	}
	return ui.Ctrl
}

func modShortcut(key string) string {
	if runtime.GOOS == "darwin" {
		return "⌘" + key
	}
	return "Ctrl+" + key
}

func (a *scratchApp) handleEditorKey(key ui.Key, mods ui.Modifiers) bool {
	if mods == 0 {
		if m := a.detectSlash(); m.Active {
			switch key {
			case ui.KeyDown:
				a.slashIdx = (a.slashIdx + 1) % len(m.Items)
				a.slashScrollToSel = true
				if a.win != nil {
					a.win.Invalidate()
				}
				return true
			case ui.KeyUp:
				a.slashIdx = (a.slashIdx - 1 + len(m.Items)) % len(m.Items)
				a.slashScrollToSel = true
				if a.win != nil {
					a.win.Invalidate()
				}
				return true
			case ui.KeyEnter, ui.KeyTab:
				a.executeSlash(m, a.slashIdx)
				return true
			case ui.KeyEscape:
				a.closeSlash()
				if a.win != nil {
					a.win.Invalidate()
				}
				return true
			}
		}
	}

	// Pressing Escape dismisses the floating selection menu without losing text.
	if key == ui.KeyEscape && mods == 0 && a.selMenuOpen {
		a.dismissSelectionMenu()
		return true
	}

	// Cmd+Enter (macOS) / Ctrl+Enter (Windows/Linux): check/uncheck current task.
	if key == ui.KeyEnter && mods == primaryMod() {
		a.toggleCurrentParagraphTask()
		return true
	}

	// Pressing Backspace at the start of a heading line resets it back to body text.
	if key == ui.KeyBackspace && mods == 0 {
		anchor, caret := a.doc.Selection()
		if anchor == caret {
			txt := a.doc.Text()
			start, _ := txt.ParagraphRange(caret)
			if caret == start && txt.ParagraphStyleAt(caret).Heading > 0 {
				a.doc.SetHeading(0)
				a.checkDocEdited()
				return true
			}
		}
	}
	return false
}

func (a *scratchApp) handleShortcuts(c *ui.Context) {
	a.mu.Lock()
	switcherOpen := a.switcherOpen
	a.mu.Unlock()
	mod := primaryMod()

	c.OnWindowShortcut(mod, ui.KeyP, func() {
		a.togglePin()
	})
	c.OnWindowShortcut(mod, ui.KeyW, func() {
		a.hideWindow()
	})
	c.OnWindowShortcut(mod, ui.KeyK, func() {
		a.toggleSwitcher()
	})
	c.OnWindowShortcut(mod, ui.KeyO, func() {
		a.toggleSwitcher()
	})
	c.OnWindowShortcut(mod, ui.KeyEqual, func() {
		a.adjustFontSize(1)
	})
	c.OnWindowShortcut(mod, ui.KeyMinus, func() {
		a.adjustFontSize(-1)
	})
	c.OnWindowShortcut(mod|ui.Shift, ui.Key0, func() {
		a.setFontSize(store.DefaultFontSize)
	})
	c.OnWindowShortcut(mod|ui.Shift, ui.KeyH, func() {
		if a.historyOpen {
			a.closeHistoryModal()
		} else {
			a.openHistoryModal()
		}
	})
	if switcherOpen || a.historyOpen {
		return
	}
	c.OnWindowShortcut(mod, ui.KeyN, func() {
		a.createQuickNote()
	})
	c.OnWindowShortcut(mod, ui.Key0, func() {
		a.resetParagraphToBody()
		a.checkDocEdited()
	})
	c.OnWindowShortcut(mod, ui.Key1, func() {
		a.toggleHeading(1)
	})
	c.OnWindowShortcut(mod, ui.Key2, func() {
		a.toggleHeading(2)
	})
	c.OnWindowShortcut(mod, ui.Key3, func() {
		a.toggleHeading(3)
	})
}

func (a *scratchApp) toggleHeading(level int) {
	_, caret := a.doc.Selection()
	if a.doc.Text().ParagraphStyleAt(caret).Heading == level {
		a.doc.SetHeading(0)
	} else {
		a.doc.SetHeading(level)
	}
	a.checkDocEdited()
}

func (a *scratchApp) handlePaste(c *ui.Context) bool {
	if a.pasteImageFromClipboard() {
		return true
	}
	if c == nil {
		return false
	}
	anchor, caret := a.doc.Selection()
	from := anchor
	if caret < from {
		from = caret
	}
	dstStyle := a.doc.Text().ParagraphStyleAt(from)
	if dstStyle.List == richtext.NoList && dstStyle.Heading == 0 && !dstStyle.Quote {
		return false
	}
	text := c.Services().ReadClipboard()
	if text == "" {
		return false
	}
	a.pasteTextPreservingStyle(text)
	return true
}

func (a *scratchApp) pasteTextPreservingStyle(raw string) {
	text := strings.ReplaceAll(raw, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	anchor, caret := a.doc.Selection()
	from, to := anchor, caret
	if from > to {
		from, to = to, from
	}
	dstStyle := a.doc.Text().ParagraphStyleAt(from)
	typing := a.doc.TypingAttributes()
	endPos := from + utf8.RuneCountInString(text)
	a.doc.Edit(func(e *richtext.Edit) {
		e.ReplaceString(from, to, text, typing)
		e.FormatParagraphs(from, endPos, func(p *richtext.ParagraphStyle) {
			p.List = dstStyle.List
			p.Indent = dstStyle.Indent
			p.Heading = dstStyle.Heading
			p.Quote = dstStyle.Quote
			p.QuoteDepth = dstStyle.QuoteDepth
		})
		e.Select(endPos, endPos)
	})
	a.checkDocEdited()
	if a.win != nil {
		a.win.Invalidate()
	}
}

func (a *scratchApp) showAndFocus() {
	if a.win == nil {
		return
	}
	mygo.App.Show()
	a.win.Show()
	a.win.Focus()
}

func (a *scratchApp) toggleVisibility() {
	if a.win == nil {
		return
	}
	if a.win.IsVisible() {
		a.hideWindow()
	} else {
		a.showAndFocus()
	}
}

func (a *scratchApp) setupMenu() {
	if runtime.GOOS != "darwin" {
		return
	}
	// Replace MyGo's default View menu (which hijacks Cmd+=, Cmd+-, Cmd+0 for web zoom)
	// with Scratchpad's own native macOS menu bar bindings.
	menu := mygo.NewMenu([]*mygo.MenuItem{
		{
			Label: "Vellum",
			Submenu: []*mygo.MenuItem{
				{Role: mygo.RoleHide},
				{Role: mygo.RoleHideOthers},
				{Role: mygo.RoleUnhide},
				mygo.Separator(),
				{Role: mygo.RoleQuit},
			},
		},
		{
			Label: "Edit",
			Submenu: []*mygo.MenuItem{
				{Role: mygo.RoleUndo},
				{Role: mygo.RoleRedo},
				mygo.Separator(),
				{Role: mygo.RoleCut},
				{Role: mygo.RoleCopy},
				{Role: mygo.RolePaste},
				{Role: mygo.RoleSelectAll},
			},
		},
		{
			Label: "View",
			Submenu: []*mygo.MenuItem{
				{
					Label:       "放大字号",
					Accelerator: "CmdOrCtrl+=",
					Click: func(*mygo.MenuItem, *mygo.Window) {
						a.adjustFontSize(1)
					},
				},
				{
					Label:       "缩小字号",
					Accelerator: "CmdOrCtrl+-",
					Click: func(*mygo.MenuItem, *mygo.Window) {
						a.adjustFontSize(-1)
					},
				},
				{
					Label:       "恢复默认字号",
					Accelerator: "CmdOrCtrl+Shift+0",
					Click: func(*mygo.MenuItem, *mygo.Window) {
						a.setFontSize(store.DefaultFontSize)
					},
				},
				mygo.Separator(),
				{
					Label:       "切换置顶",
					Accelerator: "CmdOrCtrl+P",
					Click: func(*mygo.MenuItem, *mygo.Window) {
						a.togglePin()
					},
				},
			},
		},
		{
			Label: "Note",
			Submenu: []*mygo.MenuItem{
				{
					Label:       "新建笔记",
					Accelerator: "CmdOrCtrl+N",
					Click: func(*mygo.MenuItem, *mygo.Window) {
						a.createQuickNote()
					},
				},
				{
					Label:       "切换笔记",
					Accelerator: "CmdOrCtrl+K",
					Click: func(*mygo.MenuItem, *mygo.Window) {
						a.toggleSwitcher()
					},
				},
				{
					Label:       "历史快照…",
					Accelerator: "CmdOrCtrl+Shift+H",
					Click: func(*mygo.MenuItem, *mygo.Window) {
						a.showAndFocus()
						a.openHistoryModal()
					},
				},
				mygo.Separator(),
				{
					Label:       "隐藏窗口",
					Accelerator: "CmdOrCtrl+W",
					Click: func(*mygo.MenuItem, *mygo.Window) {
						a.hideWindow()
					},
				},
			},
		},
	})
	mygo.App.SetMenu(menu)
}

func (a *scratchApp) setupTray() {
	var buf bytes.Buffer
	if img := iconNotes.Image(32, 32, color.Black); img != nil {
		_ = png.Encode(&buf, img)
	}
	tray, err := mygo.NewTray(mygo.TrayOptions{
		ID:             "scratchpad",
		Icon:           buf.Bytes(),
		IconIsTemplate: true,
		ToolTip:        "Vellum",
	})
	if err != nil {
		return
	}
	menu := mygo.NewMenu([]*mygo.MenuItem{
		{
			Label: "显示 / 隐藏 Vellum",
			Click: func(*mygo.MenuItem, *mygo.Window) {
				a.toggleVisibility()
			},
		},
		{
			Label: "新建笔记",
			Click: func(*mygo.MenuItem, *mygo.Window) {
				a.showAndFocus()
				a.createQuickNote()
			},
		},
		{
			Label: "历史快照…",
			Click: func(*mygo.MenuItem, *mygo.Window) {
				a.showAndFocus()
				a.openHistoryModal()
			},
		},
		mygo.Separator(),
		{
			Label: "退出 Vellum",
			Click: func(*mygo.MenuItem, *mygo.Window) {
				a.mu.Lock()
				a.quitting = true
				a.mu.Unlock()
				_ = a.flushNow("quit")
				mygo.App.Quit()
			},
		},
	})
	tray.SetMenu(menu)
	tray.OnClick(func() {
		a.toggleVisibility()
	})
	tray.OnRightClick(func() {
		tray.PopUpMenu()
	})
	a.tray = tray
}

func (a *scratchApp) hideWindow() {
	a.flushNow("autosave")
	if a.win != nil {
		a.win.Hide()
	}
}

func (a *scratchApp) startRenameTitle() {
	a.mu.Lock()
	a.renamingTitle = true
	a.renameDraft = a.activeNote
	a.renameHadFocus = false
	a.toolbarPop = popupNone
	a.mu.Unlock()
	if a.win != nil {
		a.win.Invalidate()
	}
}

func (a *scratchApp) cancelRenameTitle() {
	a.mu.Lock()
	a.renamingTitle = false
	a.renameDraft = ""
	a.renameHadFocus = false
	a.mu.Unlock()
	a.focusEditor = true
	if a.win != nil {
		a.win.Invalidate()
	}
}

func (a *scratchApp) commitRenameTitle() {
	a.mu.Lock()
	if !a.renamingTitle {
		a.mu.Unlock()
		return
	}
	oldName := a.activeNote
	draft := strings.TrimSpace(a.renameDraft)
	a.renamingTitle = false
	a.renameDraft = ""
	a.renameHadFocus = false
	a.mu.Unlock()

	if draft == "" || store.SanitizeName(draft) == oldName {
		a.focusEditor = true
		if a.win != nil {
			a.win.Invalidate()
		}
		return
	}

	if err := a.flushNow("autosave"); err != nil {
		return
	}
	a.ioMu.Lock()
	renamed, err := a.store.RenameNote(oldName, draft)
	a.ioMu.Unlock()
	if err != nil {
		a.focusEditor = true
		if a.win != nil {
			a.win.Invalidate()
		}
		return
	}

	a.mu.Lock()
	a.activeNote = renamed
	a.gen++
	a.mu.Unlock()
	a.refreshMetas()
	if notes, err := a.store.ListNotes(); err == nil {
		a.mu.Lock()
		a.notes = notes
		a.mu.Unlock()
	}
	a.focusEditor = true
	if a.win != nil {
		a.win.Invalidate()
	}
}

func (a *scratchApp) adjustFontSize(delta float32) {
	a.mu.Lock()
	cur := a.fontSize
	if cur == 0 {
		cur = store.DefaultFontSize
	}
	a.mu.Unlock()
	a.setFontSize(cur + delta)
}

func (a *scratchApp) setFontSize(size float32) {
	clamped := store.ClampFontSize(size)
	a.mu.Lock()
	if a.fontSize == clamped {
		a.mu.Unlock()
		return
	}
	a.fontSize = clamped
	a.mu.Unlock()
	go func() {
		_ = a.store.SavePrefs(store.Prefs{FontSize: clamped})
	}()
	if a.win != nil {
		a.win.Invalidate()
	}
}

func (a *scratchApp) togglePin() {
	a.mu.Lock()
	a.pinned = !a.pinned
	pinned := a.pinned
	a.mu.Unlock()
	if a.win != nil {
		a.win.SetAlwaysOnTop(pinned)
		a.win.Invalidate()
	}
}

func (a *scratchApp) toggleCurrentParagraphTask() {
	_, caret := a.doc.Selection()
	txt := a.doc.Text()
	st := txt.ParagraphStyleAt(caret)
	if st.List == richtext.Tasks {
		a.doc.ToggleChecked(caret)
	} else {
		a.doc.ToggleList(richtext.Tasks)
	}
	a.checkDocEdited()
}

func (a *scratchApp) switchNote(name string) {
	if !a.store.Exists(name) {
		return
	}
	a.mu.Lock()
	if a.activeNote == name {
		a.mu.Unlock()
		return
	}
	a.mu.Unlock()

	if err := a.flushNow("autosave"); err != nil {
		return
	}

	content, err := a.store.Read(name)
	if err != nil {
		return
	}
	a.mu.Lock()
	a.activeNote = name
	a.gen++
	a.lastHash = store.HashContent(content)
	a.mu.Unlock()

	a.doc.SetText(a.parseMarkdownWithAssets(content))
	a.mu.Lock()
	a.lastVersion = a.doc.Version()
	a.slashLastDocVer = a.lastVersion
	a.slashActive = false
	a.dirty = false
	a.mu.Unlock()

	if a.win != nil {
		a.win.Invalidate()
	}
}

func (a *scratchApp) deleteNote(name string) {
	a.mu.Lock()
	wasActive := a.activeNote == name
	a.mu.Unlock()

	if wasActive {
		if err := a.flushNow("autosave"); err != nil {
			return
		}
		a.mu.Lock()
		a.gen++
		a.mu.Unlock()
	}

	a.ioMu.Lock()
	err := a.store.DeleteNote(name)
	a.ioMu.Unlock()
	if err != nil {
		return
	}

	a.refreshMetas()
	if notes, err := a.store.ListNotes(); err == nil {
		a.mu.Lock()
		a.notes = notes
		a.mu.Unlock()
	}
	if wasActive {
		next := store.DefaultNote
		a.mu.Lock()
		if len(a.metas) > 0 {
			next = a.metas[0].Name
		}
		a.mu.Unlock()
		a.switchNote(next)
	} else if a.win != nil {
		a.win.Invalidate()
	}
}

func (a *scratchApp) createQuickNote() {
	name := time.Now().Format("01-02")
	a.mu.Lock()
	existing := make(map[string]bool, len(a.notes))
	for _, n := range a.notes {
		existing[n] = true
	}
	a.mu.Unlock()

	candidate := name
	for i := 2; existing[candidate]; i++ {
		candidate = fmt.Sprintf("%s-%d", name, i)
	}
	created, err := a.store.CreateNote(candidate)
	if err != nil {
		return
	}
	if notes, err := a.store.ListNotes(); err == nil {
		a.mu.Lock()
		a.notes = notes
		a.mu.Unlock()
	}
	a.switchNote(created)
}

func (a *scratchApp) checkDocEdited() {
	ver := a.doc.Version()
	a.mu.Lock()
	if ver == a.lastVersion {
		a.mu.Unlock()
		return
	}
	a.lastVersion = ver
	a.dirty = true
	scheduledNote := a.activeNote
	scheduledGen := a.gen
	if a.saveTimer != nil {
		a.saveTimer.Stop()
	}
	a.saveTimer = time.AfterFunc(250*time.Millisecond, func() {
		a.saveActive(scheduledNote, scheduledGen)
	})
	a.mu.Unlock()
}

func (a *scratchApp) saveActive(scheduledNote string, scheduledGen uint64) {
	a.ioMu.Lock()
	defer a.ioMu.Unlock()

	a.mu.Lock()
	if a.activeNote != scheduledNote || a.gen != scheduledGen || !a.dirty {
		a.mu.Unlock()
		return
	}
	note := a.activeNote
	savedVer := a.doc.Version()
	content := serializeNoteMarkdown(a.doc.Text())
	hash := store.HashContent(content)
	a.mu.Unlock()

	if _, err := a.store.WriteWithGuard(note, content); err != nil {
		return
	}

	a.mu.Lock()
	if a.activeNote == note && a.gen == scheduledGen {
		a.lastHash = hash
		if a.doc.Version() == savedVer {
			a.dirty = false
		}
	}
	if a.gitTimer != nil {
		a.gitTimer.Stop()
	}
	a.gitTimer = time.AfterFunc(5*time.Second, func() {
		_ = a.store.GitCommit("autosave: " + note)
	})
	a.mu.Unlock()
}

func (a *scratchApp) flushNow(reason string) error {
	a.ioMu.Lock()
	defer a.ioMu.Unlock()

	a.mu.Lock()
	if a.saveTimer != nil {
		a.saveTimer.Stop()
		a.saveTimer = nil
	}
	if a.gitTimer != nil {
		a.gitTimer.Stop()
		a.gitTimer = nil
	}
	dirty := a.dirty
	note := a.activeNote
	gen := a.gen
	savedVer := a.doc.Version()
	var content string
	if dirty {
		content = serializeNoteMarkdown(a.doc.Text())
	}
	a.mu.Unlock()

	if dirty {
		if _, err := a.store.WriteWithGuard(note, content); err != nil {
			return err
		}
		a.mu.Lock()
		if a.activeNote == note && a.gen == gen {
			a.lastHash = store.HashContent(content)
			if a.doc.Version() == savedVer {
				a.dirty = false
			}
		}
		a.mu.Unlock()
	}
	_ = a.store.GitCommit(reason + ": " + note)
	return nil
}

func (a *scratchApp) startWatcher() {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return
	}
	if err := w.Add(a.store.Dir); err != nil {
		w.Close()
		return
	}
	a.watcher = w

	go func() {
		for {
			select {
			case <-a.stopWatch:
				return
			case ev, ok := <-w.Events:
				if !ok {
					return
				}
				base := filepath.Base(ev.Name)
				if strings.HasPrefix(base, ".") || !strings.HasSuffix(base, ".md") {
					continue
				}
				a.handleExternalChange(strings.TrimSuffix(base, ".md"))
			case _, ok := <-w.Errors:
				if !ok {
					return
				}
			}
		}
	}()
}

func (a *scratchApp) handleExternalChange(noteName string) {
	a.refreshMetas()
	if notes, err := a.store.ListNotes(); err == nil {
		a.mu.Lock()
		a.notes = notes
		a.mu.Unlock()
	}

	a.mu.Lock()
	active := a.activeNote
	gen := a.gen
	lastHash := a.lastHash
	dirty := a.dirty
	docVer := a.doc.Version()
	a.mu.Unlock()

	if noteName != active {
		if a.win != nil {
			a.win.Invalidate()
		}
		return
	}

	// Never clobber unsaved local edits with an asynchronous external fsnotify event.
	if dirty {
		return
	}

	// If active note was deleted or renamed externally while clean, switch to an existing note.
	if !a.store.Exists(active) {
		a.mu.Lock()
		var fallback string
		if len(a.metas) > 0 {
			fallback = a.metas[0].Name
		}
		a.mu.Unlock()
		if fallback != "" && a.win != nil {
			a.win.Update(func() {
				a.mu.Lock()
				stillSame := a.activeNote == active && a.gen == gen && !a.dirty
				a.mu.Unlock()
				if stillSame {
					a.switchNote(fallback)
				}
			})
		}
		return
	}

	content, err := a.store.Read(active)
	if err != nil {
		return
	}
	newHash := store.HashContent(content)
	if newHash == lastHash {
		return
	}

	if a.win != nil {
		a.win.Update(func() {
			a.mu.Lock()
			stillValid := a.activeNote == active && a.gen == gen && !a.dirty && a.doc.Version() == docVer
			a.mu.Unlock()
			if !stillValid {
				return
			}
			a.doc.SetText(a.parseMarkdownWithAssets(content))
			a.mu.Lock()
			a.lastHash = newHash
			a.lastVersion = a.doc.Version()
			a.slashLastDocVer = a.lastVersion
			a.slashActive = false
			a.dirty = false
			a.mu.Unlock()
		})
	}
}

func (a *scratchApp) cleanup() {
	close(a.stopWatch)
	if a.watcher != nil {
		_ = a.watcher.Close()
	}
	if a.tray != nil {
		a.tray.Destroy()
	}
	mygo.GlobalShortcut.UnregisterAll()
	a.flushNow("close")
}
