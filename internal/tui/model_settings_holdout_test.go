package tui

import (
	"testing"

	"github.com/plumbkit/plumb/internal/config"
)

// The holdout row edits [context] holdout_percent, and stepping it up stops at
// 100: the loader refuses anything above, and SaveSparse does not validate, so
// a row that stepped to 110 would save a config the daemon then cannot load.
// Driven through adjustSetting, the path a keypress takes, so the cap is pinned
// where it is applied rather than only in isolation.
func TestSettingsHoldoutRow_StepsWithinBounds(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := newSettingsModel()
	m.settingsCursor = cursorFor(m.settingsItems, skContextHoldoutPercent)
	start := m.settingsCfg.Context.HoldoutPercent
	m, _ = m.adjustSetting(1)
	if got := m.settingsCfg.Context.HoldoutPercent; got != start+10 {
		t.Fatalf("holdout = %d after one step, want %d: the row edits another field", got, start+10)
	}
	for range 15 {
		m, _ = m.adjustSetting(1)
	}
	if got := m.settingsCfg.Context.HoldoutPercent; got != config.MaxHoldoutPercent {
		t.Errorf("holdout stepped to %d, want it held at %d", got, config.MaxHoldoutPercent)
	}
	for range 15 {
		m, _ = m.adjustSetting(-1)
	}
	if got := m.settingsCfg.Context.HoldoutPercent; got != 0 {
		t.Errorf("holdout floored at %d, want 0", got)
	}
}
