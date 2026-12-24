package cli

// conn_mail_follows_repin_test.go is an acceptance test, through the real
// daemon tool path: a mail thread opened while pinned at A can be replied to
// after a re-pin to a worktree of A — and read there. Previously the thread
// lived in A's own collab.db, which a session pinned to the worktree never opens.

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/testkit"
)

func TestMailThread_RepliedToAfterARepinToAWorktree(t *testing.T) {
	w := newIdentityWorld(t)
	repo := identityRepo(t)
	wt := filepath.Join(testkit.TempDir(t), "wt")
	for _, argv := range [][]string{
		{"-C", repo, "commit", "-q", "--allow-empty", "-m", "init"},
		{"-C", repo, "worktree", "add", "-q", "-b", "feature", wt},
	} {
		if out, err := exec.Command("git", argv...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", argv, err, out)
		}
	}
	alice, bob := w.conn(""), w.conn("")
	const aliceConv, bobConv = "alice-conv", "bob-conv"
	alice.start(aliceConv, repo, aliceConv, nil)
	bob.start(bobConv, repo, bobConv, nil)

	opened, isErr := alice.call(aliceConv, "leave_note", map[string]any{"to": bob.s.sessionName(), "body": "opened at A"})
	if isErr {
		t.Fatalf("leave_note: %s", opened)
	}
	thread := conversationOfSend(t, opened)

	// alice re-pins to a worktree of A; bob reads and answers from A.
	alice.start(aliceConv, wt, aliceConv, map[string]any{"force": true})
	if got, _ := bob.call(bobConv, "check_messages", nil); !strings.Contains(got, "opened at A") {
		t.Fatalf("bob did not receive the opening note:\n%s", got)
	}
	if out, isErr := bob.call(bobConv, "leave_note", map[string]any{"body": "answer from A", "conversation_id": thread}); isErr ||
		!strings.Contains(out, "Message sent") {
		t.Fatalf("bob's reply into the thread: %s", out)
	}
	if got, _ := alice.call(aliceConv, "check_messages", nil); !strings.Contains(got, "answer from A") {
		t.Fatalf("alice, re-pinned to the worktree, did not receive the reply in her thread:\n%s", got)
	}

	// And alice replies into the thread from the worktree.
	if out, isErr := alice.call(aliceConv, "leave_note", map[string]any{"body": "answer from the worktree", "conversation_id": thread}); isErr ||
		!strings.Contains(out, "Message sent") {
		t.Fatalf("alice's reply from the worktree: %s", out)
	}
	if got, _ := bob.call(bobConv, "check_messages", nil); !strings.Contains(got, "answer from the worktree") {
		t.Fatalf("bob did not receive the reply sent from the worktree:\n%s", got)
	}
}
