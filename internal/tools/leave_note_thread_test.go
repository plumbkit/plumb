package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/collab"
)

// leave_note_thread_test.go pins in-thread reply addressing.
//
// Quoting a conversation_id is an unambiguous statement of intent to reply in
// that thread. Defaulting the addressee to "next" contradicted it, and did so
// silently: the reply went to whoever attached next rather than the peer being
// answered, and since "next" matches any claimant, the author's own session was
// frequently the one that took it. The receipt still said the note was sent.

// seedThread puts one note from peer to self, creating a thread self can reply
// into. Returns the conversation id.
func seedThread(t *testing.T, store *collab.Store, peer, self string) string {
	t.Helper()
	conv, err := store.PutNote(context.Background(), collab.NoteInput{
		AuthorSession: peer, AuthorID: "sess-" + peer,
		Body: "opening question", Addressee: self, TTL: time.Hour,
	}, time.Now())
	if err != nil {
		t.Fatalf("seed thread: %v", err)
	}
	return conv
}

// TestLeaveNote_ReplyToANextNoteWorksAsInstructed is the end-to-end version of
// the default reply flow, and the regression an independent review caught.
//
// "next" is the DEFAULT addressee, and RenderMessages prints the recipient a
// literal, copy-pasteable `leave_note({to: ..., conversation_id: ...})`. A
// "next" note is stored unbound and names nobody, so the claimant's only trace
// is delivered_to — and while membership ignored that column, following the
// tool's own printed instruction was answered with "not one of yours".
func TestLeaveNote_ReplyToANextNoteWorksAsInstructed(t *testing.T) {
	deps, store, _ := collabTestDeps(t, CollabPolicy{Mailbox: true, IntentTTLMinutes: 120})

	conv, err := store.PutNote(context.Background(), collab.NoteInput{
		AuthorSession: "alice", AuthorID: "sess-alice",
		Body: "for whoever arrives", Addressee: collab.AddresseeNext, TTL: time.Hour,
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// This session is the one that picks it up.
	if got, cErr := store.ClaimNotes(context.Background(),
		collab.Claimant{Name: "test-session", ID: "sess-1"}, time.Now(), 0); cErr != nil {
		t.Fatal(cErr)
	} else if len(got) != 1 {
		t.Fatalf("claimed %d notes, want 1", len(got))
	}

	// Exactly what RenderMessages tells the recipient to send back.
	out, err := NewLeaveNote(deps).Execute(context.Background(),
		json.RawMessage(`{"to":"alice","conversation_id":`+jsonStr(conv)+`,"body":"got it"}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "Not sent") {
		t.Fatalf("the reply the tool itself instructed was refused:\n%s", out)
	}

	// Bound to alice by the thread's record of her identity.
	pending, err := store.PendingNotes(context.Background(),
		collab.Claimant{Name: "alice", ID: "sess-alice"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var delivered bool
	for _, r := range pending {
		delivered = delivered || strings.Contains(r.Body, "got it")
	}
	if !delivered {
		t.Error("the reply never reached the original sender")
	}
}

// TestLeaveNote_InThreadReplySurvivesARename is why resolution keys on session
// identity rather than name.
//
// rename_session is a supported single call. A caller that used it mid-thread
// compared its NEW name against the name recorded on its OWN earlier notes,
// failed to recognise itself, and counted itself as a second participant — so a
// legitimate reply was refused as ambiguous, in a message that named the caller
// as one of the two parties.
func TestLeaveNote_InThreadReplySurvivesARename(t *testing.T) {
	deps, store, _ := collabTestDeps(t, CollabPolicy{Mailbox: true, IntentTTLMinutes: 120})

	// This session opened the thread under its former name, but the same id.
	conv, err := store.PutNote(context.Background(), collab.NoteInput{
		AuthorSession: "old-name", AuthorID: "sess-1",
		Body: "opening", Addressee: "alice", TTL: time.Hour,
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	deps.SessionName = func() string { return "new-name" }

	out, err := NewLeaveNote(deps).Execute(context.Background(),
		json.RawMessage(`{"body":"following up","conversation_id":`+jsonStr(conv)+`}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "ambiguous") {
		t.Errorf("a rename made the caller a second participant in its own thread:\n%s", out)
	}
	if strings.Contains(out, "old-name") {
		t.Errorf("the caller's former name was reported back to it as a peer:\n%s", out)
	}

	// Bound to alice by the thread's record of her identity.
	pending, err := store.PendingNotes(context.Background(),
		collab.Claimant{Name: "alice", ID: "sess-alice"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var delivered bool
	for _, r := range pending {
		delivered = delivered || strings.Contains(r.Body, "following up")
	}
	if !delivered {
		t.Error("the reply never reached the thread's other participant")
	}
}

// TestLeaveNote_InThreadReplyReachesTheOtherParticipant is the fix: no `to`, but
// a conversation_id, resolves to the peer on the other side of that thread.
func TestLeaveNote_InThreadReplyReachesTheOtherParticipant(t *testing.T) {
	deps, store, _ := collabTestDeps(t, CollabPolicy{Mailbox: true, IntentTTLMinutes: 120})
	conv := seedThread(t, store, "alice", "test-session")

	tool := NewLeaveNote(deps)
	out, err := tool.Execute(context.Background(),
		json.RawMessage(`{"body":"answering you","conversation_id":`+jsonStr(conv)+`}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "next session") {
		t.Errorf("in-thread reply was re-addressed to the next arrival: %q", out)
	}

	// The reply is BOUND to the peer's recorded session ID, so the claimant must
	// present it: that is what stops a later session drawing the name "alice"
	// from claiming a reply meant for the peer.
	pending, err := store.PendingNotes(context.Background(), collab.Claimant{Name: "alice", ID: "sess-alice"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, r := range pending {
		if strings.Contains(r.Body, "answering you") {
			found = true
			if r.Addressee != "alice" {
				t.Errorf("addressee = %q, want alice", r.Addressee)
			}
		}
	}
	if !found {
		t.Fatalf("alice never received the reply; pending = %d", len(pending))
	}
}

// TestLeaveNote_InThreadReplyIsNeverClaimedByItsAuthor is the end-to-end
// statement of the bug: send a reply with no `to`, then have the AUTHOR check
// its own mail. Before the fix it was handed its own message and, because
// delivery is exactly-once, the peer could then never receive it.
func TestLeaveNote_InThreadReplyIsNeverClaimedByItsAuthor(t *testing.T) {
	deps, store, _ := collabTestDeps(t, CollabPolicy{Mailbox: true, IntentTTLMinutes: 120})
	conv := seedThread(t, store, "alice", "test-session")

	tool := NewLeaveNote(deps)
	if _, err := tool.Execute(context.Background(),
		json.RawMessage(`{"body":"my reply","conversation_id":`+jsonStr(conv)+`}`)); err != nil {
		t.Fatal(err)
	}

	self := collab.Claimant{Name: "test-session", ID: "sess-1"}
	got, err := store.ClaimNotes(context.Background(), self, time.Now(), 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range got {
		if strings.Contains(r.Body, "my reply") {
			t.Fatal("the author claimed its own reply, consuming the peer's only copy")
		}
	}

	// And the peer can still collect it afterwards — presenting the ID the thread
	// recorded for it, which is what the reply is bound to.
	pending, err := store.PendingNotes(context.Background(), collab.Claimant{Name: "alice", ID: "sess-alice"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var delivered bool
	for _, r := range pending {
		delivered = delivered || strings.Contains(r.Body, "my reply")
	}
	if !delivered {
		t.Fatal("the reply is gone: neither the author nor the peer holds it")
	}
}

// TestLeaveNote_InThreadReplyRefusesWhenTheThreadIsUnknown: an id that names no
// thread the caller is in cannot be replied to, so the caller is told, rather
// than having the note quietly filed for the next arrival.
func TestLeaveNote_InThreadReplyRefusesWhenTheThreadIsUnknown(t *testing.T) {
	deps, store, _ := collabTestDeps(t, CollabPolicy{Mailbox: true, IntentTTLMinutes: 120})

	tool := NewLeaveNote(deps)
	out, err := tool.Execute(context.Background(),
		json.RawMessage(`{"body":"into the void","conversation_id":"no-such-thread"}`))
	if err != nil {
		t.Fatalf("a refusal must not be an error: %v", err)
	}
	if !strings.Contains(out, "Not sent") || !strings.Contains(out, "not one of yours") {
		t.Errorf("expected an explicit refusal naming the problem; got %q", out)
	}
	if !strings.Contains(out, "`to`") {
		t.Errorf("the refusal must name the remedy; got %q", out)
	}

	// Nothing was stored: a refused send consumes nothing.
	pending, err := store.PendingNotes(context.Background(), collab.Claimant{Name: "anyone"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range pending {
		if strings.Contains(r.Body, "into the void") {
			t.Fatal("a refused send still wrote a row")
		}
	}
}

// TestLeaveNote_InThreadReplyRefusesWhenAmbiguous: with more than one other
// participant, "the other one" has no answer, so the tool names them and asks.
func TestLeaveNote_InThreadReplyRefusesWhenAmbiguous(t *testing.T) {
	deps, store, _ := collabTestDeps(t, CollabPolicy{Mailbox: true, IntentTTLMinutes: 120})
	conv := seedThread(t, store, "alice", "test-session")
	// A third participant, brought in LEGITIMATELY — by this session, which is
	// already in the thread. Having bob write himself in is now refused by
	// PutNote's participant guard, which is the point of that guard: an outsider
	// cannot join a thread by quoting its id.
	if _, err := store.PutNote(context.Background(), collab.NoteInput{
		AuthorSession: "test-session", AuthorID: "sess-1",
		Body: "bob, joining you in", Addressee: "bob", ConversationID: conv, TTL: time.Hour,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}

	tool := NewLeaveNote(deps)
	out, err := tool.Execute(context.Background(),
		json.RawMessage(`{"body":"to whom?","conversation_id":`+jsonStr(conv)+`}`))
	if err != nil {
		t.Fatalf("a refusal must not be an error: %v", err)
	}
	if !strings.Contains(out, "Not sent") || !strings.Contains(out, "ambiguous") {
		t.Errorf("expected an ambiguity refusal; got %q", out)
	}
	if !strings.Contains(out, "alice") || !strings.Contains(out, "bob") {
		t.Errorf("the refusal must name the candidates; got %q", out)
	}
}

// TestLeaveNote_ThreadReplyMergesAPeersUnattributedRows: one peer's rows can
// straddle attribution — a note written before the ID columns existed carries
// no AuthorID, a later one does — and both are the SAME participant.
//
// Keying the unattributed row on its bare name while the attributed row was
// keyed on its session ID counted that peer twice, so a thread whose only
// other participant it was reported two candidates and refused a reply that
// had exactly one possible recipient.
func TestLeaveNote_ThreadReplyMergesAPeersUnattributedRows(t *testing.T) {
	for _, order := range []string{"unattributed first", "attributed first"} {
		t.Run(order, func(t *testing.T) {
			deps, store, _ := collabTestDeps(t, CollabPolicy{Mailbox: true, IntentTTLMinutes: 120})
			ctx := context.Background()
			now := time.Now()

			attributed := collab.NoteInput{
				AuthorSession: "alice", AuthorID: "sess-alice",
				Body: "opening question", Addressee: deps.SessionName(), TTL: time.Hour,
			}
			unattributed := collab.NoteInput{
				AuthorSession: "alice", Body: "an older question",
				Addressee: deps.SessionName(), TTL: time.Hour,
			}
			first, second := unattributed, attributed
			if order == "attributed first" {
				// Rows can also be READ in this order: a thread spanning the workspace
				// store and the daemon-level one is read store by store. The guard
				// admits this row only because the session inherits that ID, but what
				// gets written is still an unattributed row — the shape under test.
				unattributed.AuthorInheritedIDs = []string{"sess-alice"}
				first, second = attributed, unattributed
			}

			conv, err := store.PutNote(ctx, first, now)
			if err != nil {
				t.Fatalf("seed the thread: %v", err)
			}
			second.ConversationID = conv
			if _, err := store.PutNote(ctx, second, now); err != nil {
				t.Fatalf("seed the peer's other row: %v", err)
			}

			out, err := NewLeaveNote(deps).Execute(ctx,
				json.RawMessage(`{"body":"answering you","conversation_id":`+jsonStr(conv)+`}`))
			if err != nil {
				t.Fatalf("a thread reply should not error: %v", err)
			}
			if strings.Contains(out, "Not sent") {
				t.Fatalf("one peer's own rows read as two participants: %q", out)
			}

			// And the reply is BOUND to that peer, not left claimable by name.
			pending, err := store.PendingNotes(ctx,
				collab.Claimant{Name: "alice", ID: "sess-alice"}, now)
			if err != nil {
				t.Fatal(err)
			}
			var found bool
			for _, r := range pending {
				if strings.Contains(r.Body, "answering you") {
					found = true
					if r.AddresseeID != "sess-alice" {
						t.Errorf("stored AddresseeID = %q, want sess-alice; an unbound reply is claimable by a name reuser", r.AddresseeID)
					}
				}
			}
			if !found {
				t.Fatal("the reply never reached the peer")
			}
		})
	}
}

// TestLeaveNote_ThreadReplyRefusesWhenTwoPeersShareAName guards the other side
// of that merge: rows carrying two DIFFERENT session IDs under one name are two
// sessions, not one peer's history, so "the other participant" has no answer.
// Merging them on the name would bind the reply to whichever ID survived.
func TestLeaveNote_ThreadReplyRefusesWhenTwoPeersShareAName(t *testing.T) {
	deps, store, _ := collabTestDeps(t, CollabPolicy{Mailbox: true, IntentTTLMinutes: 120})
	ctx := context.Background()
	now := time.Now()

	conv, err := store.PutNote(ctx, collab.NoteInput{
		AuthorSession: "alice", AuthorID: "sess-alice-1",
		Body: "first alice", Addressee: deps.SessionName(), TTL: time.Hour,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	// A note bound to a DIFFERENT session that also answers to "alice" — what a
	// peer renaming away and someone else drawing the name looks like from here.
	if _, err := store.PutNote(ctx, collab.NoteInput{
		AuthorSession: deps.SessionName(), AuthorID: "sess-1",
		Body: "for the other alice", Addressee: "alice", AddresseeID: "sess-alice-2",
		ConversationID: conv, TTL: time.Hour,
	}, now); err != nil {
		t.Fatal(err)
	}

	out, err := NewLeaveNote(deps).Execute(ctx,
		json.RawMessage(`{"body":"to whom?","conversation_id":`+jsonStr(conv)+`}`))
	if err != nil {
		t.Fatalf("a refusal must not be an error: %v", err)
	}
	if !strings.Contains(out, "Not sent") || !strings.Contains(out, "ambiguous") {
		t.Errorf("two sessions sharing a name must stay ambiguous; got %q", out)
	}
}

// TestLeaveNote_ExplicitToStillWinsInAThread: naming `to` is always honoured.
// The resolution above is a default for an omitted addressee, not an override.
func TestLeaveNote_ExplicitToStillWinsInAThread(t *testing.T) {
	deps, store, _ := collabTestDeps(t, CollabPolicy{Mailbox: true, IntentTTLMinutes: 120})
	conv := seedThread(t, store, "alice", "test-session")

	tool := NewLeaveNote(deps)
	if _, err := tool.Execute(context.Background(),
		json.RawMessage(`{"body":"actually for carol","to":"carol","conversation_id":`+jsonStr(conv)+`}`)); err != nil {
		t.Fatal(err)
	}
	pending, err := store.PendingNotes(context.Background(), collab.Claimant{Name: "carol"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("carol has %d notes, want 1 — an explicit `to` was overridden", len(pending))
	}
}

// TestLeaveNote_NewThreadStillDefaultsToNext: the "next" default is unchanged
// for a note that opens a thread. Only the in-thread case was reinterpreted.
func TestLeaveNote_NewThreadStillDefaultsToNext(t *testing.T) {
	deps, store, _ := collabTestDeps(t, CollabPolicy{Mailbox: true, IntentTTLMinutes: 120})
	tool := NewLeaveNote(deps)
	out, err := tool.Execute(context.Background(), json.RawMessage(`{"body":"for whoever arrives"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "next session") {
		t.Errorf("a new thread should still default to the next arrival; got %q", out)
	}
	got, err := store.ClaimNotes(context.Background(),
		collab.Claimant{Name: "whoever", ID: "sess-whoever"}, time.Now(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Addressee != collab.AddresseeNext {
		t.Fatalf("note should carry the 'next' addressee; got %v", got)
	}
}
