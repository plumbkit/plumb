package treesitter

import (
	"context"
	"runtime"
	"testing"

	tsg "github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// releasedParseAllocCeiling is the most an Extract may allocate, on average,
// once its parser and the page pool are warm. A parse that takes its pages from
// the Go heap costs roughly 320-384 KB for the smallest source, so the ceiling
// sits between that and what a recycled parse costs (2-25 KB across every
// extractor here, walk included).
const releasedParseAllocCeiling = 128 << 10

// totalAlloc is the cumulative bytes the process has allocated. It only grows,
// so a delta around a loop is exact however the collector behaves.
func totalAlloc() uint64 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.TotalAlloc
}

// heldTrees keeps trees alive and unreleased until the test ends, so neither the
// collector nor a finalizer can hand their pages back to the pool mid-run.
type heldTrees struct{ trees []*tsg.Tree }

func newHeldTrees(t *testing.T) *heldTrees {
	t.Helper()
	h := &heldTrees{}
	t.Cleanup(func() {
		for _, tree := range h.trees {
			tree.Release()
		}
	})
	return h
}

// emptyPagePool takes every page out of gotreesitter's pool. The pool keeps up
// to 128 MiB of pages from earlier parses, and while it holds pages a parse that
// forgot its release is served from it and allocates almost nothing, which would
// pass the ceiling for the wrong reason. Parsing a large document and keeping the
// tree takes pages until the pool has none left, which shows as a parse that had
// to take its pages from the heap.
func emptyPagePool(t *testing.T, held *heldTrees) {
	t.Helper()
	parser := tsg.NewParser(grammars.MarkdownLanguage())
	src := largeMarkdown(250)
	for range 32 {
		before := totalAlloc()
		tree, err := parser.Parse(src)
		if err != nil || tree == nil {
			t.Fatalf("parse markdown: tree=%v err=%v", tree, err)
		}
		held.trees = append(held.trees, tree)
		if totalAlloc()-before > 8<<20 {
			return
		}
	}
	t.Fatal("the page pool still served a 250 KB parse after 32 unreleased ones")
}

// unreleasedParseAlloc is the positive control: the bytes a parse allocates when
// its tree is kept and never released, which is what an extractor that forgot
// tree.Release costs per file. The pool must be empty (emptyPagePool) for it to
// show the cost of a parse that finds no page waiting.
func unreleasedParseAlloc(t *testing.T, held *heldTrees, n int) uint64 {
	t.Helper()
	parser := tsg.NewParser(grammars.PythonLanguage())
	src := []byte("def f():\n    return g()\n\n\ndef g():\n    pass\n")
	before := totalAlloc()
	for range n {
		tree, err := parser.Parse(src)
		if err != nil || tree == nil {
			t.Fatalf("parse python: tree=%v err=%v", tree, err)
		}
		held.trees = append(held.trees, tree)
	}
	return (totalAlloc() - before) / uint64(n)
}

// TestExtractReleasesArenaForReuse proves Extract returns its parse tree to
// gotreesitter's page pool (via tree.Release), so repeated parses reuse pages
// instead of taking a fresh set per file. Without the release, a topology resync
// took pages for every file, the dominant startup-transient allocator.
//
// gotreesitter 1.0 exposes no pool statistics, so the guard reads the Go heap
// instead: the bytes allocated per warm Extract. It sweeps EVERY extractor in the
// package (allExtractorCases) rather than one, because a single-extractor guard
// cannot see a missing release elsewhere: the pure-Go TS/TSX extractor once
// landed without its `defer tree.Release()` and burned a fresh arena on every
// parse while this test stayed green.
func TestExtractReleasesArenaForReuse(t *testing.T) {
	const n = 10
	held := newHeldTrees(t)
	emptyPagePool(t, held)

	// Without this the ceiling below proves nothing: if an unreleased parse ever
	// came to cost less than the ceiling, every extractor would pass whether or
	// not it released.
	if control := unreleasedParseAlloc(t, held, n); control < 2*releasedParseAllocCeiling {
		t.Fatalf("an unreleased parse allocates %d B, under twice the %d B ceiling: "+
			"the measurement no longer separates a released parse from an unreleased one", control, releasedParseAllocCeiling)
	}
	for _, tc := range allExtractorCases() {
		t.Run(tc.name, func(t *testing.T) {
			ext := tc.ctor()
			src := []byte(tc.src)
			// The first parse decodes the grammar, builds the parser and claims the
			// pool's first pages; the guard measures the steady state after it.
			nodes, _, err := ext.Extract(context.Background(), tc.path, src)
			if err != nil {
				t.Fatalf("warm-up extract: %v", err)
			}
			// A sample that extracts nothing may have stopped before it built a
			// tree, which would pass the ceiling for the wrong reason.
			if len(nodes) == 0 {
				t.Fatalf("the %s sample extracted no symbols; fix it in allExtractorCases", tc.name)
			}

			before := totalAlloc()
			for i := range n {
				if _, _, err := ext.Extract(context.Background(), tc.path, src); err != nil {
					t.Fatalf("extract %d: %v", i, err)
				}
			}
			per := (totalAlloc() - before) / n
			if per >= releasedParseAllocCeiling {
				t.Fatalf("%d B allocated per parse (ceiling %d B): tree.Release() is not recycling the parse's pages", per, releasedParseAllocCeiling)
			}
		})
	}
}
