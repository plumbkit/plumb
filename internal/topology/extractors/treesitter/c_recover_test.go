package treesitter

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/topology"
)

// cSymbols extracts src and lists its symbols as "kind name start-end".
func cSymbols(t *testing.T, src string) []string {
	t.Helper()
	nodes, _, err := NewC().Extract(context.Background(), "a.c", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, fmt.Sprintf("%s %s %d-%d", n.Kind, n.Name, n.StartLine, n.EndLine))
	}
	return out
}

// TestC_RecoversPastUnbalancedPreprocessor covers source that is only balanced
// once the preprocessor has run, which is ordinary C: the functions after the
// line the grammar trips on must still be found.
func TestC_RecoversPastUnbalancedPreprocessor(t *testing.T) {
	cases := []struct {
		name, src string
		want      []string
	}{
		{
			"a brace opened in both branches",
			"static int first(int a)\n{\n#ifdef X\n    if (a > 1) {\n#else\n    if (a) {\n#endif\n        int inner = 2;\n    }\n    return a;\n}\n\nint second(void)\n{\n    int local = 1;\n    return local;\n}\n\nstruct tail {\n    int x;\n};\n",
			[]string{"function first 1-11", "function second 13-17", "type tail 19-21", "variable x 20-20"},
		},
		{
			"a header whose return type is a struct",
			"struct ret *\nfirst(int a)\n{\n#ifdef X\n    if (a > 1) {\n#else\n    if (a) {\n#endif\n        a = 2;\n    }\n    return 0;\n}\n\nint second(void)\n{\n    return 2;\n}\n",
			[]string{"function first 1-12", "function second 14-17"},
		},
		{
			"an indented header, whose end the column cannot tell",
			"  int first(int a)\n  {\n#ifdef X\n    if (a > 1) {\n#else\n    if (a) {\n#endif\n        a = 2;\n    }\n    return a;\n  }\n\nint second(void)\n{\n    return 2;\n}\n",
			[]string{"function second 13-16"},
		},
		{
			"macros in the header",
			"EXPORT void NOTHROW *\nfirst(size_t a)\n{\n#ifdef X\n    if (a > 1) {\n#else\n    if (a) {\n#endif\n        a = 2;\n    }\n    return 0;\n}\nvoid __init second(void)\n{\n#ifdef X\n    if (a > 1) {\n#else\n    if (a) {\n#endif\n        a = 2;\n    }\n}\n",
			[]string{"function first 1-12", "function second 13-22"},
		},
		{
			"a declaration in column 0 of the body",
			"int f(int a)\n{\n#ifdef X\n    if (a > 1) {\n#else\n    if (a) {\n#endif\n        a = 2;\n    }\nstruct {\n    int x;\n} tmp;\nint b = 0;\n    return a;\n}\nint g(void) { return 0; }\n",
			[]string{"function f 1-15", "variable tmp 10-12", "variable b 13-13", "function g 16-16"},
		},
		{
			"an indented closing brace, then a table",
			"int f(int a)\n{\n#ifdef X\n    if (a > 1) {\n#else\n    if (a) {\n#endif\n        a = 2;\n    }\n    return a;\n  }\nstatic int table[] = {\n    1,\n};\nint g(void)\n{\n    return 0;\n}\n",
			[]string{"function f 1-11", "variable table 12-14", "function g 15-18"},
		},
		{
			"an indented closing brace after a macro",
			"int f(int a)\n{\n#ifdef X\n    if (a > 1) {\n#else\n    if (a) {\n#endif\n        a = 2;\n    }\n#define N 3\n    return N;\n  }\nint g(void)\n{\n    return 0;\n}\nenum {\n    A,\n};\n",
			[]string{"function f 1-12", "constant N 10-11", "function g 13-16"},
		},
		{
			"macros for a body, and a false function in it",
			"@ @\nEXPORT(double)\nfirst(int a)\n{\n    BODY_IMPL\n}\n\nEXPORT(int)\nsecond(void)\n{\n    BODY_IMPL\n}\n",
			[]string{"function first 2-6"},
		},
		{
			"a macro in the body that closes a brace in column 0",
			"int f(int a)\n{\n#ifdef X\n    if (a > 1) {\n#else\n    if (a) {\n#endif\n#define SET(v) do { \\\n    v = 1; \\\n} while (0)\n        SET(a);\n    }\n    return a;\n} /* f */\nint g(void) { return 0; }\n",
			[]string{"function f 1-14", "function SET 8-11", "function g 15-15"},
		},
		{
			"an indented closing brace, then a function it took in",
			"void f(int a)\n{\n#ifdef X\n    if (a > 1) {\n#else\n    if (a) {\n#endif\n        a = 2;\n    }\n    a++;\n  }\nint g(void)\n{\n    return 0;\n}\nBODY\nenum {\n    A,\n}\n;\n",
			[]string{"function f 1-11", "function g 12-15"},
		},
		{
			"an indented closing brace, then a prototype",
			"void f(int a)\n{\n#ifdef X\n    if (a > 1) {\n#else\n    if (a) {\n#endif\n        a = 2;\n    }\n    a++;\n  }\nint h(void);\nint g(void)\n{\n    return 0;\n}\n",
			[]string{"function f 1-11", "function g 13-16", "function h 12-12"},
		},
		{
			"an error in a function with a block in column 0",
			"int f(int a)\n{\n    FOREACH(a) a++;\n    if (a) x = ;\n#ifdef Y\nif (a) {\n    a = 1;\n}\n#endif\n    a = 2;\n    return a;\n}\n",
			[]string{"function f 1-12"},
		},
		{
			"a macro that the parser ends the function at",
			"int f(int a) {\n#define PAD(c) do { \\\n    /* left */      \\\n    if (a) {        \\\n        a = c;      \\\n    }               \\\n} while (0)\n    PAD(1);\n    return a;\n}\nint g(void) { return 0; }\n",
			[]string{"function f 1-10", "function g 11-11"},
		},
		{
			"a false function never outgrows what the parser gave it",
			"#include \"a.h\"\n\ntypedef struct {\n  int id;\n} W;\nEXTERN kvec_t(W) arr INIT( = V);\n\n/// Doc.\ntypedef struct {\n  bool b;  ///< b\n  int c;   ///< c\n} S;\n\n#include \"b.h\"\n",
			[]string{"import a.h 1-2", "type W 3-5", "variable id 4-4", "function kvec_t 6-12", "import b.h 14-15"},
		},
		{
			"a macro defined in the body",
			"int f(int a)\n{\n#ifdef X\n    if (a > 1) {\n#else\n    if (a) {\n#endif\n#define N 3\n        a = N;\n    }\n    return a;\n}\nint g(void)\n{\n    return 0;\n}\n",
			[]string{"function f 1-12", "constant N 8-9", "function g 13-16"},
		},
		{
			"a closing brace that is not in column 0",
			"int f(void) {\n#ifdef A\n\tif (a) {\n#else\n\tif (b) {\n#endif\n\t}\n\treturn 0;\n  }\n\n/* g */\nint g(void) {\n\treturn 0;\n}\n",
			[]string{"function f 1-9", "function g 12-14"},
		},
		{
			"an error inside a function that did not run on",
			"int first(int a)\n{\n#define N 3\n    a = = N;\n    return a;\n}\n",
			[]string{"function first 1-6"},
		},
		{
			"a function that swallowed the next",
			"int first(int a)\n{\n    if (a) {\n#ifdef X\n    if (a > 1) {\n#else\n    if (a > 2) {\n#endif\n        a = 2;\n    }\n    }\n    return a;\n}\n\nint second(void)\n{\n    return 2;\n}\n}\n",
			[]string{"function first 1-13", "function second 15-18"},
		},
		{
			"a namespace opened for C++ only",
			"#ifdef __cplusplus\nextern \"C\" {\nnamespace api {\n#endif\n\nint first(void) { return 1; }\nint second(void) { return 2; }\n\n#ifdef __cplusplus\n}\n}\n#endif\n",
			[]string{"function first 6-6", "function second 7-7"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cSymbols(t, tc.src); !slices.Equal(got, tc.want) {
				t.Errorf("symbols = %q\nwant      %q", got, tc.want)
			}
		})
	}
}

// TestC_HeaderLooseAtTheTop is reduced from CPython's refcount.h, where the
// pieces of the header are children of the file itself, with no ERROR around them.
func TestC_HeaderLooseAtTheTop(t *testing.T) {
	src := "static inline void Py_SET_REFCNT(PyObject *ob, Py_ssize_t refcnt) {\n    assert(refcnt >= 0);\n#if (defined(Py_LIMITED_API) && Py_LIMITED_API+0 >= _Py_PACK_VERSION(3, 13)) \\\n    || defined(_Py_OPAQUE_PYOBJECT)\n{\n#if SIZEOF_VOID_P > 4\n    /* If an object has been freed, it will have a negative full refcnt"
	if got := cSymbols(t, src); !slices.Contains(got, "function Py_SET_REFCNT 1-7") {
		t.Errorf("symbols = %q, want the function among them", got)
	}
}

func TestFunctionEnd(t *testing.T) {
	for src, want := range map[string]int{
		"int f(void)\n{\n}\nint g;":       15,
		"int f(void)\n{\n} /* f */\n":     15,
		"int f(void)\n{\n} // f\n":        15,
		"int f(void)\n{\n}\r\n":           15,
		"int f(void)\n{\n}":               15,
		"struct s {\n};\n":                -1,
		"#define M do {\\\n} while (0)\n": -1,
		"#define M {\\\n}  \\\nint a;\n":  -1,
		"int f(void)\n{\n  }\n":           -1,
	} {
		if got := functionEnd([]byte(src)); got != want {
			t.Errorf("functionEnd(%q) = %d, want %d", src, got, want)
		}
	}
}

func TestStartsAtFileScope(t *testing.T) {
	for src, want := range map[string]bool{
		"\nint g;":   true,
		" x\nint g;": true,
		"\n\n#if A \\\n  B\n/* g\n   h */\n  // i\nint g;": true,
		"\n#endif\n\treturn a;\n}\n":                       false,
		"\n  return a;\n}\n":                               false,
		"\n}\n":                                            false,
		"\n// i\n  a++;\n}\n":                              false,
		"":                                                 false,
	} {
		if got := startsAtFileScope([]byte(src)); got != want {
			t.Errorf("startsAtFileScope(%q) = %v", src, got)
		}
	}
}

// TestC_StartOfARecoveredHeader: an edit by symbol replaces a function from its
// first byte, so a header the parser broke up has to be whole, and only itself.
func TestC_StartOfARecoveredHeader(t *testing.T) {
	const body = "\n{\n#ifdef X\n    if (a > 1) {\n#else\n    if (a) {\n#endif\n        a = 2;\n    }\n    return 0;\n}\n"
	for _, tt := range []struct{ before, header string }{
		{"", "int f(int a)"},
		{"", "EXPORT void NOTHROW *\nf(int a)"},
		{"", "EXPORT void\nNOTHROW *\nf(int a)"},
		{"", "void __init f(int a)"},
		{"", "static int /* why; so */ f(int a)"},
		{"", "static int /* why */\nf(int a)"},
		{"#if A\n#endif\n\n", "static int\nf(int a)"},
		{"// a\n#if A\n#endif\n/*\n * f\n */\n", "static int\nf(int a)"},
		{"int z; /* z */\n", "static int\nf(int a)"},
		{"#define N 3 /* n */\n", "static int\nf(int a)"},
		{"#define M \\\r\n    B\r\n", "static int\nf(int a)"},
		{"", "extern \"C\" int f(int a)"},
		{"int z; ", "static int f(int a)"},
		{"/* z */ ", "static int f(int a)"},
		{"int z\n; ", "static int\nf(int a)"},
		{"#include <a/b.h>\n", "static int\nf(int a)"},
		{"#if A || \\\n    B\n#endif\n", "static int\nf(int a)"},
		{"#define M \\\n    B\n", "static int\nf(int a)"},
		{"// about f\n", "static int\nf(int a)"},
		{"/* about f */\n", "static int\nf(int a)"},
	} {
		src := tt.before + tt.header + body
		nodes, _, err := NewC().Extract(context.Background(), "a.c", []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(nodes, func(n topology.Node) bool { return n.Name == "f" })
		if i < 0 {
			t.Errorf("%q: f is missing", tt.before+tt.header)
			continue
		}
		f, col := nodes[i], len(tt.before)-1-strings.LastIndex(tt.before, "\n")
		if got, want := src[f.StartByte:f.EndByte], strings.TrimSpace(tt.header+body); got != want || f.StartCol != col || f.StartLine != 1+strings.Count(tt.before, "\n") {
			t.Errorf("f starts at %d:%d and is\n%s\nwant column %d and\n%s", f.StartLine, f.StartCol, got, col, want)
		}
		if want := strings.HasPrefix(tt.before, "/"); want != (f.DocEndByte > f.DocStartByte) {
			t.Errorf("%q: doc comment found = %v", tt.before+tt.header, !want)
		}
		if want := strings.ReplaceAll(tt.header, "\n", " "); f.Signature != want {
			t.Errorf("signature = %q, want %q", f.Signature, want)
		}
	}
}

// TestC_MacroBodyIsNotAFunction is reduced from macOS's pthread.h: beside an
// error, the pieces of a macro and its braces are loose tokens too.
func TestC_MacroBodyIsNotAFunction(t *testing.T) {
	src := "__BEGIN_DECLS\n/*\n */\n#define pthread_cleanup_push(func, val) \\\n   { \\"
	if got := cSymbols(t, src); len(got) != 0 {
		t.Errorf("symbols = %q, want none", got)
	}
}

// TestC_CallsOfARecoveredFunction: the function whose body the parser broke up
// still owns the calls in it, and the next function owns its own.
func TestC_CallsOfARecoveredFunction(t *testing.T) {
	src := "static void log1(void) {}\nstatic int first(int a)\n{\n#ifdef X\n    if (a > 1) {\n#else\n    if (a) {\n#endif\n        log1();\n    }\n    return a;\n}\n\nint second(void)\n{\n    return first(1);\n}\n"
	wantCalls(t, NewC(), "a.c", src, "first@2->log1@1", "second@14->first@2")
}

func TestC_PrototypesAndFunctionPointers(t *testing.T) {
	got := cSymbols(t, "char *name(void);\nint **table(int n);\nint (*hook)(void);\nstatic int count;\nvoid (*signal(int sig, void (*fn)(int)))(int);\nint (*get_hook(void))(int);\nint (*(*picker)(void))(int);\nAPI void (lua_close) (lua_State *L);\nAPI int (luaL_ref) (lua_State *L, int t) {\n  return 1;\n}\n")
	want := []string{"variable hook 3-3", "variable count 4-4", "variable picker 7-7", "function luaL_ref 9-11", "function name 1-1", "function table 2-2", "function signal 5-5", "function get_hook 6-6", "function lua_close 8-8"}
	if !slices.Equal(got, want) {
		t.Errorf("symbols = %q, want %q", got, want)
	}
}

// TestC_ReservedWordIsNotAName: a macro that hides an opening brace makes the
// grammar read `else if (…) {` as the definition of a function called if.
func TestC_ReservedWordIsNotAName(t *testing.T) {
	src := "int f(int a)\n{\n    BEGIN\n    if (a) { a = 1; }\n    END }\n    else if (a > 2) {\n        a = 3;\n    }\n    return a;\n}\nint g(void) { return 1; }\n"
	for _, s := range cSymbols(t, src) {
		for _, bad := range []topology.NodeKind{topology.KindFunction, topology.KindVariable} {
			if s == string(bad)+" if 6-8" {
				t.Errorf("a statement was recorded as a symbol: %q", s)
			}
		}
	}
	if got := cSymbols(t, src); !slices.Contains(got, "function g 11-11") {
		t.Errorf("symbols = %q, want g among them", got)
	}
}
