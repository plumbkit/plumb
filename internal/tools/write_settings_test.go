package tools

import (
	"context"
	"strings"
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

// A write is held to the stricter of the caller's settings and those of the
// project it lands in, in both directions.
func TestWriteGuardsAreTheStricterOfCallerAndLandingProject(t *testing.T) {
	landing := func(_ context.Context, path string) (bool, bool) {
		strict := strings.HasPrefix(path, "/c/")
		return strict, strict
	}
	lax := WriteDeps{SettingsFor: func(context.Context) WriteSettings { return WriteSettings{} }, LandingGuardsFor: landing}
	ctx := context.Background()
	if !lax.strictAt(ctx, "/c/y.txt") || !lax.blockDirtyAt(ctx, "/c/y.txt") {
		t.Error("a lax caller writing into a strict project escaped that project's strict mode or dirty guard")
	}
	if lax.strictAt(ctx, "/b/x.txt") || lax.blockDirtyAt(ctx, "/b/x.txt") {
		t.Error("control: a lax caller writing into a lax project was held to a guard neither sets")
	}
	strict := WriteDeps{
		SettingsFor:      func(context.Context) WriteSettings { return WriteSettings{Strict: true, BlockDirty: true} },
		LandingGuardsFor: landing,
	}
	if !strict.strictAt(ctx, "/b/x.txt") || !strict.blockDirtyAt(ctx, "/b/x.txt") {
		t.Error("a strict caller writing into a lax project lost its own strict mode or dirty guard")
	}
	unwired := WriteDeps{SettingsFor: func(context.Context) WriteSettings { return WriteSettings{} }}
	if unwired.strictAt(ctx, "/c/y.txt") || unwired.blockDirtyAt(ctx, "/c/y.txt") {
		t.Error("with no landing resolver the caller's settings were not the whole answer")
	}
}
