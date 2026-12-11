package tools

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/topology"
	goext "github.com/plumbkit/plumb/internal/topology/extractors/golang"
	"github.com/plumbkit/plumb/internal/topology/extractors/treesitter"
)

// context_index_building_test.go — a pack read from an index on its first full
// pass says so, and one read from a complete index the daemon has just
// reopened does not.

// openPausedStore opens root's index with its first pass paced to one file and
// then a pause far longer than any test, so it stays on that pass, deterministically,
// until it is closed (the pause gives way to Stop). It returns once the pass has
// indexed its first file and is running.
func openPausedStore(t *testing.T, root string) *topology.Store {
	t.Helper()
	return openPacedStore(t, root, time.Hour)
}

// openPacedStore is openPausedStore with the pause between files set to pause.
func openPacedStore(t *testing.T, root string, pause time.Duration) *topology.Store {
	t.Helper()
	cfg := config.TopologyConfig{MaxFileSizeBytes: 512 * 1024, ResyncBatch: 1, ResyncPauseMs: int(pause / time.Millisecond)}
	s, err := topology.Open(root, cfg,
		[]topology.Extractor{goext.New(), treesitter.NewPython(), treesitter.NewMarkdown()})
	if err != nil {
		t.Fatalf("topology.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		n, _ := s.IndexedFileCount(context.Background())
		if h := s.Health(); n >= 1 && h.State == "running" {
			return s
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the paused pass never started: %+v", s.Health())
	return nil
}

// TestContextForTask_LabelsAPackFromAFirstBuild: an agent's first call in a fresh
// worktree reaches an index that holds a sliver of the tree. The pack leads with
// that, and the seed it could not resolve and the tests it could not find say they
// may simply not be indexed yet, rather than reading as a complete "none".
func TestContextForTask_LabelsAPackFromAFirstBuild(t *testing.T) {
	root := copyShopFixture(t)
	store := openPausedStore(t, root)
	if h := store.Health(); h.Built || h.Failing {
		t.Fatalf("control: a first pass must be neither built nor failing, got %+v", h)
	}
	s := newShopTool(t, store, root)
	pack := s.collect(t, map[string]any{"files": []string{"cart/cart.go"}, "symbols": []string{"pricing/discount.go#Apply"}, "intent": contextIntentChange})

	if len(pack.Gaps) == 0 || !strings.HasPrefix(pack.Gaps[0], "the topology index is still being built") {
		t.Fatalf("the pack does not lead with the first-build label: gaps = %q", pack.Gaps)
	}
	n, _ := store.IndexedFileCount(context.Background())
	if want := indexBuildingNote(n); pack.Gaps[0] != want {
		t.Errorf("lead gap = %q, want %q", pack.Gaps[0], want)
	}
	var miss *contextMiss
	for i := range pack.Misses {
		if pack.Misses[i].Input == "pricing/discount.go#Apply" {
			miss = &pack.Misses[i]
		}
	}
	if miss == nil || !miss.NoMatch || !strings.Contains(miss.Reason, "the index is still being built") {
		t.Errorf("the unindexed symbol seed does not say the index is being built: %+v", miss)
	}
	if !containsPrefix(pack.Gaps, "affected tests: the index lists none for these seeds so far, but it is still being built") {
		t.Errorf("the empty test estimate does not say the index is being built: gaps = %q", pack.Gaps)
	}
	if containsPrefix(pack.Gaps, "affected tests: the index lists none for these seeds; that is not proof") {
		t.Errorf("the empty test estimate also carries the complete-index wording: gaps = %q", pack.Gaps)
	}
	if out := renderContextPack(pack); !strings.Contains(out, "the topology index is still being built") {
		t.Error("the rendered pack drops the first-build label")
	}

	// Only a seed the index found no declaration for is reworded: a miss for any
	// other reason means the same whatever the index holds.
	other := s.collect(t, map[string]any{"files": []string{"cart/missing.go"}, "intent": contextIntentChange})
	if len(other.Misses) == 0 {
		t.Fatal("control: a file seed that does not exist must be a miss")
	}
	for _, m := range other.Misses {
		if m.NoMatch || strings.Contains(m.Reason, "still being built") {
			t.Errorf("a miss for another reason was reworded as a first-build miss: %+v", m)
		}
	}
}

// TestTopology_AFailedFirstPassIsNotRecordedBuilt: the built marker is persisted,
// so a first pass whose cycle fails must not set it. If it did, the next daemon,
// whose failing flag starts clear, would read the half-built index as complete
// during its startup pass: the false "complete" the label exists to prevent.
func TestTopology_AFailedFirstPassIsNotRecordedBuilt(t *testing.T) {
	root := copyShopFixture(t)
	store := openPacedStore(t, root, 300*time.Millisecond)
	// The pass is between its first and second file: fail every later write.
	_ = injectPersistFault(t, root)
	waitForHealth(t, store, "failing", func(h topology.Health) bool { return h.Failing })
	if h := store.Health(); h.Built {
		t.Fatalf("a first pass that failed is recorded as built: %+v", h)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openPausedStore(t, root)
	if h := reopened.Health(); h.Built || h.Failing {
		t.Fatalf("after a restart the half-built index must read as unbuilt (and not failing yet), got %+v", h)
	}
	s := newShopTool(t, reopened, root)
	pack := s.collect(t, map[string]any{"files": []string{"cart/cart.go"}, "intent": contextIntentChange})
	if len(pack.Gaps) == 0 || !strings.HasPrefix(pack.Gaps[0], "the topology index is still being built") {
		t.Errorf("the reopened half-built index is not labelled: gaps = %q", pack.Gaps)
	}
}

// TestTopology_AStoppedFirstPassIsNotRecordedBuilt: closing a store mid first
// pass aborts the resync walk, which reports success. That must not persist the
// built marker, or the reopened half-built index would read as complete and
// carry no incomplete notice (#733 review).
func TestTopology_AStoppedFirstPassIsNotRecordedBuilt(t *testing.T) {
	root := copyShopFixture(t)
	store := openPausedStore(t, root)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openPausedStore(t, root)
	if h := reopened.Health(); h.Built {
		t.Fatalf("a first pass cut short by Close is recorded as built: %+v", h)
	}
	tool := NewTopologyAffected(func(context.Context) *topology.Store { return reopened })
	out, err := tool.Execute(context.Background(), []byte(`{"files":["cart/cart.go"]}`))
	if err != nil {
		out = err.Error()
	}
	if !strings.Contains(out, "⚠ INCOMPLETE INDEX") {
		t.Errorf("the reopened half-built index answers unlabelled:\n%s", out)
	}
}

// TestContextForTask_DoesNotLabelAReopenedCompleteIndex is the positive control:
// a complete index the daemon reopens runs its startup pass too, and while that
// pass runs nothing in memory has seen a pass finish (LastSync is zero). The pack
// must not call that index unbuilt: the completed pass is on disk.
func TestContextForTask_DoesNotLabelAReopenedCompleteIndex(t *testing.T) {
	root := copyShopFixture(t)
	first := openShopStore(t, root) // indexes the whole fixture and finishes its first pass
	if !first.Health().Built {
		t.Fatalf("control: a finished first pass must be recorded as built, got %+v", first.Health())
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	store := openPausedStore(t, root) // the same index, reopened, its startup pass held
	h := store.Health()
	if !h.LastSync.IsZero() || h.State != "running" {
		t.Fatalf("control: the reopened index's startup pass must be in flight with no sync yet, got %+v", h)
	}
	if !h.Built {
		t.Fatalf("a reopened complete index reads as unbuilt: %+v", h)
	}
	s := newShopTool(t, store, root)
	pack := s.collect(t, map[string]any{"symbols": []string{"pricing/discount.go#Apply"}, "intent": contextIntentChange})
	for _, g := range pack.Gaps {
		if strings.Contains(g, "still being built") {
			t.Errorf("a reopened complete index is labelled as being built: %q", g)
		}
	}
	if len(pack.Seeds) == 0 {
		t.Error("control: the reopened index must resolve the seed its first pass indexed")
	}
}

func TestIndexBuilding(t *testing.T) {
	for _, tc := range []struct {
		name string
		h    topology.Health
		want bool
	}{
		{"first pass running", topology.Health{State: "running"}, true},
		{"before the first pass is picked up", topology.Health{State: "idle"}, true},
		{"built, startup pass after a restart", topology.Health{State: "running", Built: true}, false},
		{"built and idle", topology.Health{State: "idle", Built: true, LastSync: time.Now()}, false},
		{"failing (worded by the health note instead)", topology.Health{State: "error", Failing: true}, false},
		{"no indexer attached", topology.Health{State: "stopped"}, false},
	} {
		if got := indexBuilding(tc.h); got != tc.want {
			t.Errorf("%s: indexBuilding(%+v) = %v, want %v", tc.name, tc.h, got, tc.want)
		}
	}
}

func containsPrefix(list []string, prefix string) bool {
	for _, s := range list {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

// TestTopologyAffected_LabelsAnAnswerFromAFirstBuild is a regression test: on a
// fresh worktree topology_affected answered "(none found)" from an index that
// held a sliver of the tree, with nothing to say so. The answer now leads with
// the incomplete-index notice.
func TestTopologyAffected_LabelsAnAnswerFromAFirstBuild(t *testing.T) {
	root := copyShopFixture(t)
	store := openPausedStore(t, root)
	if h := store.Health(); h.Built || h.Failing {
		t.Fatalf("control: a first pass must be neither built nor failing, got %+v", h)
	}
	tool := NewTopologyAffected(func(context.Context) *topology.Store { return store })
	out, err := tool.Execute(context.Background(), []byte(`{"files":["cart/cart.go"]}`))
	if err != nil {
		out = err.Error()
	}
	if !strings.HasPrefix(out, "⚠ INCOMPLETE INDEX — ") {
		t.Fatalf("an answer from a half-built index does not lead with the incomplete notice:\n%s", out)
	}

	// The error path carries it too: a "not in the index" from a half-built
	// index is the absence answer that most needs it.
	if err := withIndexHealthErr(store, errors.New("symbol not found in the index")); !strings.Contains(err.Error(), "⚠ INCOMPLETE INDEX") {
		t.Errorf("an error from a half-built index lacks the incomplete notice: %v", err)
	}
}
