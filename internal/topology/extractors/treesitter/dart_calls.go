package treesitter

import (
	"strings"

	tsg "github.com/odvcencio/gotreesitter"
)

// dart_calls.go — the call edges of a Dart file.

// callEdges links a call site to the function it names, walking the bodies
// collected during extraction rather than re-descending the tree — see the
// bodies field for why the shared scope helper cannot do this.
func (w *dartWalk) callEdges(_ *tsg.Node) {
	l := newCallLinker(w.lang, w.src, w.nodes, w.edges, w.funcIdx, callRules{upperIsType: true})
	for _, b := range w.bodies {
		w.callsIn(b.node, b.owner, l)
	}
	w.edges = append(w.edges, l.edges...)
}

// callsIn attributes every call in one body to the function that owns it. A
// name is only treated as a call when it is followed by an argument list, which
// is what keeps a bare variable reference from inventing an edge.
//
// The grammar has no call node: `cart.total()` is the siblings `cart`, `.total`
// and `()`, so the receiver is whatever stands before the name in that run.
func (w *dartWalk) callsIn(n *tsg.Node, owner int64, l *callLinker) {
	kids := n.Children()
	for i, c := range kids {
		if i+1 < len(kids) && isDartCallSelector(kids[i+1], w.lang) {
			if c.Type(w.lang) == "identifier" {
				l.linkOn("", "", owner, c.Text(w.src))
			} else if name := w.selectedName(c); name != "" {
				l.linkOn(w.receiverBefore(kids, i), ".", owner, name)
			}
		}
		w.callsIn(c, owner, l)
	}
}

// selectedName returns the member a selector picks: `total` for `.total`,
// `?.total` and the cascade `..total`.
func (w *dartWalk) selectedName(n *tsg.Node) string {
	switch n.Type(w.lang) {
	case "selector":
		for _, c := range n.Children() {
			if name := w.selectedName(c); name != "" {
				return name
			}
		}
	case "unconditional_assignable_selector", "conditional_assignable_selector", "cascade_selector":
		if id := childByType(n, "identifier", w.lang); id != nil {
			return id.Text(w.src)
		}
	}
	return ""
}

// receiverBefore returns the text of the expression that the selector kids[i]
// is applied to: the selectors right before it, and the operand they start from.
// A cascade's operand is outside its section, so there is none before it.
func (w *dartWalk) receiverBefore(kids []*tsg.Node, i int) string {
	from := i - 1
	for from > 0 && strings.HasSuffix(kids[from].Type(w.lang), "selector") {
		from--
	}
	if from < 0 {
		return unknownReceiver
	}
	return string(w.src[kids[from].StartByte():kids[i].StartByte()])
}
