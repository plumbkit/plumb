package treesitter

import (
	"bytes"
	"context"
	"strings"

	tsg "github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"

	"github.com/plumbkit/plumb/internal/topology"
)

// ZigExtractor extracts Zig symbols using the gotreesitter Zig grammar.
//
// Concurrency: stateless after construction and safe for concurrent use; each
// Extract call borrows a parser from the shared per-grammar pool and returns it,
// because gotreesitter parsers are not safe for concurrent reuse.
type ZigExtractor struct {
	lang lazyGrammar
}

// NewZig returns a tree-sitter-backed Zig extractor.
func NewZig() *ZigExtractor {
	return &ZigExtractor{lang: lazyGrammar{load: grammars.ZigLanguage}}
}

func (e *ZigExtractor) Language() string     { return "zig" }
func (e *ZigExtractor) Extensions() []string { return []string{".zig"} }

// Extract parses src and returns Zig functions, container methods, types
// (struct/enum/union bound to a const), constants, variables, @import imports
// and tests, plus container → method containment edges and intra-file call
// edges. Containment is lexical (the method is inside the container literal) and
// therefore certain (1.0); intra-file call edges are name-resolved heuristics
// (0.8). Returns (nil, nil, nil) when src cannot be parsed.
func (e *ZigExtractor) Extract(ctx context.Context, relPath string, src []byte) ([]topology.Node, []topology.Edge, error) {
	lang := e.lang.get()
	return extractWith(ctx, lang, src, func(root *tsg.Node) ([]topology.Node, []topology.Edge) {
		w := &zigWalk{lang: lang, src: src, path: relPath, funcIdx: map[string]int64{}}
		w.walk(root, -1, false)
		w.callEdges(root)
		return w.nodes, w.edges
	})
}

type zigWalk struct {
	lang       *tsg.Language
	src        []byte
	path       string
	nodes      []topology.Node
	edges      []topology.Edge
	funcIdx    map[string]int64 // function/method name → node index, for call edges
	nameCounts map[string]int   // callable Name → count, for ambiguous-call down-weight (#30)
}

// containerTypes are the value node types that make a `const X = <value>`
// declaration a named type rather than a plain binding.
var zigContainerTypes = map[string]bool{
	"struct_declaration":    true,
	"enum_declaration":      true,
	"union_declaration":     true,
	"opaque_declaration":    true,
	"error_set_declaration": true,
}

func (w *zigWalk) walk(n *tsg.Node, enclosingType int64, inFunc bool) {
	switch n.Type(w.lang) {
	case "variable_declaration":
		// const/var declared inside a function body are locals — not surfaced.
		if !inFunc {
			w.handleVarDecl(n, enclosingType)
		}
	case "function_declaration":
		w.addFunc(n, enclosingType)
		w.walkChildren(n, -1, true)
	case "test_declaration":
		w.addTest(n)
	case "ERROR":
		w.walkError(n, enclosingType, inFunc)
	default:
		w.walkChildren(n, enclosingType, inFunc)
	}
}

func (w *zigWalk) walkChildren(n *tsg.Node, enclosingType int64, inFunc bool) {
	for _, c := range n.Children() {
		w.walk(c, enclosingType, inFunc)
	}
}

// handleVarDecl classifies a `const`/`var` declaration by its value: a struct/
// enum/union literal becomes a type (whose nested functions are methods), an
// @import becomes an import, anything else a constant or variable.
func (w *zigWalk) handleVarDecl(n *tsg.Node, enclosingType int64) {
	name := w.declName(n)
	if name == "" {
		w.walkChildren(n, enclosingType, false)
		return
	}
	value := w.declValue(n)
	if value != nil {
		switch {
		case zigContainerTypes[value.Type(w.lang)]:
			idx := w.addType(n, name)
			w.addContainerFields(value, idx, value.Type(w.lang) == "enum_declaration")
			w.walkChildren(value, idx, false)
			return
		case value.Type(w.lang) == "builtin_function" && w.isImport(value):
			w.addImport(value, n)
			return
		}
	}
	kind := topology.KindVariable
	if w.isConst(n) {
		kind = topology.KindConstant
	}
	w.addBinding(n, name, kind)
}

// declName returns the declared identifier — the first identifier child, which
// in Zig's grammar precedes any type annotation and the value.
func (w *zigWalk) declName(n *tsg.Node) string {
	if id := childByType(n, "identifier", w.lang); id != nil {
		return id.Text(w.src)
	}
	return ""
}

// declValue returns the initialiser — the last named child of the declaration.
func (w *zigWalk) declValue(n *tsg.Node) *tsg.Node {
	var last *tsg.Node
	for _, c := range n.Children() {
		if c.IsNamed() {
			last = c
		}
	}
	return last
}

func (w *zigWalk) isConst(n *tsg.Node) bool {
	t := strings.TrimSpace(n.Text(w.src))
	for _, p := range []string{"pub ", "export ", "extern ", "threadlocal ", "comptime "} {
		t = strings.TrimPrefix(t, p)
	}
	return strings.HasPrefix(t, "const")
}

func (w *zigWalk) isImport(bf *tsg.Node) bool {
	if id := childByType(bf, "builtin_identifier", w.lang); id != nil {
		return id.Text(w.src) == "@import"
	}
	return false
}

func (w *zigWalk) addType(n *tsg.Node, name string) int64 {
	idx := int64(len(w.nodes))
	node := topology.Node{
		Kind:      topology.KindType,
		Name:      name,
		Qualified: name,
		StartLine: line(n.StartPoint()),
		EndLine:   line(n.EndPoint()),
		Language:  "zig",
		Path:      w.path,
	}
	setSpan(&node, n)
	node.DocStartByte, node.DocEndByte = zigDocSpan(n, w.lang, w.src)
	w.nodes = append(w.nodes, node)
	return idx
}

// zigIsComment reports whether a Zig grammar node type is a comment. The
// grammar emits ONE type, "comment", for every form — `//`, `///` and `//!`
// alike — so a doc comment is not distinguishable here by node type. It was
// previously matched as "line_comment"/"doc_comment", neither of which this
// grammar emits, which made the predicate always false and left every Zig
// symbol with no doc span at all.
func zigIsComment(typ string) bool { return typ == "comment" }

// zigDocSpan returns the doc-comment span of a Zig declaration, dropping any
// leading `//!` lines, and is the seam the walk uses instead of docSpanBefore.
//
// `//!` is Zig's CONTAINER doc comment: it documents the file or struct it
// opens, never the declaration that happens to follow it. Because the grammar
// gives it the same "comment" node type as `///` (see zigIsComment), the run
// scan cannot tell them apart, so a module header written flush against the
// first declaration became that declaration's doc span. The span is an
// edit-range start, so move_symbol — include_doc_comment defaults true — would
// have carried the file's own header out of the file along with the symbol.
//
// Zig only permits `//!` at the start of a container, so it can only ever lead
// a run and trimming from the front is sufficient: a pure `//!` run collapses to
// the no-doc sentinel, and `//! header` above `/// doc` keeps just the `///`.
func zigDocSpan(decl *tsg.Node, lang *tsg.Language, src []byte) (start, end int) {
	start, end = docSpanBefore(decl, lang, src, zigIsComment)
	return trimContainerDoc(src, start, end)
}

// trimContainerDoc drops the leading `//!` lines of the comment run
// src[start:end] (see zigDocSpan), and returns the no-doc sentinel when nothing
// is left.
func trimContainerDoc(src []byte, start, end int) (int, int) {
	for start < end && bytes.HasPrefix(bytes.TrimLeft(src[start:end], " \t"), []byte("//!")) {
		nl := bytes.IndexByte(src[start:end], '\n')
		if nl < 0 {
			return 0, 0
		}
		start += nl + 1
		for start < end && (src[start] == ' ' || src[start] == '\t') {
			start++
		}
	}
	if start >= end {
		return 0, 0
	}
	return start, end
}

// addContainerFields records the members of a container literal: struct/union
// fields become variables, enum members become constants — each contained in
// the type (1.0/extractor). Methods (function_declaration) are added separately
// by the generic walk, so this only handles container_field nodes.
func (w *zigWalk) addContainerFields(container *tsg.Node, typeIdx int64, isEnum bool) {
	if typeIdx < 0 {
		return
	}
	kind := topology.KindVariable
	if isEnum {
		kind = topology.KindConstant
	}
	for _, c := range container.Children() {
		if c.Type(w.lang) != "container_field" {
			continue
		}
		id := childByType(c, "identifier", w.lang)
		if id == nil {
			continue
		}
		w.addMember(c, kind, id.Text(w.src), typeIdx)
	}
}

// addMember appends a member node and a certain (1.0/extractor) containment
// edge to its enclosing type.
func (w *zigWalk) addMember(n *tsg.Node, kind topology.NodeKind, name string, typeIdx int64) {
	idx := int64(len(w.nodes))
	node := topology.Node{
		Kind:      kind,
		Name:      name,
		Qualified: name,
		StartLine: line(n.StartPoint()),
		EndLine:   line(n.EndPoint()),
		Language:  "zig",
		Path:      w.path,
	}
	setSpan(&node, n)
	w.nodes = append(w.nodes, node)
	w.edges = append(w.edges, topology.Edge{
		FromID:     typeIdx,
		ToID:       idx,
		Kind:       topology.EdgeContains,
		Confidence: 1.0,
		Source:     "extractor",
	})
}

func (w *zigWalk) addFunc(n *tsg.Node, enclosingType int64) {
	name := ""
	if id := n.ChildByFieldName("name", w.lang); id != nil {
		name = id.Text(w.src)
	}
	if name == "" {
		return
	}
	kind := topology.KindFunction
	if enclosingType >= 0 {
		kind = topology.KindMethod
	}
	idx := int64(len(w.nodes))
	node := topology.Node{
		Kind:      kind,
		Name:      name,
		Qualified: name,
		StartLine: line(n.StartPoint()),
		EndLine:   line(n.EndPoint()),
		Language:  "zig",
		Path:      w.path,
	}
	setSpan(&node, n)
	node.DocStartByte, node.DocEndByte = zigDocSpan(n, w.lang, w.src)
	w.nodes = append(w.nodes, node)
	w.funcIdx[name] = idx
	if enclosingType >= 0 {
		w.edges = append(w.edges, topology.Edge{
			FromID:     enclosingType,
			ToID:       idx,
			Kind:       topology.EdgeContains,
			Confidence: 1.0,
			Source:     "extractor",
		})
	}
}

func (w *zigWalk) addBinding(n *tsg.Node, name string, kind topology.NodeKind) {
	node := topology.Node{
		Kind:      kind,
		Name:      name,
		Qualified: name,
		StartLine: line(n.StartPoint()),
		EndLine:   line(n.EndPoint()),
		Language:  "zig",
		Path:      w.path,
	}
	setSpan(&node, n)
	w.nodes = append(w.nodes, node)
}

func (w *zigWalk) addImport(bf *tsg.Node, decl *tsg.Node) {
	name := w.importTarget(bf)
	if name == "" {
		return
	}
	node := topology.Node{
		Kind:      topology.KindImport,
		Name:      name,
		StartLine: line(decl.StartPoint()),
		EndLine:   line(decl.EndPoint()),
		Language:  "zig",
		Path:      w.path,
	}
	setSpan(&node, decl)
	w.nodes = append(w.nodes, node)
}

func (w *zigWalk) importTarget(bf *tsg.Node) string {
	args := childByType(bf, "arguments", w.lang)
	if args == nil {
		return ""
	}
	str := childByType(args, "string", w.lang)
	if str == nil {
		return ""
	}
	return strings.Trim(str.Text(w.src), `"`)
}

func (w *zigWalk) addTest(n *tsg.Node) {
	name := "test"
	if str := childByType(n, "string", w.lang); str != nil {
		name = strings.Trim(str.Text(w.src), `"`)
	}
	node := topology.Node{
		Kind:      topology.KindTest,
		Name:      name,
		Qualified: name,
		StartLine: line(n.StartPoint()),
		EndLine:   line(n.EndPoint()),
		Language:  "zig",
		Path:      w.path,
	}
	setSpan(&node, n)
	w.nodes = append(w.nodes, node)
}

// callEdges does a second pass emitting EdgeCalls between functions defined in
// the file. The call site is syntactically certain but the callee is resolved
// by name within the file, so confidence is 0.8 (heuristic).
func (w *zigWalk) callEdges(root *tsg.Node) {
	seen := map[[2]int64]bool{}
	w.nameCounts = callableNameCounts(w.nodes)
	declName := func(n *tsg.Node) string {
		if id := n.ChildByFieldName("name", w.lang); id != nil {
			return id.Text(w.src)
		}
		return ""
	}
	walkCallSites(root,
		scopeByType(w.lang, w.funcIdx, declName, "function_declaration"),
		func(n *tsg.Node, curFunc int64) {
			if n.Type(w.lang) == "call_expression" {
				w.maybeCallEdge(n, curFunc, seen)
			}
		})
}

func (w *zigWalk) maybeCallEdge(call *tsg.Node, curFunc int64, seen map[[2]int64]bool) {
	if curFunc < 0 {
		return
	}
	callee := firstNamedChild(call)
	if callee == nil {
		return
	}
	to, ok := w.funcIdx[w.calleeName(callee)]
	if !ok || to == curFunc {
		return
	}
	key := [2]int64{curFunc, to}
	if seen[key] {
		return
	}
	seen[key] = true
	w.edges = append(w.edges, heuristicCallEdge(curFunc, to, w.nodes, w.nameCounts))
}

func (w *zigWalk) calleeName(callee *tsg.Node) string {
	switch callee.Type(w.lang) {
	case "identifier":
		return callee.Text(w.src)
	case "field_expression":
		return w.lastIdentifier(callee)
	}
	return ""
}

func (w *zigWalk) lastIdentifier(n *tsg.Node) string {
	var last string
	for _, c := range n.Children() {
		if t := c.Type(w.lang); t == "identifier" || t == "field_identifier" {
			last = c.Text(w.src)
		}
	}
	return last
}
