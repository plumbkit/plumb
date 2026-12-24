package lsppool

// routing_agent_workspace_test.go — URI-less queries must resolve the CALLING
// agent's workspace, not the connection's attach-time primary.
//
// The ctx-aware boundary guard (internal/cli/conn_agent_boundary_test.go) fixed which
// roots an LSP query may TOUCH. This pins the other half: which root a query
// with no URI argument SEARCHES. workspace_symbols and the whole-workspace
// diagnostics aggregate both used the connection's primary, so an agent pinned
// elsewhere was told its own symbols did not exist.

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/plumbkit/plumb/internal/lsp/lsptest"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/mcp"
)

const workspaceTestAgent = "agent-A"

// agentScopedWorkspace answers with the agent's root for the declared agent and
// the connection's root for the connection's own (unattributed) caller, the
// shape connSession.workspaceFor has. A caller it places nowhere is covered by
// routing_no_workspace_test.go.
func agentScopedWorkspace(connRoot, agentRoot string) func(context.Context) string {
	return func(ctx context.Context) string {
		if mcp.LogicalAgentFromCtx(ctx) == workspaceTestAgent {
			return agentRoot
		}
		return connRoot
	}
}

// TestRoutingProxy_WorkspaceSymbolsUsesTheAgentsRoot: a URI-less symbol query
// from a declared agent searches THAT agent's project. Before the fix it used
// the connection's primary, so a symbol the URI-scoped query finds was reported
// missing.
func TestRoutingProxy_WorkspaceSymbolsUsesTheAgentsRoot(t *testing.T) {
	connRoot, agentRoot := t.TempDir(), t.TempDir()
	pool := newTestPool()
	installEntry(pool, connRoot, &lsptest.Client{Symbols: []protocol.SymbolInformation{
		stubSym("ConnFn", "file://"+filepath.Join(connRoot, "c.go")),
	}})
	installEntry(pool, agentRoot, &lsptest.Client{Symbols: []protocol.SymbolInformation{
		stubSym("AgentFn", "file://"+filepath.Join(agentRoot, "a.go")),
	}})

	rp := NewRoutingProxy(pool)
	rp.SetPrimary(connRoot, "go", pool.entries[poolKey{connRoot, "go"}].Client)
	rp.SetDiscovered(connRoot, nil)
	rp.SetWorkspaceFn(agentScopedWorkspace(connRoot, agentRoot))

	agentCtx := mcp.WithLogicalAgent(context.Background(), workspaceTestAgent)
	got, err := rp.WorkspaceSymbols(agentCtx, protocol.WorkspaceSymbolParams{Query: "Fn"})
	if err != nil {
		t.Fatalf("WorkspaceSymbols as the agent: %v", err)
	}
	if names := stubSymNames(got); !slices.Equal(names, []string{"AgentFn"}) {
		t.Errorf("URI-less symbols = %v, want [AgentFn] — the query searched the connection root, not the agent's", names)
	}

	// An unattributed call keeps the connection's behaviour.
	base, err := rp.WorkspaceSymbols(context.Background(), protocol.WorkspaceSymbolParams{Query: "Fn"})
	if err != nil {
		t.Fatalf("WorkspaceSymbols unattributed: %v", err)
	}
	if names := stubSymNames(base); !slices.Equal(names, []string{"ConnFn"}) {
		t.Errorf("unattributed URI-less symbols = %v, want [ConnFn]", names)
	}
}

// What was last published is the calling agent's, and that of the owner of the file asked
// about when it is another project's.
func TestRoutingInvProxy_PublishedFor_IsTheAgentsAndTheFilesOwners(t *testing.T) {
	connRoot, agentRoot := setupTwoProjects(t)
	pool := newTestPool()
	installEntry(pool, connRoot, &lsptest.Client{ID: "conn"})
	installEntry(pool, agentRoot, &lsptest.Client{ID: "agent"})
	invConn, invAgent := newInv(t), newInv(t)
	pool.entries[poolKey{connRoot, "go"}].Diagnostics = invConn
	pool.entries[poolKey{agentRoot, "go"}].Diagnostics = invAgent
	connURI, agentURI := "file://"+filepath.Join(connRoot, "c.go"), "file://"+filepath.Join(agentRoot, "a.go")
	connOther := "file://" + filepath.Join(connRoot, "other.go")
	pushDiag(t, invConn, connURI, []protocol.Diagnostic{{Message: "conn err"}})
	pushDiag(t, invConn, connOther, []protocol.Diagnostic{{Message: "conn err"}})
	pushDiag(t, invAgent, agentURI, []protocol.Diagnostic{{Message: "agent err"}})
	ri := NewRoutingInvProxy(pool)
	ri.SetPrimary(connRoot, "go", invConn)
	ri.SetWorkspaceFn(agentScopedWorkspace(connRoot, agentRoot))
	agentCtx := mcp.WithLogicalAgent(context.Background(), workspaceTestAgent)

	for _, c := range []struct {
		name        string
		ctx         context.Context
		uri         string
		conn, agent bool
	}{
		{"the agent on its own file", agentCtx, agentURI, false, true},
		{"the agent on the other project's file", agentCtx, connURI, true, true},
		{"an unattributed call", context.Background(), connURI, true, false},
	} {
		published := ri.PublishedFor(c.ctx, c.uri)
		_, conn := published[connURI]
		_, agent := published[agentURI]
		if _, other := published[connOther]; other && c.ctx == agentCtx {
			t.Errorf("%s: PublishedFor leaked a file of the connection's project", c.name)
		}
		if conn != c.conn || agent != c.agent {
			t.Errorf("%s: PublishedFor has conn=%v agent=%v, want %v and %v", c.name, conn, agent, c.conn, c.agent)
		}
	}
}

// TestRoutingInvProxy_AllDiagnosticsFor_UsesTheAgentsRoot: the whole-workspace
// diagnostics aggregate is scoped the same way, and an unattributed call still
// answers from the connection.
func TestRoutingInvProxy_AllDiagnosticsFor_UsesTheAgentsRoot(t *testing.T) {
	connRoot, agentRoot := t.TempDir(), t.TempDir()
	pool := newTestPool()
	installEntry(pool, connRoot, &lsptest.Client{ID: "conn"})
	installEntry(pool, agentRoot, &lsptest.Client{ID: "agent"})
	invConn, invAgent := newInv(t), newInv(t)
	pool.entries[poolKey{connRoot, "go"}].Diagnostics = invConn
	pool.entries[poolKey{agentRoot, "go"}].Diagnostics = invAgent

	connURI := "file://" + filepath.Join(connRoot, "c.go")
	agentURI := "file://" + filepath.Join(agentRoot, "a.go")
	pushDiag(t, invConn, connURI, []protocol.Diagnostic{{Severity: protocol.SevError, Message: "conn err"}})
	pushDiag(t, invAgent, agentURI, []protocol.Diagnostic{{Severity: protocol.SevError, Message: "agent err"}})

	ri := NewRoutingInvProxy(pool)
	ri.SetPrimary(connRoot, "go", invConn)
	ri.SetWorkspaceFn(agentScopedWorkspace(connRoot, agentRoot))

	agentCtx := mcp.WithLogicalAgent(context.Background(), workspaceTestAgent)
	got := ri.AllDiagnosticsFor(agentCtx)
	if _, ok := got[agentURI]; !ok {
		t.Errorf("AllDiagnosticsFor missing the agent's own diagnostics: %v", got)
	}
	if _, ok := got[connURI]; ok {
		t.Errorf("AllDiagnosticsFor leaked the connection project's diagnostics: %v", got)
	}

	base := ri.AllDiagnosticsFor(context.Background())
	if _, ok := base[connURI]; !ok {
		t.Errorf("unattributed AllDiagnosticsFor lost the connection's diagnostics: %v", base)
	}
	if _, ok := base[agentURI]; ok {
		t.Errorf("unattributed AllDiagnosticsFor leaked the agent's diagnostics: %v", base)
	}
}
