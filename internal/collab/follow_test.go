package collab

// follow_test.go pins the store's half of "mail follows the agent" (PLAN-574): a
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
