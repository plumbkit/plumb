package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/plumbkit/plumb/internal/memory"
	"github.com/plumbkit/plumb/internal/topology"
)

// colocatedConfidence labels tests found only by sitting in the same directory
// as a changed/affected file (no dependency edge connects them). Lower than the
// heuristic call/import edge baseline (0.8) but high enough to surface.
const colocatedConfidence = 0.5

// graphEdgeBaseline is the floor confidence for a test reached through the
// dependency graph whose connecting edge was filtered from the subgraph.
const graphEdgeBaseline = 0.8

var topologyAffectedSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "files": {
      "type": "array",
      "items": {"type": "string"},
      "description": "Workspace-relative changed files."
    },
    "symbols": {
      "type": "array",
      "items": {"type": "string"},
      "description": "Changed symbol names."
    },
    "max_results": {
      "type": "integer",
      "description": "Packages returned (default 50; the changed package sorts first).",
      "default": 50
    },
    "detail": {
      "type": "string",
      "enum": ["compact", "detailed"],
      "description": "'compact' (package summary only) or 'detailed' (default, with test names).",
      "default": "detailed"
    }
  },
  "additionalProperties": false
}`)

// TopologyAffected traverses inward edges from changed files/symbols to report
// dependents and likely affected tests.
//
// Concurrency: Execute is safe for concurrent use.
type TopologyAffected struct {
	storeFn TopologyFn
	ws      WorkspaceFn                     // optional; enables the known-context memories join
	scopeFn func(context.Context) TestScope // optional; without it no test command is inferred
}

// NewTopologyAffected returns a new TopologyAffected tool.
func NewTopologyAffected(storeFn TopologyFn) *TopologyAffected {
	return &TopologyAffected{storeFn: storeFn}
}

// WithMemories wires the workspace accessor so the response can append
// memories attached to the changed or affected files (test strategy, known
// risky areas).
func (t *TopologyAffected) WithMemories(ws WorkspaceFn) *TopologyAffected {
	t.ws = ws
	return t
}

// WithTestScope wires the accessor for this workspace's test-command shape, so
// the emitted target is one run_task will accept. Without it the tool names
// directories and infers no command — never a Go one by default. It takes the
// call's ctx because the answer is the CALLING agent's project's (#522).
func (t *TopologyAffected) WithTestScope(fn func(context.Context) TestScope) *TopologyAffected {
	t.scopeFn = fn
	return t
}

// testScope reads the wired scope, or the zero value ("nothing is known").
func (t *TopologyAffected) testScope(ctx context.Context) TestScope {
	if t.scopeFn == nil {
		return TestScope{}
	}
	return t.scopeFn(ctx)
}

func (*TopologyAffected) Name() string                 { return "topology_affected" }
func (*TopologyAffected) InputSchema() json.RawMessage { return topologyAffectedSchema }
func (*TopologyAffected) Description() string {
	return "After a change, ask which tests to run instead of the whole suite. Given changed files or symbols it lists the packages to run, each with its test count and why it is implicated, plus the test names in the changed package. For go and python each row starts with a target to pass to run_task(slot:\"test\"), relative to the task's working_dir; for rust, typescript, swift and zig the directory is named and no command is guessed. A package is reached by containing the change or importing one that does, and every test in it is counted (recall-biased). Heuristic: verify before relying on it."
}

type topologyAffectedArgs struct {
	Files      []string `json:"files"`
	Symbols    []string `json:"symbols"`
	MaxResults int      `json:"max_results"`
	Detail     string   `json:"detail"`
}

// affectedTest is a test likely impacted by a change, with how it was reached
// and how sure we are.
type affectedTest struct {
	Node       topology.Node
	Confidence float64
	Reason     string // "dependency edge", "changed package", "imports the changed package"
	// Hops is the fewest edges from the change to this test in the dependent walk,
	// or 0 for a test found only by co-location.
	Hops int
	// Aside marks a test reached only through a neighbour the change does not run
	// (a callee or sibling of a root): it is implicated, but it does not exercise
	// the change itself.
	Aside bool
}

// Reasons a directory is worth scanning for tests. They are ordered by how
// directly the change reaches them, which is also the order a caller should run
// them in.
const (
	reasonChanged  = "changed package"
	reasonImporter = "imports the changed package"
	reasonGraph    = "dependency edge"
)

// graphNodeBudget bounds the dependent-discovery traversal. It is deliberately
// far above any real fan-out — over this repo's 18,182 declaration nodes the
// widest depth-2 inward neighbourhood is 174 and no root reaches 200 — so its
// job is to stop a pathological graph, not to shape the answer. max_results
// shapes the answer, and bounds PACKAGES; conflating the two is what made a
// change to a widely-imported file report fewer of its dependents, not more.
//
// 2000 is the honest effective ceiling, which took removing TWO clamps. The investigation
// found the topology layer cutting MaxNodes to the 200 its MCP schemas advertise;
// splitting that ceiling alone left max_bytes doing the same job, stopping the
// walk at roughly 660 at a measured 150 B per node. graphTraversalOpts explains
// why the byte allowance is no longer the schema's, and
// TestGraphBudgetSurvivesTheTraversalCeilings pins both halves.
const graphNodeBudget = 2000

// defaultMaxPackages is the max_results default applied when the caller names
// none. It is the RUNTIME cap — the one that actually shapes the answer — and
// the schema above advertises the same number.
//
// The two are pinned together by TestSchemaDefaultMatchesRuntimeDefault. That
// guard is not decoration: the e2e fixture sizes itself from the schema, and
// while this was a bare literal here, raising it without touching the schema
// left that fixture measuring against a stale cap and passing vacuously over a
// restored regression.
const defaultMaxPackages = 50

// affectedPackage is the unit a caller acts on: `go test` takes a package path,
// not a test name.
type affectedPackage struct {
	Dir    string
	Count  int
	Reason string
	Tests  []affectedTest
}

// aggregateTestsByPackage groups tests by directory, changed packages first,
// then by descending test count so the biggest run is visible.
func aggregateTestsByPackage(tests []affectedTest) []affectedPackage {
	byDir := map[string]*affectedPackage{}
	order := []string{}
	for _, ts := range tests {
		d := filepath.Dir(ts.Node.Path)
		p, ok := byDir[d]
		if !ok {
			p = &affectedPackage{Dir: d, Reason: ts.Reason}
			byDir[d] = p
			order = append(order, d)
		}
		// A package that contains the change outranks one that merely imports it,
		// whichever order the tests happened to arrive in.
		if ts.Reason == reasonChanged {
			p.Reason = reasonChanged
		}
		p.Count++
		p.Tests = append(p.Tests, ts)
	}
	out := make([]affectedPackage, 0, len(order))
	for _, d := range order {
		out = append(out, *byDir[d])
	}
	sort.SliceStable(out, func(i, j int) bool {
		if (out[i].Reason == reasonChanged) != (out[j].Reason == reasonChanged) {
			return out[i].Reason == reasonChanged
		}
		return out[i].Count > out[j].Count
	})
	return out
}

// affectedResult collects dependents and likely-affected tests.
//
// The two truncation flags stay separate because a banner naming the wrong cause
// is worse than none: Truncated is the max_results cut on PACKAGES, which the
// caller fixes by raising max_results; GraphTruncated is the traversal running
// out of budget, which max_results cannot fix at all.
type affectedResult struct {
	Dependents     []topology.Node
	Tests          []affectedTest
	Truncated      bool
	GraphTruncated bool
	// Moduleless counts the Go files left out because no go.mod encloses them.
	Moduleless int
}

func (t *TopologyAffected) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	a, err := parseTopologyAffectedArgs(raw)
	if err != nil {
		return "", err
	}
	if err := a.validate(); err != nil {
		return "", err
	}
	store := t.storeFn(ctx)
	if store == nil {
		return topologyNoIndexMessage(), nil
	}
	files, worktreeNote := indexedCheckoutFiles(store.Root(), a.Files)
	a.Files = files
	result, runErr := t.run(ctx, store, a)
	if runErr != nil {
		return "", withIndexHealthErr(store, runErr)
	}
	out := worktreeNote + formatAffectedResult(result, a, t.testScope(ctx))
	if t.ws != nil {
		out += relatedMemoriesSection(t.ws(ctx), affectedRefs(a, result))
	}
	return withIndexHealth(store, out), nil
}

// affectedRefs builds the CodeRef set for the memories join: the changed
// files and symbols the caller named, plus the affected nodes the traversal
// found.
func affectedRefs(a topologyAffectedArgs, result *affectedResult) []memory.CodeRef {
	refs := make([]memory.CodeRef, 0, len(a.Files)+len(a.Symbols)+len(result.Dependents)+len(result.Tests))
	for _, f := range a.Files {
		refs = append(refs, memory.CodeRef{File: filepath.ToSlash(f)})
	}
	for _, s := range a.Symbols {
		refs = append(refs, memory.CodeRef{SymbolName: s})
	}
	nodes := append(append([]topology.Node{}, result.Dependents...), testNodes(result.Tests)...)
	refs = append(refs, nodesToRefs(nodes)...)
	return refs
}

func testNodes(tests []affectedTest) []topology.Node {
	out := make([]topology.Node, 0, len(tests))
	for _, t := range tests {
		out = append(out, t.Node)
	}
	return out
}

func parseTopologyAffectedArgs(raw json.RawMessage) (topologyAffectedArgs, error) {
	var a topologyAffectedArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return a, fmt.Errorf("topology_affected: invalid arguments: %w", err)
	}
	if a.MaxResults <= 0 {
		a.MaxResults = defaultMaxPackages
	}
	if a.Detail == "" {
		a.Detail = "detailed"
	}
	return a, nil
}

func (a *topologyAffectedArgs) validate() error {
	if len(a.Files) == 0 && len(a.Symbols) == 0 {
		return badArgument(errors.New("topology_affected: at least one file or symbol is required"))
	}
	if a.Detail != "detailed" && a.Detail != "compact" {
		return fmt.Errorf("topology_affected: unknown detail %q (want compact or detailed)", a.Detail)
	}
	return nil
}

func (t *TopologyAffected) run(ctx context.Context, store *topology.Store, a topologyAffectedArgs) (*affectedResult, error) {
	if store == nil {
		return nil, nil
	}
	roots, seedDirs, err := resolveAffectedRoots(ctx, store, a)
	if err != nil {
		return nil, err
	}
	return collectAffected(ctx, store, roots, seedDirs, a.MaxResults)
}

// resolveAffectedRoots looks up the inward-BFS starting points: named symbols
// (via search) and every symbol of each changed file (via SymbolsInFile, a
// deterministic path lookup). It also returns each changed file's directory as a
// co-location seed, so a file with no indexed symbols still surfaces its sibling
// tests — the headline "I changed these files, which tests?" case.
func resolveAffectedRoots(ctx context.Context, store *topology.Store, a topologyAffectedArgs) (roots []topology.Node, seedDirs []string, err error) {
	for _, sym := range a.Symbols {
		results, serr := store.Search(ctx, sym, topology.SearchOpts{Limit: 5})
		if serr != nil {
			return nil, nil, fmt.Errorf("topology_affected: search %q: %w", sym, serr)
		}
		for _, r := range results {
			if r.Node.Name == sym {
				roots = append(roots, r.Node)
				break
			}
		}
	}
	for _, f := range a.Files {
		// The changed file's directory is always a co-location seed, even when the
		// file has no indexed symbols.
		seedDirs = append(seedDirs, filepath.Dir(f))
		nodes, ferr := store.SymbolsInFile(ctx, f)
		if ferr != nil {
			return nil, nil, fmt.Errorf("topology_affected: symbols in %q: %w", f, ferr)
		}
		if decls := declarationRoots(nodes); len(decls) > 0 {
			roots = append(roots, decls...)
			continue
		}
		// Fallback: not found by exact path; try an FTS5 search and suffix-match.
		results, serr := store.Search(ctx, f, topology.SearchOpts{Limit: 5})
		if serr != nil {
			return nil, nil, fmt.Errorf("topology_affected: search file %q: %w", f, serr)
		}
		for _, r := range results {
			if r.Node.Path == f || strings.HasSuffix(r.Node.Path, f) {
				roots = append(roots, r.Node)
				break
			}
		}
	}
	return roots, seedDirs, nil
}

// declarationRoots keeps only the nodes in a file that can actually change in a
// way another file depends on. SymbolsInFile returns every indexed node,
// including the file's `package` clause and one node per `import` — and an
// import node is named for the package it pulls in ("strings", "strconv"), which
// is both the most collision-prone name in any index and not a thing the edit
// changed. Seeding traversal from those is what made an unrelated package look
// affected.
func declarationRoots(nodes []topology.Node) []topology.Node {
	out := make([]topology.Node, 0, len(nodes))
	for _, n := range nodes {
		switch n.Kind {
		case topology.KindImport, topology.KindPackage, topology.KindFile:
			continue
		}
		out = append(out, n)
	}
	return out
}

func collectAffected(ctx context.Context, store *topology.Store, roots []topology.Node, seedDirs []string, maxResults int) (*affectedResult, error) {
	return collectAffectedNear(ctx, store, roots, nil, nil, seedDirs, maxResults)
}

// collectAffectedNear is collectAffected that also walks near: declarations one
// edge from a root, which a change to the roots may extend into. They are walked
// exactly as roots are, except that a test reached through one is a hop further
// from the change than the walk from that neighbour says, and a test reached only
// through a neighbour in aside is marked Aside.
func collectAffectedNear(ctx context.Context, store *topology.Store, roots, near []topology.Node, aside map[int64]bool, seedDirs []string, maxResults int) (*affectedResult, error) {
	g := &affectedGather{store: store, maxResults: maxResults, seen: map[int64]bool{}, dirs: map[string]string{}, testAt: map[int64]int{}, modules: newGoModuleScope(store.Root())}
	for _, d := range seedDirs {
		g.dirs[d] = reasonChanged
	}
	// Every root is walked. This loop used to break as soon as the node budget
	// filled, which made the answer worse the more widely the changed package was
	// imported: a file with 152 importers spent the whole budget inside the FIRST
	// root's traversal, and every remaining importer directory went unseeded. On
	// this repo a change to internal/config reported 2 of its 9 affected packages
	// and silently dropped internal/tools, 1,312 tests. Discovering dependents is
	// cheap — it is the co-location scan that has to be bounded, and that is now
	// bounded on packages in fromColocation.
	for _, root := range roots {
		g.dirs[filepath.Dir(root.Path)] = reasonChanged
		g.fromGraph(ctx, root, 0, false)
	}
	for _, n := range near {
		g.dirs[filepath.Dir(n.Path)] = reasonChanged
		g.fromGraph(ctx, n, 1, aside[n.ID])
	}
	g.fromColocation(ctx)
	g.sortTests()
	return &affectedResult{
		Dependents:     g.dependents,
		Tests:          g.tests,
		Truncated:      g.truncated,
		GraphTruncated: g.graphTruncated,
		Moduleless:     g.modules.leftOut(),
	}, nil
}

// affectedGather accumulates affected nodes across roots, de-duplicating by ID
// and tracking the directories worth scanning for co-located tests.
type affectedGather struct {
	store      *topology.Store
	maxResults int
	seen       map[int64]bool
	testAt     map[int64]int     // test node ID -> its index in tests, to keep the fewest hops
	dirs       map[string]string // directory -> why it is implicated
	dependents []topology.Node
	tests      []affectedTest
	truncated  bool
	// graphTruncated: a dependent-discovery BFS hit its budget, so the affected
	// set is short by an unknown amount. Distinct from truncated, the max_results
	// cut on the package list.
	graphTruncated bool
	modules        *goModuleScope // leaves out Go files no module holds
}

// graphTraversalOpts sizes the dependent-discovery walk in one place, so the
// node budget and the byte allowance that must accommodate it cannot drift, and
// a test can assert against the exact opts the tool uses.
//
// MaxNodes is NOT g.maxResults: that is the caller's cap on PACKAGES, and
// spending it here let one heavily-imported root exhaust the answer before the
// other roots were walked. MaxBytes is the traversal's own ceiling rather than
// the 100000 the schemas advertise for max_bytes, because that number bounds a
// response an agent reads and this walk returns nothing to an agent — it takes
// Kind, ID and Path off each node and discards the rest. Charging it a
// response-size limit is the same category error as clamping its node budget
// with the schema's max_nodes.
func graphTraversalOpts(includeDerived bool) topology.ImpactOpts {
	return topology.ImpactOpts{
		Depth:               2,
		MaxNodes:            graphNodeBudget,
		MaxBytes:            topology.MaxTraversalBytes(),
		EdgeKinds:           []string{"calls", "imports", "contains"},
		IncludeDerivedCalls: includeDerived,
	}
}

// fromGraph adds inward (dependedOnBy) neighbours of root: tests are flagged
// with their incident-edge confidence, other nodes become affected files and
// seed more directories for the co-location pass.
//
// away is how many hops root itself is from the change: 0 for a root, 1 for a
// neighbour of one; it is added to each test's hop count. aside marks the tests
// root reaches as not exercising the change (root is a callee or sibling of it).
func (g *affectedGather) fromGraph(ctx context.Context, root topology.Node, away int, aside bool) {
	// ImpactFrom, not Impact: root is ALREADY resolved, and Impact would throw it
	// away and re-resolve the bare name against the whole index. That lookup has no
	// tie-break, so a common name lands on an arbitrary row in an unrelated package
	// and drags its entire test suite in. This is not hypothetical: the index here
	// holds 636 nodes named "strings" and 57 named "stats", so a change to
	// internal/stats/savings.go reported cmd/clientsmoke and internal/cli as
	// affected — 984 false positives — while pushing the one test that covers the
	// changed function out of the default result window entirely.
	nb, err := g.store.ImpactFrom(ctx, root, graphTraversalOpts(g.store.DerivedCallsAdmittedFor(ctx, root.ID)))
	if err != nil {
		return
	}
	// The only signal that this answer is short. Discarding it reproduced, in the
	// consumer, the silent-drop half of the defect: a caller told
	// "these are the tests" after a slice of the frontier was dropped runs an
	// incomplete set and reads it as complete.
	if nb.DependedOnBy.Truncated {
		g.graphTruncated = true
	}
	conf := incidentConfidence(nb.DependedOnBy.Edges)
	hops := inwardHops(root.ID, nb.DependedOnBy.Edges)
	for id, h := range hops {
		hops[id] = h + away
	}
	for _, n := range nb.DependedOnBy.Nodes {
		if g.modules.excludes(root, n) {
			continue
		}
		if g.seen[n.ID] {
			// Another root reached this test first; keep the shorter path of the same
			// kind (betterPath).
			if i, ok := g.testAt[n.ID]; ok && hops[n.ID] > 0 && betterPath(g.tests[i], hops[n.ID], aside) {
				g.tests[i].Hops = hops[n.ID]
			}
			continue
		}
		g.seen[n.ID] = true
		if n.Kind == topology.KindTest {
			c := conf[n.ID]
			if c == 0 {
				c = graphEdgeBaseline
			}
			// A test in the changed package that calls the changed function is
			// reached by an edge now that same-package calls resolve, but it still
			// sits where the change happened; labelling it a dependency would hide
			// the changed package's test names.
			reason := reasonGraph
			if g.dirs[filepath.Dir(n.Path)] == reasonChanged {
				reason = reasonChanged
			}
			g.testAt[n.ID] = len(g.tests)
			g.tests = append(g.tests, affectedTest{Node: n, Confidence: c, Reason: reason, Hops: hops[n.ID], Aside: aside})
		} else {
			g.dependents = append(g.dependents, n)
			// Do not demote a directory that is already the changed one: a package
			// that both contains the edit and is reached by an edge is still where
			// the change actually happened.
			if d := filepath.Dir(n.Path); g.dirs[d] == "" {
				g.dirs[d] = reasonImporter
			}
		}
	}
}

// fromColocation adds tests that sit in a changed/affected directory but were
// not reached through the graph (the recall booster).
func (g *affectedGather) fromColocation(ctx context.Context) {
	// Deliberately NOT gated on g.truncated. It used to return early if the graph
	// pass had filled the budget, which meant a change with many graph dependents
	// produced zero co-located tests — and co-location is the only arm that can
	// name a test at all, since a test never lives in the file it exercises. That
	// turned a budget cap into a recall cliff.
	//
	// max_results now bounds PACKAGES, not test rows. Truncating a test list drops
	// coverage silently; truncating a package list drops a whole `go test` target
	// that the caller can see is missing.
	dirs := make([]string, 0, len(g.dirs))
	for d := range g.dirs {
		dirs = append(dirs, d)
	}
	// Changed packages first, so a cap can never drop the package the edit landed
	// in — the failure that made this bug harmful.
	sort.SliceStable(dirs, func(i, j int) bool {
		ci, cj := g.dirs[dirs[i]] == reasonChanged, g.dirs[dirs[j]] == reasonChanged
		if ci != cj {
			return ci
		}
		return dirs[i] < dirs[j]
	})
	if g.maxResults > 0 && len(dirs) > g.maxResults {
		dirs = dirs[:g.maxResults]
		g.truncated = true
	}
	tests, err := g.store.TestsInDirs(ctx, dirs)
	if err != nil {
		return
	}
	for _, n := range tests {
		if g.seen[n.ID] {
			continue
		}
		g.seen[n.ID] = true
		reason := g.dirs[filepath.Dir(n.Path)]
		if reason == "" {
			reason = reasonImporter
		}
		g.tests = append(g.tests, affectedTest{Node: n, Confidence: colocatedConfidence, Reason: reason})
	}
}

// sortTests orders tests by descending confidence so graph-reached (higher)
// precede co-located (lower); insertion order breaks ties.
func (g *affectedGather) sortTests() {
	sort.SliceStable(g.tests, func(i, j int) bool {
		return g.tests[i].Confidence > g.tests[j].Confidence
	})
}

// incidentConfidence maps each node ID to the highest confidence of any edge
// incident to it within the affected subgraph — an approximation of how
// strongly that node is linked to the change.
func incidentConfidence(edges []topology.Edge) map[int64]float64 {
	m := map[int64]float64{}
	for _, e := range edges {
		if e.Confidence > m[e.FromID] {
			m[e.FromID] = e.Confidence
		}
		if e.Confidence > m[e.ToID] {
			m[e.ToID] = e.Confidence
		}
	}
	return m
}
