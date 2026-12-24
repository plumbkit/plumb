package cli

// conn_link_external.go — session_start's external-ID linker, and who is told what
// resuming meant (#556).
//
// A connection has ONE linkage: the conversation its session record answers to. It
// is what `plumb mail --external-id`, the Stop-hook wake, name inheritance and
// every claim of "this connection is that conversation" resolve through, and it is
// the OWNER of the connection's identity (conn_agent_identity.go).
//
// Who may relink it is decided here, by what the call can prove about itself:
//
//   - A STAMPED call (the identity hook, or a per-call _meta) says which
//     conversation it is. One that names a conversation other than the linked one
//     is a second conversation sharing the connection (Claude desktop's Code tab),
//     and it must not take the first one's linkage, name and mail (#564): it keeps
//     the connection as it is and is given an identity of its own, like a subagent
//     (conn_agent_roster.go).
//   - An UNSTAMPED call cannot be told from the conversation it would replace, so
//     it relinks as it always has. That is the only way a client with no per-call
//     identity can hand a connection to its next conversation.
//   - The exception that keeps Claude Code's /clear whole: /clear starts a NEW
//     conversation id on the same connection, which a stamped call alone cannot
//     tell from a second concurrent conversation. The SessionStart hook says so
//     (`source: "clear"`), and that marker lets the connection hand its identity to
//     the conversation whose first call arrives (conn_clear_handover.go), before
//     this linker runs.
//
// What it does decide is how much a resume is worth:
//
//   - The connection takes back its conversation's NAME as soon as it is linked, by
//     whichever agent's call that happened to be: the name is the conversation's, and
//     mail addressed to it should wait for its owner, not vanish.
//   - What resuming MEANS is told to the owner alone, and once. A subagent that
//     happened to link the connection first, or another conversation sharing it, did
//     not resume anything, and being told it had is how a subagent that had never
//     existed came to report "resumed".
//   - Nothing but the name follows from the LINKAGE. The predecessor's session ID,
//     with the threads and the mail bound to it, is never granted by it: the linkage
//     is a conversation id, a routing key the model can type. Only a credential
//     proves an agent is its predecessor: the proxy credential (restoreIdentity), or
//     a resume credential the call presents, which is tried before the relink
//     (conn_resume_accept.go).

import (
	"context"
	"time"

	"github.com/plumbkit/plumb/internal/identity"
	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/session"
	"github.com/plumbkit/plumb/internal/tools"
)

// resumeState is a predecessor the connection found when it was linked to a
// conversation, waiting to be reported to that conversation's owner.
type resumeState struct {
	// linkage is the conversation whose predecessor this is. The news is that
	// conversation's: a connection relinked to another one drops it.
	linkage string
	// name is the name the connection now holds as a result, "" when the rename was
	// refused (a live peer holds it).
	name string
}

// linkExternalID is session_start's external-ID linker: it records the declared
// identity, links the session RECORD to its conversation, and takes back the
// conversation's name when it resumed within the grace window.
//
// Two ids are in play and they are deliberately different. The full id
// (`<conversation>` or `<conversation>/<agent>`) is what the shard machinery
// keys on, so a hook-stamped subagent gets its own pin and trackers. The
// LINKAGE is the conversation half only: `plumb mail --external-id`, the
// Stop-hook wake and name inheritance all address the conversation, and a
// subagent declaring itself must not rewrite the linkage its parent owns.
//
// ctx is the call's PER-CALL context: the stamped identity it arrived with, which
// is what tells the conversation's owner from an agent that merely reached the
// connection first.
//
// The resume runs once per linkage, when the connection is linked to it: a session
// already linked to this conversation (the parent already attached; a second
// subagent attaching) has nothing to resume, and re-running the rename against a
// name the session already holds is at best a no-op.
func (s *connSession) linkExternalID(ctx context.Context, externalID string) tools.LinkResult {
	linkage := identity.Linkage(externalID)
	if s.keepsLinkageFor(ctx, linkage) {
		// Declared, so its state-changing calls are admitted (#513), and recorded
		// as an identity on the connection. Nothing of the connection's moves.
		s.recordLogicalAgentAttach(externalID)
		return tools.LinkResult{}
	}
	// A presented resume credential is tried first, so that a restore it earns has
	// already moved the connection onto the predecessor's session ID before the
	// name-only relink below runs (and finds nothing left to resume).
	resumed := s.resumeWithCredential(ctx, linkage)
	s.relinkTo(externalID)
	if resumed == tools.ResumeRevoked {
		s.reissueAfterRevocation(linkage)
	}
	if resumed == tools.ResumeRestored {
		// The full restore supersedes the name resume the linkage would have reported.
		s.takeResume(linkage)
		return tools.LinkResult{InheritedName: s.sessionName(), Credential: resumed}
	}
	link := s.deliverResume(mcp.LogicalAgentFromCtx(ctx), linkage)
	link.Credential = resumed
	return link
}

// keepsLinkageFor reports whether a session_start naming the conversation linkage
// must leave the connection's linkage alone: it is stamped, so it is a conversation
// in its own right, and the connection is already linked to a different one.
//
// A connection linked to nothing has no one to take it from, and the call that
// names the conversation it is already linked to has nothing to move.
//
// An unstamped call takes the linkage (the hook failed open, or a /clear the hook
// did not announce), except on a client that multiplexes conversations: there it
// can come from any of them, and taking the linkage takes the linked one's name
// and mail.
func (s *connSession) keepsLinkageFor(ctx context.Context, linkage string) bool {
	if linkage == "" || (mcp.LogicalAgentFromCtx(ctx) == "" && !s.multiplexesConversations()) {
		return false
	}
	cur := s.externalID()
	return cur != "" && cur != linkage
}

// relinkTo links the session RECORD to the conversation externalID names: it moves
// the linkage, declares the identity, mirrors the linkage into the durable record,
// and takes back the conversation's name when it resumed. The connection's session
// ID, and with it the mail and threads bound to it, stay where they are. This is
// what a session_start has always done to a connection, and what a /clear handover
// does (conn_clear_handover.go); the resume it finds is left pending, for the
// session_start that tells its owner.
func (s *connSession) relinkTo(externalID string) {
	linkage := identity.Linkage(externalID)
	prev := s.externalID()
	alreadyLinked := linkage != "" && prev == linkage
	session.SetExternalID(s.sessionID(), linkage)
	// A relink from another conversation hands the whole connection over, pin
	// included; a first link hands over nothing (conn_agent_shard_unpinned.go).
	s.handOverPinChooser(prev, linkage)
	// The linkage may arrive AFTER the shard it belongs to. session_start's
	// Execute re-pins (creating the caller's shard, which seedsConnectionReads
	// then judges against an external id this call has not written yet) before it
	// resolves linkage, so a first session_start carrying a workspace argument
	// would otherwise cache an unseeded shard and never revisit it. Seed it here
	// instead of widening the rule.
	if !alreadyLinked && s.seedsOnLink(linkage) {
		s.seedShardOnLink(linkage)
	}
	s.recordLogicalAgentAttach(externalID)
	// Mirror the linkage into the durable identity record. Previously it
	// lived only in the session JSON, which is collected 24 h after the session
	// ends — so an outage longer than that lost the linkage while the identity
	// itself survived, and `plumb mail --external-id` stopped resolving a
	// session that had in fact recovered.
	s.persistIdentity()
	if !alreadyLinked {
		s.beginResume(linkage)
	}
}

// beginResume looks for the predecessor of a connection that has just been linked
// to a conversation and takes back its name. The name is resumed under a NEW
// internal session ID — this path never adopts IDs; only the proxy credential does
// that.
//
// session.Rename refuses a name a live session already holds, so two resumes
// racing on one external ID inside the grace window cannot both inherit it —
// mailbox delivery matches on the name string, and an ambiguous address silently
// misdelivers. Resuming, not renaming: the entitlement is the external ID the
// caller just presented, which is what lets a RESTARTED `plumb serve` — new proxy
// secret, new session ID, same conversation — take back the name its own durable
// record reserves.
func (s *connSession) beginResume(linkage string) {
	prev := session.FindEnded(linkage, 24*time.Hour)
	if prev == nil || !session.NamespaceVisible(*prev, s.view().namespace) {
		return // a session of another namespace is never resumed into this one
	}
	r := &resumeState{linkage: linkage}
	name, err := s.renameSessionResuming(prev.Name, linkage)
	if err == nil {
		r.name = name
	} else {
		// Log it: a silently dropped inheritance looks to the caller like the
		// session_id argument did nothing at all.
		s.log().Debug("daemon: could not inherit the previous session name; keeping the generated one",
			"inherited", prev.Name, "err", err)
	}
	s.mutate(func(v *sessionView) { v.pendingResume = r })
}

// deliverResume hands a pending resume to the conversation's owner, and to no
// one else. A subagent that happened to link the connection first, or another
// conversation sharing it, is told nothing: it did not resume, and being told it
// had is how a subagent that had never existed came to report "resumed" (#556).
//
// What the owner is told is true to what happened: the name came back (or was
// refused), and nothing else did.
func (s *connSession) deliverResume(stamp, linkage string) tools.LinkResult {
	if !s.callerIsOwner(stamp, linkage) {
		return tools.LinkResult{}
	}
	r := s.takeResume(linkage)
	if r == nil {
		return tools.LinkResult{}
	}
	return tools.LinkResult{InheritedName: r.name, NewIdentity: true}
}

// callerIsOwner reports whether a call stamped as stamp is the owner of the
// conversation linkage: its main thread, or — with no stamp to say otherwise —
// the only agent a connection nobody else is on can have.
func (s *connSession) callerIsOwner(stamp, linkage string) bool {
	if stamp != "" {
		return stamp == linkage
	}
	return !s.logicalAgents.SharedWith("")
}

// takeResume claims the pending resume of the conversation linkage, once. A resume
// found for another conversation is left where it is.
func (s *connSession) takeResume(linkage string) *resumeState {
	var r *resumeState
	s.mutate(func(v *sessionView) {
		if v.pendingResume != nil && v.pendingResume.linkage == linkage {
			r, v.pendingResume = v.pendingResume, nil
		}
	})
	return r
}
