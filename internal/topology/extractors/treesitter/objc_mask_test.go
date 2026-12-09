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
		{"a comment ends the run", "NS_SWIFT_SENDABLE\n// doc\n@interface A\n", "NS_SWIFT_SENDABLE\n// doc\n@interface A\n"},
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

// Recovery is not monotone: in this header (the shape of a StoreKit one)
// masking costs symbols, and the unmasked walk must win.
func TestObjc_KeepsTheParseThatRecoveredMore(t *testing.T) {
	src := []byte(`#import <Foundation/Foundation.h>
#import <Acme/AcmeDefines.h>

@class Widget;
@class Gadget;
@protocol WidgetQueueDelegate;
@protocol WidgetObserver;

NS_ASSUME_NONNULL_BEGIN

// The queue of widgets
ACME_EXTERN_CLASS
API_DEPRECATED("No longer supported.", ios(3.0, 18.0), tvos(9.0, 18.0), macos(10.7, 15.0), watchos(6.2, 11.0), visionos(1.0, 2.0))
NS_SWIFT_SENDABLE
@interface WidgetQueue : NSObject {
}
@end
@protocol WidgetQueueDelegate <NSObject>
@end
@protocol WidgetObserver <NSObject>
@end
`)
	e := NewObjC()
	plain, _, _ := e.extract(context.Background(), "x.m", src)
	masked, _, _ := e.extract(context.Background(), "x.m", maskBareMacroLines(src))
	if len(masked) >= len(plain) {
		t.Fatalf("fixture no longer exercises the choice (plain %d, masked %d): the grammar changed; find a new one", len(plain), len(masked))
	}
	got, _ := objcExtract(t, src)
	if len(got) != len(plain) {
		t.Errorf("kept %d symbols, want the unmasked walk's %d: %s", len(got), len(plain), objcSummary(got))
	}
}
