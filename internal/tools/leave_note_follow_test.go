package tools

// leave_note_follow_test.go is the acceptance of PLAN-574, "mail follows the
// agent", through the real send path and every delivery reader: a note bound to
// a session is read by that session from whatever workspace it pins next — a
// worktree of the same repository, an unrelated repository, a submodule's
// worktree — and by nobody else, while "next" mail keeps its workspace and a
// bound note to another project still needs that project's consent unless it
// answers a thread the recipient is in.

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/collab"
)

// movedTo is s re-pinned to ws: the same agent — name and mailbox ID — reading
// from another workspace, whose own collab.db it now opens.
func movedTo(t *testing.T, s familySession, ws string) familySession {
	t.Helper()
	moved := newFamilySession(t, ws, s.deps.SessionName(), s.deps.GlobalStore())
	moved.deps.ResolvePeer = s.deps.ResolvePeer
	moved.deps.Policy = s.deps.Policy
	moved.deps.TargetAllowsCrossProject = s.deps.TargetAllowsCrossProject
	return moved
}

// mustSeeNothing asserts that no reader shows s a note.
func mustSeeNothing(t *testing.T, s familySession, what string) {
	t.Helper()
	ctx := context.Background()
	if snap, err := s.inbox().Snapshot(ctx); err != nil || snap.Count != 0 {
		t.Fatalf("%s: wake snapshot = %+v, err %v; want nothing", what, snap, err)
	}
	if peeked := s.inbox().Peek(ctx); len(peeked) != 0 {
		t.Fatalf("%s: preview shows %d notes; want none", what, len(peeked))
	}
	out, err := NewCheckMessages(s.deps).Execute(ctx, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "from ") && !strings.Contains(out, "No messages") {
		t.Fatalf("%s: check_messages delivered something:\n%s", what, out)
	}
}

func TestMailFollows_Worktree(t *testing.T) {
	repo := familyRepo(t, t.TempDir())
	wt := familyWorktree(t, filepath.Join(repo, ".git"), "feature", filepath.Join(t.TempDir(), "wt"))
	alice, bob, _ := sameWorkspacePairAt(t, repo)

	send(t, alice, `{"to":"bob","body":"sent while we shared a workspace"}`)
	bobInWT := movedTo(t, bob, wt)
	mustReceive(t, bobInWT, "sent while we shared a workspace")
}

func TestMailFollows_UnrelatedRepo(t *testing.T) {
	repo := familyRepo(t, t.TempDir())
	elsewhere := familyRepo(t, t.TempDir())
	alice, bob, _ := sameWorkspacePairAt(t, repo)

	send(t, alice, `{"to":"bob","body":"before you moved"}`)
	bobAway := movedTo(t, bob, elsewhere)
	got := claimOneReceived(t, bobAway, "before you moved")

	// alice now sees bob live in an unrelated project that never consented. A
	// reply in their thread still reaches him: a conversation is not severed
	// because a participant moved.
	alice = alice.sees(bobAway)
	out := send(t, alice, `{"body":"a reply in our thread","conversation_id":`+jsonStr(got.ConversationID)+`}`)
	if !strings.Contains(out, "Message sent") {
		t.Fatalf("a thread reply to a participant who moved projects must be sent; got:\n%s", out)
	}
	mustReceive(t, bobAway, "a reply in our thread")

	// bob answers from the unrelated project naming nobody: the thread is his by
	// identity, so it resolves there without consent, as it would at home.
	bobAway = bobAway.sees(alice)
	out = send(t, bobAway, `{"body":"answered from elsewhere","conversation_id":`+jsonStr(got.ConversationID)+`}`)
	if !strings.Contains(out, "Message sent") {
		t.Fatalf("a participant who moved projects must be able to reply in its thread without naming `to`; got:\n%s", out)
	}
	mustReceive(t, alice, "answered from elsewhere")

	// A FRESH note to that project is still refused for want of its consent.
	if out := send(t, alice, `{"to":"bob","body":"a new thread"}`); !strings.HasPrefix(out, "Not sent") ||
		!strings.Contains(out, "cross_project") {
		t.Fatalf("a new bound note to an unconsenting project must be refused; got:\n%s", out)
	}
}

func TestMailFollows_SubmoduleWorktree(t *testing.T) {
	super := familyRepo(t, t.TempDir())
	familySubmodule(t, super, "plumb")
	subWT := familyWorktree(t, filepath.Join(super, ".git", "modules", "plumb"), "wt", filepath.Join(super, "plumb-wt"))
	alice, bob, _ := sameWorkspacePairAt(t, super)

	send(t, alice, `{"to":"bob","body":"follow me into the submodule's worktree"}`)
	mustReceive(t, movedTo(t, bob, subWT), "follow me into the submodule's worktree")
}

func TestMailFollows_ThirdSessionAtTheOldWorkspaceCannotRead(t *testing.T) {
	repo := familyRepo(t, t.TempDir())
	wt := familyWorktree(t, filepath.Join(repo, ".git"), "feature", filepath.Join(t.TempDir(), "wt"))
	alice, bob, global := sameWorkspacePairAt(t, repo)
	send(t, alice, `{"to":"bob","body":"for bob alone"}`)

	// A third session where the note was sent, one that later takes bob's NAME,
	// and one with consent: none of them is bob.
	carol := newFamilySession(t, repo, "carol", global)
	mustSeeNothing(t, carol, "a third session in the workspace")
	impostor := newFamilySession(t, repo, "bob", global)
	impostor.deps.SessionID = func() string { return "sess-impostor" }
	mustSeeNothing(t, impostor, "a session answering to bob's name")
	consenting := newFamilySession(t, repo, "bob", global)
	consenting.deps.SessionID = func() string { return "sess-consenting" }
	consenting.deps.Policy = func() CollabPolicy { return CollabPolicy{Mailbox: true, CrossProject: true} }
	mustSeeNothing(t, consenting, "a consenting session answering to bob's name")

	// Positive control: bob, from his worktree.
	mustReceive(t, movedTo(t, bob, wt), "for bob alone")
}

func TestMailFollows_NextStaysInItsWorkspace(t *testing.T) {
	repo := familyRepo(t, t.TempDir())
	wt := familyWorktree(t, filepath.Join(repo, ".git"), "feature", filepath.Join(t.TempDir(), "wt"))
	alice, bob, global := sameWorkspacePairAt(t, repo)

	send(t, alice, `{"body":"whoever attaches next, here"}`)
	mustSeeNothing(t, movedTo(t, bob, wt), "a session in a sibling worktree")
	carol := newFamilySession(t, repo, "carol", global)
	mustReceive(t, carol, "whoever attaches next, here")
}

// sameWorkspacePairAt is sameWorkspacePair at a workspace the caller built.
func sameWorkspacePairAt(t *testing.T, ws string) (alice, bob familySession, global *collab.Store) {
	t.Helper()
	global = familyGlobal(t)
	alice = newFamilySession(t, ws, "alice", global)
	bob = newFamilySession(t, ws, "bob", global)
	return alice.sees(bob), bob.sees(alice), global
}

// claimOneReceived claims s's only waiting note and checks its body.
func claimOneReceived(t *testing.T, s familySession, body string) collab.Row {
	t.Helper()
	got := claimOne(t, s)
	if got.Body != body {
		t.Fatalf("%s received %q, want %q", s.deps.SessionName(), got.Body, body)
	}
	return got
}
