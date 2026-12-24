package treesitter

import (
	"bytes"
	"strings"

	tsg "github.com/odvcencio/gotreesitter"

	"github.com/plumbkit/plumb/internal/topology"
)

// walkError walks an ERROR node's children in document order, naming the
// definitions it holds only as loose tokens. From gotreesitter 0.59 one syntax
// error can turn the rest of a Python file into a flat ERROR: a `def` keyword
// (sometimes lexed as an identifier), then the name (or a call whose callee is
// the name), then `:`, with no function_definition to walk. 60 stdlib files
// with one stray `(` kept 79% of their symbols against 89% on 0.57; with this
// recovery, 89%.
//
// It stays sound by taking only what the parser itself lexed: a `def` or
// `class` token that starts its line (so never text inside a string or a
// comment) followed by a name token. Ownership comes from indentation (see
// openScope): a `def` indented under an open class is its method, one under
// an open function is a local and is left out. Everything else,
// nested ERRORs and typed definitions included, is walked in place, so loose
// and typed definitions meet in file order. The extent of a recovered body is
// unknown, so its node carries its line and no byte span.
func (w *pyWalk) walkError(n *tsg.Node, enclosingClass int64, inFunc bool) {
	kids := n.Children()
	for i, c := range kids {
		var next *tsg.Node
		if i+1 < len(kids) {
			next = kids[i+1]
		}
		if w.recoverAt(c, next) {
			continue
		}
		w.dedentAt(c)
		w.walk(c, enclosingClass, inFunc)
	}
}

// recoverAt names a loose definition whose keyword is c and whose name is
// next (or, when the keyword ended one ERROR and its name began the next, the
// next token on the same line), reporting whether it did. A keyword with no
// name still ends the scopes it dedents out of and opens one nothing is
// placed under, so the body of a class it could not name is never given to
// the class above.
func (w *pyWalk) recoverAt(c, next *tsg.Node) bool {
	kw := w.looseKeyword(c)
	if kw == "" || !startsLine(w.src, int(c.StartByte()), kw) {
		return false
	}
	col := lineIndent(w.src, int(c.StartByte()))
	w.closeLoose(col)
	name := ""
	if next != nil && next.StartPoint().Row == c.StartPoint().Row {
		// Only a name on the keyword's own line: `def` alone on a line, then
		// `foo = 3` below, names no function foo.
		name = w.looseName(next)
	}
	if name == "" {
		name = w.looseName(w.nextLeafOnLine(c))
	}
	if name == "" {
		w.openScopes = append(w.openScopes, openScope{col: col, idx: -1})
		return false
	}
	owner, qual, kind := int64(-1), name, kw
	if k := len(w.openScopes); k > 0 {
		top := w.openScopes[k-1]
		if top.name == "" {
			// Under a scope it could not name: placing it anywhere would be a guess.
			w.openScopes = append(w.openScopes, openScope{col: col, idx: -1})
			return false
		}
		// A class's method, or (idx -1) a local of the function above, named
		// as the walk names a nested function.
		owner, qual = top.idx, top.name+"."+name
	}
	idx := w.addLoose(kind, name, qual, c, owner)
	scope := openScope{col: col, idx: idx, name: qual}
	if kw == "def" {
		scope.idx = -1 // a function owns nothing: what is under it is a local
	}
	w.openScopes = append(w.openScopes, scope)
	return true
}

// dedentAt applies the dedent rule for a statement keyword the error recovery
// left loose at the start of its line (`if`, `else:`, `@decorator`, ...): it
// is a statement at that indentation whatever the parser made of the rest.
// The stray token itself is punctuation, so it never counts.
func (w *pyWalk) dedentAt(c *tsg.Node) {
	if len(w.openScopes) == 0 || !pyDedentKeywords[c.Type(w.lang)] || !startsLine(w.src, int(c.StartByte()), "") {
		return
	}
	w.closeLoose(lineIndent(w.src, int(c.StartByte())))
}

var pyDedentKeywords = map[string]bool{
	"if": true, "elif": true, "else": true, "for": true, "while": true, "try": true,
	"except": true, "finally": true, "with": true, "return": true, "import": true,
	"from": true, "raise": true, "pass": true, "break": true, "continue": true,
	"global": true, "nonlocal": true, "assert": true, "del": true, "@": true,
}

// nextLeafOnLine is the first token after n in document order, when it starts
// on n's line; nil otherwise.
func (w *pyWalk) nextLeafOnLine(n *tsg.Node) *tsg.Node {
	cur := n
	for cur != nil && cur.NextSibling() == nil {
		cur = cur.Parent()
	}
	if cur == nil {
		return nil
	}
	leaf := cur.NextSibling()
	for leaf.ChildCount() > 0 && leaf.Type(w.lang) != "call" {
		leaf = leaf.Child(0)
	}
	if leaf.StartPoint().Row != n.StartPoint().Row {
		return nil
	}
	return leaf
}

// lineIndent is the indentation, in bytes, of the line holding src[at]: the
// column a statement starting there stands at, `async def` included.
func lineIndent(src []byte, at int) uint32 {
	var n uint32
	for k := bytes.LastIndexByte(src[:at], '\n') + 1; k < at && (src[k] == ' ' || src[k] == '\t'); k++ {
		n++
	}
	return n
}

// openScope is a class or function the walk has entered whose body may still
// be open: the walk visits the file in order, a body's definitions can sit in
// a later ERROR than its header, and only indentation says where it ends.
type openScope struct {
	col uint32
	// idx is the class a definition under it is owned by: -1 for a function,
	// whose definitions are its locals, and for an unnamed scope.
	idx int64
	// name is the qualified name a definition under it extends; "" for a
	// scope the recovery could not name, under which nothing is placed.
	name string
}

// closeLoose ends every open scope indented at col or deeper: a definition
// or statement there is not inside it. This is Python's dedent rule, applied
// only to what the parser recognised (closeByStatement), never to error
// tokens: the stray "(" that caused the error usually sits at column 0.
func (w *pyWalk) closeLoose(col uint32) {
	for n := len(w.openScopes); n > 0 && w.openScopes[n-1].col >= col; n-- {
		w.openScopes = w.openScopes[:n-1]
	}
}

// closeByStatement applies the dedent rule for a parsed statement: one that
// stands in a block or the module at column c ends every scope indented at c
// or deeper, even when the scope's own node ended earlier. So does an `if`,
// `for`, `try` or other `*_statement` the recovery left whole as a direct
// child of an ERROR: a module-level `if` above the stray token is one, and the
// definitions in it are not the open class's. An ERROR is not a statement, a
// statement holding one may be the stray token itself (a "(" at column 0 opens
// a parenthesised expression), and a comment does not dedent.
func (w *pyWalk) closeByStatement(n *tsg.Node) {
	if len(w.openScopes) == 0 || n.HasErrorOrMissing() {
		return
	}
	t := n.Type(w.lang)
	if t == "comment" {
		return
	}
	p := n.Parent()
	if p == nil {
		return
	}
	switch pt := p.Type(w.lang); {
	case pt == "block" || pt == "module":
	case pt == "ERROR" && strings.HasSuffix(t, "_statement"):
	default:
		return
	}
	w.closeLoose(n.StartPoint().Column)
}

// looseKeyword is "def" or "class" when n is that keyword, as a keyword token
// or as an identifier the error recovery lexed it into; "" otherwise.
func (w *pyWalk) looseKeyword(n *tsg.Node) string {
	switch t := n.Type(w.lang); t {
	case "def", "class":
		return t
	case "identifier":
		if s := string(w.src[n.StartByte():n.EndByte()]); s == "def" || s == "class" {
			return s
		}
	}
	return ""
}

// startsLine reports whether only indentation precedes src[at] on its line,
// or `async` before a `def`.
func startsLine(src []byte, at int, kw string) bool {
	j := bytes.LastIndexByte(src[:at], '\n') + 1
	head := bytes.TrimSpace(src[j:at])
	return len(head) == 0 || kw == "def" && string(head) == "async"
}

// looseName is the defined name: an identifier token, or the callee of a call
// token (`name(params)` recovered as a call). "" for anything else.
func (w *pyWalk) looseName(n *tsg.Node) string {
	switch n.Type(w.lang) {
	case "identifier":
		s := string(w.src[n.StartByte():n.EndByte()])
		if s == "def" || s == "class" {
			return ""
		}
		return s
	case "call":
		if fn := n.ChildByFieldName("function", w.lang); fn != nil && fn.Type(w.lang) == "identifier" {
			return string(w.src[fn.StartByte():fn.EndByte()])
		}
	}
	return ""
}

// recoverWithin walks every ERROR under n, in order, for the nodes the walk
// does not descend (an assignment: a call that swallowed the next definitions
// is one), without walking anything else there.
func (w *pyWalk) recoverWithin(n *tsg.Node, enclosingClass int64) {
	for _, c := range n.Children() {
		if c.Type(w.lang) == "ERROR" {
			w.walkError(c, enclosingClass, false)
		} else {
			w.recoverWithin(c, enclosingClass)
		}
	}
}

// addLoose appends a recovered definition and, under an owner, its
// containment edge.
func (w *pyWalk) addLoose(kw, name, qual string, at *tsg.Node, owner int64) int64 {
	kind := topology.KindClass
	if kw == "def" {
		kind = topology.KindFunction
		if owner >= 0 {
			kind = topology.KindMethod
		}
		if isTestName(name) {
			kind = topology.KindTest
		}
	}
	idx := int64(len(w.nodes))
	ln := line(at.StartPoint())
	w.nodes = append(w.nodes, topology.Node{
		Kind: kind, Name: name, Qualified: qual,
		StartLine: ln, EndLine: ln, Language: "python", Path: w.path,
	})
	if kw == "def" {
		w.funcIdx.add(name, idx)
	}
	if owner >= 0 {
		w.edges = append(w.edges, topology.Edge{
			FromID: owner, ToID: idx, Kind: topology.EdgeContains, Confidence: 1.0, Source: "extractor",
		})
	}
	return idx
}

// openClass records a typed class on the open-scope stack, so that a method
// error recovery cut loose from its body can still find it (adoptOrphan,
// recoverAt).
func (w *pyWalk) openClass(n *tsg.Node, idx int64) {
	w.openScopes = append(w.openScopes, openScope{col: n.StartPoint().Column, idx: idx, name: w.nodes[idx].Qualified})
}

// adoptOrphan is where a typed definition belongs: the class that
// owns it (or -1) and the prefix its qualified name takes when the parse tree
// gives it none (or ""). Normally that is enclosingClass and no prefix. But an
// indented definition the walk reaches outside any class or function body was
// cut from the body it was in by error recovery (one stray `(` before an
// `else:` in a class does it), directly or inside an `if` or `for` that came
// loose with it. It belongs to the nearest scope still open and indented less
// than it (the caller has just closed the others, so a definition at column 0
// finds none, nor one in a statement at column 0): a class's method, or a
// function's local named under it as the clean parse names one.
func (w *pyWalk) adoptOrphan(enclosingClass int64, inFunc bool) (owner int64, prefix string) {
	k := len(w.openScopes)
	if enclosingClass >= 0 || inFunc || k == 0 {
		return enclosingClass, ""
	}
	top := w.openScopes[k-1]
	return top.idx, top.name
}

// openFunc records a typed function on the open-scope stack, so that a
// definition indented under it is taken as its local, not as a method. Its
// idx is -1: adoptOrphan and recoverAt never make it an owner. named reports
// whether addFunc emitted it (as the last node); an unnamed one leaves its
// scope unnamed, and nothing is placed under it.
func (w *pyWalk) openFunc(n *tsg.Node, named bool) {
	scope := openScope{col: n.StartPoint().Column, idx: -1}
	if named {
		scope.name = w.nodes[len(w.nodes)-1].Qualified
	}
	w.openScopes = append(w.openScopes, scope)
}
