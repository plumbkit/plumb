package treesitter

import (
	"slices"
	"strings"

	tsg "github.com/odvcencio/gotreesitter"

	"github.com/plumbkit/plumb/internal/topology"
)

// callresolve.go — who a same-file call belongs to and what it reaches, shared by
// every extractor.
//
// A tree carries no types, so a callee is found by name. A name alone is not
// enough at either end, because the types of one file routinely share method
// names (`run`, `init`, `String`): the CALLER is therefore found by position, and
// the CALLEE by what the call is written on. `self.go()` and an unqualified
// `go()` mean the caller's own type before any other; `Cart.go()` means Cart's.
// What is left — a method on a value whose type the file does not say — keeps the
// name match, marked ambiguous when several methods answer to it.

// callRules are the points on which the languages differ about what a call can
// reach.
type callRules struct {
	// bareIsFree: an unqualified call never reaches a method. `open(p)` in a
	// Python class is the builtin, not the class's own open.
	bareIsFree bool
	// bareMayBeBound softens bareIsFree: a method can be taken off its object
	// first (`const { push } = ctx; push(x)`), so a bare name that no function
	// answers may still mean one, never certainly.
	bareMayBeBound bool
	// namedOnly: a function that lives in a module or table is reached from
	// outside only through that module's name, so `String.trim(x)` never means
	// this file's own trim.
	namedOnly bool
	// upperIsType: by convention a capitalised receiver is a type, so when this
	// file does not declare it the method is another file's.
	upperIsType bool
	// anyIsMethod: whether a function is called on a value cannot be told from
	// where it is declared. A Zig file, or the struct a function returns, is a
	// type too; a Kotlin extension function sits at the top level.
	anyIsMethod bool
}

// callLinker turns the call sites of one parsed file into EdgeCalls.
//
// Concurrency: built and used within one Extract call; not safe for sharing.
type callLinker struct {
	lang   *tsg.Language
	src    []byte
	nodes  []topology.Node
	names  callNames
	rules  callRules
	parent map[int64]int64 // member → the node that contains it
	// modules are the file's module spans, in source order; set by the extractor
	// of a language that has them.
	modules  []moduleSpan
	cands    map[string]*candidates
	declared map[string][2]bool // see declares
	seen     map[[2]int64]int
	edges    []topology.Edge
}

func newCallLinker(lang *tsg.Language, src []byte, nodes []topology.Node, edges []topology.Edge, names callNames, rules callRules) *callLinker {
	l := &callLinker{
		lang: lang, src: src, nodes: nodes, names: names, rules: rules,
		parent: map[int64]int64{}, seen: map[[2]int64]int{}, cands: map[string]*candidates{},
	}
	for _, e := range edges {
		if e.Kind == topology.EdgeContains {
			l.parent[e.ToID] = e.FromID
		}
	}
	return l
}

// scope builds walkCallSites' `enclosing` function for a language whose callable
// scopes are a flat set of node types, each carrying its name where nameOf can
// read it.
func (l *callLinker) scope(nameOf func(n *tsg.Node) string, types ...string) func(*tsg.Node, int64) int64 {
	return func(n *tsg.Node, cur int64) int64 {
		if !slices.Contains(types, n.Type(l.lang)) {
			return cur
		}
		return l.enclosing(nameOf(n), n, cur)
	}
}

// enclosing returns the callable that n declares: of those called name, the one
// whose span holds n's first byte, the innermost if several do. The node's own
// span may start earlier than n (a template header, a decorator) and that is why
// starts are not compared for equality. A name with one callable needs no span:
// a language may record the first of several clauses, and they all belong to it.
func (l *callLinker) enclosing(name string, n *tsg.Node, cur int64) int64 {
	if ids := l.names[name]; len(ids) == 1 {
		return ids[0]
	}
	if id := l.around(l.candidates(name), clampU32(n.StartByte())); id >= 0 {
		return id
	}
	return cur
}

// link records the call from cur to whatever name means where call is written. A
// call outside any callable, or one this file does not answer, records nothing.
func (l *callLinker) link(call *tsg.Node, cur int64, name string) {
	if len(l.names[name]) == 0 {
		return
	}
	recv, op := l.receiver(call, name)
	if recv == "_G" { // Lua's table of globals, where free functions live
		recv = ""
	}
	l.linkOn(recv, op, cur, name)
}

// linkOn is link for a call whose receiver the extractor has already read.
func (l *callLinker) linkOn(recv, op string, cur int64, name string) {
	if cur < 0 || len(l.names[name]) == 0 {
		return
	}
	to, certain := l.resolve(recv, op, cur, name)
	if to < 0 {
		return
	}
	e := topology.Edge{FromID: cur, ToID: to, Kind: topology.EdgeCalls, Confidence: 0.8, Source: "heuristic"}
	if !certain {
		e.Confidence, e.Source = 0.5, "heuristic-ambiguous"
	}
	key := [2]int64{cur, to}
	if at, dup := l.seen[key]; dup {
		if certain {
			l.edges[at] = e // one unambiguous call settles the pair
		}
		return
	}
	l.seen[key] = len(l.edges)
	l.edges = append(l.edges, e)
}

// resolve picks the callee, and says whether it is the only reading.
func (l *callLinker) resolve(recv, op string, cur int64, name string) (int64, bool) {
	c := l.candidates(name)
	switch {
	case recv == "":
		return l.resolveBare(c, cur)
	case isSelfReceiver(recv):
		if own := l.inScopeOf(cur, c, false); len(own) > 0 {
			return pick(own, cur)
		}
		// Inherited, from a type this file may declare; or the file does not say
		// what the caller's own type is, and then a lone candidate stands.
		to, one := pick(c.methods, cur)
		return to, one && l.owner(cur) == ""
	case isSuperReceiver(recv):
		return pick(l.outsideOwner(c.methods, cur), cur)
	}
	return l.resolveOn(c, stripTypeArgs(recv), op, cur)
}

// resolveOn resolves a call on anything but the caller itself: a type or a
// module by its name, or else a value, whose type the file does not say.
func (l *callLinker) resolveOn(c *candidates, recv, op string, cur int64) (int64, bool) {
	typ := baseName(recv)
	if named := c.byOwnerName[typ]; typ != "" && len(named) > 0 {
		return pick(named, cur)
	}
	declared, value := l.declares(typ)
	if op == "::" || op == "." && l.rules.namedOnly || l.rules.upperIsType && isUpperName(recv) && !value {
		// The type this file declares has it from an ancestor, and which types
		// those are is not recorded. Another file's type is not answered here.
		if to, one := pick(c.methods, cur); declared && one {
			return to, false
		}
		return -1, false
	}
	return pick(c.methods, cur)
}

// resolveBare resolves an unqualified call: outwards through the scopes the
// caller sits in, then the file's free functions. Where a bare name can reach a
// method, one of another type is still possible (the caller's type may inherit
// it), but never certain.
func (l *callLinker) resolveBare(c *candidates, cur int64) (int64, bool) {
	if own := l.inScopeOf(cur, c, l.rules.bareIsFree); len(own) > 0 {
		return pick(own, cur)
	}
	if len(c.free) > 0 {
		return pick(c.free, cur)
	}
	if (l.rules.bareIsFree && !l.rules.bareMayBeBound) || l.rules.namedOnly {
		return -1, false
	}
	to, _ := pick(c.all, cur)
	return to, false
}

// pick returns the first candidate that is not the caller, and whether it was the
// only candidate. A call that can only be the caller itself is recursion, which
// is not recorded.
func pick(ids []int64, cur int64) (int64, bool) {
	for _, id := range ids {
		if id != cur {
			return id, len(ids) == 1
		}
	}
	return -1, false
}

// inScopeOf returns the candidates that belong to the innermost scope around cur
// holding any: a function nested in cur, then cur's own type, then the type
// around that one. freeOnly leaves the methods out.
func (l *callLinker) inScopeOf(cur int64, c *candidates, freeOnly bool) []int64 {
	for _, scope := range l.scopes(cur) {
		own := c.byOwner[scope]
		if freeOnly {
			own = slices.DeleteFunc(slices.Clone(own), l.isMethod)
		}
		if len(own) > 0 {
			return own
		}
	}
	return nil
}

// outsideOwner returns the first two of ids that cur's own type does not declare:
// enough to pick one and to tell whether it is the only one.
func (l *callLinker) outsideOwner(ids []int64, cur int64) []int64 {
	var out []int64
	own := l.owner(cur)
	for _, id := range ids {
		if l.owner(id) == own {
			continue
		}
		if out = append(out, id); len(out) == 2 {
			break
		}
	}
	return out
}

// receiver returns what call is written on and the operator between the two, both
// "" for an unqualified call. It reads the source rather than the tree: the text
// before the callee's name is the receiver in every language here, while the
// nodes that hold it differ in all of them.
func (l *callLinker) receiver(call *tsg.Node, name string) (recv, op string) {
	for {
		// `f(x)(y)` calls what f(x) returns; the name belongs to the inner call.
		c := firstNamedChild(call)
		if c == nil || c.Type(l.lang) != "call_expression" && c.Type(l.lang) != "generic_function" {
			break
		}
		call = c
	}
	end := call.EndByte()
	for _, c := range call.Children() {
		if isArgumentNode(c.Type(l.lang)) {
			end = c.StartByte()
			break
		}
	}
	head := string(l.src[call.StartByte():end])
	at := strings.LastIndex(head, name)
	if at < 0 {
		return "", ""
	}
	return splitReceiver(strings.TrimRight(head[:at], "` \t\r\n"))
}

func isArgumentNode(typ string) bool {
	switch typ {
	case "arguments", "argument_list", "argument_part", "call_suffix", "value_arguments", "type_arguments",
		"do_block", "block", "(":
		return true
	}
	return false
}

// splitReceiver cuts `cart?.` into the receiver and its operator. Text that ends
// in no access operator is a prefix of the call (`await`, `try`), not a receiver.
func splitReceiver(s string) (recv, op string) {
	for _, o := range []string{"::", "->", ".", ":"} {
		if r, ok := strings.CutSuffix(s, o); ok {
			return strings.TrimRight(r, "?!& \t\r\n"), o
		}
	}
	return "", ""
}

// unknownReceiver stands for a receiver whose text the extractor cannot give.
// It is spelled so that it never reads as a type or as the caller itself.
const unknownReceiver = "(?)"

func isSelfReceiver(recv string) bool {
	switch recv {
	case "self", "this", "$this", "Self", "static", "cls", "__MODULE__":
		return true
	}
	return false
}

func isSuperReceiver(recv string) bool {
	switch recv {
	case "super", "super()", "parent", "base":
		return true
	}
	return false
}

// isUpperName reports whether s reads as a type's name. One letter does not: it
// is a value in Scala's type-class style (`F.map(fa)`).
func isUpperName(s string) bool {
	return len(s) > 1 && s[0] >= 'A' && s[0] <= 'Z' && !strings.ContainsAny(s, ".()[]: \n")
}

// stripTypeArgs removes what a receiver's angle brackets hold: `Box<int>` is Box,
// and Rust's `Box::<u8>` too. Unbalanced ones are operators, and stay.
func stripTypeArgs(s string) string {
	if !strings.Contains(s, "<") {
		return s
	}
	var b strings.Builder
	depth := 0
	for _, r := range s {
		switch {
		case r == '<':
			depth++
		case r == '>':
			if depth--; depth < 0 {
				return s
			}
		case depth == 0:
			b.WriteRune(r)
		}
	}
	if depth != 0 {
		return s
	}
	return strings.TrimRight(b.String(), ": ")
}

// parentName drops the last segment of a qualified name, whichever separator the
// language joins them with; baseName is that last segment. A name that is not a
// plain chain has neither.
func parentName(q string) string {
	if i := strings.LastIndexAny(q, ".:#\\"); i > 0 {
		return strings.TrimRight(q[:i], ".:#\\")
	}
	return ""
}

func baseName(q string) string {
	if strings.ContainsAny(q, "()[]{} \t\n\"'") {
		return ""
	}
	return q[strings.LastIndexAny(q, ".:#\\")+1:]
}
