package treesitter

import (
	"context"
	"strings"
	"testing"

	tsg "github.com/odvcencio/gotreesitter"

	"github.com/plumbkit/plumb/internal/topology"
)

// A stray `(` makes the grammar read what follows as one ERROR whose
// declarations are loose tokens. `second` and `sixth` arrive as a block_label
// and an assignment_expression, `third` as `pub`, `const` and an
// assignment_expression, `counter` as `var`, a block_label and an
// assignment_expression, `Fourth` as an assignment_expression over a struct.
const zigFlatErrorSrc = `const std = @import("std");

pub const Config = struct {
    name: []const u8,
};

pub const first: Config = .{
    .name = "first",
};

(

pub const second: Config = .{
    .name = "second",
};

pub const third = 16;

var counter: u32 = 0;

pub const Fourth = struct {
    value: u8,
};

pub const sixth: Config = .{
    .name = "sixth",
};
`

// zigTreeShape reports, for a source, whether any ERROR holds a child of each
// node type: the fixture checks below use it to fail loudly when the grammar
// stops producing the shape the recovery exists for.
func zigTreeShape(t *testing.T, src string) map[string]bool {
	t.Helper()
	lang := NewZig().lang.get()
	shape := map[string]bool{}
	_, _, err := extractWith(context.Background(), lang, []byte(src), func(root *tsg.Node) ([]topology.Node, []topology.Edge) {
		var rec func(n *tsg.Node, underError bool)
		rec = func(n *tsg.Node, underError bool) {
			if underError {
				shape[n.Type(lang)] = true
			}
			for _, c := range n.Children() {
				rec(c, underError || n.Type(lang) == "ERROR")
			}
		}
		rec(root, false)
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return shape
}

func zigExtractSrc(t *testing.T, src string) ([]topology.Node, []topology.Edge) {
	t.Helper()
	nodes, edges, err := NewZig().Extract(context.Background(), "src/x.zig", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	return nodes, edges
}

func zigNode(t *testing.T, nodes []topology.Node, kind topology.NodeKind, name string) topology.Node {
	t.Helper()
	for _, n := range nodes {
		if n.Kind == kind && n.Name == name {
			return n
		}
	}
	t.Fatalf("no %s %s in %s", kind, name, objcSummary(nodes))
	return topology.Node{}
}

func TestZig_RecoversDeclarationsAfterASyntaxError(t *testing.T) {
	shape := zigTreeShape(t, zigFlatErrorSrc)
	if !shape["block_label"] || !shape["assignment_expression"] || shape["variable_declaration"] {
		t.Fatalf("fixture no longer reads as loose tokens under an ERROR (%v): find a new one", shape)
	}
	nodes, edges := zigExtractSrc(t, zigFlatErrorSrc)
	seen := map[string]int{}
	for _, n := range nodes {
		seen[string(n.Kind)+"|"+n.Name]++
	}
	for k, c := range seen {
		if c != 1 {
			t.Errorf("%s recorded %d times", k, c)
		}
	}
	for _, want := range []struct {
		kind topology.NodeKind
		name string
	}{
		{topology.KindImport, "std"},
		{topology.KindType, "Config"},
		{topology.KindConstant, "first"},
		{topology.KindConstant, "second"},
		{topology.KindConstant, "third"},
		{topology.KindVariable, "counter"},
		{topology.KindType, "Fourth"},
		{topology.KindVariable, "value"},
		{topology.KindConstant, "sixth"},
	} {
		zigNode(t, nodes, want.kind, want.name)
	}
	fourth, value := -1, -1
	for i, n := range nodes {
		switch {
		case n.Kind == topology.KindType && n.Name == "Fourth":
			fourth = i
		case n.Kind == topology.KindVariable && n.Name == "value":
			value = i
		}
	}
	found := false
	for _, e := range edges {
		found = found || e.Kind == topology.EdgeContains && int(e.FromID) == fourth && int(e.ToID) == value
	}
	if !found {
		t.Errorf("Fourth does not contain its field: %+v", edges)
	}
}

// A recovered declaration runs from its first token to its `;`, so an edit
// that takes the node's byte span takes the whole declaration.
func TestZig_RecoveredDeclarationSpan(t *testing.T) {
	nodes, _ := zigExtractSrc(t, zigFlatErrorSrc)
	for _, tc := range []struct {
		kind       topology.NodeKind
		name, want string
	}{
		{topology.KindConstant, "second", "pub const second: Config = .{\n    .name = \"second\",\n};"},
		{topology.KindConstant, "third", "pub const third = 16;"},
		{topology.KindVariable, "counter", "var counter: u32 = 0;"},
		{topology.KindType, "Fourth", "pub const Fourth = struct {\n    value: u8,\n};"},
	} {
		n := zigNode(t, nodes, tc.kind, tc.name)
		if got := zigFlatErrorSrc[n.StartByte:n.EndByte]; got != tc.want {
			t.Errorf("%s: span %q, want %q", tc.name, got, tc.want)
		}
		if n.StartLine != 1+strings.Count(zigFlatErrorSrc[:n.StartByte], "\n") || n.StartCol != 0 {
			t.Errorf("%s: line %d col %d do not match the span", tc.name, n.StartLine, n.StartCol)
		}
		if n.EndLine != 1+strings.Count(zigFlatErrorSrc[:n.EndByte], "\n") {
			t.Errorf("%s: end line %d does not match the span", tc.name, n.EndLine)
		}
		if wantCol := n.EndByte - strings.LastIndex(zigFlatErrorSrc[:n.EndByte], "\n") - 1; n.EndCol != wantCol {
			t.Errorf("%s: end column %d, want %d", tc.name, n.EndCol, wantCol)
		}
	}
}

// The first declaration after the error can arrive as a single label that
// holds its whole head, `var alpha:` or `export const beta:`.
func TestZig_RecoversADeclarationWhoseHeadIsOneLabel(t *testing.T) {
	src := "const std = @import(\"std\");\n\n(\n\nvar alpha: u32 = 1;\n\nexport const beta: u32 = 2;\n\npub const gamma = 3;\n"
	nodes, _ := zigExtractSrc(t, src)
	zigNode(t, nodes, topology.KindVariable, "alpha")
	zigNode(t, nodes, topology.KindConstant, "beta")
	zigNode(t, nodes, topology.KindConstant, "gamma")
	n := zigNode(t, nodes, topology.KindVariable, "alpha")
	if got := src[n.StartByte:n.EndByte]; got != "var alpha: u32 = 1;" {
		t.Errorf("span %q", got)
	}
}

// Only a declaration that starts in column 0 is a file-scope one; an indented
// one among the loose tokens is a local or a container member, and which is
// not known, so it is left out.
func TestZig_RecoveryLeavesIndentedDeclarations(t *testing.T) {
	src := "const std = @import(\"std\");\n\n(\n\npub const alpha: u32 = 1;\n\n    const indented = 3;\n\npub const omega = 4;\n"
	if shape := zigTreeShape(t, src); !shape["const"] || !shape["assignment_expression"] {
		t.Fatalf("fixture no longer reads as loose tokens under an ERROR (%v): find a new one", shape)
	}
	nodes, _ := zigExtractSrc(t, src)
	zigNode(t, nodes, topology.KindConstant, "alpha")
	zigNode(t, nodes, topology.KindConstant, "omega")
	for _, n := range nodes {
		if n.Name == "indented" {
			t.Errorf("an indented declaration was recovered: %s", objcSummary(nodes))
		}
	}
}

// What a function body holds stays its own. The recovery takes nothing from a
// body, whether the grammar kept it as a function or as loose tokens.
func TestZig_RecoveryLeavesLocals(t *testing.T) {
	src := `pub const Config = struct {
    name: []const u8,
};

(

pub fn run(cfg: Config) void {
    const local = 1;
    var scratch: u32 = 2;
    _ = local;
    _ = scratch;
    _ = cfg;
}

pub const Limits = struct {
    pub const max_items = 8;
    min_items: u8,
};

pub const after: Config = .{
    .name = "after",
};
`
	nodes, _ := zigExtractSrc(t, src)
	zigNode(t, nodes, topology.KindConstant, "after")
	for _, n := range nodes {
		if n.Name == "local" || n.Name == "scratch" {
			t.Errorf("a local was recovered as %s %s", n.Kind, n.Name)
		}
	}
}

// A stray `(` inside a function can leave its locals as loose tokens in the
// body, here at column 0 where only the function says they are locals.
func TestZig_RecoveryLeavesLocalsLeftAsLooseTokens(t *testing.T) {
	src := "pub fn run() void {\n    (\nconst local: u8 = 1;\nvar two: u8 = 2;\n    _ = local;\n}\n\npub const after = 3;\n"
	if shape := zigTreeShape(t, src); !shape["block_label"] {
		t.Fatalf("fixture no longer leaves the locals as loose tokens (%v): find a new one", shape)
	}
	nodes, _ := zigExtractSrc(t, src)
	zigNode(t, nodes, topology.KindFunction, "run")
	zigNode(t, nodes, topology.KindConstant, "after")
	for _, n := range nodes {
		if n.Name == "local" || n.Name == "two" {
			t.Errorf("a local was recovered as %s %s", n.Kind, n.Name)
		}
	}
}

// The tokens that make a function's locals are not recovered whatever they
// look like: a body's declarations are locals, as in the typed walk. The same
// tree walked as file scope is the control, which recovers them.
func TestZig_RecoveryLeavesLooseTokensInsideAFunctionBody(t *testing.T) {
	lang := NewZig().lang.get()
	for _, tc := range []struct {
		inFunc bool
		want   int
	}{{false, 6}, {true, 0}} {
		_, _, err := extractWith(context.Background(), lang, []byte(zigFlatErrorSrc), func(root *tsg.Node) ([]topology.Node, []topology.Edge) {
			w := &zigWalk{lang: lang, src: []byte(zigFlatErrorSrc), path: "src/x.zig", funcIdx: map[string]int64{}}
			w.walk(root, -1, tc.inFunc)
			recovered := 0
			for _, n := range w.nodes {
				if n.Name == "second" || n.Name == "third" || n.Name == "counter" || n.Name == "Fourth" || n.Name == "sixth" || n.Name == "value" {
					recovered++
				}
			}
			if recovered != tc.want {
				t.Errorf("inFunc=%v: %d of the loose declarations recorded, want %d (%s)", tc.inFunc, recovered, tc.want, objcSummary(w.nodes))
			}
			return nil, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// threadlocal belongs to the declaration it precedes.
func TestZig_RecoveredDeclarationStartsAtItsThreadlocal(t *testing.T) {
	src := zigFlatErrorSrc + "\nthreadlocal var tl: u32 = 0;\n\npub const z = 1;\n"
	nodes, _ := zigExtractSrc(t, src)
	n := zigNode(t, nodes, topology.KindVariable, "tl")
	if got := src[n.StartByte:n.EndByte]; got != "threadlocal var tl: u32 = 0;" {
		t.Errorf("span %q", got)
	}
}

// A head split over two lines is one label; the declaration starts on the
// first of them.
func TestZig_RecoversADeclarationWhoseHeadSpansLines(t *testing.T) {
	src := "const std = @import(\"std\");\n\n(\n\npub const\nlate: u8 = 1;\n\nconst z = 2;\n"
	nodes, _ := zigExtractSrc(t, src)
	n := zigNode(t, nodes, topology.KindConstant, "late")
	if got := src[n.StartByte:n.EndByte]; got != "pub const\nlate: u8 = 1;" {
		t.Errorf("span %q", got)
	}
	if n.StartLine != 5 || n.EndLine != 6 {
		t.Errorf("lines %d-%d, want 5-6", n.StartLine, n.EndLine)
	}
}

// A declaration the recovery cannot read whole is left alone, and the
// declarations before it keep their extent.
func TestZig_RecoveryLeavesWhatItCannotRead(t *testing.T) {
	const sixth = "pub const sixth: Config = .{\n    .name = \"sixth\",\n};"
	for _, tc := range []struct {
		name, src string
		absent    []string
		present   []string
	}{
		{"the file ends before its semicolon", zigFlatErrorSrc + "\npub const tail = 5", []string{"tail"}, nil},
		{"a quoted name with no label is the grammar's identifier", zigFlatErrorSrc + "\nconst @\"my var\" = 2;\n\nconst z = 1;\n", []string{"my var"}, []string{"@\"my var\"", "z"}},
		{"a number for a name", zigFlatErrorSrc + "\nconst 7 = 5;\n\nconst z = 1;\n", []string{"7", ""}, []string{"z"}},
		{"the value is the last token", zigFlatErrorSrc + "\nconst tail = x y", []string{"tail"}, nil},
		{"a comma ends it", zigFlatErrorSrc + "\npub const t = 5,\n\npub const u = 6;\n", []string{"t"}, []string{"u"}},
		{"an import with no string target", zigFlatErrorSrc + "\npub const root = @import(foo);\n\npub const next = 2;\n", []string{"root"}, []string{"next"}},
		{"a quoted name", "const std = @import(\"std\");\n\n(\n\nconst @\"my var\": u8 = 2;\n\nconst z = 1;\n", []string{"@\"my var\"", "my var"}, []string{"z"}},
		{"a compound assignment", zigFlatErrorSrc + "\npub const bad += 1;\n\npub const z = 2;\n", []string{"bad"}, []string{"z"}},
		{"a quoted name in the run", zigFlatErrorSrc + "\npub const @\"my var\": u8 = 2;\n\npub const z = 1;\n", []string{"@\"my var\"", "my var"}, []string{"z"}},
		{"loose field labels", "const std = @import(\"std\");\n\n(\n\nfield: u8,\nother: u8,\n\nconst z = 2;\n", []string{"field", "other"}, []string{"z"}},
		{"a word before the head", "const std = @import(\"std\");\n\n(\n\nfoo const late: u8 = 1;\n\nconst z = 2;\n", []string{"late"}, []string{"z"}},
		{"a label that is a number", "const std = @import(\"std\");\n\n(\n\nconst 7: u8 = 2;\n\nconst z = 1;\n", []string{"7"}, []string{"z"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if shape := zigTreeShape(t, tc.src); !shape["assignment_expression"] {
				t.Fatalf("fixture no longer reads as loose tokens under an ERROR (%v): find a new one", shape)
			}
			nodes, _ := zigExtractSrc(t, tc.src)
			for _, name := range tc.absent {
				for _, n := range nodes {
					if n.Name == name {
						t.Errorf("%s was recovered as %s", name, n.Kind)
					}
				}
			}
			for _, name := range tc.present {
				zigNode(t, nodes, topology.KindConstant, name)
			}
			if strings.HasPrefix(tc.src, zigFlatErrorSrc) {
				n := zigNode(t, nodes, topology.KindConstant, "sixth")
				if got := tc.src[n.StartByte:n.EndByte]; got != sixth {
					t.Errorf("sixth span %q, want %q", got, sixth)
				}
			}
		})
	}
}

// A builtin other than @import is an ordinary value: the declaration is a
// constant with its own span and the one before it is untouched.
func TestZig_RecoversABuiltinValueAsAConstant(t *testing.T) {
	src := zigFlatErrorSrc + "\npub const cast = @as(u8, 3);\n"
	nodes, _ := zigExtractSrc(t, src)
	n := zigNode(t, nodes, topology.KindConstant, "cast")
	if got := src[n.StartByte:n.EndByte]; got != "pub const cast = @as(u8, 3);" {
		t.Errorf("span %q", got)
	}
	for _, m := range nodes {
		if m.Kind == topology.KindImport && m.Name != "std" {
			t.Errorf("recorded as an import: %s", m.Name)
		}
	}
	zigNode(t, nodes, topology.KindConstant, "sixth")
}

// An @import among the loose tokens is an import, as in the typed walk, and
// not a constant named after the binding.
func TestZig_RecoversAnImportAfterASyntaxError(t *testing.T) {
	src := zigFlatErrorSrc + "\npub const util = @import(\"util.zig\");\n"
	if shape := zigTreeShape(t, src); !shape["assignment_expression"] || !shape["pub"] {
		t.Fatalf("fixture no longer reads as loose tokens under an ERROR (%v): find a new one", shape)
	}
	nodes, _ := zigExtractSrc(t, src)
	imp := zigNode(t, nodes, topology.KindImport, "util.zig")
	if got := src[imp.StartByte:imp.EndByte]; got != "pub const util = @import(\"util.zig\");" {
		t.Errorf("import span %q", got)
	}
	for _, n := range nodes {
		if n.Name == "util" {
			t.Errorf("the import is also recorded as %s util", n.Kind)
		}
	}
}

// A recovered type is documented by the comments above it, as a typed one is:
// without the span a move would leave the doc comment behind. The fixture is
// the one above with documented types after the stray `(`.
const zigDocErrorSrc = zigFlatErrorSrc + `
/// Seventh doc.
/// Seventh more.
pub const Seventh = struct {
    value: u8,
};

//! Container header, not a doc.
pub const Eighth = struct {
    value: u8,
};

//! Container header.
/// Ninth doc.
export const Ninth = struct {
    value: u8,
};

/// Detached from Tenth.

pub const Tenth = struct {
    value: u8,
};

pub const Eleventh = struct {
    value: u8,
}
;
pub const Twelfth = struct {
    value: u8,
};

/// Detached above.

/// Attached to Thirteenth.
pub const Thirteenth = struct {
    value: u8,
};

/// Documents a constant, which a typed constant's comment does not reach either.
pub const fourteenth = 14;
`

func TestZig_RecoveredTypeCarriesItsDocComment(t *testing.T) {
	shape := zigTreeShape(t, zigDocErrorSrc)
	if !shape["comment"] || !shape["assignment_expression"] || shape["variable_declaration"] {
		t.Fatalf("fixture no longer reads as loose tokens and comments under an ERROR (%v): find a new one", shape)
	}
	nodes, _ := zigExtractSrc(t, zigDocErrorSrc)
	src := []byte(zigDocErrorSrc)
	assertDocSpans(t, src, nodes, map[string]string{
		"Seventh":    "/// Seventh doc.\n/// Seventh more.",
		"Ninth":      "/// Ninth doc.",
		"Thirteenth": "/// Attached to Thirteenth.",
	})
	// Neither a container comment, a comment a blank line away, a token above
	// that is not a comment, nor a constant is given a doc span.
	for _, name := range []string{"Fourth", "Eighth", "Tenth", "Twelfth", "fourteenth"} {
		assertNoDocSpan(t, src, nodes, name)
	}
}

// The first token of a run has no token above it, and a token that is not in
// the run has no place in it: neither has a doc span.
func TestZig_RecoveredDocSpanNeedsATokenAbove(t *testing.T) {
	lang := NewZig().lang.get()
	src := []byte(zigDocErrorSrc)
	ran := false
	_, _, err := extractWith(context.Background(), lang, src, func(root *tsg.Node) ([]topology.Node, []topology.Edge) {
		w := &zigWalk{lang: lang, src: src, path: "src/x.zig", funcIdx: map[string]int64{}}
		for _, c := range root.Children() {
			if c.Type(lang) != "ERROR" {
				continue
			}
			kids := w.flattenError(c, nil)
			for _, first := range []*tsg.Node{kids[0], root} {
				if s, e := w.recoveredDocSpan(kids, first); s != 0 || e != 0 {
					t.Errorf("doc span of %s = [%d,%d), want none", first.Type(lang), s, e)
				}
			}
			ran = true
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !ran {
		t.Fatal("fixture has no ERROR under the root: find a new one")
	}
}

// Only an assignment_expression is the head's value: a typed declaration has an
// `=` and two named children as well, and is not read as one. The tokens are put
// together by hand, as the grammar does not produce this shape in a file; the
// recovery of the same head over an assignment_expression is the control, in
// TestZig_RecoversDeclarationsAfterASyntaxError.
func TestZig_RecoveryReadsOnlyAnAssignmentAsAHeadsValue(t *testing.T) {
	src := []byte("const x = 1;\nconst y = 2;\n")
	lang := NewZig().lang.get()
	_, _, err := extractWith(context.Background(), lang, src, func(root *tsg.Node) ([]topology.Node, []topology.Edge) {
		decls := root.Children()
		if len(decls) != 2 || decls[1].Type(lang) != "variable_declaration" {
			t.Fatalf("fixture no longer reads as two typed declarations: find a new one")
		}
		head, typed := decls[0].Children()[0], decls[1]
		semi := typed.Children()[len(typed.Children())-1]
		w := &zigWalk{lang: lang, src: src, path: "src/x.zig", funcIdx: map[string]int64{}}
		if used := w.recoverDecl([]*tsg.Node{head, typed, semi}, 0); used != 0 || len(w.nodes) != 0 {
			t.Errorf("a %s was read as an assignment: used %d, nodes %s", typed.Type(lang), used, objcSummary(w.nodes))
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
