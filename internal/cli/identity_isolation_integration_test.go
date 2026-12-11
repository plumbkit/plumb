//go:build integration

package cli

// identity_isolation_integration_test.go — tools that act AS a session act as
// the calling agent's, not the connection's. The git tool's cross-session
// ref-movement guard keyed every observation by the CONNECTION's session ID, so
// a second agent on the connection moving HEAD was the first agent's "own"
// move; and rename_session renamed the connection's session, the owner's, for
// whichever agent asked.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/config"
)

func gitCall(t *testing.T, s *connSession, ctx context.Context, args string) string {
	t.Helper()
	out, err := registeredTool(t, s, "git").Execute(ctx, []byte(args))
	if err != nil {
		return out + " ERROR: " + err.Error()
	}
	return out
}

func stageNew(t *testing.T, s *connSession, ctx context.Context, ws, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(ws, name), []byte(name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := gitCall(t, s, ctx, `{"subcommand":"add","files":[`+quoteJSON(t, name)+`]}`); strings.Contains(out, "ERROR") {
		t.Fatalf("add %s: %s", name, out)
	}
}

func commitOnly(t *testing.T, s *connSession, ctx context.Context, name string) string {
	t.Helper()
	return gitCall(t, s, ctx, `{"subcommand":"commit","message":"add `+name+`","files":[`+quoteJSON(t, name)+`]}`)
}

func TestIsolationAudit_GitRefGuardTellsAgentsOnOneConnectionApart(t *testing.T) {
	ws := committedRepo(t, "")
	for _, kv := range [][2]string{{"user.name", "t"}, {"user.email", "t@t"}} {
		if err := exec.Command("git", "-C", ws, "config", kv[0], kv[1]).Run(); err != nil {
			t.Fatal(err)
		}
	}
	m := newMultiAgentConnWith(t, config.Defaults())
	if err := m.sessionStart(t, map[string]any{"workspace": ws, "session_id": "conv-a"}); err != nil {
		t.Fatalf("setup: conv-a: %v", err)
	}
	if err := m.sessionStart(t, map[string]any{"workspace": ws, "session_id": "conv-b"}); err != nil {
		t.Fatalf("setup: conv-b: %v", err)
	}
	a, b := agentCtx("conv-a"), agentCtx("conv-b")

	// conv-a looks at the repository and stages its work.
	if out := gitCall(t, m.s, a, `{"subcommand":"status"}`); strings.Contains(out, "ERROR") {
		t.Fatalf("conv-a status: %s", out)
	}
	stageNew(t, m.s, a, ws, "a.txt")
	// conv-b commits, moving HEAD under conv-a.
	stageNew(t, m.s, b, ws, "b.txt")
	if out := commitOnly(t, m.s, b, "b.txt"); strings.Contains(out, "ERROR") {
		t.Fatalf("conv-b commit: %s", out)
	}
	// conv-a's commit must be held for confirm: another agent moved HEAD.
	if out := commitOnly(t, m.s, a, "a.txt"); !strings.Contains(out, "confirm: true") {
		t.Errorf("conv-a committed on top of conv-b's move with no warning, as if conv-b's commit were its own: %s", firstLine(out))
	}

	// Control: one agent's own successive commits never need confirm.
	stageNew(t, m.s, b, ws, "c.txt")
	if out := commitOnly(t, m.s, b, "c.txt"); strings.Contains(out, "ERROR") || strings.Contains(out, "plumb-warning") {
		t.Errorf("control: an agent's commit after its own was held: %s", firstLine(out))
	}
}

func TestIsolationAudit_AnotherAgentCannotRenameTheConnectionsSession(t *testing.T) {
	ws := committedRepo(t, "")
	m := newMultiAgentConnWith(t, config.Defaults())
	if err := m.sessionStart(t, map[string]any{"workspace": ws, "session_id": "conv-a"}); err != nil {
		t.Fatalf("setup: conv-a: %v", err)
	}
	if err := m.sessionStart(t, map[string]any{"workspace": ws, "session_id": "conv-b"}); err != nil {
		t.Fatalf("setup: conv-b: %v", err)
	}
	// Which declared agent the connection is linked to is the linker's call; the
	// claim is only that the OTHER one cannot rename the session.
	owner, other := m.s.externalID(), "conv-a"
	switch owner {
	case "conv-a":
		other = "conv-b"
	case "conv-b":
	default:
		t.Fatalf("setup: the connection is linked to %q, neither declared agent", owner)
	}
	name := m.s.sessionName()
	rename := registeredTool(t, m.s, "rename_session")

	out, err := rename.Execute(agentCtx(other), []byte(`{"name":"usurper"}`))
	if got := m.s.sessionName(); got != name {
		t.Errorf("%s renamed the connection's session, %s's, from %q to %q (%s)", other, owner, name, got, out)
	}
	if err == nil {
		t.Errorf("%s's rename of another agent's session was not refused: %s", other, out)
	}

	// Control: the connection's owner renames its own session.
	if _, err := rename.Execute(agentCtx(owner), []byte(`{"name":"owner-renamed"}`)); err != nil {
		t.Fatalf("control: the owner could not rename its own session: %v", err)
	}
	if got := m.s.sessionName(); got != "owner-renamed" {
		t.Errorf("control: the owner's rename left the name %q", got)
	}
}
