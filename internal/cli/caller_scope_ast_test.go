package cli

// caller_scope_ast_test.go — what the registration guard forbids is derived from
// the source, not listed by hand. The closure scan that uses it is in
// caller_scope_closures_test.go.
//
// The reflection walk in caller_scope_parity_test.go sees a connection-level
// method held as a value (s.workspace handed to a tool), but a closure is an
// opaque code pointer to it: func() string { return s.workspace() } passes. And
// a hand-kept list of accessors cannot know the one added next week. So this
// file parses the package's own source and works out:
//
//   - which connSession fields hold the CONNECTION's state: every field of the
//     struct, bar the ones connectionFieldsNotState excuses as daemon wiring. A
//     field added tomorrow is state until someone says why it is not.
//   - which functions answer for the connection rather than the caller: a
//     connSession method, or a function handed the connection (a *connSession
//     parameter), that reaches that state, directly or through another such
//     function, without consulting a caller it is handed. The reflection walk
//     forbids exactly these.
//
// What it cannot know is what a function DOES with the caller it consults; see
// the known gaps in docs/isolation.md.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// connectionFieldsNotState are the connSession fields that are daemon wiring or
// lifecycle and not the connection's state: reading one answers no question
// about a project or an identity. Every OTHER field of the struct is connection
// state, so a new one fails the closure scan until it is listed here with why.
var connectionFieldsNotState = map[string]string{
	"pool":                  "the daemon's language-server pool, shared by every connection and asked about a workspace the caller names",
	"store":                 "the daemon's global config store, the same for every connection",
	"statsStore":            "the daemon's telemetry sink: it records rows and answers no project question",
	"historyStore":          "the daemon's write-history store, keyed by the workspace a record names",
	"sessionState":          "the daemon's durable routing store, keyed by the proxy session",
	"budgets":               "the daemon's shared write budgets, keyed by the project they bound",
	"topologyPool":          "the daemon's per-workspace index pool, asked about a root the caller names",
	"memoryPool":            "the daemon's per-workspace memory index pool, asked about a root the caller names",
	"collabPool":            "the daemon's per-workspace collab store pool, asked about a root the caller names",
	"registry":              "the daemon's live-connection registry",
	"projectWatches":        "the daemon's per-workspace config watchers",
	"daemonCensus":          "a test seam for daemon_info's daemon-count row",
	"daemonStartedAt":       "when the daemon process started",
	"exeAtStart":            "the executable the daemon was started from",
	"ttl":                   "the cache TTL from the global config",
	"logger":                "the connection's log sink",
	"ctx":                   "the connection's lifetime",
	"cancel":                "ends the connection's lifetime",
	"unsubscribe":           "removes the config-store listener when the connection closes",
	"watcherOnce":           "starts the config watcher once",
	"initSettled":           "closes when the attach ladder has run: synchronisation, not an answer",
	"initSettledOnce":       "closes initSettled once",
	"roots":                 "coalesces the client's roots/list_changed notifications: transport",
	"clientRequest":         "the callback for requests the daemon makes of the client: transport",
	"requestMu":             "guards clientRequest",
	"lspGenSeen":            "a generation counter that decides whether to re-resolve the language; it answers nothing itself",
	"restoreRetryBackoff":   "a test seam for the degraded-recovery retry",
	"restoreRetryConverged": "a test seam for the degraded-recovery retry",
	"resumeSeams":           "test seams in an accepted resume",
	"beforeLiveMutate":      "a test seam",
	"beforeConfigCommit":    "a test seam",
}

// connSource is the parsed non-test source of the package: the connSession
// methods and the functions handed a *connSession, each classified once, and the
// struct's own fields.
type connSource struct {
	methods map[string][]*ast.FuncDecl // by method name
	funcs   map[string][]*ast.FuncDecl // functions with a *connSession parameter, by name
	fields  map[string]bool            // every field of connSession
	level   map[string]bool            // methods that answer for the connection
	levelFn map[string]bool            // the same, for the functions
}

func newConnSource(files []*ast.File) *connSource {
	c := &connSource{
		methods: map[string][]*ast.FuncDecl{}, funcs: map[string][]*ast.FuncDecl{},
		fields: map[string]bool{}, level: map[string]bool{}, levelFn: map[string]bool{},
	}
	for _, f := range files {
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				c.index(d)
			case *ast.GenDecl:
				c.indexFields(d)
			}
		}
	}
	c.classify()
	return c
}

func (c *connSource) index(fd *ast.FuncDecl) {
	switch {
	case fd.Recv != nil && connRecv(fd) != "":
		c.methods[fd.Name.Name] = append(c.methods[fd.Name.Name], fd)
	case fd.Recv == nil && connRecv(fd) != "":
		c.funcs[fd.Name.Name] = append(c.funcs[fd.Name.Name], fd)
	}
}

// indexFields records the fields of the connSession struct.
func (c *connSource) indexFields(d *ast.GenDecl) {
	for _, spec := range d.Specs {
		ts, ok := spec.(*ast.TypeSpec)
		if !ok || ts.Name.Name != "connSession" {
			continue
		}
		if st, ok := ts.Type.(*ast.StructType); ok {
			for _, f := range st.Fields.List {
				for _, n := range f.Names {
					c.fields[n.Name] = true
				}
			}
		}
	}
}

// isState reports whether member m of the connection is the connection's state:
// a field not excused as wiring, or a method already known to answer for it.
func (c *connSource) isState(m string) bool {
	if c.fields[m] {
		_, wiring := connectionFieldsNotState[m]
		return !wiring
	}
	return c.level[m]
}

// parsePackageSource parses every non-test Go file of the package under test.
func parsePackageSource(t *testing.T) *connSource {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read the package directory: %v", err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, e := range entries {
		if name := e.Name(); strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
			f, err := parser.ParseFile(fset, filepath.Join(".", name), nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", name, err)
			}
			files = append(files, f)
		}
	}
	return newConnSource(files)
}

// parseFixtureSource parses one in-memory source file, for the guard's controls.
func parseFixtureSource(t *testing.T, src string) *connSource {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "fixture.go", src, 0)
	if err != nil {
		t.Fatalf("parse the fixture: %v", err)
	}
	return newConnSource([]*ast.File{f})
}

// isConnType reports whether e is connSession or *connSession.
func isConnType(e ast.Expr) bool {
	if star, ok := e.(*ast.StarExpr); ok {
		e = star.X
	}
	id, ok := e.(*ast.Ident)
	return ok && id.Name == "connSession"
}

// connRecv is the name the declaration holds the connection under: the receiver
// of a connSession method, or the first *connSession parameter of a function.
// "" when it is handed no connection.
func connRecv(fd *ast.FuncDecl) string {
	if fd.Recv != nil {
		if len(fd.Recv.List) == 1 && len(fd.Recv.List[0].Names) == 1 && isConnType(fd.Recv.List[0].Type) {
			return fd.Recv.List[0].Names[0].Name
		}
		return ""
	}
	for _, p := range fd.Type.Params.List {
		if isConnType(p.Type) && len(p.Names) > 0 && p.Names[0].Name != "_" {
			return p.Names[0].Name
		}
	}
	return ""
}

// contextParam is the name of fd's first context.Context parameter, or "".
func contextParam(fd *ast.FuncDecl) string {
	for _, p := range fd.Type.Params.List {
		sel, ok := p.Type.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Context" || len(p.Names) == 0 {
			continue
		}
		if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "context" {
			return p.Names[0].Name
		}
	}
	return ""
}

// callerScoped reports whether fd resolves from the caller it is handed: it
// takes a context and consults it. A function that takes one and ignores it (a
// blank or unused parameter), or only asks it whether to stop (ctx.Err,
// ctx.Done, ctx.Deadline) or discards it (_ = ctx), answers for the connection
// like one that takes none.
func callerScoped(fd *ast.FuncDecl) bool {
	name := contextParam(fd)
	if name == "" || name == "_" || fd.Body == nil {
		return false
	}
	consulted := false
	var stack []ast.Node
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		if id, ok := n.(*ast.Ident); ok && id.Name == name && consultsContext(id, parentOf(stack)) {
			consulted = true
		}
		stack = append(stack, n)
		return !consulted
	})
	return consulted
}

// consultsContext reports whether this mention of the context parameter reads
// who the caller is, as opposed to when it should stop or nothing at all.
func consultsContext(id *ast.Ident, parent ast.Node) bool {
	switch p := parent.(type) {
	case *ast.SelectorExpr:
		if p.X == ast.Expr(id) {
			switch p.Sel.Name {
			case "Err", "Done", "Deadline":
				return false
			}
		}
	case *ast.AssignStmt:
		for _, l := range p.Lhs {
			if lid, ok := l.(*ast.Ident); !ok || lid.Name != "_" {
				return true
			}
		}
		return false
	}
	return true
}

// receiverMember is X when n is recv.X.
func receiverMember(n ast.Node, recv string) (string, bool) {
	sel, ok := n.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	if id, ok := sel.X.(*ast.Ident); ok && id.Name == recv {
		return sel.Sel.Name, true
	}
	return "", false
}

// membersOf is every recv.X a body mentions, closures inside it included (a
// closure it builds reads the connection's state when it runs).
func membersOf(fd *ast.FuncDecl) []string {
	recv := connRecv(fd)
	if fd.Body == nil {
		return nil
	}
	var out []string
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if m, ok := receiverMember(n, recv); ok {
			out = append(out, m)
		}
		return true
	})
	return out
}

// handsOnConnection reports the function in a call that is handed the receiver
// bare (connHelper(s)), or "".
func handsOnConnection(call *ast.CallExpr, recv string) string {
	fn, ok := call.Fun.(*ast.Ident)
	if !ok {
		return ""
	}
	for _, a := range call.Args {
		if id, ok := a.(*ast.Ident); ok && id.Name == recv {
			return fn.Name
		}
	}
	return ""
}

// classify marks every function that answers for the connection: not
// caller-scoped, and touching connection state or a function already marked. It
// iterates to a fixed point, so mutually recursive functions and the order they
// are declared in do not matter.
func (c *connSource) classify() {
	for changed := true; changed; {
		changed = false
		for name, decls := range c.methods {
			if !c.level[name] && c.anyAnswersForConnection(decls) {
				c.level[name], changed = true, true
			}
		}
		for name, decls := range c.funcs {
			if !c.levelFn[name] && c.anyAnswersForConnection(decls) {
				c.levelFn[name], changed = true, true
			}
		}
	}
}

func (c *connSource) anyAnswersForConnection(decls []*ast.FuncDecl) bool {
	for _, fd := range decls {
		if !callerScoped(fd) && c.touchesConnection(fd) {
			return true
		}
	}
	return false
}

// touchesConnection reports whether fd reads connection state through its
// receiver, or hands the receiver to a function that answers for the connection.
func (c *connSource) touchesConnection(fd *ast.FuncDecl) bool {
	for _, m := range membersOf(fd) {
		if c.isState(m) {
			return true
		}
	}
	touched, recv := false, connRecv(fd)
	if fd.Body == nil {
		return false
	}
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && c.levelFn[handsOnConnection(call, recv)] {
			touched = true
		}
		return !touched
	})
	return touched
}

// connectionLevelMethods are every connSession method that answers for the
// connection, as a set.
func (c *connSource) connectionLevelMethods() map[string]bool {
	out := make(map[string]bool, len(c.level))
	for name, is := range c.level {
		if is {
			out[name] = true
		}
	}
	return out
}

// isCallerScoped reports whether the named method is declared and every
// declaration of it resolves from the caller.
func (c *connSource) isCallerScoped(name string) bool {
	decls := c.methods[name]
	for _, fd := range decls {
		if !callerScoped(fd) {
			return false
		}
	}
	return len(decls) > 0
}

func parentOf(stack []ast.Node) ast.Node {
	if len(stack) == 0 {
		return nil
	}
	return stack[len(stack)-1]
}

// boundMethodName is the connSession method a func value is a bound method
// value of (s.workspace), or "" for any other func. The compiler names the
// wrapper behind such a value "<pkg>.(*connSession).<method>-fm", which
// identifies the method but not the receiver; a closure defined inside a method
// is "<method>.funcN" and is not a method value.
func boundMethodName(fn reflect.Value) string {
	f := runtime.FuncForPC(fn.Pointer())
	if f == nil {
		return ""
	}
	const marker = ".(*connSession)."
	name := f.Name()
	i := strings.LastIndex(name, marker)
	if i < 0 {
		return ""
	}
	method, ok := strings.CutSuffix(name[i+len(marker):], "-fm")
	if !ok || strings.Contains(method, ".") {
		return ""
	}
	return method
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
