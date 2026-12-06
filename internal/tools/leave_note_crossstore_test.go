package tools

// leave_note_crossstore_test.go pins a thread that straddles the two stores
// (PLAN-574) through the real send path: a conversation that began in a
// workspace's own collab.db — written before mail followed the agent, or opened
// by a "next" note — continues in the daemon-level store on its first bound
// reply, with one membership, one exchange budget, and replies bound to the
// participant the thread records.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/collab"
)

// sameWorkspacePair is alice and bob pinned to one workspace, each seeing the
// other live.
func sameWorkspacePair(t *testing.T) (alice, bob familySession, global *collab.Store) {
	t.Helper()
	repo := familyRepo(t, t.TempDir())
	global = familyGlobal(t)
	alice = newFamilySession(t, repo, "alice", global)
	bob = newFamilySession(t, repo, "bob", global)
	return alice.sees(bob), bob.sees(alice), global
}

// bodiesIn is the bodies of a conversation's rows in one store.
func bodiesIn(t *testing.T, s *collab.Store, conv string) []string {
	t.Helper()
	rows, err := s.Conversation(context.Background(), conv, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Body)
	}
	return out
}

func claimOne(t *testing.T, s familySession) collab.Row {
	t.Helper()
	rows, err := s.inbox().ClaimResult(context.Background())
	if err != nil || len(rows) != 1 {
		t.Fatalf("%s claimed %d notes, err %v; want 1", s.deps.SessionName(), len(rows), err)
	}
	return rows[0]
}

func TestLeaveNote_AWorkspaceThreadContinuesInTheDaemonStore(t *testing.T) {
	alice, bob, global := sameWorkspacePair(t)
	// A thread written by an older plumb, bound, in the workspace's own store.
	conv, err := alice.local.PutNote(context.Background(), collab.NoteInput{
		AuthorSession: "alice", AuthorID: "sess-alice", Body: "opened before the upgrade",
		Addressee: "bob", AddresseeID: "sess-bob", TTL: time.Hour,
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	claimOne(t, bob)

	out := send(t, bob, `{"body":"the first reply after it","conversation_id":`+jsonStr(conv)+`}`)
	if !strings.Contains(out, "Message sent") {
		t.Fatalf("a participant's reply into its workspace thread must be sent; got:\n%s", out)
	}
	if got := bodiesIn(t, global, conv); len(got) != 1 || got[0] != "the first reply after it" {
		t.Fatalf("the reply belongs in the daemon store, where it follows alice; daemon rows = %v", got)
	}
	mustReceive(t, alice, "the first reply after it")

	// The thread is one thread: alice answers into it, from the daemon store.
	send(t, alice, `{"body":"and back","conversation_id":`+jsonStr(conv)+`}`)
	mustReceive(t, bob, "and back")
}

func TestLeaveNote_ANextThreadPromotesOnFirstReply(t *testing.T) {
	alice, bob, global := sameWorkspacePair(t)
	send(t, alice, `{"body":"anyone free?"}`) // "next": the workspace's own store
	got := claimOne(t, bob)
	if len(bodiesIn(t, global, got.ConversationID)) != 0 {
		t.Fatal(`precondition: a "next" note never leaves its workspace`)
	}

	// bob is in the thread only by his claim, recorded in the workspace store.
	out := send(t, bob, `{"body":"I am","conversation_id":`+jsonStr(got.ConversationID)+`}`)
	if !strings.Contains(out, "Message sent") || !strings.Contains(out, "bound to") {
		t.Fatalf("the first reply to a \"next\" note must be sent, bound to its author; got:\n%s", out)
	}
	if rows := bodiesIn(t, global, got.ConversationID); len(rows) != 1 {
		t.Fatalf("the bound reply belongs in the daemon store; rows there = %v", rows)
	}
	mustReceive(t, alice, "I am")
}

func TestLeaveNote_AThreadAcrossStoresKeepsOneBudget(t *testing.T) {
	alice, bob, _ := sameWorkspacePair(t)
	capped := func() CollabPolicy { return CollabPolicy{Mailbox: true, MaxExchanges: 3} }
	alice.deps.Policy, bob.deps.Policy = capped, capped
	conv, err := alice.local.PutNote(context.Background(), collab.NoteInput{
		AuthorSession: "alice", AuthorID: "sess-alice", Body: "one", Addressee: "bob", AddresseeID: "sess-bob", TTL: time.Hour,
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bob.local.PutNote(context.Background(), collab.NoteInput{
		AuthorSession: "bob", AuthorID: "sess-bob", Body: "two", Addressee: "alice", AddresseeID: "sess-alice",
		ConversationID: conv, TTL: time.Hour,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}

	if out := send(t, alice, `{"body":"three","conversation_id":`+jsonStr(conv)+`}`); !strings.Contains(out, "Message sent") {
		t.Fatalf("the third note of three must be sent; got:\n%s", out)
	}
	out := send(t, bob, `{"body":"four","conversation_id":`+jsonStr(conv)+`}`)
	if !strings.Contains(out, "3-message limit") {
		t.Fatalf("the fourth note must hit the budget both stores share; got:\n%s", out)
	}
}

func TestLeaveNote_ANamedReplyBindsToTheThreadsParticipant(t *testing.T) {
	alice, bob, global := sameWorkspacePair(t)
	send(t, alice, `{"to":"bob","body":"hello bob"}`)
	conv := claimOne(t, bob).ConversationID

	// bob has moved on, and a different live session now answers to his name.
	alice.deps.ResolvePeer = func(to string) (PeerSession, bool) {
		if to != "bob" {
			return PeerSession{}, false
		}
		return PeerSession{Workspace: alice.deps.Workspace(), ID: "sess-impostor"}, true
	}
	send(t, alice, `{"to":"bob","body":"for the bob of this thread","conversation_id":`+jsonStr(conv)+`}`)
	rows, err := global.Conversation(context.Background(), conv, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Body == "for the bob of this thread" && r.AddresseeID != "sess-bob" {
			t.Fatalf("the reply is bound to %q, want the thread's participant sess-bob", r.AddresseeID)
		}
	}
	mustReceive(t, bob, "for the bob of this thread")

	// Control: outside a thread the name means its live holder.
	send(t, alice, `{"to":"bob","body":"a fresh note"}`)
	if snap, _ := bob.inbox().Snapshot(context.Background()); snap.Count != 0 {
		t.Fatalf("a fresh note to the name must bind to its live holder, not the thread's bob; bob sees %d", snap.Count)
	}
}

// TestLeaveNote_AnUnplacedRecipientIsNeverTheSendersProject: a thread reply to a
// participant no session can place — not live, never heard from in the daemon
// store — is labelled with no workspace rather than the sender's, so the store
// admits it by the thread alone; and a fresh note to a live peer pinned nowhere
// stays in the sender's own store, as before mail followed the agent.
func TestLeaveNote_AnUnplacedRecipientIsNeverTheSendersProject(t *testing.T) {
	alice, bob, global := sameWorkspacePair(t)
	// bob opened the thread while alice was live; she has written nothing since,
	// so no store holds a row that could place her.
	send(t, bob, `{"to":"alice","body":"hello"}`)
	conv := claimOne(t, alice).ConversationID

	bob.deps.ResolvePeer = func(string) (PeerSession, bool) { return PeerSession{}, false } // alice is gone
	out := send(t, bob, `{"body":"wherever you are","conversation_id":`+jsonStr(conv)+`}`)
	if !strings.Contains(out, "Message sent") || !strings.Contains(out, "thread reply") {
		t.Fatalf("an unplaced participant's reply must be sent as a thread reply; got:\n%s", out)
	}
	rows, err := global.Conversation(context.Background(), conv, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Body == "wherever you are" && r.TargetWorkspace != "" {
			t.Fatalf("an unplaced recipient was labelled %q — an unknown workspace is not the sender's", r.TargetWorkspace)
		}
	}
	mustReceive(t, alice, "wherever you are")

	// A live peer pinned nowhere: no label, no thread, so no daemon-level row.
	alice.deps.ResolvePeer = func(string) (PeerSession, bool) { return PeerSession{ID: "sess-bob"}, true }
	send(t, alice, `{"to":"bob","body":"fresh, to an unpinned bob"}`)
	if pending, _ := global.PendingNotes(context.Background(),
		collab.Claimant{Name: "bob", ID: "sess-bob"}, time.Now()); len(pending) != 0 {
		t.Fatalf("a fresh note to an unplaced peer reached the daemon store: %d rows", len(pending))
	}
	if pending, _ := alice.local.PendingNotes(context.Background(),
		collab.Claimant{Name: "bob", ID: "sess-bob"}, time.Now()); len(pending) != 1 {
		t.Fatalf("control: the note must wait in this workspace's own store, bound to bob; found %d", len(pending))
	}
}
