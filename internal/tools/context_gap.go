package tools

import (
	"context"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/plumbkit/plumb/internal/topology"
)

// context_gap.go — what the call graph cannot say, said out loud.
//
// The call resolver links package-qualified calls, bare same-package calls, and
// method calls on the caller's own receiver or on a parameter declared with a named
// type. Any other call on a receiver (a local variable, a field chain, a returned
// value) carries no type information in a syntactic parse and is left unresolved,
// so a method's caller list is short by an unknown amount and an empty one proves
// nothing. The only route from a method to such a caller is the import
// graph: a package that imports the method's package may call it. Those
// importers' declarations are surfaced as gap candidates at evidence 0, labelled
// as candidates, and never as callers (C06).

// Caps for gap candidates.
const (
	contextGapSubjects   = 8 // callables whose importers are searched
	contextGapPerSubject = 5 // candidates one subject contributes
	contextGapQuota      = 8 // candidates a pack lists, outside the ranked node cap
)

// The labels the cases require. They are spelled once so the renderer, the tests
// and the oracle cannot drift apart.
const (
	labelGoCallGraph  = "Go call graph is syntactic; receiver-method callers may be absent"
	labelNoProof      = "receiver-method call sites unresolved: an empty or short caller list is not proof of no callers"
	labelMembers      = "struct fields are not graph members (disclosed, not claimed absent)"
	labelIndexFailing = "index unavailable or failing: no relationship or test-impact claims; body from a disk snapshot"
	labelStructural   = "structural only: relationships come from the topology index; no language server was consulted"
	labelStale        = "file changed since indexing: relationships may be stale"
	labelCensus       = "caller completeness counts calls in the files the index holds only: a function used as a value, or a method called through an interface, is not a call of it"
)

func callableKind(k topology.NodeKind) bool {
	return k == topology.KindFunction || k == topology.KindMethod
}

// gapSubject is a callable whose callers the call graph may not fully show.
type gapSubject struct {
	hopNode
	callerFiles map[string]bool // files that hold a resolved caller of it
}

// gapSubjects are the callable symbol seeds and the resolved callers of those
// seeds, in a fixed order and capped. Only subjects the call-graph admission rule
// accepts qualify: for any other language there is no import-resolved graph to
// reason from, and the language label says so instead. A withheld (sensitive)
// caller is never a subject: searching on from it would walk through a sensitive
// node and name its selector in a candidate's Via.
func (e *expander) gapSubjects(ctx context.Context) []gapSubject {
	callerFiles := map[int64]map[string]bool{}
	var callers []contextRelated
	seedIDs := map[int64]bool{}
	for _, s := range e.seeds {
		seedIDs[s.node.ID] = true
	}
	for _, r := range e.kept {
		if r.CallerOf == 0 {
			continue
		}
		if callerFiles[r.CallerOf] == nil {
			callerFiles[r.CallerOf] = map[string]bool{}
		}
		callerFiles[r.CallerOf][r.Node.Path] = true
		if seedIDs[r.CallerOf] && !r.Withheld {
			callers = append(callers, r)
		}
	}
	slices.SortFunc(callers, compareRelated)

	var subs []gapSubject
	add := func(h hopNode) {
		if len(subs) < contextGapSubjects && callableKind(h.node.Kind) && e.derivedAdmitted(ctx, h.node.ID) {
			subs = append(subs, gapSubject{hopNode: h, callerFiles: callerFiles[h.node.ID]})
		}
	}
	for _, s := range e.seeds {
		add(s)
	}
	for _, r := range callers {
		add(hopNode{node: r.Node, dist: r.Dist, sel: nodeSelector(r.Node)})
	}
	return subs
}

// gapCandidates lists, for each subject, the declarations of the files that import
// its package, ranked and capped to the gap quota.
func (e *expander) gapCandidates(ctx context.Context) []contextRelated {
	var out []contextRelated
	seen := map[string]bool{}
	for _, sub := range e.gapSubjects(ctx) {
		if ctx.Err() != nil {
			e.stats.Deadline = true
			break
		}
		out = append(out, e.gapFor(ctx, sub, seen)...)
	}
	out = append(out, e.samePkgGapCandidates()...)
	slices.SortFunc(out, compareRelated)
	if len(out) > contextGapQuota {
		e.stats.GapMore += len(out) - contextGapQuota
		out = out[:contextGapQuota]
	}
	return out
}

// gapFor is one subject's candidates: callable declarations in the files that
// import its package, minus files that already hold a resolved caller (those are
// not a gap) and minus anything the pack already lists as a relationship.
func (e *expander) gapFor(ctx context.Context, sub gapSubject, seen map[string]bool) []contextRelated {
	pkg, ok := e.packageOf(ctx, sub.node.Path)
	if !ok {
		return nil
	}
	var out []contextRelated
	for _, f := range e.importerFiles(ctx, sub, pkg) {
		for _, d := range e.declsOf(ctx, f) {
			key := relatedIdentity(d)
			if !callableKind(d.Kind) || seen[key] || e.idents[key] {
				continue
			}
			seen[key] = true
			r := e.makeRelated(d, sub.hopNode, evidenceGap, "", 0,
				fmt.Sprintf("imports package %s, home of %s", pkg.Name, sub.sel))
			r.Gap, r.GapFor = true, sub.node.ID
			out = append(out, r)
		}
	}
	if len(out) > contextGapPerSubject {
		e.stats.GapMore += len(out) - contextGapPerSubject
		out = out[:contextGapPerSubject]
	}
	return out
}

// packageOf is the package clause node of a file, which the import resolver's
// edges point at.
func (e *expander) packageOf(ctx context.Context, p string) (topology.Node, bool) {
	for _, n := range e.nodesOf(ctx, p) {
		if n.Kind == topology.KindPackage {
			return n, true
		}
	}
	return topology.Node{}, false
}

// importerFiles are the production files outside the subject's directory that
// import its package. Each importer is checked against the scope before it is
// listed, the same as every other hop.
func (e *expander) importerFiles(ctx context.Context, sub gapSubject, pkg topology.Node) []string {
	res, err := e.store.ImpactFrom(ctx, pkg, topology.ImpactOpts{
		Depth: 1, MaxNodes: contextHopNodes, MaxBytes: topology.MaxTraversalBytes(), EdgeKinds: []string{"imports"},
	})
	if err != nil || res.DependedOnBy == nil {
		if err != nil {
			e.fail(ctx, err)
		}
		return nil
	}
	if res.DependedOnBy.Truncated {
		e.stats.ImportersCapped++
	}
	dir := path.Dir(sub.node.Path)
	var files []string
	for _, n := range res.DependedOnBy.Nodes {
		if n.Kind != topology.KindImport || path.Dir(n.Path) == dir || isTestPath(n.Path) || sub.callerFiles[n.Path] {
			continue
		}
		if e.allowedPath(n.Path) {
			files = append(files, n.Path)
		}
	}
	slices.Sort(files)
	return slices.Compact(files)
}

// coverageGap says which languages the index holds files for but cannot parse,
// when the caller seeded one of them: its symbols and relationships are unknown,
// not absent. The census is a few COUNTs, so it is read only when it is needed.
func coverageGap(store *topology.Store, seeds []contextSeed) []string {
	if store == nil || !slices.ContainsFunc(seeds, func(s contextSeed) bool { return s.Coverage != "" }) {
		return nil
	}
	uncovered := store.Status().UncoveredFiles
	if len(uncovered) == 0 {
		return nil
	}
	var parts []string
	for _, lang := range slices.Sorted(maps.Keys(uncovered)) {
		parts = append(parts, fmt.Sprintf("%s (%d)", lang, uncovered[lang]))
	}
	return []string{"coverage gap: the index holds files it has no extractor for (" + strings.Join(parts, ", ") +
		"); their symbols and relationships are unknown, not absent"}
}

// callerNote is what a callable seed's resolved caller list does and does not say.
type callerNote struct {
	Selector    string
	Resolved    int
	NameMatched int // same-package name-match callers listed (heuristic, never counted as resolved)

	// Census is set when the index's per-call outcomes were read for the seed's name
	// (Go only): Indexed is its resolved callers in the index, Open how many recorded
	// calls of the name the resolver left open that could be it, and OpenAt where
	// the first of them are.
	Census  bool
	Method  bool
	Name    string
	Indexed int // resolved callers the index holds in the scope, however many the walk listed
	// IndexedOutside and OpenOutside are the resolved callers and open calls the
	// scope leaves out: counted, never named.
	IndexedOutside int
	OpenOutside    int
	// Unclaimable says why the list may not be called complete whatever the count
	// (censusDoubt), "" when nothing stands in the way.
	Unclaimable string
	Open        int
	OpenAt      []string // distinct places, at most contextCensusSites
	// OpenShown is how many of the Open calls the places in OpenAt hold.
	OpenShown int
}

// languageNote is what the call graph covers for one language in the pack.
type languageNote struct {
	Language  string
	Admitted  bool // function-level cross-file call edges exist for it
	Heuristic bool // its relationships here are heuristic edges
}

// contextExpansion is the expansion's record on the pack: whether it ran, what it
// could not do, and the disclosures the gaps section builds from it.
type contextExpansion struct {
	Ran       bool
	Stats     expansionStats
	Callers   []callerNote
	Languages []languageNote
	// NameMatches counts the related entries and gap candidates found by a same-package
	// name match, which the gaps section explains once.
	NameMatches int
}

// finish adds the gap candidates, applies the node cap and returns the pool in
// rank order, with the gap candidates after it.
func (e *expander) finish(ctx context.Context) []contextRelated {
	gaps := e.gapCandidates(ctx)
	pool := slices.Clone(e.kept)
	slices.SortFunc(pool, compareRelated)
	if room := contextMaxExpansionNodes - len(gaps); len(pool) > room {
		e.stats.Truncated += len(pool) - room
		pool = pool[:room]
	}
	return append(pool, gaps...)
}

// summarise records the expansion on the pack's side of the contract.
func (e *expander) summarise(ctx context.Context, related []contextRelated) contextExpansion {
	x := contextExpansion{Ran: true, Stats: e.stats}
	langs := map[string]topology.Node{}
	heuristic := map[string]bool{}
	note := func(n topology.Node) {
		if n.Language != "" && n.Language != "markdown" {
			if _, ok := langs[n.Language]; !ok {
				langs[n.Language] = n
			}
		}
	}
	for _, s := range e.seeds {
		note(s.node)
		if callableKind(s.node.Kind) {
			c := e.callerNote(s, related)
			e.census(ctx, s.node, &c)
			x.Callers = append(x.Callers, c)
		}
	}
	// A file seed's top declarations are what the caller will edit, so their caller
	// lists get the census too; the file seed itself has no caller list to word.
	for _, r := range e.kept {
		if r.Root && !r.Withheld && callableKind(r.Node.Kind) {
			c := e.callerNote(hopNode{node: r.Node, sel: nodeSelector(r.Node)}, related)
			if e.census(ctx, r.Node, &c); c.Census {
				x.Callers = append(x.Callers, c)
			}
		}
	}
	for _, r := range related {
		note(r.Node)
		if r.Source == sourceHeuristic {
			heuristic[r.Node.Language] = true
		}
		if r.NameMatch {
			x.NameMatches++
		}
	}
	for _, name := range slices.Sorted(maps.Keys(langs)) {
		x.Languages = append(x.Languages, languageNote{
			Language: name, Admitted: e.derivedAdmitted(ctx, langs[name].ID), Heuristic: heuristic[name],
		})
	}
	return x
}

func (e *expander) callerNote(s hopNode, related []contextRelated) callerNote {
	n, matched := 0, 0
	for _, r := range related {
		if r.CallerOf == s.node.ID {
			n++
		}
		if r.NameMatch && !r.Gap && r.ParentID == s.node.ID {
			matched++
		}
	}
	return callerNote{Selector: s.sel, Resolved: n, NameMatched: matched}
}

// relationGaps is the disclosure text for the expansion, in the order a reader
// needs it: what kind of evidence this is, what the call graph cannot see, and
// what the caps cut. It says what is absent; it never says there is nothing.
func (p *contextPack) relationGaps() []string {
	x := p.Expansion
	if !x.Ran {
		return nil
	}
	gaps := []string{p.LSP.gap()}
	for _, l := range x.Languages {
		switch {
		case l.Admitted && l.Language == "go":
			gaps = append(gaps, labelGoCallGraph+"; "+labelNoProof)
		case l.Admitted:
			gaps = append(gaps, moduleCallGraphLabel(l.Language))
		default:
			gaps = append(gaps, languageGap(l))
		}
	}
	if slices.ContainsFunc(p.Files, func(f bodyFile) bool { return f.Changed }) {
		gaps = append(gaps, labelStale)
	}
	if x.NameMatches > 0 {
		gaps = append(gaps, labelSamePackage)
	}
	census := false
	for _, c := range x.Callers {
		gaps = append(gaps, c.text(x.Stats.capped()))
		census = census || c.Census
	}
	if census {
		gaps = append(gaps, labelCensus)
	}
	if x.Stats.MembersListed {
		gaps = append(gaps, labelMembers)
	}
	return append(gaps, x.Stats.gaps()...)
}

// moduleCallGraphLabel words what the module resolver follows for lang (Python,
// TypeScript, JavaScript), and what it does not, so a short caller list is read
// as the floor it is.
func moduleCallGraphLabel(lang string) string {
	self := "this"
	if lang == "python" {
		self = "self/cls"
	}
	return fmt.Sprintf("%s call graph is import-resolved: calls through an import, %s or an imported class are followed; "+
		"calls through other values, dynamic dispatch and re-exports are not, so an empty or short caller list is not proof of no callers",
		lang, self)
}

func languageGap(l languageNote) string {
	kind := ""
	suffix := ""
	if l.Heuristic {
		kind, suffix = "heuristic ", " (confidence 0.8)"
	}
	return fmt.Sprintf("cross-file call graph unavailable for %s; intra-file %scall edges only%s", l.Language, kind, suffix)
}

// text words one seed's caller list. A list that is empty, short or cut is never
// "no callers", and a walk that was cut says so before it says anything about what
// the index holds: an empty list from a walk that stopped early reports where the
// walk got to, not what the index knows.
func (c callerNote) text(capped bool) string {
	if c.Census {
		return c.censusText()
	}
	switch {
	case capped && c.Resolved == 0:
		return fmt.Sprintf("callers of %s: none reached before the walk was cut (a cap, the deadline or an index error stopped it), so the index was not fully asked; this is not proof of no callers", c.Selector)
	case capped:
		return fmt.Sprintf("callers of %s: %d resolved by the walk%s; the list may be incomplete (a cap or the deadline cut the walk)", c.Selector, c.Resolved, c.matched())
	case c.Resolved == 0:
		return fmt.Sprintf("callers of %s: none resolved in the index%s; this is not proof of no callers (gap candidates, if any, are listed separately or counted as omitted)", c.Selector, c.matched())
	}
	return fmt.Sprintf("callers of %s: %d resolved by the walk%s; the call graph is syntactic, so more may exist", c.Selector, c.Resolved, c.matched())
}

// matched words the same-package name matches beside the resolved callers, so the
// two are never one count.
func (c callerNote) matched() string {
	if c.NameMatched == 0 {
		return ""
	}
	return fmt.Sprintf(", plus %d same-package name match(es) (e1)", c.NameMatched)
}

// capped reports that a cap, the deadline or an error may have cut the walk.
func (s expansionStats) capped() bool {
	return s.Deadline || s.Failed != "" || s.HopCapped > 0 || s.Truncated > 0
}

// samePackageGaps words what the same-package search did not examine or list.
func (s expansionStats) samePackageGaps() []string {
	var out []string
	if s.SamePkgMore > 0 {
		out = append(out, fmt.Sprintf("%d further same-package name match(es) beyond the per-declaration cap of %d were not listed", s.SamePkgMore, contextSamePkgPerSeed))
	}
	if s.SamePkgSkipped > 0 {
		out = append(out, fmt.Sprintf("%d sibling file(s) changed since indexing or could not be read, so their call sites were not checked for same-package callers", s.SamePkgSkipped))
	}
	if s.SamePkgCut > 0 || s.SamePkgDirsCut > 0 {
		out = append(out, fmt.Sprintf("same-package callers may be missing: %d call site(s) were beyond the scan bound of %d per declaration, %d directory call-site list(s) were cut", s.SamePkgCut, contextSamePkgSiteScan, s.SamePkgDirsCut))
	}
	return out
}

// gaps words what the caps and the scope cut.
func (s expansionStats) gaps() []string {
	var out []string
	add := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }
	if s.Deadline {
		add("expansion stopped at the %s deadline: the related list is partial", contextExpansionDeadline)
	}
	if s.Failed != "" {
		add("expansion met an index error (%s): the related list is partial", s.Failed)
	}
	if s.Truncated > 0 {
		add("%d further candidate(s) beyond the %d-node, depth-%d cap were not kept; the frozen ranking decided which", s.Truncated, contextMaxExpansionNodes, contextExpansionDepth)
	}
	if s.HopCapped > 0 {
		add("%d neighbour list(s) exceeded %d and were cut; callers or callees may be missing", s.HopCapped, contextHopNodes)
	}
	if s.MembersCapped {
		add("a type has more than %d members; the member list is capped", topology.MemberListCap)
	}
	if s.GapMore > 0 {
		add("%d further gap candidate(s) beyond their quota are not listed", s.GapMore)
	}
	if s.TestCallersMore > 0 {
		add("%d further test caller(s) beyond the per-declaration cap of %d are not listed; the affected-tests section counts their packages", s.TestCallersMore, contextTestCallersPerDecl)
	}
	if s.ImportersCapped > 0 {
		add("%d importer list(s) exceeded %d and were cut; gap candidates may be missing", s.ImportersCapped, contextHopNodes)
	}
	out = append(out, s.samePackageGaps()...)
	if s.Excluded > 0 {
		add("%d file(s) reached from the seeds are outside within/corpora and were left out; nothing was expanded through them", s.Excluded)
	}
	return out
}
