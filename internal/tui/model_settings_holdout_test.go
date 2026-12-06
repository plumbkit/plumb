package tui

import (
	"testing"

	"github.com/plumbkit/plumb/internal/config"
)

// The holdout row edits [context] holdout_percent and nothing else, and
// stepping it stops at 100: the loader refuses anything above, so a TUI that
// saved 110 would leave a config the daemon cannot load.
func TestSettingsHoldoutRow_EditsItsFieldWithinBounds(t *testing.T) {
	cfg := config.Defaults()
	p := intField(&cfg, skContextHoldoutPercent)
	if p == nil {
		t.Fatal("the holdout row has no int field")
	}
	*p = 40
	if cfg.Context.HoldoutPercent != 40 {
		t.Fatalf("the holdout row edits another field: holdout_percent = %d", cfg.Context.HoldoutPercent)
	}
	if got := numberCeiling(skContextHoldoutPercent, 110); got != config.MaxHoldoutPercent {
		t.Errorf("stepping past the maximum gave %d, want %d", got, config.MaxHoldoutPercent)
	}
	if got := numberCeiling(skCollabHintBudgetBytes, 110); got != 110 {
		t.Errorf("a row without a ceiling was capped to %d", got)
	}
}
