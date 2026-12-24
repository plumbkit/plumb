package cli

import (
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/testkit"
)

// trust_revoke_test.go covers `plumb trust --revoke` and the surfaces that name
// a shared grant's source (#540 review, N2). A linked worktree shares its
// repository's grant and has no record of its own, so a revoke run in the
// worktree removes nothing; saying only "revoked" there would leave the project's
// commands running under a message claiming otherwise.

func revokeOutput(t *testing.T, root string) string {
	t.Helper()
	cmds, err := config.ProjectTaskCommands(root)
	if err != nil {
		t.Fatal(err)
	}
	spec, err := config.ProjectPolicySpecFor(root)
	if err != nil {
		t.Fatal(err)
	}
	return testkit.CaptureStdout(t, func() {
		if err := revokeTrust(root, cmds, spec); err != nil {
			t.Fatalf("revokeTrust: %v", err)
		}
	})
}

func TestTrustRevoke_InAWorktreeNamesTheSharedGrant(t *testing.T) {
	main, wt := testkit.WorktreeOfTrustedRepo(t)

	out := revokeOutput(t, wt)
	for _, want := range []string{"STILL trusted", main, "plumb trust --revoke " + main} {
		if !strings.Contains(out, want) {
			t.Errorf("revoke in a worktree sharing %s does not say %q:\n%s", main, want, out)
		}
	}

	// Revoked at its source, the grant ends for the worktree too, and a second
	// revoke there has nothing left to report.
	_ = revokeOutput(t, main)
	if out := revokeOutput(t, wt); strings.Contains(out, "STILL trusted") {
		t.Errorf("revoke reports a shared grant after the source was revoked:\n%s", out)
	}
}

// TestProjectGitStatus_NamesTheSharedGrant: the session's snapshot carries the
// source, so session_start can say where to revoke it.
func TestProjectGitStatus_NamesTheSharedGrant(t *testing.T) {
	main, wt := testkit.WorktreeOfTrustedRepo(t)
	st := projectGitSession(t, wt).projectGitStatus()
	if !st.Trusted || st.InheritedFrom != main {
		t.Errorf("worktree snapshot = trusted %v, inherited from %q; want trusted, from %q", st.Trusted, st.InheritedFrom, main)
	}
	if st := projectGitSession(t, main).projectGitStatus(); st.InheritedFrom != "" {
		t.Errorf("the main checkout's own grant reports a source %q", st.InheritedFrom)
	}
}
