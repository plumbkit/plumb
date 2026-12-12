package cli

// conn_daemon_info_lsp_test.go — daemon_info's lsp row answers for the CALLER.
//
// The row was wired through a closure over the connection's accessors, so every
// caller on a shared `plumb serve` was shown the connection's primary language,
// its warm-up state, its diagnostics mode and the languages routed to it, even
// when that caller was pinned to another project. The registration guard cannot
// see inside a closure, so these go through the REAL registered tool.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/mcp"
)

// daemonInfoLSPRow runs the registered daemon_info as the caller in ctx and
// returns the "lsp:" row it printed, failing when there is none.
func daemonInfoLSPRow(t *testing.T, ctx context.Context, s *connSession) string {
	t.Helper()
	srv := mcp.New(mcp.ServerInfo{Name: "test", Version: "0"})
	s.daemonCensus = func() string { return testCensusRow }
	s.registerAllTools(srv, time.Now())
	tool, ok := srv.Lookup("daemon_info")
	if !ok {
		t.Fatal("daemon_info is not registered")
	}
	out, err := tool.Execute(ctx, nil)
	if err != nil {
		t.Fatalf("daemon_info: %v", err)
	}
	for _, line := range strings.Split(out, "\n") {
		if row, ok := strings.CutPrefix(line, "lsp:"); ok {
			return strings.TrimSpace(row)
		}
	}
	t.Fatalf("daemon_info printed no lsp row:\n%s", out)
	return ""
}

// TestDaemonInfo_LSPRowIsTheCallers is the leak and its controls. The connection
// sits on the main checkout, whose server is ready with pull diagnostics; a
// second agent is pinned to the worktree.
//
//   - The owner still sees its own row (the positive control: without it a row
//     that vanished for everyone would pass the other assertions).
//   - A caller whose own project has no server started is told none is attached,
//     not that the connection's is ready.
//   - A caller whose own server IS running is shown that server's state, which
//     proves the row is resolved for the caller rather than blanked.
//   - A call with no identity on the shared connection is told it is
//     unattributed, not that nothing is attached; a lone caller that merely holds
//     no workspace still reads "none attached" (the control for that).
func TestDaemonInfo_LSPRowIsTheCallers(t *testing.T) {
	const connectionRow = "ready (go, diagnostics: pull)"

	t.Run("the other project has no server started", func(t *testing.T) {
		c := newAgentLSPStateConn(t, onMain, inWorktree, onMain)
		if got := daemonInfoLSPRow(t, c.coord, c.s); got != connectionRow {
			t.Errorf("the owner's lsp row = %q, want its own %q", got, connectionRow)
		}
		got := daemonInfoLSPRow(t, c.subC, c.s)
		if got != "none attached" {
			t.Errorf("an agent pinned to another project is shown lsp row %q, want %q "+
				"(the connection's %q describes a different project)", got, "none attached", connectionRow)
		}
	})

	t.Run("the other project has its own server", func(t *testing.T) {
		c := newAgentLSPStateConn(t, onMain, inWorktree, onMain, inWorktree)
		if got := daemonInfoLSPRow(t, c.coord, c.s); got != connectionRow {
			t.Errorf("the owner's lsp row = %q, want its own %q", got, connectionRow)
		}
		got := daemonInfoLSPRow(t, c.subC, c.s)
		if !strings.HasPrefix(got, "warming (go") || strings.Contains(got, "pull") {
			t.Errorf("an agent pinned to the worktree is shown lsp row %q, want its own warming server, "+
				"not the connection's %q", got, connectionRow)
		}
	})

	// An unattributable caller has no project, so "none attached" would be a claim
	// about a server that is not its to describe; it is told why there is no row.
	t.Run("a caller with no identity on a shared connection is told it is unattributed", func(t *testing.T) {
		c := newAgentLSPStateConn(t, onMain, inWorktree, onMain)
		const want = "unknown (this call carries no agent identity)"
		if got := daemonInfoLSPRow(t, context.Background(), c.s); got != want {
			t.Errorf("an unattributable caller on a shared connection is shown lsp row %q, want %q", got, want)
		}
	})

	// The control for the case above: a caller that is not on a shared connection
	// and simply holds no workspace has an identity (the connection's own), so
	// the honest answer for it is still that nothing is attached.
	t.Run("a lone caller holding no workspace is shown none attached", func(t *testing.T) {
		store, ss := newOriginStore(t)
		s := newConnSession(context.Background(), detectTestPool(), nil, store, nil, ss, newSharedBudgets())
		t.Cleanup(s.close)
		if got := daemonInfoLSPRow(t, context.Background(), s); got != "none attached" {
			t.Errorf("a lone caller with no workspace is shown lsp row %q, want %q", got, "none attached")
		}
	})
}

// TestDaemonInfo_LSPRowRoutedLanguagesAreTheConnectionsOwn pins the field the
// per-workspace accessors cannot answer: the routed languages are the set that
// has served the CONNECTION, so only a caller on the connection's root is told
// them.
func TestDaemonInfo_LSPRowRoutedLanguagesAreTheConnectionsOwn(t *testing.T) {
	c := newAgentLSPStateConn(t, onMain, inWorktree, onMain)
	p := c.s.sessionProxy
	if p == nil {
		t.Fatal("the connection has no routing proxy to record a routed language on")
	}
	p.mu.Lock()
	p.activated = map[string]struct{}{"python": {}}
	p.mu.Unlock()

	if got := daemonInfoLSPRow(t, c.coord, c.s); !strings.HasSuffix(got, "; routed: python") {
		t.Errorf("the owner's lsp row = %q, want the connection's routed language named", got)
	}
	if got := daemonInfoLSPRow(t, c.subC, c.s); strings.Contains(got, "python") {
		t.Errorf("an agent pinned to another project is told the connection's routed languages: %q", got)
	}
}
