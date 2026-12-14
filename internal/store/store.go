package store

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const DefaultNote = "inbox"

const starterContent = `# Scratchpad

- [ ] 按 ⌘↵ 快速划掉当前行待办
- [ ] 按 ⌘P 切换悬浮置顶，按 ⌥N 全局呼出/隐藏
`

type Store struct {
	Dir         string
	mu          sync.Mutex
	commitCount atomic.Uint64
}

type Snapshot struct {
	Hash      string    `json:"hash"`
	ShortHash string    `json:"short_hash"`
	Timestamp time.Time `json:"timestamp"`
	Message   string    `json:"message"`
	Added     int       `json:"added"`
	Deleted   int       `json:"deleted"`
}

type Task struct {
	Index int    `json:"index"` // 1-based task index
	Line  int    `json:"line"`  // 0-based line index
	Done  bool   `json:"done"`
	Text  string `json:"text"`
	Raw   string `json:"raw"`
}

type NoteMeta struct {
	Name    string
	Chars   int
	ModTime time.Time
	Pinned  bool
}

type Prefs struct {
	FontSize float32 `json:"font_size"`
}

const (
	DefaultFontSize float32 = 14.0
	MinFontSize     float32 = 11.0
	MaxFontSize     float32 = 24.0
)

func ClampFontSize(v float32) float32 {
	if v == 0 {
		return DefaultFontSize
	}
	if v < MinFontSize {
		return MinFontSize
	}
	if v > MaxFontSize {
		return MaxFontSize
	}
	return v
}

func (s *Store) prefsPath() string {
	return filepath.Join(s.Dir, ".prefs.json")
}

func (s *Store) LoadPrefs() Prefs {
	p := Prefs{FontSize: DefaultFontSize}
	b, err := os.ReadFile(s.prefsPath())
	if err != nil {
		return p
	}
	_ = json.Unmarshal(b, &p)
	p.FontSize = ClampFontSize(p.FontSize)
	return p
}

func (s *Store) SavePrefs(p Prefs) error {
	p.FontSize = ClampFontSize(p.FontSize)
	return s.withFileLock(func() error {
		b, err := json.MarshalIndent(p, "", "  ")
		if err != nil {
			return err
		}
		return os.WriteFile(s.prefsPath(), append(b, '\n'), 0o644)
	})
}

var (
	taskLineRe = regexp.MustCompile(`^(\s*[-*]\s+)\[([ xX])\]\s+(.*)$`)
	fenceRe    = regexp.MustCompile(`^\s*(?:` + "```" + `|~~~)`)
)

func DefaultDir() (string, error) {
	if env := strings.TrimSpace(os.Getenv("SCRATCHPAD_DIR")); env != "" {
		return env, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".scratchpad"), nil
}

func Open(dir string) (*Store, error) {
	if dir == "" {
		var err error
		dir, err = DefaultDir()
		if err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create scratchpad dir: %w", err)
	}
	s := &Store{Dir: dir}
	s.ensureGitInit()
	created, err := s.createIfAbsent(DefaultNote, starterContent)
	if err != nil {
		return nil, err
	}
	if created {
		_ = s.GitCommit("init: create inbox")
	}
	return s, nil
}

func SanitizeName(name string) string {
	name = strings.TrimSpace(name)
	name = strings.TrimSuffix(name, ".md")
	name = filepath.Base(name)
	if name == "" || name == "." || name == "/" {
		return DefaultNote
	}
	return name
}

func (s *Store) NotePath(name string) string {
	return filepath.Join(s.Dir, SanitizeName(name)+".md")
}

func (s *Store) Exists(name string) bool {
	_, err := os.Stat(s.NotePath(name))
	return err == nil
}

// withFileLock acquires an in-process mutex and cross-process flock on <Dir>/.lock.
func (s *Store) withFileLock(fn func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	lockPath := filepath.Join(s.Dir, ".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()

	if err := lockFile(f); err != nil {
		return err
	}
	defer unlockFile(f)

	return fn()
}

func (s *Store) createIfAbsent(name, content string) (bool, error) {
	var created bool
	err := s.withFileLock(func() error {
		target := s.NotePath(name)
		f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				return nil
			}
			return err
		}
		if _, err := f.WriteString(content); err != nil {
			f.Close()
			_ = os.Remove(target)
			return err
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(target)
			return err
		}
		created = true
		return nil
	})
	return created, err
}

func (s *Store) ListNotes() ([]string, error) {
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if strings.HasSuffix(e.Name(), ".md") {
			names = append(names, strings.TrimSuffix(e.Name(), ".md"))
		}
	}
	sort.Slice(names, func(i, j int) bool {
		if names[i] == DefaultNote {
			return true
		}
		if names[j] == DefaultNote {
			return false
		}
		return names[i] < names[j]
	})
	if len(names) == 0 {
		names = []string{DefaultNote}
	}
	return names, nil
}

func (s *Store) Read(name string) (string, error) {
	b, err := os.ReadFile(s.NotePath(name))
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	return string(b), nil
}

// writeUnlocked atomically writes a note file; caller must hold withFileLock.
func (s *Store) writeUnlocked(name, content string) error {
	target := s.NotePath(name)
	tmp, err := os.CreateTemp(s.Dir, ".tmp-*.md")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if tmpName != "" {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, target); err != nil {
		return err
	}
	tmpName = ""
	return nil
}

// Write atomically writes a note file under cross-process lock.
func (s *Store) Write(name, content string) error {
	return s.withFileLock(func() error {
		return s.writeUnlocked(name, content)
	})
}

// Update runs a cross-process locked read-modify-write transaction on a note.
func (s *Store) Update(name string, fn func(cur string) (string, error)) error {
	return s.withFileLock(func() error {
		cur, err := s.Read(name)
		if err != nil {
			return err
		}
		next, err := fn(cur)
		if err != nil {
			return err
		}
		return s.writeUnlocked(name, next)
	})
}

func (s *Store) CreateNote(name string) (string, error) {
	clean := SanitizeName(name)
	created, err := s.createIfAbsent(clean, "# "+clean+"\n\n")
	if err != nil {
		return "", err
	}
	if created {
		_ = s.GitCommit("note: create " + clean)
	}
	return clean, nil
}

func (s *Store) ListNoteMetas() ([]NoteMeta, error) {
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		return nil, err
	}
	pinned := s.loadPinned()
	var metas []NoteMeta
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".md")
		info, err := e.Info()
		if err != nil {
			continue
		}
		b, _ := os.ReadFile(filepath.Join(s.Dir, e.Name()))
		chars := utf8.RuneCountInString(strings.TrimSpace(string(b)))
		metas = append(metas, NoteMeta{
			Name:    name,
			Chars:   chars,
			ModTime: info.ModTime(),
			Pinned:  pinned[name],
		})
	}
	sort.Slice(metas, func(i, j int) bool {
		if metas[i].Pinned != metas[j].Pinned {
			return metas[i].Pinned
		}
		if !metas[i].ModTime.Equal(metas[j].ModTime) {
			return metas[i].ModTime.After(metas[j].ModTime)
		}
		return metas[i].Name < metas[j].Name
	})
	return metas, nil
}

func (s *Store) pinnedFilePath() string {
	return filepath.Join(s.Dir, ".pinned")
}

func (s *Store) loadPinned() map[string]bool {
	out := make(map[string]bool)
	b, err := os.ReadFile(s.pinnedFilePath())
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(b), "\n") {
		name := strings.TrimSpace(line)
		if name != "" {
			out[name] = true
		}
	}
	return out
}

func (s *Store) TogglePinNote(name string) (bool, error) {
	var nowPinned bool
	err := s.withFileLock(func() error {
		clean := SanitizeName(name)
		pinned := s.loadPinned()
		nowPinned = !pinned[clean]
		if nowPinned {
			pinned[clean] = true
		} else {
			delete(pinned, clean)
		}
		var lines []string
		for k := range pinned {
			lines = append(lines, k)
		}
		sort.Strings(lines)
		return os.WriteFile(s.pinnedFilePath(), []byte(strings.Join(lines, "\n")+"\n"), 0o644)
	})
	return nowPinned, err
}

func (s *Store) DeleteNote(name string) error {
	clean := SanitizeName(name)
	notes, err := s.ListNotes()
	if err == nil && len(notes) <= 1 {
		return fmt.Errorf("cannot delete the last remaining note")
	}
	if err := s.GitCommit("backup before delete: " + clean); err != nil {
		return fmt.Errorf("backup before delete failed: %w", err)
	}
	if err := s.withFileLock(func() error {
		if err := os.Remove(s.NotePath(clean)); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	_ = s.GitCommit("note: delete " + clean)
	return nil
}

// RestoreNote recovers a previously deleted note from local Git history.
func (s *Store) RestoreNote(name string) error {
	clean := SanitizeName(name)
	file := clean + ".md"
	if s.Exists(clean) {
		return fmt.Errorf("note %q already exists", clean)
	}
	if err := s.withFileLock(func() error {
		// Find the commit that deleted the file, then check out its parent version.
		cmd := exec.Command("git", "log", "-n", "1", "--diff-filter=D", "--format=%H", "--", file)
		cmd.Dir = s.Dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("git log: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		delCommit := strings.TrimSpace(string(out))
		if delCommit == "" {
			return fmt.Errorf("no deleted history found for %q", clean)
		}
		co := exec.Command("git", "checkout", delCommit+"^", "--", file)
		co.Dir = s.Dir
		if out, err := co.CombinedOutput(); err != nil {
			return fmt.Errorf("git checkout: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		return nil
	}); err != nil {
		return err
	}
	_ = s.GitCommit("note: restore " + clean)
	return nil
}

// RenameNote atomically renames a note on disk, migrates its pin state, and commits to Git.
func (s *Store) RenameNote(oldName, newName string) (string, error) {
	oldClean := SanitizeName(oldName)
	newClean := SanitizeName(newName)
	if oldClean == newClean {
		return oldClean, nil
	}
	if err := s.withFileLock(func() error {
		oldPath := s.NotePath(oldClean)
		newPath := s.NotePath(newClean)
		if _, err := os.Stat(oldPath); err != nil {
			return err
		}
		if _, err := os.Stat(newPath); err == nil {
			return fmt.Errorf("note %q already exists", newClean)
		}
		if err := os.Rename(oldPath, newPath); err != nil {
			return err
		}
		pinned := s.loadPinned()
		if pinned[oldClean] {
			delete(pinned, oldClean)
			pinned[newClean] = true
			var lines []string
			for k := range pinned {
				lines = append(lines, k)
			}
			sort.Strings(lines)
			_ = os.WriteFile(s.pinnedFilePath(), []byte(strings.Join(lines, "\n")+"\n"), 0o644)
		}
		return nil
	}); err != nil {
		return "", err
	}
	_ = s.GitCommit(fmt.Sprintf("note: rename %s -> %s", oldClean, newClean))
	return newClean, nil
}

func HashContent(content string) [32]byte {
	return sha256.Sum256([]byte(content))
}

func (s *Store) ensureGitInit() {
	if _, err := os.Stat(filepath.Join(s.Dir, ".git")); err == nil {
		return
	}
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = s.Dir
	_ = cmd.Run()
	_ = os.WriteFile(filepath.Join(s.Dir, ".gitignore"), []byte(".lock\n.tmp-*.md\n.prefs.json\n"), 0o644)
}

func (s *Store) GitCommit(msg string) error {
	return s.withFileLock(func() error {
		statusCmd := exec.Command("git", "status", "--porcelain")
		statusCmd.Dir = s.Dir
		out, err := statusCmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("git status: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		if len(strings.TrimSpace(string(out))) == 0 {
			return nil
		}
		addCmd := exec.Command("git", "add", "-A")
		addCmd.Dir = s.Dir
		if out, err := addCmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git add: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		commitCmd := exec.Command("git", "commit", "-q", "-m", msg)
		commitCmd.Dir = s.Dir
		if out, err := commitCmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git commit: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		if s.commitCount.Add(1)%40 == 0 {
			go func(dir string) {
				gc := exec.Command("git", "gc", "--auto", "--quiet")
				gc.Dir = dir
				_ = gc.Run()
			}(s.Dir)
		}
		return nil
	})
}

var gitHashRe = regexp.MustCompile(`^[0-9a-fA-F]{4,40}$`)

// WriteWithGuard writes content atomically, committing the existing on-disk version first
// if the update deletes a large chunk (>= 80 runes and >= 30% of the previous note).
func (s *Store) WriteWithGuard(name, content string) (bool, error) {
	guarded := false
	clean := SanitizeName(name)
	if oldData, err := os.ReadFile(s.NotePath(clean)); err == nil {
		oldRunes := utf8.RuneCount(oldData)
		newRunes := utf8.RuneCountInString(content)
		removed := oldRunes - newRunes
		if oldRunes >= 80 && removed >= 80 && float64(removed)/float64(oldRunes) >= 0.30 {
			if err := s.GitCommit("guard: before large delete in " + clean); err == nil {
				guarded = true
			}
		}
	}
	return guarded, s.Write(clean, content)
}

// ListNoteSnapshots returns reverse-chronological Git snapshots for a single note,
// following renames, with per-commit added/deleted line counts.
func (s *Store) ListNoteSnapshots(name string, limit int) ([]Snapshot, error) {
	if limit <= 0 {
		limit = 100
	}
	clean := SanitizeName(name)
	rel := clean + ".md"
	cmd := exec.Command("git", "log", fmt.Sprintf("-n%d", limit), "--follow", "--numstat",
		"--format=COMMIT\x1f%H\x1f%h\x1f%ct\x1f%s", "--", rel)
	cmd.Dir = s.Dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("git log snapshots: %s", strings.TrimSpace(string(out)))
	}

	var snaps []Snapshot
	var cur *Snapshot
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "COMMIT\x1f") {
			parts := strings.SplitN(line, "\x1f", 5)
			if len(parts) < 5 {
				continue
			}
			sec, _ := strconv.ParseInt(parts[3], 10, 64)
			snaps = append(snaps, Snapshot{
				Hash:      parts[1],
				ShortHash: parts[2],
				Timestamp: time.Unix(sec, 0),
				Message:   parts[4],
			})
			cur = &snaps[len(snaps)-1]
			continue
		}
		if cur != nil && line != "" {
			fields := strings.Split(line, "\t")
			if len(fields) >= 3 {
				if a, err := strconv.Atoi(fields[0]); err == nil {
					cur.Added += a
				}
				if d, err := strconv.Atoi(fields[1]); err == nil {
					cur.Deleted += d
				}
			}
		}
	}
	return snaps, nil
}

// ReadNoteSnapshot returns the full markdown content of a note at a specific Git commit hash.
func (s *Store) ReadNoteSnapshot(name, hash string) (string, error) {
	hash = strings.TrimSpace(hash)
	if !gitHashRe.MatchString(hash) {
		return "", fmt.Errorf("invalid snapshot hash %q", hash)
	}
	clean := SanitizeName(name)
	rel := clean + ".md"

	cmd := exec.Command("git", "show", hash+":"+rel)
	cmd.Dir = s.Dir
	out, err := cmd.CombinedOutput()
	if err == nil {
		return string(out), nil
	}
	// Fallback for commits prior to a rename: find the .md path touched in that commit.
	pathCmd := exec.Command("git", "log", "-1", "--follow", "--name-only", "--format=", hash, "--", rel)
	pathCmd.Dir = s.Dir
	pOut, pErr := pathCmd.Output()
	if pErr == nil {
		for _, p := range strings.Split(strings.TrimSpace(string(pOut)), "\n") {
			p = strings.TrimSpace(p)
			if strings.HasSuffix(p, ".md") {
				cmd2 := exec.Command("git", "show", hash+":"+p)
				cmd2.Dir = s.Dir
				if out2, err2 := cmd2.CombinedOutput(); err2 == nil {
					return string(out2), nil
				}
			}
		}
	}
	return "", fmt.Errorf("snapshot %s not found for %s: %s", hash, clean, strings.TrimSpace(string(out)))
}

// RollbackNote restores a note to the content at hash, committing the current state first
// so the rollback itself is always reversible.
func (s *Store) RollbackNote(name, hash string) (string, error) {
	clean := SanitizeName(name)
	content, err := s.ReadNoteSnapshot(clean, hash)
	if err != nil {
		return "", err
	}
	_ = s.GitCommit("before rollback: " + clean)
	if err := s.Write(clean, content); err != nil {
		return "", err
	}
	short := hash
	if len(short) > 7 {
		short = short[:7]
	}
	_ = s.GitCommit(fmt.Sprintf("rollback: %s to %s", clean, short))
	return content, nil
}

func (s *Store) GitLog(limit int) (string, error) {
	if limit <= 0 {
		limit = 15
	}
	cmd := exec.Command("git", "log", fmt.Sprintf("-n%d", limit), "--oneline", "--date=short", "--pretty=format:%h %ad %s")
	cmd.Dir = s.Dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git log: %s", strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// isTaskLine outside fenced code blocks.
func scanTaskLines(lines []string) []Task {
	var tasks []Task
	inFence := false
	idx := 0
	for i, line := range lines {
		if fenceRe.MatchString(line) {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		m := taskLineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		idx++
		done := m[2] == "x" || m[2] == "X"
		text := unwrapStrike(strings.TrimSpace(m[3]))
		tasks = append(tasks, Task{
			Index: idx,
			Line:  i,
			Done:  done,
			Text:  text,
			Raw:   line,
		})
	}
	return tasks
}

func ParseTasks(content string) []Task {
	return scanTaskLines(strings.Split(content, "\n"))
}

func unwrapStrike(s string) string {
	if strings.HasPrefix(s, "~~") && strings.HasSuffix(s, "~~") && len(s) > 4 {
		return s[2 : len(s)-2]
	}
	return s
}

func formatTaskLine(prefix string, done bool, text string) string {
	clean := unwrapStrike(strings.TrimSpace(text))
	if done {
		return fmt.Sprintf("%s[x] ~~%s~~", prefix, clean)
	}
	return fmt.Sprintf("%s[ ] %s", prefix, clean)
}

func AddTask(content, text string) string {
	line := "- [ ] " + strings.TrimSpace(text)
	if strings.TrimSpace(content) == "" {
		return line + "\n"
	}
	if strings.HasSuffix(content, "\n") {
		return content + line + "\n"
	}
	return content + "\n" + line + "\n"
}

func SetTaskDone(content string, index int, done bool) (string, Task, error) {
	lines := strings.Split(content, "\n")
	tasks := scanTaskLines(lines)
	for _, tk := range tasks {
		if tk.Index == index {
			m := taskLineRe.FindStringSubmatch(lines[tk.Line])
			updated := formatTaskLine(m[1], done, m[3])
			lines[tk.Line] = updated
			tk.Done = done
			tk.Raw = updated
			return strings.Join(lines, "\n"), tk, nil
		}
	}
	return content, Task{}, fmt.Errorf("task #%d not found (total %d)", index, len(tasks))
}

func ToggleLineAt(content string, lineIdx int) (string, bool) {
	lines := strings.Split(content, "\n")
	if lineIdx < 0 || lineIdx >= len(lines) {
		return content, false
	}
	line := lines[lineIdx]
	if m := taskLineRe.FindStringSubmatch(line); m != nil {
		done := !(m[2] == "x" || m[2] == "X")
		lines[lineIdx] = formatTaskLine(m[1], done, m[3])
		return strings.Join(lines, "\n"), true
	}
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return content, false
	}
	indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
	body := strings.TrimPrefix(trimmed, "- ")
	body = strings.TrimPrefix(body, "* ")
	lines[lineIdx] = indent + "- [ ] " + body
	return strings.Join(lines, "\n"), true
}

func ClearDone(content string) (string, int) {
	lines := strings.Split(content, "\n")
	tasks := scanTaskLines(lines)
	removeLines := make(map[int]bool)
	for _, tk := range tasks {
		if tk.Done {
			removeLines[tk.Line] = true
		}
	}
	if len(removeLines) == 0 {
		return content, 0
	}
	kept := make([]string, 0, len(lines)-len(removeLines))
	for i, line := range lines {
		if removeLines[i] {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n"), len(removeLines)
}
