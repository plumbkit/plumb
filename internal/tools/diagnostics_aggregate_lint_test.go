package tools

// diagnostics_aggregate_lint_test.go — no tool reads the connection's
// whole-workspace diagnostics directly.
//
// AllDiagnostics() and AllDiagnosticTimes() on the daemon's routing source are
// the CONNECTION's project's aggregate; on a shared connection the caller's is
// AllDiagnosticsFor(ctx). The registration guard excuses the daemon's
// diagnostics source as a whole (it routes per URI), so it cannot see a tool
// that uses the ctx-less aggregate. This test can: every direct use in the
// package and its subpackages is a site below, each with why it is the caller's.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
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

// aggregateSelector reports whether name is one of the ctx-less aggregates.
func aggregateSelector(name string) bool {
	return name == "AllDiagnostics" || name == "AllDiagnosticTimes"
}

// directAggregateCalls returns the functions in file that USE AllDiagnostics or
// AllDiagnosticTimes on a value, as "Recv.Func" or "Func"; a use outside any
// function is "<package level>". Any use counts, not only an immediate
// zero-argument call: a method value (`f := src.AllDiagnostics`), a method
// expression (`diagnosticsSource.AllDiagnostics`) and a parenthesised call
// (`(src.AllDiagnostics)()`) all reach the same ctx-less aggregate, and a lint
// that matched only the plain call reported a clean package for them.
func directAggregateCalls(file *ast.File) []string {
	var out []string
	seen := map[string]bool{}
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
		case *ast.SelectorExpr:
			if aggregateSelector(x.Sel.Name) && !seen[enclosing] {
				seen[enclosing] = true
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
	sites, err := aggregateSitesInDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for site, file := range sites {
		if _, ok := aggregateCallsAllowed[site]; !ok {
			t.Errorf("%s: %s uses the ctx-less AllDiagnostics/AllDiagnosticTimes (a call, method value or "+
				"method expression), which on a shared connection is the connection's project's aggregate. "+
				"Use allDiagnosticsAt(ctx, src) / allDiagnosticTimesAt, or record in aggregateCallsAllowed "+
				"why the answer is the caller's", file, site)
		}
	}
	var stale []string
	for site := range aggregateCallsAllowed {
		if _, ok := sites[site]; !ok {
			stale = append(stale, site)
		}
	}
	sort.Strings(stale)
	for _, site := range stale {
		t.Errorf("aggregateCallsAllowed excuses %s, which no longer uses the aggregate: remove the entry", site)
	}
}

// aggregateSitesInDir maps every site in dir and its non-test subpackages to the
// file (relative to dir) that uses the aggregate. A subpackage's site is prefixed
// with its directory, so `sub.F` and a root `F` never collide. Test files,
// testdata and vendor are skipped: the lint is about shipped tool code.
func aggregateSitesInDir(dir string) (map[string]string, error) {
	sites := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != dir && (d.Name() == "testdata" || d.Name() == "vendor" || strings.HasPrefix(d.Name(), ".")) {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		prefix := ""
		if sub := filepath.Dir(rel); sub != "." {
			prefix = filepath.ToSlash(sub) + "."
		}
		for _, site := range directAggregateCalls(f) {
			sites[prefix+site] = rel
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return sites, nil
}

// The lint walks subdirectories too: a tool-family member in a subpackage must
// not reach the connection's aggregate unnoticed. Test files and testdata are
// skipped, and a subpackage's site is prefixed so it cannot be confused with a
// root function of the same name.
func TestAggregateSitesInDir_WalksSubdirectories(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		path := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("leak.go", "package tools\n\nfunc root(src diagnosticsSource) { _ = src.AllDiagnostics() }\n")
	write("sub/leak.go", "package sub\n\nfunc subLeak(src interface{ AllDiagnostics() []int }) { _ = src.AllDiagnostics }\n")
	write("sub/ok.go", "package sub\n\nfunc fine() {}\n")
	write("sub/leak_test.go", "package sub\n\nfunc testLeak(src interface{ AllDiagnostics() []int }) { _ = src.AllDiagnostics }\n")
	write("testdata/skip.go", "package skip\n\nfunc skipped(src interface{ AllDiagnostics() []int }) { _ = src.AllDiagnostics }\n")

	sites, err := aggregateSitesInDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := sites["root"], "leak.go"; got != want {
		t.Errorf("root site = %q, want %q", got, want)
	}
	if got, want := sites["sub.subLeak"], "sub/leak.go"; got != want {
		t.Errorf("subpackage site = %q, want %q", got, want)
	}
	if _, ok := sites["testLeak"]; ok {
		t.Error("a _test.go file was scanned")
	}
	if _, ok := sites["skip.skipped"]; ok {
		t.Error("testdata was scanned")
	}
	if len(sites) != 2 {
		t.Errorf("sites = %v, want exactly the two shipped uses", sites)
	}
}

// The control: a direct call in a function that is not excused is found, in a
// method, a plain function and a closure inside one — and so is every way the
// same selector can be used without an immediate zero-argument call: a method
// value, a method expression and a parenthesised call. A lint that matched only
// `x.AllDiagnostics()` would miss those three and say the package is clean.
func TestNoToolReadsTheConnectionsDiagnosticsAggregate_FindsEveryForm(t *testing.T) {
	src := `package tools
	func (t *Leaky) count() int { return len(t.diag.AllDiagnostics()) }
	func times(src timedDiagnosticsSource) { _ = src.AllDiagnosticTimes() }
	func viaClosure(src diagnosticsSource) { f := func() { _ = src.AllDiagnostics() }; f() }
	func methodValue(t *Leaky) { f := t.diag.AllDiagnostics; _ = f }
	func expression() { _ = (diagnosticsSource).AllDiagnostics }
	func paren(src diagnosticsSource) { _ = (src.AllDiagnostics)() }
	func fine(ctx context.Context, src diagnosticsSource) { _ = allDiagnosticsAt(ctx, src) }
	`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "leaky.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(directAggregateCalls(f), ",")
	want := "Leaky.count,times,viaClosure,methodValue,expression,paren"
	if got != want {
		t.Errorf("the lint found %q, want %q", got, want)
	}
}
