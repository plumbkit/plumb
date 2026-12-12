package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/session"
	"github.com/plumbkit/plumb/internal/sessionstate"
	"github.com/plumbkit/plumb/internal/tools"
)

// mustGitDir makes dir a git-rooted project so workspacePool.Detect resolves it
// with LanguageNone — no real LSP binary is needed for the re-pin tests.
func mustGitDir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestRepinWorkspace_RefusesARelativeWorkspace is the regression an independent
// review of #284 caught, where the two halves of the daemon disagreed about
// whether a relative path names a location.
//
// pool.detect resolves a relative seed against the daemon's working directory,
// so session_start({workspace: "."}) SUCCEEDED and pinned. Detect then returned
// that relative string unchanged — paths.Canonical refuses to anchor one — and
// NewPathPolicy dropped the very root that had just been detected, leaving a
// policy with ZERO roots that refused every path including the workspace's own
// files. The session was bricked, and the boundary error named the workspace as
// "." while telling the agent to re-pin to that project's root, which is exactly
// what it had done.
//
// It is refused at the pin instead. The daemon is shared between clients and its
// cwd belongs to whichever one started it, so "." from a client does not mean
// the directory the daemon would resolve — anchoring it pins a project nobody
// named. Failing closed with an explanation costs one corrected call; the
// alternative was a session that could not read its own workspace.
func TestRepinWorkspace_RefusesARelativeWorkspace(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	store := config.NewStore(config.Defaults())
	pool := detectTestPool()
	root := freshTempDir(t)
	mustGitDir(t, root)

	s := newConnSession(context.Background(), pool, nil, store, nil, nil, newSharedBudgets())
	defer s.close()

	// Run from inside a real project, so a daemon that DID anchor to its cwd
	// would find a plausible root and "succeed" — the failure mode under test.
	t.Chdir(root)

	for _, rel := range []string{".", "./", "sub", "a/../b"} {
		if _, err := s.repinWorkspace(context.Background(), rel, "", false, false); err == nil {
			t.Errorf("repinWorkspace(%q) was accepted; a relative workspace names no "+
				"directory and must be refused rather than resolved against the daemon's cwd", rel)
		}
	}

	// Control: the absolute form of the same directory still pins, so the refusal
	// is about the spelling and not a re-pin that has stopped working.
	if _, err := s.repinWorkspace(context.Background(), root, "", false, false); err != nil {
		t.Fatalf("control failed — an absolute re-pin was refused: %v", err)
	}
}

// TestBoundaryPolicy_RelativeRootNeverBricksTheSession is the second round of
// the same defect, and the reason the invariant now lives at the policy rather
// than at one pin.
//
// Refusing a relative workspace in repinWorkspaceFrom fixed the path the first
// review demonstrated and MOVED the brick: an independent re-review showed it
// still reachable through attachWorkspacePinFrom and attachSynthetic — i.e. via
// roots/list at initialize and on change, the serve proxy's cwd hint, and
// rehydratePin restoring a persisted markerless root. That last one is the
// upgrade path from a version that ACCEPTED relative workspaces and persisted
// them, so it is the likeliest of all to fire in the field.
//
// Guarding a fifth caller would have left the sixth. buildPathPolicy is where
// every one of them converges, so the assertion is on the OBSERVABLE property —
// a session never ends up unable to read its own workspace — rather than on any
// particular pin path refusing.
//
// ONE path is driven here, and that is stated rather than dressed up. Earlier
// drafts also drove attachWorkspace and repinWorkspace, and mutation testing
// showed both were PASSENGERS: attachWorkspace needs a URI shape this harness
// does not build so it never attached at all, and setting acquiredRoot directly
// does not rebuild the policy. Each "passed" under the mutation that removes the
// guard. rehydrate is the one that reproduces end to end — and it is also the
// one most likely to fire in the field, being the upgrade path from a version
// that accepted relative workspaces and persisted them. A subtest that cannot
// fail is worse than no subtest, because it is counted as coverage.
func TestBoundaryPolicy_RelativeRootNeverBricksTheSession(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	store := config.NewStore(config.Defaults())

	for _, tc := range []struct {
		name   string
		attach func(s *connSession, rel string)
	}{
		{"synthetic re-attach on rehydrate", func(s *connSession, rel string) {
			s.attachSynthetic(context.Background(), rel, sessionstate.PinSourceRoots, pinTriggerRestore)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A MARKERLESS relative directory, named the way a client actually
			// sends one. It has to be markerless: with a .git present, Detect
			// resolves and returns an absolute root, so the case never arises and
			// the subtest could not fail. An earlier draft used "." and two of the
			// three subtests were dead weight — one never attached at all.
			base := freshTempDir(t)
			proj := filepath.Join(base, "proj")
			if err := os.MkdirAll(proj, 0o755); err != nil {
				t.Fatal(err)
			}
			inside := filepath.Join(proj, "main.go")
			if err := os.WriteFile(inside, []byte("package main\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			// Run where the relative name resolves, so a daemon that anchored to
			// its own cwd would produce a plausible-looking root rather than an
			// obvious error — which is the failure under test.
			t.Chdir(base)

			s := newConnSession(context.Background(), detectTestPool(), nil, store, nil, nil, newSharedBudgets())
			defer s.close()
			tc.attach(s, "proj")

			err := s.checkBoundary(inside, tools.AccessRead)
			if err == nil {
				return // attached properly, or refused the relative root before pinning
			}
			// The session must never be left pinned to something that refuses its
			// OWN files. If a root was accepted at all, it has to work.
			if strings.Contains(err.Error(), "is in a different project") {
				t.Errorf("BRICKED: the session pinned a relative root and then refused a file "+
					"inside its own workspace:\n%v", err)
			}
		})
	}
}

// TestRepinWorkspace_RefusesInactiveLanguageOverride is the REVERSE of what this
// test asserted until the language override stopped failing silently.
//
// It used to pin "an inactive override is a no-op: detection wins, so a typo or
// an absent server never breaks the pin". That reasoning protects the pin and
// abandons the caller: an agent that asks for a language and is answered with a
// different one has no way to tell an honoured override from a discarded one,
// which is how a misdetected workspace stayed misdetected through an explicit
// correction. Reported from the field as "session_start(language=…) — ignored".
//
// The pin is still protected, just by refusing rather than by lying: a refused
// override leaves the workspace exactly where it was. detectTestPool has only
// go + python, so "swift" is inactive here.
func TestRepinWorkspace_RefusesInactiveLanguageOverride(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	store := config.NewStore(config.Defaults())
	pool := detectTestPool()
	root := freshTempDir(t)
	mustGitDir(t, root)

	s := newConnSession(context.Background(), pool, nil, store, nil, nil, newSharedBudgets())
	defer s.close()
	s.attachWorkspace(context.Background(), "file://"+root)
	before := s.view().acquiredLanguage

	_, err := s.repinWorkspace(context.Background(), root, "swift", false, false)
	if err == nil {
		t.Fatal("expected a refusal: swift is not active in this pool, so the override cannot be honoured")
	}
	if !strings.Contains(err.Error(), "swift") {
		t.Errorf("refusal %q should quote the language that was asked for", err)
	}
	if got := s.view().acquiredLanguage; got != before {
		t.Errorf("acquiredLanguage = %q, want it unchanged at %q — a refused override must not move the primary", got, before)
	}
	if got := s.workspace(); got != root {
		t.Errorf("workspace = %q, want it unchanged at %q — a refused override must not move the pin", got, root)
	}
}

// sessionFolder reads the persisted Folder for the session with the given ID.
func sessionFolder(t *testing.T, id string) string {
	t.Helper()
	infos, err := session.List()
	if err != nil {
		t.Fatalf("session.List: %v", err)
	}
	for _, info := range infos {
		if info.ID == id {
			return info.Folder
		}
	}
	t.Fatalf("session %s not found", id)
	return ""
}

// TestRepinWorkspace_SwitchesPinnedRoot is the regression test for the
// permanently-welded-connection bug: a connection pinned to project A must be
// able to switch to project B via an explicit re-pin, instead of staying locked
// to the first project it ever touched (the Claude Desktop reused-connection
// case). Verifies both the live acquiredRoot and the persisted session file.
//
// The workspace dirs use freshTempDir (not t.TempDir): the plumb repo sets
// GOTMPDIR=.testcache, so t.TempDir lands inside the source tree and Detect
// walks up to plumb's own go.mod. freshTempDir lands under /var/folders|/tmp,
// where the .git markers below are the nearest root (language "none", no LSP).
func TestRepinWorkspace_SwitchesPinnedRoot(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	store := config.NewStore(config.Defaults())
	pool := detectTestPool()

	rootA := freshTempDir(t)
	rootB := freshTempDir(t)
	mustGitDir(t, rootA)
	mustGitDir(t, rootB)

	s := newConnSession(context.Background(), pool, nil, store, nil, nil, newSharedBudgets())
	defer s.close()

	s.attachWorkspace(context.Background(), "file://"+rootA)
	if got := s.workspace(); got != rootA {
		t.Fatalf("attach: workspace = %s, want %s", got, rootA)
	}

	newRootRep, err := s.repinWorkspace(context.Background(), rootB, "", false, false)
	newRoot := newRootRep.Root
	if err != nil {
		t.Fatalf("repin: %v", err)
	}
	if newRoot != rootB || s.workspace() != rootB {
		t.Fatalf("repin: workspace = %s (returned %s), want %s", s.workspace(), newRoot, rootB)
	}
	if folder := sessionFolder(t, s.sessID); folder != rootB {
		t.Fatalf("session file Folder = %s, want %s", folder, rootB)
	}

	// Re-pinning to the already-pinned root is a no-op (no error, same root).
	againRep, err := s.repinWorkspace(context.Background(), rootB, "", false, false)
	again := againRep.Root
	if err != nil || again != rootB {
		t.Fatalf("no-op repin: returned %s, err %v; want %s, nil", again, err, rootB)
	}
}

// TestRepinWorkspace_MarkerlessFolderBecomesWorkspace covers the user's stated
// detection model: when an explicit folder has no .plumb/marker/.git anywhere
// above it, the folder itself becomes the workspace (via SynthesiseRoot) rather
// than the re-pin failing. freshTempDir is required so the folder is genuinely
// markerless (a t.TempDir would resolve to plumb's go.mod — see above).
func TestRepinWorkspace_MarkerlessFolderBecomesWorkspace(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	store := config.NewStore(config.Defaults())
	pool := detectTestPool()

	rootA := freshTempDir(t)
	mustGitDir(t, rootA)
	bare := freshTempDir(t) // no .git, no language marker, no go.mod ancestor

	s := newConnSession(context.Background(), pool, nil, store, nil, nil, newSharedBudgets())
	defer s.close()
	s.attachWorkspace(context.Background(), "file://"+rootA)

	newRootRep, err := s.repinWorkspace(context.Background(), bare, "", false, false)
	newRoot := newRootRep.Root
	if err != nil {
		t.Fatalf("repin to marker-less dir: %v", err)
	}
	if newRoot != bare || s.workspace() != bare {
		t.Fatalf("marker-less repin: workspace = %s (returned %s), want %s", s.workspace(), newRoot, bare)
	}

	// The session record must keep the Synthetic flag truthful for the
	// synthesised root — a re-pin used to hardcode it to false.
	infos, err := session.List()
	if err != nil {
		t.Fatalf("session.List: %v", err)
	}
	for _, info := range infos {
		if info.ID == s.sessID {
			if !info.Synthetic {
				t.Fatal("session record Synthetic = false after a marker-less re-pin, want true")
			}
			return
		}
	}
	t.Fatalf("session %s not found", s.sessID)
}

// TestRepinWorkspace_ResetsTrackers verifies a re-pin clears the per-session
// read/write tracking: paths plumb touched in project A must not carry over to
// project B, where plumb has written and read nothing yet (so B's dirty-guard
// and strict-mode read check start clean).
func TestRepinWorkspace_ResetsTrackers(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	store := config.NewStore(config.Defaults())
	pool := detectTestPool()

	rootA := freshTempDir(t)
	rootB := freshTempDir(t)
	mustGitDir(t, rootA)
	mustGitDir(t, rootB)

	s := newConnSession(context.Background(), pool, nil, store, nil, nil, newSharedBudgets())
	defer s.close()
	s.attachWorkspace(context.Background(), "file://"+rootA)

	writtenA := filepath.Join(rootA, "touched.go")
	readA := filepath.Join(rootA, "seen.go")
	s.writeTracker.Record(writtenA)
	s.readTracker.Record(readA, time.Now(), "")
	if !s.writeTracker.Wrote(writtenA) || s.readTracker.Mtime(readA).IsZero() {
		t.Fatal("precondition: tracker should hold the recorded paths before re-pin")
	}

	if _, err := s.repinWorkspace(context.Background(), rootB, "", false, false); err != nil {
		t.Fatalf("repin: %v", err)
	}
	if s.writeTracker.Wrote(writtenA) {
		t.Error("write tracker should be cleared on re-pin")
	}
	if !s.readTracker.Mtime(readA).IsZero() {
		t.Error("read tracker should be cleared on re-pin")
	}
}

// TestRepinWorkspace_KeepsOwnWritesInsideTheNewRoot is the other half of the reset
// above: a re-pin onto a directory INSIDE the old root (an agent that wrote into a
// worktree from the repository root, then pinned onto the worktree) leaves the
// files plumb wrote there recorded. Forgetting them made the dirty-guard refuse the
// agent's own work as uncommitted changes.
func TestRepinWorkspace_KeepsOwnWritesInsideTheNewRoot(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	store := config.NewStore(config.Defaults())
	pool := detectTestPool()

	rootA := freshTempDir(t)
	mustGitDir(t, rootA)
	worktree := filepath.Join(rootA, "wt")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGitDir(t, worktree)

	s := newConnSession(context.Background(), pool, nil, store, nil, nil, newSharedBudgets())
	defer s.close()
	s.attachWorkspace(context.Background(), "file://"+rootA)

	inside := filepath.Join(worktree, "mine.go")
	outside := filepath.Join(rootA, "elsewhere.go")
	s.writeTracker.Record(inside)
	s.writeTracker.Record(outside)

	if _, err := s.repinWorkspace(context.Background(), worktree, "", false, false); err != nil {
		t.Fatalf("repin: %v", err)
	}
	if !s.writeTracker.Wrote(inside) {
		t.Error("a file plumb wrote inside the new root must stay exempt from the dirty-guard")
	}
	if s.writeTracker.Wrote(outside) {
		t.Error("a write outside the new root must be forgotten")
	}
}

// TestOnRootsChanged_RepinsOnChange covers the roots/list_changed path: the
// first reported root pins the connection, a later *different* root re-pins it
// (an editor switching folders), and an empty root leaves the current pin
// untouched rather than tearing the workspace down.
func TestOnRootsChanged_RepinsOnChange(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	store := config.NewStore(config.Defaults())
	pool := detectTestPool()

	rootA := freshTempDir(t)
	rootB := freshTempDir(t)
	mustGitDir(t, rootA)
	mustGitDir(t, rootB)

	s := newConnSession(context.Background(), pool, nil, store, nil, nil, newSharedBudgets())
	defer s.close()

	// First report pins A (connection not yet attached).
	s.onRootsChanged(context.Background(), []string{"file://" + rootA})
	if got := s.workspace(); got != rootA {
		t.Fatalf("first roots change: workspace = %s, want %s", got, rootA)
	}

	// A genuinely different root re-pins to B.
	s.onRootsChanged(context.Background(), []string{"file://" + rootB})
	if got := s.workspace(); got != rootB {
		t.Fatalf("changed roots: workspace = %s, want %s", got, rootB)
	}

	// An empty root (client cannot satisfy roots/list) keeps the current pin.
	s.onRootsChanged(context.Background(), nil)
	if got := s.workspace(); got != rootB {
		t.Fatalf("empty roots change should keep pin: workspace = %s, want %s", got, rootB)
	}
}
