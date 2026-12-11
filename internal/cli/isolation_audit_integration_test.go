//go:build integration

package cli

// isolation_audit_integration_test.go — ATTACK TESTS from an adversarial audit of
// the isolation surface. Each reproduces a way one conversation, agent or project
// could read, write or move another's over a shared `plumb serve`. The four here
// were red when the audit added them and are closed now, so they are regression
// guards; the audit's other findings arrive with the changes that close them.
//
// The topology under attack is Claude desktop's: ONE `plumb serve` for the whole
// app, serving chat conversations (no identity hook, so anonymous) and Code-tab
// sessions (hook-stamped) in unrelated projects at once.
//
// Run with
//
//	go test -tags=integration ./internal/cli/ -run 'TestIsolationAudit' -v

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func auditProject(t *testing.T) string {
	t.Helper()
	dir := freshTempDir(t)
	mustGitDir(t, dir)
	return dir
}

func auditExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// A1. A chat conversation (no hook, so no identity) pins the connection to
// project A. The FIRST hook-stamped conversation to arrive is, to the daemon, the
// only identity there is: sharedWith counts one, shardFor declines, and its calls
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
		t.Skipf("the connection-scoped move was refused, which closes this path: %v", err)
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
