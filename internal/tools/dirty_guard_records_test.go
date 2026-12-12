package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDirtyGuard_SourceRecordsAreNeverEntries pins the two-path records at the
// guard, in each of the four shapes git writes them: a rename or a copy, staged
// (the code in the first column) or not (the second). With -z the record is
// "XY dest\0source\0", and the source is a record of its own with no status code.
//
// The source here is named "ab cd.go", with a clean sibling "cd.go": read as an
// entry, its first two characters are a status, its third is the separating space
// and the rest is the path, so the guard would report the clean sibling dirty and
// refuse a write to it. A source whose third character is not a space is rejected
// by the entry check anyway (TestDirtyGuard_RenameRecords' old_name.go is one), so
// only a name shaped like this tells a parser that skips the source from one that
// merely fails to read it as an entry.
//
// Each row asserts the record git wrote (so a git that stops writing it fails
// here, not silently), the destination as dirty (the control that the parse reached
// the record), and the sibling as clean.
func TestDirtyGuard_SourceRecordsAreNeverEntries(t *testing.T) {
	const (
		source  = "ab cd.go"
		sibling = "cd.go"
		body    = "line one\nline two\nline three\n"
	)
	copyOf := func(t *testing.T, dir, dest string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, dest), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A copy is found only against a source that changed in the same status.
	editSource := func(t *testing.T, dir string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, source), []byte(body+"line four\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name   string
		change func(t *testing.T, dir string)
		dest   string
		record string // what git must write for dest, source included
	}{
		{"a staged rename", func(t *testing.T, dir string) {
			t.Helper()
			gitExec(t, dir, "mv", source, "renamed.go")
		}, "renamed.go", "R  renamed.go\x00" + source + "\x00"},
		{"a rename git reports in the second column", func(t *testing.T, dir string) {
			t.Helper()
			copyOf(t, dir, "renamed.go")
			gitExec(t, dir, "add", "--intent-to-add", "renamed.go")
			if err := os.Remove(filepath.Join(dir, source)); err != nil {
				t.Fatal(err)
			}
		}, "renamed.go", " R renamed.go\x00" + source + "\x00"},
		{"a staged copy", func(t *testing.T, dir string) {
			t.Helper()
			gitExec(t, dir, "config", "status.renames", "copies")
			copyOf(t, dir, "copied.go")
			editSource(t, dir)
			gitExec(t, dir, "add", "-A")
		}, "copied.go", "C  copied.go\x00" + source + "\x00"},
		{"a copy git reports in the second column", func(t *testing.T, dir string) {
			t.Helper()
			gitExec(t, dir, "config", "status.renames", "copies")
			copyOf(t, dir, "copied.go")
			editSource(t, dir)
			gitExec(t, dir, "add", "--intent-to-add", "copied.go")
		}, "copied.go", " C copied.go\x00" + source + "\x00"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := initGitRepo(t)
			writeCommitted(t, dir, body, source, sibling)
			c.change(t, dir)

			raw, err := gitStatusPorcelainZ(context.Background(), dir, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), c.record) {
				t.Fatalf("git did not write the record this row is about, %q:\n%q", c.record, raw)
			}
			got := dirtyNames(t, dir, nil, false)
			if !got[c.dest] {
				t.Errorf("%q was not reported dirty: %v", c.dest, got)
			}
			if got[sibling] {
				t.Errorf("the clean %q was reported dirty: the source %q was read as an entry: %v", sibling, source, got)
			}
		})
	}
}
