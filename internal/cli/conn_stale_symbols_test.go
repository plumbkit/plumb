package cli

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/tools"
	"github.com/plumbkit/plumb/internal/topology"
	goext "github.com/plumbkit/plumb/internal/topology/extractors/golang"
)

// The peer's diffs come from the real history.db through historyDiffs; only the
// index is opened here, since the rig starts no topology pool.
func TestStaleSymbols_FromRecordedHistory(t *testing.T) {
	r := newAttribRig(t)
	a, b := r.session("a"), r.session("b")
	path := r.file("f.go", "package p\n\nfunc Allow() int {\n\treturn 1\n}\n\nfunc Reset() int {\n\treturn 2\n}\n")
	mtime, _ := r.read(a, path)
	r.read(b, path)
	// Two peer writes, so the version A read is two diffs back.
	for _, e := range [][2]string{{"return 1", "return 10"}, {"return 10", "return 11"}} {
		if _, err := r.edit(b, path, e[0], e[1], nil); err != nil {
			t.Fatalf("peer edit: %v", err)
		}
	}
	store, err := topology.Open(r.root, config.TopologyConfig{MaxFileSizeBytes: 512 * 1024}, []topology.Extractor{goext.New()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if nodes, _ := store.SymbolsInFile(t.Context(), path); len(nodes) > 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("f.go was not indexed")
		}
	}

	r.settle()
	wd := a.buildWriteDeps()
	if wd.StaleSymbols.Index == nil || wd.StaleSymbols.Diffs == nil {
		t.Fatal("buildWriteDeps left the symbol hooks unwired")
	}
	wd.StaleSymbols.Index = func(context.Context) *topology.Store { return store }
	_, err = tools.NewEditFile(wd).Execute(context.Background(), attribJSON(t, map[string]any{
		"file_path":      path,
		"expected_mtime": mtime,
		"edits":          []map[string]string{{"old_string": "return 2", "new_string": "return 3"}},
	}))
	if err == nil {
		t.Fatal("the stale edit must be refused")
	}
	for _, want := range []string{"cause: peer", "their change: Allow (line 4", "your edit: Reset — disjoint from their change"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("want %q in:\n%v", want, err)
		}
	}
}
