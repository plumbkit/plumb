package treesitter

import (
	"slices"
	"strings"

	tsg "github.com/odvcencio/gotreesitter"

	"github.com/plumbkit/plumb/internal/topology"
)

// callcandidates.go — which callables of a file answer to a name, grouped by
// where they are declared. Generated code can hold thousands of types with the
// same method names, so everything a call asks is looked up, never scanned for.

// callNames indexes a file's callables by name, in declaration order.
type callNames map[string][]int64

func (c callNames) add(name string, idx int64) { c[name] = append(c[name], idx) }

// addFirst registers a callable ahead of its namesakes, so it is the one an
// ambiguous call is linked to: a C++ definition goes before the declaration it
// completes, because the body is where its own calls are recorded.
func (c callNames) addFirst(name string, idx int64) {
	c[name] = append([]int64{idx}, c[name]...)
}

// moduleSpan is a module or namespace that is not itself a node: Rust's
// `mod m {…}`, TypeScript's `namespace N {…}`.
type moduleSpan struct {
	name       string
	start, end int
}

func moduleSpanOf(n *tsg.Node, name string) moduleSpan {
	return moduleSpan{name: name, start: clampU32(n.StartByte()), end: clampU32(n.EndByte())}
}

// candidates are the callables that share one name.
type candidates struct {
	all           []int64
	methods, free []int64 // all, split by isMethod; methods is all under anyIsMethod
	byOwner       map[string][]int64
	byOwnerName   map[string][]int64 // keyed by the last segment of the owner, or the module
	byStart       []int64            // the ones with a span, in source order
}

func (l *callLinker) candidates(name string) *candidates {
	if c, ok := l.cands[name]; ok {
		return c
	}
	c := &candidates{all: l.names[name], byOwner: map[string][]int64{}, byOwnerName: map[string][]int64{}}
	for _, id := range c.all {
		if l.isMethod(id) {
			c.methods = append(c.methods, id)
		} else {
			c.free = append(c.free, id)
		}
		owner := l.owner(id)
		c.byOwner[owner] = append(c.byOwner[owner], id)
		if owner == "" {
			owner = l.moduleAround(l.nodes[id].StartByte)
		}
		if owner = baseName(owner); owner != "" {
			c.byOwnerName[owner] = append(c.byOwnerName[owner], id)
		}
		if l.nodes[id].HasBytes {
			c.byStart = append(c.byStart, id)
		}
	}
	if l.rules.anyIsMethod {
		c.methods = c.all
	}
	slices.SortStableFunc(c.byStart, func(a, b int64) int { return l.nodes[a].StartByte - l.nodes[b].StartByte })
	l.cands[name] = c
	return c
}

// innermost returns the index of the smallest of n nested or disjoint spans,
// sorted by start, that holds at, or -1.
func innermost(n, at int, span func(i int) (start, end int)) int {
	lo, hi := 0, n
	for lo < hi {
		mid := (lo + hi) / 2
		if start, _ := span(mid); start <= at {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	for i := lo - 1; i >= 0; i-- {
		if _, end := span(i); at < end {
			return i
		}
	}
	return -1
}

// around returns the innermost of the candidates whose span holds at, or -1.
func (l *callLinker) around(c *candidates, at int) int64 {
	i := innermost(len(c.byStart), at, func(i int) (int, int) {
		n := &l.nodes[c.byStart[i]]
		return n.StartByte, n.EndByte
	})
	if i < 0 {
		return -1
	}
	return c.byStart[i]
}

func (l *callLinker) moduleAround(at int) string {
	i := innermost(len(l.modules), at, func(i int) (int, int) { return l.modules[i].start, l.modules[i].end })
	if i < 0 {
		return ""
	}
	return l.modules[i].name
}

func (l *callLinker) isMethod(id int64) bool {
	if l.nodes[id].Kind == topology.KindMethod {
		return true
	}
	if p, ok := l.parent[id]; ok && isTypeKind(l.nodes[p].Kind) {
		return true
	}
	return l.rules.namedOnly && l.owner(id) != ""
}

func isTypeKind(k topology.NodeKind) bool { return k == topology.KindClass || k == topology.KindType }

// declares reports whether the file declares name as a type, and as a value.
func (l *callLinker) declares(name string) (typ, value bool) {
	if l.declared == nil {
		l.declared = map[string][2]bool{}
		for i := range l.nodes {
			n := &l.nodes[i]
			d := l.declared[n.Name]
			d[0] = d[0] || isTypeKind(n.Kind)
			d[1] = d[1] || n.Kind == topology.KindVariable || n.Kind == topology.KindConstant
			l.declared[n.Name] = d
		}
	}
	d := l.declared[name]
	return d[0], d[1]
}

// scopes lists the qualified names around id, innermost first, id's own included.
func (l *callLinker) scopes(id int64) []string {
	var out []string
	for range maxScopeDepth {
		out = append(out, l.scopeName(id))
		p, ok := l.parent[id]
		if !ok {
			break
		}
		id = p
	}
	for q := parentName(l.scopeName(id)); q != ""; q = parentName(q) {
		out = append(out, q)
	}
	return out
}

// maxScopeDepth bounds the climb through containers, so that a cycle in the
// containment edges of a damaged file cannot make it endless.
const maxScopeDepth = 32

// owner names the scope a callable is declared in: its containing node, or what
// its qualified name says for one defined out of line (`void Cart::go()`). What
// Kotlin declares in a class's unnamed companion belongs to the class.
func (l *callLinker) owner(id int64) string {
	p, ok := l.parent[id]
	if !ok {
		return parentName(l.nodes[id].Qualified)
	}
	if class, nested := l.parent[p]; nested && l.nodes[p].Name == "Companion" {
		p = class
	}
	return l.scopeName(p)
}

// scopeName is a node's qualified name. An Objective-C category is its class.
func (l *callLinker) scopeName(id int64) string {
	q := l.nodes[id].Qualified
	if q == "" {
		q = l.nodes[id].Name
	}
	if i := strings.IndexByte(q, '('); i > 0 {
		q = q[:i]
	}
	return q
}
