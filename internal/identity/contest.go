package identity

import (
	"sync"
	"time"
)

const (
	// ContestWindow is how far back a displacement counts. Long enough to
	// span an agent's turn (the observed alternations were 2–9 minutes apart),
	// short enough that a connection legitimately reused across a day's worth of
	// separate conversations is never called contested.
	ContestWindow = 30 * time.Minute
	// contestMinDisplacements is the count inside the window that flips the
	// signal. Two, not one: a single forced re-pin is the ordinary "new
	// conversation deliberately switching this connection", which the refusal
	// message exists to permit. It takes a SECOND one to show the pin is being
	// passed around rather than moved.
	contestMinDisplacements = 2
	// displacementRing bounds the retained history. Only the window matters
	// for the verdict, so this exists to cap memory on a long-lived connection,
	// not to bound the count.
	displacementRing = 8
)

// displacement is one forced re-pin that took the connection away from a
// root another caller had deliberately pinned. by is the declared logical agent
// that forced it, or "" for an anonymous caller. own is true only when by is
// declared AND is the agent that set the pin it moved: the one case where no
// one else was displaced.
type displacement struct {
	from string
	to   string
	by   string
	own  bool
	at   time.Time
}

// PinContest is the connection's recent forced-displacement history.
// Guarded by mu: displacements are recorded on the mutation lane while
// pinContested is read from buildPathPolicy and from provenance accessors on
// other goroutines.
type PinContest struct {
	mu sync.Mutex
	// ring holds the most recent displacements, oldest first, capped at
	// displacementRing.
	ring []displacement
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

// Record appends a displacement and reports whether it is the one that made the
// connection contested (true exactly once per connection). It reads the owner
// of the pin being moved, so call it BEFORE Claim records the new one.
func (p *PinContest) Record(from, to, by string, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	own := by != "" && by == p.owner
	p.ring = append(p.ring, displacement{from: from, to: to, by: by, own: own, at: now})
	if len(p.ring) > displacementRing {
		p.ring = p.ring[len(p.ring)-displacementRing:]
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

// Claim records who set the connection's pin after it moves: the declared
// agent behind an explicit session_start, or "" for anything else.
func (p *PinContest) Claim(owner string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.owner = owner
}

// Share records an explicit session_start naming the pin's current root. The
// owner survives only if it is the same declared agent; anyone else, including
// an undeclared caller, makes the owner unknown, because the pin now has a
// second party relying on it.
func (p *PinContest) Share(by string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if by == "" || by != p.owner {
		p.owner = ""
	}
}

// Restore sets the latch from the connection's row after a restart,
// without the announcement record makes: it was made when the latch fired.
func (p *PinContest) Restore() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.contested = true
}

// Contested reports the latched signal.
func (p *PinContest) Contested() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.contested
}

// Summary renders the in-window displacement count and the distinct roots
// involved, for the operator-facing WARN and health message. Returns 0 when
// nothing is in the window.
func (p *PinContest) Summary(now time.Time) (count int, roots []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	seen := map[string]struct{}{}
	for _, d := range p.ring {
		if now.Sub(d.at) > ContestWindow {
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

// contestedRing is the verdict: at least contestMinDisplacements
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
func contestedRing(ring []displacement, now time.Time) bool {
	count := 0
	dests := map[string]struct{}{}
	actors := map[string]struct{}{}
	foreign := false
	for _, d := range ring {
		if now.Sub(d.at) > ContestWindow {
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
	return count >= contestMinDisplacements && len(dests) >= 2 && several
}
