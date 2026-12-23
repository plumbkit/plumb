package tools

import (
	"context"
	"time"
)

// WriteSettings are the per-project knobs that decide how a write is checked
// and reported: [edits] strict, block_dirty_writes, the post-write diagnostics
// windows, the response diff and its relay line, and [history] enabled.
//
// They belong to the project the CALLER works in. One connection can carry
// several conversations, each pinned to its own project, so the daemon resolves
// them per call (WriteDeps.SettingsFor) rather than from the connection's
// project: an agent pinned to B that writes in B is held to B's strict mode and
// dirty guard, not to whatever the connection's project A chose.
type WriteSettings struct {
	Strict              bool
	BlockDirty          bool
	PostWriteDiagWindow time.Duration
	CrossFileDiag       bool
	CrossFileSettle     time.Duration
	ConcurrentWriteSkew time.Duration
	ShowWriteDiff       bool
	RelayDiff           bool
	HistoryEnabled      bool
	CompileGate         bool
}

// WriteSettingsFn resolves the write settings for the caller in ctx.
type WriteSettingsFn = func(ctx context.Context) WriteSettings

// settings resolves the caller's write settings when SettingsFor is wired. ok is
// false otherwise, and each accessor below then falls back to its Fn and plain
// field, which is how a bare WriteDeps{} (tests, headless) behaves.
func (d WriteDeps) settings(ctx context.Context) (WriteSettings, bool) {
	if d.SettingsFor == nil {
		return WriteSettings{}, false
	}
	return d.SettingsFor(ctx), true
}

// strict reports whether strict mode applies to this call.
func (d WriteDeps) strict(ctx context.Context) bool {
	if s, ok := d.settings(ctx); ok {
		return s.Strict
	}
	return strictEnabled(d.Strict)
}

// strictAt is strict mode for a write that lands on path: the caller's
// project's or the landing project's, whichever is stricter.
func (d WriteDeps) strictAt(ctx context.Context, path string) bool {
	if d.strict(ctx) {
		return true
	}
	if d.LandingGuardsFor == nil {
		return false
	}
	s, _ := d.LandingGuardsFor(ctx, path)
	return s
}

// blockDirtyAt is the dirty guard for a write that lands on path, on the same
// stricter-of rule.
func (d WriteDeps) blockDirtyAt(ctx context.Context, path string) bool {
	if d.blockDirty(ctx) {
		return true
	}
	if d.LandingGuardsFor == nil {
		return false
	}
	_, b := d.LandingGuardsFor(ctx, path)
	return b
}

// blockDirty reports whether the dirty-guard is enabled for this call. With
// nothing wired it defaults to true, so a bare WriteDeps{} keeps the safe
// default; the daemon wires the resolved [edits].block_dirty_writes.
func (d WriteDeps) blockDirty(ctx context.Context) bool {
	if s, ok := d.settings(ctx); ok {
		return s.BlockDirty
	}
	if d.BlockDirtyFn != nil {
		return d.BlockDirtyFn()
	}
	return true
}

func (d WriteDeps) postWriteDiagWindow(ctx context.Context) time.Duration {
	if s, ok := d.settings(ctx); ok {
		return s.PostWriteDiagWindow
	}
	if d.PostWriteDiagWindowFn != nil {
		return d.PostWriteDiagWindowFn()
	}
	return d.PostWriteDiagWindow
}

func (d WriteDeps) crossFileEnabled(ctx context.Context) bool {
	if s, ok := d.settings(ctx); ok {
		return s.CrossFileDiag
	}
	if d.CrossFileDiagFn != nil {
		return d.CrossFileDiagFn()
	}
	return d.CrossFileDiag
}

func (d WriteDeps) crossFileSettleWindow(ctx context.Context) time.Duration {
	if s, ok := d.settings(ctx); ok {
		return s.CrossFileSettle
	}
	if d.CrossFileSettleFn != nil {
		return d.CrossFileSettleFn()
	}
	return d.CrossFileSettle
}

func (d WriteDeps) concurrentWriteSkew(ctx context.Context) time.Duration {
	if s, ok := d.settings(ctx); ok {
		return s.ConcurrentWriteSkew
	}
	if d.ConcurrentWriteSkewFn != nil {
		return d.ConcurrentWriteSkewFn()
	}
	return d.ConcurrentWriteSkew
}

// compileGateOn reports whether fail_on_new_errors asks the Go compiler before the
// write. It is off for a bare WriteDeps{}, where no workspace says what to compile.
func (d WriteDeps) compileGateOn(ctx context.Context) bool {
	s, ok := d.settings(ctx)
	return ok && s.CompileGate
}

func (d WriteDeps) showWriteDiff(ctx context.Context) bool {
	if s, ok := d.settings(ctx); ok {
		return s.ShowWriteDiff
	}
	if d.ShowWriteDiffFn != nil {
		return d.ShowWriteDiffFn()
	}
	return d.ShowWriteDiff
}

// relayDiff resolves the relay toggle for this call, mirroring showWriteDiff: a
// bare WriteDeps{} stays quiet.
func (d WriteDeps) relayDiff(ctx context.Context) bool {
	if s, ok := d.settings(ctx); ok {
		return s.RelayDiff
	}
	if d.RelayDiffFn != nil {
		return d.RelayDiffFn()
	}
	return d.RelayDiff
}

// historyOn reports whether this call's writes are recorded; write sites check
// it before reading a before-side they would not otherwise need.
func (d WriteDeps) historyOn(ctx context.Context) bool {
	if d.HistoryFn == nil {
		return false
	}
	if s, ok := d.settings(ctx); ok {
		return s.HistoryEnabled
	}
	return d.HistoryEnabledFn == nil || d.HistoryEnabledFn()
}
