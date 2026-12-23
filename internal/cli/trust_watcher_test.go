package cli

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/paths"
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
	trustReconciler(f.store, f.pool, servers, f.registry)()

	waitReconfigured(t, servers, e, func(c config.LSPConfig) bool { return slices.Equal(c.Args, cfg.LSP["go"].Args) })
	if got := f.pool.openedConfig(root).ExcludePatterns; len(got) != 0 {
		t.Errorf("the open index still excludes %v after the revocation", got)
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
		})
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
