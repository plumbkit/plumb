package treesitter

import (
	"context"
	"strings"

	tsg "github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"

	"github.com/plumbkit/plumb/internal/topology"
)

// BashExtractor extracts shell symbols using the gotreesitter Bash grammar.
//
// Concurrency: stateless after construction and safe for concurrent use; each
// Extract call borrows a parser from the shared per-grammar pool and returns it,
// because gotreesitter parsers are not safe for concurrent reuse.
type BashExtractor struct {
	lang lazyGrammar
}

// NewBash returns a tree-sitter-backed shell (bash) extractor.
func NewBash() *BashExtractor {
	return &BashExtractor{lang: lazyGrammar{load: grammars.BashLanguage}}
}

func (e *BashExtractor) Language() string     { return "bash" }
func (e *BashExtractor) Extensions() []string { return []string{".sh", ".bash"} }

// Extract parses src and returns shell functions, top-level variables/constants
// (`readonly`/`declare -r` → constant), `source`/`.` imports, plus intra-file
// call edges between functions. Call sites are syntactically certain but the
// callee is resolved by name within the file, so call edges are heuristic
// (0.8). Returns (nil, nil, nil) when src cannot be parsed.
func (e *BashExtractor) Extract(ctx context.Context, relPath string, src []byte) ([]topology.Node, []topology.Edge, error) {
	lang := e.lang.get()
	return extractWith(ctx, lang, src, func(root *tsg.Node) ([]topology.Node, []topology.Edge) {
		w := &bashWalk{lang: lang, src: src, path: relPath, funcIdx: callNames{}}
		w.walk(root)
		w.callEdges(root)
		return w.nodes, w.edges
	})
}

type bashWalk struct {
	lang    *tsg.Language
	src     []byte
	path    string
	nodes   []topology.Node
	edges   []topology.Edge
	funcIdx callNames // function name → node index, for call edges
}

// walk scans the program's direct children: shell declarations are top-level by
// convention, so a flat pass avoids treating function-local `local`/`declare`
// bindings as module-level symbols.
func (w *bashWalk) walk(root *tsg.Node) {
	for _, n := range root.Children() {
		switch n.Type(w.lang) {
		case "function_definition":
			w.addFunc(n)
		case "variable_assignment":
			w.addBinding(n, n, topology.KindVariable)
		case "declaration_command":
			w.handleDecl(n)
		case "command":
			w.maybeImport(n)
		}
	}
}

func (w *bashWalk) addFunc(n *tsg.Node) {
	name := w.funcName(n)
	if name == "" {
		return
	}
	idx := int64(len(w.nodes))
	node := topology.Node{
		Kind:      topology.KindFunction,
		Name:      name,
		Qualified: name,
		StartLine: line(n.StartPoint()),
		EndLine:   line(n.EndPoint()),
		Language:  "bash",
		Path:      w.path,
	}
	setSpan(&node, n)
	w.nodes = append(w.nodes, node)
	w.funcIdx.add(name, idx)
}

func (w *bashWalk) funcName(n *tsg.Node) string {
	if id := n.ChildByFieldName("name", w.lang); id != nil {
		return id.Text(w.src)
	}
	if id := childByType(n, "word", w.lang); id != nil {
		return id.Text(w.src)
	}
	return ""
}

// handleDecl classifies a `readonly`/`declare`/`export`/`local` declaration:
// readonly (or `declare -r`) bindings are constants, the rest are variables.
func (w *bashWalk) handleDecl(n *tsg.Node) {
	va := childByType(n, "variable_assignment", w.lang)
	if va == nil {
		return
	}
	kind := topology.KindVariable
	if w.isReadonly(n) {
		kind = topology.KindConstant
	}
	w.addBinding(n, va, kind)
}

func (w *bashWalk) isReadonly(n *tsg.Node) bool {
	t := strings.TrimSpace(n.Text(w.src))
	return strings.HasPrefix(t, "readonly") || strings.HasPrefix(t, "declare -r")
}

// addBinding records a variable/constant. lineNode supplies the range (the
// declaration keyword for `readonly X=…`); nameNode supplies the assignment.
func (w *bashWalk) addBinding(lineNode, nameNode *tsg.Node, kind topology.NodeKind) {
	vn := childByType(nameNode, "variable_name", w.lang)
	if vn == nil {
		return
	}
	name := vn.Text(w.src)
	node := topology.Node{
		Kind:      kind,
		Name:      name,
		Qualified: name,
		StartLine: line(lineNode.StartPoint()),
		EndLine:   line(lineNode.EndPoint()),
		Language:  "bash",
		Path:      w.path,
	}
	setSpan(&node, lineNode)
	w.nodes = append(w.nodes, node)
}

func (w *bashWalk) maybeImport(n *tsg.Node) {
	cn := childByType(n, "command_name", w.lang)
	if cn == nil {
		return
	}
	if name := strings.TrimSpace(cn.Text(w.src)); name != "source" && name != "." {
		return
	}
	target := w.importTarget(n)
	if target == "" {
		return
	}
	node := topology.Node{
		Kind:      topology.KindImport,
		Name:      target,
		StartLine: line(n.StartPoint()),
		EndLine:   line(n.EndPoint()),
		Language:  "bash",
		Path:      w.path,
	}
	setSpan(&node, n)
	w.nodes = append(w.nodes, node)
}

// importTarget returns the first argument of a `source`/`.` command — the
// sourced path — stripping surrounding quotes.
func (w *bashWalk) importTarget(cmd *tsg.Node) string {
	for _, c := range cmd.Children() {
		switch c.Type(w.lang) {
		case "word":
			return c.Text(w.src)
		case "string", "raw_string", "concatenation":
			return strings.Trim(c.Text(w.src), `"'`)
		}
	}
	return ""
}

// callEdges does a second pass emitting EdgeCalls between functions defined in
// the file. The call site is certain but the callee is resolved by name within
// the file, so confidence is 0.8 (heuristic).
func (w *bashWalk) callEdges(root *tsg.Node) {
	l := newCallLinker(w.lang, w.src, w.nodes, w.edges, w.funcIdx, callRules{})
	walkCallSites(root, l.scope(w.funcName, "function_definition"), func(n *tsg.Node, cur int64) {
		if n.Type(w.lang) != "command" {
			return
		}
		if cn := childByType(n, "command_name", w.lang); cn != nil {
			l.linkOn("", "", cur, strings.TrimSpace(cn.Text(w.src)))
		}
	})
	w.edges = append(w.edges, l.edges...)
}
