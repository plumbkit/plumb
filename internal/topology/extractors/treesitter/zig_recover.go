package treesitter

import (
	"strings"

	tsg "github.com/odvcencio/gotreesitter"

	"github.com/plumbkit/plumb/internal/topology"
)

// zigVisibility are the tokens that may precede `const`/`var` in a declaration
// and belong to it.
var zigVisibility = map[string]bool{"pub": true, "export": true, "threadlocal": true}

// walkError walks an ERROR node's children in document order. After a syntax
// error the grammar can read the rest of a Zig file as a flat ERROR whose
// declarations are loose tokens: `pub const name: Type = value;` arrives as
// `pub`, `const`, a block_label (`name:`), an assignment_expression
// (`Type = value`) and `;`, and `const name = value;` as `const`, an
// assignment_expression (`name = value`) and `;`. The first declaration of a
// run can arrive as one block_label that holds `pub const name:` whole.
//
// It stays sound by taking only a declaration in one of those shapes that ends
// in its `;`, starts in column 0 (a file-scope declaration: a local or a
// container member is indented, and which of the two is not known from loose
// tokens) and names itself with a token the parser lexed. The span runs from
// the declaration's first token to the `;`. Nested ERRORs are walked in place,
// so loose and typed declarations meet in file order. A declaration inside a
// function body is a local and is left out, as in the typed walk.
func (w *zigWalk) walkError(n *tsg.Node, enclosingType int64, inFunc bool) {
	kids := w.flattenError(n, nil)
	for i := 0; i < len(kids); i++ {
		if k := kids[i].Type(w.lang); !inFunc && (k == "const" || k == "var" || k == "block_label") {
			if used := w.recoverDecl(kids, i); used > 0 {
				i += used
				continue
			}
		}
		w.walk(kids[i], enclosingType, inFunc)
	}
}

// flattenError appends the children of n to kids, with the children of a
// nested ERROR in its place.
func (w *zigWalk) flattenError(n *tsg.Node, kids []*tsg.Node) []*tsg.Node {
	for _, c := range n.Children() {
		if c.Type(w.lang) == "ERROR" {
			kids = w.flattenError(c, kids)
		} else {
			kids = append(kids, c)
		}
	}
	return kids
}

// recoverDecl records the declaration that starts at kids[i], a `const`, a
// `var` or a block_label that holds one, and returns how many of the siblings
// after kids[i] it consumed; 0 when they are not one of the shapes walkError
// describes.
func (w *zigWalk) recoverDecl(kids []*tsg.Node, i int) int {
	first, name, isConst, j, ok := w.declHead(kids, i)
	if !ok || j+1 >= len(kids) || kids[j].Type(w.lang) != "assignment_expression" || kids[j+1].Type(w.lang) != ";" || first.StartPoint().Column != 0 {
		return 0
	}
	assign := kids[j]
	value := w.assignedValue(assign)
	if value == nil {
		return 0
	}
	if name == "" {
		if id := firstNamedChild(assign); id != nil && id.Type(w.lang) == "identifier" {
			name = id.Text(w.src)
		}
	}
	if name == "" {
		return 0
	}
	before := len(w.nodes)
	w.addRecovered(first, kids[j+1], assign, value, name, isConst)
	if before < len(w.nodes) && w.nodes[before].Kind == topology.KindType {
		w.nodes[before].DocStartByte, w.nodes[before].DocEndByte = w.recoveredDocSpan(kids, first)
	}
	return j + 1 - i
}

// recoveredDocSpan is the doc-comment span of the declaration whose first token
// is first: the run of comments among kids that ends directly above it, with
// the same trimming of `//!` lines as a typed declaration's. The typed walk
// reads the span off the declaration's previous siblings, which for a
// declaration of loose tokens are other tokens.
func (w *zigWalk) recoveredDocSpan(kids []*tsg.Node, first *tsg.Node) (start, end int) {
	i := nodeIndexIn(kids, first)
	if i < 1 || !zigIsComment(kids[i-1].Type(w.lang)) || !commentFlushBefore(w.src, kids[i-1], first.StartByte()) {
		return 0, 0
	}
	from := i - 1
	for from > 0 && zigIsComment(kids[from-1].Type(w.lang)) && commentFlushBefore(w.src, kids[from-1], kids[from].StartByte()) {
		from--
	}
	return trimContainerDoc(w.src, clampU32(kids[from].StartByte()), clampU32(kids[i-1].EndByte()))
}

// declHead reads the head of the declaration at kids[i]: its first token, the
// name when the head already holds it (a label), whether it is a `const`, and
// the index of the sibling after the head.
func (w *zigWalk) declHead(kids []*tsg.Node, i int) (first *tsg.Node, name string, isConst bool, next int, ok bool) {
	head := kids[i]
	if head.Type(w.lang) == "block_label" {
		kw, label := w.declLabel(head)
		return head, label, kw == "const", i + 1, label != ""
	}
	first, next = head, i+1
	if next < len(kids) && kids[next].Type(w.lang) == "block_label" {
		if name = w.labelName(kids[next]); name == "" {
			return nil, "", false, 0, false
		}
		next++
	}
	if i > 0 && zigVisibility[kids[i-1].Type(w.lang)] {
		first = kids[i-1]
	}
	return first, name, head.Type(w.lang) == "const", next, true
}

// addRecovered records name, declared by the tokens first..last, as
// handleVarDecl does for a typed declaration of the same value.
func (w *zigWalk) addRecovered(first, last, assign, value *tsg.Node, name string, isConst bool) {
	switch {
	case zigContainerTypes[value.Type(w.lang)]:
		idx := w.addType(assign, name)
		w.respan(idx, first, last)
		w.addContainerFields(value, idx, value.Type(w.lang) == "enum_declaration")
		w.walkChildren(value, idx, false)
	case value.Type(w.lang) == "builtin_function" && w.isImport(value):
		before := len(w.nodes)
		w.addImport(value, assign)
		if len(w.nodes) > before { // not when the target is no string, as in the typed walk
			w.respan(int64(before), first, last)
		}
	default:
		kind := topology.KindVariable
		if isConst {
			kind = topology.KindConstant
		}
		w.addBinding(assign, name, kind)
		w.respan(int64(len(w.nodes)-1), first, last)
	}
}

// respan gives the node at idx the extent of the tokens first..last.
func (w *zigWalk) respan(idx int64, first, last *tsg.Node) {
	nd := &w.nodes[idx]
	nd.StartLine, nd.EndLine = line(first.StartPoint()), line(last.EndPoint())
	nd.StartByte, nd.StartCol = clampU32(first.StartByte()), clampU32(first.StartPoint().Column)
	nd.EndByte, nd.EndCol = clampU32(last.EndByte()), clampU32(last.EndPoint().Column)
}

// assignedValue is the right-hand side of an assignment_expression: its last
// named child, when the expression has an `=`.
func (w *zigWalk) assignedValue(assign *tsg.Node) *tsg.Node {
	hasEq := false
	var last *tsg.Node
	for _, c := range assign.Children() {
		if c.Type(w.lang) == "=" {
			hasEq = true
		} else if c.IsNamed() {
			last = c
		}
	}
	if !hasEq || last == nil || last == firstNamedChild(assign) {
		return nil
	}
	return last
}

// labelName is the identifier a block_label ends in (`name:`), or "" when the
// label is anything else. The first label of a run can carry the tokens
// before it, as `pub const name:`.
func (w *zigWalk) labelName(label *tsg.Node) string {
	text := strings.TrimSpace(label.Text(w.src))
	if !strings.HasSuffix(text, ":") {
		return ""
	}
	text = strings.TrimSpace(strings.TrimSuffix(text, ":"))
	i := len(text)
	for i > 0 && isIdentByte(text[i-1]) {
		i--
	}
	if i == len(text) || text[i] >= '0' && text[i] <= '9' {
		return ""
	}
	return text[i:]
}

// declLabel reads a block_label that holds a whole declaration head,
// `pub const name:`, and returns its keyword (`const` or `var`) and name; both
// are empty for any other label.
func (w *zigWalk) declLabel(label *tsg.Node) (kw, name string) {
	text := strings.TrimSpace(label.Text(w.src))
	if !strings.HasSuffix(text, ":") {
		return "", ""
	}
	words := strings.Fields(strings.TrimSuffix(text, ":"))
	if len(words) < 2 || words[len(words)-2] != "const" && words[len(words)-2] != "var" {
		return "", ""
	}
	for _, v := range words[:len(words)-2] {
		if !zigVisibility[v] {
			return "", ""
		}
	}
	if name = w.labelName(label); name != words[len(words)-1] {
		return "", ""
	}
	return words[len(words)-2], name
}
