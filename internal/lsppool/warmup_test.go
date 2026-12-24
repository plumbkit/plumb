package lsppool

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/lsptest"
)

// TestWarmupFor covers the three states warmupFor distinguishes: no entry, a
// warming entry (nil proxy), and a ready entry.
func TestWarmupFor(t *testing.T) {
	p := &Pool{entries: make(map[poolKey]*Entry), baseCtx: context.Background()}

	if warming, _ := p.warmupFor("/x", "go"); warming {
		t.Fatal("expected not-warming for an absent entry")
	}

	e := &Entry{root: "/x", language: "go", Client: &clientProxy{}, startedAt: time.Now().Add(-3 * time.Second)}
	p.entries[poolKey{root: "/x", language: "go"}] = e
	warming, elapsed := p.warmupFor("/x", "go")
	if !warming {
		t.Fatal("expected warming for an entry whose proxy is still nil")
	}
	if elapsed < 2*time.Second {
		t.Fatalf("expected elapsed ~3s, got %s", elapsed)
	}

	e.Client.set(&lsptest.Client{})
	if warming, _ := p.warmupFor("/x", "go"); warming {
		t.Fatal("expected not-warming once the proxy is ready")
	}
}

// TestWarmingErr checks the warm-up error folds in elapsed time, the routed
// root, and a pointer to the tools that answer immediately — including the
// tree-sitter topology backup.
func TestWarmingErr(t *testing.T) {
	zero := warmingErr(0, "").Error()
	if !strings.Contains(zero, "not yet ready") || !strings.Contains(zero, "topology_search") {
		t.Fatalf("zero-elapsed message unexpected: %q", zero)
	}
	if !strings.Contains(zero, "tree-sitter") {
		t.Fatalf("zero-elapsed message must name the tree-sitter backup: %q", zero)
	}

	got := warmingErr(3400*time.Millisecond, "/proj").Error()
	if !strings.Contains(got, "still warming for /proj") {
		t.Fatalf("expected routed root in message: %q", got)
	}
	if !strings.Contains(got, "3s elapsed") {
		t.Fatalf("expected rounded elapsed in message: %q", got)
	}
	if !strings.Contains(got, "tree-sitter") || !strings.Contains(got, "move_symbol") {
		t.Fatalf("warming message must name the tree-sitter symbol-edit backup: %q", got)
	}
}

// TestGetOrErrCarriesGuidance pins the killed bare error: the hibernation-race
// path through clientProxy.getOrErr must route through warmingErr, so no code
// path emits a guidance-less "not yet ready".
func TestGetOrErrCarriesGuidance(t *testing.T) {
	_, err := (&clientProxy{}).getOrErr()
	if err == nil {
		t.Fatal("expected a not-ready error from an empty proxy")
	}
	msg := err.Error()
	if !strings.Contains(msg, "not yet ready") || !strings.Contains(msg, "tree-sitter") {
		t.Fatalf("getOrErr must carry the cold-LSP guidance, got: %q", msg)
	}
}

func TestRoundWarmElapsed(t *testing.T) {
	if got := roundWarmElapsed(450 * time.Millisecond); got != 500*time.Millisecond {
		t.Fatalf("sub-second rounding: got %s", got)
	}
	if got := roundWarmElapsed(3400 * time.Millisecond); got != 3*time.Second {
		t.Fatalf("multi-second rounding: got %s", got)
	}
}
