package tools

import (
	"context"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/history"
)

// The connection-level Fns all say one thing and the caller's settings the
// opposite, so an accessor that consults the Fn instead of SettingsFor fails.
func connectionWideDeps() WriteDeps {
	return WriteDeps{
		Strict:                func() bool { return false },
		BlockDirtyFn:          func() bool { return false },
		PostWriteDiagWindowFn: func() time.Duration { return time.Second },
		CrossFileDiagFn:       func() bool { return false },
		CrossFileSettleFn:     func() time.Duration { return time.Second },
		ConcurrentWriteSkewFn: func() time.Duration { return time.Second },
		ShowWriteDiffFn:       func() bool { return false },
		RelayDiffFn:           func() bool { return false },
		HistoryEnabledFn:      func() bool { return false },
		HistoryFn:             func(context.Context, history.Change) {},
	}
}

func TestWriteSettings_TheCallersSettingsWin(t *testing.T) {
	d := connectionWideDeps()
	d.SettingsFor = func(ctx context.Context) WriteSettings {
		if callerOf(ctx) != "b" {
			return WriteSettings{}
		}
		return WriteSettings{
			Strict: true, BlockDirty: true, PostWriteDiagWindow: 2 * time.Millisecond, CrossFileDiag: true,
			CrossFileSettle: 3 * time.Millisecond, ConcurrentWriteSkew: 4 * time.Millisecond,
			ShowWriteDiff: true, RelayDiff: true, HistoryEnabled: true,
		}
	}
	ctx := callerCtx("b")
	checks := []struct {
		name string
		ok   bool
	}{
		{"strict", d.strict(ctx)},
		{"blockDirty", d.blockDirty(ctx)},
		{"postWriteDiagWindow", d.postWriteDiagWindow(ctx) == 2*time.Millisecond},
		{"crossFileEnabled", d.crossFileEnabled(ctx)},
		{"crossFileSettleWindow", d.crossFileSettleWindow(ctx) == 3*time.Millisecond},
		{"concurrentWriteSkew", d.concurrentWriteSkew(ctx) == 4*time.Millisecond},
		{"showWriteDiff", d.showWriteDiff(ctx)},
		{"relayDiff", d.relayDiff(ctx)},
		{"historyOn", d.historyOn(ctx)},
	}
	for _, c := range checks {
		if !c.ok {
			t.Errorf("%s answered from the connection-level Fn, not the caller's settings", c.name)
		}
	}
	// The resolver is asked with the call's own ctx: another caller's answer
	// (all off here) is another caller's.
	if d.strict(callerCtx("a")) || d.historyOn(callerCtx("a")) {
		t.Error("the settings were not resolved for the caller in ctx")
	}
	// history stays off without a recorder, whatever the settings say.
	d.HistoryFn = nil
	if d.historyOn(ctx) {
		t.Error("historyOn with no HistoryFn reported on")
	}
}

func TestWriteSettings_UnwiredFallsBackToTheFns(t *testing.T) {
	d := connectionWideDeps()
	ctx := context.Background()
	if d.strict(ctx) || d.blockDirty(ctx) || d.crossFileEnabled(ctx) || d.showWriteDiff(ctx) || d.relayDiff(ctx) || d.historyOn(ctx) {
		t.Error("with no SettingsFor, an accessor ignored its Fn")
	}
	if d.postWriteDiagWindow(ctx) != time.Second || d.crossFileSettleWindow(ctx) != time.Second || d.concurrentWriteSkew(ctx) != time.Second {
		t.Error("with no SettingsFor, a duration accessor ignored its Fn")
	}
	if !(WriteDeps{}).blockDirty(ctx) {
		t.Error("a bare WriteDeps{} must keep the dirty guard on")
	}
}
