package tui

// model_settings_values_collab.go — the [collab] and [context] number rows:
// which config field each one edits, and the bound a validated field may not
// be stepped past. Split from model_settings_values.go for the file-size cap.

import "github.com/plumbkit/plumb/internal/config"

// numberCeiling caps a numeric row whose config field is validated against an
// upper bound, so stepping past it can never save a config that then fails to
// load. Rows without one are bounded only below, at 0.
func numberCeiling(key settingKey, n int) int {
	if key == skContextHoldoutPercent {
		return min(n, config.MaxHoldoutPercent)
	}
	return n
}

// intFieldCollab returns a pointer to the int config field a [collab] (or the
// one [context]) number row edits. Split out from intFieldMore to stay within
// the gocyclo-15 contract.
func intFieldCollab(c *config.Config, key settingKey) *int {
	switch key {
	case skContextHoldoutPercent:
		return &c.Context.HoldoutPercent
	case skCollabHintBudgetBytes:
		return &c.Collab.HintBudgetBytes
	case skCollabIntentTTLMin:
		return &c.Collab.IntentTTLMinutes
	case skCollabNoteTTLMin:
		return &c.Collab.NoteTTLMinutes
	case skCollabHoldMin:
		return &c.Collab.HoldMinutes
	case skCollabMaxExchanges:
		return &c.Collab.MaxExchanges
	case skCollabChatBudgetBytes:
		return &c.Collab.ChatBudgetBytes
	case skCollabMaxWaitSec:
		return &c.Collab.MaxWaitSeconds
	case skCollabWakeWindowSec:
		return &c.Collab.WakeWindowSeconds
	case skCollabWakePeerWindowSec:
		return &c.Collab.WakePeerWindowSeconds
	default:
		return nil
	}
}
