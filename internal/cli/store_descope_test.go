package cli

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/plumbkit/plumb/internal/collab"
	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/memory"
	"github.com/plumbkit/plumb/internal/testkit"
	"github.com/plumbkit/plumb/internal/topology"
)

// These tests pin that slow work — a file watcher's initial walk, opening a
// topology, memory or collab store — runs WITHOUT the owning pool's mutex, so one
// slow root never stalls another root's acquire. Each slow seam probes the mutex
// with TryLock: a seam run under the lock would find it held.

var errSeam = errors.New("seam: not opened")

// TestTopologyPool_OpenIsUnlockedAndCoalesced: opening one root's store does
// not hold the pool mutex or stall another root, and two acquires of one root
// share a single open.
func TestTopologyPool_OpenIsUnlockedAndCoalesced(t *testing.T) {
	p := newTopologyPool(config.TopologyConfig{Enabled: true})
	defer p.StopAll()
	rootA, rootB := t.TempDir(), t.TempDir()
	var probe testkit.MutexProbe
	var opensA atomic.Int32
	release := make(chan struct{})
	entered := make(chan struct{})
	p.openStore = func(root string, cfg config.TopologyConfig) (*topology.Store, error) {
		probe.Probe(&p.mu)
		if root != rootA {
			return nil, errSeam
		}
		if opensA.Add(1) == 1 {
			close(entered)
			<-release
		}
		return topology.Open(root, cfg, nil)
	}
	cfg := config.TopologyConfig{Enabled: true}
	var first, second *topology.Store
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); first = p.Acquire(rootA, cfg) }()
	<-entered
	wg.Add(1)
	go func() { defer wg.Done(); second = p.Acquire(rootA, cfg) }()
	testkit.Within(t, "Acquire of root B", func() { p.Acquire(rootB, cfg) })
	close(release)
	wg.Wait()
	if probe.Held() {
		t.Fatal("a topology store was opened under the pool mutex")
	}
	if n := opensA.Load(); n != 1 || first == nil || first != second {
		t.Fatalf("root A opened %d times (first %p, second %p); want one shared open", n, first, second)
	}
}

// TestTopologyPool_ReconcileReopensUnlocked: a global retune re-opens every
// store without the pool mutex.
func TestTopologyPool_ReconcileReopensUnlocked(t *testing.T) {
	p := newTopologyPool(config.TopologyConfig{Enabled: true})
	defer p.StopAll()
	root := t.TempDir()
	var probe testkit.MutexProbe
	var opens atomic.Int32
	p.openStore = func(root string, cfg config.TopologyConfig) (*topology.Store, error) {
		probe.Probe(&p.mu)
		opens.Add(1)
		return topology.Open(root, cfg, nil)
	}
	if p.Acquire(root, config.TopologyConfig{Enabled: true}) == nil {
		t.Fatal("control: the first open failed")
	}
	p.Reconcile(globalWith(config.TopologyConfig{Enabled: true, ResyncIntervalMinutes: 7}))
	if opens.Load() != 2 {
		t.Fatalf("opens = %d, want 2 (the reconcile re-open)", opens.Load())
	}
	if probe.Held() {
		t.Fatal("Reconcile re-opened a store under the pool mutex")
	}
}

// TestMemoryPool_OpenIsUnlockedAndClosedAfterShutdown: opening an index does
// not hold the pool mutex or stall another workspace; an open that finishes
// after CloseAll is closed, not published.
func TestMemoryPool_OpenIsUnlockedAndClosedAfterShutdown(t *testing.T) {
	p := newMemoryIndexPool()
	wsA, wsB := t.TempDir(), t.TempDir()
	var probe testkit.MutexProbe
	release := make(chan struct{})
	entered := make(chan struct{})
	p.openIndex = func(ws string) (*memory.Index, error) {
		probe.Probe(&p.mu)
		if ws != wsA {
			return nil, errSeam
		}
		close(entered)
		<-release
		return memory.OpenIndex(ws)
	}
	result := make(chan *memory.Index, 1)
	go func() { result <- p.Acquire(wsA) }()
	<-entered
	testkit.Within(t, "Acquire of workspace B", func() { p.Acquire(wsB) })
	p.CloseAll()
	close(release)
	if ix := <-result; ix != nil {
		t.Fatal("an index opened after CloseAll was handed out")
	}
	p.mu.Lock()
	n := len(p.indexes)
	p.mu.Unlock()
	if n != 0 {
		t.Fatal("an index opened after CloseAll was published")
	}
	if probe.Held() {
		t.Fatal("an index was opened under the pool mutex")
	}
}

// TestCollabPool_OpenIsUnlocked: opening a collab store (its schema migration)
// does not hold the pool mutex or stall another store, the global one included.
func TestCollabPool_OpenIsUnlocked(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	p := newCollabPool()
	defer p.closeAll()
	wsA, wsB := t.TempDir(), t.TempDir()
	var probe testkit.MutexProbe
	release := make(chan struct{})
	entered := make(chan struct{})
	p.openStore = func(ws string, global bool) (*collab.Store, error) {
		probe.Probe(&p.mu)
		if ws == wsA {
			close(entered)
			<-release
		}
		if global {
			return collab.OpenGlobal()
		}
		return collab.Open(ws)
	}
	got := make(chan *collab.Store, 1)
	go func() { got <- p.acquire(wsA) }()
	<-entered
	var storeB *collab.Store
	testkit.Within(t, "acquire of workspace B", func() { storeB = p.acquire(wsB) })
	if storeB == nil {
		t.Error("acquire B failed")
	}
	testkit.Within(t, "acquire of the global store", func() { p.acquireGlobal() })
	close(release)
	if <-got == nil {
		t.Fatal("acquire A failed")
	}
	if probe.Held() {
		t.Fatal("a collab store was opened under the pool mutex")
	}
	_ = context.Background()
}
