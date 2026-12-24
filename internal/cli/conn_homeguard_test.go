package cli

import (
	"context"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/sessionstate"
	"github.com/plumbkit/plumb/internal/testkit"
	"github.com/plumbkit/plumb/internal/tools"
)

// TestMaterialisePlumbDir_RefusesHome: auto_attach_persist must never mint the
// residue the detect guard exists to ignore. Even an explicit $HOME pin
// attaches for the session only — a machine-created ~/.plumb outlives the pin
// and would re-open the whole-home workspace for every later session.
func TestMaterialisePlumbDir_RefusesHome(t *testing.T) {
	home := testkit.TempDir(t)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	if err := materialisePlumbDir(home); err == nil {
		t.Fatal("materialisePlumbDir($HOME) succeeded; want a refusal")
	}
	if _, err := os.Stat(filepath.Join(home, ".plumb")); err == nil {
		t.Fatal("materialisePlumbDir($HOME) created ~/.plumb despite refusing")
	}

	// Control: an ordinary synthetic root still materialises.
	proj := filepath.Join(home, "scratch")
	testkit.Mkdir(t, proj)
	if err := materialisePlumbDir(proj); err != nil {
		t.Fatalf("materialisePlumbDir(%q): %v", proj, err)
	}
	if _, err := os.Stat(filepath.Join(proj, ".plumb")); err != nil {
		t.Fatalf("materialisePlumbDir(%q) did not create the marker: %v", proj, err)
	}
}

// TestAttachSynthetic_WideRootNeedsDeclaration exercises the guard through one
// of the three root-setting writers: an incidental (undeclared) seed at a
// directory containing the home directory must leave the session unattached.
func TestAttachSynthetic_WideRootNeedsDeclaration(t *testing.T) {
	u, err := user.Current()
	if err != nil || u.HomeDir == "" {
		t.Skipf("no user-database home: %v", err)
	}
	wide := filepath.Dir(u.HomeDir)
	if wide == "/" || wide == "." || wide == "" {
		t.Skipf("home %q sits at the filesystem root; no container to test", u.HomeDir)
	}
	store, ss := newOriginStore(t)
	s := newPersistSession(t, store, ss, "proxyX")

	s.attachSynthetic(context.Background(), wide, sessionstate.PinSourceUnknown, pinTriggerLive)
	if got := s.workspace(); got != "" {
		t.Fatalf("attachSynthetic pinned %q without a declaration — a root containing the home directory must leave the session unattached (issue #306)", got)
	}
}

// TestRepin_WideRootFromRootsRefusedKeepsPin exercises the re-pin writer: a
// roots-driven re-pin to a wide root is refused and the existing pin survives.
func TestRepin_WideRootFromRootsRefusedKeepsPin(t *testing.T) {
	u, err := user.Current()
	if err != nil || u.HomeDir == "" {
		t.Skipf("no user-database home: %v", err)
	}
	wide := filepath.Dir(u.HomeDir)
	if wide == "/" || wide == "." || wide == "" {
		t.Skipf("home %q sits at the filesystem root; no container to test", u.HomeDir)
	}
	store, ss := newOriginStore(t)
	rootA := testkit.TempDir(t)
	testkit.GitDir(t, rootA)
	s := newPersistSession(t, store, ss, "proxyX")
	s.attachWorkspace(context.Background(), "file://"+rootA)

	if _, err := s.repinWorkspaceFrom(context.Background(), wide, "", sessionstate.PinSourceRoots, pinTriggerLive, false); err == nil {
		t.Fatalf("a roots-driven re-pin to %q succeeded — a root containing the home directory must be refused without a declaration (issue #306)", wide)
	}
	if got := s.workspace(); got != rootA {
		t.Fatalf("the refused re-pin moved the pin anyway: got %q, want %q", got, rootA)
	}
}

// TestMaterialisePlumbDir_RefusesContainerOfHome is the containment half of
// the residue guard: an auto_attach_persist .plumb minted at a CONTAINER of
// the home directory would make Detect succeed there for every later session
// with no declaration — the same standing-capture shape the identity refusal
// blocks at $HOME itself.
func TestMaterialisePlumbDir_RefusesContainerOfHome(t *testing.T) {
	u, err := user.Current()
	if err != nil || u.HomeDir == "" {
		t.Skipf("no user-database home: %v", err)
	}
	wide := filepath.Dir(u.HomeDir)
	if wide == "/" || wide == "." || wide == "" {
		t.Skipf("home %q sits at the filesystem root; no container to test", u.HomeDir)
	}
	if _, err := os.Stat(filepath.Join(wide, ".plumb")); err == nil {
		t.Skipf("%q already has a .plumb; refusing to test against it", wide)
	}

	if err := materialisePlumbDir(wide); err == nil {
		// A bug here mints a real marker at a real wide directory — undo it
		// before failing, or the test leaves the machine widened.
		_ = os.RemoveAll(filepath.Join(wide, ".plumb"))
		t.Fatalf("materialisePlumbDir(%q) succeeded — a container of the home directory must not become a workspace as a side effect (issue #306)", wide)
	} else if !strings.Contains(err.Error(), "must not become a plumb workspace") {
		// The refusal must be the GUARD's, not an incidental failure: on most
		// machines the user cannot write to a wide system directory, so a bare
		// EACCES would mask a missing guard while still returning an error —
		// exactly how this test passed green under mutation once.
		t.Fatalf("materialisePlumbDir(%q) failed, but not with the guard's refusal: %v", wide, err)
	}
	if _, err := os.Stat(filepath.Join(wide, ".plumb")); err == nil {
		t.Fatalf("materialisePlumbDir(%q) created the marker despite refusing", wide)
	}
}

// TestAttachWorkspace_HomeRootFromClientNeedsDeclaration pins the guard on the
// THIRD writer — the client roots/list attach path (attachWorkspacePinFrom) —
// which nothing else covered: deleting the guard there left the whole suite
// green (found by adversarial review). A client reporting $HOME as a root is
// not a declaration, even when $HOME carries a deliberate .plumb marker that
// lets Detect succeed there.
func TestAttachWorkspace_HomeRootFromClientNeedsDeclaration(t *testing.T) {
	home := testkit.TempDir(t)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	// A DELIBERATE marker at home — enough for Detect to succeed there, so the
	// attach reaches the root-setting writers at all.
	testkit.Mkdir(t, filepath.Join(home, ".plumb"))
	testkit.WriteFile(t, filepath.Join(home, ".plumb", "context.md"), "# declared\n")

	store, ss := newOriginStore(t)
	s := newPersistSession(t, store, ss, "proxyX")
	s.attachWorkspace(context.Background(), "file://"+home)
	if got := s.workspace(); got != "" {
		t.Fatalf("attachWorkspace pinned %q from a client-reported root — a reported home directory is not a declaration (issue #306)", got)
	}
}

// TestPolicyRebuild_SwappedRootLosesBoundary is the TOCTOU regression found by
// adversarial review: the writers guard the directory at attach time, but the
// pinned STRING is re-canonicalised on every policy rebuild (the config poll
// alone runs every 30 seconds). Replacing the pinned directory with a symlink
// to a home-containing one — no race needed, only write access to its parent —
// must not widen the boundary on the next rebuild: the session loses its
// policy entirely (fail closed) unless the pin was explicitly declared.
func TestPolicyRebuild_SwappedRootLosesBoundary(t *testing.T) {
	u, err := user.Current()
	if err != nil || u.HomeDir == "" {
		t.Skipf("no user-database home: %v", err)
	}
	wide := filepath.Dir(u.HomeDir)
	if wide == "/" || wide == "." || wide == "" {
		t.Skipf("home %q sits at the filesystem root; no container to test", u.HomeDir)
	}
	candidate := testkit.TempDir(t)

	store, ss := newOriginStore(t)
	s := newPersistSession(t, store, ss, "proxyX")
	s.attachSynthetic(context.Background(), candidate, sessionstate.PinSourceUnknown, pinTriggerLive)
	if got := s.workspace(); got != candidate {
		t.Fatalf("setup: workspace = %q, want %q", got, candidate)
	}
	if s.boundaryPolicy() == nil {
		t.Fatal("setup: the innocent candidate must have a policy before the swap")
	}

	// Swap the pinned directory for a symlink to a container of home.
	if err := os.Remove(candidate); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(wide, candidate); err != nil {
		t.Skipf("symlinks unsupported on this filesystem: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(candidate) })

	var rebuilt *tools.PathPolicy
	s.mutate(func(v *sessionView) {
		v.policy = s.buildPathPolicy(v)
		rebuilt = v.policy
	})
	if rebuilt != nil {
		t.Fatalf("a policy rebuild absorbed the swap: an undeclared session's boundary is now %q, which contains the home directory %q (issue #306)", wide, u.HomeDir)
	}

	// Control: the SAME root under a DECLARED pin keeps its boundary — the
	// issue #182 carve-out applies to rebuilds too.
	s.mutate(func(v *sessionView) {
		v.pinOrigin = sessionstate.PinSourceSessionStart
		v.policy = s.buildPathPolicy(v)
		rebuilt = v.policy
	})
	if rebuilt == nil {
		t.Fatal("a declared session_start pin must keep its boundary even when the root contains a home directory (issue #182)")
	}
}
