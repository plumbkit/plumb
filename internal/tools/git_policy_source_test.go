package tools

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestGit_RefusalNamesThePinnedPolicyForAnotherRepo is PLAN-567's finding 4: a
// tier refusal for a call whose `repo` is a worktree under the pinned
// repository names the pinned workspace as the policy's source, and says how
// to use the target's own policy. A call into the pinned repository itself,
// or a refusal that is only a confirm request, gets no such note.
func TestGit_RefusalNamesThePinnedPolicyForAnotherRepo(t *testing.T) {
	requireGit(t)
	ws := initTestRepo(t)
	wt := filepath.Join(ws, "wt")
	if out, err := exec.Command("git", "-C", ws, "worktree", "add", "-q", "-b", "feature", wt).CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v\n%s", err, out)
	}
	tool := func(p GitPolicy) *Git {
		return NewGit(WriteDeps{WorkspaceFn: func(context.Context) string { return ws }}, func() GitPolicy { return p })
	}

	_, err := callGit(t, tool(GitPolicy{AllowWrites: true}), map[string]any{"subcommand": "push", "confirm": true, "repo": wt})
	if err == nil {
		t.Fatal("push succeeded with allow_push off")
	}
	for _, want := range []string{"network operations (push/fetch/pull) are disabled", "pinned workspace's (" + ws, "session_start"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal for another repo lacks %q:\n%s", want, err)
		}
	}

	_, err = callGit(t, tool(GitPolicy{AllowWrites: true}), map[string]any{"subcommand": "push", "confirm": true, "repo": ws})
	if err == nil || strings.Contains(err.Error(), "pinned workspace's") {
		t.Errorf("a call into the pinned repository itself got the source note: %v", err)
	}

	_, err = callGit(t, tool(GitPolicy{AllowWrites: true, AllowPush: true}), map[string]any{"subcommand": "push", "repo": wt})
	if err == nil || !strings.Contains(err.Error(), "requires confirm") || strings.Contains(err.Error(), "pinned workspace's") {
		t.Errorf("a confirm request got the policy-source note, or was not a confirm request: %v", err)
	}
}
