package cli

import (
	"slices"
	"testing"

	"github.com/plumbkit/plumb/internal/config"
)

// TestGlobalConfigReconciler_ReachesThePool pins the daemon's wiring: a global
// config change reaches the language-server pool.
func TestGlobalConfigReconciler_ReachesThePool(t *testing.T) {
	p, cfg := sleepingPool(t)
	topo := newTopologyPool(cfg.Topology)
	t.Cleanup(topo.StopAll)
	next := cfg
	g := cfg.LSP["go"]
	g.Args = []string{"33"}
	next.LSP = map[string]config.LSPConfig{"go": g, "python": cfg.LSP["python"]}
	globalConfigReconciler(config.NewStore(cfg), topo, p)(next)
	if got := p.BaseConfig().LSP["go"].Args; !slices.Equal(got, []string{"33"}) {
		t.Fatalf("the pool did not adopt the new [lsp.go] config: args %v", got)
	}
}
