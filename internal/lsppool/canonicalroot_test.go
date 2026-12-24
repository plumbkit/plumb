package lsppool

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/plumbkit/plumb/internal/lsp/lsptest"
	"github.com/plumbkit/plumb/internal/testkit"
)

// TestCanonicalRoot_DetectAgreesAcrossSpellings states the invariant directly at
// the layer that owns it: the pool answers "which project is this?" with one
// spelling, whichever way it was asked.
func TestCanonicalRoot_DetectAgreesAcrossSpellings(t *testing.T) {
	realRoot, alias := testkit.AliasedWorkspace(t)
	pool := detectTestPool()

	viaReal, _, err := pool.Detect(realRoot)
	if err != nil {
		t.Fatalf("Detect(real): %v", err)
	}
	viaAlias, _, err := pool.Detect(alias)
	if err != nil {
		t.Fatalf("Detect(alias): %v", err)
	}
	if viaReal != viaAlias {
		t.Fatalf("Detect disagrees across spellings of one project: %q vs %q", viaReal, viaAlias)
	}
	if viaAlias != realRoot {
		t.Errorf("Detect = %q, want %q", viaAlias, realRoot)
	}
}

// TestCanonicalRoot_AliasedURIRoutesToThePrimaryServer is the regression guard
// for the trap in this fix. RoutingProxy.route compares the root it detects for a
// file against the registered primaryRoot and, on a miss, acquires a SEPARATE
// language server for that root with pin=false — an entry the refcount path never
// reclaims, so it lives until the daemon exits. Canonicalising the session pin
// ALONE would therefore have traded a silently-dropped message for a permanently
// duplicated gopls, every time a client named a file in the project by the
// spelling it knows. Both sides have to come from the pool.
func TestCanonicalRoot_AliasedURIRoutesToThePrimaryServer(t *testing.T) {
	realRoot, alias := testkit.AliasedWorkspace(t)
	testkit.WriteFile(t, filepath.Join(realRoot, "go.mod"), "module test\n")

	pool := newTestPool()
	primary := &lsptest.Client{ID: "primary"}
	installEntry(pool, realRoot, primary)
	rp := NewRoutingProxy(pool)
	rp.SetPrimary(realRoot, "go", pool.entries[poolKey{realRoot, "go"}].Client)

	// The client names a file in the pinned project by the ALIASED spelling.
	got, _, err := rp.route(context.Background(), "file://"+filepath.Join(alias, "main.go"), false)
	if err != nil {
		t.Fatalf("route: %v", err)
	}
	if got != primary {
		t.Fatal("an aliased URI inside the pinned project routed away from the primary server; " +
			"it would acquire a second, never-reclaimed language server for the same project")
	}
}
