package cli

import "fmt"

// The lane guard's place in `plumb hooks install`: an opt-in group, like the
// context hints, written only with --lane and kept fresh while present.
//
// It shares PreToolUse with the identity stamp but is a separate group with its
// own matcher and its own verb. Two things depend on that. The identity
// predicate (claudeHookOwned) never claims the lane handler, because
// upsertHook deletes a second plumb handler on one event as a duplicate; and an
// uninstall can take one away without the other (`--only lane`).

const (
	laneHookEvent = "PreToolUse"
	laneHookVerb  = "hooks run-lane"
	// laneHookMatcher lists the native tools the classifier
	// (hooks_lane_classify.go) has a plumb equivalent for. A tool missing here
	// is never steered; one listed but not classified is allowed at once.
	laneHookMatcher = "Bash|Read|Grep|Glob|Edit|MultiEdit|Write"
)

// laneHookOwned recognises the lane handler, and only on the event it is
// installed on: what `--only lane` removes, and what a lane install refreshes.
func laneHookOwned(event string, h map[string]any) bool {
	if event != laneHookEvent {
		return false
	}
	cmd, _ := h["command"].(string)
	return runsPlumbVerb(cmd, laneHookVerb)
}

// ownedBy is the ownership test that decides which handler this entry is.
func (e hookEntry) ownedBy(ours ownershipTest) ownershipTest {
	if e.owner != nil {
		return e.owner
	}
	return ours
}

// allOwned recognises every handler plumb may have written for this client,
// the opt-in lane guard included: what a full uninstall removes.
func (t hooksTarget) allOwned() ownershipTest {
	if t.laneEntries == nil {
		return t.ours
	}
	return func(event string, h map[string]any) bool {
		return t.ours(event, h) || laneHookOwned(event, h)
	}
}

func claudeLaneHookEntries(plumbBin string) []hookEntry {
	return []hookEntry{{
		event:   laneHookEvent,
		label:   "lane guard",
		matcher: laneHookMatcher,
		owner:   laneHookOwned,
		handler: map[string]any{
			"type":    "command",
			"command": plumbHookCommand(plumbBin, laneHookVerb),
			"timeout": float64(5),
		},
	}}
}

// laneInstallNote says what --lane did for one client.
func laneInstallNote(t hooksTarget) string {
	if t.laneEntries == nil {
		return t.name + " — --lane applies to Claude Code only; nothing was added here."
	}
	return fmt.Sprintf("%s — the lane guard nudges once, then refuses, a native call plumb covers, naming the plumb call; "+
		"an identical retry goes through. Set %s=off to disable it, or `plumb hooks uninstall --only lane` to remove it.",
		t.name, laneKillSwitch)
}
