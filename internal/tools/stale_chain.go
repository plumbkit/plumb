package tools

// stale_chain.go — the pure half of stale-read attribution: given the recorded
// writes to one path and the two versions a refusal compares, say who changed
// the file. It touches no database, clock or file, so every verdict is a
// function of its inputs and the tests drive it with hand-built chains.
//
// A version is what its bytes hash to (the same sha-256 read_file reports and
// history.db stores as before_sha and after_sha), so "who wrote between my read
// and now" is a walk of linked rows, not a guess from timestamps. The walk
// starts at the CURRENT content and goes backwards, because the question is how
// the file came to be what it is:
//
//   - each row must produce the version the walk currently wants (its after_sha);
//   - the walk reaches the caller's read when a row's before_sha is that version;
//   - it breaks when no row produces the wanted version (a change nothing
//     recorded), or when a row's own before side does not continue the row
//     before it (the reader's gap flag).
//
// A reached chain is complete: every write between the read and now is in it,
// and each is the caller's or a peer's. A broken chain proves a change outside
// plumb's write tools only when the history is complete, which is the caller's
// to vouch for (the ok it passes); an incomplete history never reaches here as
// "outside plumb".

// Writer is one recorded plumb write to a path, as stale-read attribution needs
// it. The daemon fills it from history.db rows; the hashes are lowercase hex,
// "" for a side that did not exist.
type Writer struct {
	Seq       int64  // history sequence number, for `plumb history show`
	AtUnix    int64  // when the write was recorded, Unix milliseconds
	Name      string // the writing session's display name, "" when it had none
	SessionID string // the writing connection's session id
	Tool      string
	BeforeSHA string
	AfterSHA  string
	// Self reports a write by the SAME logical agent as the caller. The daemon
	// decides it from the identity it stamped on the row, so no peer is ever named
	// from the caller's own write.
	Self bool
	// SameConnection reports a write that is not the caller's but was made on the
	// caller's own connection: another agent sharing it, such as a sub-agent. Its
	// session name is the caller's own, so a message that named it bare would read as
	// the caller blaming itself.
	SameConnection bool
	// GapBefore reports that this row's before side does not continue the row
	// before it for the same path: something changed the file in between that no
	// row accounts for. GapDropped narrows it to a row the writer had to drop, an
	// incomplete history rather than an outside writer.
	GapBefore  bool
	GapDropped bool
	// Replaces marks a rename or copy that put this content over the path: its
	// before side is the SOURCE's content, so it says nothing about what the path
	// held, and the chain ends at it (the write replaced the file wholesale).
	Replaces bool
}

// staleCause is why a version the caller held is no longer current.
type staleCause int

const (
	causeUnknown staleCause = iota
	// causePeer: the chain from the caller's read to now holds another agent's write.
	causePeer
	// causeSelf: the caller's own writes (or its own later read) outran the version
	// it is holding.
	causeSelf
	// causeOutside: no recorded write accounts for the change.
	causeOutside
	// causeTouched: the content is the caller's read, byte for byte; only the
	// timestamp moved.
	causeTouched
)

// staleVerdict is a classified refusal. peerWrites and ownWrites count the
// recorded writes in the walked chain; newest is the one the message names (the
// newest peer write for causePeer, the newest own write for causeSelf).
type staleVerdict struct {
	cause      staleCause
	reason     string // for causeUnknown: what was missing, e.g. "history off"
	newest     Writer
	hasNewest  bool
	peerWrites int
	ownWrites  int
}

// unknownVerdict is the answer when the history cannot decide. It is never
// "outside plumb": the absence of a record is not evidence of an outside writer.
func unknownVerdict(reason string) staleVerdict {
	return staleVerdict{cause: causeUnknown, reason: reason}
}

// classifyChain decides who changed a file from rows, the recorded writes to it
// newest first, given the caller's start version and the current one (both hex).
//
// ok vouches that rows is the complete record for the file: history readable,
// nothing still queued, nothing dropped. Without it the answer is unknown.
// start "" means the caller's read version is not known, which also decides
// nothing; the callers resolve it from the token or the read tracker first.
func classifyChain(rows []Writer, ok bool, start, cur string) staleVerdict {
	switch {
	case cur == "":
		return unknownVerdict("current content unreadable")
	case start == "":
		return unknownVerdict("your read version is not recorded")
	case !ok:
		return unknownVerdict("history unavailable")
	}
	chain, reached, dropped := walkChain(rows, start, cur)
	switch {
	case reached:
		return verdictFromChain(chain)
	case dropped:
		return unknownVerdict("history dropped a write")
	}
	return staleVerdict{cause: causeOutside}
}

// walkChain follows rows from cur backwards. It returns the rows it consumed,
// whether it reached start (a row whose before side is start), and whether the
// break it stopped at was a write the history itself dropped.
func walkChain(rows []Writer, start, cur string) (chain []Writer, reached, dropped bool) {
	want := cur
	for _, r := range rows {
		if r.AfterSHA != want {
			return chain, false, false
		}
		chain = append(chain, r)
		if r.BeforeSHA == start || r.Replaces {
			return chain, true, false
		}
		if r.GapBefore {
			return chain, false, r.GapDropped
		}
		want = r.BeforeSHA
	}
	return chain, false, false
}

// verdictFromChain classifies a chain that reached the caller's read. Any peer
// write makes it a peer verdict: the caller's own writes in the same span do not
// hide the peer's.
func verdictFromChain(chain []Writer) staleVerdict {
	v := staleVerdict{}
	var newestOwn Writer
	haveOwn := false
	for _, w := range chain { // newest first
		if w.Self {
			v.ownWrites++
			if !haveOwn {
				newestOwn, haveOwn = w, true
			}
			continue
		}
		v.peerWrites++
		if !v.hasNewest {
			v.newest, v.hasNewest = w, true
		}
	}
	switch {
	case v.peerWrites > 0:
		v.cause = causePeer
	case haveOwn:
		v.cause, v.newest, v.hasNewest = causeSelf, newestOwn, true
	default:
		return unknownVerdict("history unavailable")
	}
	return v
}
