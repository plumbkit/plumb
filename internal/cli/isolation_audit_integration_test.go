//go:build integration

package cli

// isolation_audit_integration_test.go — ATTACK TESTS from an adversarial audit of
// the isolation surface. Each reproduces a way one conversation, agent or project
// could read, write or move another's over a shared `plumb serve`. Each was red
// when the audit added it and is closed now, so they are regression guards.
//
// The topology under attack is Claude desktop's: ONE `plumb serve` for the whole
// app, serving chat conversations (no identity hook, so anonymous) and Code-tab
// sessions (hook-stamped) in unrelated projects at once.
//
// The pin tests (A1, A2, A4, A8) attack which conversation a pin belongs to. The
// tool-wiring tests (A5-A7, A9) pin conv-a to project A, the connection's, and
// conv-b to project B on a shard of its own, then drive each tool AS
// registerAllTools REGISTERS IT (registeredTool) as conv-b: each failed while that
// tool read a connection-level accessor and answered conv-b from project A's
// index, policy, memories or context. Each holds a control for the caller the
// connection belongs to, which must be served exactly as before.
//
// Run with
//
//	go test -tags=integration ./internal/cli/ -run 'TestIsolationAudit' -v

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/testkit"
)

func auditProject(t *testing.T) string {
	t.Helper()
	dir := testkit.TempDir(t)
	testkit.GitDir(t, dir)
	return dir
}

func auditExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// A1. A chat conversation (no hook, so no identity) pins the connection to
// project A. The FIRST hook-stamped conversation to arrive is, to the daemon, the
// only identity there is: SharedWith counts one, shardFor declines, and its calls
// run on the connection's state. A conversation opened in project B therefore
// writes into project A, with nothing in the response saying so. The origin rule
// of the shared-connection fix makes this conversation "the connection's own".
func TestIsolationAudit_FirstStampedConversationInheritsAnAnonymousPin(t *testing.T) {
	c := newStampedConn(t)
	wsA := auditProject(t)

	if text, isErr := c.call(t, "", "session_start", map[string]any{"workspace": wsA}); isErr {
		t.Fatalf("setup: the anonymous conversation's session_start: %s", text)
	}

	text, isErr := c.call(t, "conv-b", "write_file", map[string]any{"file_path": "notes.txt", "content": "conversation B\n"})
	if auditExists(filepath.Join(wsA, "notes.txt")) {
		t.Errorf("conversation conv-b never named a workspace, yet its relative write landed in %s, the project an UNIDENTIFIED caller pinned (isError=%v): %s", wsA, isErr, text)
	}
	if !isErr {
		t.Errorf("a stamped conversation that declared nothing was served a pin it cannot be shown to own; want a refusal naming session_start, got: %s", text)
	}
}

// A2. The reverse. A stamped conversation explicitly chose project A. While it is
// the only identity seen, it IS the connection, so its pin is the connection's. An
// unidentified caller (a desktop chat) is refused once, is told force: true, and
// forces: refuseAnonymousForcedMove only arms at two identities. The stamped
// conversation's next relative write lands in the other project.
func TestIsolationAudit_AnonymousForcedPinMovesAStampedConversation(t *testing.T) {
	c := newStampedConn(t)
	wsA, wsB := auditProject(t), auditProject(t)

	if text, isErr := c.call(t, "conv-a", "session_start", map[string]any{"workspace": wsA, "session_id": "conv-a"}); isErr {
		t.Fatalf("setup: conv-a session_start: %s", text)
	}
	if text, isErr := c.call(t, "conv-a", "write_file", map[string]any{"file_path": "one.txt", "content": "1\n"}); isErr || !auditExists(filepath.Join(wsA, "one.txt")) {
		t.Fatalf("control: conv-a's relative write must land in its own project: %s", text)
	}

	// The chat conversation: refused, advised to force, forces.
	if _, isErr := c.call(t, "", "session_start", map[string]any{"workspace": wsB}); !isErr {
		t.Fatal("control: an unforced anonymous re-pin off an explicit pin must be refused (sticky)")
	}
	text, isErr := c.call(t, "", "session_start", map[string]any{"workspace": wsB, "force": true})
	if !isErr {
		t.Errorf("an UNIDENTIFIED forced session_start moved a pin that an IDENTIFIED conversation set explicitly: %s", firstLine(text))
	}

	_, _ = c.call(t, "conv-a", "write_file", map[string]any{"file_path": "two.txt", "content": "2\n"})
	if auditExists(filepath.Join(wsB, "two.txt")) {
		t.Errorf("conv-a chose %s and made no call to leave it, yet its relative write landed in %s after an anonymous caller forced the pin", wsA, wsB)
	}
	if got := c.s.workspaceFor(agentCtx("conv-a")); got != wsA {
		t.Errorf("conv-a resolves against %q, want the workspace it chose %q", got, wsA)
	}
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// A3. Two conversations share a serve: conv-a is the connection (project A),
// conv-b chose project B on its own shard, and its pin is persisted. conv-a then
// sits idle for seven hours (a morning session left open) while conv-b keeps
// working. The daemon restarts (an upgrade, `plumb restart`, a crash) and the
// proxy replays the connection's pin, project A. Routing used to be guessed back
// from the identities declared within a six-hour window, which named conv-b
// alone, so the connection read as unshared and conv-b was routed onto it: its
// relative paths resolved in project A although its own persisted pin said B.
// Routing is now rebuilt from the rows, which keep every committed identity.
func TestIsolationAudit_RestartDropsALoneRecentConversationOntoAnothersPin(t *testing.T) {
	const proxyID = "proxy-audit-restart"
	store, ss := newOriginStore(t)
	wsA, wsB := auditProject(t), auditProject(t)
	ctxA, ctxB := agentCtx("conv-a"), agentCtx("conv-b")

	first := newPersistSession(t, store, ss, proxyID)
	if _, err := first.repinWorkspace(ctxA, wsA, "", false, false); err != nil {
		t.Fatalf("setup: conv-a pins the connection: %v", err)
	}
	first.recordLogicalAgentAttach("conv-a")
	first.recordLogicalAgentAttach("conv-b")
	if _, err := first.repinWorkspace(ctxB, wsB, "", true, false); err != nil {
		t.Fatalf("setup: conv-b pins its own shard: %v", err)
	}
	if got := first.workspaceFor(ctxB); got != wsB {
		t.Fatalf("control: before the restart conv-b resolves to %q, want %q", got, wsB)
	}
	// conv-a goes idle for seven hours; conv-b makes a call just before the restart.
	if err := ss.BackdateLogicalAgents(proxyID, time.Now().Add(-7*time.Hour)); err != nil {
		t.Fatalf("setup: backdate: %v", err)
	}
	first.recordLogicalAgentCall("conv-b")
	first.close()

	second := newPersistSession(t, store, ss, proxyID)
	second.attachOnInit(context.Background(), rootsSilent())
	if got := second.workspace(); got != wsA {
		t.Fatalf("control: the reconnected connection restores %q, want conv-a's pin %q", got, wsA)
	}
	second.recordLogicalAgentCall("conv-b") // what OnBeforeTool does for its first stamped call

	if got := second.workspaceFor(ctxB); got != wsB {
		t.Errorf("after a daemon restart conv-b resolves against %q; its own persisted pin is %q. A relative write would land in %s",
			got, wsB, filepath.Join(got, "x"))
	}
	if second.readTrackerFor(ctxB) == second.readTracker {
		t.Error("after a daemon restart conv-b runs on the CONNECTION's read tracker, where conv-a's rehydrated reads satisfy its strict-mode checks")
	}
}

// A4. session_start scope: "connection" lets any identified conversation move the
// connection's pin, and the move drags every shard that has not named a root of
// its own. On a one-project connection (a coordinator and its subagents) that is
// the point. On desktop's connection the shards it drags belong to OTHER
// conversations: one that was pinned from the client's roots and never needed to
// call session_start is moved into the caller's project.
func TestIsolationAudit_ConnectionScopeMoveDragsAnotherConversation(t *testing.T) {
	m := newMultiAgentConn(t)
	wsA, wsB := auditProject(t), auditProject(t)

	m.s.attachWorkspace(context.Background(), "file://"+wsA) // the client's roots
	if err := m.writeFile(t, "conv-a", filepath.Join(wsA, "a.txt"), "a\n"); err != nil {
		t.Fatalf("setup: conv-a works in the project the connection was opened on: %v", err)
	}

	if err := m.sessionStart(t, map[string]any{"workspace": wsB, "session_id": "conv-b", "scope": "connection"}); err != nil {
		t.Fatalf("setup: the connection-scoped move was refused, so the test would prove nothing: %v", err)
	}
	if got := m.s.view().acquiredRoot; got != wsB {
		t.Fatalf("setup: the connection is on %q after the move, want %q", got, wsB)
	}
	if got := m.s.workspaceFor(agentCtx("conv-a")); got != wsA {
		t.Errorf("conv-b moved the connection, and conv-a now resolves against %q instead of %q: another conversation's call retargeted its relative paths", got, wsA)
	}
}

// A8. Once a connection is shared, a call with no identity still READS through
// the connection's pin ("sharing read-only state is safe"). On desktop's
// connection that pin is one conversation's project, so a call of another
// conversation that lost its stamp (or a chat, which never has one) is served
// that project's file for a relative path, silently.
func TestIsolationAudit_AnonymousReadOnASharedConnectionReturnsAnotherProjectsFile(t *testing.T) {
	c := newStampedConn(t)
	wsA, wsB := auditProject(t), auditProject(t)
	const marker = "ALPHA-ONLY-CONTENT-7c1e"
	if err := os.WriteFile(filepath.Join(wsA, "secret.txt"), []byte(marker+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if text, isErr := c.call(t, "conv-a", "session_start", map[string]any{"workspace": wsA, "session_id": "conv-a"}); isErr {
		t.Fatalf("setup: conv-a: %s", text)
	}
	if text, isErr := c.call(t, "conv-b", "session_start", map[string]any{"workspace": wsB, "session_id": "conv-b", "force": true}); isErr {
		t.Fatalf("setup: conv-b: %s", text)
	}
	if !committedShared(c.s) {
		t.Fatal("control: two declared conversations must make the connection shared")
	}

	text, isErr := c.call(t, "", "read_file", map[string]any{"file_path": "secret.txt"})
	if strings.Contains(text, marker) {
		t.Errorf("a call that cannot be attributed to any conversation was served conv-a's file for a relative path (isError=%v)", isErr)
	}
}

// registeredServer runs the real registerAllTools for s, so a test drives
// exactly the wiring production serves rather than a hand-built copy of it.
func registeredServer(t *testing.T, s *connSession) *mcp.Server {
	t.Helper()
	srv := mcp.New(mcp.ServerInfo{Name: "audit", Version: "0"})
	s.registerAllTools(srv, time.Now())
	return srv
}

// registeredTool is one tool as registerAllTools registers it for s.
func registeredTool(t *testing.T, s *connSession, name string) mcp.Tool {
	t.Helper()
	tool, ok := registeredServer(t, s).Lookup(name)
	if !ok {
		t.Fatalf("registerAllTools registers no %q", name)
	}
	return tool
}

// A5. Every topology reader was handed the connection's index
// (topology_search/explore/impact/routes/status and the topology fallbacks), so
// an agent pinned to project B was served project A's symbols, paths and
// signatures. B's own root is now indexed on demand, so the answer is B's (an
// empty project's "no results"), never A's rows.
func TestIsolationAudit_TopologySearchAnswersFromTheConnectionsProject(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	pool := newTopologyPool(enabledTopologyConfig())
	t.Cleanup(pool.StopAll)
	s := newConnSession(context.Background(), detectTestPool(), pool, config.NewStore(config.Defaults()), nil, nil, newSharedBudgets())
	t.Cleanup(s.close)
	rootA, rootB := shopWorkspace(t), auditProject(t)
	storeA := pool.Acquire(rootA, enabledTopologyConfig())
	waitIndexed(t, storeA, shopFiles)
	s.mutate(func(v *sessionView) { v.acquiredRoot, v.topologyStore = rootA, storeA }) // the connection holds A

	ctxA, ctxB := agentCtx("conv-a"), agentCtx("conv-b")
	s.recordLogicalAgentAttach("conv-a")
	s.recordLogicalAgentAttach("conv-b")
	if _, err := s.repinWorkspace(ctxB, rootB, "", true, false); err != nil {
		t.Fatalf("setup: conv-b pins project B: %v", err)
	}
	if got := s.workspaceFor(ctxB); got != rootB {
		t.Fatalf("control: conv-b resolves to %q, want %q", got, rootB)
	}

	search := registeredTool(t, s, "topology_search")
	out, err := search.Execute(ctxB, []byte(`{"query":"Checkout"}`))
	if err != nil {
		t.Fatalf("topology_search: %v", err)
	}
	// B's own empty project now gets an index opened on demand: the answer is
	// B's (no results for the query), never A's file or root. The query text
	// itself is expected back in the "no results" line.
	if strings.Contains(out, "checkout.go") || strings.Contains(out, rootA) {
		t.Errorf("an agent pinned to %s was served project A's index:\n%s", rootB, out)
	}
	if !strings.Contains(out, "no results") {
		t.Errorf("conv-b's own empty index should answer that the query has no results:\n%s", out)
	}
	if pool.forRoot(rootB) == nil {
		t.Error("conv-b's own root was not opened on demand")
	}

	// Control: the conversation on the connection's own project is served its
	// index exactly as before.
	if got := s.workspaceFor(ctxA); got != rootA {
		t.Fatalf("control: conv-a resolves to %q, want %q", got, rootA)
	}
	out, err = search.Execute(ctxA, []byte(`{"query":"Checkout"}`))
	if err != nil || !strings.Contains(out, "Checkout") {
		t.Errorf("control: conv-a, on the connection's own project, lost its index (err=%v):\n%s", err, out)
	}

	// Control: with B's index open in the daemon, conv-b is answered from it.
	const bravoOnly = "BravoOnlyLedger"
	if err := os.WriteFile(filepath.Join(rootB, "ledger.go"), []byte("package ledger\n\nfunc "+bravoOnly+"() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	storeB := pool.Acquire(rootB, enabledTopologyConfig())
	waitIndexed(t, storeB, 1)
	out, err = search.Execute(ctxB, []byte(`{"query":"`+bravoOnly+`"}`))
	if err != nil || !strings.Contains(out, bravoOnly) {
		t.Errorf("control: conv-b was not answered from project B's own open index (err=%v):\n%s", err, out)
	}
}

// A6. share_findings was wired with the ctx-less connection workspace, policy
// and memory index. An agent pinned to project B that shared a finding wrote it
// into project A's .plumb/memories, decided by A's [collab] knowledge_handoff.
func TestIsolationAudit_ShareFindingsWritesIntoTheConnectionsProject(t *testing.T) {
	m := newMultiAgentConn(t)
	wsA, wsB := auditProject(t), auditProject(t)
	for _, ws := range []string{wsA, wsB} {
		if err := os.MkdirAll(filepath.Join(ws, ".plumb"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, ".plumb", "config.toml"), []byte("[collab]\nknowledge_handoff = true\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		testkit.GrantTrust(t, ws) // knowledge_handoff is trust-gated: each project opts in for itself
	}
	if err := m.sessionStart(t, map[string]any{"workspace": wsA, "session_id": "conv-a"}); err != nil {
		t.Fatalf("setup: conv-a: %v", err)
	}
	if err := m.sessionStart(t, map[string]any{"workspace": wsB, "session_id": "conv-b", "force": true}); err != nil {
		t.Fatalf("setup: conv-b: %v", err)
	}
	if got := m.s.workspaceFor(agentCtx("conv-b")); got != wsB {
		t.Fatalf("control: conv-b resolves to %q, want %q", got, wsB)
	}

	share := registeredTool(t, m.s, "share_findings")
	findings := func(ws string) []string {
		got, _ := filepath.Glob(filepath.Join(ws, ".plumb", "memories", "finding-*"))
		return got
	}
	if err := m.call(t, "conv-b", "share_findings", map[string]any{"summary": "BRAVO-ONLY: the billing key rotates on the 3rd"}, share.Execute); err != nil {
		t.Fatalf("share_findings: %v", err)
	}
	if len(findings(wsA))+len(findings(wsB)) == 0 {
		t.Fatal("control: the finding was written nowhere; the harness no longer exercises the write")
	}
	if inA := findings(wsA); len(inA) > 0 {
		t.Errorf("conv-b works in %s, and its finding was written into another conversation's project: %v", wsB, inA)
	}

	// Control: conv-a, on the connection's own project, still shares into it.
	if err := m.call(t, "conv-a", "share_findings", map[string]any{"summary": "ALPHA: the cart total excludes tax"}, share.Execute); err != nil {
		t.Fatalf("share_findings (conv-a): %v", err)
	}
	if len(findings(wsA)) != 1 {
		t.Errorf("control: conv-a's finding did not land in its own project %s: %v", wsA, findings(wsA))
	}
}

// A7. The git tool was registered with the policy resolved for the CONNECTION's
// project. Project B's own config turns git writes off, and an agent pinned to B
// on a connection opened on project A staged files anyway.
func TestIsolationAudit_GitPolicyOfTheConnectionsProjectGovernsAnotherProject(t *testing.T) {
	gitRepo := func() string {
		dir := testkit.TempDir(t)
		if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
			t.Skipf("git init: %v: %s", err, out)
		}
		return dir
	}
	wsA, wsB := gitRepo(), gitRepo()
	if err := os.MkdirAll(filepath.Join(wsB, ".plumb"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsB, ".plumb", "config.toml"), []byte("[git]\nallow_writes = false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, ws := range []string{wsA, wsB} {
		if err := os.WriteFile(filepath.Join(ws, "x.txt"), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitAdd := func(s *connSession, ctx context.Context) string {
		out, err := registeredTool(t, s, "git").Execute(ctx, []byte(`{"subcommand":"add","files":["x.txt"]}`))
		if err != nil {
			return out + " " + err.Error()
		}
		return out
	}
	const refused = "write operations are disabled"

	// Control: a connection opened on B honours B's own setting.
	solo := newMultiAgentConn(t)
	if err := solo.sessionStart(t, map[string]any{"workspace": wsB}); err != nil {
		t.Fatalf("control setup: %v", err)
	}
	if got := gitAdd(solo.s, context.Background()); !strings.Contains(got, refused) {
		t.Fatalf("control: project B's [git] allow_writes = false is not honoured on its own connection, so this test proves nothing: %s", got)
	}

	m := newMultiAgentConn(t)
	if err := m.sessionStart(t, map[string]any{"workspace": wsA, "session_id": "conv-a"}); err != nil {
		t.Fatalf("setup: conv-a: %v", err)
	}
	if err := m.sessionStart(t, map[string]any{"workspace": wsB, "session_id": "conv-b", "force": true}); err != nil {
		t.Fatalf("setup: conv-b: %v", err)
	}
	if got := gitAdd(m.s, agentCtx("conv-b")); !strings.Contains(got, refused) {
		t.Errorf("an agent pinned to %s ran a git write there under project A's policy, though B's own config disables git writes: %s", wsB, firstLine(got))
	}
	// Control: conv-a, in project A (which allows writes), still writes.
	if got := gitAdd(m.s, agentCtx("conv-a")); strings.Contains(got, refused) {
		t.Errorf("control: conv-a, on the connection's own project, was refused a write its policy allows: %s", firstLine(got))
	}
}

// A9. MCP resources and prompts were registered with the ctx-less connection
// workspace, and resources/read carries no identity at all. Every conversation
// on a shared connection listed and read the memories and context.md of
// whichever project the connection was pinned to.
func TestIsolationAudit_ResourcesServeTheConnectionsProjectToEveryConversation(t *testing.T) {
	m := newMultiAgentConn(t)
	wsA, wsB := auditProject(t), auditProject(t)
	const marker = "ALPHA-ONLY-CONTEXT-2b90"
	if err := os.MkdirAll(filepath.Join(wsA, ".plumb"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsA, ".plumb", "context.md"), []byte(marker+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.sessionStart(t, map[string]any{"workspace": wsA, "session_id": "conv-a"}); err != nil {
		t.Fatalf("setup: conv-a: %v", err)
	}
	if err := m.sessionStart(t, map[string]any{"workspace": wsB, "session_id": "conv-b", "force": true}); err != nil {
		t.Fatalf("setup: conv-b: %v", err)
	}
	if !committedShared(m.s) {
		t.Fatal("control: the connection must be shared")
	}

	srv := registeredServer(t, m.s)
	provider := srv.Resources
	for _, tc := range []struct {
		who string
		ctx context.Context
	}{
		{"conv-b", mcp.WithLogicalAgent(context.Background(), "conv-b")},
		// What a resources/read actually carries: nothing that says who asked.
		{"an unattributed request", context.Background()},
	} {
		got, err := provider.Read(tc.ctx, "plumb://workspace/context")
		if err == nil && got != nil && strings.Contains(got.Text, marker) {
			t.Errorf("on a connection shared by two conversations in different projects, resources/read for %s served project A's context.md", tc.who)
		}
		list, _ := provider.List(tc.ctx)
		for _, d := range list {
			if d.URI == "plumb://workspace/context" {
				t.Errorf("resources/list for %s lists project A's context.md", tc.who)
			}
		}
	}
	orient, ok := registeredPrompt(srv, "orient")
	if !ok {
		t.Fatal("registerAllTools registers no orient prompt")
	}
	msgs, err := orient.Expand(context.Background(), nil)
	if err != nil {
		t.Fatalf("orient: %v", err)
	}
	for _, msg := range msgs {
		if strings.Contains(msg.Content.Text, wsA) {
			t.Errorf("the orient prompt, expanded with no identity on a shared connection, steers the caller to project A: %s", msg.Content.Text)
		}
	}

	// Control: conv-a, the conversation the project belongs to, reads it.
	got, err := provider.Read(mcp.WithLogicalAgent(context.Background(), "conv-a"), "plumb://workspace/context")
	if err != nil || got == nil || !strings.Contains(got.Text, marker) {
		t.Errorf("control: conv-a could not read its own project's context.md (err=%v)", err)
	}
}

// TestIsolationAudit_ResourcesOnAConnectionOneConversationHolds is A9's
// single-conversation control: with nobody to confuse it with, an unattributed
// resources/read is answered from the connection's project, as it always was.
func TestIsolationAudit_ResourcesOnAConnectionOneConversationHolds(t *testing.T) {
	m := newMultiAgentConn(t)
	ws := auditProject(t)
	const marker = "SOLO-CONTEXT-91fa"
	if err := os.MkdirAll(filepath.Join(ws, ".plumb"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".plumb", "context.md"), []byte(marker+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.sessionStart(t, map[string]any{"workspace": ws}); err != nil {
		t.Fatalf("setup: %v", err)
	}
	got, err := registeredServer(t, m.s).Resources.Read(context.Background(), "plumb://workspace/context")
	if err != nil || got == nil || !strings.Contains(got.Text, marker) {
		t.Errorf("a single-conversation connection no longer serves its own context.md (err=%v)", err)
	}
}

// registeredPrompt is one prompt as registerAllTools registers it. The server
// keeps prompts unexported (prompts/get is their only reader), so it is read
// out of the registry directly rather than adding API for a test.
func registeredPrompt(srv *mcp.Server, name string) (mcp.Prompt, bool) {
	field := reflect.ValueOf(srv).Elem().FieldByName("prompts")
	registry := reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem()
	v := registry.MapIndex(reflect.ValueOf(name))
	if !v.IsValid() {
		return nil, false
	}
	p, ok := v.Interface().(mcp.Prompt)
	return p, ok
}
