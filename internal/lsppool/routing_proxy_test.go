package lsppool

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/lsptest"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
)

// setupTwoProjects creates two go.mod-rooted project directories under a
// shared tempdir. Returns (rootA, rootB).
//
// The base is canonicalised because pool.Detect's roots are (issue #263): route
// compares the root it detects for a file against the registered primaryRoot, so
// a fixture holding the /var spelling of a /private/var directory would make
// every routed call miss the primary and acquire a second language server for
// the same project — the production bug these roots stand in for.
func setupTwoProjects(t *testing.T) (string, string) {
	t.Helper()
	base := paths.Canonical(t.TempDir())
	a := filepath.Join(base, "projA")
	b := filepath.Join(base, "projB")
	for _, p := range []string{a, b} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "go.mod"), []byte("module test\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return a, b
}

// newTestPool constructs a Pool with Go enabled so Detect() can
// locate go.mod-rooted projects in tests.
func newTestPool() *Pool {
	return &Pool{
		entries: make(map[poolKey]*Entry),
		baseCtx: context.Background(),
		langs: []Language{
			{Name: "go", Config: config.LSPConfig{
				RootMarkers: []string{"go.mod"},
				Enabled:     true,
			}},
		},
	}
}

// installEntry mounts a lsptest.Client into the pool as if it had been acquired
// via the normal flow, so routing can dispatch to it.
func installEntry(pool *Pool, root string, client lsp.Client) {
	cp := &clientProxy{}
	cp.set(client)
	pool.entries[poolKey{root, "go"}] = &Entry{root: root, language: "go", Client: cp}
}

func TestRoutingProxy_RoutesByURI(t *testing.T) {
	rootA, rootB := setupTwoProjects(t)

	pool := newTestPool()
	clientA := &lsptest.Client{ID: "A"}
	clientB := &lsptest.Client{ID: "B"}
	installEntry(pool, rootA, clientA)
	installEntry(pool, rootB, clientB)

	rp := NewRoutingProxy(pool)
	rp.SetPrimary(rootA, "go", pool.entries[poolKey{rootA, "go"}].Client)

	// Call against a file in project A → should land on clientA.
	_, _ = rp.Definition(context.Background(), protocol.DefinitionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: "file://" + filepath.Join(rootA, "main.go")},
	})
	// Call against a file in project B → should land on clientB.
	_, _ = rp.Definition(context.Background(), protocol.DefinitionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: "file://" + filepath.Join(rootB, "main.go")},
	})

	if len(clientA.Definitions) != 1 {
		t.Errorf("clientA: expected 1 Definition, got %d", len(clientA.Definitions))
	}
	if len(clientB.Definitions) != 1 {
		t.Errorf("clientB: expected 1 Definition, got %d", len(clientB.Definitions))
	}
}

func TestRoutingProxy_WorkspaceSymbolsUsesPrimary(t *testing.T) {
	rootA, _ := setupTwoProjects(t)

	pool := newTestPool()
	clientA := &lsptest.Client{ID: "A"}
	installEntry(pool, rootA, clientA)

	rp := NewRoutingProxy(pool)
	rp.SetPrimary(rootA, "go", pool.entries[poolKey{rootA, "go"}].Client)

	_, err := rp.WorkspaceSymbols(context.Background(), protocol.WorkspaceSymbolParams{Query: "Foo"})
	if err != nil {
		t.Errorf("WorkspaceSymbols on primary should succeed, got %v", err)
	}
}

func TestRoutingProxy_NoPrimaryReturnsNotReady(t *testing.T) {
	pool := newTestPool()
	rp := NewRoutingProxy(pool)

	_, err := rp.WorkspaceSymbols(context.Background(), protocol.WorkspaceSymbolParams{})
	if err == nil {
		t.Error("expected error when no primary is set")
	}
}

// TestRoutingProxy_ResetPrimaryOverridesFirstWins guards the re-pin path:
// SetPrimary is first-wins (stable for the connection's lifetime), but a
// deliberate workspace switch must be able to repoint the primary. Without an
// overriding reset, LSP routing would stay welded to the original project even
// after session_start re-pins.
func TestRoutingProxy_ResetPrimaryOverridesFirstWins(t *testing.T) {
	rootA, rootB := setupTwoProjects(t)
	pool := newTestPool()
	clientA := &lsptest.Client{ID: "A"}
	clientB := &lsptest.Client{ID: "B"}
	installEntry(pool, rootA, clientA)
	installEntry(pool, rootB, clientB)

	rp := NewRoutingProxy(pool)
	rp.SetPrimary(rootA, "go", pool.entries[poolKey{rootA, "go"}].Client)
	// SetPrimary is first-wins: a second SetPrimary must not change the primary.
	rp.SetPrimary(rootB, "go", pool.entries[poolKey{rootB, "go"}].Client)
	if rp.primaryRoot != rootA {
		t.Fatalf("SetPrimary should be first-wins: got %s, want %s", rp.primaryRoot, rootA)
	}
	// ResetPrimary IS allowed to switch (deliberate re-pin).
	rp.ResetPrimary(rootB, "go", pool.entries[poolKey{rootB, "go"}].Client)
	if rp.primaryRoot != rootB {
		t.Fatalf("ResetPrimary should override first-wins: got %s, want %s", rp.primaryRoot, rootB)
	}
	c, _, err := rp.primaryClient(context.Background())
	if err != nil {
		t.Fatalf("primaryClient after reset: %v", err)
	}
	if c != clientB {
		t.Fatalf("primaryClient should be clientB after reset")
	}
}

// TestRoutingInvProxy_ResetPrimaryOverridesFirstWins mirrors the LSP-proxy test
// for the diagnostic-invalidator proxy.
func TestRoutingInvProxy_ResetPrimaryOverridesFirstWins(t *testing.T) {
	rootA, rootB := setupTwoProjects(t)
	pool := newTestPool()
	ri := NewRoutingInvProxy(pool)
	ri.SetPrimary(rootA, "go", nil)
	ri.SetPrimary(rootB, "go", nil) // first-wins: ignored
	if ri.primaryRoot != rootA {
		t.Fatalf("SetPrimary should be first-wins: got %s, want %s", ri.primaryRoot, rootA)
	}
	ri.ResetPrimary(rootB, "go", nil)
	if ri.primaryRoot != rootB {
		t.Fatalf("ResetPrimary should override first-wins: got %s, want %s", ri.primaryRoot, rootB)
	}
}

// TestRoutingProxy_PrimaryClientWakesHibernated proves the #3 fix: when the
// RoutingProxy's cached primary handle returns nil (the pinned entry was
// hibernated by the idle janitor / LRU eviction), primaryClient falls through to
// Acquire to wake it, mirroring route(), instead of returning the misleading
// "LSP server not yet ready". Here the pinned (root, "go") pool entry is
// reusable while the primary proxy handle is empty — Acquire's reuse path
// returns it. (The real process-restart path is covered by
// TestPool_HibernateAndWakeRestartsServer.)
func TestRoutingProxy_PrimaryClientWakesHibernated(t *testing.T) {
	rootA, _ := setupTwoProjects(t)

	pool := newTestPool()
	clientA := &lsptest.Client{ID: "A"}
	installEntry(pool, rootA, clientA) // pool entry is reusable (state poolActive)

	rp := NewRoutingProxy(pool)
	// An empty primary proxy stands in for the hibernated entry whose process
	// was stopped (get() == nil) while its pinned (root, language) slot survives.
	rp.SetPrimary(rootA, "go", &clientProxy{})

	if _, err := rp.WorkspaceSymbols(context.Background(), protocol.WorkspaceSymbolParams{Query: "Foo"}); err != nil {
		t.Fatalf("primaryClient should wake/reacquire the hibernated primary, got: %v", err)
	}
}
