package cli

// caller_scope_ast_test.go — what the registration guard checks is derived from
// the source, not listed by hand.
//
// The reflection walk in caller_scope_parity_test.go sees a connection-level
// method held as a value (s.workspace handed to a tool), but a closure is an
// opaque code pointer to it: func() string { return s.workspace() } passes. And
// a hand-kept list of accessors cannot know the one added next week. So this
// file parses the package's own source and works both out:
//
//   - which connSession methods answer for the CONNECTION rather than the caller:
//     one that is not handed a caller it reads (no context, or one it ignores)
//     and reaches the connection's own state, directly or through another such
//     method. The reflection walk forbids exactly these.
//   - which of them a closure built during tool registration calls. Each must be
//     excused below with the reason it cannot leak.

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

// connectionStatePrimitives are the connSession members that hold the
// CONNECTION's own state: the view snapshot and its writers, the session
// identity, the per-connection routing facts, and the routing proxies. A method
// that touches one without being handed the caller answers for the connection.
var connectionStatePrimitives = map[string]bool{
	"view": true, "state": true, "mutate": true, "mutateLive": true, "mutateIf": true,
	"sessID": true, "sessIDMu": true, "pinContest": true, "logicalAgents": true, "shards": true,
	"sessionInv": true, "sessionProxy": true,
}

// connSource is the parsed non-test source of the package, indexed by the
// *connSession methods it declares, with each classified once.
type connSource struct {
	methods map[string][]*ast.FuncDecl
	level   map[string]bool
}

func newConnSource(files []*ast.File) *connSource {
	c := &connSource{methods: map[string][]*ast.FuncDecl{}, level: map[string]bool{}}
	for _, f := range files {
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && recvIdent(fd) != "" {
				c.methods[fd.Name.Name] = append(c.methods[fd.Name.Name], fd)
			}
		}
	}
	c.classify()
	return c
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

// recvIdent is the receiver's name when fd is a method of connSession, else "".
func recvIdent(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) != 1 || len(fd.Recv.List[0].Names) != 1 {
		return ""
	}
	typ := fd.Recv.List[0].Type
	if star, ok := typ.(*ast.StarExpr); ok {
		typ = star.X
	}
	if id, ok := typ.(*ast.Ident); !ok || id.Name != "connSession" {
		return ""
	}
	return fd.Recv.List[0].Names[0].Name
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
// takes a context and actually reads it. A method that takes one and ignores it
// (a blank or unused parameter) answers for the connection like one that takes
// none.
func callerScoped(fd *ast.FuncDecl) bool {
	name := contextParam(fd)
	if name == "" || name == "_" || fd.Body == nil {
		return false
	}
	used := false
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == name {
			used = true
		}
		return !used
	})
	return used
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

// membersOf is every recv.X a method body mentions, closures inside it included
// (a closure it builds reads the connection's state when it runs).
func membersOf(fd *ast.FuncDecl) []string {
	recv := recvIdent(fd)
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

// classify marks every method that answers for the connection: not caller-scoped,
// and touching a primitive or a method already marked. It iterates to a fixed
// point, so mutually recursive methods and the order they are declared in do not
// matter.
func (c *connSource) classify() {
	for changed := true; changed; {
		changed = false
		for name, decls := range c.methods {
			if c.level[name] {
				continue
			}
			for _, fd := range decls {
				if !callerScoped(fd) && c.touchesConnection(fd) {
					c.level[name], changed = true, true
					break
				}
			}
		}
	}
}

func (c *connSource) touchesConnection(fd *ast.FuncDecl) bool {
	for _, m := range membersOf(fd) {
		if connectionStatePrimitives[m] || c.level[m] {
			return true
		}
	}
	return false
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

// closureReads is every connection-level member a closure built during tool
// registration reads, keyed "<closure>.<member>", where the closure is named by
// what it is assigned to or handed to (WithLSPStatus, qualityReport). It starts
// at root and follows the connSession methods registration itself calls, since
// those build more wiring; it does not follow the ones a closure calls later.
func (c *connSource) closureReads(root string) map[string]bool {
	reads := map[string]bool{}
	queue, seen := []string{root}, map[string]bool{root: true}
	follow := func(callee string) {
		if !seen[callee] {
			seen[callee] = true
			queue = append(queue, callee)
		}
	}
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		for _, fd := range c.methods[name] {
			c.scanRegistration(fd, reads, follow)
		}
	}
	return reads
}

// scanRegistration records the connection-level reads inside fd's closures, and
// reports each connSession method fd calls outside any closure.
func (c *connSource) scanRegistration(fd *ast.FuncDecl, reads map[string]bool, follow func(callee string)) {
	recv := recvIdent(fd)
	if fd.Body == nil {
		return
	}
	labels := map[*ast.FuncLit]string{}
	var stack []ast.Node
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		outer := outermostFuncLit(stack)
		if lit, ok := n.(*ast.FuncLit); ok && outer == nil {
			labels[lit] = closureLabel(lit, stack)
		}
		if m, ok := receiverMember(n, recv); ok {
			switch {
			case outer == nil:
				if call, isCall := parentOf(stack).(*ast.CallExpr); isCall && ast.Node(call.Fun) == n && !c.isCallerScoped(m) {
					follow(m)
				}
			case connectionStatePrimitives[m] || c.level[m]:
				reads[labels[outer]+"."+m] = true
			}
		}
		stack = append(stack, n)
		return true
	})
}

func parentOf(stack []ast.Node) ast.Node {
	if len(stack) == 0 {
		return nil
	}
	return stack[len(stack)-1]
}

func outermostFuncLit(stack []ast.Node) *ast.FuncLit {
	for _, n := range stack {
		if lit, ok := n.(*ast.FuncLit); ok {
			return lit
		}
	}
	return nil
}

// closureLabel names a function literal by where registration puts it: the
// variable it is assigned to, the option it is handed to, or the field it fills.
func closureLabel(lit *ast.FuncLit, stack []ast.Node) string {
	switch p := parentOf(stack).(type) {
	case *ast.CallExpr:
		return calleeName(p.Fun)
	case *ast.AssignStmt:
		for i, rhs := range p.Rhs {
			if rhs == ast.Expr(lit) && i < len(p.Lhs) {
				return exprName(p.Lhs[i])
			}
		}
	case *ast.ValueSpec:
		for i, v := range p.Values {
			if v == ast.Expr(lit) && i < len(p.Names) {
				return p.Names[i].Name
			}
		}
	case *ast.KeyValueExpr:
		return exprName(p.Key)
	case *ast.ReturnStmt:
		return "return"
	}
	return "func literal"
}

func calleeName(fun ast.Expr) string {
	if sel, ok := fun.(*ast.SelectorExpr); ok {
		return sel.Sel.Name
	}
	return exprName(fun)
}

func exprName(e ast.Expr) string {
	if id, ok := e.(*ast.Ident); ok {
		return id.Name
	}
	return "func literal"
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

// connectionClosureAllowed records every closure built during tool registration
// that reads connection-level state, keyed "<closure>.<member>", with why it
// cannot leak. A closure that is handed the caller (a context) should call a
// caller-scoped resolver instead; an entry here is for the ones that cannot, or
// that are guarded. An entry no longer observed fails the test, so the list
// cannot outlive the closure it excuses.
var connectionClosureAllowed = map[string]string{
	// buildWriteDeps: one quality runner and one index per connection, so both act
	// only on a path inside the connection's root.
	"qualityReport.view":               "the connection's runner, used only for a path inside the connection's root",
	"qualityReport.inConnectionRoot":   "the guard that keeps the connection's runner off any other project's path",
	"topologyNotify.topologyStoreLive": "the connection's index, enqueued only for a path inside the connection's root",
	"topologyNotify.inConnectionRoot":  "the guard that keeps the connection's index off any other project's path",
	// The Xcode build-server state is the connection's project's.
	"xcodeHintFn.acquiredLanguageName":  "guarded by callerOnConnectionRoot(ctx): only a caller on the connection's root is answered",
	"xcodeHintFn.workspace":             "guarded by callerOnConnectionRoot(ctx): only a caller on the connection's root is answered",
	"xcodeProofFn.acquiredLanguageName": "guarded by callerOnConnectionRoot(ctx): only a caller on the connection's root marks it proven",
	"xcodeProofFn.workspace":            "guarded by callerOnConnectionRoot(ctx): only a caller on the connection's root marks it proven",
	// daemon_info reports the connection (the serve process the agents share).
	"WithLSPStatus.acquiredLanguageName": "daemon_info's documented exception: it reports the connection's language-server row to every caller (docs/isolation.md, known gaps)",
	"WithLSPStatus.lspWarming":           "daemon_info's documented exception: the connection's language-server warm-up state",
	"WithLSPStatus.lspDiagMode":          "daemon_info's documented exception: the connection's diagnostics mode",
	"WithLSPStatus.routedLanguageNames":  "daemon_info's documented exception: the languages the connection's server has routed",
	"WithToolProfile.resolveToolProfile": "the tool profile is per connection: tools/list is answered per connection, not per agent",
	// session_start reports how the connection was linked to its conversation.
	"WithLinkageState.externalID": "the connection's link to its conversation, reported as a fact of the connection, not of a project",
	"WithLinkageState.recovery":   "how the connection's identity was recovered at initialize, a fact of the connection",
	// write_history's session:"self" narrows by the connection's session and the caller's agent.
	"WithSelfAgent.attributedAgent": "handed the CALLER's logical agent (LogicalAgentFromCtx); it only maps it to the name the recorder attributed",
	// agent_config_writes is ClassForcedGlobal.
	"Enabled.view": "agent_config_writes is ClassForcedGlobal: no project can set it, so every project's resolved value is the global one",
}

// unexcusedClosureReads splits the closure reads into those no allowance
// excuses, and the allowances that excuse nothing still read.
func unexcusedClosureReads(reads map[string]bool) (bad, stale []string) {
	for site := range reads {
		if _, ok := connectionClosureAllowed[site]; !ok {
			bad = append(bad, site)
		}
	}
	for site := range connectionClosureAllowed {
		if !reads[site] {
			stale = append(stale, site)
		}
	}
	sort.Strings(bad)
	sort.Strings(stale)
	return bad, stale
}

// TestCallerScopedToolWiring_ClosuresReadNoUnexcusedConnectionState fails when a
// closure built during tool registration reads the connection's state and no
// allowance says why that cannot leak: the blind spot the reflection walk has.
func TestCallerScopedToolWiring_ClosuresReadNoUnexcusedConnectionState(t *testing.T) {
	src := parsePackageSource(t)
	if len(src.methods["registerAllTools"]) == 0 {
		t.Fatal("registerAllTools is not in the parsed source: the closure scan would inspect nothing")
	}
	bad, stale := unexcusedClosureReads(src.closureReads("registerAllTools"))
	for _, site := range bad {
		t.Errorf("a registration closure reads %q, which answers for the connection's project or identity, not the "+
			"caller's. Call the caller-scoped resolver (conn_caller_scope.go) with the closure's context instead, or "+
			"record in connectionClosureAllowed why it cannot leak", site)
	}
	for _, site := range stale {
		t.Errorf("an allowance excuses %s, which no registration closure reads: remove the stale entry", site)
	}
}

// miswiredFixture is registration source with one closure of each shape the
// scan has to tell apart. It is parsed, never compiled.
const miswiredFixture = `package cli

type connSession struct{ state int }

func (s *connSession) view() int { return s.state }

// connection-level, directly
func (s *connSession) workspace() string { _ = s.view(); return "" }

// connection-level, transitively
func (s *connSession) workspaceVia() string { return s.workspace() }

// takes a context and reads it: caller-scoped
func (s *connSession) workspaceFor(ctx context.Context) string { _ = ctx.Err(); return s.workspace() }

// takes a context and ignores it: connection-level
func (s *connSession) ignoresCtx(_ context.Context) string { return s.workspace() }
func (s *connSession) unusedCtx(ctx context.Context) string { return s.workspace() }

// touches nothing of the connection's
func (s *connSession) helper() int { return 1 }

func (s *connSession) registerAllTools(srv *Server) {
	srv.Register(NewTool().WithDirect(func(ctx context.Context) string { return s.workspace() }))
	srv.Register(NewTool().WithTransitive(func() string { return s.workspaceVia() }))
	srv.Register(NewTool().WithIgnored(func(ctx context.Context) string { return s.ignoresCtx(ctx) }))
	srv.Register(NewTool().WithUnused(func(ctx context.Context) string { return s.unusedCtx(ctx) }))
	srv.Register(NewTool().WithCallerScoped(func(ctx context.Context) string { return s.workspaceFor(ctx) }))
	srv.Register(NewTool().WithHelper(func() int { return s.helper() }))
	named := func() int { return s.view() }
	srv.Register(NewTool().WithNamed(named))
	srv.Register(NewTool(s.buildDeps()))
}

func (s *connSession) buildDeps() Deps {
	return Deps{Filled: func() string { return s.workspace() }}
}

// called only from inside a closure, so registration does not follow it
func (s *connSession) later() Deps {
	return Deps{NeverScanned: func() string { return s.workspace() }}
}
`

// TestCallerScopedToolWiring_ClosureScanCatchesAMiswiredClosure is the scan's
// control: closures that read the connection's state, directly, through another
// method, through a context they ignore, assigned to a variable or built by a
// method registration calls, are all reported, and the caller-scoped and
// stateless ones are not. Without it a scan that finds nothing would pass.
func TestCallerScopedToolWiring_ClosureScanCatchesAMiswiredClosure(t *testing.T) {
	src := parseFixtureSource(t, miswiredFixture)
	reads := src.closureReads("registerAllTools")
	for _, want := range []string{
		"WithDirect.workspace", "WithTransitive.workspaceVia", "WithIgnored.ignoresCtx",
		"WithUnused.unusedCtx", "named.view", "Filled.workspace",
	} {
		if !reads[want] {
			t.Errorf("the scan missed %s; it found %v", want, sortedKeys(reads))
		}
	}
	for _, not := range []string{"WithCallerScoped.workspaceFor", "WithHelper.helper", "NeverScanned.workspace"} {
		if reads[not] {
			t.Errorf("the scan reported %s, which is not a read of the connection's state", not)
		}
	}
	bad, _ := unexcusedClosureReads(reads)
	if len(bad) != len(reads) {
		t.Errorf("an unexcused fixture closure was excused: reported %v of %v", bad, sortedKeys(reads))
	}

	// The classification the reflection walk forbids by: a method that reaches the
	// connection's state directly, through another, or through a context it
	// ignores answers for the connection; one that reads its context, or touches
	// nothing, does not.
	level := src.connectionLevelMethods()
	for _, want := range []string{"view", "workspace", "workspaceVia", "ignoresCtx", "unusedCtx"} {
		if !level[want] {
			t.Errorf("%s should be connection-level; the derived set is %v", want, sortedKeys(level))
		}
	}
	for _, not := range []string{"workspaceFor", "helper"} {
		if level[not] {
			t.Errorf("%s should not be connection-level", not)
		}
	}
}

// TestCallerScopedToolWiring_DerivedSetCoversWhatWasListed holds the derivation
// to the 22 accessors the guard used to list by hand, each recognised from the
// bound method value the reflection walk meets, and holds the caller-scoped
// resolvers out of it: the set is neither narrower nor wider than what it
// replaced.
func TestCallerScopedToolWiring_DerivedSetCoversWhatWasListed(t *testing.T) {
	src := parsePackageSource(t)
	s, _ := buildTestConnSession(t)
	derived := src.connectionLevelMethods()
	for name, fn := range connectionStateAccessors(s) {
		if got := boundMethodName(reflect.ValueOf(fn)); got != name {
			t.Errorf("the bound method value for %s is named %q: the walk would not recognise it", name, got)
		}
		if !derived[name] {
			t.Errorf("the accessor %s was listed as connection-level but is not derived as one", name)
		}
	}
	for _, resolver := range []string{
		"workspaceFor", "collabPolicyFor", "gitPolicyFor", "sessionIDFor", "mailboxIDFor",
		"readTrackerFor", "writeSettingsFor", "landingGuardsFor", "callerOnConnectionRoot", "requestWorkspaceFor",
	} {
		if !src.isCallerScoped(resolver) {
			t.Errorf("%s should read the caller's context", resolver)
		}
		if derived[resolver] {
			t.Errorf("the caller-scoped resolver %s is derived as connection-level", resolver)
		}
	}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
