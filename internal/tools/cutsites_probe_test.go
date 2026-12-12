package tools

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/memory"
	"github.com/plumbkit/plumb/internal/topology"
)

// The searches below ask their index for ONE ROW PAST the limit, so a list that
// held exactly the limit can be told from one the limit cut. That row is the only
// evidence a list is cut: drop it and a list that overflows by one reads as
// complete, with no notice. Each source is overflowed ALONE here. The audit's
// shared fixtures overflow code, docs and memory at once, so one source losing
// its extra row is invisible there: the others still push the total past the limit.

// cutNotice is the leading line of s, which must be the shared notice.
func cutNotice(t *testing.T, s string) string {
	t.Helper()
	line := noticeLine(headLines(s, 3))
	if line == "" {
		t.Fatalf("no cut notice in the first three lines:\n%s", headLines(s, 5))
	}
	return line
}

// noCutNotice fails when the result starts a cut notice.
func noCutNotice(t *testing.T, s, why string) {
	t.Helper()
	if line := noticeLine(headLines(s, 3)); line != "" {
		t.Errorf("%s, but the result says it was cut:\n%s", why, line)
	}
}

func TestTopologyRoutes_CandidatesAloneOverflowByOne(t *testing.T) {
	store := cutRouteStore(t, 3)
	tool := NewTopologyRoutes(func(context.Context) *topology.Store { return store })

	over := runTool(t, tool, map[string]any{"limit": 2})
	if line := cutNotice(t, over); !strings.Contains(line, "2 of 3+ routes shown") {
		t.Errorf("two of three candidates shown must say so, as a floor:\n%s", line)
	}
	// The positive control for everything below: candidates are listed, so a
	// result with no notice is a complete list and not an empty one.
	if !strings.Contains(over, "name-match candidates: 2") {
		t.Fatalf("the candidates are not listed, so the fixture proves nothing:\n%s", over)
	}

	fit := runTool(t, tool, map[string]any{"limit": 3})
	if !strings.Contains(fit, "name-match candidates: 3") {
		t.Fatalf("a limit equal to the count lists every candidate:\n%s", fit)
	}
	noCutNotice(t, fit, "limit=3 holds all three candidates")
}

func TestWorkspaceSearch_DocsAloneOverflowByOne(t *testing.T) {
	store, ws, docs := cutDocsStore(t, 6)
	if docs < 3 {
		t.Fatalf("the docs fixture must hold several hits, got %d", docs)
	}
	tool := NewWorkspaceSearch(func(context.Context) string { return ws }, func(context.Context) *topology.Store { return store })
	search := func(limit int) string {
		return runTool(t, tool, map[string]any{"query": "cutsite", "limit": limit, "corpora": []string{"docs"}})
	}

	over := search(docs - 1)
	if line := cutNotice(t, over); !strings.Contains(line, fmt.Sprintf("%d of %d+ hits shown", docs-1, docs)) {
		t.Errorf("limit=%d against %d docs hits must say %d of %d+:\n%s", docs-1, docs, docs-1, docs, line)
	}
	noCutNotice(t, search(docs), fmt.Sprintf("limit=%d holds all %d docs hits", docs, docs))
}

func TestWorkspaceSearch_MemoryAloneOverflowByOne(t *testing.T) {
	const memories = 5
	ix, ws := cutMemoryIndex(t, memories)
	tool := NewWorkspaceSearch(func(context.Context) string { return ws }, func(context.Context) *topology.Store { return nil }).
		WithMemoryIndex(func() *memory.Index { return ix })
	search := func(limit int) string {
		return runTool(t, tool, map[string]any{"query": "cutsite", "limit": limit, "corpora": []string{"memory"}})
	}

	over := search(memories - 1)
	if line := cutNotice(t, over); !strings.Contains(line, fmt.Sprintf("%d of %d+ hits shown", memories-1, memories)) {
		t.Errorf("limit=%d against %d memories must say %d of %d+:\n%s", memories-1, memories, memories-1, memories, line)
	}
	fit := search(memories)
	if got := strings.Count(fit, "note-"); got < memories {
		t.Fatalf("limit=%d should list all %d memories, found %d:\n%s", memories, memories, got, fit)
	}
	noCutNotice(t, fit, fmt.Sprintf("limit=%d holds all %d memories", memories, memories))
}
