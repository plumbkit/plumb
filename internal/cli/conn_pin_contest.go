package cli

// conn_pin_contest.go — the connection's history of FORCED pin displacements,
// and the "this connection is contested" signal derived from it.
//
// The sticky-pin guard (issue #182) refuses a peer's re-pin and names force:
// true as the remedy. For one agent switching its own project that is right.
// For several agents multiplexing one `plumb serve` it is the engine of a
// fight: each refusal teaches the caller to take the pin, and the agent it was
// taken from is told only that the connection is pinned somewhere it never
// named. In the incident this file was written for, two agents alternated a
// forced re-pin fourteen times in thirty-five minutes, and the displaced one
// concluded its workspace had drifted during a daemon restart.
//
// plumb cannot tell those agents apart — neither declared a session_id, so
// per-agent shards never engaged (see conn_logical_agent.go). But it
// can see the SHAPE: a pin force-taken between different roots, repeatedly, in
// a short window. That is not a project switch, and it is enough to stop
// recommending the move that produces it.
//
// This changes what plumb RECOMMENDS, never what it allows. A forced re-pin on
// a contested connection still succeeds: the daemon cannot know which of two
// undeclared agents is entitled to the workspace, and guessing wrong would
// strand real work. Modelled on logicalAgentState — a small mutex-guarded
// struct on connSession, not a sessionView field, because this is append-only
// history rather than part of the copy-on-write view.

import (
	"fmt"
	"sync"
	"time"

	"github.com/plumbkit/plumb/internal/session"
	"github.com/plumbkit/plumb/internal/sessionstate"
	"github.com/plumbkit/plumb/internal/tools"
)

const (
	// pinContestWindow is how far back a displacement counts. Long enough to
	// span an agent's turn (the observed alternations were 2–9 minutes apart),
	// short enough that a connection legitimately reused across a day's worth of
	// separate conversations is never called contested.
	pinContestWindow = 30 * time.Minute
	// pinContestMinDisplacements is the count inside the window that flips the
	// signal. Two, not one: a single forced re-pin is the ordinary "new
	// conversation deliberately switching this connection", which the refusal
	// message exists to permit. It takes a SECOND one to show the pin is being
	// passed around rather than moved.
	pinContestMinDisplacements = 2
	// pinDisplacementRing bounds the retained history. Only the window matters
	// for the verdict, so this exists to cap memory on a long-lived connection,
	// not to bound the count.
	pinDisplacementRing = 8
)

// pinDisplacement is one forced re-pin that took the connection away from a
// root another caller had deliberately pinned. by is the declared logical agent
// that forced it, or "" for an anonymous caller. own is true only when by is
// declared AND is the agent that set the pin it moved: the one case where no
// one else was displaced.
type pinDisplacement struct {
	from string
	to   string
	by   string
	own  bool
	at   time.Time
}

// pinContestState is the connection's recent forced-displacement history.
// Guarded by mu: displacements are recorded on the mutation lane while
// pinContested is read from buildPathPolicy and from provenance accessors on
// other goroutines.
type pinContestState struct {
	mu sync.Mutex
	// ring holds the most recent displacements, oldest first, capped at
	// pinDisplacementRing.
	ring []pinDisplacement
	// contested latches once the signal has fired, so the WARN and the health
	// mark happen once per connection rather than on every subsequent
	// displacement. It deliberately does NOT decay out of the window: a
	// connection that has been fought over is one whose agents are not declaring
	// identities, and that does not stop being true because they paused.
	contested bool
	// owner is the declared logical agent whose explicit session_start set the
	// connection's current pin, or "" when that is unknown: an anonymous caller,
	// a roots notification, or a restore that carried no identity. Unknown is
	// never treated as the forcing agent's own pin, because an undeclared peer
	// may be the one relying on it.
	owner string
}

// record appends a displacement and reports whether it is the one that made the
// connection contested (true exactly once per connection). It reads the owner
// of the pin being moved, so call it BEFORE claim records the new one.
func (p *pinContestState) record(from, to, by string, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	own := by != "" && by == p.owner
	p.ring = append(p.ring, pinDisplacement{from: from, to: to, by: by, own: own, at: now})
	if len(p.ring) > pinDisplacementRing {
		p.ring = p.ring[len(p.ring)-pinDisplacementRing:]
	}
	if p.contested {
		return false
	}
	if !contestedRing(p.ring, now) {
		return false
	}
	p.contested = true
	return true
}

// claim records who set the connection's pin after it moves: the declared
// agent behind an explicit session_start, or "" for anything else.
func (p *pinContestState) claim(owner string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.owner = owner
}

// share records an explicit session_start naming the pin's current root. The
// owner survives only if it is the same declared agent; anyone else, including
// an undeclared caller, makes the owner unknown, because the pin now has a
// second party relying on it.
func (p *pinContestState) share(by string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if by == "" || by != p.owner {
		p.owner = ""
	}
}

// restoreContested sets the latch from the connection's row after a restart,
// without the announcement record makes: it was made when the latch fired.
func (p *pinContestState) restoreContested() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.contested = true
}

// contested reports the latched signal.
func (p *pinContestState) isContested() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.contested
}

// summary renders the in-window displacement count and the distinct roots
// involved, for the operator-facing WARN and health message. Returns 0 when
// nothing is in the window.
func (p *pinContestState) summary(now time.Time) (count int, roots []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	seen := map[string]struct{}{}
	for _, d := range p.ring {
		if now.Sub(d.at) > pinContestWindow {
			continue
		}
		count++
		for _, r := range []string{d.from, d.to} {
			if _, ok := seen[r]; r != "" && !ok {
				seen[r] = struct{}{}
				roots = append(roots, r)
			}
		}
	}
	return count, roots
}

// contestedRing is the verdict: at least pinContestMinDisplacements
// displacements inside the window, naming at least two DISTINCT destination
// roots, forced by more than one agent.
//
// "More than one agent" means two distinct declared identities forced moves, or
// at least one move took a pin its forcer did not set (an anonymous forcer, or
// a pin set by someone else or by an unknown party). One declared agent moving
// between its own worktrees forces the pin from root to root, but displaces
// nobody. Before this term it was latched as contested, which then refused its
// relative paths and run_task for the life of the connection and told it that
// "several agents" were sharing it.
//
// Counting forcers alone is not enough. A declared agent that takes an
// undeclared peer's pin and then moves again would look like one agent on its
// own worktrees, and the peer's next relative write would land silently in the
// declared agent's checkout. The first move took a pin the forcer did not own,
// so it is not own, and the verdict stays contested.
//
// The distinct-destination term is what separates a fight from a retry. An
// agent that forces its way to the same project twice — because its first
// attempt raced a peer's roots notification, or because it re-oriented after a
// restart — has moved the pin once as far as anyone is concerned. Counting that
// as contested would suppress the force advice for a connection nobody is
// contending, which is the false positive that matters: the advice is correct
// there, and withholding it strands a single agent that cannot switch projects.
func contestedRing(ring []pinDisplacement, now time.Time) bool {
	count := 0
	dests := map[string]struct{}{}
	actors := map[string]struct{}{}
	foreign := false
	for _, d := range ring {
		if now.Sub(d.at) > pinContestWindow {
			continue
		}
		count++
		if d.to != "" {
			dests[d.to] = struct{}{}
		}
		actors[d.by] = struct{}{}
		foreign = foreign || !d.own
	}
	several := foreign || len(actors) >= 2
	return count >= pinContestMinDisplacements && len(dests) >= 2 && several
}

// pinContested reports whether this connection's pin is contested. Safe to call
// from inside the mutation lane: it takes only the contest mutex.
func (s *connSession) pinContested() bool { return s.pinContest.isContested() }

// recordForcedDisplacement records a forced re-pin that moved the connection off
// a root someone had deliberately pinned. It reports whether THIS displacement
// is the one that made the connection contested, so the caller can announce it.
//
// Recording and announcing are separate on purpose, and the split is
// load-bearing rather than stylistic. Recording must happen EARLY in
// attachOrRepinTo's mutate closure — before buildPathPolicy — so the re-pin's
// own policy already carries the contested verdict and the displaced agent's
// very next boundary error is the corrected one. Announcing must happen LATE,
// after the same closure's session.Patch resets Health to "" on a successful
// re-pin: marked any earlier, the contested condition would be wiped by the
// very re-pin that created it.
//
// It also owns the question of WHETHER this re-pin is a displacement at all,
// rather than leaving that condition at the call site: a forced move only
// displaces someone when there was a root to displace and it was pinned
// deliberately. A forced FIRST attach, or a force over a roots-origin pin, took
// nothing from anybody.
func (s *connSession) recordForcedDisplacement(v *sessionView, prev, root, by string, force bool) (justContested bool) {
	if !force || prev == "" || root == "" || prev == root {
		return false
	}
	if v.pinOrigin != sessionstate.PinSourceSessionStart {
		return false
	}
	just := s.pinContest.record(prev, root, by, time.Now())
	if just {
		s.persistContested(v)
	}
	return just
}

// claimConnectionPin records who set the connection's pin after it moved to a
// different root, for the next displacement's own-pin test. Only an explicit
// session_start by a declared agent that moved the pin establishes an owner; a
// roots notification, an anonymous call, or a restore that carried no identity
// leaves it unknown, the safe direction. A call that keeps the root (a same-root
// declaration or a language change) only shares it, never claims it.
func (s *connSession) claimConnectionPin(origin sessionstate.PinSource, by string) {
	if origin != sessionstate.PinSourceSessionStart {
		by = ""
	}
	s.pinContest.claim(by)
}

// announceContestedPin emits the one-per-connection operator signal for a
// connection that has just become contested: a daemon-log WARN naming what was
// observed, and a health mark for the TUI and dashboard. A no-op unless this
// re-pin is the one that flipped the signal, so the caller needs no condition of
// its own. Call at the END of the re-pin, after Health has been reset — see
// recordForcedDisplacement.
func (s *connSession) announceContestedPin(justContested bool) {
	if !justContested {
		return
	}
	count, roots := s.pinContest.summary(time.Now())
	s.log().Warn("daemon: connection pin is contested — it has been force-re-pinned between projects repeatedly; the agents sharing this connection are not declaring session_id, so per-agent state cannot be separated (issue #182)",
		"displacements", count, "roots", boundedForLog(roots, 4), "remedy", repinContestedRemedy)
	s.markContestedPin(count, roots)
}

// markContestedPin records the contested condition on the session record for the
// operator (TUI, dashboard), without clobbering a more specific mark.
//
// "blocked" (markBoundaryViolation) and "shared_connection_detected"
// (markSharedConnectionDetected) both describe something the operator must act
// on more urgently than this: the first says calls are being refused, the second
// says agents ARE declaring identities and plumb is already isolating them. This
// is the weaker, inferred signal — nobody declared anything and plumb is
// guessing from behaviour — so it defers to either rather than overwriting it.
func (s *connSession) markContestedPin(count int, roots []string) {
	if s.sessionID() == "" {
		return
	}
	msg := fmt.Sprintf(
		"this connection's workspace pin has been force-taken %d times between %v in the last %s: "+
			"several agents are multiplexing one plumb serve without declaring an identity, so plumb "+
			"cannot keep their pins apart. To fix it, "+tools.PerCallIdentityRemedyShort,
		count, boundedForLog(roots, 4), pinContestWindow)
	session.Patch(s.sessionID(), func(info *session.Info) {
		if info.Health != "" && info.Health != "contested_pin" {
			return
		}
		info.Health = "contested_pin"
		info.HealthMessage = msg
	})
}
