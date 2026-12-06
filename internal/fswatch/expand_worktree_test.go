package fswatch

import (
	"os"
	"path/filepath"
	"testing"
)

// TestExpand_AWorktreeCaughtMidAddIsNotReported is PLAN-570, the macOS flake in
// TestWatcher_GitWorktreeAddAndRemoveAreQuiet that leaked exactly one event,
// the new worktree's .git. git writes the admin gitdir back-link, then the
// checkout's .git, then commondir. A directory that arrives between the last
// two does not verify, and the bookkeeping read when the watcher started
// predates it, so it is expanded; the walk then meets its .git. That .git is
// judged as a raw .git event is, which re-reads the bookkeeping, and nothing
// in the worktree is reported.
func TestExpand_AWorktreeCaughtMidAddIsNotReported(t *testing.T) {
	root := t.TempDir()
	gitRepoAt(t, root)
	w := testWatcher(root, 64)
	w.worktrees = newWorktreeSkip(root) // reads the bookkeeping now, before the add

	wt := filepath.Join(root, "plumb-wt-new")
	admin := filepath.Join(root, ".git", "worktrees", "plumb-wt-new")
	if err := os.MkdirAll(admin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(admin, "gitdir"), []byte(filepath.Join(wt, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	worktreeLink(t, wt, admin) // .git written; commondir still to come
	populate(t, wt, "a.go")    // and a checkout file the walk may already see

	emit := func(p string) { w.deliver(Event{Path: p, Op: Create}) }
	w.expandIfDir(wt, Create, emit)
	if got := relPaths(root, drain(w)); len(got) != 0 {
		t.Fatalf("a worktree caught mid-add was reported: %v", got)
	}
	// The verdict stands for what the checkout writes next.
	if !w.worktrees.inside(filepath.Join(wt, "b.go"), Create) {
		t.Error("the worktree's later files are not skipped")
	}

	// Control: a directory whose .git git has no record of (a submodule-style
	// checkout, or a stray file) is ordinary, and all of it is reported.
	other := filepath.Join(root, "vendored")
	populate(t, other, ".git", "a.go")
	w.expandIfDir(other, Create, emit)
	if got := relPaths(root, drain(w)); len(got) != 2 {
		t.Fatalf("an unrecorded directory with a .git file was not fully reported: %v", got)
	}
}
