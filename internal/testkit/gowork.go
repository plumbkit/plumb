package testkit

import (
	"os"
	"path/filepath"
	"testing"
)

// GoWorkWorktree lays out the shape of issue #521 under a fresh
// directory: base/go.work lists ./main, and a git-worktree-like second copy of
// the same module sits inside it at main/.claude/worktrees/wt. It returns the
// main checkout's directory and the worktree's.
//
// The fixture carries its own go.work, so the upward search from either root
// stops there whatever encloses the test's temporary directory.
func GoWorkWorktree(t *testing.T) (mainDir, wtDir string) {
	t.Helper()
	base := t.TempDir()
	WriteFile(t, filepath.Join(base, "go.work"), "go 1.22\n\nuse ./main\n")
	mainDir = filepath.Join(base, "main")
	wtDir = filepath.Join(mainDir, ".claude", "worktrees", "wt")
	for _, d := range []string{mainDir, wtDir} {
		WriteFile(t, filepath.Join(d, "go.mod"), "module example.com/wt521\n\ngo 1.22\n")
	}
	return mainDir, wtDir
}

// IsolateGoWork removes every GOWORK the test process could hand a child —
// an exported GOWORK (a developer running the suite with GOWORK=off, as the
// worktree instructions recommend) and the user's go env file — so the pool's
// decision is the only thing under test. Both are restored on cleanup.
func IsolateGoWork(t *testing.T) {
	t.Helper()
	t.Setenv("GOENV", "off")
	t.Setenv("GOWORK", "") // registers the restore of any prior value
	if err := os.Unsetenv("GOWORK"); err != nil {
		t.Fatal(err)
	}
}
