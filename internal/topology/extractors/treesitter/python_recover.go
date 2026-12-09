package treesitter

import (
	"bytes"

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
		if i+1 < len(kids) && w.recoverAt(c, kids[i+1]) {
			continue
		}
		w.walk(c, enclosingClass, inFunc)
	}
}

// recoverAt names a loose definition whose keyword is c and whose name is
// next, reporting whether it did.
func (w *pyWalk) recoverAt(c, next *tsg.Node) bool {
	kw := w.looseKeyword(c)
	if kw == "" || !startsLine(w.src, int(c.StartByte()), kw) {
		return false
	}
	name := w.looseName(next)
	if name == "" {
		return false
	}
	col := c.StartPoint().Column
	w.closeLoose(col)
	owner, qual := int64(-1), name
	if k := len(w.openScopes); k > 0 {
		top := w.openScopes[k-1]
		if top.fn {
			return false // a local of the function it is indented under
		}
		owner, qual = top.idx, top.name+"."+name
	}
	idx := w.addLoose(kw, name, qual, c, owner)
	if kw == "class" {
		w.openScopes = append(w.openScopes, openScope{col: col, idx: idx, name: qual})
	}
	return true
}

// openScope is a class or function the walk has entered whose body may still
// be open: the walk visits the file in order, a body's definitions can sit in
// a later ERROR than its header, and only indentation says where it ends.
type openScope struct {
	col  uint32
	idx  int64
	name string
	fn   bool // a function: a definition indented under it is a local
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
// or deeper, even when the scope's own node ended earlier. An ERROR is not a
// statement, a statement holding one may be the stray token itself (a "(" at
// column 0 opens a parenthesised expression), and a comment does not dedent.
func (w *pyWalk) closeByStatement(n *tsg.Node) {
	if len(w.openScopes) == 0 || n.HasErrorOrMissing() {
		return
	}
	if n.Type(w.lang) == "comment" {
		return
	}
	if p := n.Parent(); p != nil {
		if t := p.Type(w.lang); t == "block" || t == "module" {
			w.closeLoose(n.StartPoint().Column)
		}
	}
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
		w.funcIdx[name] = idx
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

// adoptOrphan is the class a function definition belongs to. Normally that
// is enclosingClass. But an indented `def` whose parent is an ERROR or the
// module itself cannot stand there in valid Python (there its parent is a
// block: a class body, or an `if` at module level): error recovery cut it from
// its class's body (one stray `(` before an `else:` in a class does it), and
// it belongs to the nearest open class indented less than it.
func (w *pyWalk) adoptOrphan(n *tsg.Node, enclosingClass int64, inFunc bool) int64 {
	if enclosingClass >= 0 || inFunc || n.StartPoint().Column == 0 {
		return enclosingClass
	}
	if p := n.Parent(); p == nil || p.Type(w.lang) != "ERROR" && p.Type(w.lang) != "module" {
		return enclosingClass
	}
	if k := len(w.openScopes); k > 0 && !w.openScopes[k-1].fn {
		return w.openScopes[k-1].idx
	}
	return enclosingClass
}

// openFunc records a typed function on the open-scope stack, so that a
// definition indented under it is taken as its local, not as a method. Its
// idx is -1: adoptOrphan and recoverAt never make it an owner.
func (w *pyWalk) openFunc(n *tsg.Node) {
	w.openScopes = append(w.openScopes, openScope{col: n.StartPoint().Column, idx: -1, fn: true})
}
