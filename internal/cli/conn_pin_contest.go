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
// strand real work. Modelled on identity.Set — a small mutex-guarded
// struct on connSession, not a sessionView field, because this is append-only
// history rather than part of the copy-on-write view.

import (
	"fmt"
	"time"

	"github.com/plumbkit/plumb/internal/identity"
	"github.com/plumbkit/plumb/internal/session"
	"github.com/plumbkit/plumb/internal/sessionstate"
	"github.com/plumbkit/plumb/internal/tools"
)

// pinContested reports whether this connection's pin is contested. Safe to call
// from inside the mutation lane: it takes only the contest mutex.
func (s *connSession) pinContested() bool { return s.pinContest.Contested() }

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
	just := s.pinContest.Record(prev, root, by, time.Now())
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
	s.pinContest.Claim(by)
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
	count, roots := s.pinContest.Summary(time.Now())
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
		count, boundedForLog(roots, 4), identity.ContestWindow)
	session.Patch(s.sessionID(), func(info *session.Info) {
		if info.Health != "" && info.Health != "contested_pin" {
			return
		}
		info.Health = "contested_pin"
		info.HealthMessage = msg
	})
}
