package tools

// isolation_audit_test.go — attack tests from an adversarial audit of the
// isolation surface, red before a caller with no workspace stopped falling back
// to the connection's; see internal/cli/isolation_audit_integration_test.go for
// the set they belong to.
//
// The shared shape: a per-call resolver answers "" for a caller that HAS no
// workspace — an agent whose declaration was refused (pendingDeclarationForCall)
// or, once a new conversation on a shared connection starts unpinned, one that
// has not chosen yet — and the tool then fell back to the CONNECTION's
// workspace, which on a shared serve is another conversation's project.

import (
	"context"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/collab"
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
	out, err := tool.Execute(context.Background(), nil)
	if err != nil || !strings.Contains(out, "session_start") {
		t.Errorf("a caller with no workspace must be refused naming session_start; got %q (err %v)", out, err)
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

// Positive control for the two above: a single-conversation connection, where
// the caller's workspace IS the connection's, resolves exactly as before.
func TestIsolationAudit_CallerOnTheConnectionsProjectResolvesAsBefore(t *testing.T) {
	deps := CollabDeps{
		Workspace:    func() string { return auditConnProject },
		WorkspaceFor: func(context.Context) string { return auditConnProject },
	}
	if ws := deps.workspace(context.Background()); ws != auditConnProject {
		t.Errorf("collab: the connection's own caller resolves to %q, want %q", ws, auditConnProject)
	}
	tool := NewWorkspaceSessions(nil, func() string { return "conn-session" }).
		WithAgentIdentity(func(context.Context) (string, string) { return auditConnProject, "conn-session" })
	if ws, id := tool.resolveCaller(context.Background()); ws != auditConnProject || id != "conn-session" {
		t.Errorf("workspace_sessions: the connection's own caller resolves to (%q, %q)", ws, id)
	}
	// Unwired per-call resolvers keep the connection accessors (every
	// single-agent wiring and test that predates them).
	legacy := CollabDeps{Workspace: func() string { return auditConnProject }}
	if ws := legacy.workspace(context.Background()); ws != auditConnProject {
		t.Errorf("collab: with no per-call resolver the connection's workspace answers; got %q", ws)
	}
}

// Every collab tool refuses a caller with no workspace by naming the remedy,
// before it asks a policy no project can answer ("disabled" pointed at the wrong
// fix), and never touches the connection project's store.
func TestCollabToolsRefuseACallerWithNoWorkspaceNamingSessionStart(t *testing.T) {
	connStore := func() *collab.Store {
		t.Error("the connection project's collab store was opened for a caller with no workspace")
		return nil
	}
	deps := CollabDeps{
		WorkspaceFor:     func(context.Context) string { return "" },
		PolicyFor:        func(context.Context) CollabPolicy { return CollabPolicy{} },
		StoreFor:         func(context.Context) *collab.Store { return nil },
		StoreIfExistsFor: func(context.Context) *collab.Store { return nil },
		Store:            connStore,
		StoreIfExists:    connStore,
		SessionNameFor:   func(context.Context) string { return "me" },
		SessionIDFor:     func(context.Context) string { return "me-id" },
	}
	calls := map[string]func() (string, error){
		"share_intent": func() (string, error) {
			return NewShareIntent(deps).Execute(context.Background(), []byte(`{"body":"x","paths":["a.go"]}`))
		},
		"leave_note": func() (string, error) {
			return NewLeaveNote(deps).Execute(context.Background(), []byte(`{"to":"peer","body":"x"}`))
		},
		"check_messages": func() (string, error) {
			return NewCheckMessages(deps).Execute(context.Background(), nil)
		},
	}
	for name, call := range calls {
		out, err := call()
		if err != nil || out != noWorkspaceRefusal {
			t.Errorf("%s: got %q (err %v), want the refusal naming session_start", name, out, err)
		}
	}
	if s := deps.store(context.Background()); s != nil {
		t.Error("store fell back to the connection's")
	}
	if s := deps.storeIfExists(context.Background()); s != nil {
		t.Error("storeIfExists fell back to the connection's")
	}
}
