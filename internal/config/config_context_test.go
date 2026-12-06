package config

import (
	"strings"
	"testing"
)

func TestValidate_ContextHoldoutPercentIsAPercentage(t *testing.T) {
	for _, tc := range []struct {
		percent int
		ok      bool
	}{{0, true}, {50, true}, {MaxHoldoutPercent, true}, {-1, false}, {MaxHoldoutPercent + 1, false}, {100000, false}} {
		cfg := Defaults()
		cfg.Context.HoldoutPercent = tc.percent
		err := validate(cfg)
		if tc.ok && err != nil {
			t.Errorf("holdout_percent=%d refused: %v", tc.percent, err)
		}
		if !tc.ok && (err == nil || !strings.Contains(err.Error(), "context.holdout_percent")) {
			t.Errorf("holdout_percent=%d accepted or refused for the wrong reason: %v", tc.percent, err)
		}
	}
}
