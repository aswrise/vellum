package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/wangshi/scratchpad/internal/store"
)

func Run(s *store.Store, args []string) error {
	if len(args) == 0 {
		printUsage()
		return nil
	}
	cmd := args[0]
	rest := args[1:]

	switch cmd {
	case "-h", "--help", "help":
		printUsage()
		return nil

	case "notes", "ls":
		notes, err := s.ListNotes()
		if err != nil {
			return err
		}
		for _, n := range notes {
			fmt.Println(n)
		}
		return nil

	case "new":
		if len(rest) == 0 {
			return fmt.Errorf("usage: scratchpad new <name>")
		}
		name, err := s.CreateNote(rest[0])
		if err != nil {
			return err
		}
		fmt.Println(s.NotePath(name))
		return nil

	case "path":
		note := pickNote(rest, 0)
		fmt.Println(s.NotePath(note))
		return nil

	case "read", "cat":
		note := pickNote(rest, 0)
		content, err := s.Read(note)
		if err != nil {
			return err
		}
		fmt.Print(content)
		if content != "" && !strings.HasSuffix(content, "\n") {
			fmt.Println()
		}
		return nil

	case "write":
		note, rest, err := extractNoteFlag(rest)
		if err != nil {
			return err
		}
		var content string
		if len(rest) > 0 {
			content = strings.Join(rest, " ") + "\n"
		} else {
			b, err := io.ReadAll(os.Stdin)
			if err != nil {
				return err
			}
			content = string(b)
		}
		if err := s.Write(note, content); err != nil {
			return err
		}
		_ = s.GitCommit("cli: update " + note)
		return nil

	case "append":
		note, rest, err := extractNoteFlag(rest)
		if err != nil {
			return err
		}
		if len(rest) == 0 {
			return fmt.Errorf("usage: scratchpad append [-n note] <text>")
		}
		addition := strings.Join(rest, " ")
		if err := s.Update(note, func(cur string) (string, error) {
			if cur != "" && !strings.HasSuffix(cur, "\n") {
				cur += "\n"
			}
			return cur + addition + "\n", nil
		}); err != nil {
			return err
		}
		_ = s.GitCommit("cli: append " + note)
		return nil

	case "tasks":
		note, rest, err := extractNoteFlag(rest)
		if err != nil {
			return err
		}
		asJSON := len(rest) > 0 && rest[0] == "--json"
		content, err := s.Read(note)
		if err != nil {
			return err
		}
		tasks := store.ParseTasks(content)
		if asJSON {
			b, _ := json.MarshalIndent(tasks, "", "  ")
			fmt.Println(string(b))
			return nil
		}
		if len(tasks) == 0 {
			fmt.Println("(no tasks)")
			return nil
		}
		for _, t := range tasks {
			mark := "[ ]"
			if t.Done {
				mark = "[x]"
			}
			fmt.Printf("%d. %s %s\n", t.Index, mark, t.Text)
		}
		return nil

	case "add":
		note, rest, err := extractNoteFlag(rest)
		if err != nil {
			return err
		}
		if len(rest) == 0 {
			return fmt.Errorf("usage: scratchpad add [-n note] <task text>")
		}
		text := strings.Join(rest, " ")
		if err := s.Update(note, func(cur string) (string, error) {
			return store.AddTask(cur, text), nil
		}); err != nil {
			return err
		}
		_ = s.GitCommit("task: add " + text)
		fmt.Printf("added: %s\n", text)
		return nil

	case "done", "undone":
		note, rest, err := extractNoteFlag(rest)
		if err != nil {
			return err
		}
		if len(rest) == 0 {
			return fmt.Errorf("usage: scratchpad %s [-n note] <index>", cmd)
		}
		idx, err := strconv.Atoi(rest[0])
		if err != nil {
			return fmt.Errorf("invalid task index %q", rest[0])
		}
		markDone := cmd == "done"
		var updatedTask store.Task
		if err := s.Update(note, func(cur string) (string, error) {
			updated, task, err := store.SetTaskDone(cur, idx, markDone)
			if err != nil {
				return "", err
			}
			updatedTask = task
			return updated, nil
		}); err != nil {
			return err
		}
		_ = s.GitCommit(fmt.Sprintf("task: %s #%d %s", cmd, idx, updatedTask.Text))
		fmt.Println(updatedTask.Raw)
		return nil

	case "clear-done":
		note, _, err := extractNoteFlag(rest)
		if err != nil {
			return err
		}
		removed := 0
		if err := s.Update(note, func(cur string) (string, error) {
			updated, n := store.ClearDone(cur)
			removed = n
			return updated, nil
		}); err != nil {
			return err
		}
		if removed == 0 {
			fmt.Println("no completed tasks")
			return nil
		}
		_ = s.GitCommit(fmt.Sprintf("task: clear %d done in %s", removed, note))
		fmt.Printf("cleared %d completed task(s)\n", removed)
		return nil

	case "rename", "mv":
		if len(rest) < 2 {
			return fmt.Errorf("usage: scratchpad rename <old> <new>")
		}
		renamed, err := s.RenameNote(rest[0], rest[1])
		if err != nil {
			return err
		}
		fmt.Println(s.NotePath(renamed))
		return nil

	case "delete", "rm":
		if len(rest) == 0 {
			return fmt.Errorf("usage: scratchpad delete <name>")
		}
		name := store.SanitizeName(rest[0])
		if err := s.DeleteNote(name); err != nil {
			return err
		}
		fmt.Printf("deleted: %s (recoverable via 'scratchpad restore %s')\n", name, name)
		return nil

	case "restore":
		if len(rest) == 0 {
			return fmt.Errorf("usage: scratchpad restore <name>")
		}
		name := store.SanitizeName(rest[0])
		if err := s.RestoreNote(name); err != nil {
			return err
		}
		fmt.Printf("restored: %s\n", s.NotePath(name))
		return nil

	case "snapshots":
		note := pickNote(rest, 0)
		limit := 30
		if len(rest) > 1 {
			if parsed, err := strconv.Atoi(rest[1]); err == nil && parsed > 0 {
				limit = parsed
			}
		}
		snaps, err := s.ListNoteSnapshots(note, limit)
		if err != nil {
			return err
		}
		for _, sn := range snaps {
			fmt.Printf("%s  %s  +%d/-%d  %s\n", sn.ShortHash, sn.Timestamp.Format("2006-01-02 15:04"), sn.Added, sn.Deleted, sn.Message)
		}
		return nil

	case "rollback":
		if len(rest) < 2 {
			return fmt.Errorf("usage: scratchpad rollback <note> <hash>")
		}
		if _, err := s.RollbackNote(rest[0], rest[1]); err != nil {
			return err
		}
		fmt.Printf("rolled back %s to %s\n", store.SanitizeName(rest[0]), rest[1])
		return nil

	case "history", "log":
		n := 15
		if len(rest) > 0 {
			if parsed, err := strconv.Atoi(rest[0]); err == nil && parsed > 0 {
				n = parsed
			}
		}
		out, err := s.GitLog(n)
		if err != nil {
			return err
		}
		fmt.Println(out)
		return nil

	case "mcp":
		return RunMCP(s)

	default:
		return fmt.Errorf("unknown command %q (run 'scratchpad help')", cmd)
	}
}

func pickNote(args []string, idx int) string {
	if len(args) > idx && !strings.HasPrefix(args[idx], "-") {
		return store.SanitizeName(args[idx])
	}
	return store.DefaultNote
}

func extractNoteFlag(args []string) (string, []string, error) {
	note := store.DefaultNote
	var out []string
	for i := 0; i < len(args); i++ {
		if args[i] == "-n" || args[i] == "--note" {
			if i+1 >= len(args) {
				return "", nil, fmt.Errorf("flag %s requires a note name", args[i])
			}
			note = store.SanitizeName(args[i+1])
			i++
			continue
		}
		out = append(out, args[i])
	}
	return note, out, nil
}

func printUsage() {
	fmt.Print(`scratchpad - floating Markdown scratchpad + CLI + MCP

Usage:
  scratchpad                         Launch floating desktop app
  scratchpad notes                   List all notes
  scratchpad new <name>              Create a new note
  scratchpad rename <old> <new>      Rename a note
  scratchpad delete <name>           Delete a note (Git backup first)
  scratchpad read [note]             Print note content (default: inbox)
  scratchpad write [-n note] [text]  Overwrite note (arg or stdin)
  scratchpad append [-n note] <text> Append a line to note
  scratchpad tasks [-n note] [--json] List markdown checklist tasks
  scratchpad add [-n note] <text>    Add a new - [ ] task
  scratchpad done [-n note] <index>  Mark task #index done with strikethrough
  scratchpad undone [-n note] <idx>  Uncheck task #index
  scratchpad clear-done [-n note]    Remove completed tasks
  scratchpad restore <name>          Restore a deleted note from Git history
  scratchpad snapshots [note] [n]    List Git snapshots for a note
  scratchpad rollback <note> <hash>  Roll back a note to a snapshot hash
  scratchpad history [n]             Show git snapshot log
  scratchpad path [note]             Print local .md file path
  scratchpad mcp                     Start stdio MCP server
`)
}
