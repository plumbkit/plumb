package cli

// routing_no_workspace_test.go — a caller whose workspace resolves to NOTHING
// is answered with nothing by the URI-less LSP queries. On a shared connection
// an anonymous caller, and a caller whose declaration was refused, resolve to
// no workspace; the routing proxies took "" to mean the connection's own
// project and answered with its symbols and diagnostics.

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/mcp"
)

const ownerTestAgent = "owner"

// ownerOrNothing is the shape workspaceFor has on a shared connection: the
// connection's owner works in the connection's root, a caller it cannot place
// works in no workspace.
func ownerOrNothing(connRoot string) func(context.Context) string {
	return func(ctx context.Context) string {
		if mcp.LogicalAgentFromCtx(ctx) == ownerTestAgent {
			return connRoot
		}
		return ""
	}
}

func TestRoutingInvProxy_ACallerWithNoWorkspaceGetsNoDiagnostics(t *testing.T) {
	connRoot := t.TempDir()
	pool := newTestPool()
	installEntry(pool, connRoot, &stubClient{id: "conn"})
	inv := newInv(t)
	pool.entries[poolKey{connRoot, "go"}].inv = inv
	connURI := "file://" + filepath.Join(connRoot, "c.go")
	pushDiag(t, inv, connURI, []protocol.Diagnostic{{Severity: protocol.SevError, Message: "conn err"}})

	ri := newRoutingInvProxy(pool)
	ri.setPrimary(connRoot, "go", inv)
	ri.setWorkspaceFn(ownerOrNothing(connRoot))

	if got := ri.AllDiagnosticsFor(context.Background()); len(got) != 0 {
		t.Errorf("a caller with no workspace was given the connection project's diagnostics: %v", got)
	}
	if got := ri.AllDiagnosticTimesFor(context.Background()); len(got) != 0 {
		t.Errorf("a caller with no workspace was given the connection project's diagnostic times: %v", got)
	}
	// Control: the connection's owner still gets its project's.
	if _, ok := ri.AllDiagnosticsFor(mcp.WithLogicalAgent(context.Background(), ownerTestAgent))[connURI]; !ok {
		t.Error("control: the connection's owner lost its own diagnostics")
	}
	// Control: an unwired proxy (no per-call workspace) answers as before.
	plain := newRoutingInvProxy(pool)
	plain.setPrimary(connRoot, "go", inv)
	if _, ok := plain.AllDiagnosticsFor(context.Background())[connURI]; !ok {
		t.Error("control: an unwired proxy lost the connection's diagnostics")
	}
}

func TestRoutingProxy_ACallerWithNoWorkspaceGetsNoSymbols(t *testing.T) {
	connRoot := t.TempDir()
	pool := newTestPool()
	installEntry(pool, connRoot, &stubClient{symbols: []protocol.SymbolInformation{
		stubSym("ConnFn", "file://"+filepath.Join(connRoot, "c.go")),
	}})
	rp := newRoutingProxy(pool)
	rp.setPrimary(connRoot, "go", pool.entries[poolKey{connRoot, "go"}].proxy)
	rp.setDiscovered(connRoot, nil)
	rp.setWorkspaceFn(ownerOrNothing(connRoot))

	got, err := rp.WorkspaceSymbols(context.Background(), protocol.WorkspaceSymbolParams{Query: "Fn"})
	if len(got) != 0 {
		t.Errorf("a caller with no workspace was given the connection project's symbols: %v (err %v)", stubSymNames(got), err)
	}
	// Control: the connection's owner still searches its project.
	own, err := rp.WorkspaceSymbols(mcp.WithLogicalAgent(context.Background(), ownerTestAgent), protocol.WorkspaceSymbolParams{Query: "Fn"})
	if err != nil || len(own) != 1 {
		t.Errorf("control: the connection's owner lost its own symbols: %v, %v", stubSymNames(own), err)
	}
}
