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
// the same, so this test walks what registerAllTools actually builds.

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/tools"
)

// connectionStateAccessors are the connSession accessors that answer for the
// connection's project and cannot tell callers apart. Each is named by the
// method; the value is what wiring it to a tool leaks.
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
		"lspHomeSkipNote":        s.lspHomeSkipNote,
		"pinProvenance":          s.pinProvenance,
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
}

// connectionWired lists every "<surface>.<accessor>" where a registered tool,
// the resource provider or a prompt holds one of the connection-level accessors.
// It walks func values held directly or in nested option structs of the tools,
// memory and mcp packages; a closure that CALLS such an accessor is beyond what
// reflection can see, which is why the accessors the closures in
// registerAllTools call are themselves caller-scoped (see conn_caller_scope.go).
func connectionWired(s *connSession, srv *mcp.Server) []string {
	forbidden := map[uintptr]string{}
	for name, fn := range connectionStateAccessors(s) {
		forbidden[reflect.ValueOf(fn).Pointer()] = name
	}
	found := map[string]bool{}
	walk := func(surface string, v reflect.Value) {
		w := wiringWalker{forbidden: forbidden, seen: map[uintptr]bool{}, hit: func(name string) { found[surface+"."+name] = true }}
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

// wiringWalker descends a registered value looking for forbidden func values.
type wiringWalker struct {
	forbidden map[uintptr]string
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
			if name, bad := w.forbidden[v.Pointer()]; bad {
				w.hit(name)
			}
		}
	case reflect.Interface:
		if !v.IsNil() {
			w.walk(v.Elem(), depth+1)
		}
	case reflect.Pointer:
		if v.IsNil() || w.seen[v.Pointer()] || !walkable(v.Type().Elem()) {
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
	observed := map[string]bool{}
	for _, site := range connectionWired(s, srv) {
		observed[site] = true
		if _, ok := connectionWiringAllowed[site]; !ok {
			t.Errorf("%s is wired to the connection-level accessor %q: it answers every caller on the connection from "+
				"the connection's project. Wire the caller-scoped resolver (conn_caller_scope.go) instead, or record in "+
				"connectionWiringAllowed why it cannot leak", strings.SplitN(site, ".", 2)[0], strings.SplitN(site, ".", 2)[1])
		}
	}
	for site := range connectionWiringAllowed {
		if !observed[site] {
			t.Errorf("connectionWiringAllowed excuses %s, which is no longer wired: remove the stale entry", site)
		}
	}
}

// TestCallerScopedToolWiring_DetectsAConnectionWiredTool is the guard's control:
// re-registering one tool the way the git tool was wired before — with the
// connection's policy — must be reported, or the guard proves nothing.
func TestCallerScopedToolWiring_DetectsAConnectionWiredTool(t *testing.T) {
	s, srv := buildTestConnSession(t)
	srv.Register(tools.NewGit(s.buildWriteDeps(), s.gitPolicy))
	srv.Register(tools.NewShareFindings(tools.ShareFindingsDeps{Workspace: s.workspace, Policy: s.collabPolicy}))
	got := fmt.Sprint(connectionWired(s, srv))
	for _, want := range []string{"git.gitPolicy", "share_findings.workspace", "share_findings.collabPolicy"} {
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
	if g.Policy == nil || g.Project == nil || g.Intents == nil || g.CollabStore == nil || g.HintBudget == nil {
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
