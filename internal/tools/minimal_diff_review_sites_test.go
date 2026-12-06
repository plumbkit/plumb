package tools

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/topology"
	goext "github.com/plumbkit/plumb/internal/topology/extractors/golang"
)

// singleUseFinding is how a reported single-use finding is headed; the report's
// limits footer names the check too, so the bare kind proves nothing.
const singleUseFinding = "single-use-abstraction (confidence"

// reviewWorker indexes src as worker.go in a fresh review repository and runs
// minimal_diff_review over it.
func reviewWorker(t *testing.T, src string) string {
	t.Helper()
	dir, _ := setupReviewRepo(t)
	writeFileT(t, dir, "worker.go", src)
	store, err := topology.Open(dir, config.TopologyConfig{MaxFileSizeBytes: 512 * 1024}, []topology.Extractor{goext.New()})
	if err != nil {
		t.Fatalf("topology.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	uri := "file://" + filepath.Join(dir, "worker.go")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if nodes, _ := store.SymbolsInFile(context.Background(), uri); len(nodes) >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("topology did not index worker.go within 5s")
		}
		time.Sleep(20 * time.Millisecond)
	}
	tool := NewMinimalDiffReview(func() *topology.Store { return store }).WithWorkspace(func(context.Context) string { return dir })
	out, err := callReview(t, tool, nil)
	if err != nil {
		t.Fatalf("review error: %v", err)
	}
	return out
}

// TestMinimalDiffReview_SingleUseCountsCallsNotCallers is PLAN-567 finding 6:
// a helper called several times from ONE function has one caller in the call
// graph, but it is not a single-use abstraction, and inlining it would copy
// its body to every call. A helper with exactly one call names that call's own
// line, not the caller's declaration.
func TestMinimalDiffReview_SingleUseCountsCallsNotCallers(t *testing.T) {
	many := reviewWorker(t, "package pkg\n\n"+
		"func CallHelper() int {\n\tx := helperMany()\n\tx += helperMany()\n\treturn x + helperMany()\n}\n\n"+
		"func helperMany() int {\n\treturn 42\n}\n")
	if strings.Contains(many, singleUseFinding) {
		t.Errorf("a helper called three times from one function was reported as single-use:\n%s", many)
	}

	once := reviewWorker(t, "package pkg\n\n"+
		"func CallHelper() int {\n\tx := 1\n\tx += helperOnce()\n\treturn x\n}\n\n"+
		"func helperOnce() int {\n\treturn 42\n}\n")
	if !strings.Contains(once, singleUseFinding) {
		t.Fatalf("control: a helper with one call is not reported:\n%s", once)
	}
	if !strings.Contains(once, "one call site, in CallHelper: worker.go:5") {
		t.Errorf("the finding does not name the call's own line (5; the caller is declared on 3):\n%s", once)
	}
}
