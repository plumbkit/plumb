package tools_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/tools"
	"github.com/plumbkit/plumb/internal/topology"
	goext "github.com/plumbkit/plumb/internal/topology/extractors/golang"
	"github.com/plumbkit/plumb/internal/topology/extractors/treesitter"
)

// buildReachabilityFixture indexes a small synthetic Go workspace through the
// real golang extractor + linkImports pass (the production path, not a
// hand-built DB), and waits for the initial index to settle:
//
//	cmd/entrypoint  (package main) --imports--> internal/x
//	internal/x                     --imports--> internal/y
//	internal/y                     --imports--> internal/x   (a real import cycle —
//	                                             syntactically valid, so the
//	                                             AST-only extractor indexes it
//	                                             even though `go build` would refuse it)
//	internal/deadcode              (no importer at all)
//
// This gives both directions the card asks adversarial fixtures to pin:
// internal/x and internal/y are genuinely reachable through a cycle (a missing
// edge would misreport them unreachable); internal/deadcode has no edge into
// it from anywhere (a false edge would misreport it reachable).
func buildReachabilityFixture(t *testing.T) *topology.Store {
	t.Helper()
	ws := t.TempDir()
	write := func(rel, src string) {
		t.Helper()
		full := filepath.Join(ws, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("cmd/entrypoint/main.go", `package main

import "myapp/internal/x"

func main() { x.X() }
`)
	write("internal/x/x.go", `package x

import "myapp/internal/y"

func X() { y.Y() }
`)
	write("internal/y/y.go", `package y

import "myapp/internal/x"

func Y() {}
`)
	write("internal/deadcode/dead.go", `package deadcode

func Dead() {}
`)

	s, err := topology.Open(ws, config.TopologyConfig{MaxFileSizeBytes: 512 * 1024},
		[]topology.Extractor{goext.New()})
	if err != nil {
		t.Fatalf("topology.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	waitIndexBuilt(t, s)

	waitForReachabilityGraph(t, s)
	return s
}

// waitForReachabilityGraph polls until the directory-level EDGES this test
// suite depends on actually exist, not merely until the source files' own
// NODES are indexed. This distinction matters: linkImports (the pass that
// creates the cross-file/cross-directory "imports" edges loadPackageEdges
// folds) runs once per drain, AFTER the whole file batch — see
// internal/topology/indexer.go's drain loop, which calls idx.linkImports()
// only after every queued file in the batch has been dispatched. A poll that
// only waits for internal/deadcode's NODE to appear can observe every file's
// nodes indexed while the edge-linking pass has not run yet (or is
// mid-run on a loaded/CI runner); reachability then legitimately reports "no
// root packages resolved" because cmd/entrypoint has no outward edge yet —
// not a bug in the tool, but a race in what this fixture waited for. Waiting
// for the actual edges this suite exercises (cmd/entrypoint -> internal/x,
// and the internal/x <-> internal/y cycle) closes that race.
func waitForReachabilityGraph(t *testing.T, s *topology.Store) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		g, err := s.PackageGraph(context.Background())
		if err == nil &&
			g.Edges["cmd/entrypoint"]["internal/x"] &&
			g.Edges["internal/x"]["internal/y"] &&
			g.Edges["internal/y"]["internal/x"] {
			if _, ok := g.Dirs["internal/deadcode"]; ok {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("timed out waiting for the reachability fixture's directory edges to be indexed (linkImports never settled)")
}

// TestReachabilityDefaultRootsSummary pins the default
// (reachable/unreachable) response shape end to end through the real
// extractor + linkImports path: main is found automatically, the cycle
// members are both reported reachable (RECALL — a missing edge here would be
// the false negative this feature exists to avoid), and the untouched
// package is reported unreachable (the FALSE-EDGE direction — nothing must
// mark it reachable just because it exists in the index).
func TestReachabilityDefaultRootsSummary(t *testing.T) {
	s := buildReachabilityFixture(t)
	tool := tools.NewTopologyImpact(func(context.Context) *topology.Store { return s })
	args, _ := json.Marshal(map[string]any{"mode": "reachability"})
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "function-level unavailable") {
		t.Errorf("missing the required confidence line; got:\n%s", out)
	}
	if !strings.Contains(out, "production imports only") || !strings.Contains(out, "_test.go") {
		t.Errorf("missing the disclosure that _test.go importers are excluded from the graph; got:\n%s", out)
	}
	if !strings.Contains(out, "cmd/entrypoint") {
		t.Errorf("expected cmd/entrypoint auto-resolved as a root; got:\n%s", out)
	}
	if !strings.Contains(out, "internal/x") || !strings.Contains(out, "internal/y") {
		t.Errorf("expected both cycle members reported reachable; got:\n%s", out)
	}
	if !strings.Contains(out, "internal/deadcode") {
		t.Errorf("expected internal/deadcode named as unreachable; got:\n%s", out)
	}
	if len(out) > 5*1024 {
		t.Errorf("response exceeds the 5 KB cap: %d bytes", len(out))
	}
}

// TestReachabilityPathToChain pins the path shape: a real chain
// through the cycle is reconstructed as package hops.
func TestReachabilityPathToChain(t *testing.T) {
	s := buildReachabilityFixture(t)
	tool := tools.NewTopologyImpact(func(context.Context) *topology.Store { return s })
	args, _ := json.Marshal(map[string]any{
		"mode":    "reachability",
		"roots":   []string{"cmd/entrypoint"},
		"path_to": "internal/y",
	})
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "cmd/entrypoint -> internal/x -> internal/y") {
		t.Errorf("expected the root->x->y chain, got:\n%s", out)
	}
}

// TestReachabilityPathToChainUnreachable pins that an unreachable
// target is reported as "no path", not a fabricated chain or an error.
func TestReachabilityPathToChainUnreachable(t *testing.T) {
	s := buildReachabilityFixture(t)
	tool := tools.NewTopologyImpact(func(context.Context) *topology.Store { return s })
	args, _ := json.Marshal(map[string]any{
		"mode":    "reachability",
		"roots":   []string{"cmd/entrypoint"},
		"path_to": "internal/deadcode",
	})
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "no path") {
		t.Errorf("expected a 'no path' answer for an unreachable target, got:\n%s", out)
	}
}

// TestReachabilityLayersFlagsCycle pins the layers shape: the
// real x<->y import cycle indexed by the production extractor must surface as
// one SCC flagged [cycle], not as two independent packages.
func TestReachabilityLayersFlagsCycle(t *testing.T) {
	s := buildReachabilityFixture(t)
	tool := tools.NewTopologyImpact(func(context.Context) *topology.Store { return s })
	args, _ := json.Marshal(map[string]any{
		"mode":   "reachability",
		"roots":  []string{"cmd/entrypoint"},
		"layers": true,
	})
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "[cycle]") {
		t.Errorf("expected the x<->y cycle flagged, got:\n%s", out)
	}
	// Both cycle members must be in the SAME flagged line (one SCC), not two
	// separate non-cyclic entries.
	found := false
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "internal/x") && strings.Contains(line, "internal/y") && strings.Contains(line, "[cycle]") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected internal/x and internal/y in one [cycle]-flagged component, got:\n%s", out)
	}
}

// TestReachabilityExplicitRoot pins that an explicit,
// exactly-indexed root directory resolves without relying on the "main"
// default.
func TestReachabilityExplicitRoot(t *testing.T) {
	s := buildReachabilityFixture(t)
	tool := tools.NewTopologyImpact(func(context.Context) *topology.Store { return s })
	args, _ := json.Marshal(map[string]any{
		"mode":  "reachability",
		"roots": []string{"internal/x"},
	})
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "internal/y") {
		t.Errorf("expected internal/y reachable from an explicit internal/x root, got:\n%s", out)
	}
	// cmd/entrypoint imports internal/x, not the reverse, so a traversal rooted
	// at internal/x must report it UNreachable — the false-edge direction:
	// nothing should mark an upstream importer as reachable from its own
	// dependency.
	unreachableIdx := strings.Index(out, "unreachable:")
	if unreachableIdx == -1 {
		t.Fatalf("expected an \"unreachable:\" section in the response (cmd/entrypoint should land there), got:\n%s", out)
	}
	if !strings.Contains(out, "cmd/entrypoint") {
		t.Errorf("expected cmd/entrypoint reported unreachable from internal/x, got:\n%s", out)
	}
	reachableSection := out[:unreachableIdx]
	if strings.Contains(reachableSection, "cmd/entrypoint") {
		t.Errorf("cmd/entrypoint must not appear in the reachable bucket when rooted at its own dependency internal/x, got:\n%s", out)
	}
}

// buildCandidateRootFixture indexes a workspace with NO `package main` at
// all, so the default root set can only come from topology_routes
// candidates — isolating the candidateDirs labelling path (independent
// review's "ALSO REQUIRED" item and finding 5, which found the label was
// silently dropped from the path_to/layers shapes because they passed nil
// instead of the resolved candidateDirs through to the header).
//
//	internal/handlers  (func HandleFunc(), a topology_routes candidate; no imports)
//	internal/util       --imports--> internal/helper   (an unrelated production edge,
//	                                  needed so TotalEdges() > 0 and the
//	                                  Go-only refusal does not fire)
func buildCandidateRootFixture(t *testing.T) *topology.Store {
	t.Helper()
	ws := t.TempDir()
	write := func(rel, src string) {
		t.Helper()
		full := filepath.Join(ws, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("internal/handlers/handlers.go", `package handlers

func HandleFunc() {}
`)
	write("internal/util/util.go", `package util

import "myapp/internal/helper"

func U() { helper.H() }
`)
	write("internal/helper/helper.go", `package helper

func H() {}
`)

	s, err := topology.Open(ws, config.TopologyConfig{MaxFileSizeBytes: 512 * 1024},
		[]topology.Extractor{goext.New()})
	if err != nil {
		t.Fatalf("topology.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	waitIndexBuilt(t, s)

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		g, gerr := s.PackageGraph(context.Background())
		if gerr == nil && g.Edges["internal/util"]["internal/helper"] {
			if _, ok := g.Dirs["internal/handlers"]; ok {
				return s
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("timed out waiting for the candidate-root fixture to index")
	return nil
}

// TestReachabilityDefaultRootsLabelsRouteCandidate pins that a route
// candidate resolved as a default root is actually labelled
// "(candidate-seeded)" in the response — the assignment this label depends
// on (candidateDirs[resolved]=true in resolveReachabilityRoots) is otherwise
// a guard the test suite did not previously prove could fail.
func TestReachabilityDefaultRootsLabelsRouteCandidate(t *testing.T) {
	s := buildCandidateRootFixture(t)
	tool := tools.NewTopologyImpact(func(context.Context) *topology.Store { return s })
	args, _ := json.Marshal(map[string]any{"mode": "reachability"})
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "internal/handlers (candidate-seeded)") {
		t.Errorf("expected internal/handlers labelled candidate-seeded in the default summary, got:\n%s", out)
	}
}

// TestReachabilityPathToLabelsRouteCandidate and
// TestReachabilityLayersLabelsRouteCandidate pin finding 5: the
// candidate-seeded label must survive into the path_to and layers shapes'
// headers too, not just the default summary.
func TestReachabilityPathToLabelsRouteCandidate(t *testing.T) {
	s := buildCandidateRootFixture(t)
	tool := tools.NewTopologyImpact(func(context.Context) *topology.Store { return s })
	args, _ := json.Marshal(map[string]any{"mode": "reachability", "path_to": "internal/util"})
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "internal/handlers (candidate-seeded)") {
		t.Errorf("expected the path_to shape's header to label internal/handlers candidate-seeded, got:\n%s", out)
	}
}

func TestReachabilityLayersLabelsRouteCandidate(t *testing.T) {
	s := buildCandidateRootFixture(t)
	tool := tools.NewTopologyImpact(func(context.Context) *topology.Store { return s })
	args, _ := json.Marshal(map[string]any{"mode": "reachability", "layers": true})
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "internal/handlers (candidate-seeded)") {
		t.Errorf("expected the layers shape's header to label internal/handlers candidate-seeded, got:\n%s", out)
	}
}

// fakeNoImportEdgeExtractor emits a KindPackage node per file and nothing
// else — no KindImport nodes, no edges. It stands in for a real language
// extractor (C#, PHP, Scala, Elixir, …) that indexes package declarations but
// does not emit the KindPackage -(imports)-> KindImport edge shape
// loadPackageEdges depends on; only extractors/golang does that today.
type fakeNoImportEdgeExtractor struct{}

func (fakeNoImportEdgeExtractor) Language() string     { return "fakelang" }
func (fakeNoImportEdgeExtractor) Extensions() []string { return []string{".fakelang"} }
func (fakeNoImportEdgeExtractor) Extract(_ context.Context, relPath string, _ []byte) ([]topology.Node, []topology.Edge, error) {
	return []topology.Node{{Kind: topology.KindPackage, Name: "pkg", Language: "fakelang", Path: relPath}}, nil, nil
}

// TestReachabilityGoOnlyRefusal pins independent review finding (BLOCKING 4):
// a language whose extractor indexes package declarations but never emits
// the import-edge shape this feature depends on must get an explicit
// refusal, not a confident "every package is unreachable" answer.
func TestReachabilityGoOnlyRefusal(t *testing.T) {
	ws := t.TempDir()
	write := func(rel string) {
		t.Helper()
		full := filepath.Join(ws, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("stub"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("fakea/a.fakelang")
	write("fakeb/b.fakelang")

	s, err := topology.Open(ws, config.TopologyConfig{MaxFileSizeBytes: 512 * 1024},
		[]topology.Extractor{fakeNoImportEdgeExtractor{}})
	if err != nil {
		t.Fatalf("topology.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	waitIndexBuilt(t, s)

	deadline := time.Now().Add(10 * time.Second)
	var g *topology.PackageGraph
	for time.Now().Before(deadline) {
		gg, gerr := s.PackageGraph(context.Background())
		if gerr == nil && len(gg.Dirs) >= 2 {
			g = gg
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if g == nil {
		t.Fatal("timed out waiting for both fake-language directories to index")
	}
	if g.TotalEdges() != 0 {
		t.Fatalf("test setup bug: fakeNoImportEdgeExtractor produced edges: %v", g.Edges)
	}

	tool := tools.NewTopologyImpact(func(context.Context) *topology.Store { return s })
	args, _ := json.Marshal(map[string]any{"mode": "reachability", "roots": []string{"fakea"}})
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "Go-only") {
		t.Errorf("expected a clear Go-only refusal, got:\n%s", out)
	}
	if strings.Contains(out, "unreachable:") {
		t.Errorf("must refuse, not confidently report every package unreachable, got:\n%s", out)
	}
}

// buildStdlibOnlyFixture is round-2 review's B1: three real Go package
// directories whose only imports are stdlib. Before HasGoSignal, this
// workspace had TotalEdges()==0 and len(g.Dirs)>1, so the Go-only guard fired
// on a genuine Go workspace and told its user it "wasn't Go".
//
// The zero rests on this fixture writing NO go.mod, and that is worth keeping
// straight if you edit it. With a module declared, the resolver refuses every
// stdlib import outright and the zero is guaranteed. Without one it falls back
// to suffix matching, which refuses a stdlib path of one or two segments (`fmt`,
// `strings`, `errors` here) but lets one of three or more reach a local
// directory sharing its tail — so adding `net/http/httptest` plus a top-level
// httptest/, and still no go.mod, would produce an edge and break the zero-edge
// expectation this fixture exists to create, correctly and confusingly.
func buildStdlibOnlyFixture(t *testing.T) *topology.Store {
	t.Helper()
	ws := t.TempDir()
	write := func(rel, src string) {
		t.Helper()
		full := filepath.Join(ws, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("internal/a/a.go", "package a\n\nimport \"fmt\"\n\nfunc A() { fmt.Println(\"x\") }\n")
	write("internal/b/b.go", "package b\n\nimport \"strings\"\n\nfunc B() { strings.ToUpper(\"x\") }\n")
	write("internal/c/c.go", "package c\n\nimport \"errors\"\n\nfunc C() { _ = errors.New(\"x\") }\n")

	s, err := topology.Open(ws, config.TopologyConfig{MaxFileSizeBytes: 512 * 1024},
		[]topology.Extractor{goext.New()})
	if err != nil {
		t.Fatalf("topology.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	waitIndexBuilt(t, s)

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		g, gerr := s.PackageGraph(context.Background())
		if gerr == nil {
			if _, ok := g.Dirs["internal/a"]; ok {
				if _, ok2 := g.Dirs["internal/b"]; ok2 {
					if _, ok3 := g.Dirs["internal/c"]; ok3 {
						return s
					}
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("timed out waiting for the stdlib-only fixture to index")
	return nil
}

// TestReachabilityStdlibOnlyWorkspaceNotGoOnlyRefused pins round-2 finding
// REQUIRED-1's B1: a real Go workspace with zero foldable edges (stdlib-only
// imports) must NOT get the Go-only refusal, and must answer normally.
func TestReachabilityStdlibOnlyWorkspaceNotGoOnlyRefused(t *testing.T) {
	s := buildStdlibOnlyFixture(t)
	g, err := s.PackageGraph(context.Background())
	if err != nil {
		t.Fatalf("PackageGraph: %v", err)
	}
	if g.TotalEdges() != 0 {
		t.Fatalf("test setup bug: expected zero foldable edges (stdlib-only), got %v", g.Edges)
	}
	if !g.HasGoSignal {
		t.Fatal("test setup bug: a real Go workspace must set HasGoSignal")
	}

	tool := tools.NewTopologyImpact(func(context.Context) *topology.Store { return s })
	args, _ := json.Marshal(map[string]any{"mode": "reachability", "roots": []string{"internal/a"}})
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if strings.Contains(out, "Go-only") {
		t.Errorf("a real Go workspace (stdlib-only imports) must not get the Go-only refusal, got:\n%s", out)
	}
	if !strings.Contains(out, "reachable: 1 package(s)") {
		t.Errorf("expected the normal reachable:1/unreachable:2 answer, got:\n%s", out)
	}
	if !strings.Contains(out, "unreachable: 2 package(s)") {
		t.Errorf("expected internal/b and internal/c reported unreachable, got:\n%s", out)
	}
}

// buildTestOnlyEdgeFixture is round-2 review's B2: three real Go package
// directories whose ONLY cross-package import lives in a _test.go file. This
// case is CREATED by isTestGoImporter's own filter — before it existed, this
// workspace had a real foldable edge and the Go-only guard never fired on it.
func buildTestOnlyEdgeFixture(t *testing.T) *topology.Store {
	t.Helper()
	ws := t.TempDir()
	write := func(rel, src string) {
		t.Helper()
		full := filepath.Join(ws, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("internal/a/a.go", "package a\n\nfunc A() {}\n")
	write("internal/a/a_test.go", `package a

import (
	"testing"

	"myapp/internal/b"
)

func TestA(t *testing.T) { b.B() }
`)
	write("internal/b/b.go", "package b\n\nfunc B() {}\n")
	write("internal/c/c.go", "package c\n\nfunc C() {}\n")

	s, err := topology.Open(ws, config.TopologyConfig{MaxFileSizeBytes: 512 * 1024},
		[]topology.Extractor{goext.New()})
	if err != nil {
		t.Fatalf("topology.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	waitIndexBuilt(t, s)

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		g, gerr := s.PackageGraph(context.Background())
		if gerr == nil {
			_, okA := g.Dirs["internal/a"]
			_, okB := g.Dirs["internal/b"]
			_, okC := g.Dirs["internal/c"]
			if okA && okB && okC {
				return s
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("timed out waiting for the test-only-edge fixture to index")
	return nil
}

// TestReachabilityTestOnlyEdgeWorkspaceNotGoOnlyRefused pins round-2 finding
// REQUIRED-1's B2: a real Go workspace whose only cross-package import is a
// _test.go-sourced edge (filtered out by isTestGoImporter) must still NOT
// get the Go-only refusal — the production-imports-only filter creating a
// zero-foldable-edge shape is not the same thing as "wrong language".
func TestReachabilityTestOnlyEdgeWorkspaceNotGoOnlyRefused(t *testing.T) {
	s := buildTestOnlyEdgeFixture(t)
	g, err := s.PackageGraph(context.Background())
	if err != nil {
		t.Fatalf("PackageGraph: %v", err)
	}
	if g.TotalEdges() != 0 {
		t.Fatalf("test setup bug: expected zero foldable production edges (only a _test.go edge exists), got %v", g.Edges)
	}
	if !g.HasGoSignal {
		t.Fatal("test setup bug: a real Go workspace must set HasGoSignal")
	}

	tool := tools.NewTopologyImpact(func(context.Context) *topology.Store { return s })
	args, _ := json.Marshal(map[string]any{"mode": "reachability", "roots": []string{"internal/a"}})
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if strings.Contains(out, "Go-only") {
		t.Errorf("a real Go workspace whose only cross-package edge is _test.go-sourced must not get the Go-only refusal, got:\n%s", out)
	}
	if !strings.Contains(out, "reachable: 1 package(s)") {
		t.Errorf("expected internal/a alone reachable (the b edge is test-only, filtered), got:\n%s", out)
	}
	if !strings.Contains(out, "unreachable: 2 package(s)") {
		t.Errorf("expected internal/b and internal/c reported unreachable, got:\n%s", out)
	}
}

// TestReachabilitySingleDirZeroEdgesIsBenign pins B3 from round-2 review: a
// single-package-directory workspace with zero edges is NOT the Go-only
// case (len(g.Dirs) is never >1), and must answer normally — reachable:1,
// unreachable:0 — never a refusal.
func TestReachabilitySingleDirZeroEdgesIsBenign(t *testing.T) {
	// A real Go fixture would leave this test unable to fail: HasGoSignal is
	// true for any Go workspace regardless of directory count, which makes
	// the `len(g.Dirs) > 1` clause dead weight for Go — mutating `> 1` to
	// `>= 1` would still pass. fakeNoImportEdgeExtractor (HasGoSignal=false,
	// no language signal at all) with exactly ONE directory isolates the
	// actual boundary this test names: the ONLY thing standing between this
	// single-package workspace and the refusal is len(g.Dirs) > 1 being
	// false.
	ws := t.TempDir()
	full := filepath.Join(ws, "onlydir", "a.fakelang")
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte("stub"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := topology.Open(ws, config.TopologyConfig{MaxFileSizeBytes: 512 * 1024},
		[]topology.Extractor{fakeNoImportEdgeExtractor{}})
	if err != nil {
		t.Fatalf("topology.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	waitIndexBuilt(t, s)

	deadline := time.Now().Add(10 * time.Second)
	var g *topology.PackageGraph
	for time.Now().Before(deadline) {
		gg, gerr := s.PackageGraph(context.Background())
		if gerr == nil && len(gg.Dirs) == 1 {
			g = gg
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if g == nil {
		t.Fatal("timed out waiting for the single-dir fixture to index")
	}
	if g.HasGoSignal {
		t.Fatal("test setup bug: fakeNoImportEdgeExtractor must not set HasGoSignal")
	}
	if g.TotalEdges() != 0 {
		t.Fatalf("test setup bug: expected zero edges, got %v", g.Edges)
	}

	tool := tools.NewTopologyImpact(func(context.Context) *topology.Store { return s })
	args, _ := json.Marshal(map[string]any{"mode": "reachability", "roots": []string{"onlydir"}})
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if strings.Contains(out, "Go-only") {
		t.Errorf("a single-directory workspace (len(g.Dirs)==1) must never get the Go-only refusal, got:\n%s", out)
	}
	if !strings.Contains(out, "reachable: 1 package(s)") || !strings.Contains(out, "unreachable: 0 package(s)") {
		t.Errorf("expected reachable:1/unreachable:0, got:\n%s", out)
	}
}

// nonGoLanguageFixture is one of the four non-Go languages whose extractors
// can populate g.Dirs at all (each emits KindPackage) and each ALSO emits
// KindImport for its own import/using/require/alias syntax — the exact
// shape that made a bare "any KindImport node" HasGoSignal clause
// unreachable-refusal for every one of them (round-2->3 review finding).
type nonGoLanguageFixture struct {
	name      string
	extractor topology.Extractor
	ext       string
	// src returns idiomatic, parse-clean source for one file declaring the
	// given package/namespace/module name, importing something that never
	// resolves to a local directory (so no edge folds).
	src func(pkgName string) string
}

var nonGoLanguageFixtures = []nonGoLanguageFixture{
	{
		name:      "csharp",
		extractor: treesitter.NewCSharp(),
		ext:       ".cs",
		src: func(pkgName string) string {
			return "using System;\n\nnamespace " + pkgName + "\n{\n    public class Widget {}\n}\n"
		},
	},
	{
		name:      "php",
		extractor: treesitter.NewPHP(),
		ext:       ".php",
		src: func(pkgName string) string {
			return "<?php\n\nnamespace " + pkgName + ";\n\nuse Some\\Unrelated\\Thing;\n\nclass Widget {}\n"
		},
	},
	{
		name:      "elixir",
		extractor: treesitter.NewElixir(),
		ext:       ".ex",
		src: func(pkgName string) string {
			return "defmodule " + pkgName + " do\n  import Enum\nend\n"
		},
	},
	{
		name:      "scala",
		extractor: treesitter.NewScala(),
		ext:       ".sc",
		src: func(pkgName string) string {
			return "package " + pkgName + "\n\nimport scala.collection.mutable\n\nclass Widget\n"
		},
	},
}

// TestReachabilityNonGoLanguagesStillRefused pins round-2->3 review's
// REQUIRED-1 across all four non-Go languages that can populate g.Dirs
// without Go (csharp, php, elixir, scala — every extractor with a
// KindPackage-shaped concept other than Go's): each must still get the
// Go-only refusal, proving HasGoSignal is no longer spoofed by their own
// KindImport nodes.
func TestReachabilityNonGoLanguagesStillRefused(t *testing.T) {
	for _, lf := range nonGoLanguageFixtures {
		t.Run(lf.name, func(t *testing.T) {
			ws := t.TempDir()
			dirs := []string{"src/alpha", "src/beta", "src/gamma"}
			names := []string{"Acme.Alpha", "Acme.Beta", "Acme.Gamma"}
			for i, d := range dirs {
				full := filepath.Join(ws, d, "File"+lf.ext)
				if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(lf.src(names[i])), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			s, err := topology.Open(ws, config.TopologyConfig{MaxFileSizeBytes: 512 * 1024},
				[]topology.Extractor{lf.extractor})
			if err != nil {
				t.Fatalf("topology.Open: %v", err)
			}
			t.Cleanup(func() { _ = s.Close() })
			waitIndexBuilt(t, s)

			deadline := time.Now().Add(60 * time.Second)
			var g *topology.PackageGraph
			for time.Now().Before(deadline) {
				gg, gerr := s.PackageGraph(context.Background())
				if gerr == nil && len(gg.Dirs) >= 3 {
					g = gg
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			if g == nil {
				t.Fatalf("timed out waiting for the %s fixture to index (cold grammar load?)", lf.name)
			}
			if g.HasGoSignal {
				t.Fatalf("%s workspace must not set HasGoSignal (no Go anywhere), got true", lf.name)
			}
			if g.TotalEdges() != 0 {
				t.Fatalf("%s test setup bug: expected zero foldable edges, got %v", lf.name, g.Edges)
			}

			tool := tools.NewTopologyImpact(func(context.Context) *topology.Store { return s })
			args, _ := json.Marshal(map[string]any{"mode": "reachability", "roots": []string{dirs[0]}})
			out, err := tool.Execute(context.Background(), args)
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if !strings.Contains(out, "Go-only") {
				t.Errorf("%s: expected the Go-only refusal, got:\n%s", lf.name, out)
			}
			if strings.Contains(out, "unreachable:") {
				t.Errorf("%s: must refuse, not confidently report every package unreachable, got:\n%s", lf.name, out)
			}
		})
	}
}

func TestReachabilityPolyglotScopesToGo(t *testing.T) {
	ws := t.TempDir()
	write := func(rel, src string) {
		t.Helper()
		full := filepath.Join(ws, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{"src/alpha", "src/beta", "src/gamma"} {
		write(d+"/File.cs", "using System;\nnamespace Acme."+filepath.Base(d)+" { public class Widget {} }\n")
	}
	write("scripts/gen.go", "package main\nfunc main() {}\n")

	s, err := topology.Open(ws, config.TopologyConfig{MaxFileSizeBytes: 512 * 1024},
		[]topology.Extractor{goext.New(), treesitter.NewCSharp()})
	if err != nil {
		t.Fatalf("topology.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	waitIndexBuilt(t, s)

	deadline := time.Now().Add(60 * time.Second)
	var g *topology.PackageGraph
	for time.Now().Before(deadline) {
		gg, gerr := s.PackageGraph(context.Background())
		if gerr == nil && len(gg.Dirs) == 4 && gg.HasGoSignal {
			g = gg
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if g == nil {
		t.Fatal("timed out waiting for Go and C# packages to index")
	}
	view := g.GoView()
	mainPkg, ok := view.Dirs["scripts"]
	if len(view.Dirs) != 1 || !ok || !mainPkg.IsMain {
		t.Fatalf("Go graph = %+v, want only the scripts/main package", view.Dirs)
	}
	if len(g.NonGoDirs) != 3 {
		t.Fatalf("non-Go package directories = %d, want 3", len(g.NonGoDirs))
	}

	tool := tools.NewTopologyImpact(func(context.Context) *topology.Store { return s })
	args, _ := json.Marshal(map[string]any{"mode": "reachability"})
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	for _, want := range []string{
		"scope: Go package directories only", "3 director(ies) out of scope",
		"reachable: 1 package(s)", "unreachable: 0 package(s)", "  scripts",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "src/alpha") || strings.Contains(out, "unreachable: 3 package(s)") {
		t.Errorf("C# package was reported as Go reachability evidence:\n%s", out)
	}

	args, _ = json.Marshal(map[string]any{"mode": "reachability", "path_to": "src/alpha"})
	out, err = tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute path_to: %v", err)
	}
	if !strings.Contains(out, "out of scope (non-Go package directory)") {
		t.Errorf("non-Go path_to must explain the scope:\n%s", out)
	}

	args, _ = json.Marshal(map[string]any{"mode": "reachability", "roots": []string{"src/alpha"}})
	out, err = tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute non-Go root: %v", err)
	}
	if !strings.Contains(out, "non-Go roots out of scope: src/alpha") || strings.Contains(out, "unreachable:") {
		t.Errorf("non-Go root must be excluded without a false reachability result:\n%s", out)
	}
}
