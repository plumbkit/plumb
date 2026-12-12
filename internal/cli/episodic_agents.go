package cli

// episodic_agents.go — whose work an episodic summary describes.
//
// A connection records every call it serves under ONE session ID, and several
// agents can share it: other conversations on one serve, a conversation's own
// subagents. A summary built from the connection's calls described all of them
// and was filed under the connection's owner, so the owner's "Last session"
// listed a peer's files and the peer was told another session had done its work.
//
// So a summary is built from one agent's calls and filed under that agent's own
// identity: the mailbox ID mailboxIDFor gives it, which is what ownsEpisodic
// compares at session_start.

import (
	"time"

	"github.com/plumbkit/plumb/internal/stats"
)

// episodicAuthor is whom a summary is the work of: the mailbox ID that agent
// answers to and its own session name. The zero value is nobody, the author of
// work that could not be attributed to an agent; ownsEpisodic treats an empty
// producer as no caller's.
type episodicAuthor struct{ producer, name string }

// episodicBatch is the calls one author made, summarised together.
type episodicBatch struct {
	author episodicAuthor
	calls  []stats.Call
}

// connectionAuthor is the connection's own identity, its owner's: whom a call is
// attributed to when the connection had one agent and so recorded no agent id.
func (s *connSession) connectionAuthor() episodicAuthor {
	who := s.connectionIdentity()
	return episodicAuthor{producer: who.id, name: who.name}
}

// agentAuthor is the identity the logical agent answers to, resolved without
// giving it one. The owner's is the connection's; any other agent's is its
// roster row, if it has one. An agent that never needed a row (a subagent that
// only ran tools) has none, and registering one here would put a finished agent
// in the live roster, so its work is nobody's: a reader that is told another
// session did it is told no more than is known.
//
// It is the identity mailboxIDFor gives the agent once it has a row, so the
// agent that wrote a summary finds it again. The id is the one stored with the
// call, which is sanitised: one that was changed matches nothing here and is
// nobody's, never a peer's.
func (s *connSession) agentAuthor(agent string) episodicAuthor {
	if s.ownsConnectionID(agent) {
		return s.connectionAuthor()
	}
	sh := s.knownShard(agent)
	if sh == nil {
		return episodicAuthor{}
	}
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	return episodicAuthor{producer: sh.rosterID, name: sh.rosterName}
}

// episodicBatches splits a connection's calls by author, in the order each
// author first appears, so a summary describes one agent's work.
//
// A call that carries an agent id belongs to that agent. One that carries none
// is the connection's own if it was recorded before the connection turned
// shared (sharedSince, zero when it never did): agent ids are stored only while
// several agents share it, so until then the sole agent made every call, and
// plumb treated that agent as the connection's owner at the time too. After it a
// call without an id could not be attributed, and is nobody's rather than the
// owner's: folding it into a named agent's summary would give that agent work it
// cannot show it did. It keeps a summary of its own (empty producer, no name),
// which no caller is told is theirs, so it is not lost to peers.
//
// Authors that resolve to the same producer share a batch: the owner's calls
// from before the connection turned shared and after it are one agent's.
func (s *connSession) episodicBatches(calls []stats.Call, sharedSince time.Time) []episodicBatch {
	var (
		batches  []episodicBatch
		slot     = map[episodicAuthor]int{}
		resolved = map[string]episodicAuthor{}
	)
	authorOf := func(c stats.Call) episodicAuthor {
		switch {
		case c.LogicalAgent != "":
			who, ok := resolved[c.LogicalAgent]
			if !ok {
				who = s.agentAuthor(c.LogicalAgent)
				resolved[c.LogicalAgent] = who
			}
			return who
		case sharedSince.IsZero() || c.CalledAt.Before(sharedSince):
			return s.connectionAuthor()
		default:
			return episodicAuthor{}
		}
	}
	for _, c := range calls {
		who := authorOf(c)
		i, ok := slot[who]
		if !ok {
			i = len(batches)
			slot[who] = i
			batches = append(batches, episodicBatch{author: who})
		}
		batches[i].calls = append(batches[i].calls, c)
	}
	return batches
}

// episodicMemoryName names the generated memory one author's summary is written
// to. The connection's own author keeps the name a single-agent summary has
// always had. Any other is suffixed with its full producer ID, which is unique to
// it (the session ID's short form is a timestamp's high bits, which two IDs
// minted together share), or marked unattributed, so agents idling in the same
// second never write one file.
func episodicMemoryName(at time.Time, connectionID, producer string) string {
	name := "episodic-" + at.Format("20060102-150405") + "-" + shortSessionID(connectionID)
	switch producer {
	case connectionID:
		return name
	case "":
		return name + "-unattributed"
	}
	return name + "-" + producer
}
