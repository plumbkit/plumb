package cli

// caller_scope_closures_test.go — the closures registerAllTools builds, which the
// reflection walk in caller_scope_parity_test.go cannot see into, read with the
// classification of caller_scope_ast_test.go.
//
// What the scan catches, in a closure built while tools are registered (or by a
// method, or a function handed the connection, that registration calls outside
// any closure):
//
//   - a read of a connSession field that is connection state (s.readTracker);
//   - a call to a connSession method that answers for the connection;
//   - a call to a function handed the connection that answers for it
//     (connHelper(s)), and the connection handed to a function the package does
//     not declare (pkg.Anything(s)), or held in any other way (return s);
//   - a value read from any of those at registration time and captured by the
//     closure (ws0 := s.workspace(), then func() string { return ws0 }), which
//     includes the connection itself held under another name (alias := s) or
//     inside another value (holder := &connHolder{conn: s}) and then read
//     through that.
//
// Each is named "<closure>.<what it reads>", the closure by what it is assigned
// to or handed to, and must be excused below with the reason it cannot leak.

import (
	"go/ast"
	"sort"
	"testing"
)

// closureReads is every connection-level thing a closure built during tool
// registration reads, keyed "<closure>.<member>". It starts at the method root
// and follows the methods and functions registration itself calls outside a
// closure, since those build more wiring; it does not follow the ones a closure
// calls later.
func (c *connSource) closureReads(root string) map[string]bool {
	reads := map[string]bool{}
	queue, seen := append([]*ast.FuncDecl(nil), c.methods[root]...), map[*ast.FuncDecl]bool{}
	for len(queue) > 0 {
		fd := queue[0]
		queue = queue[1:]
		if !seen[fd] {
			seen[fd] = true
			queue = append(queue, c.scanRegistration(fd, reads)...)
		}
	}
	return reads
}

// scanRegistration records the connection-level reads inside fd's closures in
// reads, and returns each declaration fd calls outside any closure that
// registration should follow in turn.
func (c *connSource) scanRegistration(fd *ast.FuncDecl, reads map[string]bool) []*ast.FuncDecl {
	recv := connRecv(fd)
	if fd.Body == nil || recv == "" {
		return nil
	}
	tainted := c.capturedState(fd, recv)
	labels := map[*ast.FuncLit]string{}
	var follow []*ast.FuncDecl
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
		if outer == nil {
			follow = append(follow, c.calledByRegistration(n, stack, recv)...)
		} else if site := c.closureSite(n, stack, recv, tainted); site != "" {
			reads[labels[outer]+"."+site] = true
		}
		stack = append(stack, n)
		return true
	})
	return follow
}

// calledByRegistration is the declarations n calls, when n is a call registration
// makes outside any closure to something that does not answer from the caller.
func (c *connSource) calledByRegistration(n ast.Node, stack []ast.Node, recv string) []*ast.FuncDecl {
	var decls []*ast.FuncDecl
	if m, ok := receiverMember(n, recv); ok {
		if call, isCall := parentOf(stack).(*ast.CallExpr); isCall && ast.Node(call.Fun) == n && !c.isCallerScoped(m) {
			decls = c.methods[m]
		}
	}
	if call, ok := n.(*ast.CallExpr); ok {
		decls = append(decls, c.funcs[handsOnConnection(call, recv)]...)
	}
	return decls
}

// closureSite names what n reads of the connection when it sits inside a closure,
// or "" when it reads nothing that answers for it.
func (c *connSource) closureSite(n ast.Node, stack []ast.Node, recv string, tainted map[string]string) string {
	if m, ok := receiverMember(n, recv); ok {
		if c.isState(m) {
			return m
		}
		return ""
	}
	id, ok := n.(*ast.Ident)
	if !ok {
		return ""
	}
	if sel, isSel := parentOf(stack).(*ast.SelectorExpr); isSel && sel.Sel == id {
		return "" // a field or method name, not a variable
	}
	if id.Name == recv {
		return c.bareConnectionUse(id, stack, recv)
	}
	return tainted[id.Name]
}

// bareConnectionUse names the way a closure holds the connection itself (recv not
// followed by a member): handed to a function the package declares, which is
// excused when it answers from the caller, or to one it does not, or held in any
// other way. "" for the receiver of a member, which closureSite reads directly.
func (c *connSource) bareConnectionUse(id *ast.Ident, stack []ast.Node, recv string) string {
	switch p := parentOf(stack).(type) {
	case *ast.SelectorExpr:
		if p.X == ast.Expr(id) {
			return ""
		}
	case *ast.CallExpr:
		for _, a := range p.Args {
			if a != ast.Expr(id) {
				continue
			}
			callee := calleeName(p.Fun)
			if fn, isIdent := p.Fun.(*ast.Ident); isIdent && len(c.funcs[fn.Name]) > 0 {
				if c.levelFn[fn.Name] {
					return callee
				}
				return ""
			}
			return callee + "(" + recv + ")"
		}
	}
	return recv
}

// capturedState is every variable registration assigns, outside any closure, from
// something that answers for the connection, mapped to what it was read from: a
// closure that reads the variable later reads that state as it stood when tools
// were registered, whatever caller it is serving.
func (c *connSource) capturedState(fd *ast.FuncDecl, recv string) map[string]string {
	tainted := map[string]string{}
	for changed := true; changed; {
		changed = false
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			var lhs []ast.Expr
			var rhs []ast.Expr
			switch n := n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.AssignStmt:
				lhs, rhs = n.Lhs, n.Rhs
			case *ast.ValueSpec:
				for _, name := range n.Names {
					lhs = append(lhs, name)
				}
				rhs = n.Values
			default:
				return true
			}
			src := c.stateRead(rhs, recv, tainted)
			for _, l := range lhs {
				if id, ok := l.(*ast.Ident); ok && id.Name != "_" && src != "" && tainted[id.Name] == "" {
					tainted[id.Name], changed = src, true
				}
			}
			return true
		})
	}
	return tainted
}

// stateRead is the first thing the expressions read that answers for the
// connection, or "": whatever closureSite would report for the same text inside a
// closure (a member, a function handed the connection, the connection held, a
// variable already holding such a value). A variable assigned from it holds the
// connection's state as it stood at registration, or the connection itself under
// another name. It does not look inside a function literal.
func (c *connSource) stateRead(exprs []ast.Expr, recv string, tainted map[string]string) string {
	found := ""
	for _, e := range exprs {
		var stack []ast.Node
		ast.Inspect(e, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			if _, isLit := n.(*ast.FuncLit); isLit || found != "" {
				return false
			}
			found = c.closureSite(n, stack, recv, tainted)
			stack = append(stack, n)
			return found == ""
		})
	}
	return found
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

// connectionClosureAllowed records every closure built during tool registration
// that reads connection-level state, keyed "<closure>.<member>", with why it
// cannot leak. A closure that is handed the caller (a context) should call a
// caller-scoped resolver instead; an entry here is for the ones that cannot, or
// that are guarded. The key names the closure, so a NEW closure reading the same
// member is not excused by it. An entry no longer observed fails the test, so the
// list cannot outlive the closure it excuses.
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

// TestConnectionFieldsNotState_NamesRealFieldsAndKeepsStateAsState holds the one
// hand-kept part of the derivation honest: every field it excuses is a field of
// the struct (a renamed field does not leave a silent excuse behind), and the
// per-connection objects that carry a project's or an agent's data stay state,
// so excusing one is a deliberate edit of this test.
func TestConnectionFieldsNotState_NamesRealFieldsAndKeepsStateAsState(t *testing.T) {
	src := parsePackageSource(t)
	if len(src.fields) == 0 {
		t.Fatal("the connSession struct was not found in the parsed source")
	}
	for name := range connectionFieldsNotState {
		if !src.fields[name] {
			t.Errorf("connectionFieldsNotState excuses %q, which is not a connSession field: remove the stale entry", name)
		}
	}
	for _, name := range []string{
		"state", "sessID", "logicalAgents", "pinContest", "shards", "pendingDecl", "sessionProxy", "sessionInv",
		"sessionCache", "readTracker", "writeTracker", "undoStore", "owedDiag", "hintSeen", "hintCache",
		"peerWrites", "chatWatch", "writeLimiter", "xcodeStarted",
	} {
		if !src.isState(name) {
			t.Errorf("%s is the connection's state and must not be excused as wiring", name)
		}
	}
}
