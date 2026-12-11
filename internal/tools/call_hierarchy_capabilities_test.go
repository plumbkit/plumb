package tools_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/tools"
	"github.com/plumbkit/plumb/internal/topology"
)

// One client can front several servers (the daemon's routing proxy routes by
// file), and its own Capabilities answers for the primary. The banner must follow
// the server that owns the file, so a Zig file in a Go workspace is not told it
// has call hierarchy because gopls does.
func TestCallHierarchyBanner_FollowsTheServerThatOwnsTheFile(t *testing.T) {
	store, uri := newCallGraphStore(t)
	primary := fixtureCaps(t, goplsFixture) // the client's own Capabilities: declares call hierarchy
	owner := fixtureCaps(t, zlsFixture)     // the server the file routes to: does not

	var askedFor string
	tool := tools.NewCallHierarchy(&mockLSP{caps: primary}, 0).
		WithTopologyFallback(func(context.Context) *topology.Store { return store }).
		WithCapabilities(func(_ context.Context, u string) *protocol.ServerCapabilities {
			askedFor = u
			return owner
		})
	args, _ := json.Marshal(map[string]any{"uri": uri, "line": 4, "character": 5, "direction": "both"})
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	requireContains(t, out, claimsNoOffer)
	requireAbsent(t, out, claimsNoSymbol)
	if askedFor != uri {
		t.Errorf("capabilities were looked up for %q, want the queried file %q", askedFor, uri)
	}
}

// A declared server that is still warming has not been given the chance to find
// anything: an empty answer then is not "no callable symbol".
func TestCallHierarchyBanner_WarmingServerMakesNoClaim(t *testing.T) {
	store, uri := newCallGraphStore(t)
	warming := func(string) (bool, time.Duration) { return true, 3 * time.Second }

	for _, tt := range []struct {
		name  string
		store *topology.Store
	}{{"reconstructed", store}, {"empty", nil}} {
		t.Run(tt.name, func(t *testing.T) {
			tool := tools.NewCallHierarchy(&mockLSP{caps: fixtureCaps(t, goplsFixture)}, 0).WithLSPWarmup(warming)
			if tt.store != nil {
				tool = tool.WithTopologyFallback(func(context.Context) *topology.Store { return tt.store })
			}
			args, _ := json.Marshal(map[string]any{"uri": uri, "line": 4, "character": 5, "direction": "both"})
			out, err := tool.Execute(context.Background(), args)
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			requireAbsent(t, out, claimsNoSymbol, claimsNoOffer, "declared absent", oldAbsentClaim)
		})
	}
}

// A request that failed is not an answer. A declared server whose prepare errored
// (a timeout, a crash) must not be reported as having found no callable symbol.
func TestCallHierarchyBanner_FailedRequestIsNotAnEmptyAnswer(t *testing.T) {
	store, uri := newCallGraphStore(t)
	m := &mockLSP{caps: fixtureCaps(t, goplsFixture), err: errors.New("connection reset")}
	tool := tools.NewCallHierarchy(m, 0).WithTopologyFallback(func(context.Context) *topology.Store { return store })
	args, _ := json.Marshal(map[string]any{"uri": uri, "line": 4, "character": 5, "direction": "both"})
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("the reconstruction should answer despite the failed request: %v", err)
	}
	requireContains(t, out, "reconstructed")
	requireAbsent(t, out, claimsNoSymbol, claimsNoOffer, oldAbsentClaim)

	// The declaration still stands when the request failed: a server that declared
	// no call hierarchy does not offer it, error or not.
	m = &mockLSP{caps: fixtureCaps(t, zlsFixture), err: errors.New("method not found")}
	tool = tools.NewCallHierarchy(m, 0).WithTopologyFallback(func(context.Context) *topology.Store { return store })
	out, err = tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	requireContains(t, out, claimsNoOffer)
}
