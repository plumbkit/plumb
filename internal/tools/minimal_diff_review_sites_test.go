package tools

import (
	"context"
	"os"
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

// reviewWorker indexes src as rel in a fresh review repository and runs
// minimal_diff_review over it.
func reviewWorker(t *testing.T, rel, src string) string {
	t.Helper()
	dir, _ := setupReviewRepo(t)
	if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, rel)), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, dir, rel, src)
	store, err := topology.Open(dir, config.TopologyConfig{MaxFileSizeBytes: 512 * 1024}, []topology.Extractor{goext.New()})
	if err != nil {
		t.Fatalf("topology.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	uri := "file://" + filepath.Join(dir, rel)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if nodes, _ := store.SymbolsInFile(context.Background(), uri); len(nodes) >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("topology did not index %s within 5s", rel)
		}
		time.Sleep(20 * time.Millisecond)
	}
	tool := NewMinimalDiffReview(func(context.Context) *topology.Store { return store }).WithWorkspace(func(context.Context) string { return dir })
	out, err := callReview(t, tool, nil)
	if err != nil {
		t.Fatalf("review error: %v", err)
	}
	return out
}

// TestMinimalDiffReview_SingleUseCountsCallsNotCallers pins this:
// a helper called several times from ONE function has one caller in the call
// graph, but it is not a single-use abstraction, and inlining it would copy
// its body to every call. A helper with exactly one call names that call's own
// line, not the caller's declaration.
func TestMinimalDiffReview_SingleUseCountsCallsNotCallers(t *testing.T) {
	many := reviewWorker(t, "worker.go", "package pkg\n\n"+
		"func CallHelper() int {\n\tx := helperMany()\n\tx += helperMany()\n\treturn x + helperMany()\n}\n\n"+
		"func helperMany() int {\n\treturn 42\n}\n")
	if strings.Contains(many, singleUseFinding) {
		t.Errorf("a helper called three times from one function was reported as single-use:\n%s", many)
	}

	once := reviewWorker(t, "worker.go", "package pkg\n\n"+
		"func CallHelper() int {\n\tx := 1\n\tx += helperOnce()\n\treturn x\n}\n\n"+
		"func helperOnce() int {\n\treturn 42\n}\n")
	if !strings.Contains(once, singleUseFinding) {
		t.Fatalf("control: a helper with one call is not reported:\n%s", once)
	}
	if !strings.Contains(once, "one call site, in CallHelper: worker.go:5") {
		t.Errorf("the finding does not name the call's own line (5; the caller is declared on 3):\n%s", once)
	}
}

// TestMinimalDiffReview_SingleUseCountsOnlyTheCallersOwnCalls pins what the
// refinement reads: the one caller's calls, in the caller's own directory, not
// every recorded call of the name, and only an uncut read is trusted.
func TestMinimalDiffReview_SingleUseCountsOnlyTheCallersOwnCalls(t *testing.T) {
	cases := []struct {
		name, rel, src, want string
	}{
		{
			// fact's own recursive calls are calls of the name, but not
			// CallFact's: CallFact still calls it once.
			name: "recursion is not the caller's",
			rel:  "worker.go",
			src: "package pkg\n\nfunc CallFact() int {\n\treturn fact(5) + 1\n}\n\n" +
				"func fact(n int) int {\n\tif n < 2 {\n\t\treturn 1\n\t}\n\treturn n * fact(n-1) * fact(0)\n}\n",
			want: "one call site, in CallFact: worker.go:4",
		},
		{
			// 70 recursive calls overflow the bounded read, so the one call
			// of CallHelper's it found may not be the only one: it is not
			// trusted, and the caller's declaration is reported as before.
			name: "a cut-short read is not trusted",
			rel:  "worker.go",
			src: "package pkg\n\nfunc CallHelper() int {\n\tx := helperT(1)\n\treturn x + 1\n}\n\n" +
				"func helperT(n int) int {\n\tif n > 0 {\n\t\treturn 0\n\t}\n\treturn 0" + strings.Repeat(" + helperT(0)", 70) + "\n}\n",
			want: "one call site, in CallHelper: worker.go:3",
		},
		{
			name: "the caller's own directory",
			rel:  "sub/dir/worker.go",
			src: "package dir\n\nfunc CallHelper() int {\n\tx := 1\n\tx += helperOnce()\n\treturn x\n}\n\n" +
				"func helperOnce() int {\n\treturn 42\n}\n",
			want: "one call site, in CallHelper: sub/dir/worker.go:5",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := reviewWorker(t, tc.rel, tc.src)
			if !strings.Contains(out, singleUseFinding) || !strings.Contains(out, tc.want) {
				t.Errorf("want a single-use finding with %q:\n%s", tc.want, out)
			}
		})
	}
}
