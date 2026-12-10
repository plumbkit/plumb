package treesitter

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// pySyms renders a file's symbols as "kind name qualified" lines.
func pySyms(t *testing.T, src string) string {
	t.Helper()
	nodes, _, err := NewPython().Extract(context.Background(), "x.py", []byte(src))
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	var b strings.Builder
	for _, n := range nodes {
		b.WriteString(string(n.Kind) + " " + n.Name + " " + n.Qualified + "\n")
	}
	return b.String()
}

// One stray "(" in a function turns the rest of the file into loose tokens
// under gotreesitter 0.59: def/class keywords and names with no definition
// nodes. They are recovered, methods under their class.
func TestPython_RecoversDefinitionsFromLooseTokens(t *testing.T) {
	got := pySyms(t, `import os


def read_line(stream, echo):
    try:
        stream.write(prompt)
    except UnicodeEncodeError:
        prompt = prompt.encode(stream.encoding, 'replace')
(
        stream.write(prompt)
    stream.flush()
    if echo:
        return read_echo(stream)
    return stream.readline()


def read_echo(stream):
    """Read with echo."""
    editor = LineEditor(stream)
    return editor.readline()


class LineEditor:
    """Edits a line."""

    def __init__(self, stream):
        self.stream = stream

    def refresh(self):
        self.stream.flush()


def after_editor():
    return 1
`)
	for _, want := range []string{
		"function read_echo read_echo", "class LineEditor LineEditor", "method __init__ LineEditor.__init__", "method refresh LineEditor.refresh",
		"function after_editor after_editor", // dedented: the recovered class has ended
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

// A stray "(" after an else: inside a class cuts the methods under it from
// the class body: they come back as typed definitions at module level, and
// are adopted by the class indented less than them.
func TestPython_AdoptsMethodsCutFromTheirClass(t *testing.T) {
	got := pySyms(t, `import sys


class Transport:
    def close(self):
        pass

    if sys.platform == 'win32':
        def kill(self):
            pass
    else:
(
        def send_signal(self, sig):
            pass

        def terminate(self):
            self.send_signal(15)
`)
	for _, want := range []string{"method send_signal Transport.send_signal", "method terminate Transport.terminate"} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

// The recovery takes only tokens the parser lexed as code: a def inside a
// string is not a definition, and an indented def under a module-level if is
// a function, not a method of the class above it.
func TestPython_RecoveryInventsNothing(t *testing.T) {
	got := pySyms(t, `class Base:
    pass

if True:
    def helper():
        pass

DOC = """
def not_a_function():
    pass
"""
(
x = 1
`)
	if strings.Contains(got, "not_a_function") {
		t.Errorf("a def inside a string was recovered:\n%s", got)
	}
	if !strings.Contains(got, "function helper helper\n") {
		t.Errorf("a def under a module-level if must stay a function:\n%s", got)
	}
}

// A call left open swallows the rest of its class into an ERROR inside the
// assignment. The walk descends there, and visits loose and typed definitions
// in file order, so close stays Frame's although Window's header comes later
// in the same ERROR.
func TestPython_RecoversInsideAnAssignmentInFileOrder(t *testing.T) {
	got := pySyms(t, `class Frame:
    def __init__(self, parent):
        self.parent = parent
        self.button = Button(
                self, text='Close', command=self.close, takefocus=False)
(
        self.frame.pack(side='top', expand=True, fill='both')
        self.button.pack(side='bottom')

    def close(self, event=None):
        """Close the frame."""
        self.parent.destroy()


class Window(Toplevel):
    "A simple window."

    def __init__(self, parent, title):
        self.title = title

    def show(self):
        self.parent.wait()
`)
	for _, want := range []string{"method close Frame.close", "class Window Window", "method show Window.show"} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

func TestStartsLine(t *testing.T) {
	src := []byte("x = 1\n    def a():\nasync def b():\nvalue = 1 def c():\n  async  class D:\n")
	for _, tc := range []struct {
		word, kw string
		want     bool
	}{
		{"def a", "def", true},
		{"def b", "def", true},  // after async
		{"def c", "def", false}, // mid-line: not a statement start
		{"class D", "class", false},
	} {
		if got := startsLine(src, bytes.Index(src, []byte(tc.word)), tc.kw); got != tc.want {
			t.Errorf("%q: got %v, want %v", tc.word, got, tc.want)
		}
	}
}

// A stray "(" in one method's body swallows the next method into that body's
// ERROR. Indentation decides: a def dedented to the method's own column is
// the class's next method; one indented under the method is its local, named
// as the clean parse names it (A.m.local), never a method of A.
func TestPython_RecoveryOwnershipFollowsIndentation(t *testing.T) {
	got := pySyms(t, `class A:
    def m(self):
        x = f(1,
(
        def local():
            pass
        return x

    def n(self):
        pass
`)
	if !strings.Contains(got, "method n A.n\n") {
		t.Errorf("the sibling method was not recovered under its class:\n%s", got)
	}
	if !strings.Contains(got, "function local A.m.local\n") {
		t.Errorf("a def indented under a method must be its local:\n%s", got)
	}
}

// A method's node can end before the error while the source still continues
// its body: only a parsed statement dedented to the method's column ends it,
// never the stray token. local stays the method's, so it is not a method of
// A; a parsed statement at the method's column (the if) does end close, so
// send_signal after it is A's.
func TestPython_RecoveryDedentNeedsAParsedStatement(t *testing.T) {
	got := pySyms(t, `class A:
    def m(self):
        x = 1
(
        def local():
            pass
`)
	if strings.Contains(got, "method local") {
		t.Errorf("a def indented under a method was made a method of the class:\n%s", got)
	}
	got = pySyms(t, `class A:
    def close(self):
        pass

    if True:
        def kill(self):
            pass
    else:
(
        def send_signal(self):
            pass
`)
	if !strings.Contains(got, "method send_signal A.send_signal\n") {
		t.Errorf("the if did not end close:\n%s", got)
	}
}

// Neither the stray token nor a comment ends a scope. A "(" at column 0 can
// open a parenthesised expression statement that holds the error, and a
// comment may sit at any column; a method after either stays its class's.
func TestPython_RecoveryIgnoresErrorStatementsAndComments(t *testing.T) {
	for name, src := range map[string]string{
		"error statement": `class Sniffer:
    def sniff(self, sample):
        dialect.delimiter = delimiter
(
        dialect.quotechar = quotechar
        return dialect

    def guess(self, data):
        pass
`,
		"comment": `class Sniffer:
    def sniff(self):
        pass
(
# a comment at column 0
    def guess(self):
        pass
`,
	} {
		if got := pySyms(t, src); !strings.Contains(got, "method guess Sniffer.guess\n") {
			t.Errorf("%s: guess is not Sniffer's:\n%s", name, got)
		}
	}
}

// A parsed statement at module level ends every class above it: a def the
// error recovery leaves indented after one belongs to no class.
func TestPython_ModuleStatementEndsTheClass(t *testing.T) {
	got := pySyms(t, `class Base:
    def m(self):
        pass

VALUE = 1
(
    def helper(self):
        pass
`)
	if !strings.Contains(got, "function helper helper\n") {
		t.Errorf("helper was adopted across a module-level statement:\n%s", got)
	}
}

// Every statement at column 0 ends the recovered class scope above it, so the
// def after it is a module function, whether the parser formed the statement
// (closeByStatement) or left its keyword loose (dedentAt). In this shape only
// elif, else, except and finally reach the loose path, so only their rows pin
// pyDedentKeywords; the other rows pin the behaviour.
func TestPython_RecoveryEveryDedentKeywordEndsTheScope(t *testing.T) {
	for kw, line := range map[string]string{
		"if": "if x:", "elif": "elif x:", "else": "else:", "for": "for a in b:", "while": "while x:",
		"try": "try:", "except": "except E:", "finally": "finally:", "with": "with x:",
		"return": "return x", "import": "import os", "from": "from a import b", "raise": "raise E",
		"pass": "pass", "break": "break", "continue": "continue", "global": "global g",
		"nonlocal": "nonlocal n", "assert": "assert x", "del": "del x", "@": "@dec",
	} {
		src := "x = (\nclass C:\n    def m(self):\n        pass\n" + line + "\n    def h(self):\n        pass\n"
		if got := pySyms(t, src); !strings.Contains(got, "function h h\n") {
			t.Errorf("%s: %q did not end class C:\n%s", kw, line, got)
		}
	}
	// The control: with no statement between, h stays C's.
	if got := pySyms(t, "x = (\nclass C:\n    def m(self):\n        pass\n    def h(self):\n        pass\n"); !strings.Contains(got, "method h C.h\n") {
		t.Errorf("control: h is not C's:\n%s", got)
	}
}

// Review of #781: each case below gave a wrong owner, or a symbol the clean
// file does not have, before the rule it names.
func TestPython_RecoveryScopes(t *testing.T) {
	for _, tc := range []struct {
		name, src   string
		want, never []string
	}{
		{
			// A module-level `if` above the stray token, left whole under the
			// ERROR, is not in the class above it: its defs stay functions.
			name:  "a column-0 if under the error ends the class",
			src:   "class C:\n    def m(self):\n        pass\n\nif X:\n    def f(): pass\n(\nelse:\n    def f(): pass\n",
			want:  []string{"method m C.m", "function f f"},
			never: []string{"method f C.f"},
		},
		{
			name:  "a column-0 for under the error ends the class",
			src:   "class C:\n    def m(self):\n        pass\n\nfor a in b:\n    def f(): pass\n(\nelse:\n    def f(): pass\n",
			want:  []string{"method m C.m", "function f f"},
			never: []string{"method f C.f"},
		},
		{
			name:  "a class in a column-0 if is not nested in the class above",
			src:   "class C:\n    def m(self):\n        pass\n\nif X:\n    class D:\n        def f(self): pass\n(\nelse:\n    pass\n",
			want:  []string{"class D D", "method f D.f"},
			never: []string{"class D C.D", "method f C.D.f"},
		},
		{
			name:  "a column-0 if under the error ends the function",
			src:   "def outer():\n    pass\n\nif X:\n    def f(): pass\n(\nelse:\n    def g(): pass\n",
			want:  []string{"function f f"},
			never: []string{"function f outer.f"},
		},
		{
			// Cut loose inside an `if` of a class body, a def is still the
			// class's method, as the clean parse has it.
			name:  "an orphan inside a loose if is adopted",
			src:   "class C:\n    def m(self):\n        pass\n(\n    if X:\n        def f(self): pass\n    def n(self): pass\n",
			want:  []string{"method f C.f", "method n C.n"},
			never: []string{"function f f"},
		},
		{
			// A def keyword the parser lexed mid-line (`y = 1; def g()`) is not
			// a definition: only one that begins its line is recovered.
			name:  "def mid-line is not recovered",
			src:   "class A:\n    def m(self):\n        x = (\n    y = 1; def g(): pass\n    def n(self): pass\n",
			want:  []string{"method n A.n"},
			never: []string{"method g A.g", "function g g"},
		},
		{
			// A definition cut out of its parent is named under the scope still
			// open above it, and so is everything nested in it.
			name: "orphans are qualified under the open scope",
			src: `def read_line(stream):
    try:
        stream.write(1)
    except ValueError:
        x = 1
(
        stream.write(2)
    return stream.readline()


class Editor:
    class Inner:
        def i(self):
            pass

    async def am(self):
        pass
`,
			want: []string{"class Inner Editor.Inner", "method i Editor.Inner.i", "method am Editor.am"},
		},
		{
			// A function's local cut from its body keeps the function's name.
			name: "a local stays the function's",
			src: `def read_line(stream):
    try:
        stream.write(1)
    except ValueError:
        x = 1
(
        stream.write(2)
    return stream.readline()


def outer(graph):
    def visit(v):
        return v
    return visit(graph)


def caller():
    return visit(1)
`,
			want:  []string{"function visit outer.visit"},
			never: []string{"function visit visit"},
		},
		{
			// A loose `if` at module level ends the recovered class above it.
			name: "a loose statement keyword dedents",
			src: `import os


def read_line(stream, echo):
    try:
        stream.write(prompt)
    except UnicodeEncodeError:
        prompt = prompt.encode(stream.encoding, 'replace')
(
        stream.write(prompt)
    stream.flush()
    if echo:
        return read_echo(stream)
    return stream.readline()



class LineEditor:
    def refresh(self):
        self.stream.flush()

if True:
    def guarded():
        pass
`,
			want:  []string{"function guarded guarded"},
			never: []string{"LineEditor.guarded"},
		},
		{
			// A recovered def opens a function scope: its locals are its own.
			name: "a recovered def owns its locals",
			src: `import os


def read_line(stream, echo):
    try:
        stream.write(prompt)
    except UnicodeEncodeError:
        prompt = prompt.encode(stream.encoding, 'replace')
(
        stream.write(prompt)
    stream.flush()
    if echo:
        return read_echo(stream)
    return stream.readline()



def outer(graph):
    def visit(v):
        return v
    return visit(graph)


def caller():
    return 1
`,
			want:  []string{"function visit outer.visit"},
			never: []string{"function visit visit"},
		},
		{
			// `async def` stands at its line's indentation, not at `def`'s column.
			name: "async def takes the line's indentation",
			src: `import os


def read_line(stream, echo):
    try:
        stream.write(prompt)
    except UnicodeEncodeError:
        prompt = prompt.encode(stream.encoding, 'replace')
(
        stream.write(prompt)
    stream.flush()
    if echo:
        return read_echo(stream)
    return stream.readline()



class LineEditor:
    class Inner:
        def i(self):
            pass

    async def am(self):
        pass
`,
			want:  []string{"method am LineEditor.am"},
			never: []string{"Inner.i.am"},
		},
		{
			// A name on the next line is not the keyword's: nothing is invented.
			name: "the name must share the keyword's line",
			src: `(
                value = compute(a, b)
                if value is not None:
    def
press(self, event):
`,
			never: []string{"press"},
		},
		{
			// Nor is a name the next node holds on a later line (review of
			// #781: `def`, then `foo bar` below, named a function foo).
			name:  "the next node's name on a later line",
			src:   "(\n    def\n    foo bar\n",
			never: []string{"foo"},
		},
		{
			name:  "bare keywords above assignments",
			src:   "def\nfoo = 3\nclass\n\nBar = 4\n",
			never: []string{"function foo", "class Bar"},
		},
		{
			// A keyword whose name begins the next ERROR is still named.
			name: "the name in the next error",
			src: `(
                value = compute(a, b)
                if value is not None:
    def press(self, event):
`,
			want: []string{"function press press"},
		},
		{
			// A class the recovery cannot name opens a scope nothing is placed
			// under: its methods are not made module functions.
			name: "an unnamed class keeps its body",
			src: `(
        self.check(cached((1.0,)), "(1,)")
        self.check(cached(T((1.0,))), "(1,)")

        class _:
            def __init__(self, arg):
                pass
`,
			never: []string{"__init__"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := pySyms(t, tc.src)
			for _, w := range tc.want {
				if !strings.Contains(got, w+"\n") {
					t.Errorf("missing %q in:\n%s", w, got)
				}
			}
			for _, n := range tc.never {
				if strings.Contains(got, n) {
					t.Errorf("unexpected %q in:\n%s", n, got)
				}
			}
		})
	}
}
