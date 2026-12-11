package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/memory"
	"github.com/plumbkit/plumb/internal/topology"
	goext "github.com/plumbkit/plumb/internal/topology/extractors/golang"
	"github.com/plumbkit/plumb/internal/topology/extractors/treesitter"
)

const wsSearchGoFixture = `package demo

// AcquireDaemonLock serialises daemon startup.
func AcquireDaemonLock() {}
`

const wsSearchDocFixture = `# Daemon locking

How the daemon lock works.
`

// openWorkspaceSearchFixture builds a workspace with one Go symbol, one
// Markdown section, and one memory, all indexed, and returns a wired tool.
func openWorkspaceSearchFixture(t *testing.T) (*WorkspaceSearch, string) {
	t.Helper()
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "demo.go"), []byte(wsSearchGoFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "guide.md"), []byte(wsSearchDocFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := topology.Open(ws, config.TopologyConfig{MaxFileSizeBytes: 512 * 1024},
		[]topology.Extractor{goext.New(), treesitter.NewMarkdown()})
	if err != nil {
		t.Fatalf("topology.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ix, err := memory.OpenIndex(ws)
	if err != nil {
		t.Fatalf("memory.OpenIndex: %v", err)
	}
	t.Cleanup(func() { _ = ix.Close() })
	if err := memory.WriteIndexed(ix, ws, "daemon-locking", "The daemon lock is a flock.", "Why daemon locking works this way"); err != nil {
		t.Fatalf("WriteIndexed: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		// One term that matches all topology fixtures (FTS is AND-of-terms).
		hits, _ := store.Search(context.Background(), "daemon", topology.SearchOpts{Limit: 10})
		if len(hits) >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	tool := NewWorkspaceSearch(func(context.Context) string { return ws }, func(context.Context) *topology.Store { return store }).
		WithMemoryIndex(func() *memory.Index { return ix })
	return tool, ws
}

func runWorkspaceSearch(t *testing.T, tool *WorkspaceSearch, args map[string]any) string {
	t.Helper()
	raw, _ := json.Marshal(args)
	out, err := tool.Execute(context.Background(), raw)
	if err != nil {
		t.Fatalf("Execute(%v): %v", args, err)
	}
	return out
}

func TestWorkspaceSearch_AllCorporaLabelled(t *testing.T) {
	tool, _ := openWorkspaceSearchFixture(t)
	out := runWorkspaceSearch(t, tool, map[string]any{"query": "daemon"})

	for _, want := range []string{"[code]", "[docs]", "[memory]"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %s hit:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "exact_match=false") {
		t.Errorf("output must state exact_match=false:\n%s", out)
	}
	if !strings.Contains(out, "source=topology-fts") || !strings.Contains(out, "source=memory-fts") {
		t.Errorf("results must state their source:\n%s", out)
	}
	if !strings.Contains(out, "why=") || !strings.Contains(out, "score=") || !strings.Contains(out, "field=") {
		t.Errorf("results must carry why/score/field labels:\n%s", out)
	}
}

// TestWorkspaceSearch_DocsNotStarvedByCode: the docs corpus has its own query
// budget — in a code-heavy workspace where dozens of symbols match the query,
// the Markdown section must still surface instead of being crowded out of a
// shared ranked list by higher-volume code hits.
func TestWorkspaceSearch_DocsNotStarvedByCode(t *testing.T) {
	ws := t.TempDir()
	var src strings.Builder
	src.WriteString("package demo\n\n")
	for i := range 40 {
		fmt.Fprintf(&src, "// DaemonHelper%02d touches the daemon lock.\nfunc DaemonHelper%02d() {}\n\n", i, i)
	}
	if err := os.WriteFile(filepath.Join(ws, "demo.go"), []byte(src.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "guide.md"), []byte(wsSearchDocFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := topology.Open(ws, config.TopologyConfig{MaxFileSizeBytes: 512 * 1024},
		[]topology.Extractor{goext.New(), treesitter.NewMarkdown()})
	if err != nil {
		t.Fatalf("topology.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		code, _ := store.Search(context.Background(), "daemon", topology.SearchOpts{Limit: 50})
		docs, _ := store.Search(context.Background(), "daemon", topology.SearchOpts{Limit: 5, Language: "markdown"})
		if len(code) >= 20 && len(docs) >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	tool := NewWorkspaceSearch(func(context.Context) string { return ws }, func(context.Context) *topology.Store { return store })
	out := runWorkspaceSearch(t, tool, map[string]any{"query": "daemon", "limit": 6, "corpora": []string{"code", "docs"}})
	if !strings.Contains(out, "[docs]") {
		t.Errorf("docs corpus starved by code hits — expected a [docs] result:\n%s", out)
	}
	if !strings.Contains(out, "[code]") {
		t.Errorf("expected [code] results too:\n%s", out)
	}
}

func TestWorkspaceSearch_MemoryOnlyDegradation(t *testing.T) {
	// No topology store: code/docs report missing, memory still serves.
	ws := t.TempDir()
	ix, err := memory.OpenIndex(ws)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ix.Close() })
	if err := memory.WriteIndexed(ix, ws, "daemon-locking", "The daemon lock is a flock.", "Why daemon locking works"); err != nil {
		t.Fatal(err)
	}

	tool := NewWorkspaceSearch(func(context.Context) string { return ws }, func(context.Context) *topology.Store { return nil }).
		WithMemoryIndex(func() *memory.Index { return ix })
	out := runWorkspaceSearch(t, tool, map[string]any{"query": "daemon locking"})

	if !strings.Contains(out, "code/docs=missing") {
		t.Errorf("topology corpora must report missing:\n%s", out)
	}
	if !strings.Contains(out, "[memory] daemon-locking") {
		t.Errorf("memory corpus should still serve:\n%s", out)
	}
}

func TestWorkspaceSearch_NoMemoryIndexReportsMissing(t *testing.T) {
	tool, _ := openWorkspaceSearchFixture(t)
	tool.memFn = nil
	out := runWorkspaceSearch(t, tool, map[string]any{"query": "daemon"})

	if !strings.Contains(out, "memory=missing") {
		t.Errorf("absent memory index must report missing:\n%s", out)
	}
	if strings.Contains(out, "[memory]") {
		t.Errorf("no memory hits expected without an index:\n%s", out)
	}
}

func TestWorkspaceSearch_CorporaFilter(t *testing.T) {
	tool, _ := openWorkspaceSearchFixture(t)
	out := runWorkspaceSearch(t, tool, map[string]any{"query": "daemon", "corpora": []string{"memory"}})

	if strings.Contains(out, "[code]") || strings.Contains(out, "[docs]") {
		t.Errorf("corpora filter must exclude topology hits:\n%s", out)
	}
	if !strings.Contains(out, "code/docs=skipped") {
		t.Errorf("skipped corpora must be labelled:\n%s", out)
	}
	if !strings.Contains(out, "[memory]") {
		t.Errorf("memory corpus requested but absent:\n%s", out)
	}
}

func TestWorkspaceSearch_EmptyPointsAtExactScan(t *testing.T) {
	tool, _ := openWorkspaceSearchFixture(t)
	out := runWorkspaceSearch(t, tool, map[string]any{"query": "zzqx-nothing-matches"})

	if !strings.Contains(out, "No indexed matches") || !strings.Contains(out, "search_in_files") {
		t.Errorf("empty result must say so and point at the exact scanner:\n%s", out)
	}
}

func TestWorkspaceSearch_RejectsBadArgs(t *testing.T) {
	tool := NewWorkspaceSearch(func(context.Context) string { return "" }, func(context.Context) *topology.Store { return nil })
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"query": ""}`)); err == nil {
		t.Error("empty query must be rejected")
	}
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"query": "x", "corpora": ["nope"]}`)); err == nil {
		t.Error("unknown corpus must be rejected")
	}
}

func TestInterleaveHits(t *testing.T) {
	a := []wsHit{{label: "a1"}, {label: "a2"}, {label: "a3"}}
	b := []wsHit{{label: "b1"}}
	c := []wsHit{{label: "c1"}, {label: "c2"}}

	got := interleaveHits(4, a, b, c)
	want := []string{"a1", "b1", "c1", "a2"}
	if len(got) != len(want) {
		t.Fatalf("got %d hits, want %d", len(got), len(want))
	}
	for i, w := range want {
		if got[i].label != w {
			t.Errorf("hit %d = %q, want %q (round-robin by per-corpus rank)", i, got[i].label, w)
		}
	}
	if got := interleaveHits(10, a, b, c); len(got) != 6 {
		t.Errorf("exhausting all lists should return every hit, got %d", len(got))
	}
}

func TestWorkspaceSearch_ConceptualQueryDemotesCommonImports(t *testing.T) {
	ws := t.TempDir()
	file1 := `package demo

import "context"

// ContextBudgetExplorer explores topology caller budget across tests.
func ContextBudgetExplorer() {}
`
	file2 := `package demo

import "context"

func Unrelated() {}
`
	if err := os.WriteFile(filepath.Join(ws, "explore.go"), []byte(file1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "other.go"), []byte(file2), 0o644); err != nil {
		t.Fatal(err)
	}

	store, err := topology.Open(ws, config.TopologyConfig{MaxFileSizeBytes: 512 * 1024},
		[]topology.Extractor{goext.New()})
	if err != nil {
		t.Fatalf("topology.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		hits, _ := store.Search(context.Background(), "context", topology.SearchOpts{Limit: 10})
		if len(hits) >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	tool := NewWorkspaceSearch(func(context.Context) string { return ws }, func(context.Context) *topology.Store { return store })

	// Conceptual broad query: declaration must rank ahead of import "context"
	out := runWorkspaceSearch(t, tool, map[string]any{
		"query":   "context budget explore topology callers tests",
		"corpora": []string{"code"},
		"limit":   5,
	})

	if !strings.Contains(out, "ContextBudgetExplorer (function)") {
		t.Errorf("expected ContextBudgetExplorer to appear in hits:\n%s", out)
	}
	declIdx := strings.Index(out, "ContextBudgetExplorer (function)")
	importIdx := strings.Index(out, "context (import)")
	if importIdx != -1 && importIdx < declIdx {
		t.Errorf("expected declaration to rank ahead of common import; got import at %d and decl at %d:\n%s",
			importIdx, declIdx, out)
	}

	// Explicit import query: import context must surface
	importOut := runWorkspaceSearch(t, tool, map[string]any{
		"query":   "import context",
		"corpora": []string{"code"},
		"limit":   5,
	})
	if !strings.Contains(importOut, "context (import)") {
		t.Errorf("expected import to surface for explicit import query:\n%s", importOut)
	}
}
