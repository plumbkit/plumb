package cli

// pool_fixture_test.go — the language-server pools this package's tests attach
// sessions to. Their servers are fakes (lsppool.NewFake) or commands that never
// answer; the pool's own behaviour is tested in internal/lsppool.

import (
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/cache"
	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/lsppool"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/testkit"
)

// detectTestPool detects Go and Python roots, as the default configuration does.
func detectTestPool() *lsppool.Pool {
	return lsppool.NewFake(lsppool.FakeOptions{Languages: []lsppool.Language{
		{Name: "go", Config: config.LSPConfig{RootMarkers: []string{"go.mod", "go.work"}, Enabled: true}},
		{Name: "python", Config: config.LSPConfig{RootMarkers: []string{"pyproject.toml", "setup.py"}, Enabled: true}},
	}})
}

// enableTestPool has Go active and HTML configured but not enabled. HTML's command
// is the go binary, which certainly exists, so EnableLanguage accepts it.
func enableTestPool(idleGrace time.Duration) *lsppool.Pool {
	goCfg := config.LSPConfig{Command: "go", RootMarkers: []string{"go.mod"}, Enabled: true}
	htmlCfg := config.LSPConfig{Command: "go", RootMarkers: []string{"index.html"}}
	return lsppool.NewFake(lsppool.FakeOptions{
		Languages: []lsppool.Language{{Name: "go", Config: goCfg}},
		Base:      config.Config{LSP: map[string]config.LSPConfig{"go": goCfg, "html": htmlCfg}},
		IdleGrace: idleGrace,
	})
}

// addServer makes client the running server of root for language.
func addServer(p *lsppool.Pool, root, language string, client lsp.Client) *lsppool.Entry {
	return p.AddFakeServer(root, language, lsppool.FakeServer{Client: client})
}

// sleepingPool is a real pool whose Go server is a sleep: it starts, and never
// answers. acquireSleeping starts it.
func sleepingPool(t *testing.T) (*lsppool.Pool, config.Config) {
	t.Helper()
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("no 'sleep' binary on PATH")
	}
	cfg := config.Defaults()
	cfg.LogLevel = "info"
	cfg.LSP = map[string]config.LSPConfig{
		"go":     {Command: sleep, Args: []string{"30"}, Enabled: true, Diagnostics: "push", RootMarkers: []string{"go.mod"}},
		"python": {Command: sleep, Args: []string{"31"}, Enabled: true, Diagnostics: "push", RootMarkers: []string{"pyproject.toml"}},
	}
	p := lsppool.New(context.Background(), cfg)
	t.Cleanup(p.Close)
	return p, cfg
}

// acquireSleeping starts root's Go server and leases it, without waiting for the
// handshake that never comes.
func acquireSleeping(t *testing.T, p *lsppool.Pool, root string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Acquire(ctx, root, "go", true); err != nil {
		t.Fatal(err)
	}
}

// waitServerConfig waits until root's Go server runs with a config ok accepts.
func waitServerConfig(t *testing.T, p *lsppool.Pool, root string, ok func(config.LSPConfig) bool) {
	t.Helper()
	testkit.Eventually(t, 5*time.Second, root+": the server was not restarted with its new config", func() bool {
		_, cfg, found := p.ServerState(root, "go")
		return found && ok(cfg)
	})
}

// leasesOn is the number of leases on root's server, or -1 when it has none.
func leasesOn(p *lsppool.Pool, root, language string) int {
	n, _, ok := p.ServerState(root, language)
	if !ok {
		return -1
	}
	return n
}

// twoProjects makes two sibling Go projects.
func twoProjects(t *testing.T) (string, string) {
	t.Helper()
	base := paths.Canonical(t.TempDir())
	a, b := filepath.Join(base, "projA"), filepath.Join(base, "projB")
	for _, p := range []string{a, b} {
		testkit.WriteFile(t, filepath.Join(p, "go.mod"), "module test\n")
	}
	return a, b
}

func newInv(t *testing.T) *cache.Invalidator {
	t.Helper()
	c := cache.New(time.Hour, 0)
	t.Cleanup(c.Close)
	return cache.NewInvalidator(c)
}

// pushDiag delivers diags for uri to inv as a server's notification would.
func pushDiag(t *testing.T, inv *cache.Invalidator, uri string, diags []protocol.Diagnostic) {
	t.Helper()
	b, err := json.Marshal(protocol.PublishDiagnosticsParams{URI: uri, Diagnostics: diags})
	if err != nil {
		t.Fatal(err)
	}
	inv.Handle(protocol.MethodPublishDiagnostics, b)
}
