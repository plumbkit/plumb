package cli

// conn_anonymous_shared.go — what a call with no identity is told on a
// connection several conversations share.
//
// Such a call cannot be attributed to any of them, and the connection's pin is
// one conversation's project. It resolves against no workspace (workspaceFor),
// and session_start, the tool it reaches for first, used to orient it on that
// project anyway: its path, name, recent files and branch. Now it is refused with
// the remedy, identify yourself, and a re-pin it asks for that the daemon refuses
// names the connection's pin only as "the workspace this connection is pinned
// to". The operator's log and health note still carry the path.

import (
	"context"
	"fmt"

	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/toolerror"
)

// anonymousOnSharedConnection reports a call that carries no identity on a
// connection two or more identities have committed to, or on a client that
// multiplexes conversations whose pin a conversation chose: there an unstamped
// call is another conversation (a desktop chat) even while that one is the only
// identity seen. A pin a chat chose itself stays the chats'.
func (s *connSession) anonymousOnSharedConnection(ctx context.Context) bool {
	if mcp.LogicalAgentFromCtx(ctx) != "" {
		return false
	}
	return s.logicalAgents.sharedWith("") ||
		(s.multiplexesConversations() && chosenByAConversation(s.view().pinChooser))
}

// sessionStartUnpinnedErr is session_start's refusal for a caller that has no
// workspace and must name one or identify itself: unpinnedAgentErr for a
// detached agent, and, for a call with no identity on a shared connection, a
// refusal that names the remedy and nothing of the connection's project.
func (s *connSession) sessionStartUnpinnedErr(ctx context.Context) error {
	if !s.anonymousOnSharedConnection(ctx) {
		return s.unpinnedAgentErr(ctx)
	}
	return anonymousOnSharedErr("session_start", "show it another conversation's project")
}

// anonymousPathErr refuses a path-bearing call with no identity on a shared
// connection, or nil. Such a call resolves against no workspace (workspaceFor),
// and an absolute path is refused too: judged by the connection's policy, a path
// into the pin was admitted, and the refusal of any other named the pinned root,
// which was all a caller needed to name one that is admitted.
func (s *connSession) anonymousPathErr(ctx context.Context) error {
	if !s.anonymousOnSharedConnection(ctx) {
		return nil
	}
	return anonymousOnSharedErr("this call", "resolve it in another conversation's project")
}

// anonymousOnSharedErr is the refusal for a call with no identity on a shared
// connection: what was refused, and what plumb will not do for it. It names the
// remedy and nothing of the connection's project.
func anonymousOnSharedErr(what, wont string) error {
	return toolerror.Wrap(
		fmt.Errorf("refusing %s: several conversations share this plumb serve and this call carries no identity, so it cannot be told which one it belongs to, and plumb will not %s. Identify yourself — pass session_id (your conversation id), or a per-call _meta[%s]; on Claude Code, `plumb hooks install claude-code` stamps every call — and call session_start with workspace set to the absolute root of your project", what, wont, mcp.MetaLogicalAgentKey),
		toolerror.KindWorkspaceBoundary,
		toolerror.ClassFixArguments,
		toolerror.WithTool("session_start"),
		toolerror.WithDetail("scope", "connection"),
		toolerror.WithDetail("reason", "anonymous_on_shared_connection"),
	)
}

// pinnedForCaller is how a refusal names the connection's pinned root prev to
// the caller in ctx: the path itself, except to a call with no identity on a
// shared connection, which is told only that the connection is pinned.
func (s *connSession) pinnedForCaller(ctx context.Context, prev string) string {
	if s.anonymousOnSharedConnection(ctx) {
		return "the workspace this connection is pinned to"
	}
	return prev
}
