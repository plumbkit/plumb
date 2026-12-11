package tools

// diagnostics_aggregate_lint_test.go — no tool reads the connection's
// whole-workspace diagnostics directly.
//
// AllDiagnostics() and AllDiagnosticTimes() on the daemon's routing source are
// the CONNECTION's project's aggregate; on a shared connection the caller's is
// AllDiagnosticsFor(ctx). The registration guard excuses the daemon's
// diagnostics source as a whole (it routes per URI), so it cannot see a tool
// that calls the ctx-less aggregate. This test can: every direct call in the
// package is a site below, each with why it is the caller's.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// aggregateCallsAllowed are the functions that may call the ctx-less
// aggregate, with why the answer is the caller's.
var aggregateCallsAllowed = map[string]string{
	"allDiagnosticsAt":                       "falls back to it only for a source with no AllDiagnosticsFor (a single project's invalidator)",
	"allDiagnosticTimesAt":                   "falls back to it only for a source with no AllDiagnosticTimesFor",
	"crossFileSnapshot":                      "falls back to it only for a source with no per-call aggregate",
	"everPublished":                          "falls back to it only for a source with no per-call aggregate",
	"SessionStart.diagnosticsCount":          "t.diag is bound to the caller by bindCaller (callerDiagnostics)",
	"SessionStart.hasActiveDiagnosticErrors": "t.diag is bound to the caller by bindCaller (callerDiagnostics)",
	"SessionStart.writeSessionDiagnostics":   "t.diag is bound to the caller by bindCaller (callerDiagnostics)",
}

// directAggregateCalls returns the functions in file that call AllDiagnostics()
// or AllDiagnosticTimes() with no arguments, as "Recv.Func" or "Func"; a call
// outside any function is "<package level>".
func directAggregateCalls(file *ast.File) []string {
	var out []string
	enclosing := "<package level>"
	var visit func(n ast.Node) bool
	visit = func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncDecl:
			prev := enclosing
			enclosing = funcKey(x)
			if x.Body != nil {
				ast.Inspect(x.Body, visit)
			}
			enclosing = prev
			return false
		case *ast.CallExpr:
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok && len(x.Args) == 0 &&
				(sel.Sel.Name == "AllDiagnostics" || sel.Sel.Name == "AllDiagnosticTimes") {
				out = append(out, enclosing)
			}
		}
		return true
	}
	ast.Inspect(file, visit)
	return out
}

func funcKey(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	t := fn.Recv.List[0].Type
	if star, ok := t.(*ast.StarExpr); ok {
		t = star.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name + "." + fn.Name.Name
	}
	return fn.Name.Name
}

func TestNoToolReadsTheConnectionsDiagnosticsAggregate(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	seen := map[string]bool{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(".", name), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, site := range directAggregateCalls(f) {
			seen[site] = true
			if _, ok := aggregateCallsAllowed[site]; !ok {
				t.Errorf("%s: %s calls the ctx-less AllDiagnostics()/AllDiagnosticTimes(), which on a shared connection is "+
					"the connection's project's aggregate. Use allDiagnosticsAt(ctx, src) / allDiagnosticTimesAt, or record "+
					"in aggregateCallsAllowed why the answer is the caller's", name, site)
			}
		}
	}
	var stale []string
	for site := range aggregateCallsAllowed {
		if !seen[site] {
			stale = append(stale, site)
		}
	}
	sort.Strings(stale)
	for _, site := range stale {
		t.Errorf("aggregateCallsAllowed excuses %s, which no longer calls the aggregate: remove the entry", site)
	}
}

// The control: a direct call in a function that is not excused is found, in a
// method, a plain function and a closure inside one.
func TestNoToolReadsTheConnectionsDiagnosticsAggregate_FindsADirectCall(t *testing.T) {
	src := `package tools
func (t *Leaky) count() int { return len(t.diag.AllDiagnostics()) }
func times(src timedDiagnosticsSource) { _ = src.AllDiagnosticTimes() }
func viaClosure(src diagnosticsSource) { f := func() { _ = src.AllDiagnostics() }; f() }
func fine(ctx context.Context, src diagnosticsSource) { _ = allDiagnosticsAt(ctx, src) }
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "leaky.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(directAggregateCalls(f), ",")
	if got != "Leaky.count,times,viaClosure" {
		t.Errorf("the lint found %q, want Leaky.count,times,viaClosure", got)
	}
}
