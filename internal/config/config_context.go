package config

import "fmt"

// ContextConfig is the [context] section: plumb's advisory context hints, the
// selector-only blocks lifecycle hooks put in front of an agent when it names
// code in a prompt, resumes, compacts or starts a subagent (PLAN-462).
//
// Global only. The daemon answers every hook from the global config, so a
// project's value has no reader (classified ClassInert). PLUMB_CONTEXT_HINTS
// overrides it either way (on|1|true, off|0|false), and is read in the hook
// process as well, where a shell export reaches even when the daemon's does not.
//
// On by default: `plumb hooks install` adds the hint-only handlers unless given
// --no-context, and `plumb hooks uninstall --only context` removes them again.
type ContextConfig struct {
	// Hints gates every advisory context hint. Default true. Off, any installed
	// hook still runs and the daemon records each request as noop(off), so the
	// switch is measurable rather than indistinguishable from an outage.
	Hints bool `toml:"hints"`
	// HoldoutPercent is the share of sessions, 0 to 100, whose hints are
	// composed and charged as usual but never sent, recorded as withheld: the
	// control arm `plumb hooks uptake` compares follow-through against. A
	// session's arm is fixed by its id, so its subagents share it. Default 0.
	HoldoutPercent int `toml:"holdout_percent"`
}

// MaxHoldoutPercent bounds [context] holdout_percent: a percentage.
const MaxHoldoutPercent = 100

// validateContext rejects a holdout share that is not a percentage. The hint
// service clamps at run time, but a config that says 150 should be refused on
// load rather than silently acting as 100, like every other bounded field.
func validateContext(c ContextConfig) error {
	if c.HoldoutPercent < 0 || c.HoldoutPercent > MaxHoldoutPercent {
		return fmt.Errorf("context.holdout_percent must be between 0 and %d, got %d", MaxHoldoutPercent, c.HoldoutPercent)
	}
	return nil
}
