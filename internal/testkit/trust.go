package testkit

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/paths"
)

// GrantTrust approves the workspace's CURRENT project config content, the
// state `plumb trust` leaves behind.
func GrantTrust(t *testing.T, ws string) {
	t.Helper()
	spec, err := config.ProjectPolicySpecFor(ws)
	if err != nil {
		t.Fatalf("ProjectPolicySpecFor: %v", err)
	}
	cmds, err := config.ProjectTaskCommands(ws)
	if err != nil {
		t.Fatalf("ProjectTaskCommands: %v", err)
	}
	if err := config.NewTrustStore().SetTrustedForProject(ws, cmds, spec); err != nil {
		t.Fatalf("SetTrustedForProject: %v", err)
	}
}

// WorktreeOfTrustedRepo makes a repository whose project config is trusted and a
// linked worktree inside it, under a data directory of the test's own.
func WorktreeOfTrustedRepo(t *testing.T) (main, wt string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	dir := paths.Canonical(t.TempDir())
	main = filepath.Join(dir, "main")
	WriteProjectConfig(t, main, "[git]\nallow_push = true\n")
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"-c", "user.email=t@example.com", "-c", "user.name=t", "-c", "commit.gpgsign=false", "add", "-A"},
		{"-c", "user.email=t@example.com", "-c", "user.name=t", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = main
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	wt = filepath.Join(main, ".claude", "worktrees", "wt")
	cmd := exec.Command("git", "worktree", "add", "-q", "-b", "feature", wt, "main")
	cmd.Dir = main
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v\n%s", err, out)
	}
	GrantTrust(t, main)
	return main, wt
}
