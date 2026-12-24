package treesitter

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/topology"
)

// callsOf extracts src and lists its call edges as "caller@line->callee@line",
// with a trailing "?" on an ambiguous one. Lines, not names, identify the ends:
// the point of these tests is which of several same-named callables is meant.
func callsOf(t *testing.T, x topology.Extractor, file, src string) []string {
	t.Helper()
	nodes, edges, err := x.Extract(context.Background(), file, []byte(src))
	if err != nil {
		t.Fatalf("extract %s: %v", file, err)
	}
	var out []string
	for _, e := range edges {
		if e.Kind != topology.EdgeCalls {
			continue
		}
		mark := ""
		switch {
		case e.Source == "heuristic-ambiguous" && e.Confidence == 0.5:
			mark = "?"
		case e.Source != "heuristic" || e.Confidence != 0.8:
			t.Errorf("edge %+v: confidence and source disagree", e)
		}
		from, to := nodes[e.FromID], nodes[e.ToID]
		out = append(out, fmt.Sprintf("%s@%d->%s@%d%s", from.Name, from.StartLine, to.Name, to.StartLine, mark))
	}
	slices.Sort(out)
	return out
}

func wantCalls(t *testing.T, x topology.Extractor, file, src string, want ...string) {
	t.Helper()
	slices.Sort(want)
	if got := callsOf(t, x, file, src); !slices.Equal(got, want) {
		t.Errorf("calls = %q\nwant    %q\n%s", got, want, src)
	}
}

// TestCalls_TwoTypesShareMethodNames is the property every object language needs:
// with two types in one file that both declare run and go, A.run reaches A.go,
// and B.run (which calls stop) reaches B.stop and nothing of A's.
func TestCalls_TwoTypesShareMethodNames(t *testing.T) {
	cases := []struct {
		name string
		x    topology.Extractor
		file string
		src  string
		want []string
	}{
		{"python", NewPython(), "a.py", "class A:\n    def run(self):\n        self.go()\n    def go(self):\n        pass\nclass B:\n    def run(self):\n        self.stop()\n    def go(self):\n        pass\n    def stop(self):\n        pass\n", []string{"run@2->go@4", "run@7->stop@11"}},
		{"swift", NewSwift(), "a.swift", "class A {\n  func run() { go() }\n  func go() {}\n}\nclass B {\n  func run() { stop() }\n  func go() {}\n  func stop() {}\n}\n", nil},
		{"typescript", NewTypeScript(), "a.ts", "class A {\n  run() { this.go() }\n  go() {}\n}\nclass B {\n  run() { this.stop() }\n  go() {}\n  stop() {}\n}\n", nil},
		{"javascript", NewJavaScript(), "a.js", "class A {\n  run() { this.go() }\n  go() {}\n}\nclass B {\n  run() { this.stop() }\n  go() {}\n  stop() {}\n}\n", nil},
		{"java", NewJava(), "A.java", "class A {\n  void run() { go(); }\n  void go() {}\n}\nclass B {\n  void run() { stop(); }\n  void go() {}\n  void stop() {}\n}\n", nil},
		{"kotlin", NewKotlin(), "a.kt", "class A {\n  fun run() { go() }\n  fun go() {}\n}\nclass B {\n  fun run() { stop() }\n  fun go() {}\n  fun stop() {}\n}\n", nil},
		{"csharp", NewCSharp(), "a.cs", "class A {\n  void run() { go(); }\n  void go() {}\n}\nclass B {\n  void run() { stop(); }\n  void go() {}\n  void stop() {}\n}\n", nil},
		{"cpp", NewCpp(), "a.cpp", "class A {\n  void run() { go(); }\n  void go() {}\n};\nclass B {\n  void run() { stop(); }\n  void go() {}\n  void stop() {}\n};\n", nil},
		{"scala", NewScala(), "a.scala", "class A {\n  def run() = { go() }\n  def go() = {}\n}\nclass B {\n  def run() = { stop() }\n  def go() = {}\n  def stop() = {}\n}\n", nil},
		{"dart", NewDart(), "a.dart", "class A {\n  void run() { this.go(); }\n  void go() {}\n}\nclass B {\n  void run() { stop(); }\n  void go() {}\n  void stop() {}\n}\n", nil},
		{"zig", NewZig(), "a.zig", "const A = struct {\n  fn run(self: A) void { self.go(); }\n  fn go(self: A) void { _ = self; }\n};\nconst B = struct {\n  fn run(self: B) void { self.stop(); }\n  fn go(self: B) void { _ = self; }\n  fn stop(self: B) void { _ = self; }\n};\n", nil},
		{"rust", NewRust(), "a.rs", "struct A; struct B;\nimpl A {\n  fn run(&self) { self.go(); }\n  fn go(&self) {}\n}\nimpl B {\n  fn run(&self) { self.stop(); }\n  fn go(&self) {}\n  fn stop(&self) {}\n}\n", []string{"run@3->go@4", "run@7->stop@9"}},
		{"php", NewPHP(), "a.php", "<?php\nclass A {\n  function run() { $this->go(); }\n  function go() {}\n}\nclass B {\n  function run() { $this->stop(); }\n  function go() {}\n  function stop() {}\n}\n", []string{"run@3->go@4", "run@7->stop@9"}},
		{"ruby", NewRuby(), "a.rb", "class A\n  def run\n    self.go()\n  end\n  def go\n  end\nend\nclass B\n  def run\n    self.stop()\n  end\n  def go\n  end\n  def stop\n  end\nend\n", []string{"run@2->go@5", "run@9->stop@14"}},
		{"objc", NewObjC(), "a.m", "@implementation A\n- (void)run { [self go]; }\n- (void)go {}\n@end\n@implementation B\n- (void)run { [self stop]; }\n- (void)go {}\n- (void)stop {}\n@end\n", []string{"run@2->go@3", "run@6->stop@8"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.want == nil { // the brace languages share one layout
				tc.want = []string{"run@2->go@3", "run@6->stop@8"}
			}
			wantCalls(t, tc.x, tc.file, tc.src, tc.want...)
		})
	}
}

// TestCalls_WhatTheCallIsWrittenOn covers the rules of callLinker.resolve, each
// in a language where it matters.
func TestCalls_WhatTheCallIsWrittenOn(t *testing.T) {
	py, ts, rs, java := NewPython(), NewTypeScript(), NewRust(), NewJava()
	cases := []struct {
		name string
		x    topology.Extractor
		file string
		src  string
		want []string
	}{
		{"a bare Python name is never a method", py, "a.py", "class A:\n    def open(self): pass\n    def run(self):\n        open('x')\n", nil},
		{"a bare Python name is the free function", py, "a.py", "class A:\n    def go(self): pass\n    def run(self):\n        go()\ndef go(): pass\n", []string{"run@3->go@5"}},
		{"a nested function shadows the module's", py, "a.py", "def go(): pass\ndef run():\n    def go(): pass\n    go()\n", []string{"run@2->go@3"}},
		{"a type name picks its own method", py, "a.py", "class A:\n    def go(): pass\nclass B:\n    def go(): pass\ndef run():\n    B.go()\n", []string{"run@5->go@4"}},
		{"another file's type answers nothing here", py, "a.py", "class A:\n    def parse(self): pass\ndef run():\n    Json.parse('x')\n", nil},
		{"an unknown value may be any of them", py, "a.py", "class A:\n    def go(self): pass\nclass B:\n    def go(self): pass\ndef run(x):\n    x.go()\n", []string{"run@5->go@2?"}},
		{"an unknown value and one candidate", py, "a.py", "class A:\n    def go(self): pass\ndef run(x):\n    x.go()\n", []string{"run@3->go@2"}},
		{"a value has no free functions", py, "a.py", "def get(): pass\ndef run(x):\n    x.get()\n", nil},
		{"super is another type's", py, "a.py", "class A:\n    def go(self): pass\nclass B(A):\n    def go(self):\n        super().go()\n", []string{"go@4->go@2"}},
		{"super, with two types it could be", py, "a.py", "class A:\n    def go(self): pass\nclass X:\n    def go(self): pass\nclass B(A):\n    def go(self):\n        super().go()\n", []string{"go@6->go@2?"}},
		{"C++: three types in a row", NewCpp(), "a.cpp", "struct A {\n  void run() { go(); }\n  void go() {}\n};\nstruct B {\n  void run() { go(); }\n  void go() {}\n};\nstruct C {\n  void run() { go(); }\n  void go() {}\n};\n", []string{"run@10->go@11", "run@2->go@3", "run@6->go@7"}},
		{"self reaches an inherited method, not certainly", py, "a.py", "class A:\n    def go(self): pass\nclass B(A):\n    def run(self):\n        self.go()\n", []string{"run@4->go@2?"}},
		{"recursion is not an edge", py, "a.py", "def go():\n    go()\n", nil},
		{"a certain call settles an ambiguous one", py, "a.py", "class A:\n    def go(self): pass\n    def run(self, x):\n        x.go()\n        self.go()\nclass B:\n    def go(self): pass\n", []string{"run@3->go@2"}},

		{"a method taken off its object", ts, "a.ts", "class C {\n  push() {}\n}\nfunction gen(ctx) {\n  const { push } = ctx\n  push()\n}\n", []string{"gen@4->push@2?"}},
		{"a static method inherited by a declared type", java, "A.java", "class Base {\n  static void go() {}\n}\nclass Sub extends Base {}\nclass C {\n  void run() { Sub.go(); }\n}\n", []string{"run@6->go@2?"}},

		{"Rust: another type's new", rs, "a.rs", "struct A;\nimpl A {\n  fn new() -> A { A }\n}\nfn run() { Vec::new(); }\n", nil},
		{"Rust: Self is the impl's type", rs, "a.rs", "struct A; struct B;\nimpl A {\n  fn new() -> A { A }\n}\nimpl B {\n  fn new() -> B { B }\n  fn run() { Self::new(); }\n}\n", []string{"run@7->new@6"}},
		{"Rust: a path to a free function", rs, "a.rs", "fn go() {}\nmod m {\n  fn run() { super::go(); }\n}\n", []string{"run@3->go@1"}},

		{"Rust: through this file's modules", rs, "a.rs", "mod helpers {\n  pub fn parse() {}\n  pub mod deep {\n    pub fn go() {}\n  }\n}\nfn go() {}\nfn run() {\n  helpers::parse();\n  helpers::deep::go();\n}\n", []string{"run@8->parse@2", "run@8->go@4"}},
		{"Rust: another crate's module", rs, "a.rs", "mod helpers {\n  pub fn parse() {}\n}\nfn run() { json::parse(); }\n", nil},
		{"Rust: type arguments", rs, "a.rs", "struct Box1<T>(T);\nimpl<T> Box1<T> {\n  fn create() {}\n}\nfn run() { Box1::<Vec<u8>>::create(); }\n", []string{"run@5->create@3"}},
		{"TypeScript: through a namespace", ts, "a.ts", "namespace NS {\n  export function f() {}\n}\nfunction use() { NS.f() }\n", []string{"use@4->f@2"}},
		{"C++: type arguments", NewCpp(), "a.cpp", "template <class T> struct Box {\n  static void create() {}\n};\nvoid run() { Box<std::string>::create(); }\n", []string{"run@4->create@2"}},
		{"a value named in capitals", py, "a.py", "class Cart:\n    def add(self): pass\nCART = Cart()\ndef run():\n    CART.add()\n", []string{"run@4->add@2"}},
		{"Kotlin: a companion's function is its class's", NewKotlin(), "a.kt", "class Cart {\n  companion object {\n    fun make() {}\n  }\n  fun again() { make() }\n}\nclass Other {\n  fun make() {}\n}\nfun run() { Cart.make() }\n", []string{"again@5->make@3", "run@10->make@3"}},
		{"Kotlin: an extension function is called on a value", NewKotlin(), "a.kt", "fun Char.code2(): Int = 1\nfun run(c: Char) {\n  c.code2()\n}\n", []string{"run@2->code2@1"}},
		{"Scala: one capital letter is a value", NewScala(), "a.scala", "trait Rep {\n  def tab() = {}\n}\nobject O {\n  def run(R: Rep) = { R.tab() }\n}\n", []string{"run@5->tab@2"}},
		{"Elixir: another module's function", NewElixir(), "a.ex", "defmodule A do\n  def trim(x), do: x\n  def run(x), do: String.trim(x)\nend\n", nil},
		{"Elixir: its own", NewElixir(), "a.ex", "defmodule A do\n  def trim(x), do: x\n  def run(x), do: trim(x)\nend\n", []string{"run@3->trim@2"}},
		{"Lua: another table's function", NewLua(), "a.lua", "local M = {}\nfunction M.warn() end\nfunction M.run()\n  health.warn()\n  M.warn()\nend\n", []string{"run@3->warn@2"}},
		{"Elixir: a bare name is not another module's", NewElixir(), "a.ex", "defmodule A do\n  def trim(x), do: x\nend\ndefmodule B do\n  def run(x), do: trim(x)\nend\n", nil},
		{"Lua: the table of globals", NewLua(), "a.lua", "function warn() end\nfunction run()\n  _G.warn()\nend\n", []string{"run@2->warn@1"}},
		{"optional chaining on this", ts, "a.ts", "class A {\n  go() {}\n}\nclass B {\n  run() { this?.go() }\n  go() {}\n}\n", []string{"run@5->go@6"}},
		{"a test method is a method", py, "a.py", "class A:\n    def test_go(self): pass\ndef run():\n    test_go()\n", nil},
		{"Swift: the innermost of two same-named functions", NewSwift(), "a.swift", "func go() {\n  func go() { stop() }\n}\nfunc stop() {}\n", []string{"go@2->stop@4"}},
		{"Scala: a curried call whose argument repeats the name", NewScala(), "a.scala", "object Bb {\n  def go(x: Int)(y: Int) = x\n}\nobject Aa {\n  def go(x: Int)(y: Int) = x\n}\nobject Cc {\n  def run(z: Z) = { Aa.go(Dd.go)(2) }\n}\n", []string{"run@8->go@5"}},
		{"C++: the definition, not the declaration", NewCpp(), "a.cpp", "struct A {\n  void go();\n};\nvoid A::go() {}\nvoid run(A a) {\n  a.go();\n}\n", []string{"run@5->go@4?"}},
		{"Swift: a broken file that lost an extension's header", NewSwift(), "a.swift", brokenSwift, []string{"seekBackward@33->seekForward@23"}},
		{"Ruby: an implicit self", NewRuby(), "a.rb", "class A\n  def go(x)\n  end\n  def run\n    go(1)\n  end\nend\nclass B\n  def go(x)\n  end\nend\n", []string{"run@4->go@2"}},
		{"C++: another namespace's function", NewCpp(), "a.cpp", "struct A {\n  void swap() {}\n};\nvoid run() {\n  std::swap(1, 2);\n}\n", nil},
		{"Dart: calls on a receiver", NewDart(), "a.dart", "class A {\n  void go() {}\n}\nclass B {\n  void go() {}\n}\nvoid run(x) {\n  A.go();\n}\nvoid any(x) {\n  x?.b.go();\n}\nvoid cas(x) {\n  x..go();\n}\n", []string{"any@10->go@2?", "cas@13->go@2?", "run@7->go@2"}},
		{"Objective-C: a category is its class", NewObjC(), "a.m", "@implementation A\n- (void)go {}\n@end\n@implementation A (More)\n- (void)run { [self go]; }\n@end\n@implementation B\n- (void)go {}\n@end\n", []string{"run@5->go@2"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { wantCalls(t, tc.x, tc.file, tc.src, tc.want...) })
	}
}

// TestCalls_ManyNamesakes: generated code repeats method names thousands of
// times, so the work per call may not grow with the number of namesakes.
func TestCalls_ManyNamesakes(t *testing.T) {
	extract := func(n int) time.Duration {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "class C%d { void run(){ go(); o.run(); Zed.go(); super.go(); } void go(){} }\n", i)
		}
		best := time.Hour
		for range 3 {
			start := time.Now()
			if _, _, err := NewJava().Extract(context.Background(), "A.java", []byte(b.String())); err != nil {
				t.Fatal(err)
			}
			best = min(best, time.Since(start))
		}
		return best
	}
	extract(10) // decode the grammar
	small, large := extract(500), extract(4000)
	// Eight times the input: linear work takes about 8 times as long, quadratic 64.
	if large > 30*small {
		t.Errorf("500 classes took %v and 4000 took %v: the cost of a call grows with its namesakes", small, large)
	}
}

// brokenSwift is reduced from swift-collections: its errors leave the second
// extension's methods without the extension.
const brokenSwift = `extension Rope {
  func a(after i: inout Index) {
  }
  func b(before i: inout Index) {
    if let leaf = unsafe i._leaf {
      let done = unsafe leaf.read {
      }
    }
    let success = root.formPredecessor(of: &i)
    while slot < c.count {
      if preferEnd ? d >= distance : d > distance {
      }
    }
  }
  ) -> Bool {
    while slot >= 0 {
      if preferEnd ? d > distance : d >= distance {
      }
    }
  }
}
extension Rope.Node {
  func seekForward() -> Bool {
    if height == 0 {
      let r = unsafe readLeaf {
      }
      while slot < c.count {
        if preferEnd ? d >= distance : d > distance {
        }
      }
    }
  }
  func seekBackward() -> Bool {
    child.seekForward()
    return unsafe readInner {
      {
      }
      while slot >= 0 {
        if preferEnd ? d > distance : d >= distance {
        }
      }
    }
  }
}
`

// TestSwift_DottedExtension: `extension Rope.Node` adds its methods to Node.
func TestSwift_DottedExtension(t *testing.T) {
	nodes, _, err := NewSwift().Extract(context.Background(), "a.swift", []byte("extension Rope.Node<Int> {\n  func seek() {}\n}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 2 || nodes[0].Name != "Node" || nodes[0].Qualified != "Rope.Node" || nodes[1].Kind != topology.KindMethod {
		t.Errorf("nodes = %+v, want the type Node (Rope.Node) and its method", nodes)
	}
}
