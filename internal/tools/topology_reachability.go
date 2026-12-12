package tools

import (
	"context"
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/plumbkit/plumb/internal/answer"
	"github.com/plumbkit/plumb/internal/textfmt"
	"github.com/plumbkit/plumb/internal/topology"
)

// reachabilityConfidenceLine opens every reachability response. The import
// graph is real and cross-file (linkImports), but there is no cross-package
// call graph yet — this label keeps that honest rather than implying a
// function-level answer this mode cannot give. "production imports only"
// discloses the other direction a caller must know: an edge whose importer is
// a Go _test.go file is excluded (see PackageGraph's doc in
// internal/topology/reachability.go) — a package pulled in only by a test
// helper/fixture is reported unreachable here, and every SCC>1 the layers
// shape can report is a real production cycle, never a test-only artefact.
const reachabilityConfidenceLine = "package-level (import edges, production imports only — Go _test.go importers excluded); function-level unavailable — see roadmap"

// reachabilityGoOnlyMessage is returned when package directories were indexed,
// zero directory-level edges could be folded at all, AND there is no
// independent evidence (PackageGraph.HasGoSignal) that this is a Go
// workspace. TotalEdges()==0 alone is not enough to conclude "wrong
// language": a genuinely small Go workspace can have zero FOLDABLE edges too
// (every cross-package import is stdlib-only, or its only cross-package
// import lives in a _test.go file, which isTestGoImporter deliberately
// excludes) — gating on edge count alone told real Go workspaces shaped like
// that they "weren't Go". loadPackageEdges needs a KindPackage node to carry
// its own outward "imports" edge to a KindImport node in the same file —
// today only the Go extractor emits that shape (extractors/golang/
// extractor.go). A C#/PHP/Scala/Elixir/etc workspace still indexes
// KindPackage nodes (so g.Dirs is non-empty) but produces none of those
// edges AND carries no Go signal, which would otherwise make every single
// package in the codebase look "unreachable" — a confident, wrong answer.
// Refusing is deliberately louder than that.
const reachabilityGoOnlyMessage = "topology_impact: reachability: %d package director(ies) indexed but zero import edges were foldable, and nothing in the index looks like Go — package-level reachability needs Go's per-file `package X` + `import` node/edge shape (extractors/golang), which other languages do not yet emit. Refusing rather than reporting every package unreachable; this mode is Go-only for now."

// reachabilityMaxBytes hard-caps every reachability response shape. Chosen
// well under the ~5 KB budget so the truncation note itself never
// pushes a borderline response over the line.
const reachabilityMaxBytes = 4800

// reachabilitySampleLimit caps how many packages the reachable/unreachable
// summary lists per bucket — counts first, samples capped, never the raw
// graph (the aggregateTestsByPackage pattern topology_affected.go uses).
const reachabilitySampleLimit = 10

// reachabilityLayerLimit caps how many SCCs the layers shape lists.
const reachabilityLayerLimit = 60

// reachabilityRouteCandidateLimit bounds how many topology_routes candidates
// seed the default root set — this is a root count, not a result list, so it
// stays small. A candidate past it is not used, and the roots line says so
// (reachabilityCandidateCapNote).
const reachabilityRouteCandidateLimit = 50

// reachabilityCandidateCapNote ends the roots line when the default root set was
// seeded from reachabilityRouteCandidateLimit candidates and more matched.
func reachabilityCandidateCapNote() string {
	return fmt.Sprintf(" (candidate roots capped at %d: more route candidates matched and were not used; pass roots to name others)",
		reachabilityRouteCandidateLimit)
}

// reachabilityRouteSeeds runs topology_routes' entry-point matching for the default
// root set. It asks for one candidate past the limit, so a set that exactly fills
// the limit is not reported as capped; capped says a further candidate matched and
// was dropped, which the caller carries to the roots line.
func reachabilityRouteSeeds(ctx context.Context, store *topology.Store) (routes []routeEntry, capped bool, err error) {
	routes, err = (&TopologyRoutes{}).run(ctx, store, topologyRoutesArgs{Limit: reachabilityRouteCandidateLimit + 1}, routePatterns(""))
	if err != nil {
		return nil, false, err
	}
	if len(routes) > reachabilityRouteCandidateLimit {
		return routes[:reachabilityRouteCandidateLimit], true, nil
	}
	return routes, false, nil
}

// executeReachability handles topology_impact mode="reachability": package
// (directory) level reachability from entry points, over "imports" edges
// only. It is a distinct traversal from the single-symbol blast-radius path
// above — see docs/topology.md's reachability section for why a depth-capped
// node BFS is the wrong tool here (it would silently under-report
// reachability on any dependency chain deeper than the neighbourhood cap).
func (t *TopologyImpact) executeReachability(ctx context.Context, store *topology.Store, a topologyImpactArgs) (string, error) {
	g, err := store.PackageGraph(ctx)
	if err != nil {
		return "", fmt.Errorf("topology_impact: reachability: %w", err)
	}
	if len(g.Dirs) == 0 {
		return "topology_impact: reachability: no indexed packages", nil
	}
	if len(g.Dirs) > 1 && g.TotalEdges() == 0 && !g.HasGoSignal {
		return fmt.Sprintf(reachabilityGoOnlyMessage, len(g.Dirs)), nil
	}
	if g.HasGoSignal {
		g = g.GoView()
	}

	roots, candidateDirs, rootNote, err := t.resolveReachabilityRoots(ctx, store, g, a)
	if err != nil {
		return "", err
	}
	if len(roots) == 0 {
		return "topology_impact: reachability: no root packages resolved" + rootNote, nil
	}

	res := topology.ReachableFrom(g, roots)

	switch {
	case a.PathTo != "":
		return formatReachabilityPath(g, res, a.PathTo, candidateDirs, rootNote), nil
	case a.Layers:
		return formatReachabilityLayers(g, res, candidateDirs, rootNote), nil
	default:
		return formatReachabilitySummary(g, res, candidateDirs, rootNote), nil
	}
}

// resolveReachabilityRoots turns a.Roots into resolved package directories.
// Per the card's root-resolution trap, every root is resolved through the
// PackageGraph's own directory index (built from the same node data
// linkImports validated) rather than by re-deriving identity from a raw
// string — an explicit root that does not match any indexed directory is
// reported unresolved rather than silently dropped or guessed at.
func (t *TopologyImpact) resolveReachabilityRoots(ctx context.Context, store *topology.Store, g *topology.PackageGraph, a topologyImpactArgs) (roots []string, candidateDirs map[string]bool, note string, err error) {
	if len(a.Roots) == 0 {
		return defaultReachabilityRoots(ctx, store, g)
	}
	roots, note = explicitReachabilityRoots(g, a.Roots)
	return roots, map[string]bool{}, note, nil
}

// defaultReachabilityRoots is the root set a call that names none gets: every
// `package main` directory plus the topology_routes candidates, which candidateDirs
// labels. note carries the cap on those candidates, and the absence of any root.
func defaultReachabilityRoots(ctx context.Context, store *topology.Store, g *topology.PackageGraph) (roots []string, candidateDirs map[string]bool, note string, err error) {
	candidateDirs = map[string]bool{}
	roots = append(roots, g.MainDirs()...)
	cands, capped, err := reachabilityRouteCandidates(ctx, store)
	if err != nil {
		return nil, nil, "", err
	}
	if capped {
		note = reachabilityCandidateCapNote()
	}
	for _, d := range cands {
		resolved, ok := g.ResolveDir(d)
		if !ok {
			continue
		}
		candidateDirs[resolved] = true
		roots = append(roots, resolved)
	}
	roots = dedupSortedStrings(roots)
	if len(roots) == 0 {
		note += " (no `package main` directory and no topology_routes candidate found — pass roots explicitly)"
	}
	return roots, candidateDirs, note, nil
}

// explicitReachabilityRoots resolves the roots the caller named, and words the ones
// it could not: those no indexed directory matches, and those that are not Go.
func explicitReachabilityRoots(g *topology.PackageGraph, named []string) (roots []string, note string) {
	seen := map[string]bool{}
	var unresolved, outOfScope []string
	for _, r := range named {
		if r == "main" {
			for _, d := range g.MainDirs() {
				if !seen[d] {
					seen[d] = true
					roots = append(roots, d)
				}
			}
			continue
		}
		resolved, ok := g.ResolveDir(r)
		if !ok {
			if g.NonGoDirs[r] {
				outOfScope = append(outOfScope, r)
			} else {
				unresolved = append(unresolved, r)
			}
			continue
		}
		if !seen[resolved] {
			seen[resolved] = true
			roots = append(roots, resolved)
		}
	}
	sort.Strings(roots)
	if len(unresolved) > 0 {
		note = fmt.Sprintf(" (unresolved roots, skipped: %s)", strings.Join(unresolved, ", "))
	}
	if len(outOfScope) > 0 {
		note += fmt.Sprintf(" (non-Go roots out of scope: %s)", strings.Join(outOfScope, ", "))
	}
	return roots, note
}

// reachabilityRouteCandidates reuses topology_routes' entry-point pattern
// matching to seed additional roots (HTTP handlers, CLI commands, …) beyond
// `package main` directories — labelled candidate-seeded by the caller since,
// per topology_routes' own contract, these are name/signature matches, not
// confirmed entry points.
func reachabilityRouteCandidates(ctx context.Context, store *topology.Store) (dirs []string, capped bool, err error) {
	routes, capped, err := reachabilityRouteSeeds(ctx, store)
	if err != nil {
		return nil, false, fmt.Errorf("topology_impact: reachability: route candidates: %w", err)
	}
	seen := map[string]bool{}
	for _, r := range routes {
		d := path.Dir(r.Node.Path)
		if !seen[d] {
			seen[d] = true
			dirs = append(dirs, d)
		}
	}
	sort.Strings(dirs)
	return dirs, capped, nil
}

func dedupSortedStrings(items []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, it := range items {
		if !seen[it] {
			seen[it] = true
			out = append(out, it)
		}
	}
	sort.Strings(out)
	return out
}

func formatRootList(roots []string, candidateDirs map[string]bool) string {
	parts := make([]string, len(roots))
	for i, r := range roots {
		if candidateDirs[r] {
			parts[i] = r + " (candidate-seeded)"
		} else {
			parts[i] = r
		}
	}
	return joinBoundedRoots(parts)
}

// joinBoundedRoots joins at most reachabilitySampleLimit roots and states how
// many it left out. The roots line is the header, so it sits ABOVE the answer:
// left unbounded (defaulted roots seed up to reachabilityRouteCandidateLimit
// route candidates), it alone outgrew reachabilityMaxBytes and
// capReachabilityBytes then cut the path_to answer the caller asked for. The
// header still states the full count, "roots (N)".
func joinBoundedRoots(parts []string) string {
	if len(parts) <= reachabilitySampleLimit {
		return strings.Join(parts, ", ")
	}
	return strings.Join(parts[:reachabilitySampleLimit], ", ") +
		fmt.Sprintf(", [+%d more]", len(parts)-reachabilitySampleLimit)
}

func writeReachabilityHeader(sb *strings.Builder, g *topology.PackageGraph, roots []string, candidateDirs map[string]bool, rootNote string) {
	fmt.Fprintf(sb, "topology reachability: %s\n", reachabilityConfidenceLine)
	if g.HasGoSignal && len(g.NonGoDirs) > 0 {
		fmt.Fprintf(sb, "scope: Go package directories only; non-Go package declarations in %d director(ies) out of scope\n", len(g.NonGoDirs))
	}
	fmt.Fprintf(sb, "roots (%d): %s%s\n\n", len(roots), formatRootList(roots, candidateDirs), rootNote)
}

// formatReachabilitySummary is the default shape: reachable/unreachable
// package counts, each with up to reachabilitySampleLimit samples.
// Unreachable is sorted by size descending — the biggest dead package is the
// most actionable one to notice.
func formatReachabilitySummary(g *topology.PackageGraph, res *topology.ReachabilityResult, candidateDirs map[string]bool, rootNote string) string {
	var sb strings.Builder
	writeReachabilityHeader(&sb, g, res.Roots, candidateDirs, rootNote)

	reached := make([]string, 0, len(res.Reachable))
	for d := range res.Reachable {
		reached = append(reached, d)
	}
	sort.Strings(reached)
	fmt.Fprintf(&sb, "reachable: %d package(s)\n", len(reached))
	shown := reached
	if len(shown) > reachabilitySampleLimit {
		shown = shown[:reachabilitySampleLimit]
	}
	for _, d := range shown {
		fmt.Fprintf(&sb, "  %s\n", d)
	}
	if len(reached) > len(shown) {
		fmt.Fprintf(&sb, "  [+%d more]\n", len(reached)-len(shown))
	}
	sb.WriteString("\n")

	unreached := g.Unreachable(res.Reachable)
	fmt.Fprintf(&sb, "unreachable: %d package(s) (sorted by size — the actionable ones; a package used only by tests appears here by design — confirm before deleting)\n", len(unreached))
	ushown := unreached
	if len(ushown) > reachabilitySampleLimit {
		ushown = ushown[:reachabilitySampleLimit]
	}
	for _, info := range ushown {
		fmt.Fprintf(&sb, "  %s (%d node(s))\n", info.Dir, info.NumNodes)
	}
	if len(unreached) > len(ushown) {
		fmt.Fprintf(&sb, "  [+%d more]\n", len(unreached)-len(ushown))
	}

	return capReachabilityBytes(sb.String())
}

// formatReachabilityPath returns the single shortest root -> target directory
// chain, or a clear no-path answer — an unreached target is a legitimate
// finding, never an error.
func formatReachabilityPath(g *topology.PackageGraph, res *topology.ReachabilityResult, pathTo string, candidateDirs map[string]bool, rootNote string) string {
	var sb strings.Builder
	writeReachabilityHeader(&sb, g, res.Roots, candidateDirs, rootNote)

	target, ok := g.ResolveDir(pathTo)
	if !ok {
		if g.NonGoDirs[pathTo] {
			fmt.Fprintf(&sb, "path_to %q: out of scope (non-Go package directory)\n", pathTo)
		} else {
			fmt.Fprintf(&sb, "path_to %q: not an indexed Go package directory\n", pathTo)
		}
		return capReachabilityBytes(sb.String())
	}
	chain, found := topology.PathTo(res, target)
	if !found {
		fmt.Fprintf(&sb, "path to %s: no path — unreachable from the given roots\n", target)
		return capReachabilityBytes(sb.String())
	}
	fmt.Fprintf(&sb, "path to %s:\n  %s\n", target, strings.Join(chain, " -> "))
	return capReachabilityBytes(sb.String())
}

// formatReachabilityLayers returns the package-SCC condensation of the
// reachable subgraph as topological layers. A component with more than one
// package IS the finding — it is flagged [cycle] rather than filtered.
func formatReachabilityLayers(g *topology.PackageGraph, res *topology.ReachabilityResult, candidateDirs map[string]bool, rootNote string) string {
	var sb strings.Builder
	writeReachabilityHeader(&sb, g, res.Roots, candidateDirs, rootNote)

	sccs := topology.CondenseSCCs(g, res.Reachable)
	cycles := 0
	for _, s := range sccs {
		if s.Cycle {
			cycles++
		}
	}
	fmt.Fprintf(&sb, "layers: %d SCC(s) over %d reachable package(s), %d flagged as cycles\n", len(sccs), len(res.Reachable), cycles)

	curLayer := -1
	shown := 0
	for _, s := range sccs {
		if shown >= reachabilityLayerLimit {
			fmt.Fprintf(&sb, "  [+%d more SCC(s)]\n", len(sccs)-shown)
			break
		}
		if s.Layer != curLayer {
			curLayer = s.Layer
			fmt.Fprintf(&sb, "  layer %d:\n", curLayer)
		}
		label := ""
		if s.Cycle {
			label = "  [cycle]"
		}
		fmt.Fprintf(&sb, "    %s%s\n", strings.Join(s.Packages, ", "), label)
		shown++
	}

	return capReachabilityBytes(sb.String())
}

// capReachabilityBytes is the hard backstop under reachabilityMaxBytes,
// truncating on a line boundary and saying so first. The per-shape sample caps
// above are what actually shape a normal answer; this only fires on a
// pathologically wide result. The notice is counted inside the cap, so the cut
// is made to the room it leaves.
func capReachabilityBytes(s string) string {
	s = strings.TrimRight(s, "\n")
	if len(s) <= reachabilityMaxBytes {
		return s
	}
	total := strings.Count(s, "\n") + 1
	// The notice's width depends on the line counts it states, so it is sized for
	// the widest it could be: every line shown.
	room := reachabilityMaxBytes - len(answer.Lead(reachabilityCut(total, total))) - len("\n\n")
	cut := s[:room]
	if idx := strings.LastIndexByte(cut, '\n'); idx > 0 {
		cut = cut[:idx]
	}
	return withTruncationBanner(cut, reachabilityCut(strings.Count(cut, "\n")+1, total))
}

// reachabilityCut describes a reachability response cut at its byte cap.
func reachabilityCut(shown, total int) answer.Cut {
	return answer.Cut{
		Unit: "lines", Shown: shown, Total: total,
		Cause:  "the " + textfmt.HumanBytes(reachabilityMaxBytes) + " reachability response cap",
		Regrow: "a narrower call",
		Narrow: []string{"roots", "path_to", "granularity"},
	}
}
