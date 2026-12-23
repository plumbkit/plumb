package cli

// conn_logical_agent.go — observation of the logical-agent identities a
// connection declares, the shared-connection signature that keys on them, and
// the fail-closed ceiling that refuses what cannot be attributed.
//
// A stable, client-supplied logical-agent ID is promoted into the
// primary identity key. One `plumb serve` connection may multiplex several
// logical agents, and the daemon can only tell them apart — or refuse to share
// state — by the IDs they declare. The ID arrives on two channels:
// session_start's `session_id` argument (stable across reconnects, recorded at
// attach) and a per-call `tools/call._meta[MetaLogicalAgentKey]` (recorded per
// call, for clients that cannot set session_id at attach time).

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/session"
	"github.com/plumbkit/plumb/internal/stats"
	"github.com/plumbkit/plumb/internal/tools"
)

// logicalAgentState tracks the distinct logical-agent IDs observed on one
// connection. Guarded by mu because a multiplexing client issues tool calls
// concurrently; observing a new ID must be safe to interleave with any other
// read of the set.
type logicalAgentState struct {
	mu sync.Mutex
	// seen is the set of distinct IDs declared so far (attach-time session_id
	// and per-call _meta alike). It only grows: an ID a client has declared stays
	// declared for the connection's life, so a later re-check cannot un-see it
	// and flip the shared flag back off.
	seen map[string]struct{}
	// first is the first identity seen; from and sharedAt are when it and the second one
	// were. Between the two, history rows carry no id and are all by first (blankRow).
	first          string
	from, sharedAt time.Time
	// declared is the set of LINKAGES (linkageIDOf) that declared themselves
	// through session_start on this connection — its session_id argument, or
	// the per-call identity a successful session_start ran under. It is the
	// evidence refuse asks for before it lets a per-call identity route a
	// state-changing call to a per-agent shard (issue #513): an identity nobody
	// declared would otherwise get a fresh shard seeded from the connection's
	// root, and a relative write would land in whatever workspace the connection
	// holds. Keyed on the linkage so a hook-stamped subagent `<conv>/<agent>`,
	// which usually never calls session_start itself, rides its parent's
	// declaration. Like seen, it only grows, and it caches the declared_linkage
	// rows (restoreRoutingState).
	declared map[string]struct{}
	// choseRoot caches logical_agent.chose_root: the agents that chose a root of
	// their own, so a shard whose chosen root no row restores is refused rather
	// than seeded with someone else's (refuseLostChoiceLocked).
	choseRoot map[string]struct{}
	// multiplexed is set when this connection's serve forced the
	// shared-connection rules on (`plumb serve --multiplexed`, PLUMB_MULTIPLEXED),
	// whatever its client is called; see multiplexesConversations. Never cleared.
	// Also set when the connection's rows cannot be read (restoreRoutingState).
	multiplexed atomic.Bool
}

// record commits an identity and reports the connection's shared STATE and,
// separately, whether THIS record produced it — the transition from fewer than
// two committed identities to two.
//
// Two returns, not one, because the two consumers need different questions
// answered. The announcement is an EVENT: the operator needs telling
// once, so re-announcing on every declaration was the noise this card set out to
// remove. The health note is a STATE: it describes a condition that stays true
// for the connection's life, and conn_repin clears Health on ordinary successes
// (the same-root promotion at :279 and the re-pin at :348), so a note that can
// only be written on the transition is gone for good after the first re-pin —
// while the connection is still shared and still refusing anonymous
// state-changing calls with no diagnostic left to explain why. Collapsing both
// onto the transition bool made "announce once" eat "keep the state true".
func (l *logicalAgentState) record(id string) (shared, transition bool) {
	if id == "" {
		return false, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	wasShared := len(l.seen) > 1
	l.seenLocked(id)
	shared = len(l.seen) > 1
	return shared, shared && !wasShared
}

// seedsConnectionReads decides which agent's new shard inherits the reads the
// connection made before it turned shared: the agent whose id IS the
// connection's linkage — the conversation the session record is linked to,
// which the SessionStart hook and the identity hook both derive from the
// same client id — and only for the root the connection holds.
//
// Not "the first identity this process saw". After a daemon restart the
// connection tracker is rehydrated from the rows persisted under the empty
// agent id (the parent's reads), the proxy replays the pin but no agent id,
// and in the house pattern the parent is parked on the Agent tool while a
// subagent works — so the subagent's stamped call is routinely the FIRST the
// new session sees, and a first-seen rule would hand it the parent's reads,
// letting it edit in strict mode files it never read. The linkage survives
// the restart in the durable identity record, so keying on it does not.
//
// Root too: a shard that restored a pin elsewhere (loadPinForAgent) must not
// resurrect reads for a workspace it is not pinned to; ReadTracker.Reset
// documents that a read is only ever valid for the root it was made under.
//
// KNOWN LIMIT, deliberately not closed by guessing: a connection that never
// declares a linkage — a client that identifies every agent by per-call _meta
// and never passes session_start.session_id, which sharedIdentityRemedy
// sanctions — has no linkage owner, so nobody is seeded and its first agent
// re-reads once at the flip. That is the behaviour every client had before the
// identity channel existed. The alternative, falling back to "the first
// identity this process saw", is the unsafe rule above wearing a narrower hat:
// it would still hand a subagent the parent's rehydrated reads after a daemon
// restart, and letting an agent edit in strict mode a file it never read is a
// worse failure than making it read the file again.
//
// On a client that multiplexes conversations, an unstamped call is another
// conversation (a desktop chat), not this one's hook failing open, so the
// connection's reads seed only the conversation the pin belongs to
// (seedsOnLink).
func (s *connSession) seedsConnectionReads(id, shardRoot, connRoot string) bool {
	if id == "" {
		return false
	}
	return id == s.externalID() && shardRoot == connRoot && s.seedsOnLink(id)
}

// seedsOnLink reports whether the conversation linkage may be given the
// connection's reads at all: always on a one-conversation client, and on a
// multiplexing one only when the connection's pin is that conversation's.
func (s *connSession) seedsOnLink(linkage string) bool {
	return !s.multiplexesConversations() || s.isConnectionsConversation(linkage)
}

// linkageIDOf returns the conversation half of a logical-agent id. A Claude
// Code subagent is stamped `<conversation>/<agent>` by the PreToolUse hook;
// the session RECORD (external id, name inheritance, `plumb mail
// --external-id`, the Stop-hook wake) is linked to the conversation, so a
// subagent declaring itself never rewrites the linkage its parent owns, while
// the shard machinery keeps the full id. A plain id is its own linkage.
func linkageIDOf(id string) string {
	if i := strings.IndexByte(id, '/'); i >= 0 {
		return id[:i]
	}
	return id
}

// logicalAgentLabel renders a logical-agent id for logs and status lines:
// the first eight characters of the conversation half, plus `/agent-<first
// eight of the agent half>` for a hook-stamped subagent. Nothing is stored;
// the label is derived from the id's shape on every render.
func logicalAgentLabel(id string) string {
	conv, agent := id, ""
	if i := strings.IndexByte(id, '/'); i >= 0 {
		conv, agent = id[:i], id[i+1:]
	}
	label := shortIDPrefix(conv)
	if agent != "" {
		label += "/agent-" + shortIDPrefix(agent)
	}
	return label
}

func shortIDPrefix(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

// sharedWith reports whether the connection is shared once the caller of THIS
// request is counted — the observed set plus id. It is THE gate for per-agent
// keying: below it the connection itself is the identity and no shard is created.
//
// It counts the caller because a routing decision must not require a commitment.
//
// A subagent's first session_start declares an identity the connection has never
// seen. Recording it up front would make the plain "len(seen) > 1" reading true,
// but `seen` only grows, so a call that is then REFUSED would have flipped the
// connection into per-agent keying for every peer — each peer's next call landing
// on a fresh shard with an empty read tracker, and strict mode rejecting its edits
// with "has not been read". Asking the question hypothetically instead lets the
// refusal leave no trace in the identity set: the commitment happens on the
// success path, through session_start's external-ID linker.
//
// An anonymous call (id == "") has no caller to count, so it asks the plain
// question: are two or more identities already committed.
func (l *logicalAgentState) sharedWith(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sharedWithLocked(id)
}

// sharedWithLocked is sharedWith for a caller already holding l.mu.
func (l *logicalAgentState) sharedWithLocked(id string) bool {
	if len(l.seen) > 1 {
		return true
	}
	if id == "" {
		return false
	}
	if _, ok := l.seen[id]; ok {
		return false
	}
	return len(l.seen) == 1
}

// armed reports whether the ceiling would refuse an unattributable call on this
// connection right now: it is shared. It is the question the orientation note
// asks, and refuse's own predicate minus the caller's id, so the two cannot
// describe different worlds.
func (l *logicalAgentState) armed(id string) bool {
	return l.sharedWith(id)
}

// refusalKind is why the ceiling refuses a call, or refusalNone.
type refusalKind int

const (
	refusalNone refusalKind = iota
	// refusalAnonymous: a shared connection and no per-call identity.
	refusalAnonymous
	// refusalUndeclared: a per-call identity whose linkage never declared
	// itself through session_start on this connection (issue #513).
	refusalUndeclared
)

// refuse reports whether a call declaring callID must be refused on this
// connection. See refusal for the rule.
func (l *logicalAgentState) refuse(callID string) bool {
	return l.refusal(callID) != refusalNone
}

// refusal decides the fail-closed ceiling for a call declaring callID.
//
// Anonymous: refused once the connection is shared (two or more distinct IDs
// observed). A non-shared connection needs no ID — the connection itself is the
// identity.
//
// The attach-time fallback was removed from this decision. Before that, an
// anonymous call was admitted whenever ANY session_start had attached — and
// shardFor then attributed the call to the agent that attached LAST, so an
// unattributable write landed in a peer's trackers and, after that peer's
// force-pin, in the peer's project. Admitting a call on the strength of an
// identity it did not present is attribution by guesswork; on a shared
// connection only a presented ID admits a state-changing call.
//
// Identified: refused when the connection is shared COUNTING THE CALLER — the
// exact predicate shardFor routes on, so this refuses precisely the calls that
// would be served a per-agent shard — and the id's linkage was never declared
// through session_start (issue #513). Presenting an id is not the same as
// having declared one: an id nothing declared (a model typing `plumb_agent`,
// a client sending _meta it never announced) got a fresh shard seeded from the
// connection's root, so its relative write landed in whichever workspace the
// connection held — the misroute an anonymous call is refused for. The linkage,
// not the full id, is what must be declared, because a hook-stamped subagent
// `<conv>/<agent>` rarely calls session_start and is vouched for by `<conv>`.
// session_start itself is not state-changing, so the remedy stays reachable.
// Exempt: a connection where every observed identity, the caller's included,
// shares one linkage (see oneConversationLocked's call site).
func (l *logicalAgentState) refusal(callID string) refusalKind {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.sharedWithLocked(callID) {
		return refusalNone
	}
	// No exemption for a connection where no caller has stamped yet. That
	// exemption let every anonymous write through on Claude
	// desktop's connector, whose stamp was being dropped in transit, and a
	// worktree edit landed in another agent's checkout (2026-09-30). An
	// unattributable write is refused; the refusal names the remedy.
	if callID == "" {
		return refusalAnonymous
	}
	linkage := linkageIDOf(callID)
	if _, ok := l.declared[linkage]; ok {
		return refusalNone
	}
	// One conversation is not a shared connection in the sense the gate
	// guards: a main thread that never called session_start and its own
	// hook-stamped subagents all answer to the same linkage, so there is no
	// OTHER conversation's workspace a call could be misrouted into. This is
	// the Claude Code CLI's everyday topology; refusing it would lock the main
	// thread out the moment its first subagent made any call. An identity with
	// a different linkage — an invented one included — breaks the condition,
	// and from then on every undeclared linkage is refused.
	if l.oneConversationLocked(linkage) {
		return refusalNone
	}
	return refusalUndeclared
}

// recordLogicalAgentAttach records a session_start.session_id identity, which
// is also a declaration of its linkage.
func (s *connSession) recordLogicalAgentAttach(id string) {
	s.declareLogicalAgent(id)
	s.recordLogicalAgent(id)
}

// recordLogicalAgentCall records a per-call identity (_meta or the stamp
// argument).
func (s *connSession) recordLogicalAgentCall(id string) {
	s.recordLogicalAgent(id)
}

// recordCall commits an identity that arrived on the PER-CALL channel;
// recordAttach one that arrived at attach time. Both commit it to seen the same
// way; only the attach channel is session_start, so only it also declares the
// linkage (issue #513).
func (l *logicalAgentState) recordCall(id string) (shared, transition bool) {
	return l.record(id)
}

// recordAttach commits an attach-time identity. See recordCall.
func (l *logicalAgentState) recordAttach(id string) (shared, transition bool) {
	l.declare(id)
	return l.record(id)
}

// declaredAgentCtx is the third identity channel: the `session_id` a caller
// declares INSIDE session_start, promoted to this call's logical-agent identity.
//
// The two channels above arrive before the tool runs — _meta is parsed at
// dispatch, and an attach-time session_id from a PREVIOUS call is already
// recorded. Neither covers the case the field actually produces: a subagent
// whose first contact declares its identity and names its workspace in one call,
// over a client that cannot inject a per-call _meta. Without an identity on that
// call's ctx, repinShard declines it and the re-pin runs on the CONNECTION,
// moving every peer agent's workspace with it (issue #182). Attributing it to
// the id the caller just declared keeps the move on that agent's own shard.
//
// A per-call _meta identity, being the stronger channel (it is asserted per
// call rather than per attach), always wins.
//
// Nothing is RECORDED here. Putting the id on the ctx is enough for shardFor and
// repinShard to route this call to its own agent (they ask sharedWith, which
// counts the caller hypothetically), and it leaves the identity set untouched if
// the call is then refused. The commitment — the observed set, the attach-time
// fallback identity, the external-ID registration — happens on session_start's
// success path through externalIDFn. An agent whose re-pin was refused never
// attached, and must leave nothing behind: not an identity its peers' anonymous
// calls could inherit, and not a shared-connection flag that resets every peer's
// read tracking.
func (s *connSession) declaredAgentCtx(ctx context.Context, id string) context.Context {
	if id == "" || mcp.LogicalAgentFromCtx(ctx) != "" {
		return ctx
	}
	return mcp.WithLogicalAgent(ctx, id)
}

// recordLogicalAgent is the single choke point every identity channel feeds
// (session_id at attach, _meta per call), so the shared-connection detection
// sees one consistent view regardless of how the ID arrived.
//
// The announcement and the health note are driven by different halves of
// record's answer, because they answer different questions. The Warn
// fires on the TRANSITION — once per connection, so peers declaring themselves
// do not re-announce a condition the operator has already been told about. The
// health note is re-asserted on every declaration while the connection is
// SHARED, because conn_repin clears Health on ordinary successes and a note
// written only on the transition could never come back — leaving a connection
// that is still shared, and still refusing anonymous state-changing calls, with
// nothing on the session record to explain the refusal.
func (s *connSession) recordLogicalAgent(id string) {
	shared, transition := s.logicalAgents.record(id)
	// Durable before the shared check, and for the FIRST identity too: the
	// connection that must come back armed is one where two agents declared
	// themselves, and the first declaration is half that evidence. Recording it
	// only once the connection is already shared would lose the coordinator
	// whenever the subagent's declaration is the one that crosses a restart.
	s.persistLogicalAgent(id)
	// A pin nobody chose belongs to the sole conversation using a client that
	// does not multiplex conversations (conn_pin_chooser.go).
	s.adoptUnchosenPin()
	if !shared {
		return
	}
	if transition {
		s.log().Warn("daemon: shared connection detected — multiple logical agents multiplexed over one serve; per-agent state is isolated, anonymous state-changing calls are refused",
			"agent", logicalAgentLabel(id))
	}
	s.markSharedConnectionDetected()
}

// markSharedConnectionDetected records the shared-connection condition on the
// session record so it is visible to an operator, not merely refused per call.
// It is deliberately NOT "blocked": the hard refusal is reserved for the
// anonymous call path below. Per-agent keying (step 2) is in effect, so
// distinct-ID agents no longer share pin/trackers; anonymous state-changing
// calls are still refused because they cannot be attributed.
//
// It never downgrades a more specific, more actionable note another path has
// written (contested_pin, blocked): Health is a single field per session, and
// before the latch this mark rewrote it on every identity declaration, making any
// other note's lifetime "until the next peer call". Writing is therefore
// conditional and idempotent — the note lands when Health is empty or already
// this same mark, and re-asserting it is a no-op — which is what lets the caller
// call this on EVERY declaration while shared without the clobbering returning.
// The announcement is separate, and stays on the transition.
func (s *connSession) markSharedConnectionDetected() {
	if s.sessionID() == "" {
		return
	}
	session.Patch(s.sessionID(), func(info *session.Info) {
		if info.Health != "" && info.Health != "shared_connection_detected" {
			return
		}
		info.Health = "shared_connection_detected"
		info.HealthMessage = "multiple logical agents share this connection; per-agent state is isolated, and a state-changing call carrying no identity, or one no session_start declared, is refused — " + sharedIdentityRemedy
	})
}

// refuseSharedStateChange is the fail-closed ceiling. It refuses a mutating
// tool call that arrives on a shared connection without a trustworthy
// logical-agent identity — none at all, or one whose linkage no session_start
// declared (issue #513) — naming the supported topology and its remedy. Read
// calls are never refused: sharing read-only state is safe, and the acceptance
// contract is about state-changing operations resetting a peer's pin, trackers,
// rate budget, undo state or language.
func (s *connSession) refuseSharedStateChange(_ context.Context, name, logicalAgent string) error {
	if !slices.Contains(tools.StateChangingToolNames(), name) {
		return nil
	}
	switch s.logicalAgents.refusal(logicalAgent) {
	case refusalNone:
		return nil
	case refusalUndeclared:
		return undeclaredIdentityErr(name, logicalAgent)
	}
	return fmt.Errorf("shared connection: %s is a state-changing call with no logical-agent identity, so it cannot be attributed to one of the agents multiplexing this connection, and plumb will not guess whose workspace it belongs to — %s. If the Claude Code hook is already installed, one call can still miss its stamp under load: retry once, which usually succeeds", name, sharedIdentityRemedy)
}

// undeclaredIdentityErr is the refusal for a per-call identity whose linkage no
// session_start on this connection declared (issue #513). The session_id it
// names is the LINKAGE — for a hook-stamped subagent `<conv>/<agent>` that is
// its conversation's id, not the stamp — so the wording says which.
//
// It also asks for `workspace`. A session_start that only declares leaves the
// caller on whatever root its shard was seeded with, usually the connection's,
// which on a shared connection may be another agent's checkout: the declaration
// would then admit exactly the misrouted write this refusal stopped.
func undeclaredIdentityErr(name, logicalAgent string) error {
	stamp := stats.SanitiseAgentID(logicalAgent)
	linkage := linkageIDOf(logicalAgent)
	which := "the identity you are stamping"
	if linkage != logicalAgent {
		which = "your conversation's id, the part of your stamp before `/`; a subagent is covered once its conversation has declared itself"
	}
	return fmt.Errorf("shared connection: %s carries the logical-agent identity %q, but no session_start on this connection has declared it, so plumb cannot tell which workspace it belongs to and will not guess — call session_start with session_id %q (%s) and workspace set to the absolute path of the project you are working in, then retry. Without workspace, your relative paths may resolve against the connection's root, which can be another agent's checkout",
		name, stamp, stats.SanitiseAgentID(linkage), which)
}

// sharedIdentityRemedy names the ways an agent on a shared connection gets an
// identity, cheapest first. Identity comes before topology on purpose:
// the previous wording led with "one plumb serve per agent", the
// one remedy an agent cannot apply from inside a tool call.
const sharedIdentityRemedy = "every call must carry its agent's identity. On Claude Code (terminal or the desktop app), `plumb hooks install claude-code` stamps every call; on Claude desktop, restart the app after upgrading plumb so it re-reads the tool list. A client whose transport can set it sends a per-call _meta[" + mcp.MetaLogicalAgentKey + "]. A session_start session_id alone identifies that call, not later ones. Otherwise, run one plumb serve per agent"

// stampChannelState is session_start's view of the per-call identity channel,
// observed on THIS call rather than assumed from a hook being installed.
// session_start is stamped like any other plumb tool when the channel works, so
// an unstamped arrival here is the SAME absence refuse will reject a write on —
// which is why it can be reported at orientation instead of at the first refused
// write.
//
// Shared is read through sharedWith rather than restated, so the note and the
// gate cannot drift apart: when no identity is carried — the only case where
// Shared is consulted at all, since a stamped call short-circuits before it —
// sharedWith("") reduces to len(seen) > 1, which is exactly refuse's own
// predicate. A named method rather than a closure so the parity is testable;
// the standing lesson is that a gate nobody derives a test from
// is a gate that silently loses coverage.
func (s *connSession) stampChannelState(ctx context.Context) tools.StampChannelState {
	id := mcp.LogicalAgentFromCtx(ctx)
	// Shared means "the ceiling is ARMED for this call": two or more identities
	// are here, so an unstamped state-changing call is refused.
	return tools.StampChannelState{Shared: s.logicalAgents.armed(id), PerCallStamped: id != "", HookClient: s.isHookClient()}
}

// persistLogicalAgent writes an observed identity to the durable per-connection
// record that restoreRoutingState reads back after a restart. It runs on every
// identified call, so a write that fails is retried by the agent's next call.
//
// The identity is committed in memory whether or not the write lands. An
// identity only ever tightens routing (it arms the anonymous-write gate and
// gives the agent a shard of its own), so dropping it to match a missing row
// would loosen the live connection; the failure is logged instead.
func (s *connSession) persistLogicalAgent(id string) {
	if id == "" || s.sessionState == nil {
		return
	}
	v := s.view()
	if !v.session.PersistState || v.proxySessionID == "" {
		return
	}
	if err := s.sessionState.RecordLogicalAgent(v.proxySessionID, id); err != nil {
		s.log().Warn("daemon: recording the logical-agent identity failed", "agent", logicalAgentLabel(id), "err", err)
	}
}
