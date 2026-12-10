package treesitter

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/topology"
)

// mergeNode is a node on the given line, or on none when line is left out.
func mergeNode(kind topology.NodeKind, name, qualified string, line ...int) topology.Node {
	n := topology.Node{Kind: kind, Name: name, Qualified: qualified}
	if len(line) > 0 {
		n.StartLine = line[0]
	}
	return n
}

func contains(from, to int64) topology.Edge {
	return topology.Edge{FromID: from, ToID: to, Kind: topology.EdgeContains, Confidence: 1, Source: "extractor"}
}

// A tie is the case the old pick lost: each walk holds a declaration the other
// lacks, the counts are equal, and keeping one walk dropped the other's. Both
// are kept now, with the edge that ties the late one to its class.
func TestMergeWalks_TieKeepsBothSides(t *testing.T) {
	widget := mergeNode(topology.KindClass, "Widget", "Widget")
	primary := []topology.Node{widget, mergeNode(topology.KindMethod, "spin", "-[Widget spin]", 2)}
	other := []topology.Node{widget, mergeNode(topology.KindMethod, "stop", "-[Widget stop]", 3)}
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
		{"test method", mergeNode(topology.KindTest, "testSpin", "-[Widget testSpin]"), true},
		{"class method", mergeNode(topology.KindMethod, "make", "+[Widget make]"), true},
		{"method of an unknown class", mergeNode(topology.KindMethod, "stop", "-[Other stop]"), false},
		{"method that has lost its class (a)", mergeNode(topology.KindMethod, "initWithSettings:", "initWithSettings:"), false},
		{"selector with a masked annotation in it (b)", mergeNode(topology.KindMethod, "initWithFormat:API_DEPRECATED_WITH_REPLACEMENT:initWithFormatDescription:", "-[Widget initWithFormat:API_DEPRECATED_WITH_REPLACEMENT:initWithFormatDescription:]"), false},
		{"selector with a macro-shaped part (c)", mergeNode(topology.KindMethod, "run:completion:NS_SWIFT_ASYNC_NAME:run:x:", "-[Widget run:completion:NS_SWIFT_ASYNC_NAME:run:x:]"), false},
		{"selector with a masked word as a part", mergeNode(topology.KindMethod, "run:WK_SWIFT_ASYNC:", "-[Widget run:WK_SWIFT_ASYNC:]"), false},
		{"free variable named like a class", mergeNode(topology.KindVariable, "Widget", "Widget"), false},
	} {
		got, _ := mergeWalks([]topology.Node{widget}, nil, []topology.Node{widget, tc.n}, nil, map[string]bool{"WK_SWIFT_ASYNC": true})
		if taken := len(got) == 2; taken != tc.want {
			t.Errorf("%s: taken = %v, want %v (%s)", tc.name, taken, tc.want, objcSummary(got))
		}
	}
}

// A name the mask blanked is the grammar's misreading even when it has no
// macro's shape (no underscore): the same member is taken when the mask left
// it alone.
func TestMergeWalks_LeavesWhatTheMaskBlanked(t *testing.T) {
	widget := mergeNode(topology.KindClass, "Widget", "Widget")
	member := mergeNode(topology.KindVariable, "DEPRECATED", "Widget.DEPRECATED")
	selector := mergeNode(topology.KindMethod, "run:DEPRECATED:", "-[Widget run:DEPRECATED:]")
	for _, n := range []topology.Node{member, selector} {
		got, _ := mergeWalks([]topology.Node{widget}, nil, []topology.Node{widget, n}, nil, nil)
		if len(got) != 2 {
			t.Errorf("%s without a mask is not taken: %s", n.Qualified, objcSummary(got))
		}
		got, _ = mergeWalks([]topology.Node{widget}, nil, []topology.Node{widget, n}, nil, map[string]bool{"DEPRECATED": true})
		if len(got) != 1 {
			t.Errorf("%s is a word the mask blanked and is taken: %s", n.Qualified, objcSummary(got))
		}
	}
}

// A member on a line where the primary holds one of its kind is that
// declaration under another name: another owner, or a property one walk reads
// as a constant and the other as a variable. A member on a line the primary
// has none on is taken, and so is a second member on a line the primary
// leaves empty only once.
func TestMergeWalks_LeavesAMemberOnALineThePrimaryHolds(t *testing.T) {
	class := func(name string) topology.Node { return mergeNode(topology.KindClass, name, name) }
	for _, tc := range []struct {
		name    string
		primary topology.Node
		other   topology.Node
		want    int
	}{
		{"method of another owner", mergeNode(topology.KindMethod, "spin", "-[Widget spin]", 4), mergeNode(topology.KindMethod, "spin", "-[Gadget spin]", 4), 0},
		{"method on another line", mergeNode(topology.KindMethod, "spin", "-[Widget spin]", 4), mergeNode(topology.KindMethod, "spin", "-[Gadget spin]", 5), 1},
		{"test beside a method", mergeNode(topology.KindMethod, "testSpin", "-[Widget testSpin]", 4), mergeNode(topology.KindTest, "testSpin", "-[Gadget testSpin]", 4), 0},
		{"method beside a test", mergeNode(topology.KindTest, "testSpin", "-[Widget testSpin]", 4), mergeNode(topology.KindMethod, "testSpin", "-[Gadget testSpin]", 4), 0},
		{"variable beside a constant", mergeNode(topology.KindConstant, "size", "Widget.size", 3), mergeNode(topology.KindVariable, "size", "Gadget.size", 3), 0},
		{"constant beside a variable", mergeNode(topology.KindVariable, "size", "Widget.size", 3), mergeNode(topology.KindConstant, "size", "Gadget.size", 3), 0},
		{"property on another line", mergeNode(topology.KindConstant, "size", "Widget.size", 3), mergeNode(topology.KindVariable, "size", "Gadget.size", 4), 1},
		{"method beside a property", mergeNode(topology.KindVariable, "spin", "Widget.spin", 4), mergeNode(topology.KindMethod, "spin", "-[Gadget spin]", 4), 1},
	} {
		primary := []topology.Node{class("Widget"), tc.primary}
		other := []topology.Node{class("Widget"), class("Gadget"), tc.other}
		got, _ := mergeWalks(primary, nil, other, nil, nil)
		if added := len(got) - len(primary) - 1; added != tc.want {
			t.Errorf("%s: %d added besides the class, want %d (%s)", tc.name, added, tc.want, objcSummary(got))
		}
	}
}

// What the other walk found twice on one line is taken once.
func TestMergeWalks_TakesAMemberOncePerLine(t *testing.T) {
	widget := mergeNode(topology.KindClass, "Widget", "Widget")
	a := mergeNode(topology.KindMethod, "spin", "-[Widget spin]", 4)
	b := mergeNode(topology.KindMethod, "spin", "+[Widget spin]", 4)
	got, _ := mergeWalks([]topology.Node{widget}, nil, []topology.Node{widget, a, b}, nil, nil)
	if len(got) != 2 {
		t.Errorf("want the class and one method: %s", objcSummary(got))
	}
}

func TestMethodOwner(t *testing.T) {
	for qualified, want := range map[string]string{
		"-[Widget spin]":            "Widget",
		"+[Widget make]":            "Widget",
		"-[Widget(Extras) spin]":    "Widget(Extras)",
		"-[Widget run:completion:]": "Widget",
		"initWithSettings:":         "",
		"spin":                      "",
		"-[A spin]":                 "A",
		"x[Widget spin]":            "",
		"-":                         "",
		"-[Widget":                  "",
		"-[ spin]":                  "",
		"-Widget spin]":             "",
		"[Widget spin]":             "",
		"":                          "",
		"-[]":                       "",
	} {
		if got := methodOwner(qualified); got != want {
			t.Errorf("methodOwner(%q) = %q, want %q", qualified, got, want)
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
	spin := mergeNode(topology.KindMethod, "spin", "-[Widget spin]", 2)
	stop := mergeNode(topology.KindMethod, "stop", "-[Widget stop]", 3)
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

// symbolLines lists each symbol as `kind qualified@line`, one entry per node,
// so a symbol reported twice reads twice.
func symbolLines(nodes []topology.Node) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, fmt.Sprintf("%s %s@%d", n.Kind, n.Qualified, n.StartLine))
	}
	return out
}

// Extract takes what only the unmasked parse found: here the typedef after a
// doc comment, which the masked parse drops along with the rest of the file
// below the method (and which the unmasked parse reads, while it loses the
// interface). Extract's output is where the merge is observed.
func TestObjc_ExtractTakesWhatOnlyThePlainParseFound(t *testing.T) {
	src := []byte(strings.Join([]string{
		"NS_ASSUME_NONNULL_BEGIN",
		"",
		"@interface Widget : NSObject",
		"- (void)spin;",
		"/// How the widget is held.",
		"typedef NS_OPTIONS(NSUInteger, WidgetOptions) {",
		"    WidgetOptionsNone = 0,",
		"};",
		"@end",
		"",
		"NS_ASSUME_NONNULL_END",
		"",
	}, "\n"))
	e := NewObjC()
	masked, _, _ := e.extract(context.Background(), "Widget.h", maskTrailingAttributes(maskBareMacroLines(src)))
	plain, _, _ := e.extract(context.Background(), "Widget.h", src)
	if objcHas(masked, topology.KindType, "WidgetOptions") || !objcHas(plain, topology.KindType, "WidgetOptions") {
		t.Fatalf("fixture no longer has a typedef only the plain parse reads: find a new one\nmasked: %s\nplain:  %s", objcSummary(masked), objcSummary(plain))
	}
	nodes, _, err := e.Extract(context.Background(), "Widget.h", src)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(symbolLines(nodes), ", "), "class Widget@3, method -[Widget spin]@4, type WidgetOptions@6"; got != want {
		t.Errorf("symbols = %s, want %s", got, want)
	}
}

// The unmasked parse names the same declarations differently when it loses
// their class, or reads an annotation as a part of the selector. Those are
// the masked walk's declarations, and Extract reports each once.
func TestObjc_ExtractReportsEachDeclarationOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  string
		want string
	}{
		{
			"class lost, with an annotation macro on a later method",
			"@interface Widget : NSObject <NSSecureCoding> {\n}\n" +
				"- (nullable instancetype)initWithSettings:(NSDictionary<NSString *, id> *)settings;\n" +
				"- (instancetype)initWithFormat:(CMAudioFormatDescriptionRef)d API_DEPRECATED_WITH_REPLACEMENT(\"initWithFormatDescription:\", macos(10.11, 27.0), ios(9.0, 27.0));\n" +
				"@end\n",
			"class Widget@1, method -[Widget initWithSettings:]@3, method -[Widget initWithFormat:]@4",
		},
		{
			"annotation read as a part of the selector",
			"@interface Widget : NSObject {\n}\n- (void)spin;\n" +
				"- (instancetype)initWithFormat:(id)d API_DEPRECATED_WITH_REPLACEMENT(\"initWithFormatDescription:\", macos(10.11, 27.0));\n" +
				"@end\n",
			"class Widget@1, method -[Widget spin]@3, method -[Widget initWithFormat:]@4",
		},
		{
			"annotation on a class extension's method",
			"@interface Widget ()\n- (void)run:(id)x completion:(void (^)(void))c NS_SWIFT_ASYNC_NAME(run(x:));\n@end\n",
			"class Widget@1, method -[Widget run:completion:]@2",
		},
	} {
		src := []byte(tc.src)
		masked := maskTrailingAttributes(maskBareMacroLines(src))
		if string(masked) == tc.src {
			t.Fatalf("%s: the mask leaves the fixture alone, so the plain walk is not merged", tc.name)
		}
		nodes, _, err := NewObjC().Extract(context.Background(), "Widget.m", src)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := strings.Join(symbolLines(nodes), ", "); got != tc.want {
			t.Errorf("%s: symbols = %s, want %s", tc.name, got, tc.want)
		}
	}
}
