package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/tools"
)

func TestWriteSettingsFor_AreTheCallersProjects(t *testing.T) {
	c := newCallerScopeConn(t, nil)
	writeProjectConfig(t, c.rootB, "[edits]\nstrict = true\n")
	c.s.mutate(func(v *sessionView) {
		v.acquiredRoot, v.configRoot = c.rootA, c.rootA
		v.edits.Strict = false
		v.edits.BlockDirtyWrites = false
		v.edits.ShowWriteDiff = false
		v.history.Enabled = false
	})
	c.pinB(t)

	a := c.s.writeSettingsFor(c.ctxA)
	if a.Strict || a.BlockDirty || a.ShowWriteDiff || a.HistoryEnabled {
		t.Errorf("the connection's own caller lost the connection's settings: %+v", a)
	}
	b := c.s.writeSettingsFor(c.ctxB)
	if !b.Strict {
		t.Errorf("conv-b's project sets strict = true, yet it got %+v", b)
	}
	if !b.BlockDirty || !b.ShowWriteDiff || !b.HistoryEnabled {
		t.Errorf("conv-b's settings are not its own project's (the global dirty guard, diff and history, all on): %+v", b)
	}
	if got := c.s.showWriteDiffFor(c.ctxB); got != b.ShowWriteDiff {
		t.Errorf("showWriteDiffFor = %v, want the caller's %v", got, b.ShowWriteDiff)
	}
	if got := c.s.historyEnabledFor(c.ctxB); got != b.HistoryEnabled {
		t.Errorf("historyEnabledFor = %v, want the caller's %v", got, b.HistoryEnabled)
	}

	if err := os.WriteFile(filepath.Join(c.rootB, ".plumb", "config.toml"), []byte("[edits\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	global := config.Defaults()
	if got := c.s.writeSettingsFor(c.ctxB); got != writeSettingsFrom(global.Edits, global.History) {
		t.Errorf("an unreadable project config resolved to %+v, want the global settings", got)
	}
}

func TestWriteSettingsFor_CallerWithNoWorkspaceGetsTheGlobalSettings(t *testing.T) {
	c := newCallerScopeConn(t, nil)
	if got, want := c.s.writeSettingsFor(context.Background()), writeSettingsFrom(c.s.view().edits, c.s.view().history); got != want {
		t.Errorf("an unattached connection: got %+v, want its view %+v", got, want)
	}
	c.s.mutate(func(v *sessionView) {
		v.acquiredRoot = c.rootA
		v.edits.BlockDirtyWrites = false
		v.history.Enabled = false
	})
	c.s.markDeclarationRefused("conv-pending", c.rootB, c.rootA)
	ctx := mcp.WithLogicalAgent(context.Background(), "conv-pending")
	if ws := c.s.workspaceFor(ctx); ws != "" {
		t.Fatalf("control: a refused declaration resolves to %q, want no workspace", ws)
	}
	global := config.Defaults()
	if got := c.s.writeSettingsFor(ctx); got != writeSettingsFrom(global.Edits, global.History) {
		t.Errorf("a caller holding no workspace got %+v, want the global settings, not the connection's project's", got)
	}
}

// writeSettingsFrom must carry every knob with the conversions the connection
// always applied, so a single-conversation connection writes exactly as before.
func TestWriteSettingsFrom_MapsEveryKnob(t *testing.T) {
	e := config.EditsConfig{
		Strict: true, BlockDirtyWrites: true, PostWriteDiagnosticsMs: 250, PostWriteCrossFile: true,
		PostWriteCrossFileSettleMs: 40, ConcurrentWriteSkewMs: 7, ShowWriteDiff: true, RelayWriteDiff: true,
	}
	want := tools.WriteSettings{
		Strict: true, BlockDirty: true, PostWriteDiagWindow: 250 * time.Millisecond, CrossFileDiag: true,
		CrossFileSettle: 40 * time.Millisecond, ConcurrentWriteSkew: 7 * time.Millisecond,
		ShowWriteDiff: true, RelayDiff: true, HistoryEnabled: true,
	}
	if got := writeSettingsFrom(e, config.HistoryConfig{Enabled: true}); got != want {
		t.Errorf("writeSettingsFrom = %+v, want %+v", got, want)
	}
	if got := writeSettingsFrom(config.EditsConfig{}, config.HistoryConfig{}); got != (tools.WriteSettings{PostWriteDiagWindow: -1}) {
		t.Errorf("zero config = %+v, want everything off and the diagnostics wait disabled (-1)", got)
	}
}

// During a re-pin the connection's acquiredRoot moves before applyProjectConfig
// swaps the config in, so for that window the view's [edits] are still the OLD
// project's. A write in the new root must not run under them: only the root the
// config was loaded for (configRoot) may read the view.
func TestWriteSettingsFor_ReadsTheViewOnlyForTheRootItsConfigIsFor(t *testing.T) {
	c := newCallerScopeConn(t, nil)
	writeProjectConfig(t, c.rootB, "[edits]\nstrict = true\nblock_dirty_writes = true\n")
	// The window: the connection already works in B, but its config is A's.
	c.s.mutate(func(v *sessionView) {
		v.acquiredRoot, v.configRoot = c.rootB, c.rootA
		v.edits.Strict = false
		v.edits.BlockDirtyWrites = false
	})
	if ws := c.s.workspaceFor(context.Background()); ws != c.rootB {
		t.Fatalf("setup: the connection's caller resolves to %q, want B %q", ws, c.rootB)
	}
	if got := c.s.writeSettingsFor(context.Background()); !got.Strict || !got.BlockDirty {
		t.Errorf("a write in B during the re-pin ran under A's still-loaded [edits]: %+v", got)
	}
	// Control: once the config is B's, the view is read as before.
	c.s.mutate(func(v *sessionView) { v.configRoot = c.rootB; v.edits.Strict = true })
	if got := c.s.writeSettingsFor(context.Background()); !got.Strict {
		t.Errorf("control: the view loaded for B lost B's strict: %+v", got)
	}
}
