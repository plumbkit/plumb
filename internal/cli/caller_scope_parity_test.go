package cli

// caller_scope_parity_test.go — the registration guard for caller-scoped wiring.
//
// One connection can carry conversations pinned to different projects. A tool
// handed a connSession accessor that takes no ctx — s.workspace,
// s.topologyStoreLive, s.gitPolicy, s.collabPolicy and the like — can only
// answer from the CONNECTION's project, so it serves that project's index,
// policy or memories to every caller. That is how project A's symbols reached an
// agent in project B, B's git ran under A's policy, and B's findings were filed
// in A's memories. Nothing at compile time stops the next registration doing
// the same, so this test walks what registerAllTools actually builds. What it
// forbids is derived from the source (caller_scope_ast_test.go), which also
// checks the closures a reflection walk cannot see into.

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/tools"
)

// connectionStateAccessors are the connSession accessors the guard used to be
// handed by hand, each named by its method, with the value wiring it to a tool
// leaks. The guard no longer reads this list: what it forbids is derived from
// the source (connSource.connectionLevelMethods). It stays as the control that
// the derivation covers everything that was once listed, and that each bound
// method value is recognisable by name (TestCallerScopedToolWiring_DerivedSet
// CoversWhatWasListed).
func connectionStateAccessors(s *connSession) map[string]any {
	return map[string]any{
		"workspace":              s.workspace,
		"topologyStoreLive":      s.topologyStoreLive,
		"gitPolicy":              s.gitPolicy,
		"gitConfig":              s.gitConfig,
		"projectGitStatus":       s.projectGitStatus,
		"collabPolicy":           s.collabPolicy,
		"collabConfig":           s.collabConfig,
		"collabStoreIfExists":    s.collabStoreIfExists,
		"collabStoreCreate":      s.collabStoreCreate,
		"memoryIndexLive":        s.memoryIndexLive,
		"memoryConfig":           s.memoryConfig,
		"acquiredLanguageName":   s.acquiredLanguageName,
		"acquiredLanguageLabels": s.acquiredLanguageLabels,
		"routedLanguageNames":    s.routedLanguageNames,
		"lspWarming":             s.lspWarming,
		"lspDiagMode":            s.lspDiagMode,
		"lspHomeSkipNote":        s.lspHomeSkipNote,
		"pinProvenance":          s.pinProvenance,
		// The connection's own identity: a peer addressed, a note authored or a
		// rename applied through these acts as the CONNECTION's session, which on
		// a shared serve is another conversation's.
		"sessionID":       s.sessionID,
		"sessionName":     s.sessionName,
		"addressableName": s.addressableName,
		"renameSession":   s.renameSession,
		"pinContested":    s.pinContested,
		"isStrict":        s.isStrict,
	}
}

// connectionStateValues are connection-level objects (not funcs) a tool may
// hold, named as connectionStateAccessors are. editsConfig and historyConfig,
// the ctx-less [edits] and [history] accessors, no longer exist: writes
// resolve them per call (writeSettingsFor), so nothing can be wired to them.
func connectionStateValues(s *connSession) map[string]any {
	return map[string]any{
		"sessionInv": s.sessionInv,
	}
}

// connectionWiringAllowed records every place a connection-level accessor is
// still wired, keyed "<surface>.<accessor>", with why it cannot leak. An entry
// no longer observed fails the test, so the list cannot outlive the wiring it
// excuses.
var connectionWiringAllowed = map[string]string{
	// The memory index readers all go through resolveMemoryIndex, which uses
	// the connection's index only when its root IS the caller's workspace and
	// otherwise answers as if there were no index (plain-markdown fallback).
	"read_memory.memoryIndexLive":      "root-checked by resolveMemoryIndex",
	"write_memory.memoryIndexLive":     "root-checked by resolveMemoryIndex",
	"delete_memory.memoryIndexLive":    "root-checked by resolveMemoryIndex",
	"search_memories.memoryIndexLive":  "root-checked by resolveMemoryIndex",
	"workspace_search.memoryIndexLive": "root-checked by resolveMemoryIndex",
	"share_findings.memoryIndexLive":   "root-checked by resolveMemoryIndex",
	"session_start.acquiredLanguageName": "connection-only LSP fact; bindCaller drops it for a caller off the connection's root " +
		"(SessionCallerScope.OnConnectionRoot), and the caller's own server is reported through lspServerIn(ws)",
	"session_start.acquiredLanguageLabels": "connection-only LSP fact; dropped per call by bindCaller off the connection's root",
	"session_start.routedLanguageNames":    "connection-only LSP fact; dropped per call by bindCaller off the connection's root",
	"session_start.lspHomeSkipNote":        "connection-only LSP fact; dropped per call by bindCaller off the connection's root",
	"session_start.pinProvenance":          "the connection's pin provenance; dropped per call by bindCaller off the connection's root",
	// The connection's identity, where what it identifies IS the connection.
	"daemon_info.sessionID": "daemon_info describes the connection (the serve process the agents share), not a project; " +
		"it reports no project data under that identity",
	"daemon_info.sessionName": "daemon_info describes the connection (the serve process the agents share), not a project",
	"write_history.sessionID": "the recorder stamps every write with the connection's session ID and the caller's logical " +
		"agent (conn_history.go), and session:\"self\" narrows by both: the agent half is caller-scoped (WithSelfAgent)",
	"workspace_sessions.sessionID": "the unwired fallback only: WithAgentIdentity (rosterIdentity) answers per call and is " +
		"final, an empty answer included, and WithNamespace replaces the session-row namespace lookup",
	"workspace_sessions.addressableName": "the unwired fallback only: WithAgentName (addressableNameFor) answers per call " +
		"and is final, an empty answer included",
}

// connectionAccessorAllowed excuses an accessor on EVERY surface, for state that
// is per-connection by nature rather than a project's answer, with why.
var connectionAccessorAllowed = map[string]string{
	"pinContested": "whether the connection's own pin is contested by undeclared agents is a fact of the connection; " +
		"it only ever refuses a relative path, never answers with a project's data",
	"sessionInv": "routingInvProxy routes a per-URI lookup to the workspace that holds the URI, and a whole-workspace " +
		"aggregate is read through AllDiagnosticsFor(ctx) (allDiagnosticsAt, and session_start's bindCaller)",

	// Derived from the source (caller_scope_ast_test.go), found wired directly. Each is
	// a fact of the connection and not of a project, or is keyed by what its caller
	// passes rather than by the connection's root.
	"clientNameStr":  "the MCP client the connection is, the same for every agent on it",
	"namespaceID":    "the connection's namespace token, a daemon-level fact the same for every agent on it",
	"proxyVersion":   "the version of the serve proxy carrying the connection: a fact of the transport",
	"protocolStatus": "the protocol the connection negotiated: a fact of the transport",
	"sessionPurpose": "the display tag of the serve's one session row, shown on the dashboard; no project data",
	"setPurpose":     "sets that display tag; no project data",
	"onPinConflict":  "records a refused re-pin as a health note on the connection's own session, for the dashboard",
	"refuseHomeRoots": "[walk] refuse_home_roots only suppresses a macOS consent prompt; the path policy never consults " +
		"it, so it cannot widen access (a Preference key)",
	"collabGlobalCreate":   "the daemon-level cross-project store, not a project's",
	"collabGlobalIfExists": "the daemon-level cross-project store, not a project's",
	"nsGlobalReader":       "the daemon-level cross-project store narrowed to the namespace, not a project's",
	"resolvePeer": "looks a peer up by name in the daemon's session directory inside the connection's namespace; " +
		"the directory is not a project's",
	"persistRead": "the sink of the connection's own read tracker, which records reads under the connection's root only; " +
		"a caller on another root is handed its own tracker (readTrackerFor), persisted by persistReadShard",
	"outsideWorkspaceLabel": "adds a short label to a read path the caller's own boundary guard already admitted; " +
		"it labels, and never returns content",
	"topologyStoreForRoot":            "keyed by the root its caller passes (the calling agent's own), not the connection's",
	"lspServerIn":                     "keyed by the workspace its caller passes (session_start reports the caller's own)",
	"lspWarmingIn":                    "keyed by the workspace its caller passes (session_start reports the caller's own)",
	"lspDiagModeIn":                   "keyed by the workspace its caller passes (session_start reports the caller's own)",
	"lspGoWorkOffIn":                  "keyed by the workspace its caller passes (session_start reports the caller's own)",
	"collabStoreIfExistsForWorkspace": "keyed by the workspace its caller passes (workspace_sessions lists the caller's own)",
}

// connectionWired lists every "<surface>.<accessor>" where a registered tool,
// the resource provider or a prompt holds one of the connection-level methods
// (src.connectionLevelMethods) or objects. It walks func values and pointers
// held directly or in nested option structs, slices and maps of the tools,
// memory and mcp packages.
//
// A bound method value is recognised by the method it wraps (boundMethodName).
//
// Blind spot: a CLOSURE cannot be inspected. Reflection sees a func literal as
// an opaque code pointer, not the accessors it calls or the variables it
// captured, so a closure that calls s.workspace() passes this walk. The source
// scan in caller_scope_ast_test.go reads those closures instead
// (TestCallerScopedToolWiring_ClosuresReadNoUnexcusedConnectionState), and a
// write setting is checked by identity against its resolver
// (caller_scope_write_settings_test.go).
func connectionWired(src *connSource, s *connSession, srv *mcp.Server) []string {
	forbidden := src.connectionLevelMethods()
	objects := map[uintptr]string{}
	for name, v := range connectionStateValues(s) {
		if rv := reflect.ValueOf(v); rv.Kind() == reflect.Pointer && !rv.IsNil() {
			objects[rv.Pointer()] = name
		}
	}
	found := map[string]bool{}
	walk := func(surface string, v reflect.Value) {
		w := wiringWalker{forbidden: forbidden, objects: objects, seen: map[uintptr]bool{}, hit: func(name string) { found[surface+"."+name] = true }}
		w.walk(v, 0)
	}
	for _, name := range srv.ToolNames() {
		tool, _ := srv.Lookup(name)
		walk(name, reflect.ValueOf(tool))
	}
	walk("resources", reflect.ValueOf(srv.Resources))
	prompts := reflect.ValueOf(srv).Elem().FieldByName("prompts")
	for it := prompts.MapRange(); it.Next(); {
		walk("prompt:"+it.Key().String(), it.Value())
	}
	out := make([]string, 0, len(found))
	for k := range found {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// wiringWalker descends a registered value looking for bound method values of the
// forbidden connSession methods, and for the connection's own objects.
type wiringWalker struct {
	forbidden map[string]bool
	objects   map[uintptr]string
	seen      map[uintptr]bool
	hit       func(name string)
}

// walkedPackages are the packages whose option structs carry wiring. Values of
// other packages (an LSP proxy, a cache, the connSession itself) are state, not
// wiring, and are not descended into.
var walkedPackages = []string{"/internal/tools", "/internal/memory", "/internal/mcp"}

func (w *wiringWalker) walk(v reflect.Value, depth int) {
	if !v.IsValid() || depth > 8 {
		return
	}
	switch v.Kind() {
	case reflect.Func:
		if !v.IsNil() {
			if name := boundMethodName(v); name != "" && w.forbidden[name] {
				w.hit(name)
			}
		}
	case reflect.Interface:
		if !v.IsNil() {
			w.walk(v.Elem(), depth+1)
		}
	case reflect.Pointer:
		if v.IsNil() {
			return
		}
		if name, bad := w.objects[v.Pointer()]; bad {
			w.hit(name)
		}
		if w.seen[v.Pointer()] || !walkable(v.Type().Elem()) {
			return
		}
		w.seen[v.Pointer()] = true
		w.walk(v.Elem(), depth+1)
	case reflect.Struct:
		if !walkable(v.Type()) {
			return
		}
		for i := range v.NumField() {
			w.walk(v.Field(i), depth+1)
		}
	case reflect.Slice, reflect.Array:
		for i := range min(v.Len(), 64) {
			w.walk(v.Index(i), depth+1)
		}
	case reflect.Map:
		n := 0
		for it := v.MapRange(); it.Next() && n < 64; n++ {
			w.walk(it.Key(), depth+1)
			w.walk(it.Value(), depth+1)
		}
	}
}

func walkable(t reflect.Type) bool {
	if t.Name() == "" {
		return true // an unnamed struct or slice: walk what it holds
	}
	for _, p := range walkedPackages {
		if strings.HasSuffix(t.PkgPath(), p) {
			return true
		}
	}
	return false
}

// TestCallerScopedToolWiring fails when a registered tool, the MCP resource
// provider or a prompt is wired to an accessor that answers for the connection's
// project rather than the caller's, unless the entry is allowed above with the
// reason it cannot leak.
func TestCallerScopedToolWiring(t *testing.T) {
	s, srv := buildTestConnSession(t)
	if len(srv.ToolNames()) == 0 || srv.Resources == nil {
		t.Fatal("registerAllTools registered nothing to inspect")
	}
	bad, stale := unexcusedWiring(connectionWired(parsePackageSource(t), s, srv))
	for _, site := range bad {
		t.Errorf("%s is wired to the connection-level accessor %q: it answers every caller on the connection from "+
			"the connection's project. Wire the caller-scoped resolver (conn_caller_scope.go) instead, or record in "+
			"connectionWiringAllowed why it cannot leak", strings.SplitN(site, ".", 2)[0], strings.SplitN(site, ".", 2)[1])
	}
	for _, entry := range stale {
		t.Errorf("an allowance excuses %s, which is no longer wired: remove the stale entry", entry)
	}
}

// unexcusedWiring splits the wired sites into those no allowance excuses, and
// the allowances (site or accessor) that excuse nothing that is wired.
func unexcusedWiring(sites []string) (bad, stale []string) {
	observed := map[string]bool{}
	for _, site := range sites {
		observed[site] = true
		accessor := strings.SplitN(site, ".", 2)[1]
		if _, ok := connectionAccessorAllowed[accessor]; ok {
			observed[accessor] = true
			continue
		}
		if _, ok := connectionWiringAllowed[site]; !ok {
			bad = append(bad, site)
		}
	}
	for site := range connectionWiringAllowed {
		if !observed[site] {
			stale = append(stale, site)
		}
	}
	for accessor := range connectionAccessorAllowed {
		if !observed[accessor] {
			stale = append(stale, accessor)
		}
	}
	sort.Strings(stale)
	return bad, stale
}

// TestCallerScopedToolWiring_SeesIntoMapsAndObjects is the control for the
// walker's reach: a connection accessor held only as a map value, and the
// connection's diagnostics object held through an interface, are both found.
func TestCallerScopedToolWiring_SeesIntoMapsAndObjects(t *testing.T) {
	s, _ := buildTestConnSession(t)
	forbidden := parsePackageSource(t).connectionLevelMethods()
	objects := map[uintptr]string{reflect.ValueOf(s.sessionInv).Pointer(): "sessionInv"}
	found := map[string]bool{}
	w := wiringWalker{forbidden: forbidden, objects: objects, seen: map[uintptr]bool{}, hit: func(n string) { found[n] = true }}
	held := struct {
		ByName map[string]func() string
		Diag   any
	}{ByName: map[string]func() string{"x": s.sessionName}, Diag: s.sessionInv}
	w.walk(reflect.ValueOf(held), 0)
	for _, want := range []string{"sessionName", "sessionInv"} {
		if !found[want] {
			t.Errorf("the walker missed %s (found %v)", want, found)
		}
	}
}

// TestCallerScopedToolWiring_DetectsAConnectionWiredTool is the guard's control:
// re-registering one tool the way the git tool was wired before — with the
// connection's policy — must be reported, or the guard proves nothing.
func TestCallerScopedToolWiring_DetectsAConnectionWiredTool(t *testing.T) {
	s, srv := buildTestConnSession(t)
	srv.Register(tools.NewGit(s.buildWriteDeps(), s.gitPolicy).WithSession(s.sessionID, s.sessionName))
	srv.Register(tools.NewShareFindings(tools.ShareFindingsDeps{Workspace: s.workspace, Policy: s.collabPolicy}))
	// multiplexesConversations was never on the hand-kept list: it is found because
	// it is derived as connection-level.
	srv.Register(tools.NewSearchInFiles(s.workspaceFor, s.sessionProxy, s.sessionCache, s.ttl).WithContested(s.multiplexesConversations))
	bad, _ := unexcusedWiring(connectionWired(parsePackageSource(t), s, srv))
	got := fmt.Sprint(bad)
	for _, want := range []string{
		"git.gitPolicy", "share_findings.workspace", "share_findings.collabPolicy", "git.sessionID", "git.sessionName",
		"search_in_files.multiplexesConversations",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the guard did not report %s for a deliberately connection-wired tool; it reported %s", want, got)
		}
	}
}

// TestCallerScopeResolversAreWired holds the caller scopes the git tool and
// session_start are registered with complete: an unset resolver silently falls
// back to the connection-level accessor the scope exists to replace.
func TestCallerScopeResolversAreWired(t *testing.T) {
	s, _ := buildTestConnSession(t)
	g := s.gitCallerScope()
	if g.Policy == nil || g.Project == nil || g.Intents == nil || g.CollabStore == nil || g.HintBudget == nil || g.IntentAuthor == nil {
		t.Errorf("gitCallerScope leaves a resolver unset: %+v", g)
	}
	ss := s.sessionStartCallerScope()
	if ss.OnConnectionRoot == nil || ss.GitPolicy == nil || ss.ProjectGit == nil || ss.Collab == nil {
		t.Errorf("sessionStartCallerScope leaves a resolver unset: %+v", ss)
	}
	d := s.shareFindingsDeps()
	if d.WorkspaceFor == nil || d.SessionIDFor == nil || d.PolicyFor == nil || d.GeneratedMemoryKeepFor == nil {
		t.Errorf("shareFindingsDeps leaves a resolver unset")
	}
	if d.Workspace != nil || d.Policy != nil || d.SessionID != nil {
		t.Errorf("shareFindingsDeps wires a connection-level fallback")
	}
}
