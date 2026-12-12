package tools

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// dirtyNames is what the guard reports about the named files of dir; a repository
// git can read must never be reported as unreadable.
func dirtyNames(t *testing.T, dir string, files []string, skipUntracked bool) map[string]bool {
	t.Helper()
	dirty, err := dirtyBasenamesInDir(context.Background(), dir, files, skipUntracked)
	if err != nil {
		t.Fatalf("the dirty check could not run in a healthy repository: %v", err)
	}
	return dirty
}

// writeCommitted writes each name into dir with body and commits them together.
func writeCommitted(t *testing.T, dir, body string, names ...string) {
	t.Helper()
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		gitExec(t, dir, "add", "--", n)
	}
	gitExec(t, dir, "commit", "-m", "add "+names[0])
}

// TestDirtyGuard_SeesNamesGitQuotes is the guard's blind spot for any name git
// prints C-quoted. Plain `git status --porcelain` writes such a name as
// "h\303\251llo.go" (quotes and escapes included), so the basename the guard
// looked up never matched and a dirty file read as clean: the very file the guard
// exists to protect was the one it waved through. NUL-separated output carries
// the name raw.
//
// Each name is committed with a clean sibling, and only the name under test is
// modified, so both directions are asserted: the dirty one is reported, the clean
// one is not (a guard that said "dirty" for everything would pass the first).
func TestDirtyGuard_SeesNamesGitQuotes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a quote or a tab cannot be part of a Windows file name")
	}
	names := []string{
		"héllo.go",     // non-ASCII: octal-escaped and quoted by default
		`a"q.go`,       // a double quote: backslash-escaped and quoted
		"tab\tname.go", // a control character
		"a -> b.go",    // the rename separator, inside a name
		"sp ace.go",    // a space: the short format wraps the whole name in quotes
		"back\\slash.go",
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			dir := initGitRepo(t)
			const sibling = "clean.go"
			writeCommitted(t, dir, "committed\n", name, sibling)
			if got := dirtyNames(t, dir, []string{name, sibling}, false); got[name] || got[sibling] {
				t.Fatalf("control: freshly committed files reported dirty: %v", got)
			}
			if err := os.WriteFile(filepath.Join(dir, name), []byte("uncommitted work\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			got := dirtyNames(t, dir, []string{name, sibling}, false)
			if !got[name] {
				t.Errorf("a modified %q was not reported dirty: %v", name, got)
			}
			if got[sibling] {
				t.Errorf("the clean %q was reported dirty: %v", sibling, got)
			}
			// The move/copy variant skips only untracked files, so a modified tracked
			// file of this name is still dirty to it.
			if !dirtyNames(t, dir, []string{name}, true)[name] {
				t.Errorf("a modified tracked %q was not reported dirty by the move/copy check", name)
			}
		})
	}
}

// TestDirtyGuard_UntrackedQuotedName covers the "??" record of a name git quotes,
// which the move/copy variant must still skip and a destructive write must still
// count: an untracked file has nothing at HEAD to lose only for the former.
func TestDirtyGuard_UntrackedQuotedName(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a quote cannot be part of a Windows file name")
	}
	dir := initGitRepo(t)
	const name = `ünï "new".go`
	if err := os.WriteFile(filepath.Join(dir, name), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !dirtyNames(t, dir, []string{name}, false)[name] {
		t.Error("an untracked quoted name was not reported dirty to a destructive write")
	}
	if dirtyNames(t, dir, []string{name}, true)[name] {
		t.Error("an untracked quoted name was counted by the move/copy check")
	}
}

// TestDirtyGuard_RenameRecords pins the two-path record. With -z a rename or copy
// is "XY new\0old\0": the source follows as a record of its own, with no status
// code. Read as an entry it loses its first three characters, so a source named
// old_name.go reports "name.go" dirty and a clean file by that name is refused;
// read as the end of the batch it hides the next dirty file. Both are asserted,
// with a rename whose target git would quote, and one whose name holds the old
// " -> " separator.
func TestDirtyGuard_RenameRecords(t *testing.T) {
	dir := initGitRepo(t)
	writeCommitted(t, dir, "body one\n", "old_name.go", "name.go", "plain.go", "x", "zz.go")
	gitExec(t, dir, "mv", "old_name.go", "new.go")
	gitExec(t, dir, "mv", "plain.go", "ünï.go")
	gitExec(t, dir, "mv", "x", "y.go")
	if err := os.WriteFile(filepath.Join(dir, "zz.go"), []byte("modified after the renames\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	asked := []string{"old_name.go", "new.go", "name.go", "plain.go", "ünï.go", "x", "y.go", "zz.go"}
	got := dirtyNames(t, dir, asked, false)
	for _, name := range []string{"new.go", "ünï.go", "y.go", "zz.go"} {
		if !got[name] {
			t.Errorf("%q (a rename's target, or a modified file after one) was not reported dirty: %v", name, got)
		}
	}
	if got["name.go"] {
		t.Errorf("the clean name.go was reported dirty: the rename source old_name.go was read as an entry: %v", got)
	}
}
