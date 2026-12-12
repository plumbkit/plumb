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
	"os"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/mcp"
)

// daemonInfoLSPRow runs the registered daemon_info as the caller in ctx and
// returns the "lsp:" row it printed, failing when there is none.
func daemonInfoLSPRow(t *testing.T, ctx context.Context, c *agentLSPStateConn) string {
	t.Helper()
	srv := mcp.New(mcp.ServerInfo{Name: "test", Version: "0"})
	c.s.daemonCensus = func() string { return testCensusRow }
	c.s.registerAllTools(srv, time.Now())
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
func TestDaemonInfo_LSPRowIsTheCallers(t *testing.T) {
	const connectionRow = "ready (go, diagnostics: pull)"

	t.Run("the other project has no server started", func(t *testing.T) {
		c := newAgentLSPStateConn(t, onMain, inWorktree, onMain)
		if got := daemonInfoLSPRow(t, c.coord, c); got != connectionRow {
			t.Errorf("the owner's lsp row = %q, want its own %q", got, connectionRow)
		}
		got := daemonInfoLSPRow(t, c.subC, c)
		if got != "none attached" {
			t.Errorf("an agent pinned to another project is shown lsp row %q, want %q "+
				"(the connection's %q describes a different project)", got, "none attached", connectionRow)
		}
	})

	t.Run("the other project has its own server", func(t *testing.T) {
		c := newAgentLSPStateConn(t, onMain, inWorktree, onMain, inWorktree)
		if got := daemonInfoLSPRow(t, c.coord, c); got != connectionRow {
			t.Errorf("the owner's lsp row = %q, want its own %q", got, connectionRow)
		}
		got := daemonInfoLSPRow(t, c.subC, c)
		if !strings.HasPrefix(got, "warming (go") || strings.Contains(got, "pull") {
			t.Errorf("an agent pinned to the worktree is shown lsp row %q, want its own warming server, "+
				"not the connection's %q", got, connectionRow)
		}
	})

	t.Run("a caller holding no workspace is shown none", func(t *testing.T) {
		c := newAgentLSPStateConn(t, onMain, inWorktree, onMain)
		if got := daemonInfoLSPRow(t, context.Background(), c); got != "none attached" {
			t.Errorf("an unattributable caller on a shared connection is shown lsp row %q, want %q", got, "none attached")
		}
	})
}

// TestDaemonInfoLSPStatusWiredPerCaller pins the registration the tests above
// exercise. The parity guard (TestCallerScopedToolWiring) sees func values, not
// what a closure calls, so a registration that went back to a closure over
// acquiredLanguageName, lspWarming, lspDiagMode and routedLanguageNames would
// pass it; the accessor has to be the per-caller resolver itself.
func TestDaemonInfoLSPStatusWiredPerCaller(t *testing.T) {
	src, err := os.ReadFile("conn_register.go")
	if err != nil {
		t.Fatalf("reading conn_register.go: %v", err)
	}
	body := registerAllToolsBody(string(src))
	if body == "" {
		t.Fatal("could not locate registerAllTools in conn_register.go — was it renamed?")
	}
	if !strings.Contains(body, "WithLSPStatusFor(s.lspStatusFor)") {
		t.Error("daemon_info is not registered with WithLSPStatusFor(s.lspStatusFor)")
	}
	// acquiredLanguageName is still called here for the Swift build-server hint,
	// behind callerOnConnectionRoot, so it is not pinned; the rest have no other use.
	for _, leaked := range []string{"s.lspWarming()", "s.lspDiagMode()", "s.routedLanguageNames()"} {
		if strings.Contains(body, leaked) {
			t.Errorf("registerAllTools calls the connection-level %s", leaked)
		}
	}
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

	if got := daemonInfoLSPRow(t, c.coord, c); !strings.HasSuffix(got, "; routed: python") {
		t.Errorf("the owner's lsp row = %q, want the connection's routed language named", got)
	}
	if got := daemonInfoLSPRow(t, c.subC, c); strings.Contains(got, "python") {
		t.Errorf("an agent pinned to another project is told the connection's routed languages: %q", got)
	}
}
