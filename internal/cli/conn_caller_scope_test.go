package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/testkit"
)

// callerScopeConn is a connection whose own project is A (conv-a, the
// connection's) with conv-b pinned to project B on a shard of its own.
type callerScopeConn struct {
	s            *connSession
	rootA, rootB string
	ctxA, ctxB   context.Context
}

func newCallerScopeConn(t *testing.T, pool *topologyPool) callerScopeConn {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	s := newConnSession(context.Background(), detectTestPool(), pool, config.NewStore(config.Defaults()), nil, nil, newSharedBudgets())
	t.Cleanup(s.close)
	c := callerScopeConn{
		s: s, rootA: testkit.TempDir(t), rootB: testkit.TempDir(t),
		ctxA: mcp.WithLogicalAgent(context.Background(), "conv-a"),
		ctxB: mcp.WithLogicalAgent(context.Background(), "conv-b"),
	}
	testkit.GitDir(t, c.rootA)
	testkit.GitDir(t, c.rootB)
	return c
}

// pinB pins conv-b to project B after the connection is set up on A.
func (c callerScopeConn) pinB(t *testing.T) {
	t.Helper()
	c.s.recordLogicalAgentAttach("conv-a")
	c.s.recordLogicalAgentAttach("conv-b")
	if _, err := c.s.repinWorkspace(c.ctxB, c.rootB, "", true, false); err != nil {
		t.Fatalf("conv-b pins project B: %v", err)
	}
	if got := c.s.workspaceFor(c.ctxB); got != c.rootB {
		t.Fatalf("conv-b resolves to %q, want %q", got, c.rootB)
	}
	if got := c.s.workspaceFor(c.ctxA); got != c.rootA {
		t.Fatalf("conv-a resolves to %q, want %q", got, c.rootA)
	}
}

func TestTopologyStoreFor_AnswersForTheCallersRoot(t *testing.T) {
	pool := newTopologyPool(enabledTopologyConfig())
	t.Cleanup(pool.StopAll)
	c := newCallerScopeConn(t, pool)
	storeA := pool.Acquire(c.rootA, enabledTopologyConfig())
	c.s.mutate(func(v *sessionView) { v.acquiredRoot, v.topologyStore = c.rootA, storeA })
	c.pinB(t)

	if got := c.s.topologyStoreFor(c.ctxA); got != storeA {
		t.Errorf("the connection's own caller got %p, want the connection's store %p", got, storeA)
	}
	// A caller pinned away from the connection's root gets its own index opened on
	// demand (it used to be answered "no index"), and never the connection's.
	storeB := c.s.topologyStoreFor(c.ctxB)
	if storeB == nil {
		t.Fatal("a caller pinned to B got no index: B's root must open on demand")
	}
	if storeB == storeA {
		t.Error("a caller pinned to B was answered with the connection's store")
	}
	if got := pool.forRoot(paths.Canonical(c.rootB)); got != storeB {
		t.Errorf("B's on-demand store is not the one the pool publishes")
	}
	if got := c.s.topologyStoreFor(c.ctxB); got != storeB {
		t.Errorf("a second ask for B got %p, want the same store %p", got, storeB)
	}
	if got := pool.storeCount(); got != 2 {
		t.Errorf("open stores = %d, want one per pinned root", got)
	}
	if !c.s.callerOnConnectionRoot(c.ctxA) || c.s.callerOnConnectionRoot(c.ctxB) {
		t.Errorf("callerOnConnectionRoot: conv-a=%v conv-b=%v, want true/false",
			c.s.callerOnConnectionRoot(c.ctxA), c.s.callerOnConnectionRoot(c.ctxB))
	}
}

func TestTopologyStoreFor_NoWorkspaceIsNoStore(t *testing.T) {
	pool := newTopologyPool(enabledTopologyConfig())
	t.Cleanup(pool.StopAll)
	c := newCallerScopeConn(t, pool)
	if got := c.s.topologyStoreFor(context.Background()); got != nil {
		t.Errorf("an unattached connection answered with a store")
	}
	if c.s.callerOnConnectionRoot(context.Background()) {
		t.Error("a caller with no workspace is reported on the connection's root")
	}
}

func TestGitPolicyFor_IsTheCallersProjects(t *testing.T) {
	c := newCallerScopeConn(t, nil)
	writeProjectConfig(t, c.rootB, "[git]\nallow_writes = false\n")
	c.s.mutate(func(v *sessionView) {
		v.acquiredRoot, v.configRoot = c.rootA, c.rootA
		v.git.AllowWrites, v.git.AllowPush = true, true
		v.projectGit.GitFrom = "connection-marker"
	})
	c.pinB(t)

	if p := c.s.gitPolicyFor(c.ctxA); !p.AllowWrites || !p.AllowPush {
		t.Errorf("the connection's caller lost the connection's policy: %+v", p)
	}
	if st := c.s.projectGitStatusFor(c.ctxA); st.GitFrom != "connection-marker" {
		t.Errorf("the connection's caller lost the connection's captured status: %+v", st)
	}
	if p := c.s.gitPolicyFor(c.ctxB); p.AllowWrites || p.AllowPush {
		t.Errorf("conv-b got git grants its own project does not give: %+v", p)
	}
	if st := c.s.projectGitStatusFor(c.ctxB); st.Workspace != c.rootB || st.GitFrom == "connection-marker" {
		t.Errorf("conv-b's status is not its own project's: %+v", st)
	}

	writeProjectConfig(t, c.rootB, "[git\nbroken")
	p, st := c.s.gitPolicyAndStatusFor(c.ctxB)
	if !st.Unreadable || st.Workspace != c.rootB {
		t.Errorf("an unreadable project config must report as such for its root: %+v", st)
	}
	if p.AllowPush {
		t.Errorf("an unreadable project config borrowed the connection's push grant: %+v", p)
	}
}

func TestGitPolicyFor_CallerWithNoWorkspaceGetsNoGrants(t *testing.T) {
	c := newCallerScopeConn(t, nil)
	// Unattached: the connection's (global) policy, as before.
	if p := c.s.gitPolicyFor(context.Background()); !p.AllowWrites {
		t.Errorf("an unattached connection lost the global default: %+v", p)
	}
	c.s.mutate(func(v *sessionView) {
		v.acquiredRoot = c.rootA
		v.git.AllowWrites = true
	})
	// A refused declaration leaves its agent holding no workspace.
	c.s.markDeclarationRefused("conv-pending", c.rootB, c.rootA)
	ctx := mcp.WithLogicalAgent(context.Background(), "conv-pending")
	if got := c.s.workspaceFor(ctx); got != "" {
		t.Fatalf("control: a refused declaration resolves to %q, want no workspace", got)
	}
	if p := c.s.gitPolicyFor(ctx); p.AllowWrites {
		t.Errorf("a caller holding no workspace got the connection's git grants: %+v", p)
	}
	if st := c.s.projectGitStatusFor(ctx); st.Workspace != "" {
		t.Errorf("a caller holding no workspace got a project status: %+v", st)
	}
	if c.s.callerOnConnectionRoot(ctx) {
		t.Error("a caller holding no workspace is reported on the connection's root")
	}
}

func TestRequestWorkspaceFor_UnattributedOnASharedConnectionIsNobody(t *testing.T) {
	c := newCallerScopeConn(t, nil)
	c.s.mutate(func(v *sessionView) { v.acquiredRoot = c.rootA })
	if got := c.s.requestWorkspaceFor(context.Background()); got != c.rootA {
		t.Errorf("a connection one conversation holds: got %q, want its project %q", got, c.rootA)
	}
	c.pinB(t)
	if !committedShared(c.s) {
		t.Fatal("control: the connection must be shared")
	}
	if got := c.s.requestWorkspaceFor(context.Background()); got != "" {
		t.Errorf("an unattributed request on a shared connection resolved to %q", got)
	}
	if got := c.s.requestWorkspaceFor(c.ctxB); got != c.rootB {
		t.Errorf("an attributed request resolved to %q, want the caller's %q", got, c.rootB)
	}
}

func TestInConnectionRoot(t *testing.T) {
	c := newCallerScopeConn(t, nil)
	inside := filepath.Join(c.rootA, "a.go")
	if c.s.inConnectionRoot(inside) || c.s.inConnectionRoot("rel/a.go") {
		t.Error("an unattached connection claims a file")
	}
	c.s.mutate(func(v *sessionView) { v.acquiredRoot = c.rootA })
	for path, want := range map[string]bool{
		inside:                         true,
		filepath.Join(c.rootB, "b.go"): false,
		"rel/a.go":                     true,
	} {
		if got := c.s.inConnectionRoot(path); got != want {
			t.Errorf("inConnectionRoot(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestProjectKnobsFor_AreTheCallersProjects(t *testing.T) {
	c := newCallerScopeConn(t, nil)
	writeProjectConfig(t, c.rootB, "[memory]\ngenerated_memory_keep = 7\n\n[semantics]\nenabled = false\n")
	c.s.mutate(func(v *sessionView) {
		v.acquiredRoot, v.configRoot = c.rootA, c.rootA
		v.memory.GeneratedMemoryKeep = 99
		v.semantics.Enabled = true
	})
	c.pinB(t)
	if got := c.s.generatedMemoryKeepFor(c.ctxA); got != 99 {
		t.Errorf("connection caller keep = %d, want the connection's 99", got)
	}
	if got := c.s.generatedMemoryKeepFor(c.ctxB); got != 7 {
		t.Errorf("conv-b keep = %d, want its project's 7", got)
	}
	if cfg, ok := c.s.semanticsConfigFor(c.ctxA); !ok || !cfg.Enabled {
		t.Errorf("connection caller lost the connection's [semantics]: %+v %v", cfg, ok)
	}
	if cfg, ok := c.s.semanticsConfigFor(c.ctxB); !ok || cfg.Enabled {
		t.Errorf("conv-b got another project's [semantics] opt-in: %+v %v", cfg, ok)
	}
	if err := os.WriteFile(filepath.Join(c.rootB, ".plumb", "config.toml"), []byte("[semantics\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.s.semanticsConfigFor(c.ctxB); ok {
		t.Error("an unreadable project config opted its caller in to [semantics]")
	}
	if got := c.s.generatedMemoryKeepFor(c.ctxB); got != config.Defaults().Memory.GeneratedMemoryKeep {
		t.Errorf("an unreadable config's keep = %d, want the global %d", got, config.Defaults().Memory.GeneratedMemoryKeep)
	}
}
