package collab

// follow_test.go pins the store's half of "mail follows the agent": a
// bound row in the daemon-level store is read by its identity from any
// workspace, an unbound one keeps its workspace, family and consent gates, and a
// bound row is admitted only by one project, consent, or a thread its addressee
// is in.

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// putBound writes a bound daemon-level note from bob in origin to alice
// (sess-alice), labelled with target.
func putBound(t *testing.T, g *Store, origin, target, conv string, consented bool, now time.Time) (string, error) {
	t.Helper()
	return g.PutNote(context.Background(), NoteInput{
		AuthorSession: "bob", AuthorID: "sess-bob", Body: "bound " + target, Addressee: "alice",
		AddresseeID: "sess-alice", TTL: time.Hour, OriginWorkspace: origin, TargetWorkspace: target,
		ConversationID: conv, Consented: consented,
	}, now)
}

func TestFollow_ABoundRowIsReadByItsIdentityFromAnyWorkspace(t *testing.T) {
	repo := scopeRepo(t, t.TempDir())
	unrelated := scopeRepo(t, t.TempDir())
	wt := scopeWorktree(t, filepath.Join(repo, ".git"), "wt", filepath.Join(t.TempDir(), "wt"))
	g := openScopeGlobal(t)
	now := time.Now()
	if _, err := putBound(t, g, repo, repo, "", false, now); err != nil {
		t.Fatal(err)
	}
	sendFrom(t, g, repo, repo, "unbound to alice", now) // a name-only row, aimed at repo

	for _, ws := range []string{repo, wt, unrelated, t.TempDir()} {
		alice := Claimant{Name: "alice", ID: "sess-alice", Workspace: ws}
		got := countsFor(t, g, alice, now)
		want := 1 // the bound row, from anywhere
		if ws == repo {
			want = 2 // plus the unbound row, aimed at repo, which its family reads without consent
		}
		if got != (readerCounts{1, want, want, want, want}) {
			t.Errorf("alice pinned at %s: %+v, want %d on every read", ws, got, want)
		}
	}

	// The identity is the gate: a session answering to the name, anywhere, with
	// consent or without, never reads the bound row.
	for _, who := range []Claimant{
		{Name: "alice", ID: "sess-impostor", Workspace: unrelated},
		{Name: "alice", ID: "sess-impostor", Workspace: unrelated, CrossProject: true},
		{Name: "carol", ID: "sess-carol", Workspace: repo},
	} {
		rows, err := g.ClaimableNotes(context.Background(), who, now, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if r.AddresseeID != "" {
				t.Errorf("%+v read a row bound to %s", who, r.AddresseeID)
			}
		}
	}
}

func TestFollow_ABoundRowIsAdmittedOnlyBySameProjectConsentOrItsThread(t *testing.T) {
	repo := scopeRepo(t, t.TempDir())
	unrelated := scopeRepo(t, t.TempDir())
	wt := scopeWorktree(t, filepath.Join(repo, ".git"), "wt", filepath.Join(t.TempDir(), "wt"))
	now := time.Now()

	cases := []struct {
		name      string
		origin    string
		target    string
		consented bool
		wantErr   error
	}{
		{"one workspace", repo, repo, false, nil},
		{"a worktree of the same repository", repo, wt, false, nil},
		{"an unrelated repository that consented", repo, unrelated, true, nil},
		{"an unrelated repository without consent", repo, unrelated, false, ErrNotAdmitted},
		{"two plain directories without consent", t.TempDir(), t.TempDir(), false, ErrNotAdmitted},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := openScopeGlobal(t)
			if _, err := putBound(t, g, c.origin, c.target, "", c.consented, now); !errors.Is(err, c.wantErr) {
				t.Fatalf("PutNote = %v, want %v", err, c.wantErr)
			}
		})
	}

	// A reply in a thread is admitted across a project boundary only to someone
	// already IN the thread.
	g := openScopeGlobal(t)
	conv, err := g.PutNote(context.Background(), NoteInput{
		AuthorSession: "alice", AuthorID: "sess-alice", Body: "opening", Addressee: "bob",
		AddresseeID: "sess-bob", TTL: time.Hour, OriginWorkspace: repo, TargetWorkspace: repo,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	// alice moved to an unrelated repository; bob answers her there.
	if _, err := putBound(t, g, repo, unrelated, conv, false, now); err != nil {
		t.Fatalf("a reply to a participant of the thread was refused: %v", err)
	}
	// bob may not use the same thread to reach somebody who was never in it.
	_, err = g.PutNote(context.Background(), NoteInput{
		AuthorSession: "bob", AuthorID: "sess-bob", Body: "to a stranger", Addressee: "dan",
		AddresseeID: "sess-dan", TTL: time.Hour, OriginWorkspace: repo, TargetWorkspace: unrelated,
		ConversationID: conv,
	}, now)
	if !errors.Is(err, ErrNotAdmitted) {
		t.Fatalf("a thread reply to a non-participant across projects = %v, want ErrNotAdmitted", err)
	}
	// And an outsider cannot write into the thread at all.
	_, err = g.PutNote(context.Background(), NoteInput{
		AuthorSession: "eve", AuthorID: "sess-eve", Body: "intruding", Addressee: "alice",
		AddresseeID: "sess-alice", TTL: time.Hour, OriginWorkspace: unrelated, TargetWorkspace: unrelated,
		ConversationID: conv,
	}, now)
	if !errors.Is(err, ErrNotAParticipant) {
		t.Fatalf("an outsider writing into the thread = %v, want ErrNotAParticipant", err)
	}
}

func TestFollow_AThreadIsVisibleToItsParticipantsByIdentityOnly(t *testing.T) {
	repo := scopeRepo(t, t.TempDir())
	unrelated := scopeRepo(t, t.TempDir())
	g := openScopeGlobal(t)
	now := time.Now()
	conv, err := putBound(t, g, repo, repo, "", false, now)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, c := range []struct {
		who  Claimant
		want int
	}{
		{Claimant{Name: "alice", ID: "sess-alice", Workspace: unrelated}, 1},                               // the addressee, moved away
		{Claimant{Name: "bob", ID: "sess-bob", Workspace: unrelated}, 1},                                   // the author, moved away
		{Claimant{Name: "x", ID: "sess-x", InheritedIDs: []string{"sess-alice"}, Workspace: unrelated}, 1}, // alice's provable heir
		{Claimant{Name: "alice", ID: "sess-impostor", Workspace: unrelated}, 0},                            // a name is not an identity
		{Claimant{Name: "carol", ID: "sess-carol", Workspace: unrelated}, 0},                               // a stranger
		{Claimant{Name: "carol", ID: "sess-carol", Workspace: unrelated, CrossProject: true}, 0},           // consent to receive is not a licence to read (PR #742 review)
		{Claimant{Name: "carol", ID: "sess-carol", Workspace: repo}, 1},                                    // positive control: its family still sees it
	} {
		rows, err := g.ConversationFor(ctx, conv, c.who, now)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != c.want {
			t.Errorf("%+v sees %d rows of the thread, want %d", c.who, len(rows), c.want)
		}
	}
}

// TestFollow_AThreadAdmissionNeedsTheAuthorByIdentity: when a bound note is
// admitted across a project boundary only because it answers a thread, BOTH ends
// must be in that thread by identity. A session that merely answers to a name an
// unbound row once named must not ride that thread into another project.
func TestFollow_AThreadAdmissionNeedsTheAuthorByIdentity(t *testing.T) {
	repo := scopeRepo(t, t.TempDir())
	other := scopeRepo(t, t.TempDir())
	g := openScopeGlobal(t)
	ctx, now := context.Background(), time.Now()
	// alice wrote to "bob" by name only: bob was not live, so the row is unbound.
	conv, err := g.PutNote(ctx, NoteInput{
		AuthorSession: "alice", AuthorID: "sess-alice", Body: "to bob, by name", Addressee: "bob",
		TTL: time.Hour, OriginWorkspace: repo, TargetWorkspace: other,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	reply := NoteInput{
		AuthorSession: "bob", AuthorID: "sess-whoever-is-called-bob", Body: "riding the thread", Addressee: "alice",
		AddresseeID: "sess-alice", ConversationID: conv, TTL: time.Hour, OriginWorkspace: other, TargetWorkspace: repo,
	}
	if _, err := g.PutNote(ctx, reply, now); !errors.Is(err, ErrNotAParticipant) {
		t.Fatalf("a name-only author admitted by thread across projects = %v, want ErrNotAParticipant", err)
	}
	// Membership proven only by name in the other store does not stand in for it.
	local, _ := openTestStore(t)
	localConv, err := local.PutNote(ctx, NoteInput{
		AuthorSession: "alice", AuthorID: "sess-alice", Body: "x", Addressee: "bob", TTL: time.Hour,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	probe := reply
	probe.ConversationID = localConv
	prior, err := local.ThreadPrior(ctx, probe, now)
	if err != nil || !prior.AuthorMember || prior.AuthorIdentity {
		t.Fatalf("ThreadPrior = %+v, err %v; want a member by name, not by identity", prior, err)
	}
	reply.Prior = prior
	if _, err := g.PutNote(ctx, reply, now); !errors.Is(err, ErrNotAParticipant) {
		t.Fatalf("a name-only prior admitted by thread across projects = %v, want ErrNotAParticipant", err)
	}
	reply.Prior = ThreadPrior{}
	// Positive control: the same reply from an identity the thread records.
	reply.AuthorID, reply.Body = "sess-alice-heir", "from a provable heir"
	reply.AuthorInheritedIDs = []string{"sess-alice"}
	reply.AddresseeID, reply.Addressee = "sess-alice", "alice"
	if _, err := g.PutNote(ctx, reply, now); err != nil {
		t.Fatalf("control: an author in the thread by identity was refused: %v", err)
	}
}

// TestFollow_AnUnplacedBoundNoteIsAdmittedOnlyByItsThread: a bound note with no
// target workspace — a recipient nobody could place — is never treated as same
// project. It needs a thread its addressee is in.
func TestFollow_AnUnplacedBoundNoteIsAdmittedOnlyByItsThread(t *testing.T) {
	repo := scopeRepo(t, t.TempDir())
	g := openScopeGlobal(t)
	ctx, now := context.Background(), time.Now()
	unplaced := NoteInput{
		AuthorSession: "bob", AuthorID: "sess-bob", Body: "to wherever alice is", Addressee: "alice",
		AddresseeID: "sess-alice", TTL: time.Hour, OriginWorkspace: repo,
	}
	if _, err := g.PutNote(ctx, unplaced, now); !errors.Is(err, ErrNotAdmitted) {
		t.Fatalf("an unplaced bound note outside a thread = %v, want ErrNotAdmitted", err)
	}
	unbound := unplaced
	unbound.AddresseeID = ""
	if _, err := g.PutNote(ctx, unbound, now); err == nil {
		t.Fatal("an unbound daemon-level note with no target workspace was accepted")
	}
	conv, err := putBound(t, g, repo, repo, "", false, now) // bob -> alice, so alice is in it
	if err != nil {
		t.Fatal(err)
	}
	unplaced.ConversationID = conv
	if _, err := g.PutNote(ctx, unplaced, now); err != nil {
		t.Fatalf("an unplaced reply to a participant of its thread was refused: %v", err)
	}
	stranger := unplaced
	stranger.AddresseeID, stranger.Addressee = "sess-dan", "dan"
	if _, err := g.PutNote(ctx, stranger, now); !errors.Is(err, ErrNotAdmitted) {
		t.Fatalf("an unplaced reply to a non-participant = %v, want ErrNotAdmitted", err)
	}
}

// legacyInsert is the INSERT a plumb from before mail followed the agent wrote, frozen here as
// text rather than calling PutNote: the compatibility claim is about rows an
// OLDER binary put on disk, so the oracle must not move with the code under
// test. Schema v5 columns, the default namespace.
const legacyInsert = `INSERT INTO collab_rows (kind, author_session, author_id, body, path_globs,
	addressee, created_at, expires_at, conversation_id, origin_workspace,
	target_workspace, addressee_id, origin_git_common_dir, namespace)
	VALUES ('note', ?, ?, ?, '', ?, ?, ?, ?, ?, ?, ?, ?, '')`

func TestFollow_RowsAnOlderPlumbWroteStayReadable(t *testing.T) {
	repo := scopeRepo(t, t.TempDir())
	other := scopeRepo(t, t.TempDir())
	unrelated := scopeRepo(t, t.TempDir())
	g := openScopeGlobal(t)
	local, ws := openTestStore(t)
	now := time.Now()
	created, expires := now.Add(-time.Minute).UnixNano(), now.Add(time.Hour).UnixNano()
	legacy := func(s *Store, body, addrID, origin, target, stamp string) {
		t.Helper()
		if _, err := s.db.Exec(legacyInsert, "bob", "sess-bob", body, "alice", created, expires,
			"conv-"+body, origin, target, addrID, stamp); err != nil {
			t.Fatal(err)
		}
	}
	// An old cross-project note bound to alice, an old cross-project note to her
	// name alone, and an old same-workspace note in a workspace's own store.
	legacy(g, "old bound", "sess-alice", other, repo, stampOrigin(other))
	legacy(g, "old unbound", "", other, repo, stampOrigin(other))
	legacy(local, "old local", "sess-alice", "", "", "")

	bodies := func(s *Store, who Claimant) []string {
		t.Helper()
		rows, err := s.ClaimableNotes(context.Background(), who, now, 0)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]string, 0, len(rows))
		for _, r := range rows {
			out = append(out, r.Body)
		}
		return out
	}
	alice := Claimant{Name: "alice", ID: "sess-alice", Workspace: repo}
	if got := bodies(g, alice); len(got) != 1 || got[0] != "old bound" {
		t.Errorf("alice at the old target without consent reads %v; want the bound row only", got)
	}
	alice.CrossProject = true
	if got := bodies(g, alice); len(got) != 2 {
		t.Errorf("alice at the old target with consent reads %v; want both old rows", got)
	}
	away := Claimant{Name: "alice", ID: "sess-alice", Workspace: unrelated}
	if got := bodies(g, away); len(got) != 1 || got[0] != "old bound" {
		t.Errorf("alice pinned elsewhere reads %v; want the old bound row, which now follows her", got)
	}
	impostor := Claimant{Name: "alice", ID: "sess-impostor", Workspace: repo, CrossProject: true}
	if got := bodies(g, impostor); len(got) != 1 || got[0] != "old unbound" {
		t.Errorf("a session that only answers to the name reads %v; want the unbound row alone", got)
	}
	// The workspace store's old row is read where it always was.
	if got := bodies(local, Claimant{Name: "alice", ID: "sess-alice", Workspace: ws}); len(got) != 1 || got[0] != "old local" {
		t.Errorf("the old same-workspace row reads %v at its workspace", got)
	}
}
