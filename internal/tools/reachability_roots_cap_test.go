package tools

import (
	"fmt"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/topology"
)

// wideRootGraph is a function graph with n route-handler roots, each with a
// long path, all calling one chain down to Target. Defaulted roots are seeded
// from up to reachabilityRouteCandidateLimit route candidates, so a real web
// service hands the header this many.
func wideRootGraph(n int) (*topology.FunctionGraph, []int64, map[int64]bool) {
	g := &topology.FunctionGraph{Nodes: map[int64]topology.Node{}, Edges: map[int64][]int64{}, MainDirs: map[string]bool{}}
	const mid, target = int64(1_000_001), int64(1_000_002)
	g.Nodes[mid] = topology.Node{ID: mid, Name: "dispatch", Path: "internal/server/dispatch.go", StartLine: 10}
	g.Nodes[target] = topology.Node{ID: target, Name: "Target", Path: "internal/deep/target.go", StartLine: 20}
	g.Edges[mid] = []int64{target}
	roots := make([]int64, n)
	candidates := map[int64]bool{}
	for i := range n {
		id := int64(i + 1)
		g.Nodes[id] = topology.Node{
			ID: id, Name: fmt.Sprintf("HandleRequestNumber%03d", i),
			Path: fmt.Sprintf("internal/api/handlers/very/long/package/path/segment/handler_%03d.go", i), StartLine: 5,
		}
		g.Edges[id] = []int64{mid}
		roots[i] = id
		candidates[id] = true
	}
	return g, roots, candidates
}

// TestFunctionPath_WideRootsStillShowThePath reproduces the 2026-12 review
// finding: the header listed every root on one line, the line alone outgrew
// reachabilityMaxBytes, and capReachabilityBytes then cut the response before
// the path_to answer, which is the line the caller asked for.
func TestFunctionPath_WideRootsStillShowThePath(t *testing.T) {
	g, roots, candidates := wideRootGraph(reachabilityRouteCandidateLimit)
	res := topology.ReachableFunctions(g, roots)

	out := formatFunctionPath(g, res, "Target", candidates, "", topology.CallGraphStatus{}, "")

	if !strings.Contains(out, "path to internal/deep/target.go#Target") {
		t.Fatalf("the path_to answer was lost:\n%s", out)
	}
	if !strings.Contains(out, "-> internal/server/dispatch.go#dispatch L10 -> internal/deep/target.go#Target L20") {
		t.Errorf("the chain itself is missing:\n%s", out)
	}
	if strings.Contains(out, strings.TrimSpace(reachabilityTruncatedNote)) {
		t.Errorf("the answer still needed the byte-cap backstop (%d bytes):\n%s", len(out), out)
	}
	if !strings.Contains(out, fmt.Sprintf("roots (%d):", reachabilityRouteCandidateLimit)) {
		t.Errorf("the roots line no longer states the full count:\n%s", out)
	}
	if !strings.Contains(out, fmt.Sprintf("[+%d more]", reachabilityRouteCandidateLimit-reachabilitySampleLimit)) {
		t.Errorf("the roots line does not say how many roots it left out:\n%s", out)
	}
}

// The package-level header has the same shape and the same exposure.
func TestPackagePath_WideRootsLineIsBounded(t *testing.T) {
	roots := make([]string, reachabilityRouteCandidateLimit)
	candidates := map[string]bool{}
	for i := range roots {
		roots[i] = fmt.Sprintf("internal/api/handlers/very/long/package/path/segment%03d", i)
		candidates[roots[i]] = true
	}
	line := formatRootList(roots, candidates)
	if n := strings.Count(line, "candidate-seeded"); n != reachabilitySampleLimit {
		t.Errorf("roots line lists %d roots, want %d", n, reachabilitySampleLimit)
	}
	if !strings.HasSuffix(line, fmt.Sprintf("[+%d more]", len(roots)-reachabilitySampleLimit)) {
		t.Errorf("roots line does not end with the elided count: %q", line)
	}
}
