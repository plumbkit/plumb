package cli

// caller_scope_fixture_test.go — the controls for the registration guard: source
// with one closure of each shape the scan has to tell apart, parsed and never
// compiled. A scan that finds nothing would pass the real source too, so each
// shape the guard claims to catch is planted here and must be reported, and each
// lookalike that is not a read of the connection's state must not be.

import (
	"reflect"
	"strings"
	"testing"
)

// miswiredFixture is registration source with one closure of each shape.
const miswiredFixture = `package cli

type connSession struct {
	state       int
	readTracker int
	pool        int
}

func (s *connSession) view() int { return s.state }

// connection-level, directly
func (s *connSession) workspace() string { _ = s.view(); return "" }

// connection-level, transitively
func (s *connSession) workspaceVia() string { return s.workspace() }

// takes a context and consults it: caller-scoped
func (s *connSession) workspaceFor(ctx context.Context) string { return pick(ctx, s.workspace()) }

// takes a context and does not consult it: connection-level
func (s *connSession) ignoresCtx(_ context.Context) string { return s.workspace() }
func (s *connSession) unusedCtx(ctx context.Context) string { return s.workspace() }

// takes a context and only asks whether to stop, or discards it: connection-level
func (s *connSession) incidentalCtx(ctx context.Context) string {
	if ctx.Err() != nil {
		return ""
	}
	return s.workspace()
}
func (s *connSession) discardedCtx(ctx context.Context) string { _ = ctx; return s.workspace() }

// touches nothing of the connection's
func (s *connSession) helper() int { return 1 }

// reads only a field that is daemon wiring (connectionFieldsNotState)
func (s *connSession) wiring() int { return s.pool }

// a caller-scoped resolver that falls back to the connection's own field
func (s *connSession) trackerFor(ctx context.Context) int { return pick(ctx, s.readTracker) }

// a function handed the connection: connection-level, and a caller-scoped one
func connHelper(s *connSession) string { return s.workspace() }
func connScoped(ctx context.Context, s *connSession) string { return lookup(ctx, s.state) }

func registerMore(s *connSession, srv *Server) {
	srv.Register(NewTool().WithViaFree(func() string { return s.workspace() }))
}

func (s *connSession) registerAllTools(srv *Server) {
	srv.Register(NewTool().WithDirect(func(ctx context.Context) string { return s.workspace() }))
	srv.Register(NewTool().WithTransitive(func() string { return s.workspaceVia() }))
	srv.Register(NewTool().WithIgnored(func(ctx context.Context) string { return s.ignoresCtx(ctx) }))
	srv.Register(NewTool().WithUnused(func(ctx context.Context) string { return s.unusedCtx(ctx) }))
	srv.Register(NewTool().WithIncidental(func(ctx context.Context) string { return s.incidentalCtx(ctx) }))
	srv.Register(NewTool().WithDiscarded(func(ctx context.Context) string { return s.discardedCtx(ctx) }))
	srv.Register(NewTool().WithCallerScoped(func(ctx context.Context) string { return s.workspaceFor(ctx) }))
	srv.Register(NewTool().WithHelper(func() int { return s.helper() }))
	named := func() int { return s.view() }
	srv.Register(NewTool().WithNamed(named))
	srv.Register(NewTool(s.buildDeps()))

	// a field read
	srv.Register(NewTool().WithField(func() int { return s.readTracker }))
	srv.Register(NewTool().WithWiring(func() int { return s.pool }))
	srv.Register(NewTool().WithWiringMethod(func() int { return s.wiring() }))
	srv.Register(NewTool().WithFieldFallback(func(ctx context.Context) int { return s.trackerFor(ctx) }))

	// the connection handed to a function
	srv.Register(NewTool().WithFreeFn(func() string { return connHelper(s) }))
	srv.Register(NewTool().WithFreeScoped(func(ctx context.Context) string { return connScoped(ctx, s) }))
	srv.Register(NewTool().WithUnknownFn(func() int { return pkg.Anything(s) }))
	srv.Register(NewTool().WithHeld(func() *connSession { return s }))
	registerMore(s, srv)

	// a value read from the connection at registration, and captured
	ws0 := s.workspace()
	srv.Register(NewTool().WithCaptured(func() string { return ws0 }))
	ws1 := ws0 + "/sub"
	srv.Register(NewTool().WithPropagated(func() string { return ws1 }))
	var tracker = s.readTracker
	srv.Register(NewTool().WithCapturedField(func() int { return tracker }))
	notState := s.helper()
	srv.Register(NewTool().WithCapturedStateless(func() int { return notState }))
	scoped := s.workspaceFor(ctx0)
	srv.Register(NewTool().WithCapturedScoped(func() string { return scoped }))

	// the connection itself, under another name or inside another value
	alias := s
	srv.Register(NewTool().WithAliased(func() string { return alias.workspace() }))
	again := alias
	srv.Register(NewTool().WithAliasOfAlias(func() string { return again.workspace() }))
	holder := &connHolder{conn: s}
	srv.Register(NewTool().WithStructHeld(func() string { return holder.conn.workspace() }))
	handedOn := pkg.Wrap(s)
	srv.Register(NewTool().WithHandedOn(func() string { return handedOn.Name() }))

	// values that only look like it: not the connection
	number := len(srv.names)
	srv.Register(NewTool().WithUnrelated(func() int { return number }))
	computed := connScoped(ctx0, s)
	srv.Register(NewTool().WithComputedByScoped(func() string { return computed }))
}

type connHolder struct{ conn *connSession }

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
// method, through a context they ignore, only ask whether to stop or discard,
// assigned to a variable, built by a method registration calls, reading a field
// of the connection, handed to a function that answers for it, holding the
// connection, or reading a value captured at registration, are all reported; and
// the caller-scoped, wiring-only and stateless ones are not. Without it a scan
// that finds nothing would pass.
func TestCallerScopedToolWiring_ClosureScanCatchesAMiswiredClosure(t *testing.T) {
	src := parseFixtureSource(t, miswiredFixture)
	reads := src.closureReads("registerAllTools")
	for _, tc := range []struct{ shape, want string }{
		{"a direct call", "WithDirect.workspace"},
		{"a transitive call", "WithTransitive.workspaceVia"},
		{"a context it ignores", "WithIgnored.ignoresCtx"},
		{"a context it never reads", "WithUnused.unusedCtx"},
		{"a context it only asks whether to stop", "WithIncidental.incidentalCtx"},
		{"a context it discards", "WithDiscarded.discardedCtx"},
		{"a closure assigned to a variable", "named.view"},
		{"a closure built by a method registration calls", "Filled.workspace"},
		{"a field of the connection", "WithField.readTracker"},
		{"a function handed the connection", "WithFreeFn.connHelper"},
		{"the connection handed to a function the package does not declare", "WithUnknownFn.Anything(s)"},
		{"the connection held", "WithHeld.s"},
		{"a closure built by a function registration calls", "WithViaFree.workspace"},
		{"a value captured at registration", "WithCaptured.workspace"},
		{"a value derived from one captured at registration", "WithPropagated.workspace"},
		{"a field captured at registration", "WithCapturedField.readTracker"},
		{"the connection under another name", "WithAliased.s"},
		{"the connection under another name, itself aliased", "WithAliasOfAlias.s"},
		{"the connection inside another value", "WithStructHeld.s"},
		{"the connection handed to code the package does not declare, and what it returned", "WithHandedOn.Wrap(s)"},
	} {
		if !reads[tc.want] {
			t.Errorf("the scan missed %s (%s); it found %v", tc.want, tc.shape, sortedKeys(reads))
		}
	}
	for _, tc := range []struct{ lookalike, not string }{
		{"a caller-scoped resolver", "WithCallerScoped.workspaceFor"},
		{"a method that touches nothing", "WithHelper.helper"},
		{"a field that is daemon wiring", "WithWiring.pool"},
		{"a method that reads only that field", "WithWiringMethod.wiring"},
		{"a caller-scoped resolver that falls back to a field", "WithFieldFallback.trackerFor"},
		{"a caller-scoped function handed the connection", "WithFreeScoped.connScoped"},
		{"a method registration does not call outside a closure", "NeverScanned.workspace"},
		{"a captured value that is stateless", "WithCapturedStateless.helper"},
		{"a captured value from a caller-scoped resolver", "WithCapturedScoped.workspaceFor"},
	} {
		if reads[tc.not] {
			t.Errorf("the scan reported %s, %s, which is not a read of the connection's state", tc.not, tc.lookalike)
		}
	}
	// Closures that read a captured value which is not the connection or its state
	// are not reported at all, under any name.
	for _, closure := range []string{"WithUnrelated", "WithComputedByScoped"} {
		for read := range reads {
			if strings.HasPrefix(read, closure+".") {
				t.Errorf("the scan reported %s, a closure that captures a value which is not the connection's", read)
			}
		}
	}
	bad, _ := unexcusedClosureReads(reads)
	if len(bad) != len(reads) {
		t.Errorf("an unexcused fixture closure was excused: reported %v of %v", bad, sortedKeys(reads))
	}
}

// TestCallerScopedToolWiring_ClassificationFollowsWhatAFunctionReads is the
// control for the classification the reflection walk forbids by: a method or
// function that reaches the connection's state directly, through a field, through
// another such function, or through a context it does not consult answers for the
// connection; one that consults its context, or touches nothing, does not.
func TestCallerScopedToolWiring_ClassificationFollowsWhatAFunctionReads(t *testing.T) {
	src := parseFixtureSource(t, miswiredFixture)
	level, levelFn := src.connectionLevelMethods(), src.levelFn
	for _, want := range []string{"view", "workspace", "workspaceVia", "ignoresCtx", "unusedCtx", "incidentalCtx", "discardedCtx"} {
		if !level[want] {
			t.Errorf("%s should be connection-level; the derived set is %v", want, sortedKeys(level))
		}
	}
	for _, not := range []string{"workspaceFor", "helper", "wiring", "trackerFor"} {
		if level[not] {
			t.Errorf("%s should not be connection-level", not)
		}
	}
	for _, want := range []string{"connHelper", "registerMore"} {
		if !levelFn[want] {
			t.Errorf("the function %s should be connection-level; the derived set is %v", want, sortedKeys(levelFn))
		}
	}
	if levelFn["connScoped"] {
		t.Error("connScoped consults its context and should not be connection-level")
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
		"outsideWorkspaceLabelFor", "setPurposeFor",
	} {
		if !src.isCallerScoped(resolver) {
			t.Errorf("%s should read the caller's context", resolver)
		}
		if derived[resolver] {
			t.Errorf("the caller-scoped resolver %s is derived as connection-level", resolver)
		}
	}
}
