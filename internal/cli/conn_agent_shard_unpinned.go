package cli

// conn_agent_shard_unpinned.go — a NEW conversation on a shared connection starts
// with no workspace, rather than in the project another conversation pinned.
//
// Claude desktop runs one plumb serve for every Code-tab session, so conversations
// in unrelated projects share one connection. A shard used to be seeded from the
// CONNECTION's pin, which is whichever conversation pinned first: a conversation
// opened in project B started in project A, its relative paths resolved there,
// its own session_start naming B was refused as a move to an unrelated workspace
// (the sticky guard protects a seeded root), and an absolute path into B was
// refused as "in a different project".
//
// THE RULE: a new shard starts at the connection's pin only when its agent belongs
// to the CONNECTION'S OWN CONVERSATION — the one that was the connection before
// anyone shared it. Every other shard is DETACHED: it starts unpinned, unless its
// conversation chose a root (a subagent, seedFromParentLocked) or the agent's own
// persisted pin restores, and a move of the connection never drags it. Its
// path-bearing calls are refused with the remedy until it chooses, and its first
// explicit session_start always lands, as it does on a fresh connection: the
// sticky guard only protects a root the shard holds, and it holds none.
//
// Who the connection's own conversation is, in order:
//
//   - the conversation the connection is LINKED to (externalID). The linkage moves
//     only when the whole connection is handed over: an unstamped session_start
//     relinking it, or a /clear handover. A stamped second conversation never moves
//     it (keepsLinkageFor);
//   - the ORIGIN: the conversation of the first identity this connection committed.
//     While only one identity is seen the connection is not shared, every call runs
//     on the connection's own state, and that identity therefore WAS the connection.
//     This covers a conversation that never passed a session_id (the linkage stays
//     empty), such as a Claude Code CLI session pinned from its roots whose calls the
//     identity hook stamps.
//
// After a daemon restart the first identity seen is no evidence (on a connection
// that was shared the first caller may be anyone), so the origin is decided from
// the durable evidence instead: the identities recently declared under this proxy
// session. When they all answer to one conversation, the connection was that
// conversation and its subagents; when they do not, there is no origin, and only
// the linkage and each agent's own persisted pin say where an agent works.

import (
	"context"
	"fmt"

	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/sessionstate"
	"github.com/plumbkit/plumb/internal/toolerror"
	"github.com/plumbkit/plumb/internal/tools"
)

// noteOriginLocked records id's conversation as the connection's origin when no
// origin has been decided yet. Caller holds l.mu.
func (l *logicalAgentState) noteOriginLocked(id string) {
	if l.originSet || id == "" {
		return
	}
	l.origin, l.originSet = linkageIDOf(id), true
}

// decideOriginFromEvidence decides the origin from identities recovered from
// durable state: their conversation when they all answer to one, and none
// otherwise. It overrides whatever this process noted first, because it is
// evidence and first-seen after a restart is not.
func (l *logicalAgentState) decideOriginFromEvidence(ids []string) {
	origin := ""
	for _, id := range ids {
		linkage := linkageIDOf(id)
		if linkage == "" {
			continue
		}
		if origin != "" && linkage != origin {
			origin = ""
			break
		}
		origin = linkage
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.origin, l.originSet = origin, true
}

// isOrigin reports whether linkage is the connection's origin conversation.
func (l *logicalAgentState) isOrigin(linkage string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.originSet && linkage != "" && l.origin == linkage
}

// isConnectionsConversation reports whether agent id belongs to the conversation
// that is this connection's own: the one it is linked to, or its origin. See the
// file comment.
func (s *connSession) isConnectionsConversation(id string) bool {
	linkage := linkageIDOf(id)
	if linkage == "" {
		return false
	}
	return s.logicalAgents.isOrigin(linkage) || linkage == s.externalID()
}

// detachUnlessConnectionsConversationLocked clears the connection seed off a NEW
// shard sh whose agent is not of the connection's own conversation, and marks it
// detached. It runs first in seedShardRootLocked, so the parent's chosen root and
// the agent's own persisted pin are still laid over it. Caller holds s.shardsMu.
func (s *connSession) detachUnlessConnectionsConversationLocked(sh *agentShard) {
	if s.isConnectionsConversation(sh.id) {
		return
	}
	sh.detached = true
	sh.root, sh.language = "", ""
	sh.pinOrigin = sessionstate.PinSourceUnknown
	sh.prov = tools.PinProvenance{}
}

// unpinnedAgentErr is the refusal for a path-bearing call from a detached agent
// that has not chosen a workspace, or nil. Without it the call met the nil-policy
// refusal, which tells the caller to pin "this connection" — wrong on a connection
// that is pinned, to another conversation's project.
func (s *connSession) unpinnedAgentErr(ctx context.Context) error {
	id := mcp.LogicalAgentFromCtx(ctx)
	if id == "" {
		return nil
	}
	sh := s.shardFor(ctx)
	if sh == nil {
		return nil
	}
	sh.mu.RLock()
	unpinned := sh.detached && sh.root == ""
	sh.mu.RUnlock()
	if !unpinned {
		return nil
	}
	return toolerror.Wrap(
		fmt.Errorf("refusing this call for logical agent %q: it has not chosen a workspace. Another conversation shares this plumb serve and pinned it to its own project, and plumb will not resolve your paths there. Call session_start with workspace set to the absolute root of the project you are working in (and session_id %q), then retry; an agent's first session_start always lands", id, linkageIDOf(id)),
		toolerror.KindWorkspaceBoundary,
		toolerror.ClassRepinWorkspace,
		toolerror.WithTool("session_start"),
		toolerror.WithDetail("scope", "agent"),
		toolerror.WithDetail("reason", "agent_unpinned"),
	)
}

// adoptConnectionPin gives the caller of a connection-scoped session_start the
// root it just moved the connection to, when its shard is detached and has no
// root: it named that root explicitly, and a detached shard does not follow the
// connection, so without this the caller resolved against nothing. Its own
// first pin, so it lands as any first pin does and is the agent's choice from
// then on. Not called with any lock held.
func (s *connSession) adoptConnectionPin(ctx context.Context, root string) {
	sh := s.repinShard(ctx)
	if sh == nil || root == "" {
		return
	}
	sh.mu.RLock()
	adopt := sh.detached && sh.root == ""
	sh.mu.RUnlock()
	if !adopt {
		return
	}
	language := LanguageNone
	if v := s.view(); v.acquiredRoot == root {
		language = v.acquiredLanguage
	}
	if _, _, err := s.repinAgent(ctx, root, language, sessionstate.PinSourceSessionStart, false); err != nil {
		s.log().Debug("daemon: a detached agent could not adopt the connection pin it set", "agent", sh.id, "err", err)
	}
}
