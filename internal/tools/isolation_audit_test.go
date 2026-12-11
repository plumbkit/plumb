package tools

// isolation_audit_test.go — ATTACK TESTS from an adversarial audit of the
// isolation surface. Both are expected to FAIL on the commit that adds them; see
// internal/cli/isolation_audit_integration_test.go for the set they belong to.
//
// The shared shape: a per-call resolver answers "" for a caller that HAS no
// workspace — an agent whose declaration was refused (pendingDeclarationForCall)
// or, once a new conversation on a shared connection starts unpinned, one that
// has not chosen yet — and the tool then falls back to the CONNECTION's
// workspace, which on a shared serve is another conversation's project.

import (
	"context"
	"testing"
)

const auditConnProject = "/projects/another-conversations-project"

// workspace_sessions lists the sessions, the recent writes (paths, commit
// subjects) and the pending mail of the workspace it resolves. Its description
// says "Never shows other projects".
func TestIsolationAudit_WorkspaceSessionsCallerWithNoWorkspaceIsShownTheConnections(t *testing.T) {
	tool := NewWorkspaceSessions(func() string { return auditConnProject }, func() string { return "conn-session" }).
		WithAgentIdentity(func(context.Context) (string, string) { return "", "" }) // a caller with no workspace and no row
	ws, _ := tool.resolveCaller(context.Background())
	if ws != "" {
		t.Errorf("a caller that holds no workspace is listed %q, the connection's project; want nothing resolved, so the tool refuses", ws)
	}
}

// share_intent, leave_note and check_messages resolve their workspace through
// CollabDeps.workspace.
func TestIsolationAudit_CollabToolsCallerWithNoWorkspaceFallsBackToTheConnections(t *testing.T) {
	deps := CollabDeps{
		Workspace:    func() string { return auditConnProject },
		WorkspaceFor: func(context.Context) string { return "" }, // a caller with no workspace
	}
	if ws := deps.workspace(context.Background()); ws != "" {
		t.Errorf("a caller that holds no workspace has its intents and notes filed under %q, the connection's project", ws)
	}
}
