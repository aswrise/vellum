package app

import (
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/wangshi/scratchpad/internal/store"
)

func (a *scratchApp) openHistoryModal() {
	a.mu.Lock()
	active := a.activeNote
	a.switcherOpen = false
	a.confirmDelete = ""
	a.renamingTitle = false
	a.toolbarOpen = false
	a.toolbarPop = popupNone
	a.mu.Unlock()

	a.closeSlash()
	a.dismissSelectionMenu()
	a.flushNow("snapshot")

	snaps, err := a.store.ListNoteSnapshots(active, 100)
	if err != nil {
		snaps = nil
	}
	preview := ""
	if len(snaps) > 0 {
		if content, err := a.store.ReadNoteSnapshot(active, snaps[0].Hash); err == nil {
			preview = content
		}
	}

	a.mu.Lock()
	a.historyOpen = true
	a.historyItems = snaps
	a.historyIdx = 0
	a.historyPreview = preview
	a.historyCopied = false
	a.mu.Unlock()
	if a.win != nil {
		a.win.Invalidate()
	}
}

func (a *scratchApp) closeHistoryModal() {
	a.mu.Lock()
	a.historyOpen = false
	a.historyItems = nil
	a.historyIdx = 0
	a.historyPreview = ""
	a.historyCopied = false
	a.mu.Unlock()
	a.focusEditor = true
	if a.win != nil {
		a.win.Invalidate()
	}
}

func (a *scratchApp) selectHistoryIdx(idx int) {
	a.mu.Lock()
	if idx < 0 || idx >= len(a.historyItems) {
		a.mu.Unlock()
		return
	}
	active := a.activeNote
	snap := a.historyItems[idx]
	a.historyIdx = idx
	a.historyCopied = false
	a.mu.Unlock()

	preview, err := a.store.ReadNoteSnapshot(active, snap.Hash)
	if err != nil {
		preview = "(无法读取该快照: " + err.Error() + ")"
	}
	a.mu.Lock()
	if a.historyOpen && a.historyIdx == idx {
		a.historyPreview = preview
	}
	a.mu.Unlock()
	if a.win != nil {
		a.win.Invalidate()
	}
}

func (a *scratchApp) restoreSelectedSnapshot() {
	a.mu.Lock()
	if !a.historyOpen || a.historyIdx < 0 || a.historyIdx >= len(a.historyItems) {
		a.mu.Unlock()
		return
	}
	active := a.activeNote
	snap := a.historyItems[a.historyIdx]
	a.mu.Unlock()

	a.ioMu.Lock()
	content, err := a.store.RollbackNote(active, snap.Hash)
	a.ioMu.Unlock()
	if err != nil {
		return
	}

	a.mu.Lock()
	a.gen++
	a.lastHash = store.HashContent(content)
	a.dirty = false
	a.mu.Unlock()

	a.doc.SetText(a.parseMarkdownWithAssets(content))
	a.lastVersion = a.doc.Version()
	a.slashLastDocVer = a.lastVersion
	a.closeHistoryModal()
}

func formatSnapshotTime(t time.Time, now time.Time) string {
	diff := now.Sub(t)
	if diff < time.Minute {
		return "刚刚"
	}
	if diff < time.Hour {
		return fmt.Sprintf("%d 分钟前", int(diff.Minutes()))
	}
	y1, m1, d1 := now.Date()
	y2, m2, d2 := t.Date()
	if y1 == y2 && m1 == m2 && d1 == d2 {
		return "今天 " + t.Format("15:04")
	}
	yesterday := now.AddDate(0, 0, -1)
	yy, ym, yd := yesterday.Date()
	if yy == y2 && ym == m2 && yd == d2 {
		return "昨天 " + t.Format("15:04")
	}
	if y1 == y2 {
		return t.Format("01-02 15:04")
	}
	return t.Format("2006-01-02")
}

func (a *scratchApp) renderHistoryOverlay(c *ui.Context, pal palette) {
	a.mu.Lock()
	open := a.historyOpen
	active := a.activeNote
	items := a.historyItems
	idx := a.historyIdx
	preview := a.historyPreview
	copied := a.historyCopied
	a.mu.Unlock()

	if !open {
		return
	}

	c.OnWindowShortcut(0, ui.KeyEscape, func() {
		a.closeHistoryModal()
	})
	c.OnWindowShortcut(0, ui.KeyUp, func() {
		if idx > 0 {
			a.selectHistoryIdx(idx - 1)
		}
	})
	c.OnWindowShortcut(0, ui.KeyDown, func() {
		if idx+1 < len(items) {
			a.selectHistoryIdx(idx + 1)
		}
	})

	dark := c.Theme().Dark
	winW, winH := c.Size()
	modalW := winW - 24
	if modalW > 540 {
		modalW = 540
	}
	if modalW < 300 {
		modalW = winW - 12
	}
	modalH := winH - 52
	if modalH > 440 {
		modalH = 440
	}
	if modalH < 240 {
		modalH = winH - 24
	}
	leftPos := (winW - modalW) / 2
	topPos := (winH - modalH) / 2

	scrim := ui.RGBA(0, 0, 0, 0.24)
	cardBg := ui.RGB(255, 255, 255)
	paneBg := ui.RGB(248, 248, 250)
	shadowCol := ui.RGBA(0, 0, 0, 0.22)
	if dark {
		scrim = ui.RGBA(0, 0, 0, 0.50)
		cardBg = ui.RGB(32, 32, 36)
		paneBg = ui.RGB(26, 26, 30)
		shadowCol = ui.RGBA(0, 0, 0, 0.55)
	}

	// Backdrop
	ui.Box(c).
		Absolute().
		Left(0).Top(0).Width(winW).Height(winH).
		Background(scrim).
		OnClick(func() {
			a.closeHistoryModal()
		})

	now := time.Now()
	leftPaneW := float32(156)
	if modalW < 360 {
		leftPaneW = 128
	}

	ui.Column(c).
		Key("history-modal").
		Absolute().
		Left(leftPos).
		Top(topPos).
		Width(modalW).
		Height(modalH).
		Radius(14).
		Background(cardBg).
		Border(1, pal.outerBorder).
		Shadow(0, 14, 36, 0, shadowCol).
		Transition(popoverTransition()).
		Children(func() {
			// Header
			ui.Row(c).
				FillWidth().
				Height(42).
				Padding(0, 14).
				Gap(8).
				AlignItems(ui.Center).
				Children(func() {
					ui.Text(c, "历史快照 · "+active).
						FontSize(13.5).
						FontWeight(600).
						TextColor(pal.textPrimary)
					ui.Text(c, fmt.Sprintf("%d 个版本", len(items))).
						FontSize(11.5).
						TextColor(pal.textMuted)
					ui.Spacer(c)
					closeBtn := ui.Row(c).
						Width(24).Height(24).Radius(6).
						AlignItems(ui.Center).Justify(ui.Center).
						OnClick(func() {
							a.closeHistoryModal()
						})
					applyTactile(closeBtn, ui.RGBA(0, 0, 0, 0), pal.pillHoverBg).
						Children(func() {
							ui.Text(c, "×").FontSize(16).TextColor(pal.textMuted)
						})
				})

			ui.Box(c).FillWidth().Height(1).Background(pal.outerBorder)

			// Body: Left timeline + Right preview
			bodyH := modalH - 42 - 48 - 2
			if bodyH < 120 {
				bodyH = 120
			}

			if len(items) == 0 {
				ui.Column(c).
					FillWidth().
					Height(bodyH).
					AlignItems(ui.Center).
					Justify(ui.Center).
					Children(func() {
						ui.Text(c, "暂无历史快照").FontSize(13).TextColor(pal.textMuted)
					})
			} else {
				ui.Row(c).
					FillWidth().
					Height(bodyH).
					Children(func() {
						// Left: timeline list
						ui.Scroll(c).
							Width(leftPaneW).
							Height(bodyH).
							Background(paneBg).
							Padding(6).
							Gap(2).
							Children(func() {
								for i, sn := range items {
									rowIdx := i
									selected := rowIdx == idx
									isGuard := strings.HasPrefix(sn.Message, "guard:")
									rowBg := ui.RGBA(0, 0, 0, 0)
									if selected {
										rowBg = pal.pillActiveBg
									}
									row := ui.Column(c).
										FillWidth().
										Padding(6, 8).
										Gap(2).
										Radius(8).
										OnClick(func() {
											a.selectHistoryIdx(rowIdx)
										})
									applyTactile(row, rowBg, pal.pillHoverBg).
										Children(func() {
											ui.Row(c).FillWidth().Gap(4).AlignItems(ui.Center).Children(func() {
												tCol := pal.textPrimary
												if selected {
													tCol = pal.accent
												}
												ui.Text(c, formatSnapshotTime(sn.Timestamp, now)).
													FontSize(12).
													FontWeight(550).
													TextColor(tCol)
												ui.Spacer(c)
												if isGuard {
													ui.Text(c, "保护").
														FontSize(10).
														FontWeight(600).
														TextColor(pal.accent)
												}
											})
											ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
												if sn.Added > 0 {
													addCol := ui.Hex("#3B8754")
													if dark {
														addCol = ui.Hex("#5BC27F")
													}
													ui.Text(c, fmt.Sprintf("+%d", sn.Added)).
														FontSize(11).
														TextColor(addCol)
												}
												if sn.Deleted > 0 {
													ui.Text(c, fmt.Sprintf("-%d", sn.Deleted)).
														FontSize(11).
														FontWeight(600).
														TextColor(pal.accent)
												}
												if sn.Added == 0 && sn.Deleted == 0 {
													ui.Text(c, sn.ShortHash).
														FontSize(10.5).
														TextColor(pal.textMuted)
												}
											})
										})
								}
							})

						ui.Box(c).Width(1).Height(bodyH).Background(pal.outerBorder)

						// Right: read-only preview
						ui.Scroll(c).
							Width(modalW - leftPaneW - 1).
							Height(bodyH).
							Padding(12, 14).
							Children(func() {
								display := preview
								if strings.TrimSpace(display) == "" {
									display = "（空白内容）"
								}
								ui.Text(c, display).
									FontSize(13).
									LineHeight(1.55).
									TextColor(pal.textPrimary)
							})
					})
			}

			ui.Box(c).FillWidth().Height(1).Background(pal.outerBorder)

			// Footer actions
			ui.Row(c).
				FillWidth().
				Height(48).
				Padding(0, 14).
				Gap(8).
				AlignItems(ui.Center).
				Children(func() {
					if idx >= 0 && idx < len(items) {
						sn := items[idx]
						ui.Text(c, sn.Timestamp.Format("2006-01-02 15:04:05")+" · "+sn.ShortHash).
							FontSize(11).
							TextColor(pal.textMuted)
					}
					ui.Spacer(c)
					if len(items) > 0 {
						copyLabel := "复制内容"
						if copied {
							copyLabel = "已复制 ✓"
						}
						copyBtn := ui.Row(c).
							Height(28).Padding(0, 10).Radius(7).
							Border(1, pal.outerBorder).
							AlignItems(ui.Center).Justify(ui.Center).
							OnClick(func() {
								c.Services().WriteClipboard(preview)
								a.mu.Lock()
								a.historyCopied = true
								a.mu.Unlock()
								if a.win != nil {
									a.win.Invalidate()
								}
							})
						applyTactile(copyBtn, ui.RGBA(0, 0, 0, 0), pal.pillHoverBg).
							Children(func() {
								ui.Text(c, copyLabel).FontSize(12).TextColor(pal.textPrimary)
							})

						restoreBtn := ui.Row(c).
							Height(28).Padding(0, 12).Radius(7).
							AlignItems(ui.Center).Justify(ui.Center).
							OnClick(func() {
								a.restoreSelectedSnapshot()
							})
						applyTactile(restoreBtn, pal.accent, pal.accent).
							Children(func() {
								ui.Text(c, "恢复到此版本").
									FontSize(12).
									FontWeight(600).
									TextColor(ui.RGB(255, 255, 255))
							})
					}
				})
		})
}
