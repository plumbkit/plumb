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

	"github.com/plumbkit/plumb/internal/memory"
	"github.com/plumbkit/plumb/internal/topology"
)

// Fixtures for the cut-site audit (cutsites_test.go). Each builds the smallest
// answer that crosses one cap, or the same answer one step under it. They call
// the formatter or the tool the site lives in, never a copy of its logic, so a
// notice deleted from the site is a notice missing from the fixture.

// cutLines returns n lines, each starting with prefix and numbered from 1.
func cutLines(prefix string, n int) string {
	var sb strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&sb, "%s %d\n", prefix, i)
	}
	return sb.String()
}

// cutStoreWorkspace writes a Go file with n callers of one hub, every identifier
// and doc comment carrying the word "cutsite" so a search for it finds all of
// them, and opens an indexed topology store over it.
func cutStoreWorkspace(t *testing.T, n int) (store *topology.Store, ws string) {
	t.Helper()
	ws = t.TempDir()
	var src strings.Builder
	src.WriteString("package wide\n\n// CutSiteCentre is the hub every cutsite caller reaches.\nfunc CutSiteCentre() {}\n")
	for i := range n {
		fmt.Fprintf(&src, "\n// CutSiteCaller%02d is one cutsite caller.\nfunc CutSiteCaller%02d() { CutSiteCentre() }\n", i, i)
	}
	writeWS(t, ws, "wide.go", src.String())
	store = openGoTopology(t, ws)
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if hits, _ := store.Search(context.Background(), "cutsite", topology.SearchOpts{Limit: n + 5}); len(hits) > n {
			return store, ws
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("the index did not settle: fewer than %d cutsite symbols", n)
	return nil, ""
}

// runTool runs a tool's Execute with JSON arguments and fails the test on error.
func runTool(t *testing.T, tool interface {
	Execute(context.Context, json.RawMessage) (string, error)
}, args map[string]any,
) string {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	out, err := tool.Execute(context.Background(), raw)
	if err != nil {
		t.Fatalf("Execute(%v): %v", args, err)
	}
	return out
}

// cutMemories writes n memories that all contain "cutsite" and returns the tool
// that searches them through the FTS index.
func cutMemories(t *testing.T, n int) *searchMemoriesTool {
	t.Helper()
	ws := t.TempDir()
	ix, err := memory.OpenIndex(ws)
	if err != nil {
		t.Fatalf("OpenIndex: %v", err)
	}
	t.Cleanup(func() { _ = ix.Close() })
	for i := range n {
		if err := memory.WriteIndexed(ix, ws, fmt.Sprintf("note-%03d", i), "# Note\n\nthe cutsite widget lifecycle", "a cutsite note"); err != nil {
			t.Fatalf("WriteIndexed: %v", err)
		}
	}
	return NewSearchMemories(func(context.Context) string { return ws }).WithIndex(func() *memory.Index { return ix })
}

// writeSiteFile writes content to dir/name and returns the path.
func writeSiteFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}
