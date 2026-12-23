package cli

import (
	"context"
	"slices"

	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/tools"
)

// changeSetCaller says whose change set a call belongs to.
//
// The caller's own per-call identity comes first. The connection's identities count too for
// the agent the connection belongs to, so that a set it opened before it declared itself is
// still found afterwards. For anybody else they would be another agent's drafts.
func (s *connSession) changeSetCaller(ctx context.Context) tools.ChangeSetCaller {
	stamp := mcp.LogicalAgentFromCtx(ctx)
	who := s.knownIdentityFor(ctx)
	owners := []string{stamp}
	if who.owner {
		owners = append(owners, s.externalID(), s.view().proxySessionID, s.sessionID())
	}
	owners = slices.DeleteFunc(owners, func(id string) bool { return id == "" })
	return tools.ChangeSetCaller{
		Workspace: s.workspaceFor(ctx),
		Owners:    owners,
		Name:      who.name,
	}
}

// gateTool refuses a tool that the caller's open change set rules out.
func (s *connSession) gateTool(ctx context.Context, name string) error {
	return tools.ChangeSetRefusal(func() tools.ChangeSetCaller { return s.changeSetCaller(ctx) }, name)
}
