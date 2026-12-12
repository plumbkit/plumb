package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/topology"
)

// candidateRootStore indexes n packages that each hold one name-match route
// candidate and import nothing, beside one unrelated production edge so the graph
// has an edge at all. There is no `package main`, so the candidates are the whole
// default root set, and each is in a directory the package graph resolves.
func candidateRootStore(t *testing.T, n int) *topology.Store {
	t.Helper()
	ws := t.TempDir()
	for i := range n {
		writeWS(t, ws, fmt.Sprintf("internal/h%03d/h.go", i), fmt.Sprintf("package h%03d\n\nfunc HandleFunc%03d() {}\n", i, i))
	}
	writeWS(t, ws, "internal/util/util.go", "package util\n\nimport \"myapp/internal/helper\"\n\nfunc U() { helper.H() }\n")
	writeWS(t, ws, "internal/helper/helper.go", "package helper\n\nfunc H() {}\n")
	store := openGoTopology(t, ws)
	last := fmt.Sprintf("internal/h%03d", n-1)
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if g, err := store.PackageGraph(context.Background()); err == nil && g.Edges["internal/util"]["internal/helper"] {
			if _, ok := g.Dirs[last]; ok {
				return store
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("the index did not settle: %s never reached the package graph", last)
	return nil
}

// reachabilityOnce runs topology_impact in reachability mode against store, and
// retries until the indexed call graph has settled enough to answer: the function
// shape is built in the background after the file index.
func reachabilityOnce(t *testing.T, store *topology.Store, args string) string {
	t.Helper()
	tool := NewTopologyImpact(func(context.Context) *topology.Store { return store })
	var out string
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		var err error
		out, err = tool.Execute(context.Background(), json.RawMessage(args))
		if err == nil && strings.Contains(out, "roots (") {
			return out
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("reachability never produced a roots line for %s; last answer:\n%s", args, out)
	return ""
}

// The default root set is seeded from at most reachabilityRouteCandidateLimit route
// candidates, and a candidate past that was dropped with no word. The roots line
// must say so when, and only when, one was: asked for one candidate more than the
// limit, a set that exactly fills it is not capped.
func TestReachability_CandidateRootCapIsSaid(t *testing.T) {
	note := reachabilityCandidateCapNote()
	if !strings.Contains(note, fmt.Sprintf("candidate roots capped at %d", reachabilityRouteCandidateLimit)) {
		t.Fatalf("the note does not carry the limit: %q", note)
	}
	for _, shape := range []struct{ name, args string }{
		{"package", `{"mode":"reachability"}`},
		{"function", `{"mode":"reachability","granularity":"function"}`},
	} {
		t.Run(shape.name, func(t *testing.T) {
			over := reachabilityOnce(t, candidateRootStore(t, reachabilityRouteCandidateLimit+1), shape.args)
			if !strings.Contains(over, "candidate roots capped at 50") {
				t.Errorf("one candidate past the limit was dropped without a word:\n%s", over)
			}
			// The controls, on each side of the limit. Exactly the limit fills the set
			// and drops nothing; under it nothing is near the cap.
			exact := reachabilityOnce(t, candidateRootStore(t, reachabilityRouteCandidateLimit), shape.args)
			if strings.Contains(exact, "capped") {
				t.Errorf("a set that exactly fills the limit dropped nothing, so it is not capped:\n%s", exact)
			}
			few := reachabilityOnce(t, candidateRootStore(t, 3), shape.args)
			if strings.Contains(few, "capped") {
				t.Errorf("three candidates are nowhere near the cap:\n%s", few)
			}
		})
	}
}
