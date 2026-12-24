package lsppool

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/testkit"
)

// ownUserDirs gives the test a trust store and a global config of its own.
func ownUserDirs(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
}

// TestReapplyTrust_RevokesUnderAnUnparsableConfig: a project config that does not
// parse leaves its running server alone only while a grant could still cover it.
// Once revoked, the project's own argv must go without waiting for the file to be
// repaired; the settings that never needed trust stay.
func TestReapplyTrust_RevokesUnderAnUnparsableConfig(t *testing.T) {
	ownUserDirs(t)
	servers, cfg := reconfigPool(t)
	servers.baseConfig.LogLevel = "info" // the project-config resolver is active
	root := paths.Canonical(testkit.MarkedRoot(t, "go.mod"))
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	testkit.WriteProjectConfig(t, root, "[lsp.go]\nargs = [\"77\"]\ndiagnostics = \"pull\"\n")
	testkit.GrantTrust(t, root)
	e, err := servers.Acquire(context.Background(), root, "go", true)
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteProjectConfig(t, root, "[lsp.go\nargs = \n")

	if n := servers.ReapplyTrust(); n != 0 {
		t.Fatalf("restarts started = %d while the grant stands, want 0", n)
	}
	if _, c, _ := entryNow(servers, e); !slices.Equal(c.Args, []string{"77"}) {
		t.Fatalf("control: the server runs with args %v, want the trusted project's [77]", c.Args)
	}

	if err := config.NewTrustStore().SetTrusted(root, false); err != nil {
		t.Fatal(err)
	}
	servers.ReapplyTrust()
	waitReconfigured(t, servers, e, func(c config.LSPConfig) bool {
		return slices.Equal(c.Args, cfg.LSP["go"].Args) && c.Diagnostics == "pull"
	})
}

// TestReapplyTrust_AnotherGrantDoesNotCoverARevokedWorktree: a linked worktree
// shares its repository's grant only for the same content, and that holds while
// its own config cannot be parsed. The repository's grant for a different config
// must not keep a server the worktree's own, now revoked, grant had allowed.
func TestReapplyTrust_AnotherGrantDoesNotCoverARevokedWorktree(t *testing.T) {
	ownUserDirs(t)
	servers, cfg := reconfigPool(t)
	servers.baseConfig.LogLevel = "info" // the project-config resolver is active
	main, wt := testkit.WorktreeOfTrustedRepo(t)
	main, wt = paths.Canonical(main), paths.Canonical(wt)
	testkit.WriteProjectConfig(t, main, "[lsp.go]\nargs = [\"88\"]\n")
	testkit.WriteProjectConfig(t, wt, "[lsp.go]\nargs = [\"77\"]\n")
	testkit.GrantTrust(t, main)
	testkit.GrantTrust(t, wt)
	e, err := servers.Acquire(context.Background(), wt, "go", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, c, _ := entryNow(servers, e); !slices.Equal(c.Args, []string{"77"}) {
		t.Fatalf("control: the server runs with args %v, want the worktree's own [77]", c.Args)
	}
	testkit.WriteProjectConfig(t, wt, "[lsp.go\nargs = \n")
	if err := config.NewTrustStore().SetTrusted(wt, false); err != nil {
		t.Fatal(err)
	}
	servers.ReapplyTrust()
	waitReconfigured(t, servers, e, func(c config.LSPConfig) bool { return slices.Equal(c.Args, cfg.LSP["go"].Args) })
}

// TestReapplyTrust_ANewerGrantForTheSameServerRestartsNothing: approving an
// unrelated edit changes the grant's hash, not the server's argv. The server keeps
// running, and from then on it is the newer grant that covers it.
func TestReapplyTrust_ANewerGrantForTheSameServerRestartsNothing(t *testing.T) {
	ownUserDirs(t)
	servers, _ := reconfigPool(t)
	servers.baseConfig.LogLevel = "info" // the project-config resolver is active
	root := paths.Canonical(testkit.MarkedRoot(t, "go.mod"))
	const lspBlock = "[lsp.go]\nargs = [\"77\"]\n"
	testkit.WriteProjectConfig(t, root, lspBlock)
	testkit.GrantTrust(t, root)
	e, err := servers.Acquire(context.Background(), root, "go", true)
	if err != nil {
		t.Fatal(err)
	}
	sup, before, _ := entryNow(servers, e)
	testkit.WriteProjectConfig(t, root, lspBlock+"\n[git]\nallow_push = true\n")
	testkit.GrantTrust(t, root)
	if n := servers.ReapplyTrust(); n != 0 {
		t.Fatalf("restarts started = %d for an unrelated approval, want 0", n)
	}
	now, after, _ := entryNow(servers, e)
	if now != sup || after.GrantHash == before.GrantHash || !slices.Equal(after.Args, []string{"77"}) {
		t.Fatalf("same server %v, grant moved on %v, args %v; want true, true, [77]", now == sup, after.GrantHash != before.GrantHash, after.Args)
	}
	testkit.WriteProjectConfig(t, root, "[lsp.go\nargs = \n")
	if n := servers.ReapplyTrust(); n != 0 {
		t.Errorf("restarts started = %d while the newer grant stands, want 0", n)
	}
}

// TestReapplyTrust_ReachesARestartStillWaiting: a granted command can be waiting
// for a call to end before it is started. Revoked in that window, with the file
// broken as well, it must never start: the running config has nothing to take
// back, so only the waiting one tells.
func TestReapplyTrust_ReachesARestartStillWaiting(t *testing.T) {
	logs := testkit.CaptureLogs(t)
	ownUserDirs(t)
	servers, cfg := reconfigPool(t)
	servers.baseConfig.LogLevel = "info" // the project-config resolver is active
	e, root, done := heldAndBusy(t, servers)
	testkit.WriteProjectConfig(t, root, "[lsp.go]\nargs = [\"77\"]\n")
	testkit.GrantTrust(t, root)
	if n := servers.ReapplyTrust(); n != 1 {
		t.Fatalf("control: restarts started = %d for the grant, want 1", n)
	}
	testkit.WriteProjectConfig(t, root, "[lsp.go\nargs = \n")
	if err := config.NewTrustStore().SetTrusted(root, false); err != nil {
		t.Fatal(err)
	}
	servers.ReapplyTrust()
	done()
	waitSettled(t, servers, e)
	if _, c, _ := entryNow(servers, e); !slices.Equal(c.Args, cfg.LSP["go"].Args) {
		t.Fatalf("the server ended on the revoked args %v", c.Args)
	}
	if !strings.Contains(logs.String(), "its wake waits for the newer config") {
		t.Errorf("the revoked command was started; log:\n%s", logs.String())
	}
}

// TestReapplyTrust_JudgesTheServerThatIsRunning: the waiting restart can also
// finish while the server it replaces is being judged. The verdict on the old one
// says nothing about the new one, which must be judged in turn.
func TestReapplyTrust_JudgesTheServerThatIsRunning(t *testing.T) {
	ownUserDirs(t)
	servers, cfg := reconfigPool(t)
	servers.baseConfig.LogLevel = "info" // the project-config resolver is active
	e, root, done := heldAndBusy(t, servers)
	testkit.WriteProjectConfig(t, root, "[lsp.go]\nargs = [\"77\"]\n")
	testkit.GrantTrust(t, root)
	if n := servers.ReapplyTrust(); n != 1 {
		t.Fatalf("control: restarts started = %d for the grant, want 1", n)
	}
	testkit.WriteProjectConfig(t, root, "[lsp.go\nargs = \n")
	if err := config.NewTrustStore().SetTrusted(root, false); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	servers.reconfigureResolved = func(*Entry) {
		once.Do(func() { // the old server is judged; let the restart finish first
			done()
			waitReconfigured(t, servers, e, func(c config.LSPConfig) bool { return slices.Equal(c.Args, []string{"77"}) })
			waitSettled(t, servers, e)
		})
	}
	servers.ReapplyTrust()
	waitReconfigured(t, servers, e, func(c config.LSPConfig) bool { return slices.Equal(c.Args, cfg.LSP["go"].Args) })
}

// TestStartMissing_ARevocationBeforeTheStartWins: a revocation that lands between
// reading a project's config and starting its server finds no entry to restart, so
// the start itself must notice.
func TestStartMissing_ARevocationBeforeTheStartWins(t *testing.T) {
	ownUserDirs(t)
	servers, cfg := reconfigPool(t)
	servers.baseConfig.LogLevel = "info" // the project-config resolver is active
	root := paths.Canonical(testkit.MarkedRoot(t, "go.mod"))
	testkit.WriteProjectConfig(t, root, "[lsp.go]\nargs = [\"77\"]\n")
	testkit.GrantTrust(t, root)
	resolves := 0
	servers.reconfigureResolved = func(*Entry) {
		if resolves++; resolves > 1 {
			return
		}
		if c, _ := servers.cfgForWorkspace(root, "go"); !slices.Equal(c.Args, []string{"77"}) {
			t.Errorf("control: resolved args %v, want the granted [77]", c.Args)
		}
		if err := config.NewTrustStore().SetTrusted(root, false); err != nil {
			t.Error(err)
		}
		servers.ReapplyTrust()
	}
	e, err := servers.Acquire(context.Background(), root, "go", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, c, _ := entryNow(servers, e); !slices.Equal(c.Args, cfg.LSP["go"].Args) {
		t.Errorf("the server was started with the revoked args %v", c.Args)
	}
}
