package treesitter

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/topology"
)

func TestMaskTrailingAttributes(t *testing.T) {
	const dep = `API_DEPRECATED_WITH_REPLACEMENT("x", macos(10.15, 13.0), ios(14.0, 16.0))`
	blank := func(s string) string { return strings.Repeat(" ", len(s)) }
	for _, tc := range []struct {
		name, in, want string
	}{
		{"property annotation", "@property BOOL a " + dep + ";", "@property BOOL a " + blank(dep) + ";"},
		{"run of annotations, availability kept", "@property BOOL a " + dep + " API_UNAVAILABLE(tvos);", "@property BOOL a " + blank(dep) + " API_UNAVAILABLE(tvos);"},
		{"method annotation", "- (void)go NS_SWIFT_NAME(run());", "- (void)go " + blank("NS_SWIFT_NAME(run())") + ";"},
		{"class method", "+ (id)make NS_RETURNS_RETAINED_X(1);", "+ (id)make " + blank("NS_RETURNS_RETAINED_X(1)") + ";"},
		{"selector part on the next line", "    error:(NSError **)error " + dep + ";", "    error:(NSError **)error " + blank(dep) + ";"},
		{"annotation-only continuation line", "- (void)go:(int)x\n    NS_SWIFT_NAME(run());", "- (void)go:(int)x\n    " + blank("NS_SWIFT_NAME(run())") + ";"},
		{"annotation-only line after a finished statement", "int x;\n    NS_SWIFT_NAME(run());", "int x;\n    NS_SWIFT_NAME(run());"},
		{"annotation-only line after a comment and a preprocessor line", "- (void)go:(int)x\n// note\n#if X\n    NS_SWIFT_NAME(run());", "- (void)go:(int)x\n// note\n#if X\n    " + blank("NS_SWIFT_NAME(run())") + ";"},
		{"trailing comment is not code", "- (void)go NS_SWIFT_NAME(run()); // note;", "- (void)go " + blank("NS_SWIFT_NAME(run())") + "; // note;"},
		{"parenthesis inside a string", `- (void)go NS_DEPRECATED_X("see (old", 1);`, "- (void)go " + blank(`NS_DEPRECATED_X("see (old", 1)`) + ";"},
		{"availability alone is kept", "@property BOOL a API_AVAILABLE(macos(11.0));", "@property BOOL a API_AVAILABLE(macos(11.0));"},
		{"a call in a method body is left", "    result = NS_ROUND_UP(x, 8);", "    result = NS_ROUND_UP(x, 8);"},
		{"a statement is left", "    LOG_EVENT(\"started\");", "    LOG_EVENT(\"started\");"},
		{"a message argument is left", "    [self go:(x) with:MY_FLAG(1)];", "    [self go:(x) with:MY_FLAG(1)];"},
		{"a name glued to what precedes it is left", "- (void)go:(int)x:NS_X(1);", "- (void)go:(int)x:NS_X(1);"},
		{"a lone word is not a macro", "- (void)go FLAG(1);", "- (void)go FLAG(1);"},
		{"a negative number is not a method", "-1 NS_X(2);", "-1 NS_X(2);"},
		{"a label is not a selector part", "default: LOG_X(1);", "default: LOG_X(1);"},
		{"slashes inside a string are not a comment", `- (void)go NS_NAME("a//b");`, "- (void)go " + blank(`NS_NAME("a//b")`) + ";"},
		{"annotation-only line after an opening brace", "- (void)go {\n    NS_SWIFT_NAME(run());", "- (void)go {\n    NS_SWIFT_NAME(run());"},
		{"annotation-only line after a closing brace", "}\n    NS_SWIFT_NAME(run());", "}\n    NS_SWIFT_NAME(run());"},
		{"annotation-only line after a finished statement and a preprocessor line", "int x;\n#if X\n    NS_SWIFT_NAME(run());", "int x;\n#if X\n    NS_SWIFT_NAME(run());"},
		{"no terminating semicolon", "- (void)go NS_SWIFT_NAME(run())", "- (void)go NS_SWIFT_NAME(run())"},
		{"preprocessor line is left", "#define NS_X(a) a;", "#define NS_X(a) a;"},
		{"CRLF line endings stay", "- (void)go NS_SWIFT_NAME(run());\r\n", "- (void)go " + blank("NS_SWIFT_NAME(run())") + ";\r\n"},
		{"unbalanced parenthesis is left", "- (void)go NS_SWIFT_NAME(run();", "- (void)go NS_SWIFT_NAME(run();"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := []byte(tc.in)
			got := maskTrailingAttributes(in)
			if string(got) != tc.want {
				t.Errorf("got  %q\nwant %q", got, tc.want)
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

// The unmasked parse reads a long annotation's macro as the property's name.
// Fixture check first: that is still what the grammar does, so the assertion
// below pins the mask and not the grammar.
func TestObjc_TrailingAnnotationDoesNotNameTheProperty(t *testing.T) {
	src := []byte(`@protocol Gadget <NSObject>
@property(readonly) BOOL supportsFoo API_AVAILABLE(macos(11.0),ios(14.0));
/*! Superseded by supportsBaz. */
@property(readonly, getter=isBarEnabled) BOOL barEnabled API_DEPRECATED_WITH_REPLACEMENT("supportsBaz", macos(10.15, 13.0), ios(14.0, 16.0)) API_UNAVAILABLE(tvos);
- (void)reset;
@end
`)
	plain, _, _ := NewObjC().extract(context.Background(), "x.m", src)
	if !objcHas(plain, topology.KindConstant, "API_DEPRECATED_WITH_REPLACEMENT") {
		t.Fatalf("fixture no longer shows the grammar naming the property after the macro: find a new one\nplain: %s", objcSummary(plain))
	}
	got, _ := objcExtract(t, src)
	for _, want := range []string{"supportsFoo", "barEnabled"} {
		if !objcHas(got, topology.KindConstant, want) {
			t.Errorf("missing property %s: %s", want, objcSummary(got))
		}
	}
	if objcHas(got, topology.KindConstant, "API_DEPRECATED_WITH_REPLACEMENT") {
		t.Errorf("the macro is reported as a property: %s", objcSummary(got))
	}
}

// One annotated property after another with an availability tail can make the
// grammar stop reading the protocol as one, and the whole protocol is lost:
// no type, no property, no method. The doc comment's length is part of the
// reproduction (the failure needs the declaration to start past about 450
// bytes), so the guard below fails loudly if the grammar stops doing this.
func TestObjc_AnnotatedPropertyDoesNotCostTheProtocol(t *testing.T) {
	src := []byte(`@protocol Gadget <NSObject>
@property(readonly) BOOL supportsFoo API_AVAILABLE(macos(11.0),ios(14.0));
/*!
 @property barEnabled
 @abstract Reports whether the gadget can bar; superseded by supportsBaz, which also covers newer models.
 @return YES when the gadget can bar, NO otherwise.
 */
@property(readonly, getter=isBarEnabled) BOOL barEnabled API_DEPRECATED_WITH_REPLACEMENT("supportsBaz", macos(10.15, 13.0), ios(14.0, 16.0)) API_UNAVAILABLE(tvos);
- (void)reset;
@end
`)
	plain, _, _ := NewObjC().extract(context.Background(), "x.m", src)
	if objcHas(plain, topology.KindType, "Gadget") {
		t.Fatalf("fixture no longer loses the protocol in the unmasked parse: find a new one\nplain: %s", objcSummary(plain))
	}
	got, _ := objcExtract(t, src)
	for _, want := range []struct {
		kind topology.NodeKind
		name string
	}{
		{topology.KindType, "Gadget"},
		{topology.KindConstant, "supportsFoo"},
		{topology.KindConstant, "barEnabled"},
		{topology.KindMethod, "-[Gadget reset]"},
	} {
		if !objcHas(got, want.kind, want.name) && !objcHasQualified(got, want.kind, want.name) {
			t.Errorf("missing %s %s: %s", want.kind, want.name, objcSummary(got))
		}
	}
}

func objcHasQualified(nodes []topology.Node, kind topology.NodeKind, qualified string) bool {
	for _, n := range nodes {
		if n.Kind == kind && n.Qualified == qualified {
			return true
		}
	}
	return false
}
