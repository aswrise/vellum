package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOpenCreatesInboxAndGitRepo(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if !s.Exists(DefaultNote) {
		t.Fatalf("expected default note %q to exist", DefaultNote)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		t.Fatalf("expected .git dir: %v", err)
	}
	logOut, err := s.GitLog(5)
	if err != nil || !strings.Contains(logOut, "init: create inbox") {
		t.Fatalf("expected initial git commit, got %q (err=%v)", logOut, err)
	}
}

func TestTasksRoundTripAndIdempotency(t *testing.T) {
	src := "# Work\n\n- [ ] 第一项\n- [ ] 第二项\n普通段落\n"
	tasks := ParseTasks(src)
	if len(tasks) != 2 || tasks[0].Text != "第一项" || tasks[0].Done {
		t.Fatalf("unexpected tasks: %+v", tasks)
	}

	updated, tk, err := SetTaskDone(src, 1, true)
	if err != nil || !tk.Done || tk.Raw != "- [x] ~~第一项~~" {
		t.Fatalf("SetTaskDone(true) failed: tk=%+v err=%v", tk, err)
	}
	// Marking done twice must not double-wrap ~~
	updated2, tk2, err := SetTaskDone(updated, 1, true)
	if err != nil || tk2.Raw != "- [x] ~~第一项~~" || updated2 != updated {
		t.Fatalf("SetTaskDone(true) not idempotent: %q", tk2.Raw)
	}
	// Unchecking restores clean text
	reopened, tk3, err := SetTaskDone(updated2, 1, false)
	if err != nil || tk3.Done || tk3.Raw != "- [ ] 第一项" {
		t.Fatalf("SetTaskDone(false) failed: %+v err=%v", tk3, err)
	}
	if reopened != src {
		t.Fatalf("expected exact round-trip:\ngot:  %q\nwant: %q", reopened, src)
	}

	// ClearDone removes only checked items
	done1, _, _ := SetTaskDone(src, 2, true)
	cleared, removed := ClearDone(done1)
	if removed != 1 || strings.Contains(cleared, "第二项") || !strings.Contains(cleared, "第一项") {
		t.Fatalf("ClearDone unexpected: removed=%d content=%q", removed, cleared)
	}

	// Out-of-range task returns error
	if _, _, err := SetTaskDone(src, 99, true); err == nil {
		t.Fatalf("expected error for out-of-range task")
	}

	// Tasks inside fenced code blocks must be ignored by ParseTasks, SetTaskDone, and ClearDone
	fenced := "```md\n- [x] example inside code block\n```\n- [ ] 真正任务\n"
	ft := ParseTasks(fenced)
	if len(ft) != 1 || ft[0].Text != "真正任务" {
		t.Fatalf("fenced code block leaked into ParseTasks: %+v", ft)
	}
	clearedFenced, removedFenced := ClearDone(fenced)
	if removedFenced != 0 || clearedFenced != fenced {
		t.Fatalf("ClearDone modified fenced code block: removed=%d content=%q", removedFenced, clearedFenced)
	}
}

func TestNoteMetasPinningAndDeleteGuard(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Cannot delete the last remaining note
	if err := s.DeleteNote(DefaultNote); err == nil {
		t.Fatalf("expected error when deleting the only note")
	}

	time.Sleep(15 * time.Millisecond)
	if _, err := s.CreateNote("alpha"); err != nil {
		t.Fatalf("CreateNote alpha: %v", err)
	}
	time.Sleep(15 * time.Millisecond)
	if _, err := s.CreateNote("beta"); err != nil {
		t.Fatalf("CreateNote beta: %v", err)
	}

	// Pin alpha -> should sort first even though beta is newer
	pinned, err := s.TogglePinNote("alpha")
	if err != nil || !pinned {
		t.Fatalf("TogglePinNote: pinned=%v err=%v", pinned, err)
	}
	metas, err := s.ListNoteMetas()
	if err != nil || len(metas) != 3 {
		t.Fatalf("ListNoteMetas: %+v err=%v", metas, err)
	}
	if metas[0].Name != "alpha" || !metas[0].Pinned {
		t.Fatalf("expected pinned alpha first, got %+v", metas)
	}

	// Delete beta -> succeeds and leaves git commit
	if err := s.DeleteNote("beta"); err != nil {
		t.Fatalf("DeleteNote beta: %v", err)
	}
	if s.Exists("beta") {
		t.Fatalf("expected beta to be deleted")
	}
	logOut, _ := s.GitLog(10)
	if !strings.Contains(logOut, "note: delete beta") {
		t.Fatalf("expected delete commit in git log: %s", logOut)
	}

	// Restore beta from Git history -> recovers exact content
	if err := s.RestoreNote("beta"); err != nil {
		t.Fatalf("RestoreNote beta: %v", err)
	}
	restored, err := s.Read("beta")
	if err != nil || !strings.Contains(restored, "# beta") {
		t.Fatalf("expected restored beta content, got %q (err=%v)", restored, err)
	}
}

func TestPrefsFontSizePersistenceAndClamp(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if p := s.LoadPrefs(); p.FontSize != DefaultFontSize {
		t.Fatalf("expected default font size %.1f, got %.1f", DefaultFontSize, p.FontSize)
	}
	if err := s.SavePrefs(Prefs{FontSize: 17}); err != nil {
		t.Fatalf("SavePrefs: %v", err)
	}
	if p := s.LoadPrefs(); p.FontSize != 17 {
		t.Fatalf("expected persisted font size 17, got %.1f", p.FontSize)
	}
	if err := s.SavePrefs(Prefs{FontSize: 99}); err != nil {
		t.Fatalf("SavePrefs clamp high: %v", err)
	}
	if p := s.LoadPrefs(); p.FontSize != MaxFontSize {
		t.Fatalf("expected clamped max %.1f, got %.1f", MaxFontSize, p.FontSize)
	}
}

func TestRenameNotePreservesContentAndPin(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := s.CreateNote("draft"); err != nil {
		t.Fatalf("CreateNote: %v", err)
	}
	if err := s.Write("draft", "# Draft\n\nkeep me\n"); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if _, err := s.TogglePinNote("draft"); err != nil {
		t.Fatalf("TogglePinNote: %v", err)
	}

	renamed, err := s.RenameNote("draft", "work-notes")
	if err != nil || renamed != "work-notes" {
		t.Fatalf("RenameNote: renamed=%q err=%v", renamed, err)
	}
	if s.Exists("draft") || !s.Exists("work-notes") {
		t.Fatalf("expected draft removed and work-notes present")
	}
	got, _ := s.Read("work-notes")
	if !strings.Contains(got, "keep me") {
		t.Fatalf("content lost after rename: %q", got)
	}
	metas, _ := s.ListNoteMetas()
	if len(metas) == 0 || metas[0].Name != "work-notes" || !metas[0].Pinned {
		t.Fatalf("expected pin migrated to work-notes, got %+v", metas)
	}
	// Renaming onto an existing note must fail
	if _, err := s.RenameNote("work-notes", DefaultNote); err == nil {
		t.Fatalf("expected collision error when renaming onto existing note")
	}
}

func TestSnapshots_ListReadRollback_AndPreDeleteGuard(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	longText := "# 重要记录\n\n" + strings.Repeat("这是一段绝对不能误删的重要工作笔记内容。\n", 10)
	if err := s.Write(DefaultNote, longText); err != nil {
		t.Fatalf("Write v1: %v", err)
	}
	// Simulate accidental large deletion BEFORE the 5s gitTimer ever fires!
	guarded, err := s.WriteWithGuard(DefaultNote, "oops\n")
	if err != nil {
		t.Fatalf("WriteWithGuard: %v", err)
	}
	if !guarded {
		t.Fatalf("expected WriteWithGuard to trigger pre-delete snapshot")
	}
	if err := s.GitCommit("autosave: inbox"); err != nil {
		t.Fatalf("GitCommit after wipe: %v", err)
	}

	snaps, err := s.ListNoteSnapshots(DefaultNote, 20)
	if err != nil {
		t.Fatalf("ListNoteSnapshots: %v", err)
	}
	var guardSnap *Snapshot
	for i := range snaps {
		if strings.HasPrefix(snaps[i].Message, "guard:") {
			guardSnap = &snaps[i]
			break
		}
	}
	if guardSnap == nil {
		t.Fatalf("expected guard snapshot in history, got %+v", snaps)
	}
	gotOld, err := s.ReadNoteSnapshot(DefaultNote, guardSnap.Hash)
	if err != nil || gotOld != longText {
		t.Fatalf("ReadNoteSnapshot mismatch: err=%v len=%d want=%d", err, len(gotOld), len(longText))
	}

	// Roll back to the guarded snapshot and verify it is restored
	restored, err := s.RollbackNote(DefaultNote, guardSnap.Hash)
	if err != nil || restored != longText {
		t.Fatalf("RollbackNote failed: err=%v", err)
	}
	onDisk, _ := s.Read(DefaultNote)
	if onDisk != longText {
		t.Fatalf("disk content not restored after rollback")
	}
}
