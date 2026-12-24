package cli

// conn_canonicalroot_test.go — the workspace root is stored canonicalised
// (issue #263).
//
// Roots used to be stored exactly as reported, so two sessions on ONE project
// reached by different path spellings — the everyday macOS /tmp → /private/tmp
// firmlink, a checkout under a symlinked parent, a $TMPDIR scratch project —
// disagreed about where they were. The visible damage was in the mailbox:
// leave_note compared the two roots textually, concluded the peer sitting in the
// same directory was in another project, routed the message to the daemon-level
// cross-project store, and delivery dropped it unread because cross_project is
// off by default. The sender was then told the recipient "is pinned to
// /private/tmp/myproj" — about a peer in the same folder.
//
// These tests work on a deliberately built alias rather than the platform's own,
// so they mean the same thing on Linux (where /tmp is a real directory) as on macOS.

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/testkit"
)

// TestCanonicalRoot_AliasedAttachPinsTheRealRoot is the base case: whichever
// spelling the client reports, the pin holds the resolved one.
func TestCanonicalRoot_AliasedAttachPinsTheRealRoot(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	realRoot, alias := testkit.AliasedWorkspace(t)

	s := newConnSession(context.Background(), detectTestPool(), nil, config.NewStore(config.Defaults()), nil, nil, newSharedBudgets())
	defer s.close()
	s.attachWorkspace(context.Background(), "file://"+alias)

	if got := s.workspace(); got != realRoot {
		t.Errorf("pin = %q, want the resolved root %q", got, realRoot)
	}
	if got := sessionFolder(t, s.sessID); got != realRoot {
		t.Errorf("session registry Folder = %q, want %q — the registry and the pin are "+
			"compared against each other, so both must be canonicalised or the mismatch just moves", got, realRoot)
	}
}

// TestCanonicalRoot_TwoSessionsOneProjectAgree is issue #263 itself. Two
// connections attach to the same directory by different spellings; every
// same-project test downstream is a comparison of these two values, so they must
// be one string.
func TestCanonicalRoot_TwoSessionsOneProjectAgree(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	realRoot, alias := testkit.AliasedWorkspace(t)
	store := config.NewStore(config.Defaults())

	a := newConnSession(context.Background(), detectTestPool(), nil, store, nil, nil, newSharedBudgets())
	defer a.close()
	a.attachWorkspace(context.Background(), "file://"+realRoot)

	b := newConnSession(context.Background(), detectTestPool(), nil, store, nil, nil, newSharedBudgets())
	defer b.close()
	b.attachWorkspace(context.Background(), "file://"+alias)

	if a.workspace() != b.workspace() {
		t.Fatalf("two sessions in ONE project disagree about where they are: %q vs %q — "+
			"leave_note routes this as cross-project and delivery silently drops it",
			a.workspace(), b.workspace())
	}
	// What the mailbox actually compares: the sender's own root against the peer's
	// registered Folder.
	if got := sessionFolder(t, b.sessID); got != a.workspace() {
		t.Errorf("peer Folder %q != sender root %q", got, a.workspace())
	}
}

// TestCanonicalRoot_AliasedRepinIsANoOpNotAStickyRefusal is the second
// user-visible consequence. The sticky-pin guard (issue #182) refuses a live
// session_start that moves an explicit pin to a DIFFERENT root. With roots stored
// verbatim, naming the project you are already pinned to by its other spelling
// looked like a different root — so a legitimate, redundant session_start was
// refused as a peer trying to steal the pin, and the caller was told to retry
// with force: true to "switch projects" it was never leaving.
func TestCanonicalRoot_AliasedRepinIsANoOpNotAStickyRefusal(t *testing.T) {
	store, ss := newOriginStore(t)
	realRoot, alias := testkit.AliasedWorkspace(t)

	s := newPersistSession(t, store, ss, "proxyX")
	defer s.close()
	if _, err := s.repinWorkspace(context.Background(), realRoot, "", false, false); err != nil {
		t.Fatalf("first explicit pin: %v", err)
	}

	rootRep, err := s.repinWorkspace(context.Background(), alias, "", false, false)
	root := rootRep.Root
	if err != nil {
		t.Fatalf("re-pinning to the SAME project by its other spelling must be a no-op, "+
			"not a sticky-pin refusal: %v", err)
	}
	if root != realRoot {
		t.Errorf("resolved root = %q, want %q", root, realRoot)
	}
	if got := s.workspace(); got != realRoot {
		t.Errorf("pin = %q, want %q", got, realRoot)
	}
}

// TestCanonicalRoot_SyntheticRootIsCanonicalised covers the other root-producing
// path: a MARKERLESS folder, which Detect refuses and SynthesiseRoot turns into
// its own workspace. Issue #182's contract is explicit that an explicit pin must
// not behave differently for want of a .git or language marker, so this root
// needs the same treatment. Driven through repinWorkspace rather than
// attachSynthetic directly, so it exercises the path production actually takes.
func TestCanonicalRoot_SyntheticRootIsCanonicalised(t *testing.T) {
	store, ss := newOriginStore(t)
	base := testkit.TempDir(t)
	realRoot := filepath.Join(base, "real", "bare")
	testkit.Mkdir(t, realRoot)
	if err := os.Symlink(filepath.Join(base, "real"), filepath.Join(base, "alias")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	alias := filepath.Join(base, "alias", "bare")

	s := newPersistSession(t, store, ss, "proxySynth")
	defer s.close()
	rootRep, err := s.repinWorkspace(context.Background(), alias, "", false, false)
	root := rootRep.Root
	if err != nil {
		t.Fatalf("explicit pin on a markerless folder: %v", err)
	}
	if root != realRoot {
		t.Errorf("resolved synthetic root = %q, want %q", root, realRoot)
	}
	if got := s.workspace(); got != realRoot {
		t.Errorf("synthetic pin = %q, want the resolved root %q", got, realRoot)
	}
}

// TestCanonicalRoot_HintRelPathAcceptsAnAliasedPath is the regression guard for
// the trap in canonicalising the root, found by adversarial review after the
// first version of this change was already "done".
//
// Canonicalising the root fixes the consumers fed BY the pool. It does nothing
// for the consumers that compare the root against a path the AGENT supplies —
// and it makes those deterministically wrong, because one side is now always
// resolved while the other is whatever spelling the client knows. hintRelPath is
// the worst of them: filepath.Rel returns a "../…" escape, hintRelPath returns
// "", and memory hint injection stops firing for the whole project. No error, no
// log — the feature just goes quiet. Same shape in relevant_memories (which then
// contradicts the boundary guard that just admitted the path), episodicRelPath,
// peerArea and workspace_sessions.
func TestCanonicalRoot_HintRelPathAcceptsAnAliasedPath(t *testing.T) {
	realRoot, alias := testkit.AliasedWorkspace(t)
	testkit.Mkdir(t, filepath.Join(realRoot, "internal", "auth"))

	args := []byte(`{"file_path":"` + filepath.Join(alias, "internal", "auth", "a.go") + `"}`)
	if got := hintRelPath(realRoot, args); got != "internal/auth/a.go" {
		t.Fatalf("hintRelPath = %q, want %q — a file named by the project's other "+
			"spelling must still match path-scoped memories", got, "internal/auth/a.go")
	}

	// The widening must not admit a path that is genuinely elsewhere.
	outside := []byte(`{"file_path":"` + filepath.Join(testkit.TempDir(t), "x.go") + `"}`)
	if got := hintRelPath(realRoot, outside); got != "" {
		t.Errorf("a path outside the workspace must not hint; got %q", got)
	}
}

// TestCanonicalRoot_NonexistentRootStillPins is the fail-soft half of the
// contract. Canonicalisation is best effort: a root that does not exist must
// still pin, and pin to the spelling the caller named, because a session that
// refuses to attach is strictly worse than one attached un-canonicalised. Driven
// through repinWorkspace so the pool — which is what canonicalises — is in the
// loop; calling attachSynthetic directly would assert nothing.
func TestCanonicalRoot_NonexistentRootStillPins(t *testing.T) {
	store, ss := newOriginStore(t)
	missing := filepath.Join(testkit.TempDir(t), "never", "created")

	s := newPersistSession(t, store, ss, "proxyMissing")
	defer s.close()
	rootRep, err := s.repinWorkspace(context.Background(), missing, "", false, false)
	root := rootRep.Root
	if err != nil {
		t.Fatalf("a nonexistent root must still pin: %v", err)
	}
	if root != missing {
		t.Errorf("resolved root = %q, want %q — an unresolvable tail must come back unchanged", root, missing)
	}
	if got := s.workspace(); got != missing {
		t.Errorf("pin = %q, want %q", got, missing)
	}
}
