package identity

// SharedWith reports whether the connection is shared once the caller of THIS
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
func (l *Set) SharedWith(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sharedWithLocked(id)
}

// sharedWithLocked is SharedWith for a caller already holding l.mu.
func (l *Set) sharedWithLocked(id string) bool {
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

// RefusalKind is why the ceiling refuses a call, or RefusalNone.
type RefusalKind int

const (
	// RefusalNone: the call is admitted.
	RefusalNone RefusalKind = iota
	// RefusalAnonymous: a shared connection and no per-call identity.
	RefusalAnonymous
	// RefusalUndeclared: a per-call identity whose linkage never declared
	// itself through session_start on this connection (issue #513).
	RefusalUndeclared
)

// Refusal decides the fail-closed ceiling for a call declaring callID.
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
func (l *Set) Refusal(callID string) RefusalKind {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.sharedWithLocked(callID) {
		return RefusalNone
	}
	// No exemption for a connection where no caller has stamped yet. That
	// exemption let every anonymous write through on Claude
	// desktop's connector, whose stamp was being dropped in transit, and a
	// worktree edit landed in another agent's checkout (2026-09-30). An
	// unattributable write is refused; the refusal names the remedy.
	if callID == "" {
		return RefusalAnonymous
	}
	linkage := Linkage(callID)
	if _, ok := l.declared[linkage]; ok {
		return RefusalNone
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
		return RefusalNone
	}
	return RefusalUndeclared
}
