package lsppool

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/testkit"
)

// TestPool_SlowWatcherDoesNotBlockAnotherRoot: a start whose file watcher is
// still walking root A neither holds the pool mutex nor stalls an acquire for
// root B; the wake path builds its watcher unlocked too.
func TestPool_SlowWatcherDoesNotBlockAnotherRoot(t *testing.T) {
	pool, ctx := fastWarmingPool(t, time.Minute)
	defer pool.Close()
	rootA, rootB := goModRoot(t), goModRoot(t)
	var probe testkit.MutexProbe
	var builtB atomic.Int32
	release := make(chan struct{})
	entered := make(chan struct{}, 4)
	pool.watcherFactory = func(root string, _ *clientProxy) (*lspFSWatcher, error) {
		probe.Probe(&pool.mu)
		if root == rootB {
			builtB.Add(1)
		}
		if root == rootA {
			entered <- struct{}{}
			<-release
		}
		return nil, errSeam // "watcher unavailable": the entry runs without one
	}

	go func() { _, _ = pool.Acquire(ctx, rootA, "go", true) }()
	<-entered
	var errB error
	testkit.Within(t, "acquire of root B", func() { _, errB = pool.Acquire(ctx, rootB, "go", true) })
	if errB != nil {
		t.Errorf("acquire B: %v", errB)
	}
	close(release)
	if probe.Held() {
		t.Fatal("the watcher was built under the pool mutex")
	}

	// The wake path: hibernate B and acquire it again.
	e := pool.lookup(rootB, "go")
	pool.hibernateEntry(e)
	if _, err := pool.Acquire(ctx, rootB, "go", true); err != nil {
		t.Fatalf("wake B: %v", err)
	}
	if probe.Held() {
		t.Fatal("the watcher was rebuilt under the pool mutex on wake")
	}
	if n := builtB.Load(); n != 2 {
		t.Fatalf("root B's watcher was built %d times, want 2 (the start and the wake)", n)
	}
}

// TestPool_AttachWatcherSkipsAnEntryThatLeft: a watcher finished after its entry
// was hibernated is stopped, not attached to a stopped server.
func TestPool_AttachWatcherSkipsAnEntryThatLeft(t *testing.T) {
	pool, ctx := fastWarmingPool(t, time.Minute)
	defer pool.Close()
	root := goModRoot(t)
	var built atomic.Int32
	pool.watcherFactory = func(string, *clientProxy) (*lspFSWatcher, error) {
		built.Add(1)
		return nil, errSeam
	}
	e, err := pool.Acquire(ctx, root, "go", true)
	if err != nil {
		t.Fatal(err)
	}
	pool.hibernateEntry(e)
	w, err := newLSPFSWatcher(root, e.Client)
	if err != nil {
		t.Skipf("no file watcher on this platform: %v", err)
	}
	pool.watcherFactory = func(string, *clientProxy) (*lspFSWatcher, error) { return w, nil }
	pool.attachWatcher(e)
	pool.mu.Lock()
	attached := e.watcher
	pool.mu.Unlock()
	if attached != nil {
		t.Fatal("a watcher was attached to a hibernated entry")
	}
}

// watcherStopped reports whether w has been stopped.
func watcherStopped(w *lspFSWatcher) bool {
	select {
	case <-w.done:
		return true
	default:
		return false
	}
}

// TestPool_AttachWatcherAfterCloseStopsIt: a watcher whose build finishes after
// close() swept the pool is stopped, not attached — close() keeps the entries
// in the map, so only the closed flag can tell.
func TestPool_AttachWatcherAfterCloseStopsIt(t *testing.T) {
	pool, ctx := fastWarmingPool(t, time.Minute)
	pool.watcherFactory = func(string, *clientProxy) (*lspFSWatcher, error) { return nil, errSeam }
	root := goModRoot(t)
	e, err := pool.Acquire(ctx, root, "go", true)
	if err != nil {
		t.Fatal(err)
	}
	w, err := newLSPFSWatcher(root, e.Client)
	if err != nil {
		t.Skipf("no file watcher on this platform: %v", err)
	}
	pool.Close()
	pool.watcherFactory = func(string, *clientProxy) (*lspFSWatcher, error) { return w, nil }
	pool.attachWatcher(e)
	pool.mu.Lock()
	attached := e.watcher
	pool.mu.Unlock()
	if attached != nil {
		t.Fatal("a watcher was attached to an entry close() had already swept")
	}
	if !watcherStopped(w) {
		t.Fatal("the unattached watcher was left running")
	}
}

// TestRestartSwift_RebuildsTheWatcher: a Swift restart wakes the entry and
// rebuilds its file watcher (hibernation dropped it).
func TestRestartSwift_RebuildsTheWatcher(t *testing.T) {
	pool := &Pool{
		entries:    make(map[poolKey]*Entry),
		baseCtx:    t.Context(),
		cacheTTL:   time.Minute,
		startGrace: time.Second,
	}
	defer pool.Close()
	var built atomic.Int32
	pool.watcherFactory = func(string, *clientProxy) (*lspFSWatcher, error) {
		built.Add(1)
		return nil, errSeam
	}
	root := t.TempDir()
	release := make(chan struct{})
	close(release)
	var outcome error
	swiftEntryWithControllableStart(t, pool, root, nil, release, &outcome)
	if err := runRestartSwift(t, pool, root, 5*time.Second); err != nil {
		t.Fatalf("restartSwift: %v", err)
	}
	if built.Load() == 0 {
		t.Fatal("restartSwift did not rebuild the file watcher")
	}
}

// TestPool_AttachWatcherSkipsAnEntryTornDown: a watcher built for an entry that
// was torn down meanwhile (removed from the map, state untouched) is stopped,
// not attached.
func TestPool_AttachWatcherSkipsAnEntryTornDown(t *testing.T) {
	pool, ctx := fastWarmingPool(t, time.Minute)
	defer pool.Close()
	pool.watcherFactory = func(string, *clientProxy) (*lspFSWatcher, error) { return nil, errSeam }
	root := goModRoot(t)
	e, err := pool.Acquire(ctx, root, "go", true)
	if err != nil {
		t.Fatal(err)
	}
	w, err := newLSPFSWatcher(root, e.Client)
	if err != nil {
		t.Skipf("no file watcher on this platform: %v", err)
	}
	pool.mu.Lock()
	delete(pool.entries, poolKey{root, "go"})
	pool.mu.Unlock()
	pool.watcherFactory = func(string, *clientProxy) (*lspFSWatcher, error) { return w, nil }
	pool.attachWatcher(e)
	pool.mu.Lock()
	attached := e.watcher
	pool.mu.Unlock()
	if attached != nil || !watcherStopped(w) {
		t.Fatalf("a torn-down entry got a watcher (attached %v, stopped %v)", attached != nil, watcherStopped(w))
	}
}

var errSeam = errors.New("seam: not opened")
