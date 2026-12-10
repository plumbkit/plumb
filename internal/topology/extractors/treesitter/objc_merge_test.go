package treesitter

import (
	"context"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/topology"
)

func mergeNode(kind topology.NodeKind, name, qualified string) topology.Node {
	return topology.Node{Kind: kind, Name: name, Qualified: qualified}
}

func contains(from, to int64) topology.Edge {
	return topology.Edge{FromID: from, ToID: to, Kind: topology.EdgeContains, Confidence: 1, Source: "extractor"}
}

// A tie is the case the old pick lost: each walk holds a declaration the other
// lacks, the counts are equal, and keeping one walk dropped the other's. Both
// are kept now, with the edge that ties the late one to its class.
func TestMergeWalks_TieKeepsBothSides(t *testing.T) {
	widget := mergeNode(topology.KindClass, "Widget", "Widget")
	primary := []topology.Node{widget, mergeNode(topology.KindMethod, "spin", "-[Widget spin]")}
	other := []topology.Node{widget, mergeNode(topology.KindMethod, "stop", "-[Widget stop]")}
	nodes, edges := mergeWalks(primary, []topology.Edge{contains(0, 1)}, other, []topology.Edge{contains(0, 1)}, nil)
	if got := objcSummary(nodes); got != "class:Widget method:spin method:stop" {
		t.Fatalf("nodes = %s", got)
	}
	want := []topology.Edge{contains(0, 1), contains(0, 2)}
	if len(edges) != len(want) || edges[0] != want[0] || edges[1] != want[1] {
		t.Errorf("edges = %+v, want %+v", edges, want)
	}
}

// A declaration both walks hold is counted once, and as many times as the walk
// with fewer holds it: the other walk's second copy is a new declaration, a
// class that is declared twice under `#if`/`#else` for instance.
func TestMergeWalks_CountsDuplicates(t *testing.T) {
	widget := mergeNode(topology.KindClass, "Widget", "Widget")
	nodes, _ := mergeWalks([]topology.Node{widget}, nil, []topology.Node{widget, widget, widget}, nil, nil)
	if len(nodes) != 3 {
		t.Errorf("want the two copies the primary lacked: %s", objcSummary(nodes))
	}
	nodes, _ = mergeWalks([]topology.Node{widget, widget}, nil, []topology.Node{widget}, nil, nil)
	if len(nodes) != 2 {
		t.Errorf("a surplus in the primary is kept as is: %s", objcSummary(nodes))
	}
}

// What only the other walk found is taken when the grammar reads it reliably,
// and not when it is the misreading the mask exists to remove.
func TestMergeWalks_TakesOnlyWhatIsReliable(t *testing.T) {
	widget := mergeNode(topology.KindClass, "Widget", "Widget")
	for _, tc := range []struct {
		name string
		n    topology.Node
		want bool
	}{
		{"method", mergeNode(topology.KindMethod, "stop", "-[Widget stop]"), true},
		{"class", mergeNode(topology.KindClass, "Gadget", "Gadget"), true},
		{"protocol", mergeNode(topology.KindType, "Hooks", "Hooks"), true},
		{"import", mergeNode(topology.KindImport, "A.h", "A.h"), true},
		{"property of a class the walk holds", mergeNode(topology.KindVariable, "ready", "Widget.ready"), true},
		{"constant property of that class", mergeNode(topology.KindConstant, "size", "Widget.size"), true},
		{"property of an unknown class", mergeNode(topology.KindVariable, "ready", "Other.ready"), false},
		{"free variable", mergeNode(topology.KindVariable, "end", "end"), false},
		{"free constant", mergeNode(topology.KindConstant, "kLimit", "kLimit"), false},
		{"function", mergeNode(topology.KindFunction, "NS_ENUM", "NS_ENUM"), false},
		{"all-capitals property without an underscore", mergeNode(topology.KindVariable, "READY", "Widget.READY"), true},
		{"macro-shaped property", mergeNode(topology.KindVariable, "NS_SWIFT_SENDABLE", "Widget.NS_SWIFT_SENDABLE"), false},
		{"macro-shaped constant property", mergeNode(topology.KindConstant, "API_UNAVAILABLE", "Widget.API_UNAVAILABLE"), false},
		{"a masked macro as a method", mergeNode(topology.KindMethod, "WK_SWIFT_ASYNC", "-[Widget WK_SWIFT_ASYNC]"), false},
	} {
		got, _ := mergeWalks([]topology.Node{widget}, nil, []topology.Node{widget, tc.n}, nil, map[string]bool{"WK_SWIFT_ASYNC": true})
		if taken := len(got) == 2; taken != tc.want {
			t.Errorf("%s: taken = %v, want %v (%s)", tc.name, taken, tc.want, objcSummary(got))
		}
	}
}

// A parse that fails is an error, not an empty file: the masked parse failing
// returns the plain parse's error (a cancelled context fails both).
func TestObjc_ExtractReportsAParseThatFails(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	src := []byte("NS_ASSUME_NONNULL_BEGIN\n@interface Widget : NSObject\n@end\n")
	if string(maskBareMacroLines(src)) == string(src) {
		t.Fatal("fixture is not changed by the mask: the masked parse is not what is under test")
	}
	if _, _, err := NewObjC().Extract(ctx, "Widget.h", src); err == nil {
		t.Error("a cancelled context returned no error")
	}
}

// A property of a class or protocol only the other walk found comes with it:
// the owner is what makes the property reliable.
func TestMergeWalks_TakesThePropertiesOfAnOwnerItAdds(t *testing.T) {
	widget := mergeNode(topology.KindClass, "Widget", "Widget")
	for _, kind := range []topology.NodeKind{topology.KindClass, topology.KindType} {
		owner := mergeNode(kind, "Gadget", "Gadget")
		ready := mergeNode(topology.KindVariable, "ready", "Gadget.ready")
		got, edges := mergeWalks([]topology.Node{widget}, nil, []topology.Node{owner, ready}, []topology.Edge{contains(0, 1)}, nil)
		if want := string(kind) + ":Gadget"; objcSummary(got) != "class:Widget "+want+" variable:ready" {
			t.Errorf("%s owner: nodes = %s", kind, objcSummary(got))
		}
		if len(edges) != 1 || edges[0] != contains(1, 2) {
			t.Errorf("%s owner: edges = %+v, want the owner to contain the property", kind, edges)
		}
	}
}

// An edge is taken when it reaches something added; one between declarations
// both walks hold is the primary's to keep, and one that reaches a declaration
// that was not taken goes with it.
func TestMergeWalks_EdgesFollowTheirNodes(t *testing.T) {
	widget := mergeNode(topology.KindClass, "Widget", "Widget")
	spin := mergeNode(topology.KindMethod, "spin", "-[Widget spin]")
	stop := mergeNode(topology.KindMethod, "stop", "-[Widget stop]")
	junk := mergeNode(topology.KindFunction, "NS_ENUM", "NS_ENUM")
	call := topology.Edge{FromID: 2, ToID: 1, Kind: topology.EdgeCalls, Confidence: 0.5, Source: "extractor"}
	toJunk := contains(0, 3)
	fromAdded := topology.Edge{FromID: 2, ToID: 3, Kind: topology.EdgeCalls, Confidence: 0.5, Source: "extractor"}
	_, edges := mergeWalks(
		[]topology.Node{widget, spin}, []topology.Edge{contains(0, 1)},
		[]topology.Node{widget, spin, stop, junk}, []topology.Edge{contains(0, 1), contains(0, 2), call, toJunk, fromAdded}, nil)
	want := []topology.Edge{
		contains(0, 1), contains(0, 2),
		{FromID: 2, ToID: 1, Kind: topology.EdgeCalls, Confidence: 0.5, Source: "extractor"},
	}
	if len(edges) != len(want) {
		t.Fatalf("edges = %+v, want %+v", edges, want)
	}
	for i := range want {
		if edges[i] != want[i] {
			t.Errorf("edge %d = %+v, want %+v", i, edges[i], want[i])
		}
	}
}

// Only the plain parse reads the `@end` below as a variable, and only the
// masked parse reads all three interfaces; the file's declarations are in both.
// The old pick counted the plain walk's one stray symbol as "more" and
// returned that walk, losing two of the three interfaces.
func TestObjc_PlainWalkWithAStraySymbolDoesNotCostTheMaskedWalksClasses(t *testing.T) {
	src := []byte(strings.Join([]string{
		"NS_ASSUME_NONNULL_BEGIN",
		"@interface Widget : UIView",
		"@end",
		"#import <Gadget/Dialog.h>",
		"NS_ASSUME_NONNULL_BEGIN",
		"/// A view that draws itself, lays out its children and handles the usual events. Present it modally from the top of the hierarchy.",
		"@interface Widget : NSView <Drawing>",
		"@end",
		"#endif",
		"@interface Widget ()",
		"",
	}, "\n"))
	e := NewObjC()
	plain, _, _ := e.extract(context.Background(), "x.m", src)
	masked, _, _ := e.extract(context.Background(), "x.m", maskBareMacroLines(src))
	if !objcHas(plain, topology.KindVariable, "end") || len(masked) <= len(plain) {
		t.Fatalf("fixture no longer has a plain walk with a stray symbol and fewer declarations: find a new one\nplain:  %s\nmasked: %s", objcSummary(plain), objcSummary(masked))
	}
	got, _ := objcExtract(t, src)
	classes := 0
	for _, n := range got {
		if n.Kind == topology.KindClass && n.Name == "Widget" {
			classes++
		}
	}
	if classes != 3 {
		t.Errorf("want all three interfaces, got %d: %s", classes, objcSummary(got))
	}
	if objcHas(got, topology.KindVariable, "end") {
		t.Errorf("the stray symbol is reported: %s", objcSummary(got))
	}
}
