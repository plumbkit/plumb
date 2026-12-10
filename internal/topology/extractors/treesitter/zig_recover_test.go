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
