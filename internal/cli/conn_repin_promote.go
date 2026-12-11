package cli

// conn_repin_promote.go — the two parts of attachOrRepinTo that write the
// connection's pin row, split out to keep that function within the complexity cap.

import (
	"context"

	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/session"
	"github.com/plumbkit/plumb/internal/sessionstate"
)

// promoteSameRootLocked is attachOrRepinTo's same-root branch: nothing is
// re-acquired, but an explicit session_start still UPGRADES the pin's recorded
// origin. A non-nil error refuses the call with the view untouched. The caller
// is inside the mutation lane.
func (s *connSession) promoteSameRootLocked(ctx context.Context, v *sessionView, root string, origin sessionstate.PinSource, trigger pinTrigger) error {
	if origin != sessionstate.PinSourceSessionStart {
		return nil
	}
	// Persist the language actually acquired, not Detect's raw value — on this
	// branch they can differ. The row first: a live promotion it does not hold
	// is refused.
	if err := s.persistPin(ctx, v.proxySessionID, root, v.acquiredLanguage, v.session.PersistState, origin, trigger); err != nil && trigger == pinTriggerLive {
		return pinNotRecordedErr("connection", err)
	}
	// A live session_start naming the root verifies it (issue #318).
	v.pinUnverifiedReplay = unverifiedClaim(ctx)
	// The root did not move, so pinAt/pinPrev stand; only the provenance
	// origin/label is upgraded — making the pin sticky from here on. Rebuild the
	// policy so boundary errors quote the new label.
	v.pinVia = pinViaLabel(origin, trigger)
	v.pinOrigin = origin
	v.policy = s.buildPathPolicy(v)
	// Naming a pin nobody chose makes it the caller's; one a conversation chose
	// stays that conversation's.
	if v.pinChooser == "" {
		s.setPinChooserLocked(v, pinChooserFor(ctx, origin, trigger))
	}
	// A successful explicit session_start naming the CURRENT root is the natural
	// health probe: clear a "blocked" mark left by a refused steal attempt (or a
	// fumbled path), just as the root-changed branch does — the victim's own
	// re-pin must heal the session, not only a forced switch.
	session.Patch(s.sessionID(), func(info *session.Info) {
		info.Health = ""
		info.HealthMessage = ""
	})
	// A second caller declaring the same root now relies on it too, so the pin
	// is no longer one agent's own: a later forced move by its first owner would
	// otherwise count as displacing nobody.
	s.pinContest.share(mcp.LogicalAgentFromCtx(ctx))
	return nil
}

// recordLiveMoveLocked writes a live explicit move of the connection's pin
// before anything is torn down, and refuses the move if the write fails: the
// rows are what a restarted daemon routes from. A roots notification or a
// restore is not refused; its write, later in the move, logs a failure. The
// caller is inside the mutation lane.
func (s *connSession) recordLiveMoveLocked(ctx context.Context, v *sessionView, root, language string, origin sessionstate.PinSource, trigger pinTrigger) error {
	if trigger != pinTriggerLive || origin != sessionstate.PinSourceSessionStart {
		return nil
	}
	if err := s.persistPin(ctx, v.proxySessionID, root, language, v.session.PersistState, origin, trigger); err != nil {
		return pinNotRecordedErr("connection", err)
	}
	return nil
}
