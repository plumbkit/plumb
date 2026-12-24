package cli

// conn_repin_scope.go — moving the CONNECTION's pin deliberately, and refusing
// to move it by accident.
//
// Split from conn_repin.go by responsibility: that file owns resolving and
// applying a pin, this one owns who may move the connection's own pin and how
// that intent is carried. The two guards and the scope: "connection" route are
// a single story and were pushing conn_repin.go past the file-size cap.

import (
	"context"
	"errors"
	"fmt"

	"github.com/plumbkit/plumb/internal/identity"
	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/sessionstate"
	"github.com/plumbkit/plumb/internal/toolerror"
)

// connScopeAuthorisedKey marks a re-pin as an AUTHORISED connection-scoped move,
// and carries the agent that authorised it.
//
// repinConnection has to strip the caller's identity so the re-pin reaches the
// connection instead of being routed to that caller's shard — but the
// anonymous-forced-move guard keys on exactly that absence, so without this
// marker an authorised move would refuse itself. The identity is checked before
// the strip; this records that the check happened, and who the pin is then
// chosen by (pinChooserFor). The agent is "" for an authorised move made with no
// identity, which is allowed while the connection is not shared.
type connScopeAuthorisedKey struct{}

func withConnScopeAuthorised(ctx context.Context, agent string) context.Context {
	return context.WithValue(ctx, connScopeAuthorisedKey{}, &agent)
}

func connScopeAuthorised(ctx context.Context) bool {
	_, ok := ctx.Value(connScopeAuthorisedKey{}).(*string)
	return ok
}

// connScopeAgent is the agent that authorised a connection-scoped move, or "".
func connScopeAgent(ctx context.Context) string {
	if agent, ok := ctx.Value(connScopeAuthorisedKey{}).(*string); ok {
		return *agent
	}
	return ""
}

// repinConnection moves the CONNECTION's pin on behalf of an identified agent
// (session_start scope: "connection"), rather than the caller's own shard.
//
// It exists because a shared connection's pin otherwise had no attributable way
// to move at all. An identified caller routes to repinAgent and moves its shard;
// only an ANONYMOUS forced call reached the connection level, which is the hole
// acceptance (a) names. Refusing that without providing this would have frozen
// the pin permanently, and on a client like DSH — one MCP connection multiplexed
// across every agent — a frozen connection pin means no agent can relocate the
// project at all.
//
// The caller must be identified. The move resets every peer shard that has not
// pinned a root of its own (followConnectionShards), including its read, write
// and undo state, so it has to be attributable to the agent that asked for it.
func (s *connSession) repinConnection(ctx context.Context, folder, langOverride string, force bool) (repinOutcome, error) {
	id := mcp.LogicalAgentFromCtx(ctx)
	if id == "" && s.logicalAgents.SharedWith("") {
		return repinOutcome{}, toolerror.Wrap(
			fmt.Errorf(`refusing a connection-scoped re-pin to %s: this connection serves several logical agents and this call carries no identity, so a move that resets every peer's workspace, read tracking and undo state cannot be attributed to the agent that asked for it. Identify yourself — pass session_start.session_id, or a per-call _meta[%s] — and retry with scope: "connection"`, folder, mcp.MetaLogicalAgentKey),
			toolerror.KindPinRefused,
			toolerror.ClassFixArguments,
			toolerror.WithTool("session_start"),
			toolerror.WithDetail("scope", "connection"),
			toolerror.WithDetail("requested", folder),
		)
	}
	s.log().Info("daemon: connection-scoped re-pin", "agent", identity.Label(id), "requested", folder, "force", force)
	// Another conversation working on the connection is kept where it is, so it
	// needs a shard to be kept in (conn_repin_scope_keep.go).
	s.shardOtherConversations(identity.Linkage(id))
	// Deliberately NOT under the caller's ctx identity: this moves the
	// CONNECTION, so it must reach attachOrRepinTo rather than being routed to
	// the caller's shard by repinShard.
	out, err := s.repinWorkspaceFrom(withConnScopeAuthorised(mcp.WithoutLogicalAgent(ctx), id), folder, langOverride, sessionstate.PinSourceSessionStart, pinTriggerLive, force)
	if err != nil || id == "" {
		return out, err
	}
	// The stripped ctx made repinWorkspaceFrom settle the ANONYMOUS declaration
	// marker, not this agent's. A deliberate move of the connection is a
	// settling path for its caller too, so clear the caller's own marker —
	// otherwise it kept resolving to nothing after a successful call.
	s.clearDeclarationRefused(id)
	// A detached caller does not follow the connection, so it takes the root it
	// just named as its own first pin (conn_agent_shard_unpinned.go).
	s.adoptConnectionPin(ctx, out.root)
	out.effective = s.connScopeCallerRoot(id, out)
	return out, nil
}

// connScopeCallerRoot is the root an identified caller of a connection-scoped
// re-pin resolves against afterwards.
//
// It is decided by WHETHER the caller's shard follows the connection, not by
// comparing roots after the fact. A shard that follows resolves against the
// root this move left the connection at — even if a peer's concurrent
// connection move has already dragged it on, which a root comparison
// mislabelled as "your own pin". Whether it follows is followsConnectionLocked,
// the same predicate followConnectionShards drags by, so the two agree on WHICH
// shards follow: a subagent on its conversation's chosen root was left there by
// the move but told it now worked in the connection's new root (review of #535
// merged with #533). They agree on a connection's first pin too: the shard that
// follows sits at "" and is moved to the new root with the rest (#567), so what
// is reported here is where workspaceFor then resolves.
//
// A shard that does not follow (its agent chose its root, in this life or by a
// persisted pin restored from an earlier one) reports its own root.
//
// Two more things the caller's next call does are done here too, so the
// report names what workspaceFor will resolve. A refused declaration, the
// caller's own or its conversation's, resolves it against nothing. A caller
// with no shard yet gets one as its next call would, which seeds a subagent
// from its conversation's chosen root rather than the connection's.
//
// The shard is read after the move: the move and the shard are guarded by
// different locks, and holding both would invert the documented order
// (shardsMu before sh.mu, s.mu innermost). selfPinned only ever goes from false
// to true, and a self-pinned shard's root changes only through its own agent's
// repinAgent. Two transient, report-only windows remain: this agent's own
// concurrent session_start, and its conversation self-pinning between the
// parentChose read and the shard read (followParentShard can move the subagent
// in that gap).
func (s *connSession) connScopeCallerRoot(id string, out repinOutcome) string {
	ctx := mcp.WithLogicalAgent(context.Background(), id)
	if _, _, pending := s.pendingDeclarationForCall(ctx); pending {
		return ""
	}
	sh := s.shardFor(ctx)
	if sh == nil {
		return out.root
	}
	s.shardsMu.Lock()
	parentChose := s.parentChoseLocked(id)
	s.shardsMu.Unlock()
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	if followsConnectionLocked(sh, parentChose) {
		return out.root
	}
	return sh.root
}

// refuseAnonymousForcedMove refuses a forced connection re-pin that carries no
// identity on a connection serving several agents.
//
// session_start sits outside the write gate so identity stays declarable, and
// repinShard returns nil without a per-call identity, so an anonymous forced
// call reached the connection level — moving the pin and dragging every peer
// shard that had not chosen a root of its own, resetting its read, write and
// undo state, with nobody to attribute it to.
//
// This could not be refused until there was another way to move the connection:
// an identified caller routed to its own shard, and a roots notification
// re-pins unforced and is refused by the sticky guard, so refusing here alone
// would have frozen a shared connection's pin for good — fatal on a client like
// DSH, which multiplexes every agent over one connection. scope: "connection"
// is that way (repinConnection), and connScopeAuthorised marks a move that came
// through it, since routing requires the identity to be stripped first.
//
// It also refuses an anonymous explicit move, forced or not, off a pin a
// conversation's explicit session_start chose (pinChooser, on a session_start
// pin), whether or not the connection has seen a second identity: while that
// conversation is the only one there, the connection's pin IS its pin, so an
// unidentified caller (a desktop chat) moving it moved that conversation's
// workspace from under it. A pin a conversation only adopted (the client's roots)
// keeps the roots rule: a later explicit session_start may move it.
//
// Extracted from attachOrRepinTo to keep that function under the complexity cap.
func (s *connSession) refuseAnonymousForcedMove(ctx context.Context, v *sessionView, prev, root string, trigger pinTrigger, force bool) error {
	if trigger != pinTriggerLive || prev == "" || root == prev ||
		mcp.LogicalAgentFromCtx(ctx) != "" || connScopeAuthorised(ctx) {
		return nil
	}
	chosen := v.pinOrigin == sessionstate.PinSourceSessionStart && chosenByAConversation(v.pinChooser)
	if !chosen && (!force || !s.logicalAgents.SharedWith("")) {
		return nil
	}
	pinned := s.pinnedForCaller(ctx, prev) // never another conversation's path to this caller
	msg := fmt.Sprintf(`refusing a forced re-pin from %s to %s: this connection serves several logical agents and this call carries no identity, so a move that resets every peer's workspace, read tracking and undo state cannot be attributed to the agent that asked for it. Identify yourself — pass session_start.session_id, or a per-call _meta[%s] — then move the connection deliberately with scope: "connection"`, pinned, root, mcp.MetaLogicalAgentKey)
	if chosen {
		msg = fmt.Sprintf(`refusing to re-pin this connection from %s to %s: that pin was chosen by an identified conversation, which is working in it, and this call carries no identity, so it cannot be told apart from another conversation moving that one's workspace from under it. Identify yourself — pass session_start.session_id, or a per-call _meta[%s] — and call session_start with your own workspace: an identified conversation gets a pin of its own`, pinned, root, mcp.MetaLogicalAgentKey)
	}
	s.log().Warn("daemon: anonymous re-pin refused", "pinned", prev, "requested", root, "chosen_by_a_conversation", chosen, "force", force)
	return toolerror.Wrap(
		errors.New(msg),
		toolerror.KindPinRefused,
		toolerror.ClassFixArguments,
		toolerror.WithTool("session_start"),
		toolerror.WithDetail("scope", "connection"),
		toolerror.WithDetail("pinned", pinned),
		toolerror.WithDetail("requested", root),
	)
}

// refuseStickyRepin builds the sticky-pin refusal (issue #182) and records it
// for the operator. Extracted from attachOrRepinTo to keep that function under
// the complexity cap; the reasoning for each part stays with the statements.
//
// To a call with no identity on a shared connection the pinned root and its
// provenance are not named (pinnedForCaller): they are another conversation's.
func (s *connSession) refuseStickyRepin(ctx context.Context, v *sessionView, prev, root string) error {
	remedy := s.repinRemedy()
	s.log().Warn("daemon: session_start re-pin refused — explicit pin held (sticky, issue #182)", "pinned", prev, "requested", root, "contested", s.pinContested())
	// Surface the refused steal attempt to the operator (TUI /
	// dashboard); a later successful re-pin clears Health below. The
	// remedy is appended here too (issue #358) — the dashboard alert
	// renders HealthMessage directly, so a message with no next step
	// left the operator with nothing actionable but a loop.
	s.markBoundaryViolation(fmt.Sprintf("session_start re-pin refused: explicit pin %s is sticky; requested %s (issue #182). %s", prev, root, remedy))
	// Classified at "connection" scope: unlike the per-agent refusal in
	// conn_agent_shard.go, force: true here moves the pin EVERY agent on
	// this connection resolves against — and the pin may have been
	// restored from persistence for another conversation entirely. A
	// client must therefore surface this rather than retry it
	// automatically; the scope in Details is what lets it tell the two
	// apart without parsing the sentence.
	pinned, prov := s.pinnedForCaller(ctx, prev), pinProvenanceOf(v).String()
	if pinned != prev {
		prov = "provenance withheld from an unidentified caller"
	}
	return toolerror.Wrap(
		fmt.Errorf("refusing to re-pin this connection from %s to %s: the current pin was set by an explicit session_start (%s), and silently moving it would retarget every relative-path call made over this shared connection — issue #182: a multiplexing client can run several agent sessions over one plumb serve process. %s", pinned, root, prov, remedy),
		toolerror.KindPinRefused,
		toolerror.ClassRepinWorkspace,
		toolerror.WithTool("session_start"),
		toolerror.WithDetail("scope", "connection"),
		toolerror.WithDetail("pinned", pinned),
		toolerror.WithDetail("requested", root),
	)
}

// pinOwnedBySoleAgent reports whether THIS live explicit re-pin is the pin's own
// conversation moving it, on a connection that has never carried another
// identity.
//
// The sticky guard exists to stop a PEER stealing a pin (issue #182), and its
// refusal says so: "silently moving it would retarget every relative-path call
// made over this shared connection". On a connection that carries one
// conversation there is no IDENTIFIED peer: the pin's chooser is the caller and
// nothing identified follows a move. Demanding force asked the only agent there
// is to promise not to displace itself. That is how a DSH conversation whose
// per-agent `plumb serve` is declared automatically at its launch directory
// could never register the git worktree it actually worked in: its own
// declaration came back as a shared-connection steal, and the refusal told it
// to do the thing it had already done (run one serve per agent).
//
// The exemption is not free of victims, and the doc says so (G5): an
// identity-less caller that was resolving against this connection's pin (a
// non-multiplexing serve carrying one identified conversation and one anonymous
// chat) follows the move, because plumb cannot tell that chat from the chooser's
// own conversation. Identifying the chat, or one serve per conversation, is the
// remedy; on a multiplexing client the chat already resolves nowhere.
//
// Ownership, not merely being the only identity, is the test. An identified
// caller that did not choose the pin (an identity-less chat did, or the client's
// folders did) is still refused: it may be moving a workspace someone else is
// working in. A caller on a connection that HAS carried a second identity never
// reaches the guard — it routes to its own shard (repinShard).
func (s *connSession) pinOwnedBySoleAgent(ctx context.Context, v *sessionView) bool {
	id := mcp.LogicalAgentFromCtx(ctx)
	if id == "" {
		return false
	}
	linkage := identity.Linkage(id)
	if linkage == "" || !chosenByAConversation(v.pinChooser) || v.pinChooser != linkage {
		return false
	}
	// OneConversation is implied whenever this guard is reached: stickyPinHolds
	// runs only when repinShard returned nil, and shardFor hands any caller a
	// shard once a second identity has been seen. It is kept at the decision
	// point as an assertion for a future caller of this predicate; the direct
	// test pins it.
	return s.logicalAgents.OneConversation(linkage)
}

// stickyPinHolds answers whether the sticky-pin guard (issue #182) stops this
// re-pin, and with what error. handled=true means attachOrRepinTo must return
// without moving anything; err distinguishes a refusal the caller must see from
// a roots-driven request that is simply kept off an explicit pin.
//
// Extracted from attachOrRepinTo, condition and all, to keep that function
// under the complexity cap as guards accumulate on it.
func (s *connSession) stickyPinHolds(ctx context.Context, v *sessionView, origin sessionstate.PinSource, prev, root string, trigger pinTrigger, force bool) (handled bool, refused error) {
	// Sticky-pin guard (issue #182). Only a LIVE re-pin away from a pin held
	// by an explicit session_start is gated: a same-root request falls
	// through to the promotion branch below, a restore replay is never
	// blocked (the pin's owner re-attaching is not a peer stealing it), and
	// a roots/auto-attach pin is not sticky — the first explicit pin must
	// always land.
	if !force && trigger == pinTriggerLive && prev != "" && root != prev &&
		v.pinOrigin == sessionstate.PinSourceSessionStart {
		if origin == sessionstate.PinSourceSessionStart {
			// The pin's own conversation, alone on the connection, is not an
			// IDENTIFIED peer stealing its pin: it moves what it already chose, and
			// no identified agent follows (pinOwnedBySoleAgent). An identity-less
			// caller that was resolving against the pin does follow it (G5).
			if s.pinOwnedBySoleAgent(ctx, v) {
				s.log().Info("daemon: own-pin re-pin without force allowed — the connection's sole agent moves its own pin",
					"agent", identity.Label(mcp.LogicalAgentFromCtx(ctx)), "pinned", prev, "requested", root)
				return false, nil
			}
			return true, s.refuseStickyRepin(ctx, v, prev, root)
		}
		// A roots-driven re-pin (the client dropped our root from its
		// reported set) is a weaker signal than the deliberate pin: keep the
		// pin, no error — the live counterpart of the persisted-pin
		// promotion rule. onRootsChanged short-circuits this case up front;
		// this in-lane check is the authoritative one.
		s.log().Info("daemon: roots re-pin skipped — explicit session_start pin held (issue #182)", "pinned", prev, "requested", root)
		return true, nil
	}
	return false, nil
}
