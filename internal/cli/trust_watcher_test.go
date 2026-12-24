package cli

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/topology"
)

// trustWatchFixture is a daemon in miniature: sessions registered the way
// handleConn registers them, a real topology pool, and the trust-store watcher
// dispatching through the registry.
type trustWatchFixture struct {
	t        *testing.T
	store    *config.Store
	pool     *topologyPool
	registry *connRegistry
}

func newTrustWatchFixture(t *testing.T) *trustWatchFixture {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	global := globalWith(enabledTopologyConfig())
	f := &trustWatchFixture{
		t: t, store: config.NewStore(global), pool: newTopologyPool(global.Topology), registry: newConnRegistry(),
	}
	t.Cleanup(f.pool.StopAll)
	return f
}

// watch starts the trust-store watcher; it stops with the test.
func (f *trustWatchFixture) watch() {
	f.t.Helper()
	servers := newWorkspacePool(context.Background(), f.store.Current())
	f.t.Cleanup(servers.close)
	w := newTrustStoreWatcher(trustReconciler(f.store, f.pool, servers, f.registry))
	w.debounce = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	f.t.Cleanup(func() { stopGlobalWatcher(f.t, cancel, done) })
}

// attach is a session already open on ws, holding its topology index.
func (f *trustWatchFixture) attach(id, ws string) *connSession {
	f.t.Helper()
	s := &connSession{ctx: context.Background(), store: f.store, topologyPool: f.pool}
	s.mutate(func(v *sessionView) { v.acquiredRoot = ws })
	f.registry.add(id, newConnHandle(s))
	s.applyProjectConfig(ws)
	s.mutate(func(v *sessionView) { s.startTopologyIndexer(v, ws) })
	return s
}

const trustGatedProject = "[git]\nallow_push = true\n\n[topology]\nenabled = true\nexclude_patterns = ['generated/**']\n"

// TestTrustWatcher_GrantAndRevokeReachOpenSessions is the regression: a grant
// recorded while sessions were open changed nothing for them, and their index
// kept what the project excludes, until the settings file itself was touched.
// Every open session must follow the grant, and its revocation, with the
// project's own file untouched throughout.
func TestTrustWatcher_GrantAndRevokeReachOpenSessions(t *testing.T) {
	f := newTrustWatchFixture(t)
	root := paths.Canonical(projectWithConfig(t, trustGatedProject))
	s1, s2 := f.attach("s1", root), f.attach("s2", root)

	inForce := func() bool {
		st := s1.topologyStoreLive()
		return s1.view().git.AllowPush && s2.view().git.AllowPush &&
			len(f.pool.openedConfig(root).ExcludePatterns) == 1 && st != nil && st == s2.topologyStoreLive()
	}
	refused := func() bool {
		return !s1.view().git.AllowPush && !s2.view().git.AllowPush &&
			len(f.pool.openedConfig(root).ExcludePatterns) == 0
	}
	if !refused() {
		t.Fatal("an untrusted project's settings were in force before the grant")
	}
	f.watch()

	grantExecTrust(t, root)
	eventually(t, 15*time.Second, "a grant reaching both open sessions and the open index", inForce)

	if err := config.NewTrustStore().SetTrusted(root, false); err != nil {
		t.Fatal(err)
	}
	eventually(t, 15*time.Second, "a revocation reaching both open sessions and the open index", refused)

	grantExecTrust(t, root)
	eventually(t, 15*time.Second, "a second grant", inForce)
	if err := os.Remove(config.TrustStorePath()); err != nil {
		t.Fatal(err)
	}
	eventually(t, 15*time.Second, "a deleted trust store revoking what it granted", refused)
}

// TestTrustWatcher_ReachesALinkedWorktree: a worktree shares its repository's
// grant and has none of its own, so a reload aimed only at the directory
// `plumb trust` ran in would leave the worktree's session behind.
func TestTrustWatcher_ReachesALinkedWorktree(t *testing.T) {
	f := newTrustWatchFixture(t)
	main, wt := worktreeOfTrustedRepo(t)
	main, wt = paths.Canonical(main), paths.Canonical(wt)
	store := config.NewTrustStore()
	if err := store.SetTrusted(main, false); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{main, wt} {
		if err := os.WriteFile(filepath.Join(dir, ".plumb", "config.toml"), []byte(trustGatedProject), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s := f.attach("wt", wt)
	if s.view().git.AllowPush {
		t.Fatal("the worktree had the grant before it was given")
	}
	f.watch()
	grantExecTrust(t, main)
	eventually(t, 15*time.Second, "the repository's grant reaching its worktree's session", func() bool { return s.view().git.AllowPush })
}

// TestTrustReconciler_CoversRootsNoSessionIsOn: a language server and an index
// can belong to an agent pinned away from its connection's workspace, or wait out
// an idle grace with nobody on them. A server started from a project's own
// command must not outlive the grant that allowed it, so with no session on the
// root at all both still follow the trust store.
func TestTrustReconciler_CoversRootsNoSessionIsOn(t *testing.T) {
	f := newTrustWatchFixture(t)
	servers, cfg := reconfigPool(t)
	servers.baseConfig.LogLevel = "info" // the project-config resolver is active
	root := paths.Canonical(markedRoot(t, "go.mod"))
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writePoolProjectConfig(t, root, "[lsp.go]\nargs = [\"77\"]\n\n[topology]\nexclude_patterns = ['generated/**']\n")
	grantExecTrust(t, root)

	e, err := servers.acquireLang(context.Background(), root, "go", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, c, _ := entryNow(servers, e); !slices.Equal(c.Args, []string{"77"}) {
		t.Fatalf("control: the server runs with args %v, want the trusted project's [77]", c.Args)
	}
	f.pool.Acquire(root, projectTopologyConfig(f.store.Current(), root))
	if got := f.pool.openedConfig(root).ExcludePatterns; len(got) != 1 {
		t.Fatalf("control: the index opened with excludes %v, want the trusted project's one", got)
	}

	if err := config.NewTrustStore().SetTrusted(root, false); err != nil {
		t.Fatal(err)
	}
	// Sessions lose what was revoked before any index is touched: re-opening one
	// can wait on its indexer.
	excludesAtPolicy := -1
	f.registry.add("s", connHandle{
		workspace:     func() string { return root },
		reloadProject: func() { excludesAtPolicy = len(f.pool.openedConfig(root).ExcludePatterns) },
	})
	trustReconciler(f.store, f.pool, servers, f.registry)()
	if excludesAtPolicy != 1 {
		t.Errorf("the index was re-tuned before the sessions' policy (%d excludes then, want the old 1)", excludesAtPolicy)
	}

	waitReconfigured(t, servers, e, func(c config.LSPConfig) bool { return slices.Equal(c.Args, cfg.LSP["go"].Args) })
	if got := f.pool.openedConfig(root).ExcludePatterns; len(got) != 0 {
		t.Errorf("the open index still excludes %v after the revocation", got)
	}
}

// TestReapplyTrust_RevokesUnderAnUnparsableConfig: a project config that does not
// parse leaves its running server alone only while a grant could still cover it.
// Once revoked, the project's own argv must go without waiting for the file to be
// repaired; the settings that never needed trust stay.
func TestReapplyTrust_RevokesUnderAnUnparsableConfig(t *testing.T) {
	newTrustWatchFixture(t)
	servers, cfg := reconfigPool(t)
	servers.baseConfig.LogLevel = "info" // the project-config resolver is active
	root := paths.Canonical(markedRoot(t, "go.mod"))
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writePoolProjectConfig(t, root, "[lsp.go]\nargs = [\"77\"]\ndiagnostics = \"pull\"\n")
	grantExecTrust(t, root)
	e, err := servers.acquireLang(context.Background(), root, "go", true)
	if err != nil {
		t.Fatal(err)
	}
	writePoolProjectConfig(t, root, "[lsp.go\nargs = \n")

	if n := servers.reapplyTrust(); n != 0 {
		t.Fatalf("restarts started = %d while the grant stands, want 0", n)
	}
	if _, c, _ := entryNow(servers, e); !slices.Equal(c.Args, []string{"77"}) {
		t.Fatalf("control: the server runs with args %v, want the trusted project's [77]", c.Args)
	}

	if err := config.NewTrustStore().SetTrusted(root, false); err != nil {
		t.Fatal(err)
	}
	servers.reapplyTrust()
	waitReconfigured(t, servers, e, func(c config.LSPConfig) bool {
		return slices.Equal(c.Args, cfg.LSP["go"].Args) && c.Diagnostics == "pull"
	})
}

// TestReapplyTrust_AnotherGrantDoesNotCoverARevokedWorktree: a linked worktree
// shares its repository's grant only for the same content, and that holds while
// its own config cannot be parsed. The repository's grant for a different config
// must not keep a server the worktree's own, now revoked, grant had allowed.
func TestReapplyTrust_AnotherGrantDoesNotCoverARevokedWorktree(t *testing.T) {
	newTrustWatchFixture(t)
	servers, cfg := reconfigPool(t)
	servers.baseConfig.LogLevel = "info" // the project-config resolver is active
	main, wt := worktreeOfTrustedRepo(t)
	main, wt = paths.Canonical(main), paths.Canonical(wt)
	writePoolProjectConfig(t, main, "[lsp.go]\nargs = [\"88\"]\n")
	writePoolProjectConfig(t, wt, "[lsp.go]\nargs = [\"77\"]\n")
	grantExecTrust(t, main)
	grantExecTrust(t, wt)
	e, err := servers.acquireLang(context.Background(), wt, "go", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, c, _ := entryNow(servers, e); !slices.Equal(c.Args, []string{"77"}) {
		t.Fatalf("control: the server runs with args %v, want the worktree's own [77]", c.Args)
	}
	writePoolProjectConfig(t, wt, "[lsp.go\nargs = \n")
	if err := config.NewTrustStore().SetTrusted(wt, false); err != nil {
		t.Fatal(err)
	}
	servers.reapplyTrust()
	waitReconfigured(t, servers, e, func(c config.LSPConfig) bool { return slices.Equal(c.Args, cfg.LSP["go"].Args) })
}

// TestReapplyTrust_ANewerGrantForTheSameServerRestartsNothing: approving an
// unrelated edit changes the grant's hash, not the server's argv. The server keeps
// running, and from then on it is the newer grant that covers it.
func TestReapplyTrust_ANewerGrantForTheSameServerRestartsNothing(t *testing.T) {
	newTrustWatchFixture(t)
	servers, _ := reconfigPool(t)
	servers.baseConfig.LogLevel = "info" // the project-config resolver is active
	root := paths.Canonical(markedRoot(t, "go.mod"))
	const lspBlock = "[lsp.go]\nargs = [\"77\"]\n"
	writePoolProjectConfig(t, root, lspBlock)
	grantExecTrust(t, root)
	e, err := servers.acquireLang(context.Background(), root, "go", true)
	if err != nil {
		t.Fatal(err)
	}
	sup, before, _ := entryNow(servers, e)
	writePoolProjectConfig(t, root, lspBlock+"\n[git]\nallow_push = true\n")
	grantExecTrust(t, root)
	if n := servers.reapplyTrust(); n != 0 {
		t.Fatalf("restarts started = %d for an unrelated approval, want 0", n)
	}
	now, after, _ := entryNow(servers, e)
	if now != sup || after.GrantHash == before.GrantHash || !slices.Equal(after.Args, []string{"77"}) {
		t.Fatalf("same server %v, grant moved on %v, args %v; want true, true, [77]", now == sup, after.GrantHash != before.GrantHash, after.Args)
	}
	writePoolProjectConfig(t, root, "[lsp.go\nargs = \n")
	if n := servers.reapplyTrust(); n != 0 {
		t.Errorf("restarts started = %d while the newer grant stands, want 0", n)
	}
}

// TestReapplyTrust_ReachesARestartStillWaiting: a granted command can be waiting
// for a call to end before it is started. Revoked in that window, with the file
// broken as well, it must never start: the running config has nothing to take
// back, so only the waiting one tells.
func TestReapplyTrust_ReachesARestartStillWaiting(t *testing.T) {
	logs := captureLogs(t)
	newTrustWatchFixture(t)
	servers, cfg := reconfigPool(t)
	servers.baseConfig.LogLevel = "info" // the project-config resolver is active
	e, root, done := heldAndBusy(t, servers)
	writePoolProjectConfig(t, root, "[lsp.go]\nargs = [\"77\"]\n")
	grantExecTrust(t, root)
	if n := servers.reapplyTrust(); n != 1 {
		t.Fatalf("control: restarts started = %d for the grant, want 1", n)
	}
	writePoolProjectConfig(t, root, "[lsp.go\nargs = \n")
	if err := config.NewTrustStore().SetTrusted(root, false); err != nil {
		t.Fatal(err)
	}
	servers.reapplyTrust()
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
	newTrustWatchFixture(t)
	servers, cfg := reconfigPool(t)
	servers.baseConfig.LogLevel = "info" // the project-config resolver is active
	e, root, done := heldAndBusy(t, servers)
	writePoolProjectConfig(t, root, "[lsp.go]\nargs = [\"77\"]\n")
	grantExecTrust(t, root)
	if n := servers.reapplyTrust(); n != 1 {
		t.Fatalf("control: restarts started = %d for the grant, want 1", n)
	}
	writePoolProjectConfig(t, root, "[lsp.go\nargs = \n")
	if err := config.NewTrustStore().SetTrusted(root, false); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	servers.reconfigureResolved = func(*poolEntry) {
		once.Do(func() { // the old server is judged; let the restart finish first
			done()
			waitReconfigured(t, servers, e, func(c config.LSPConfig) bool { return slices.Equal(c.Args, []string{"77"}) })
			waitSettled(t, servers, e)
		})
	}
	servers.reapplyTrust()
	waitReconfigured(t, servers, e, func(c config.LSPConfig) bool { return slices.Equal(c.Args, cfg.LSP["go"].Args) })
}

// TestStartMissing_ARevocationBeforeTheStartWins: a revocation that lands between
// reading a project's config and starting its server finds no entry to restart, so
// the start itself must notice.
func TestStartMissing_ARevocationBeforeTheStartWins(t *testing.T) {
	newTrustWatchFixture(t)
	servers, cfg := reconfigPool(t)
	servers.baseConfig.LogLevel = "info" // the project-config resolver is active
	root := paths.Canonical(markedRoot(t, "go.mod"))
	writePoolProjectConfig(t, root, "[lsp.go]\nargs = [\"77\"]\n")
	grantExecTrust(t, root)
	resolves := 0
	servers.reconfigureResolved = func(*poolEntry) {
		if resolves++; resolves > 1 {
			return
		}
		if c, _ := servers.cfgForWorkspace(root, "go"); !slices.Equal(c.Args, []string{"77"}) {
			t.Errorf("control: resolved args %v, want the granted [77]", c.Args)
		}
		if err := config.NewTrustStore().SetTrusted(root, false); err != nil {
			t.Error(err)
		}
		servers.reapplyTrust()
	}
	e, err := servers.acquireLang(context.Background(), root, "go", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, c, _ := entryNow(servers, e); !slices.Equal(c.Args, cfg.LSP["go"].Args) {
		t.Errorf("the server was started with the revoked args %v", c.Args)
	}
}

// TestReloadWhere_EveryPolicyBeforeAnyIndex: with several sessions open, one
// session's index must not hold up a revocation in another.
func TestReloadWhere_EveryPolicyBeforeAnyIndex(t *testing.T) {
	r := newConnRegistry()
	var order []string
	for _, id := range []string{"a", "b", "c"} {
		r.add(id, connHandle{
			workspace:     func() string { return "/repo" },
			reloadProject: func() { order = append(order, "policy") },
			reloadIndex:   func() { order = append(order, "index") },
		})
	}
	r.reloadAll()
	if want := []string{"policy", "policy", "policy", "index", "index", "index"}; !slices.Equal(order, want) {
		t.Errorf("order = %v, want %v", order, want)
	}
}

// TestProjectReload_RetunesTheOpenIndex: an edit to a project's [topology]
// block reaches the index that is already open, whichever route noticed it.
func TestProjectReload_RetunesTheOpenIndex(t *testing.T) {
	routes := map[string]func(f *trustWatchFixture, s *connSession, root string){
		"the project watcher": func(f *trustWatchFixture, _ *connSession, root string) { f.registry.reloadProject(root) },
		"the fallback poll":   func(_ *trustWatchFixture, s *connSession, _ string) { s.checkAndReloadConfig() },
	}
	for name, reload := range routes {
		t.Run(name, func(t *testing.T) {
			f := newTrustWatchFixture(t)
			root := paths.Canonical(projectWithConfig(t, "[topology]\nresync_interval_minutes = 7\n"))
			s := f.attach("s", root)
			if got := f.pool.openedConfig(root).ResyncIntervalMinutes; got != 7 {
				t.Fatalf("resync interval = %d before the edit, want 7", got)
			}
			writeProjectCfg(t, root, "[topology]\nresync_interval_minutes = 9\n")
			// The poll compares mtimes; make sure this edit has its own.
			later := time.Now().Add(time.Minute)
			if err := os.Chtimes(filepath.Join(root, ".plumb", "config.toml"), later, later); err != nil {
				t.Fatal(err)
			}
			reload(f, s, root)
			if got := f.pool.openedConfig(root).ResyncIntervalMinutes; got != 9 {
				t.Errorf("resync interval = %d after the reload, want 9: the open index kept the old settings", got)
			}
			if s.topologyStoreLive() == nil {
				t.Error("the session lost its index on the reload")
			}

			writeProjectCfg(t, root, "[topology]\nenabled = false\n")
			later = later.Add(time.Minute)
			if err := os.Chtimes(filepath.Join(root, ".plumb", "config.toml"), later, later); err != nil {
				t.Fatal(err)
			}
			reload(f, s, root)
			if s.topologyStoreLive() != nil || f.pool.get(root) != nil {
				t.Error("the index is still open after the project turned topology off")
			}
		})
	}
}

// TestCheckAndReloadConfig_ADeletedConfigRetunesTheIndex: with its project file
// gone, the open index goes back to the global settings, not only the session.
func TestCheckAndReloadConfig_ADeletedConfigRetunesTheIndex(t *testing.T) {
	f := newTrustWatchFixture(t)
	root := paths.Canonical(projectWithConfig(t, "[topology]\nresync_interval_minutes = 7\n"))
	s := f.attach("s", root)
	if err := os.Remove(filepath.Join(root, ".plumb", "config.toml")); err != nil {
		t.Fatal(err)
	}
	s.checkAndReloadConfig()
	if got, want := f.pool.openedConfig(root).ResyncIntervalMinutes, f.store.Current().Topology.ResyncIntervalMinutes; got != want || got == 7 {
		t.Errorf("resync interval = %d after the file was deleted, want the global %d", got, want)
	}
}

// TestReapplyPolicy_ARePinDuringTheReloadWins: a reload that read the old
// project's config before a re-pin settled must not put its grants on the new pin.
func TestReapplyPolicy_ARePinDuringTheReloadWins(t *testing.T) {
	f := newTrustWatchFixture(t)
	trusted, plain := paths.Canonical(projectWithConfig(t, trustGatedProject)), paths.Canonical(t.TempDir())
	grantExecTrust(t, trusted)
	s := f.attach("s", trusted)
	if !s.view().git.AllowPush {
		t.Fatal("control: the trusted project's grant is not in force")
	}
	s.beforeConfigCommit = func() {
		s.beforeConfigCommit = nil
		s.mutate(func(v *sessionView) { v.acquiredRoot = plain })
		s.applyProjectConfig(plain)
	}
	f.registry.reloadAll()
	if v := s.view(); v.configRoot != plain || v.git.AllowPush || v.execTrusted {
		t.Errorf("after the re-pin: config of %q, allow_push %v, exec trusted %v; want the new pin's own", v.configRoot, v.git.AllowPush, v.execTrusted)
	}
}

// TestRetuneAll_DoesNotUndoAGlobalOff: a trust change re-checking the indexes
// while a global reload turns topology off must leave none open.
func TestRetuneAll_DoesNotUndoAGlobalOff(t *testing.T) {
	f := newTrustWatchFixture(t)
	on := f.store.Current()
	roots := []string{paths.Canonical(t.TempDir()), paths.Canonical(t.TempDir())}
	for _, root := range roots {
		f.pool.Acquire(root, on.Topology)
	}
	changed, off := on, on
	changed.Topology.MaxFileSizeBytes++ // so that the pass has to re-open both
	off.Topology.Enabled = false
	reconciled := make(chan struct{})
	var once sync.Once
	f.pool.openStore = func(root string, cfg config.TopologyConfig) (*topology.Store, error) {
		once.Do(func() { // the global off arrives while the first root re-opens
			go func() { f.pool.Reconcile(off); close(reconciled) }()
			select {
			case <-reconciled:
			case <-time.After(300 * time.Millisecond):
			}
		})
		return topology.OpenWith(root, cfg, nil, nil)
	}
	f.pool.retuneAll(func() config.Config { return changed })
	<-reconciled
	for _, root := range roots {
		if f.pool.get(root) != nil {
			t.Errorf("the index of %s is open although topology was turned off", root)
		}
	}
}

// TestReconcile_AnUnrelatedEditDoesNotWaitForATrustPass: a global reload runs
// Reconcile before anything else, so one that leaves [topology] alone must not
// wait there for an index a trust pass is still re-opening.
func TestReconcile_AnUnrelatedEditDoesNotWaitForATrustPass(t *testing.T) {
	f := newTrustWatchFixture(t)
	on := f.store.Current()
	f.pool.Acquire(paths.Canonical(t.TempDir()), on.Topology)
	opening, release := make(chan struct{}), make(chan struct{})
	f.pool.openStore = func(root string, cfg config.TopologyConfig) (*topology.Store, error) {
		close(opening)
		<-release
		return topology.OpenWith(root, cfg, nil, nil)
	}
	changed := on
	changed.Topology.MaxFileSizeBytes++ // so that the pass has to re-open it
	passed, reconciled := make(chan struct{}), make(chan struct{})
	go func() { f.pool.retuneAll(func() config.Config { return changed }); close(passed) }()
	<-opening
	unrelated := on
	unrelated.Git.AllowPush = !on.Git.AllowPush
	go func() { f.pool.Reconcile(unrelated); close(reconciled) }()
	select {
	case <-reconciled:
	case <-time.After(5 * time.Second):
		t.Error("a reload that left [topology] alone waited for the trust pass")
	}
	close(release)
	<-passed
	<-reconciled
}

// TestForcedReload_CoversAnUnchangedGlobalConfig: the store tells its subscribers
// nothing the pools act on when the global config is the same, so the command must
// re-check the project side itself, and still do so when the global file is broken.
func TestForcedReload_CoversAnUnchangedGlobalConfig(t *testing.T) {
	f := newTrustWatchFixture(t)
	passes := 0
	reload := forcedReload(f.store, func() { passes++ })
	if err := reload(); err != nil || passes != 1 {
		t.Fatalf("reload: err %v, %d passes; want none and 1", err, passes)
	}
	path := config.GlobalConfigPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("[topology\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := reload(); err == nil || passes != 2 {
		t.Errorf("a broken global config: err %v, %d passes; want its error and 2", err, passes)
	}
}

// TestReconcileTopologyStore_IgnoresARootTheSessionLeft: a reload that read the
// workspace before a re-pin settled must not put the old project's index back.
func TestReconcileTopologyStore_IgnoresARootTheSessionLeft(t *testing.T) {
	f := newTrustWatchFixture(t)
	left, now := paths.Canonical(t.TempDir()), paths.Canonical(t.TempDir())
	s := f.attach("s", now)
	want := s.view().topologyStore
	s.reconcileTopologyStore(left)
	if got := s.view().topologyStore; got != want {
		t.Errorf("the session now holds the index of %q", got.Root())
	}
}
