package identity

import (
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/plumbkit/plumb/internal/sessionstate"
	"github.com/plumbkit/plumb/internal/stats"
)

// Set tracks the distinct logical-agent IDs observed on one
// connection. Guarded by mu because a multiplexing client issues tool calls
// concurrently; observing a new ID must be safe to interleave with any other
// read of the set.
type Set struct {
	mu sync.Mutex
	// seen is the set of distinct IDs declared so far (attach-time session_id
	// and per-call _meta alike). It only grows: an ID a client has declared stays
	// declared for the connection's life, so a later re-check cannot un-see it
	// and flip the shared flag back off.
	seen map[string]struct{}
	// first is the first identity seen; from and sharedAt are when it and the second one
	// were. Between the two, history rows carry no id and are all by first (BlankRow).
	first          string
	from, sharedAt time.Time
	// declared is the set of LINKAGES (Linkage) that declared themselves
	// through session_start on this connection — its session_id argument, or
	// the per-call identity a successful session_start ran under. It is the
	// evidence Refusal asks for before it lets a per-call identity route a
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

// Record commits an identity and reports the connection's shared STATE and,
// separately, whether THIS record produced it — the transition from fewer than
// two committed identities to two.
//
// Two returns, because the two consumers ask different questions. The
// announcement is an EVENT: the operator needs telling once, not on every
// declaration. The health note is a STATE that stays true for the connection's
// life, and an ordinary re-pin clears the session's health, so a note that could
// only be written on the transition would be gone for good after the first one,
// while the connection is still shared and still refuses anonymous
// state-changing calls.
func (l *Set) Record(id string) (shared, transition bool) {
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

// seenLocked commits id to seen. Caller holds l.mu.
func (l *Set) seenLocked(id string) {
	if l.seen == nil {
		l.seen = make(map[string]struct{})
	}
	l.seen[id] = struct{}{}
	if l.from.IsZero() {
		l.first, l.from = id, time.Now().Truncate(time.Millisecond) // as history stores times
	}
	if l.sharedAt.IsZero() && len(l.seen) > 1 {
		l.sharedAt = time.Now()
	}
}

// Declare commits id's linkage as declared through session_start. A blank id
// declares nothing.
func (l *Set) Declare(id string) {
	linkage := Linkage(strings.TrimSpace(id))
	if linkage == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.declareLocked(linkage)
}

// declareLocked commits linkage as declared. Caller holds l.mu.
func (l *Set) declareLocked(linkage string) {
	if linkage == "" {
		return
	}
	if l.declared == nil {
		l.declared = make(map[string]struct{})
	}
	l.declared[linkage] = struct{}{}
}

// Restore caches the identity facts of st: every agent the rows record is
// seen, every declared linkage is declared,
// and every agent that chose its own root is remembered as having chosen.
//
// It only ADDS, preserving the documented monotonicity of seen and declared:
// this connection may already have observed more than the rows say (an identity
// committed while the write was failing), and a narrower view must never shrink
// what is holding. Blank ids are dropped, so the connection-level agent cannot
// pose as a second identity and make a single-agent connection read as shared.
func (l *Set) Restore(st sessionstate.RoutingState) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, a := range st.Agents {
		if strings.TrimSpace(id) == "" {
			continue
		}
		// Every agent the rows know of is an identity this connection saw, the
		// committed flag or not: an older binary writing to this database records
		// an identity without it, and under-counting would route one agent onto
		// another's pin where over-counting only isolates.
		l.seenLocked(id)
		if a.ChoseRoot {
			l.noteChoseRootLocked(id)
		}
	}
	for _, linkage := range st.Declared {
		l.declareLocked(linkage)
	}
}

// NoteChoseRoot caches that agent id chose a root of its own.
func (l *Set) NoteChoseRoot(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.noteChoseRootLocked(id)
}

// noteChoseRootLocked is NoteChoseRoot for a caller holding l.mu.
func (l *Set) noteChoseRootLocked(id string) {
	if id == "" {
		return
	}
	if l.choseRoot == nil {
		l.choseRoot = make(map[string]struct{})
	}
	l.choseRoot[id] = struct{}{}
}

// ChoseRoot reports whether agent id chose a root of its own.
func (l *Set) ChoseRoot(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.choseRoot[id]
	return ok
}

// Has reports whether id was committed on this connection, by any channel.
func (l *Set) Has(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.seen[id]
	return ok
}

// Count reports how many distinct identities this connection has committed.
func (l *Set) Count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.seen)
}

// IDs is every identity committed on the connection.
func (l *Set) IDs() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	ids := make([]string, 0, len(l.seen))
	for id := range l.seen {
		ids = append(ids, id)
	}
	return ids
}

// SoleConversationIs reports whether the only conversation this connection has
// seen is linkage. A subagent's stamp, `<conversation>/<agent>`, counts for its
// conversation, so a second conversation that has so far been heard only through a
// subagent is still a second conversation. The linked conversation must itself have
// been seen: a connection that has seen no one (a restart with nothing seeded)
// cannot show that the conversation it is linked to is the one /clear replaced.
func (l *Set) SoleConversationIs(linkage string) bool {
	if linkage == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.seen) > 0 && l.oneConversationLocked(linkage)
}

// OneConversation reports whether every identity seen answers to linkage.
func (l *Set) OneConversation(linkage string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.oneConversationLocked(linkage)
}

// SoleConversation is the conversation every identity seen answers to, when
// there is at least one identity and they all answer to the same one.
func (l *Set) SoleConversation() (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	linkage := ""
	for id := range l.seen {
		if Linkage(id) != linkage && linkage != "" {
			return "", false
		}
		linkage = Linkage(id)
	}
	return linkage, linkage != ""
}

// oneConversationLocked reports whether every identity observed on the
// connection answers to linkage. Caller holds l.mu.
func (l *Set) oneConversationLocked(linkage string) bool {
	for id := range l.seen {
		if Linkage(id) != linkage {
			return false
		}
	}
	return true
}

// BlankRow says whose a history row without an agent id is, written on this connection
// at t: the caller's, another agent's, or unclear. ids are the caller's own, and owner
// says that the connection is the caller's. firstID is when the first row with an id was
// recorded, the zero time for never.
//
// Being the connection's owner is not enough: a subagent can be the first to write on it.
func (l *Set) BlankRow(t, firstID time.Time, ids []string, owner bool) (mine, unclear bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	isFirst := slices.Contains(ids, stats.SanitiseAgentID(l.first))
	switch {
	case !l.from.IsZero() && !t.Before(l.from) && (l.sharedAt.IsZero() || t.Before(l.sharedAt)):
		return isFirst, false
	case l.sharedAt.IsZero() && firstID.IsZero() && owner && (isFirst || l.first == ""):
		return true, false // nobody else was ever here
	}
	return false, true
}

// SetMultiplexed puts the connection under the shared-connection rules for good.
func (l *Set) SetMultiplexed() { l.multiplexed.Store(true) }

// Multiplexed reports whether SetMultiplexed was called.
func (l *Set) Multiplexed() bool { return l.multiplexed.Load() }
