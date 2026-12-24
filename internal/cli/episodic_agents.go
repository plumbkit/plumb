package cli

// episodic_agents.go — whose work an episodic summary describes.
//
// A connection records every call it serves under ONE session ID, and several
// agents can share it: other conversations on one serve, a conversation's own
// subagents. A summary built from the connection's calls described all of them
// and was filed under the connection's owner, so the owner's "Last session"
// listed a peer's files and the peer was told another session had done its work.
//
// So a summary is built from one conversation's calls and filed under that
// conversation's own identity: the mailbox ID mailboxIDFor gives it, which is what
// ownsEpisodic compares at session_start. Who that is comes from what survives the
// connection (the linkage in the session file, the roster identity recorded for the
// proxy session) as well as from its live state, because the summary is made when
// the connection goes idle, and that is often after a daemon restart has dropped
// the shards or the eviction that follows it has retired the rows.

import (
	"errors"
	"fmt"
	"time"

	"github.com/plumbkit/plumb/internal/identity"
	"github.com/plumbkit/plumb/internal/stats"
)

// unattributedProducerPrefix starts the producer of work no conversation can be
// named for. A producer is an ID an agent answers to, which is never this, so no
// caller is told such a summary is its own; what follows it is the connection that
// recorded the work, so a connection asks after its own unattributed work and not
// another's.
const unattributedProducerPrefix = "unattributed:"

// episodicAuthor is whom a summary is the work of: the mailbox ID that agent
// answers to and its own session name. A summary of work nobody can be named for
// has a producer no agent answers to (nobodyAuthor) and no name.
type episodicAuthor struct{ producer, name string }

// episodicBatch is the calls one author made, summarised together. calls is
// never empty and is oldest first.
type episodicBatch struct {
	author episodicAuthor
	calls  []stats.Call
}

// newest is when the author last made a call in the batch.
func (b episodicBatch) newest() time.Time { return b.calls[len(b.calls)-1].CalledAt }

// connectionAuthor is the connection's own identity, its owner's: whom a call is
// attributed to when the connection had one agent and so recorded no agent id.
func (s *connSession) connectionAuthor() episodicAuthor {
	who := s.connectionIdentity()
	return episodicAuthor{producer: who.id, name: who.name}
}

// nobodyAuthor is whom work no conversation can be named for is the work of. It has
// no name, and a producer that is this connection's alone and that no caller
// answers to (ownsEpisodic), so peers still see that someone did the work, and this
// connection can tell whether it has summarised it since.
func (s *connSession) nobodyAuthor() episodicAuthor {
	return episodicAuthor{producer: unattributedProducerPrefix + s.sessionID()}
}

// agentAuthor is the identity the conversation answers to, resolved without
// giving it one: the conversation the connection is linked to answers to the
// connection's, and any other to its roster row, which is
//
//   - the row it holds now, or
//   - failing that, the one recorded for it under this connection's proxy session:
//     a row that teardown retired (eviction) or that a restart has not yet
//     brought back is the identity the agent takes up again (claimRosterIdentity),
//     so a summary filed under it is still the agent's own.
//
// A conversation with neither never needed an identity (it never called a tool
// that uses one), and registering a row here would put a finished agent in the
// live roster, so its work is nobody's: a reader told another session did it is
// told no more than is known. It is the identity mailboxIDFor gives the agent, so
// the agent that was summarised finds its summary again.
//
// agent is a conversation id, not a subagent's: callers fold a subagent into its
// conversation first (identity.Linkage). The id is the one stored with the call, which
// is sanitised, so one that was changed matches nothing here and is nobody's, never
// a peer's. The error is a record that could not be read: that is not evidence the
// agent has none, so it is not answered as if it were.
func (s *connSession) agentAuthor(agent string) (episodicAuthor, error) {
	if s.ownsConnectionID(agent) {
		return s.connectionAuthor(), nil
	}
	if sh := s.knownShard(agent); sh != nil {
		sh.mu.RLock()
		id, name := sh.rosterID, sh.rosterName
		sh.mu.RUnlock()
		if id != "" {
			return episodicAuthor{producer: id, name: name}, nil
		}
	}
	rec, found, err := s.recordedRosterIdentity(agent)
	if err != nil {
		return episodicAuthor{}, fmt.Errorf("reading the roster identity recorded for agent %q: %w", agent, err)
	}
	if !found {
		return s.nobodyAuthor(), nil
	}
	return episodicAuthor{producer: rec.SessionID, name: rec.Name}, nil
}

// episodicBatches splits a connection's calls by author, in the order each
// author first appears, so a summary describes one conversation's work.
//
// A call that carries an agent id belongs to that agent's conversation: a
// hook-stamped subagent is stamped `<conversation>/<agent>`, and what it did is
// part of what its conversation did, so it is summarised with the conversation
// (identity.Linkage), whether or not the subagent ever held an identity of its own.
//
// One that carries none was recorded before or after the connection turned shared
// (sharedSince, zero when it never did): agent ids are stored only while several
// agents share it. Before, no call has one, whoever made it, and plumb answered
// whichever agent had called as the connection's owner (callerFor; a subagent of
// the linked conversation is its conversation's, so the owner's, too), so those
// calls are the connection's own. That is the owner's by plumb's own rule, and the
// owner's in fact when the conversation the connection is linked to was the one
// calling, which it is unless another conversation used the connection first. After
// the connection turned shared a call without an id could not be attributed, and
// is nobody's rather than the owner's: folding it into a named agent's summary
// would give that agent work it cannot show it did. It keeps a summary of its own
// (nobodyAuthor), which no caller is told is theirs, so it is not lost to peers.
//
// Authors that resolve to the same producer share a batch: the owner's calls from
// before the connection turned shared and after it are one agent's, and so are a
// conversation's and its subagents'.
//
// The batches are the work whose author could be resolved. The error, when there is
// one, names the conversations that could not be: their identity is on a record
// that could not be read, which is not evidence they have none, and a batch filed
// under the wrong author, or as nobody's, is the misattribution this exists to end.
// Their calls are left out, not guessed at, and are still there for the next pass;
// the owner's, and every other conversation's that did resolve, are not held back.
func (s *connSession) episodicBatches(calls []stats.Call, sharedSince time.Time) ([]episodicBatch, error) {
	var (
		batches  []episodicBatch
		slot     = map[string]int{} // producer to its place in batches
		resolver = authorResolver{s: s, known: map[string]resolvedAuthor{}}
	)
	for _, c := range calls {
		who, err := resolver.callAuthor(c, sharedSince)
		if err != nil {
			continue // reported once, below, with the rest of its conversation's calls
		}
		i, ok := slot[who.producer]
		if !ok {
			i = len(batches)
			slot[who.producer] = i
			batches = append(batches, episodicBatch{author: who})
		}
		batches[i].calls = append(batches[i].calls, c)
	}
	return batches, errors.Join(resolver.errs...)
}

// authorResolver resolves each conversation's author at most once in a pass, and
// remembers the ones it could not.
type authorResolver struct {
	s     *connSession
	known map[string]resolvedAuthor
	errs  []error // one per conversation that could not be resolved, in the order they were met
}

// resolvedAuthor is what one conversation's lookup answered.
type resolvedAuthor struct {
	who episodicAuthor
	err error
}

// callAuthor is whom one call is the work of.
func (r *authorResolver) callAuthor(c stats.Call, sharedSince time.Time) (episodicAuthor, error) {
	switch {
	case c.LogicalAgent != "":
		return r.author(identity.Linkage(c.LogicalAgent))
	case sharedSince.IsZero() || c.CalledAt.Before(sharedSince):
		return r.s.connectionAuthor(), nil
	default:
		return r.s.nobodyAuthor(), nil
	}
}

// author is conversation's author, looked up the first time it is asked for.
func (r *authorResolver) author(conversation string) (episodicAuthor, error) {
	if k, ok := r.known[conversation]; ok {
		return k.who, k.err
	}
	who, err := r.s.agentAuthor(conversation)
	r.known[conversation] = resolvedAuthor{who: who, err: err}
	if err != nil {
		r.errs = append(r.errs, err)
	}
	return who, err
}

// episodicMemoryName names the generated memory one author's summary is written
// to. The connection's own author keeps the name a single-agent summary has
// always had. Any other is suffixed with its full producer ID, which is unique to
// it (the session ID's short form is a timestamp's high bits, which two IDs
// minted together share), and the work nobody can be named for is marked
// unattributed and suffixed with the full ID of the connection that recorded it, so
// agents, and connections, idling in the same second never write one file.
func episodicMemoryName(at time.Time, connectionID, producer string) string {
	name := "episodic-" + at.Format("20060102-150405") + "-" + shortSessionID(connectionID)
	switch producer {
	case connectionID:
		return name
	case unattributedProducerPrefix + connectionID:
		return name + "-unattributed-" + connectionID
	}
	return name + "-" + producer
}
