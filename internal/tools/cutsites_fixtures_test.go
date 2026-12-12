package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/collab"
	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/memory"
	"github.com/plumbkit/plumb/internal/topology"
	"github.com/plumbkit/plumb/internal/topology/extractors/treesitter"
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

// cutMemoryIndex writes n memories that all contain "cutsite" into a fresh
// workspace and returns the workspace with the FTS index over them.
func cutMemoryIndex(t *testing.T, n int) (ix *memory.Index, ws string) {
	t.Helper()
	ws = t.TempDir()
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
	return ix, ws
}

// cutMemories writes n memories that all contain "cutsite" and returns the tool
// that searches them through the FTS index.
func cutMemories(t *testing.T, n int) *searchMemoriesTool {
	t.Helper()
	ix, ws := cutMemoryIndex(t, n)
	return NewSearchMemories(func(context.Context) string { return ws }).WithIndex(func() *memory.Index { return ix })
}

// cutDocsStore indexes one Markdown file of n sections that all carry the word
// "cutsite", beside no source file, so the docs corpus is the only one with hits.
// It returns the store, the workspace, and how many docs hits a search for the
// word finds, which is what a limit must be set against: the extractor may emit
// a node for the file as well as for each section.
func cutDocsStore(t *testing.T, n int) (store *topology.Store, ws string, docs int) {
	t.Helper()
	ws = t.TempDir()
	var md strings.Builder
	for i := range n {
		fmt.Fprintf(&md, "## Cutsite section %02d\n\nthe cutsite guide, part %d.\n\n", i, i)
	}
	writeWS(t, ws, "guide.md", md.String())
	store, err := topology.Open(ws, config.TopologyConfig{MaxFileSizeBytes: 512 * 1024}, []topology.Extractor{treesitter.NewMarkdown()})
	if err != nil {
		t.Fatalf("topology.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		hits, _ := store.Search(context.Background(), "cutsite", topology.SearchOpts{Limit: 100, Language: "markdown"})
		if len(hits) >= n {
			return store, ws, len(hits)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("the index did not settle: fewer than %d markdown hits for cutsite", n)
	return nil, "", 0
}

// cutRouteStore indexes n functions whose names contain HandleFunc and nothing
// else topology_routes reads: no import of a routing framework, so no
// registration site, and no Cobra command. Every route it can list is a
// name-match candidate.
func cutRouteStore(t *testing.T, n int) *topology.Store {
	t.Helper()
	ws := t.TempDir()
	var src strings.Builder
	src.WriteString("package wide\n")
	for i := range n {
		fmt.Fprintf(&src, "\nfunc HandleFunc%c() {}\n", 'A'+i)
	}
	writeWS(t, ws, "wide.go", src.String())
	store := openGoTopology(t, ws)
	// The index is built in the background, and a name is one whole search token,
	// so the last function is what says every one is in.
	last := fmt.Sprintf("HandleFunc%c", 'A'+n-1)
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if hits, _ := store.Search(context.Background(), last, topology.SearchOpts{Limit: 5}); len(hits) > 0 {
			return store
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("the index did not settle: %s was never indexed", last)
	return nil
}

// flatTree writes n empty files into one directory and returns it.
func flatTree(t *testing.T, n int) string {
	t.Helper()
	dir := t.TempDir()
	for i := range n {
		writeSiteFile(t, dir, fmt.Sprintf("f%05d.txt", i), "")
	}
	return dir
}

// checkMessagesWith seeds n unread notes for the session and takes one delivery of
// them through check_messages, which hands over at most maxDeliveredPerCall.
func checkMessagesWith(t *testing.T, n int) string {
	t.Helper()
	deps, store, _ := collabTestDeps(t, CollabPolicy{Mailbox: true, ChatBudgetBytes: 2048})
	deps.StoreIfExists = func() *collab.Store { return store }
	seedNotes(t, store, n)
	return runTool(t, NewCheckMessages(deps), map[string]any{})
}

// searchTree writes files files of hits lines each, every line a "needle" hit
// about width bytes wide, and returns the directory.
func searchTree(t *testing.T, files, hits, width int) string {
	t.Helper()
	dir := t.TempDir()
	line := "needle " + strings.Repeat("x", width) + "\n"
	for i := range files {
		writeSiteFile(t, dir, fmt.Sprintf("f%02d.txt", i), strings.Repeat(line, hits))
	}
	return dir
}

// runSearch runs search_in_files through its Execute, the way a caller does, so a
// notice dropped from the tool's own orchestration is a notice missing here.
func runSearch(ctx context.Context, t *testing.T, args map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	out, err := NewSearchInFiles(nil, nil, nil, 0).Execute(ctx, raw)
	if err != nil {
		t.Fatalf("search_in_files(%v): %v", args, err)
	}
	return out
}

// searchWalkChecks is how many times a search walk reads its context's error
// before the expiring context in the deadline row trips: the walk checks it once
// per entry, so this lets it list the root and a few files and then stop, which is
// what a 30 s deadline falling mid-walk does.
const searchWalkChecks = 6

// expiringCtx reports context.DeadlineExceeded from its n-th Err call on, with no
// clock. A real 30 s deadline cannot be waited for in a test, and one short enough
// to wait for expires before the scan, leaving nothing to cut. The search walk
// polls ctx.Err(); the scan derives its own cancelable context, whose Err is its
// own, so it still runs over the files the walk found, as it does when the real
// deadline falls mid-walk. Deadline reports a time so the tool does not wrap this
// context in its own 30 s one, which would hide Err.
type expiringCtx struct {
	context.Context
	left atomic.Int32
}

func newExpiringCtx(checks int32) *expiringCtx {
	c := &expiringCtx{Context: context.Background()}
	c.left.Store(checks)
	return c
}

func (c *expiringCtx) Deadline() (time.Time, bool) { return time.Now().Add(time.Hour), true }

func (c *expiringCtx) Err() error {
	if c.left.Add(-1) < 0 {
		return context.DeadlineExceeded
	}
	return nil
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
