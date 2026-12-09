package treesitter

import (
	"strings"

	tsg "github.com/odvcencio/gotreesitter"

	"github.com/plumbkit/plumb/internal/topology"
)

// addObjCTypedef names the typedef shapes C's handler gets wrong, delegating the
// rest to it. `typedef void (^Block)(…)` buries its name two declarators deep,
// past C's scan for a DIRECT type_identifier, so a block typedef — how every async
// Objective-C API spells its callback — is dropped or mis-named after its return
// type. `typedef NS_ENUM(NSInteger, Name) { … }` is a macro the grammar cannot see
// through: its only direct type_identifier is the MACRO name, so cWalk.addTypedef
// would emit a symbol called NS_ENUM; the real one is the last identifier in the
// parenthesised arguments.
//
// The macro arrives in two shapes. gotreesitter 0.59 parses it as a
// macro_type_specifier, ahead of an enum body it cannot place — as a child of the
// type_definition here, or of an ERROR (see addMacroTypedef). Earlier releases
// read it as a parenthesized_declarator beside a type_identifier; that shape is
// kept because it is what the grammar's own typedef rule produces for a macro it
// does recognise, and the name rule is the same either way.
func (w *objcWalk) addObjCTypedef(n *tsg.Node) {
	var name string
	head := childByType(n, "type_identifier", w.lang)
	args := childByType(n, "parenthesized_declarator", w.lang)
	if block := w.findBlockDeclarator(n); block != nil {
		if id := childByType(block, "type_identifier", w.lang); id != nil {
			name = id.Text(w.src)
		}
	} else if macro := childByType(n, "macro_type_specifier", w.lang); macro != nil {
		name = w.macroTypeName(macro)
	} else if head != nil && args != nil && strings.HasPrefix(head.Text(w.src), "NS_") {
		for _, c := range args.Children() {
			if c.Type(w.lang) == "type_identifier" {
				name = c.Text(w.src) // the LAST one names the enum
			}
		}
	}
	if name == "" {
		w.addTypedef(n)
		return
	}
	w.addNamed(n, n, topology.KindType, name, name, normaliseSpace(n.Text(w.src)))
}

// addMacroTypedef emits the type an `NS_ENUM(NSInteger, Name)`-style macro
// declares when the grammar could not close the typedef around it.
//
// An enum body defeats the grammar's recovery: it reads `{` as a block, and the
// macro is left as a bare macro_type_specifier under an ERROR, behind its
// `typedef` keyword, with no type_definition around it. Everything it names is
// still a typed node — the name is an identifier in the macro's argument list —
// so nothing is read out of ERROR text. The span runs from `typedef` through the
// macro's closing parenthesis, which is where the old type_definition ended too:
// the body is not contiguous with it in this shape, so the span cannot cover it.
func (w *objcWalk) addMacroTypedef(macro *tsg.Node) {
	name := w.macroTypeName(macro)
	if name == "" {
		return
	}
	start := macro
	if sibs := siblingsOf(macro); sibs != nil {
		if i := nodeIndexIn(sibs, macro); i > 0 && sibs[i-1].Type(w.lang) == "typedef" {
			start = sibs[i-1]
		}
	}
	// A comment above the typedef is a sibling of the ERROR that wraps the keyword,
	// not of the keyword itself, so the doc scan starts from the ERROR when it
	// begins at the same byte.
	doc := start
	if p := start.Parent(); p != nil && p.IsError() && p.StartByte() == start.StartByte() {
		doc = p
	}
	idx := w.addNamed(macro, doc, topology.KindType, name, name,
		normaliseSpace(string(w.src[start.StartByte():macro.EndByte()])))
	if start != macro {
		// addNamed stamps the span of the one node it is given; the declaration
		// begins at the keyword.
		w.nodes[idx].StartByte, w.nodes[idx].StartCol = clampU32(start.StartByte()), clampU32(start.StartPoint().Column)
		w.nodes[idx].StartLine = line(start.StartPoint())
	}
}

// macroTypeName returns the type a macro_type_specifier such as
// `NS_ENUM(NSInteger, MTLState)` declares: the last identifier in its arguments.
// It answers "" unless the head is an NS_ macro with at least two arguments, so a
// single-argument or unrelated macro is left unnamed rather than misnamed after
// its first argument.
//
// The identifiers are gathered from the whole subtree because the grammar spreads
// them: the first argument is a type_descriptor, while the name often sits in an
// ERROR the macro could not place.
func (w *objcWalk) macroTypeName(macro *tsg.Node) string {
	var idents []string
	var gather func(n *tsg.Node)
	gather = func(n *tsg.Node) {
		for _, c := range n.Children() {
			switch c.Type(w.lang) {
			case "identifier", "type_identifier":
				idents = append(idents, c.Text(w.src))
			default:
				gather(c)
			}
		}
	}
	gather(macro)
	// idents[0] is the macro's own name; the arguments follow.
	if len(idents) < 3 || !strings.HasPrefix(idents[0], "NS_") {
		return ""
	}
	return idents[len(idents)-1]
}

// findBlockDeclarator returns the block_pointer_declarator holding a block typedef's
// name, or nil. It recurses: the declarator sits under one wrapper per type piece.
func (w *objcWalk) findBlockDeclarator(n *tsg.Node) *tsg.Node {
	for _, c := range n.Children() {
		if c.Type(w.lang) == "block_pointer_declarator" {
			return c
		}
		if d := w.findBlockDeclarator(c); d != nil {
			return d
		}
	}
	return nil
}

// isFunctionBody reports whether a compound_statement reached through recovery is
// the body of a function the grammar could not assemble into a function_definition.
// Its declarations are locals, which stay suppressed inside a parsed function and
// must not surface as file-scope variables just because a stray token upstream
// left the body loose: `(` ahead of `int f(void) { int local = 1; … }` made
// `variable:local` a symbol under 0.59.
//
// What marks the block is the declarator left in front of it, in the three shapes
// the grammar reads one as: a macro_type_specifier whose head is not an NS_ macro
// (`f(void)`); a type_descriptor holding an abstract_function_declarator (`g(int x)`
// after `static int`); and a binary_expression ending in a call (`NSString *f(void)`
// read as a multiplication, which is how every pointer-returning function comes
// back). An `NS_ENUM(…)` ahead of a block is the opposite case, the enum body that
// swallowed the rest of the file, and is descended. Anything unrecognised is left
// to be descended: losing the classes behind an enum body costs far more than a
// stray local.
//
// A loose `{` that no compound_statement wraps (`int f( { int a = ; … }`) is out of
// reach: its declarations arrive as plain children of an ERROR, which by shape are
// the file-scope declarations behind an NS_ENUM body that must be kept.
func (w *objcWalk) isFunctionBody(block *tsg.Node) bool {
	sibs := siblingsOf(block)
	i := nodeIndexIn(sibs, block) - 1
	for i >= 0 && sibs[i].Type(w.lang) == "comment" {
		i--
	}
	if i < 0 {
		return false
	}
	prev := sibs[i]
	// The declarator is often the last thing inside an ERROR that ends where the
	// block begins, rather than a sibling of the block.
	if prev.IsError() {
		kids := prev.Children()
		if len(kids) == 0 {
			return false
		}
		prev = kids[len(kids)-1]
	}
	switch prev.Type(w.lang) {
	case "binary_expression":
		kids := prev.Children()
		return len(kids) > 0 && kids[len(kids)-1].Type(w.lang) == "call_expression"
	case "type_descriptor":
		return childByType(prev, "abstract_function_declarator", w.lang) != nil
	case "macro_type_specifier":
		head := childByType(prev, "identifier", w.lang)
		return head != nil && !strings.HasPrefix(head.Text(w.src), "NS_")
	}
	return false
}
