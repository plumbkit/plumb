package collab

// prior_test.go pins one thread across two stores (PLAN-574): a conversation
// that began in a workspace's own collab.db continues in the daemon-level store
// on its first bound reply, keeping one membership and one exchange budget.

import (
	"context"
	"errors"
	"testing"
	"time"
)

// openLocalThread opens a thread in a workspace store: alice (sess-alice) to bob
// (sess-bob), bound.
func openLocalThread(t *testing.T, local *Store, now time.Time) string {
	t.Helper()
	conv, err := local.PutNote(context.Background(), NoteInput{
		AuthorSession: "alice", AuthorID: "sess-alice", Body: "opening", Addressee: "bob",
		AddresseeID: "sess-bob", TTL: time.Hour,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	return conv
}

func TestThreadPrior_ReportsMembershipAndTheLiveCount(t *testing.T) {
	local, _ := openTestStore(t)
	ctx, now := context.Background(), time.Now()
	conv := openLocalThread(t, local, now)
	mustPut(t, local, NoteInput{
		AuthorSession: "bob", AuthorID: "sess-bob", Body: "expired", Addressee: "alice",
		AddresseeID: "sess-alice", ConversationID: conv, TTL: time.Hour,
	}, now.Add(-2*time.Hour))

	reply := NoteInput{AuthorSession: "bob", AuthorID: "sess-bob", AddresseeID: "sess-alice", ConversationID: conv}
	got, err := local.ThreadPrior(ctx, reply, now)
	if err != nil {
		t.Fatal(err)
	}
	if want := (ThreadPrior{AuthorMember: true, AuthorIdentity: true, AddresseeMember: true, Count: 1}); got != want {
		t.Fatalf("ThreadPrior = %+v, want %+v — the expired row is history, not budget", got, want)
	}

	// A stranger, and a stranger's addressee, are members of nothing.
	stranger := NoteInput{AuthorSession: "eve", AuthorID: "sess-eve", AddresseeID: "sess-dan", ConversationID: conv}
	if got, _ = local.ThreadPrior(ctx, stranger, now); got.AuthorMember || got.AddresseeMember {
		t.Fatalf("ThreadPrior for a stranger = %+v", got)
	}
	// The addressee arm is identity-only: a NAME matching an unbound row is not
	// an identity in the thread.
	byName := NoteInput{AuthorSession: "bob", AuthorID: "sess-bob", Addressee: "alice", ConversationID: conv}
	if got, _ = local.ThreadPrior(ctx, byName, now); got.AddresseeMember {
		t.Fatal("an addressee with no identity was reported a member")
	}
	if got, _ = local.ThreadPrior(ctx, NoteInput{AuthorID: "sess-bob"}, now); got != (ThreadPrior{}) {
		t.Fatalf("a note opening a thread has no prior, got %+v", got)
	}
}

func TestPutNote_APriorMemberContinuesTheThreadInTheOtherStore(t *testing.T) {
	repo := scopeRepo(t, t.TempDir())
	unrelated := scopeRepo(t, t.TempDir())
	local, _ := openTestStore(t)
	g := openScopeGlobal(t)
	ctx, now := context.Background(), time.Now()
	conv := openLocalThread(t, local, now)

	reply := NoteInput{
		AuthorSession: "bob", AuthorID: "sess-bob", Body: "reply", Addressee: "alice", AddresseeID: "sess-alice",
		ConversationID: conv, TTL: time.Hour, OriginWorkspace: repo, TargetWorkspace: repo,
	}
	// Control: the daemon store holds no row of the thread, so on its own it
	// cannot tell bob from a stranger quoting the id.
	if _, err := g.PutNote(ctx, reply, now); !errors.Is(err, ErrNotAParticipant) {
		t.Fatalf("a reply with no prior membership = %v, want ErrNotAParticipant", err)
	}
	prior, err := local.ThreadPrior(ctx, reply, now)
	if err != nil {
		t.Fatal(err)
	}
	reply.Prior = prior
	if _, err := g.PutNote(ctx, reply, now); err != nil {
		t.Fatalf("a member's reply continuing its thread was refused: %v", err)
	}

	// Across a project boundary without consent, the addressee must be in the
	// thread too — and it may have joined it only in the other store.
	cross := reply
	cross.Body, cross.TargetWorkspace = "to alice, moved away", unrelated
	cross.Prior = ThreadPrior{AuthorMember: true, AuthorIdentity: true}
	cross.ConversationID = openLocalThread(t, local, now) // a fresh thread with no daemon rows
	if _, err := g.PutNote(ctx, cross, now); !errors.Is(err, ErrNotAdmitted) {
		t.Fatalf("an unproven addressee across projects = %v, want ErrNotAdmitted", err)
	}
	cross.Prior.AddresseeMember = true
	if _, err := g.PutNote(ctx, cross, now); err != nil {
		t.Fatalf("a reply to a participant proven in the other store was refused: %v", err)
	}
}

func TestPutNote_ThePriorCountSpendsTheSameBudget(t *testing.T) {
	repo := scopeRepo(t, t.TempDir())
	local, _ := openTestStore(t)
	g := openScopeGlobal(t)
	ctx, now := context.Background(), time.Now()
	conv := openLocalThread(t, local, now)
	mustPut(t, local, NoteInput{
		AuthorSession: "bob", AuthorID: "sess-bob", Body: "second", Addressee: "alice",
		AddresseeID: "sess-alice", ConversationID: conv, TTL: time.Hour,
	}, now)

	reply := func(body string) NoteInput {
		in := NoteInput{
			AuthorSession: "alice", AuthorID: "sess-alice", Body: body, Addressee: "bob", AddresseeID: "sess-bob",
			ConversationID: conv, TTL: time.Hour, OriginWorkspace: repo, TargetWorkspace: repo, MaxExchanges: 3,
		}
		prior, err := local.ThreadPrior(ctx, in, now)
		if err != nil {
			t.Fatal(err)
		}
		in.Prior = prior
		return in
	}
	if _, err := g.PutNote(ctx, reply("third"), now); err != nil {
		t.Fatalf("the third note of a three-note budget was refused: %v", err)
	}
	if _, err := g.PutNote(ctx, reply("fourth"), now); !errors.Is(err, ErrConversationFull) {
		t.Fatalf("the fourth note = %v, want ErrConversationFull — the two notes in the workspace store count", err)
	}
	// Control: counted in one store alone the thread still has room.
	in := reply("fourth, budget forgotten")
	in.Prior.Count = 0
	if _, err := g.PutNote(ctx, in, now); err != nil {
		t.Fatalf("control: without the prior count the daemon store alone has room, got %v", err)
	}
}

// TestThreadPrior_TheDaemonStoreNeverProvesMembershipByName is the PR #742
// review's blocker. A thread in the daemon store held an unbound row naming
// "nina". An agent in another project that took that name got a name-only prior
// from the daemon store, wrote into the thread in its own store, and the row it
// wrote there then proved it a member by identity, which admitted a note to a
// thread participant in a project that never consented.
func TestThreadPrior_TheDaemonStoreNeverProvesMembershipByName(t *testing.T) {
	victim := scopeRepo(t, t.TempDir())
	attacker := scopeRepo(t, t.TempDir())
	g := openScopeGlobal(t)
	local, _ := openTestStore(t) // the attacker's own workspace store
	ctx, now := context.Background(), time.Now()

	conv, err := g.PutNote(ctx, NoteInput{
		AuthorSession: "x", AuthorID: "sess-x", Body: "opening", Addressee: "y", AddresseeID: "sess-y",
		TTL: time.Hour, OriginWorkspace: victim, TargetWorkspace: victim,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	// A legacy unbound row in the thread, addressed to "nina" by name only.
	legacy, err := g.PutNote(ctx, NoteInput{
		AuthorSession: "y", AuthorID: "sess-y", Body: "to nina", Addressee: "nina", AddresseeID: "sess-nina",
		ConversationID: conv, TTL: time.Hour, OriginWorkspace: victim, TargetWorkspace: victim,
	}, now)
	if err != nil || legacy != conv {
		t.Fatalf("seeding the legacy row: %v (%s)", err, legacy)
	}
	if _, err := g.db.ExecContext(ctx, `UPDATE collab_rows SET addressee_id = '' WHERE addressee = 'nina'`); err != nil {
		t.Fatal(err)
	}

	plant := NoteInput{
		AuthorSession: "nina", AuthorID: "sess-z", Body: "plant", Addressee: "next",
		ConversationID: conv, TTL: time.Hour, OriginWorkspace: attacker,
	}
	prior, err := g.ThreadPrior(ctx, plant, now)
	if err != nil {
		t.Fatal(err)
	}
	if prior.AuthorMember || prior.AuthorIdentity {
		t.Fatalf("the daemon store proved a stranger a member by the name it took: %+v", prior)
	}
	plant.Prior = prior
	if _, err := local.PutNote(ctx, plant, now); !errors.Is(err, ErrNotAParticipant) {
		t.Fatalf("planting into the thread in the attacker's own store = %v, want ErrNotAParticipant", err)
	}

	// Control: a real member by identity still carries its membership over.
	member := NoteInput{AuthorSession: "x", AuthorID: "sess-x", ConversationID: conv}
	if p, err := g.ThreadPrior(ctx, member, now); err != nil || !p.AuthorIdentity {
		t.Fatalf("a member by identity lost its prior: %+v, %v", p, err)
	}
}
