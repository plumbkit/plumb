package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/testkit"
)

// TestApplyProjectConfig_AWorktreeInsideATrustedProjectInheritsItsGitTiers is
// the end-to-end case, through the connection's own config apply.
// The same push was allowed pinned at the superproject and refused pinned at a
// worktree checked out inside it, whose config says nothing about git. The
// worktree now inherits the superproject's trusted tiers, the live git policy
// carries them, and the captured status says where they came from.
//
// super is t.TempDir() as the OS spells it, deliberately not resolved: on macOS
// that is /var/..., a symlink to /private/var/..., so the grant is recorded under
// one spelling while the project walk finds the directory under the other. The
// status names the directory the walk found, symlink-free, as ProjectOf does.
func TestApplyProjectConfig_AWorktreeInsideATrustedProjectInheritsItsGitTiers(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	super := t.TempDir()
	writeProjectConfig(t, super, "[git]\nallow_push = true\n")
	testkit.GrantTrust(t, super)
	wt := filepath.Join(super, "plumb-wt-1")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}

	s := projectGitSessionWithBase(t, wt, config.Defaults())
	if !s.gitPolicy().AllowPush {
		t.Error("the worktree's session did not inherit the superproject's trusted allow_push")
	}
	if got, want := s.projectGitStatus().GitFrom, paths.Canonical(super); got != want {
		t.Errorf("GitFrom = %q, want the superproject %q", got, want)
	}

	// The superproject itself is unchanged: its own grant, nothing inherited.
	s = projectGitSessionWithBase(t, super, config.Defaults())
	if !s.gitPolicy().AllowPush || s.projectGitStatus().GitFrom != "" {
		t.Errorf("the superproject's own grant: push = %v, GitFrom = %q", s.gitPolicy().AllowPush, s.projectGitStatus().GitFrom)
	}
}

// The same inheritance with the two spellings made explicit, so it holds on a
// host whose temp directory is not a symlink too. The session is pinned at a
// worktree reached through a symlink to the project, and the walk finds the
// project symlink-free; the grant must be found whichever of the two spellings
// it was recorded under. Granted at the real path is the control, and the grant
// recorded under the symlink is the case that went unfound.
func TestApplyProjectConfig_AGrantRecordedUnderEitherSpellingIsInherited(t *testing.T) {
	for _, tc := range []struct {
		name          string
		grantedByLink bool
	}{
		{"granted at the real path", false},
		{"granted through a symlink to it", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_DATA_HOME", t.TempDir())
			super := paths.Canonical(t.TempDir())
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(super, link); err != nil {
				t.Fatal(err)
			}
			writeProjectConfig(t, super, "[git]\nallow_push = true\n")
			grantedAs := super
			if tc.grantedByLink {
				grantedAs = link
			}
			testkit.GrantTrust(t, grantedAs)
			wt := filepath.Join(link, "plumb-wt-1")
			if err := os.MkdirAll(wt, 0o755); err != nil {
				t.Fatal(err)
			}

			s := projectGitSessionWithBase(t, wt, config.Defaults())
			if !s.gitPolicy().AllowPush {
				t.Error("the worktree's session did not inherit the project's trusted allow_push")
			}
			if got := s.projectGitStatus().GitFrom; got != super {
				t.Errorf("GitFrom = %q, want the project %q", got, super)
			}
		})
	}
}
