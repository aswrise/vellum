package app

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/richtext"

	"github.com/wangshi/scratchpad/internal/store"
)

func newTestApp(t *testing.T) *scratchApp {
	t.Helper()
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	a := &scratchApp{
		store:      s,
		activeNote: store.DefaultNote,
		pinned:     true,
		stopWatch:  make(chan struct{}),
	}
	a.notes, _ = s.ListNotes()
	a.metas, _ = s.ListNoteMetas()
	initial, err := s.Read(a.activeNote)
	if err != nil {
		t.Fatalf("store.Read: %v", err)
	}
	a.lastHash = store.HashContent(initial)
	a.doc = richtext.NewDocument(richtext.ParseMarkdown(initial))
	a.lastVersion = a.doc.Version()
	a.slashLastDocVer = a.lastVersion
	return a
}

func TestE2E_NoteLifecycle_DeletePreservesInbox(t *testing.T) {
	a := newTestApp(t)
	if err := a.store.Write(store.DefaultNote, "# Inbox\n\n重要内容不能丢\n"); err != nil {
		t.Fatalf("Write inbox: %v", err)
	}
	a.doc.SetText(richtext.ParseMarkdown("# Inbox\n\n重要内容不能丢\n"))
	a.lastHash = store.HashContent("# Inbox\n\n重要内容不能丢\n")

	a.createQuickNote()
	created := a.activeNote
	if created == store.DefaultNote {
		t.Fatalf("expected new note to be active, still on %q", created)
	}

	a.deleteNote(created)
	if a.activeNote != store.DefaultNote {
		t.Fatalf("expected fallback to inbox, got %q", a.activeNote)
	}
	if !strings.Contains(a.doc.Text().PlainText(), "重要内容不能丢") {
		t.Fatalf("inbox content lost after deleting sibling note: %q", a.doc.Text().PlainText())
	}

	// Switching to a deleted note must be a no-op
	a.switchNote(created)
	if a.activeNote != store.DefaultNote || !strings.Contains(a.doc.Text().PlainText(), "重要内容不能丢") {
		t.Fatalf("switchNote into deleted note corrupted state: active=%q text=%q", a.activeNote, a.doc.Text().PlainText())
	}

	// Simulate stale fsnotify event for the deleted note arriving after fallback to inbox
	a.handleExternalChange(created)
	if a.activeNote != store.DefaultNote || !strings.Contains(a.doc.Text().PlainText(), "重要内容不能丢") {
		t.Fatalf("stale watcher event for deleted note blanked inbox: active=%q text=%q", a.activeNote, a.doc.Text().PlainText())
	}
}

func TestE2E_CmdEnter_TogglesTaskCheck(t *testing.T) {
	a := newTestApp(t)
	md := "# Title\n\n普通段落\n\n- [ ] 任务一\n- [ ] 任务二\n"
	a.doc.SetText(richtext.ParseMarkdown(md))
	txt := a.doc.Text()

	total, done := countDocTasks(txt)
	if total != 2 || done != 0 {
		t.Fatalf("expected 2 tasks / 0 done, got %d/%d", total, done)
	}

	// Find paragraph for "任务二" using Paragraph.Start rune offsets
	var task2Start int
	found := false
	for start, para := range txt.Paragraphs() {
		var sb strings.Builder
		for _, r := range para.Runs {
			sb.WriteString(r.Text)
		}
		if strings.Contains(sb.String(), "任务二") {
			task2Start = start
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("could not find task2 paragraph in %q", txt.PlainText())
	}

	a.doc.SetSelection(task2Start+1, task2Start+1)
	if handled := a.handleEditorKey(ui.KeyEnter, primaryMod()); !handled {
		t.Fatalf("expected Cmd/Ctrl+Enter to be handled")
	}

	txt = a.doc.Text()
	total, done = countDocTasks(txt)
	if total != 2 || done != 1 {
		t.Fatalf("expected Cmd/Ctrl+Enter on task2 to check it (2/1), got %d/%d", total, done)
	}

	// Second Cmd/Ctrl+Enter unchecks it
	a.handleEditorKey(ui.KeyEnter, primaryMod())
	total, done = countDocTasks(a.doc.Text())
	if total != 2 || done != 0 {
		t.Fatalf("expected second Cmd+Enter to uncheck task2 (2/0), got %d/%d", total, done)
	}
}

func TestE2E_SlashCommand_AndHeadingReset(t *testing.T) {
	a := newTestApp(t)

	// Clicking onto an existing '/' line (without typing) must NOT open the slash menu.
	a.doc.SetText(richtext.NewText("/"))
	a.slashLastDocVer = a.doc.Version()
	a.doc.SetSelection(1, 1)
	if m := a.detectSlash(); m.Active {
		t.Fatalf("clicking onto existing '/' must not trigger slash menu, got %+v", m)
	}

	// Actively typing '/' opens the menu, then typing 'h3' filters to H3.
	a.doc.SetText(richtext.NewText(""))
	a.slashLastDocVer = a.doc.Version()
	a.doc.InsertText("/")
	if m := a.detectSlash(); !m.Active {
		t.Fatalf("typing '/' must activate slash menu")
	}
	a.doc.InsertText("h3")
	m := a.detectSlash()
	if !m.Active || len(m.Items) == 0 || m.Items[0].ID != "h3" {
		t.Fatalf("expected /h3 slash match, got %+v", m)
	}

	a.executeSlash(m, 0)
	txt := a.doc.Text()
	if txt.PlainText() != "" {
		t.Fatalf("expected /h3 trigger removed, got %q", txt.PlainText())
	}
	if st := txt.ParagraphStyleAt(0); st.Heading != 3 {
		t.Fatalf("expected heading level 3, got %+v", st)
	}

	// Type heading text, move to start, press Backspace -> resets heading to body (0)
	a.doc.InsertText("三级标题测试")
	a.doc.SetSelection(0, 0)
	if handled := a.handleEditorKey(ui.KeyBackspace, 0); !handled {
		t.Fatalf("expected Backspace at heading start to be handled")
	}
	if st := a.doc.Text().ParagraphStyleAt(0); st.Heading != 0 {
		t.Fatalf("expected heading reset to 0, got %+v", st)
	}
	if a.doc.Text().PlainText() != "三级标题测试" {
		t.Fatalf("heading text should be preserved, got %q", a.doc.Text().PlainText())
	}

	// Slash /date inserts today's date
	end := a.doc.Text().Len()
	a.doc.SetSelection(end, end)
	a.doc.InsertText(" ")
	a.slashLastDocVer = a.doc.Version()
	a.doc.InsertText("/")
	a.detectSlash()
	a.doc.InsertText("date")
	md := a.detectSlash()
	if !md.Active || md.Items[0].ID != "date" {
		t.Fatalf("expected /date match, got %+v", md)
	}
	a.executeSlash(md, 0)
	today := time.Now().Format("2006-01-02")
	if !strings.Contains(a.doc.Text().PlainText(), today) {
		t.Fatalf("expected %q in text, got %q", today, a.doc.Text().PlainText())
	}
}

func TestE2E_ToolbarLinkAndHeadlessRenderAllStates(t *testing.T) {
	a := newTestApp(t)
	a.doc.SetText(richtext.NewText("hello"))
	a.doc.SetSelection(5, 5)
	a.linkInput = "example.com"
	a.applyLinkInput()
	if !strings.Contains(a.doc.Text().Markdown(), "https://example.com") {
		t.Fatalf("expected link in markdown, got %q", a.doc.Text().Markdown())
	}

	// Render every major UI state headlessly to ensure zero layout/runtime panics
	states := []struct {
		name  string
		setup func()
	}{
		{"default", func() { a.switcherOpen = false; a.toolbarOpen = false; a.toolbarPop = popupNone }},
		{"slash_menu", func() {
			a.doc.SetText(richtext.NewText(""))
			a.slashLastDocVer = a.doc.Version()
			a.doc.InsertText("/")
		}},
		{"switcher_open", func() {
			a.switcherOpen = true
			a.switcherQuery = "in"
		}},
		{"toolbar_open", func() {
			a.switcherOpen = false
			a.toolbarOpen = true
			a.toolbarPop = popupHeading
		}},
		{"toolbar_link_popup", func() {
			a.toolbarOpen = true
			a.toolbarPop = popupLink
		}},
	}
	for _, tc := range states {
		tc.setup()
		img := ui.Render(a.render, 480, 560, 2)
		if img == nil || img.Bounds().Dx() == 0 {
			t.Fatalf("state %q failed headless render", tc.name)
		}
	}

	// normalizeLinkURL preserves fragments and relative paths
	if got := normalizeLinkURL("#section"); got != "#section" {
		t.Fatalf("expected #section preserved, got %q", got)
	}
	if got := normalizeLinkURL("../work.md"); got != "../work.md" {
		t.Fatalf("expected ../work.md preserved, got %q", got)
	}
	if got := normalizeLinkURL("example.com"); got != "https://example.com" {
		t.Fatalf("expected bare host normalized, got %q", got)
	}

	// Cmd/Ctrl+Enter while slash menu is active must toggle task, NOT execute slash command
	a.doc.SetText(richtext.NewText("/h3"))
	a.doc.SetSelection(3, 3)
	a.handleEditorKey(ui.KeyEnter, primaryMod())
	if st := a.doc.Text().ParagraphStyleAt(0); st.Heading != 0 || st.List != richtext.Tasks {
		t.Fatalf("Cmd+Enter with slash active should toggle task, got %+v", st)
	}
}

func TestE2E_InsertImageAtCaretAndReload(t *testing.T) {
	a := newTestApp(t)
	a.doc.SetText(richtext.NewText("before  after"))
	a.doc.SetSelection(7, 7)

	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 255, G: 80, B: 70, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}

	if ok := a.insertImageBytes(buf.Bytes(), "shot.png", ".png"); !ok {
		t.Fatalf("expected insertImageBytes to succeed")
	}
	md := a.doc.Text().Markdown()
	if !strings.Contains(md, "before ![shot.png](assets/") || !strings.Contains(md, ") after") {
		t.Fatalf("expected image inserted at caret between 'before ' and ' after', got %q", md)
	}

	// Reload via parseMarkdownWithAssets and verify decoded Image is restored
	reloaded := a.parseMarkdownWithAssets(md)
	foundImage := false
	for _, para := range reloaded.Paragraphs() {
		for _, run := range para.Runs {
			if run.Attributes.Attachment != nil && run.Attributes.Attachment.Image != nil {
				foundImage = true
			}
		}
	}
	if !foundImage {
		t.Fatalf("expected reloaded markdown to restore decoded attachment image")
	}
}

func TestE2E_TrailingBlankLinesSurviveReload(t *testing.T) {
	a := newTestApp(t)
	// Leading blank line, 3 middle blank lines between paragraphs, and 4 trailing blank lines at EOF.
	a.doc.SetText(richtext.NewText("\n第一段\n\n\n\n第二段\n\n\n\n"))
	md := serializeNoteMarkdown(a.doc.Text())
	reloaded := a.parseMarkdownWithAssets(md)
	if got, want := reloaded.ParagraphCount(), a.doc.Text().ParagraphCount(); got != want {
		t.Fatalf("blank lines lost across reload: got %d paragraphs, want %d\nmd=%q", got, want, md)
	}
	// Second round-trip must be byte-identical
	md2 := serializeNoteMarkdown(reloaded)
	if md2 != md {
		t.Fatalf("markdown round-trip not idempotent:\nfirst:  %q\nsecond: %q", md, md2)
	}
}

func TestE2E_HeadingToggle_PressAgainReturnsToBody(t *testing.T) {
	a := newTestApp(t)
	a.doc.SetText(richtext.NewText("标题切换测试"))
	a.doc.SetSelection(2, 2)

	// ⌘1 -> H1, press ⌘1 again -> back to body (0)
	a.toggleHeading(1)
	if got := a.doc.Text().ParagraphStyleAt(2).Heading; got != 1 {
		t.Fatalf("first toggleHeading(1): got %d, want 1", got)
	}
	a.toggleHeading(1)
	if got := a.doc.Text().ParagraphStyleAt(2).Heading; got != 0 {
		t.Fatalf("second toggleHeading(1) should reset to body: got %d, want 0", got)
	}

	// ⌘2 -> H2, then ⌘3 -> H3 directly, then ⌘3 again -> back to body (0)
	a.toggleHeading(2)
	if got := a.doc.Text().ParagraphStyleAt(2).Heading; got != 2 {
		t.Fatalf("toggleHeading(2): got %d, want 2", got)
	}
	a.toggleHeading(3)
	if got := a.doc.Text().ParagraphStyleAt(2).Heading; got != 3 {
		t.Fatalf("switch H2 -> H3: got %d, want 3", got)
	}
	a.toggleHeading(3)
	if got := a.doc.Text().ParagraphStyleAt(2).Heading; got != 0 {
		t.Fatalf("second toggleHeading(3) should reset to body: got %d, want 0", got)
	}
}

func TestE2E_SelectionColorHighlight_AndMarkdownRoundTrip(t *testing.T) {
	a := newTestApp(t)
	a.doc.SetText(richtext.NewText("普通文本 重点高亮 尾部"))
	// Select "重点高亮" (runes 5..9)
	a.doc.SetSelection(5, 9)

	redText := ui.Hex("#D44C47")
	yellowBg := ui.Hex("#FBF3DB")
	a.applySelectionTextColor(redText, "red")
	a.applySelectionBackground(yellowBg, "yellow")
	a.doc.ToggleBold()
	a.doc.ToggleUnderline()

	attrs := a.selectionAttributes()
	if !colorApproxEqual(attrs.Color, redText) {
		t.Fatalf("expected red text color, got %+v", attrs.Color)
	}
	if !colorApproxEqual(attrs.Background, yellowBg) {
		t.Fatalf("expected yellow background, got %+v", attrs.Background)
	}
	if !attrs.Bold() || !attrs.Underline {
		t.Fatalf("expected bold + underline preserved with color/bg, got %+v", attrs)
	}
	if a.recentSwatch.key != "yellow" || !a.recentSwatch.isBg {
		t.Fatalf("expected recent swatch to track yellow bg, got %+v", a.recentSwatch)
	}

	// Serialize to Markdown and reload losslessly
	md := serializeNoteMarkdown(a.doc.Text())
	if !strings.Contains(md, `<span style="color:#D44C47;background-color:#FBF3DB">`) {
		t.Fatalf("expected standard span style in markdown, got %q", md)
	}
	reloaded := a.parseMarkdownWithAssets(md)
	a.doc.SetText(reloaded)
	a.doc.SetSelection(5, 9)
	attrs2 := a.selectionAttributes()
	if !colorApproxEqual(attrs2.Color, redText) || !colorApproxEqual(attrs2.Background, yellowBg) || !attrs2.Bold() || !attrs2.Underline {
		t.Fatalf("color/bg/bold/underline lost after markdown round-trip: %+v (md=%q)", attrs2, md)
	}
	// Second round-trip must be byte-identical
	if md2 := serializeNoteMarkdown(reloaded); md2 != md {
		t.Fatalf("color markdown round-trip not idempotent:\nfirst:  %q\nsecond: %q", md, md2)
	}

	// Headless render across all 4 floating selection menu views (main, color, block, link)
	a.selMenuOpen = true
	a.selLastAnchor, a.selLastCaret = 5, 9
	for _, v := range []selMenuView{selViewMain, selViewColor, selViewBlock, selViewLink} {
		a.selMenuView = v
		img := ui.Render(a.render, 480, 560, 2)
		if img == nil || img.Bounds().Dx() == 0 {
			t.Fatalf("selection menu view %d failed headless render", v)
		}
	}

	// Clear formatting removes color, background, bold, underline
	a.clearSelectionFormatting()
	cleared := a.selectionAttributes()
	if cleared.Color.A != 0 || cleared.Background.A != 0 || cleared.Bold() || cleared.Underline {
		t.Fatalf("clearSelectionFormatting did not clear all inline styles: %+v", cleared)
	}
}

func TestE2E_PasteIntoBulletPreservesListStyle(t *testing.T) {
	a := newTestApp(t)
	// Empty bullet point paragraph
	a.doc.SetText(richtext.TextOf(richtext.Paragraph{
		Style: richtext.ParagraphStyle{List: richtext.Bullets},
	}))
	a.doc.SetSelection(0, 0)

	a.pasteTextPreservingStyle("粘贴到圆点后面的内容")
	txt := a.doc.Text()
	if txt.PlainText() != "粘贴到圆点后面的内容" {
		t.Fatalf("unexpected pasted text: %q", txt.PlainText())
	}
	if st := txt.ParagraphStyleAt(0); st.List != richtext.Bullets {
		t.Fatalf("bullet list style was lost on paste: got %+v", st)
	}

	// Multi-line paste inside a bullet list keeps bullet style on all pasted lines
	end := txt.Len()
	a.doc.SetSelection(end, end)
	a.pasteTextPreservingStyle("\n第二条圆点\n第三条圆点")
	txt2 := a.doc.Text()
	if txt2.ParagraphCount() != 3 {
		t.Fatalf("expected 3 bullet paragraphs, got %d", txt2.ParagraphCount())
	}
	for start := range txt2.Paragraphs() {
		if st := txt2.ParagraphStyleAt(start); st.List != richtext.Bullets {
			t.Fatalf("paragraph at %d lost bullet style: %+v", start, st)
		}
	}
}

func TestE2E_HistorySnapshotModal_AndRollback(t *testing.T) {
	a := newTestApp(t)
	v1 := "第一版完整重要内容\n\n" + strings.Repeat("保留这段重要笔记。\n", 10)
	if err := a.store.Write(store.DefaultNote, v1); err != nil {
		t.Fatalf("Write v1: %v", err)
	}
	_ = a.store.GitCommit("autosave: inbox")

	// Simulate accidental wipe saved to disk
	if _, err := a.store.WriteWithGuard(store.DefaultNote, "误删后残留\n"); err != nil {
		t.Fatalf("WriteWithGuard: %v", err)
	}
	_ = a.store.GitCommit("autosave: inbox")
	a.doc.SetText(a.parseMarkdownWithAssets("误删后残留\n"))

	a.openHistoryModal()
	if !a.historyOpen || len(a.historyItems) < 2 {
		t.Fatalf("expected history modal open with >= 2 snapshots, got open=%v items=%d", a.historyOpen, len(a.historyItems))
	}

	// Select the older v1 snapshot (index 1) and render headless to verify zero layout/paint errors
	a.selectHistoryIdx(1)
	if !strings.Contains(a.historyPreview, "第一版完整重要内容") {
		t.Fatalf("expected preview of v1 snapshot, got %q", a.historyPreview)
	}
	img := ui.Render(a.render, 480, 560, 2)
	if img == nil || img.Bounds().Dx() == 0 {
		t.Fatalf("history modal failed headless render")
	}

	// Restore selected snapshot and verify editor + disk recovered
	a.restoreSelectedSnapshot()
	if a.historyOpen || a.historyItems != nil || a.historyPreview != "" {
		t.Fatalf("history modal should close and release memory after restore")
	}
	if !strings.Contains(a.doc.Text().PlainText(), "第一版完整重要内容") {
		t.Fatalf("editor content not restored after rollback: %q", a.doc.Text().PlainText())
	}
}
