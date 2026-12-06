package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/plumbkit/plumb/internal/config"
)

// TestApplyProjectConfig_AWorktreeInsideATrustedProjectInheritsItsGitTiers is
// PLAN-567 finding 4 end to end, through the connection's own config apply.
// The same push was allowed pinned at the superproject and refused pinned at a
// worktree checked out inside it, whose config says nothing about git. The
// worktree now inherits the superproject's trusted tiers, the live git policy
// carries them, and the captured status says where they came from.
func TestApplyProjectConfig_AWorktreeInsideATrustedProjectInheritsItsGitTiers(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	super := t.TempDir()
	writeProjectConfig(t, super, "[git]\nallow_push = true\n")
	grantExecTrust(t, super)
	wt := filepath.Join(super, "plumb-wt-1")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}

	s := projectGitSessionWithBase(t, wt, config.Defaults())
	if !s.gitPolicy().AllowPush {
		t.Error("the worktree's session did not inherit the superproject's trusted allow_push")
	}
	if got := s.projectGitStatus().GitFrom; got != super {
		t.Errorf("GitFrom = %q, want the superproject %q", got, super)
	}

	// The superproject itself is unchanged: its own grant, nothing inherited.
	s = projectGitSessionWithBase(t, super, config.Defaults())
	if !s.gitPolicy().AllowPush || s.projectGitStatus().GitFrom != "" {
		t.Errorf("the superproject's own grant: push = %v, GitFrom = %q", s.gitPolicy().AllowPush, s.projectGitStatus().GitFrom)
	}
}
