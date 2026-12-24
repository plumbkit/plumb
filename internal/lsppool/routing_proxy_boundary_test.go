package lsppool

import (
	"context"
	"errors"
	"testing"

	"github.com/plumbkit/plumb/internal/mcp"
)

// TestRoutingProxy_BoundaryGuardResolvesTheCallingAgent pins the plumbing: the
// guard installed on the proxy must be handed the per-call ctx, so the
// ctx-aware guard can resolve the calling agent. A ctx-less guard here is what
// made every LSP tool use the connection pin.
func TestRoutingProxy_BoundaryGuardResolvesTheCallingAgent(t *testing.T) {
	rp := NewRoutingProxy(nil)
	sentinel := errors.New("guard sentinel")
	var seen string
	rp.SetBoundaryGuard(func(ctx context.Context, _ string) error {
		seen = mcp.LogicalAgentFromCtx(ctx)
		return sentinel
	})

	_, _, err := rp.route(mcp.WithLogicalAgent(context.Background(), "agent-7"), "file:///w/x.go", false)
	if !errors.Is(err, sentinel) {
		t.Fatalf("route error = %v, want the guard's sentinel (the guard was not consulted)", err)
	}
	if seen != "agent-7" {
		t.Fatalf("guard saw logical agent %q, want agent-7 — the proxy dropped the identity and fell back to the connection pin", seen)
	}
}
