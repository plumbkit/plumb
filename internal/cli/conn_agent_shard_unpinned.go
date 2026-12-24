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
// THE RULE: an agent works on the connection's pin only when its agent belongs
// to the conversation that pin BELONGS TO. Every other agent gets a shard of its
// own, even while it is the only identity the connection has seen, and the shard
// is DETACHED: it starts unpinned, unless its conversation chose a root (a
// subagent, seedFromParentLocked) or the agent's own persisted pin restores, and a
// move of the connection never drags it. Its path-bearing calls are refused with
// the remedy until it chooses, and its first explicit session_start always lands,
// as it does on a fresh connection: the sticky guard only protects a root the
// shard holds, and it holds none.
//
// Whose the pin is, in order:
//
//   - the conversation that CHOSE it (conn_pin_chooser.go), persisted with the pin.
//     A pin chosen anonymously belongs to no conversation, the one the connection
//     is later linked to included: a conversation's first session_start links an
//     unlinked connection, and that says nothing about who chose its pin. A
//     handover of the whole connection (an unstamped session_start relinking it,
//     or a /clear) hands the chooser on with the linkage (handOverPinChooser);
//   - on a client that multiplexes conversations (multiplexesConversations), a
//     pin nobody chose belongs to none of them;
//   - the conversation the connection is LINKED to (externalID). A stamped second
//     conversation never moves the linkage (keepsLinkageFor);
//   - a pin nobody chose (the client's roots) belongs to the one conversation using
//     a client that does not multiplex conversations, which adopts it
//     (adoptsUnchosenPin): the Claude Code CLI, whose roots are its project. On a
//     client that does, it belongs to none;
//   - after a daemon restart all of this is read back from the rows: the chooser
//     from the pin's row, and the identities seen from the logical-agent rows
//     (restoreRoutingState), so a pin nobody chose on a connection that was shared
//     is no one's to adopt by calling first, however long ago each identity last
//     called.

import (
	"context"
	"fmt"

	"github.com/plumbkit/plumb/internal/identity"
	"github.com/plumbkit/plumb/internal/lsppool"
	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/sessionstate"
	"github.com/plumbkit/plumb/internal/toolerror"
	"github.com/plumbkit/plumb/internal/tools"
)

// isConnectionsConversation reports whether agent id belongs to the conversation
// the connection's pin belongs to. See the file comment.
func (s *connSession) isConnectionsConversation(id string) bool {
	linkage := identity.Linkage(id)
	if linkage == "" {
		return false
	}
	if chooser := s.view().pinChooser; chooser != "" {
		return chooser == linkage
	}
	if s.multiplexesConversations() {
		return false
	}
	if linkage == s.externalID() {
		return true
	}
	return s.adoptsUnchosenPin(linkage)
}

// workspaceFor is the workspace a tool call by the agent in ctx resolves against
// (sessionWorkspaceFor), except that a call carrying no identity on a shared
// connection resolves against nothing. Such a call cannot be attributed to any
// conversation, and the connection's pin is one of them's: answering a relative
// path, or a pathless read (a search, git's default repository, the memories),
// from it served one conversation's project to a caller that may be another's.
// The write gate already refuses such a call's writes (#513); with "" its reads
// fail closed too, as they do while the pin is contested, and an absolute path is
// still judged by the boundary on its own. session_start resolves through this
// too, so such a caller is refused with the remedy and shown nothing of the
// project (conn_anonymous_shared.go). workspace() stays the ctx-less default for
// background goroutines.
func (s *connSession) workspaceFor(ctx context.Context) string {
	if s.anonymousOnSharedConnection(ctx) {
		return ""
	}
	return s.sessionWorkspaceFor(ctx)
}

// routesToOwnShard reports whether a stamped agent the connection does not yet
// count as shared is nonetheless given a shard of its own: on a client known to
// multiplex conversations every agent is, from its first call, and on any client
// an agent whose conversation the connection's pin does not belong to is. Either
// way the connection's state is never another conversation's to inherit.
func (s *connSession) routesToOwnShard(id string) bool {
	return id != "" && (s.multiplexesConversations() || !s.isConnectionsConversation(id))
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
		fmt.Errorf("refusing this call for logical agent %q: it has not chosen a workspace. %s Call session_start with workspace set to the absolute root of the project you are working in (and session_id %q), then retry; an agent's first session_start always lands", id, s.unpinnedWhy(id), identity.Linkage(id)),
		toolerror.KindWorkspaceBoundary,
		toolerror.ClassRepinWorkspace,
		toolerror.WithTool("session_start"),
		toolerror.WithDetail("scope", "agent"),
		toolerror.WithDetail("reason", "agent_unpinned"),
	)
}

// unpinnedWhy says why an unpinned agent's paths are not resolved against the
// connection's pin, from who the pin is recorded as chosen by, never from a guess:
//
//   - another conversation: that conversation pinned the serve to its own project
//     (named instead on a client that identified itself and runs one conversation
//     per serve, as after a /clear, where no other conversation is live);
//   - a session_start with no identity: on a multiplexing client that was another
//     conversation (a chat carries none); on a one-conversation client it was
//     most likely this agent's own hookless call, so the remedy is to repeat it;
//   - nobody on record (the serve's rows were reclaimed, or there is no state
//     database): the caller may be alone, so only the absence of a record is said.
func (s *connSession) unpinnedWhy(id string) string {
	const another = "Another conversation shares this plumb serve and pinned it to its own project, and plumb will not resolve your paths there."
	chooser := s.view().pinChooser
	switch {
	case chosenByAConversation(chooser) && chooser != identity.Linkage(id) && (s.multiplexesConversations() || s.clientNameStr() == ""):
		return another
	case chosenByAConversation(chooser) && chooser != identity.Linkage(id):
		return fmt.Sprintf("This serve's workspace was chosen by conversation %q, not yours, and plumb will not resolve "+
			"your paths there.", chooser)
	case chooser == sessionstate.PinChooserAnonymous && s.multiplexesConversations():
		return another
	case chooser == sessionstate.PinChooserAnonymous:
		return "This serve's workspace was chosen by a session_start that carried no session_id, so plumb cannot tell it was yours, " +
			"and will not resolve your paths there: repeat that session_start with the workspace."
	}
	return "plumb has no record that your conversation chose this connection's pin, so it will not resolve your paths there."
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
	language := lsppool.LanguageNone
	if v := s.view(); v.acquiredRoot == root {
		language = v.acquiredLanguage
	}
	if _, _, err := s.repinAgent(ctx, root, language, sessionstate.PinSourceSessionStart, false); err != nil {
		s.log().Debug("daemon: a detached agent could not adopt the connection pin it set", "agent", sh.id, "err", err)
	}
}
