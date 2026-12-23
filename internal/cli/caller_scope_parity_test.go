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
	"slices"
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

// wiringAllowance excuses one connection-level accessor on the named surfaces
// (a tool, the resource provider "resources", or "prompt:<name>"), with why it
// cannot leak there.
type wiringAllowance struct {
	accessor string
	surfaces []string
	reason   string
}

// contestedPinTools are the tools a relative path can reach a project through, each handed the
// contested-pin refusal.
var contestedPinTools = []string{
	"call_hierarchy", "change_set", "context_for_task", "copy_file", "delete_file", "delete_memory", "diagnostics",
	"edit_file", "explain_symbol", "file_diff", "file_outline", "file_status", "find_files", "find_references",
	"find_replace", "get_definition", "git", "git_init", "insert_after_symbol", "insert_before_symbol",
	"lsp_query", "minimal_diff_review", "move_symbol", "mutation_test", "read_file", "read_multiple_files",
	"read_symbol", "rename_file", "rename_symbol", "replace_symbol_body", "run_task", "safe_delete_symbol",
	"search_in_files", "transaction_apply", "type_hierarchy", "undo_edit", "workspace_symbols", "write_file",
	"write_history", "write_memory",
}

// readTrackingTools are the tools that record or check a read against the connection read tracker,
// whose sink persists reads.
var readTrackingTools = []string{
	"change_set", "context_for_task", "copy_file", "delete_file", "delete_memory", "edit_file", "find_replace", "git",
	"git_init", "insert_after_symbol", "insert_before_symbol", "move_symbol", "mutation_test", "read_file",
	"read_multiple_files", "read_symbol", "rename_file", "rename_symbol", "replace_symbol_body", "run_task",
	"safe_delete_symbol", "transaction_apply", "undo_edit", "write_file", "write_memory",
}

// diagnosticsOpenerTools are the tools handed the connection's diagnostics routing proxy, to open a
// file in the server that holds it.
var diagnosticsOpenerTools = []string{
	"change_set", "copy_file", "delete_file", "delete_memory", "diagnostics", "edit_file", "find_replace", "git", "git_init",
	"insert_after_symbol", "insert_before_symbol", "move_symbol", "mutation_test", "rename_file",
	"rename_symbol", "replace_symbol_body", "run_task", "safe_delete_symbol", "session_start",
	"transaction_apply", "undo_edit", "write_file", "write_memory",
}

// connectionWiringAllowances records every place a connection-level accessor is
// wired. An accessor is excused on the surfaces listed and nowhere else: a new tool
// wired to the same accessor is not excused by the tools already listed, and must be
// added here with the reason it cannot leak. An entry no longer observed fails the
// test, so the list cannot outlive the wiring it excuses.
var connectionWiringAllowances = []wiringAllowance{
	{
		accessor: "acquiredLanguageName", surfaces: []string{"session_start"},
		reason: "connection-only LSP fact; bindCaller drops it for a caller off the connection's root " +
			"(SessionCallerScope.OnConnectionRoot), and the caller's own server is reported through " +
			"lspServerIn(ws)",
	},
	{
		accessor: "acquiredLanguageLabels", surfaces: []string{"session_start"},
		reason: "connection-only LSP fact; dropped per call by bindCaller off the connection's root",
	},
	{
		accessor: "routedLanguageNames", surfaces: []string{"session_start"},
		reason: "connection-only LSP fact; dropped per call by bindCaller off the connection's root",
	},
	{
		accessor: "lspHomeSkipNote", surfaces: []string{"session_start"},
		reason: "connection-only LSP fact; dropped per call by bindCaller off the connection's root",
	},
	{
		accessor: "pinProvenance", surfaces: []string{"session_start"},
		reason: "the connection's pin provenance; dropped per call by bindCaller off the connection's " +
			"root",
	},
	{
		accessor: "lspServerIn", surfaces: []string{"session_start"},
		reason: "keyed by the workspace its caller passes (session_start reports the caller's own)",
	},
	{
		accessor: "lspWarmingIn", surfaces: []string{"session_start"},
		reason: "keyed by the workspace its caller passes (session_start reports the caller's own)",
	},
	{
		accessor: "lspDiagModeIn", surfaces: []string{"session_start"},
		reason: "keyed by the workspace its caller passes (session_start reports the caller's own)",
	},
	{
		accessor: "lspGoWorkOffIn", surfaces: []string{"session_start"},
		reason: "keyed by the workspace its caller passes (session_start reports the caller's own)",
	},
	{
		accessor: "refuseHomeRoots", surfaces: []string{"session_start"},
		reason: "[walk] refuse_home_roots only suppresses a macOS consent prompt; the path policy never " +
			"consults it, so it cannot widen access (a Preference key)",
	},
	{
		accessor: "memoryIndexLive", surfaces: []string{"delete_memory", "read_memory", "search_memories", "share_findings", "workspace_search", "write_memory"},
		reason: "root-checked by resolveMemoryIndex, which uses the connection's index only when its root " +
			"IS the caller's workspace and otherwise answers as if there were no index (plain- " +
			"markdown fallback)",
	},
	{
		accessor: "sessionID", surfaces: []string{"daemon_info"},
		reason: "daemon_info describes the connection (the serve process the agents share), not a " +
			"project; it reports no project data under that identity",
	},
	{
		accessor: "sessionName", surfaces: []string{"daemon_info"},
		reason: "daemon_info describes the connection (the serve process the agents share), not a project",
	},
	{
		accessor: "sessionID", surfaces: []string{"write_history"},
		reason: "the recorder stamps every write with the connection's session ID and the caller's " +
			"logical agent (conn_history.go), and session:\"self\" narrows by both: the agent half is " +
			"caller-scoped (WithSelfAgent)",
	},
	{
		accessor: "sessionID", surfaces: []string{"workspace_sessions"},
		reason: "the unwired fallback only: WithAgentIdentity (rosterIdentity) answers per call and is " +
			"final, an empty answer included, and WithNamespace replaces the session-row namespace " +
			"lookup",
	},
	{
		accessor: "addressableName", surfaces: []string{"workspace_sessions"},
		reason: "the unwired fallback only: WithAgentName (addressableNameFor) answers per call and is " +
			"final, an empty answer included",
	},
	{
		accessor: "protocolStatus", surfaces: []string{"daemon_info"},
		reason: "the protocol the connection negotiated: a fact of the transport",
	},
	{
		accessor: "proxyVersion", surfaces: []string{"daemon_info"},
		reason: "the version of the serve proxy carrying the connection: a fact of the transport",
	},
	{
		accessor: "sessionPurpose", surfaces: []string{"daemon_info"},
		reason: "the display tag of the serve's one session row, shown on the dashboard; no project data",
	},
	{
		accessor: "namespaceID", surfaces: []string{"session_start", "workspace_sessions"},
		reason: "the connection's namespace token, a daemon-level fact the same for every agent on it",
	},
	{
		accessor: "clientNameStr", surfaces: []string{"read_file", "read_multiple_files", "read_symbol", "session_start"},
		reason: "the MCP client the connection is, the same for every agent on it",
	},
	{
		accessor: "collabGlobalCreate", surfaces: []string{"check_messages", "leave_note", "share_intent"},
		reason: "the daemon-level cross-project store, not a project's",
	},
	{
		accessor: "collabGlobalIfExists", surfaces: []string{"check_messages", "leave_note", "share_intent", "workspace_sessions"},
		reason: "the daemon-level cross-project store, not a project's",
	},
	{
		accessor: "nsGlobalReader", surfaces: []string{"check_messages", "leave_note", "share_intent"},
		reason: "the daemon-level cross-project store narrowed to the namespace, not a project's",
	},
	{
		accessor: "resolvePeer", surfaces: []string{"check_messages", "leave_note", "share_intent"},
		reason: "looks a peer up by name in the daemon's session directory inside the connection's " +
			"namespace; the directory is not a project's",
	},
	{
		accessor: "collabStoreIfExistsForWorkspace", surfaces: []string{"workspace_sessions"},
		reason: "keyed by the workspace its caller passes (workspace_sessions lists the caller's own)",
	},
	{
		accessor: "topologyStoreForRoot", surfaces: []string{"context_for_task"},
		reason: "keyed by the root its caller passes (the calling agent's own), not the connection's",
	},
	{
		accessor: "pinContested", surfaces: contestedPinTools,
		reason: "whether the connection's own pin is contested by undeclared agents is a fact of the " +
			"connection; it only ever refuses a relative path, never answers with a project's data",
	},
	{
		accessor: "persistRead", surfaces: readTrackingTools,
		reason: "the sink of the connection's own read tracker, which records reads under the " +
			"connection's root only; a caller on another root is handed its own tracker " +
			"(readTrackerFor), persisted by persistReadShard",
	},
	{
		accessor: "sessionInv", surfaces: diagnosticsOpenerTools,
		reason: "routingInvProxy routes a per-URI lookup to the workspace that holds the URI, and a " +
			"whole-workspace aggregate is read through AllDiagnosticsFor(ctx) (allDiagnosticsAt, and " +
			"session_start's bindCaller)",
	},
}

// connectionWiringAllowed is connectionWiringAllowances keyed "<surface>.<accessor>".
var connectionWiringAllowed = expandWiringAllowances(connectionWiringAllowances)

// expandWiringAllowances keys the allowances by surface and accessor. A pair
// excused twice is a mistake the list must not hide, so it panics.
func expandWiringAllowances(list []wiringAllowance) map[string]string {
	out := map[string]string{}
	for _, a := range list {
		for _, surface := range a.surfaces {
			key := surface + "." + a.accessor
			if _, dup := out[key]; dup {
				panic("connectionWiringAllowances excuses " + key + " twice")
			}
			out[key] = a.reason
		}
	}
	return out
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
// project rather than the caller's, unless that accessor is allowed on that
// surface above with the reason it cannot leak.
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

// unexcusedWiring splits the wired sites into those no allowance excuses, and the
// allowances that excuse nothing that is wired.
func unexcusedWiring(sites []string) (bad, stale []string) {
	observed := map[string]bool{}
	for _, site := range sites {
		observed[site] = true
		if _, ok := connectionWiringAllowed[site]; !ok {
			bad = append(bad, site)
		}
	}
	for site := range connectionWiringAllowed {
		if !observed[site] {
			stale = append(stale, site)
		}
	}
	sort.Strings(bad)
	sort.Strings(stale)
	return bad, stale
}

// TestUnexcusedWiring_AnAccessorIsExcusedOnlyWhereItIsListed is the control for
// the allowances being keyed by surface: an accessor excused on read_file is not
// excused on a tool nobody has listed it for, so a new surface wired to it must
// say why it cannot leak, and a listed surface that stops being wired is stale.
func TestUnexcusedWiring_AnAccessorIsExcusedOnlyWhereItIsListed(t *testing.T) {
	const listed, unlisted = "read_file.clientNameStr", "search_in_files.clientNameStr"
	if _, ok := connectionWiringAllowed[listed]; !ok {
		t.Fatalf("precondition: %s should be allowed", listed)
	}
	if _, ok := connectionWiringAllowed[unlisted]; ok {
		t.Fatalf("precondition: %s should not be allowed", unlisted)
	}
	bad, stale := unexcusedWiring([]string{listed, unlisted})
	if len(bad) != 1 || bad[0] != unlisted {
		t.Errorf("a surface the accessor is not listed for was excused: reported %v, want [%s]", bad, unlisted)
	}
	// The tools it IS listed for but that are not wired here are stale; the one wired is not.
	if !slices.Contains(stale, "read_symbol.clientNameStr") {
		t.Errorf("a listed surface that is no longer wired was not reported stale: %v", stale)
	}
	if slices.Contains(stale, listed) {
		t.Errorf("a surface that is wired was reported stale: %s", listed)
	}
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
