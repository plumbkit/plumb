package cli

// config_project_watcher_test.go — coverage for the daemon-owned
// per-workspace project-config watcher and its session integration.
//
// The manager tests use a short debounce and a signalling dispatch closure so
// every wait is on the watcher's own signal, never a sleep. The two-session
// test is the yayl-shaped regression from the card: global cross_project=false,
// trusted project true, no daemon restart and no new connection.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/testkit"
)

// testDebounce is the debounce window every manager test runs with. It is
// deliberately LONGER than production's 250ms, not shorter.
//
// The debouncer re-arms on each event, so a burst collapses into one dispatch
// only if consecutive events arrive less than one window apart. That makes the
// window a race against the test's own writes: at the original 30ms, five
// sequential os.WriteFile calls plus fsnotify delivery could straddle the
// boundary on a loaded CI runner, the timer fired mid-burst, and the burst
// legitimately produced two dispatches — a red "the burst did not collapse"
// that said nothing about the debouncer. Sizing the window three orders of
// magnitude above the burst removes the race instead of narrowing it: five
// small writes cannot plausibly span 750ms on any machine that can run the
// suite at all.
//
// It costs wall-clock in the negative assertions, which is why those wait
// 2× the window rather than the 5× they used to.
const testDebounce = 750 * time.Millisecond

// testCloseGrace is the close grace the manager tests run with. Production's
// projectWatchCloseGrace suits a daemon that is about to exit anyway; a test
// wants close to wait out every watch goroutine, so a loaded machine cannot cut
// the wait short and let a temp-dir clean-up race the watcher's close.
const testCloseGrace = 30 * time.Second

// testWatchManager builds a manager with a test debounce and a dispatch that
// forwards to registry.reloadProject AND signals the returned channel once per
// dispatch — the deterministic "watcher fired" signal the tests wait on.
func testWatchManager(t *testing.T, registry *connRegistry) (*projectConfigWatchManager, chan string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	sig := make(chan string, 64)
	m := newProjectConfigWatchManager(ctx, func(ws string) {
		if registry != nil {
			registry.reloadProject(ws)
		}
		sig <- ws
	})
	m.debounce = testDebounce
	m.closeGrace = testCloseGrace
	t.Cleanup(m.close)
	return m, sig
}

// watchedTempDir is t.TempDir for a directory m will watch. Clean-ups run
// last-registered first, so registering m.close AFTER the directory makes the
// manager finish closing every watcher before the directory is removed.
// Removing a watched tree while its watcher closes is exactly the race in
// fsnotify's kqueue backend that double-closes a descriptor (see
// closeFSWatcher) — on macOS CI the stray close killed the NEXT test's
// watcher or temp-dir clean-up with "bad file descriptor".
func watchedTempDir(t *testing.T, m *projectConfigWatchManager) string {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(m.close)
	return dir
}

// captureWatchers wraps m's watcher constructor so the test receives every OS
// watcher the manager builds, in order, and opens m.testErrs so the test can
// hand a run loop an error as if that watcher had reported it.
func captureWatchers(m *projectConfigWatchManager) <-chan *fsnotify.Watcher {
	m.testErrs = make(chan error)
	ch := make(chan *fsnotify.Watcher, 16)
	m.newWatcher = func() (*fsnotify.Watcher, error) {
		w, err := fsnotify.NewWatcher()
		if err == nil {
			ch <- w
		}
		return w, err
	}
	return ch
}

// nextWatcher returns the next watcher the manager builds, failing the test
// if none appears within 10s.
func nextWatcher(t *testing.T, ch <-chan *fsnotify.Watcher) *fsnotify.Watcher {
	t.Helper()
	select {
	case w := <-ch:
		return w
	case <-time.After(10 * time.Second):
		t.Fatal("no OS watcher built within 10s")
		return nil
	}
}

// nextLoopWatchers returns the pair of OS watchers one open of a project
// watch loop builds: the root watcher first, then the .plumb watcher.
func nextLoopWatchers(t *testing.T, ch <-chan *fsnotify.Watcher) (root, plumb *fsnotify.Watcher) {
	t.Helper()
	return nextWatcher(t, ch), nextWatcher(t, ch)
}

// requireClosed fails unless watcher is already closed and its reader has
// stopped delivering, so Events is closed — without waiting for it. It cannot
// see the reader's last two descriptor closes, which come just after.
func requireClosed(t *testing.T, watcher *fsnotify.Watcher, why string) {
	t.Helper()
	select {
	case _, ok := <-watcher.Events:
		if ok {
			t.Fatalf("watcher still delivering events: %s", why)
		}
	default:
		t.Fatalf("watcher still open: %s", why)
	}
}

// lostWatcherErr is the error fsnotify's kqueue reader sends, again and
// again, once its kqueue descriptor has been closed underneath it.
func lostWatcherErr() error {
	return fmt.Errorf("fsnotify.readEvents: %w", syscall.EBADF)
}

// awaitDispatch fails the test unless a dispatch for want arrives within the
// timeout. Dispatches for OTHER workspaces are consumed and reported.
func awaitDispatch(t *testing.T, sig <-chan string, want string) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case got := <-sig:
			if got == want {
				return
			}
			t.Logf("dispatch for %q while awaiting %q", got, want)
		case <-deadline:
			t.Fatalf("no watcher dispatch for %s within 10s", want)
		}
	}
}

// noDispatchWithin asserts the watcher stays silent for a window well past the
// debounce — the negative half of the isolation and debounce contracts.
func noDispatchWithin(t *testing.T, sig <-chan string, d time.Duration) {
	t.Helper()
	select {
	case ws := <-sig:
		t.Fatalf("unexpected watcher dispatch for %s", ws)
	case <-time.After(d):
	}
}

func writeProjectCfg(t *testing.T, ws, body string) {
	t.Helper()
	dir := filepath.Join(ws, ".plumb")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestProjectWatchManager_OneWatcherPerWorkspace(t *testing.T) {
	m, _ := testWatchManager(t, nil)
	ws := watchedTempDir(t, m)

	m.acquire(ws)
	m.acquire(ws)
	if got := m.refs(ws); got != 2 {
		t.Fatalf("refs = %d, want 2", got)
	}
	// A trailing-slash alias is the SAME workspace, not a second watcher.
	m.acquire(ws + string(filepath.Separator))
	if got := m.refs(ws); got != 3 {
		t.Fatalf("refs after aliased acquire = %d, want 3", got)
	}
	if !m.healthy(ws) {
		t.Error("watcher should be healthy after acquire")
	}
	m.release(ws)
	m.release(ws)
	if got := m.refs(ws); got != 1 {
		t.Fatalf("refs after two releases = %d, want 1", got)
	}
	m.release(ws)
	if got := m.refs(ws); got != 0 {
		t.Fatalf("refs after last release = %d, want 0 — watcher must be torn down", got)
	}
	if m.healthy(ws) {
		t.Error("healthy = true after the last release; the watcher is gone")
	}
}

func TestProjectWatchManager_SymlinkAliasSharesWatcher(t *testing.T) {
	m, _ := testWatchManager(t, nil)
	realDir := watchedTempDir(t, m)
	link := filepath.Join(watchedTempDir(t, m), "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	m.acquire(realDir)
	m.acquire(link)
	if got := m.refs(realDir); got != 2 {
		t.Fatalf("refs = %d, want 2 — symlink and real path must share one watcher", got)
	}
	m.release(realDir)
	m.release(link)
	if got := m.refs(realDir); got != 0 {
		t.Fatalf("refs = %d, want 0 after both spellings released", got)
	}
}

func TestProjectWatchManager_DispatchesOnWrite(t *testing.T) {
	m, sig := testWatchManager(t, nil)
	ws := watchedTempDir(t, m)
	writeProjectCfg(t, ws, "[edits]\nstrict = true\n")
	m.acquire(ws)

	writeProjectCfg(t, ws, "[edits]\nstrict = false\n")
	awaitDispatch(t, sig, paths.Canonical(ws))
}

func TestProjectWatchManager_DispatchesOnDelete(t *testing.T) {
	m, sig := testWatchManager(t, nil)
	ws := watchedTempDir(t, m)
	writeProjectCfg(t, ws, "[edits]\nstrict = true\n")
	m.acquire(ws)

	if err := os.Remove(filepath.Join(ws, ".plumb", "config.toml")); err != nil {
		t.Fatal(err)
	}
	awaitDispatch(t, sig, paths.Canonical(ws))
}

func TestProjectWatchManager_ConfigCreatedAfterAttach(t *testing.T) {
	m, sig := testWatchManager(t, nil)
	ws := watchedTempDir(t, m) // no .plumb yet — the watcher must see it appear
	m.acquire(ws)

	writeProjectCfg(t, ws, "[edits]\nstrict = true\n")
	awaitDispatch(t, sig, paths.Canonical(ws))
}

// TestProjectWatchManager_ConfigCreatedInExistingPlumbDir covers the common
// case the root watch cannot see: .plumb already exists (it holds the
// databases) and config.toml appears inside it later. The config watcher
// watches only the file, so the stat tick attaches it.
func TestProjectWatchManager_ConfigCreatedInExistingPlumbDir(t *testing.T) {
	m, sig := testWatchManager(t, nil)
	ws := watchedTempDir(t, m)
	if err := os.MkdirAll(filepath.Join(ws, ".plumb"), 0o755); err != nil {
		t.Fatal(err)
	}
	m.acquire(ws)

	writeProjectCfg(t, ws, "[edits]\nstrict = true\n")
	awaitDispatch(t, sig, paths.Canonical(ws))
	// And the attach is live: a later in-place edit dispatches too.
	noDispatchWithin(t, sig, 2*m.debounce)
	writeProjectCfg(t, ws, "[edits]\nstrict = false\n")
	awaitDispatch(t, sig, paths.Canonical(ws))
}

func TestProjectWatchManager_DebounceBurstCollapsesToOneDispatch(t *testing.T) {
	m, sig := testWatchManager(t, nil)
	ws := watchedTempDir(t, m)
	writeProjectCfg(t, ws, "")
	m.acquire(ws)

	start := time.Now()
	for range 5 {
		writeProjectCfg(t, ws, "[edits]\nstrict = true\n")
	}
	// The burst must finish well inside one debounce window, or the rest of
	// this test is asserting against a race rather than against the debouncer
	// (at a 30ms window it was the race that failed on CI, not the
	// code). Five small writes take microseconds; failing here means the
	// window is too small for the machine, which is a test bug worth saying
	// out loud rather than a coalescing bug.
	if burst := time.Since(start); burst >= m.debounce {
		t.Fatalf("the write burst took %s, which is not inside the %s debounce window — raise testDebounce; this says nothing about coalescing", burst, m.debounce)
	}
	// Nothing may have dispatched yet: every event landed inside one window,
	// so the debouncer must still be deferring. This is the half that actually
	// proves coalescing, and it is deterministic — the writes are three orders
	// of magnitude faster than the window.
	select {
	case ws := <-sig:
		t.Fatalf("dispatched for %s before the debounce window elapsed — the burst was not coalesced", ws)
	default:
	}
	awaitDispatch(t, sig, paths.Canonical(ws))
	// And exactly one: a second dispatch a full window later means the burst
	// produced more than one reload.
	noDispatchWithin(t, sig, 2*m.debounce)
}

func TestProjectWatchManager_NeverReloadsAnotherWorkspace(t *testing.T) {
	m, sig := testWatchManager(t, nil)
	wsA, wsB := watchedTempDir(t, m), watchedTempDir(t, m)
	writeProjectCfg(t, wsA, "")
	m.acquire(wsA)
	m.acquire(wsB)

	writeProjectCfg(t, wsA, "[edits]\nstrict = true\n")
	awaitDispatch(t, sig, paths.Canonical(wsA))
	// B has no config and was never touched: any further dispatch is a leak.
	noDispatchWithin(t, sig, 2*m.debounce)
}

func TestProjectWatchManager_NoDispatchAfterLastRelease(t *testing.T) {
	m, sig := testWatchManager(t, nil)
	ws := watchedTempDir(t, m)
	writeProjectCfg(t, ws, "")
	m.acquire(ws)
	m.release(ws)

	writeProjectCfg(t, ws, "[edits]\nstrict = true\n")
	noDispatchWithin(t, sig, 2*m.debounce)
}

// TestProjectWatchManager_DispatchesOnAtomicRenameSave covers the editor
// atomic-save pattern — write a sibling temp file, rename it over
// config.toml — which swaps the inode the change lands on. The temp write
// itself must NOT dispatch (it is not config.toml); the rename must.
func TestProjectWatchManager_DispatchesOnAtomicRenameSave(t *testing.T) {
	m, sig := testWatchManager(t, nil)
	ws := watchedTempDir(t, m)
	writeProjectCfg(t, ws, "[edits]\nstrict = true\n")
	m.acquire(ws)

	tmp := filepath.Join(ws, ".plumb", "config.toml.tmp")
	if err := os.WriteFile(tmp, []byte("[edits]\nstrict = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	noDispatchWithin(t, sig, 2*m.debounce)
	if err := os.Rename(tmp, filepath.Join(ws, ".plumb", "config.toml")); err != nil {
		t.Fatal(err)
	}
	awaitDispatch(t, sig, paths.Canonical(ws))
}

// TestProjectWatchManager_PlumbDirSwapKeepsWatching is the review-blocker
// regression: removing and recreating .plumb wholesale (git clean, an
// editor's directory sync, re-init) kills the OS watch on the old inode.
// The watcher must re-arm on the recreated directory — before the fix the
// latch stayed set and every later config.toml edit was silently invisible,
// with healthy() still true so the poll fallback never engaged.
func TestProjectWatchManager_PlumbDirSwapKeepsWatching(t *testing.T) {
	m, sig := testWatchManager(t, nil)
	ws := watchedTempDir(t, m)
	writeProjectCfg(t, ws, "[edits]\nstrict = true\n")
	m.acquire(ws)

	if err := os.RemoveAll(filepath.Join(ws, ".plumb")); err != nil {
		t.Fatal(err)
	}
	// The removal itself revokes the config and dispatches.
	awaitDispatch(t, sig, paths.Canonical(ws))

	// Recreate the directory and config; the watcher must re-arm here.
	writeProjectCfg(t, ws, "[edits]\nstrict = false\n")
	awaitDispatch(t, sig, paths.Canonical(ws))

	// The decisive edit: a same-path write AFTER the swap is only visible if
	// the re-armed .plumb watch is live. A blind watcher times out here.
	writeProjectCfg(t, ws, "[edits]\nstrict = true\n")
	awaitDispatch(t, sig, paths.Canonical(ws))
}

// TestProjectWatchManager_DeadWatchesStillReload pins that a watch fsnotify lost
// without saying so costs at most a tick. On kqueue a path removed while fsnotify
// is registering it leaves a dead watch that hides every later path of that name:
// a recreated .plumb from the root watcher, a recreated config.toml from its own
// (#595). Removing both OS watches behind the loop's back is that state, on every
// platform and every run; the stat tick must see each change regardless.
func TestProjectWatchManager_DeadWatchesStillReload(t *testing.T) {
	m, sig := testWatchManager(t, nil)
	watchers := captureWatchers(m)
	ws := watchedTempDir(t, m)
	writeProjectCfg(t, ws, "[edits]\nstrict = true\n")
	m.acquire(ws)
	root, cfg := nextLoopWatchers(t, watchers)
	for _, w := range []*fsnotify.Watcher{root, cfg} {
		watched := w.WatchList()
		if len(watched) == 0 {
			t.Fatal("precondition: an OS watcher watches nothing")
		}
		for _, path := range watched {
			if err := w.Remove(path); err != nil {
				t.Fatalf("kill the watch on %s: %v", path, err)
			}
		}
	}

	if err := os.RemoveAll(filepath.Join(ws, ".plumb")); err != nil {
		t.Fatal(err)
	}
	awaitDispatch(t, sig, paths.Canonical(ws))
	writeProjectCfg(t, ws, "[edits]\nstrict = false\n")
	awaitDispatch(t, sig, paths.Canonical(ws))
	// The file's watch was built afresh, so an in-place edit is seen again too.
	noDispatchWithin(t, sig, 2*m.debounce)
	writeProjectCfg(t, ws, "[edits]\nstrict = true\n")
	awaitDispatch(t, sig, paths.Canonical(ws))
}

// TestProjectWatchManager_FailedRetryWaitsForLoopExit pins the retry gate: a
// watch whose goroutine is STILL RUNNING (failed on a transient fsnotify
// error) must not be respawned by acquire — that would orphan the live
// goroutine's cancel and double-dispatch every change. Only a watch whose
// loop has exited (dead) gets a fresh attempt.
func TestProjectWatchManager_FailedRetryWaitsForLoopExit(t *testing.T) {
	m, _ := testWatchManager(t, nil)
	ws := watchedTempDir(t, m)
	writeProjectCfg(t, ws, "")
	m.acquire(ws)

	root := paths.Canonical(ws)
	m.mu.Lock()
	w := m.watches[root]
	firstReady := w.ready
	w.failed.Store(true) // transient runtime error; the loop is still live
	m.mu.Unlock()

	m.acquire(ws)
	m.mu.Lock()
	if w.ready != firstReady {
		t.Error("acquire respawned a watcher whose run loop is still alive — the live goroutine's cancel would be orphaned")
	}
	m.mu.Unlock()

	// Once the loop has exited, acquire is the natural retry point: a fresh
	// goroutine (new ready channel) and a cleared failed latch.
	m.mu.Lock()
	w.dead.Store(true)
	m.mu.Unlock()
	m.acquire(ws)
	m.mu.Lock()
	respawned := w.ready != firstReady
	failed := w.failed.Load()
	m.mu.Unlock()
	if !respawned {
		t.Error("acquire did not retry a watch whose loop had exited")
	}
	if failed {
		t.Error("failed latch still set after the retry spawned a fresh watcher")
	}
	if got := m.refs(ws); got != 3 {
		t.Fatalf("refs = %d, want 3", got)
	}
}

func TestCollabChangeNotice(t *testing.T) {
	tests := []struct {
		name       string
		prev, next config.CollabConfig
		want       string // substring; "" means no notice
	}{
		{"no change", config.CollabConfig{Mailbox: true}, config.CollabConfig{Mailbox: true}, ""},
		{
			"tuning-only change is silent",
			config.CollabConfig{MaxExchanges: 10},
			config.CollabConfig{MaxExchanges: 3},
			"",
		},
		{
			"cross_project enabled",
			config.CollabConfig{},
			config.CollabConfig{CrossProject: true},
			"now enabled: cross_project",
		},
		{
			"mailbox revoked",
			config.CollabConfig{Mailbox: true},
			config.CollabConfig{},
			"now revoked: mailbox",
		},
		{
			"mixed",
			config.CollabConfig{Mailbox: true},
			config.CollabConfig{Intents: true},
			"enabled: intents; now revoked: mailbox",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := collabChangeNotice(tt.prev, tt.next)
			if tt.want == "" {
				if got != "" {
					t.Errorf("notice = %q, want none", got)
				}
				return
			}
			if got == "" || !strings.Contains(got, tt.want) {
				t.Errorf("notice = %q, want substring %q", got, tt.want)
			}
		})
	}
}

// watchTestSession builds a session wired like handleConn wires it: store,
// watch manager, and a registry entry whose reload hook re-applies the pinned
// workspace's project config.
func watchTestSession(t *testing.T, ctx context.Context, store *config.Store, registry *connRegistry, m *projectConfigWatchManager, id, ws string) *connSession {
	t.Helper()
	s := &connSession{ctx: ctx, store: store, projectWatches: m}
	s.mutate(func(v *sessionView) { v.acquiredRoot = ws })
	registry.add(id, connHandle{
		workspace:     s.workspace,
		reloadProject: s.reapplyPolicy,
		reloadIndex:   s.reapplyIndex,
	})
	t.Cleanup(func() { registry.remove(id) })
	s.applyProjectConfig(ws)
	return s
}

// TestProjectConfigWatcher_TwoSessionsReloadLive is the regression:
// two sessions already attached to one workspace, global cross_project=false.
// Writing (and trusting) a project override must flip BOTH sessions' live
// collab policy through the watcher — no reconnect, no daemon restart, no
// global edit. Revocation (deletion) must reach both, fail-closed. And an
// UNtrusted project asking for cross_project must change nothing.
func TestProjectConfigWatcher_TwoSessionsReloadLive(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir()) // trust store is a temp file
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	root := paths.Canonical(ws)
	writeProjectCfg(t, ws, "[collab]\ncross_project = false\n")

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	store := config.NewStore(config.Defaults()) // global cross_project = false
	registry := newConnRegistry()
	m, sig := testWatchManager(t, registry)

	s1 := watchTestSession(t, ctx, store, registry, m, "s1", ws)
	s2 := watchTestSession(t, ctx, store, registry, m, "s2", ws)
	for i, s := range []*connSession{s1, s2} {
		if s.collabConfig().CrossProject {
			t.Fatalf("session %d: cross_project on before the override exists", i)
		}
	}
	if got := m.refs(ws); got != 2 {
		t.Fatalf("watcher refs = %d, want 2 (one per attached session)", got)
	}

	// An UNTRUSTED project asking for cross_project must change nothing, even
	// though the watcher fires and both sessions re-apply.
	writeProjectCfg(t, ws, "[collab]\ncross_project = true\n")
	awaitDispatch(t, sig, root)
	for i, s := range []*connSession{s1, s2} {
		if s.collabConfig().CrossProject {
			t.Fatalf("session %d: untrusted project config granted cross_project", i)
		}
	}

	// Trust the current content (what `plumb trust` records) — now the same
	// file takes effect on the next watcher tick.
	testkit.GrantTrust(t, ws)
	writeProjectCfg(t, ws, "[collab]\ncross_project = true\n")
	awaitDispatch(t, sig, root)
	for i, s := range []*connSession{s1, s2} {
		if !s.collabConfig().CrossProject {
			t.Fatalf("session %d: trusted cross_project=true did not reach the live session", i)
		}
	}
	// The agent on each session is told, once.
	if n := s1.collabPolicyNotice(); n == "" || !strings.Contains(n, "cross_project") {
		t.Errorf("s1 notice = %q, want a cross_project policy-change notice", n)
	}
	if n := s1.collabPolicyNotice(); n != "" {
		t.Errorf("s1 notice surfaced twice: %q", n)
	}

	// Revocation by deletion is fail-closed and reaches both sessions.
	if err := os.Remove(filepath.Join(ws, ".plumb", "config.toml")); err != nil {
		t.Fatal(err)
	}
	awaitDispatch(t, sig, root)
	for i, s := range []*connSession{s1, s2} {
		if s.collabConfig().CrossProject {
			t.Fatalf("session %d: cross_project survived deletion of the file that granted it", i)
		}
	}
}

// TestProjectConfigWatcher_InvalidTOMLFailsClosed drives a broken config.toml
// through the watcher DISPATCH (not just the apply path, which
// config_failclosed_test.go pins directly): the session must fall back to the
// global config whole — a half-applied or stale project view is not
// acceptable.
func TestProjectConfigWatcher_InvalidTOMLFailsClosed(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	root := paths.Canonical(ws)
	writeProjectCfg(t, ws, "[edits]\nstrict = true\n")

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	store := config.NewStore(config.Defaults()) // global strict = false
	registry := newConnRegistry()
	m, sig := testWatchManager(t, registry)
	s := watchTestSession(t, ctx, store, registry, m, "s1", ws)
	if !s.isStrict() {
		t.Fatal("valid project config did not apply strict = true")
	}

	writeProjectCfg(t, ws, "this is not [valid toml")
	awaitDispatch(t, sig, root)
	if s.isStrict() {
		t.Error("invalid TOML left the previous project config in place — must fail closed to the global config")
	}
}

// TestReconcileProjectConfig_FallbackOnlyWhenWatcherUnhealthy pins the poll's
// new role: with a healthy watcher it is a no-op; with a failed/absent one it
// reconciles exactly as the old 30s poll did.
func TestReconcileProjectConfig_FallbackOnlyWhenWatcherUnhealthy(t *testing.T) {
	ws := t.TempDir()
	writeProjectCfg(t, ws, "[edits]\nstrict = false\n")

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	store := config.NewStore(config.Defaults())
	m, _ := testWatchManager(t, nil)
	s := &connSession{ctx: ctx, store: store, projectWatches: m}
	s.mutate(func(v *sessionView) { v.acquiredRoot = ws })
	s.applyProjectConfig(ws)

	// Watcher healthy: a file change the watcher has not dispatched yet is NOT
	// the poll's business.
	writeProjectCfg(t, ws, "[edits]\nstrict = true\n")
	s.reconcileProjectConfig()
	if s.isStrict() {
		t.Error("poll applied the config while the watcher was healthy — it must defer to the watcher")
	}

	// Watcher failed: the poll owns the workspace again.
	m.mu.Lock()
	m.watches[paths.Canonical(ws)].failed.Store(true)
	m.mu.Unlock()
	s.reconcileProjectConfig()
	if !s.isStrict() {
		t.Error("poll did not reconcile while the watcher was failed")
	}
	if !s.view().fallbackWarned {
		t.Error("fallbackWarned not latched; the once-per-engagement warning could flap every 30s")
	}

	// No manager wired at all (unit-test construction): the poll still works,
	// exactly as before the watcher was added.
	s2 := &connSession{ctx: ctx, store: store}
	s2.mutate(func(v *sessionView) { v.acquiredRoot = ws })
	writeProjectCfg(t, ws, "[edits]\nstrict = false\n")
	s2.reconcileProjectConfig()
	if s2.view().lastCfgMtime.IsZero() {
		t.Error("poll with no manager did not run checkAndReloadConfig")
	}
}
