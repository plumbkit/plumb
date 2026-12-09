package treesitter

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/topology"
)

func TestMaskBareMacroLines(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
	}{
		{"bare macro before @interface", "NS_SWIFT_SENDABLE\n@interface A\n@end\n", "                 \n@interface A\n@end\n"},
		{"several on one line", "NS_SWIFT_SENDABLE NS_SWIFT_UI_ACTOR\n@interface A\n", "                                   \n@interface A\n"},
		{"blank lines inside the run", "NS_ASSUME_NONNULL_BEGIN\n\n@interface A\n", "                       \n\n@interface A\n"},
		{
			"function-like use kept, bare ones in its run masked", "NS_ASSUME_NONNULL_BEGIN\nAPI_AVAILABLE(macos(10.11))\nOS_EXPORT\n@interface A\n",
			"                       \nAPI_AVAILABLE(macos(10.11))\n         \n@interface A\n",
		},
		{"CRLF line endings stay", "NS_SWIFT_SENDABLE\r\n@interface A\r\n", "                 \r\n@interface A\r\n"},
		{"comment lines sit inside the run", "NS_ASSUME_NONNULL_BEGIN\n/*!\n * doc\n */\n// more\n@interface A\n", "                       \n/*!\n * doc\n */\n// more\n@interface A\n"},
		{"other code ends the run", "NS_SWIFT_SENDABLE\nint x;\n@interface A\n", "NS_SWIFT_SENDABLE\nint x;\n@interface A\n"},
		{"not followed by @", "NS_ASSUME_NONNULL_BEGIN\n#import <A.h>\n", "NS_ASSUME_NONNULL_BEGIN\n#import <A.h>\n"},
		{"a lone word is not a macro", "FOO\n@interface A\n", "FOO\n@interface A\n"},
		{"lower case is not a macro", "static_inline\n@interface A\n", "static_inline\n@interface A\n"},
		{"a declaration is left", "EXTERN_C int x;\n@interface A\n", "EXTERN_C int x;\n@interface A\n"},
		{"an unclosed argument list ends the run", "NS_SWIFT_SENDABLE\nAPI_X(a\n@interface A\n", "NS_SWIFT_SENDABLE\nAPI_X(a\n@interface A\n"},
		{"a name glued to an argument list ends the run", "NS_SWIFT_SENDABLE\nNS_A(x)NS_B\n@interface A\n", "NS_SWIFT_SENDABLE\nNS_A(x)NS_B\n@interface A\n"},
		{"unclosed parenthesis is left", "API_AVAILABLE(macos(10.11)\n@interface A\n", "API_AVAILABLE(macos(10.11)\n@interface A\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := []byte(tc.in)
			got := maskBareMacroLines(in)
			if string(got) != tc.want {
				t.Errorf("got %q\nwant %q", got, tc.want)
			}
			if len(got) != len(in) {
				t.Errorf("length changed: %d -> %d", len(in), len(got))
			}
			if tc.in == tc.want && &got[0] != &in[0] {
				t.Error("an unchanged source must be returned as is, not copied")
			}
			if tc.in != tc.want && bytes.Equal(in, got) {
				t.Error("the input was masked in place")
			}
		})
	}
}

// A `#if` inside an interface body holds members of that interface, including a
// header's C declarations (Apple's NSURL.h wraps 660 lines of its interface in
// one; gotreesitter 0.59 nests them under preproc_if).
func TestObjc_MembersUnderAConditionalInsideAnInterface(t *testing.T) {
	nodes, _ := objcExtract(t, []byte(`@interface Foo : NSObject
- (void)before;
#if !0
FOUNDATION_EXPORT NSString * const FooKey;
- (void)inside;
@property (readonly) int prop;
#else
- (void)otherwise;
#endif
- (void)after;
@end
`))
	for _, m := range []string{"before", "inside", "otherwise", "after"} {
		if n := objcFind(t, nodes, topology.KindMethod, m); !strings.Contains(n.Qualified, "Foo") {
			t.Errorf("method %s is not owned by Foo: qualified %q", m, n.Qualified)
		}
	}
	objcFind(t, nodes, topology.KindConstant, "prop")
	objcFind(t, nodes, topology.KindVariable, "FooKey")
}

// A bare annotation macro on its own line above `@interface` was read as the
// type of a C declaration that swallowed the class (gotreesitter 0.59).
func TestObjc_BareMacroLineBeforeAnInterface(t *testing.T) {
	for _, head := range []string{"NS_SWIFT_SENDABLE\n", "NS_ASSUME_NONNULL_BEGIN\n\n", "NS_ASSUME_NONNULL_BEGIN\nAPI_AVAILABLE(macos(10.11))\nOS_EXPORT\n"} {
		nodes, _ := objcExtract(t, []byte(head+"@interface Foo : NSObject\n- (void)m;\n@end\n"))
		if !objcHas(nodes, topology.KindClass, "Foo") || !objcHas(nodes, topology.KindMethod, "m") {
			t.Errorf("%q: class lost: %s", head, objcSummary(nodes))
		}
	}
}

// In this header (the shape of a Core Data one) the plain walk also emits
// NS_SWIFT_SENDABLE, misread as a variable on a line the mask keeps. That is
// not "more" (review of #781: it made the plain walk win and kept the
// phantom), so the masked walk, which loses only the phantom, is kept.
func TestObjc_AMisreadMacroOnAKeptLineIsNotMore(t *testing.T) {
	src := []byte(`#import <Foundation/NSArray.h>

NS_ASSUME_NONNULL_BEGIN

API_AVAILABLE(macos(10.13), ios(11.0)) NS_SWIFT_SENDABLE
@interface HistoryToken : NSObject <NSCopying, NSSecureCoding>
@end

NS_ASSUME_NONNULL_END
`)
	e := NewObjC()
	plain, _, _ := e.extract(context.Background(), "x.m", src)
	masked, _, _ := e.extract(context.Background(), "x.m", maskBareMacroLines(src))
	if !objcHas(plain, topology.KindVariable, "NS_SWIFT_SENDABLE") || objcHas(masked, topology.KindVariable, "NS_SWIFT_SENDABLE") {
		t.Fatalf("fixture no longer has the phantom in the plain walk only: the grammar changed; find a new one\nplain:  %s\nmasked: %s", objcSummary(plain), objcSummary(masked))
	}
	got, _ := objcExtract(t, src)
	if objcHas(got, topology.KindVariable, "NS_SWIFT_SENDABLE") || !objcHas(got, topology.KindClass, "HistoryToken") {
		t.Errorf("want the masked walk, without the phantom: %s", objcSummary(got))
	}
}

// The pick's count: a symbol only the plain walk found counts for it unless
// it is a masked macro or has a macro's shape as a variable; a symbol only the
// masked walk found counts against it. Plain wins only on strictly more.
func TestObjc_PlainFoundMoreCounts(t *testing.T) {
	v := func(name string) topology.Node {
		return topology.Node{Kind: topology.KindVariable, Name: name, Qualified: name}
	}
	c := func(name string) topology.Node {
		return topology.Node{Kind: topology.KindConstant, Name: name, Qualified: name}
	}
	for _, tc := range []struct {
		name          string
		plain, masked []topology.Node
		macros        map[string]bool
		want          bool
	}{
		{"a real constant only plain found", []topology.Node{c("WidgetDidFail")}, nil, nil, true},
		{"a masked macro does not count", []topology.Node{v("WIDGET_EXPORT")}, nil, map[string]bool{"WIDGET_EXPORT": true}, false},
		{"a macro-shaped variable does not count", []topology.Node{v("NS_SWIFT_SENDABLE")}, nil, nil, false},
		{"a macro-shaped constant still counts", []topology.Node{c("K_TABLE_SIZE")}, nil, nil, true},
		{"an upper-case variable without an underscore counts", []topology.Node{v("URL")}, nil, nil, true},
		{"a lower-case variable counts", []topology.Node{v("count_")}, nil, nil, true},
		{"a macro-shaped prefix is not enough", []topology.Node{v("MAX_count")}, nil, nil, true},
		{"a tie keeps the masked walk", []topology.Node{c("A")}, []topology.Node{c("B")}, nil, false},
		{"more on the masked side", []topology.Node{c("A")}, []topology.Node{c("B"), c("C")}, nil, false},
	} {
		if got := plainFoundMore(tc.plain, tc.masked, tc.macros); got != tc.want {
			t.Errorf("%s: plainFoundMore = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// When both walks find the class, the plain one also emits the macro it misread
// as a declaration. That is not "more": the masked walk is kept.
func TestObjC_PickIgnoresTheMisreadMacro(t *testing.T) {
	for name, eol := range map[string]string{"LF": "\n", "CRLF": "\r\n"} {
		src := strings.Join([]string{
			"X_ASSUME_NONNULL_BEGIN", "", "/// A widget.", "WIDGET_SENDABLE",
			"@interface Widget : NSObject", "- (void)spin;", "@end", "",
		}, eol)
		nodes, _, err := NewObjC().Extract(context.Background(), "w.h", []byte(src))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var found, macro bool
		for _, n := range nodes {
			found = found || n.Kind == topology.KindClass && n.Name == "Widget"
			macro = macro || n.Name == "WIDGET_SENDABLE" || n.Name == "X_ASSUME_NONNULL_BEGIN"
		}
		if !found || macro {
			t.Errorf("%s: want Widget and no macro symbol, got %+v", name, nodes)
		}
	}
}

func TestMaskedWords(t *testing.T) {
	// Identifier runs only: a blanked "-" splits C-D into two words.
	src := []byte("A_B x\nC-D\nKEEP\n")
	masked := []byte("    x\n   \nKEEP\n")
	got := maskedWords(src, masked)
	if len(got) != 3 || !got["A_B"] || !got["C"] || !got["D"] {
		t.Errorf("maskedWords = %v, want A_B, C and D", got)
	}
}
