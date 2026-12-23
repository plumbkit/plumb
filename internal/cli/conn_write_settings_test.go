package cli

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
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

// countProjectLoads counts loadProjectForWrite calls for the rest of the test.
func countProjectLoads(t *testing.T) *int {
	t.Helper()
	n := 0
	orig := loadProjectForWrite
	loadProjectForWrite = func(base config.Config, root string) (config.Config, config.ProjectPolicyStatus, error) {
		n++
		return orig(base, root)
	}
	t.Cleanup(func() { loadProjectForWrite = orig })
	return &n
}

// A write reads its settings many times (strict, the dirty guard, each
// diagnostics window, the diff, its relay, history); for a caller off the
// connection's root each read loaded and parsed the project config again. It is
// loaded once per call.
func TestWriteSettingsFor_LoadsTheCallersProjectOncePerCall(t *testing.T) {
	c := newCallerScopeConn(t, nil)
	writeProjectConfig(t, c.rootB, "[edits]\nstrict = true\n")
	c.s.mutate(func(v *sessionView) { v.acquiredRoot, v.configRoot = c.rootA, c.rootA })
	c.pinB(t)
	loads := countProjectLoads(t)

	call := mcp.WithCallID(c.ctxB, "call-1")
	for range 5 {
		if !c.s.writeSettingsFor(call).Strict {
			t.Fatal("conv-b lost its project's strict")
		}
	}
	c.s.showWriteDiffFor(call)
	c.s.historyEnabledFor(call)
	if *loads != 1 {
		t.Errorf("one call loaded the project config %d times, want once", *loads)
	}
	// Control: the next call loads afresh, so an edited config is seen.
	c.s.writeSettingsFor(mcp.WithCallID(c.ctxB, "call-2"))
	if *loads != 2 {
		t.Errorf("a second call reused the first call's settings (%d loads, want 2)", *loads)
	}
}

// The memo is per call AND per project: a write by an agent in B into a nested
// project C, in one call, reads C's own config for the landing guards, never
// B's memoised one.
func TestWriteSettingsFor_MemoKeepsProjectsApartWithinACall(t *testing.T) {
	c := newCallerScopeConn(t, nil)
	nested := filepath.Join(c.rootB, "sub")
	writeProjectConfig(t, c.rootB, "[edits]\nshow_write_diff = false\n")
	writeProjectConfig(t, nested, "[edits]\nstrict = true\nblock_dirty_writes = true\n")
	c.s.mutate(func(v *sessionView) {
		v.acquiredRoot, v.configRoot = c.rootA, c.rootA
		v.edits.BlockDirtyWrites = false
	})
	c.pinB(t)
	loads := countProjectLoads(t)

	call := mcp.WithCallID(c.ctxB, "call-landing")
	if c.s.writeSettingsFor(call).Strict {
		t.Fatal("setup: B itself is not strict")
	}
	strict, dirty := c.s.landingGuardsFor(call, filepath.Join(nested, "y.txt"))
	if !strict || !dirty {
		t.Errorf("in the same call as B's settings, C's landing guards were (%v, %v), want C's own (true, true)", strict, dirty)
	}
	if *loads != 2 {
		t.Errorf("B and C loaded %d times in one call, want once each", *loads)
	}
}

// The memo lives as long as the daemon and its keys are never reused, so without
// eviction every call off its connection's root would leave an entry behind for good.
func TestCallMemo_EvictsTheOldestPastTheCap(t *testing.T) {
	memo := &callMemo{m: map[string]memoWriteConfig{}}
	for i := range writeConfigMemoCap {
		memo.put(strconv.Itoa(i), memoWriteConfig{})
	}
	// Control: a full memo has dropped nothing, and putting a key it holds is no
	// reason to.
	memo.put("0", memoWriteConfig{})
	if _, ok := memo.get("0"); !ok || len(memo.m) != writeConfigMemoCap {
		t.Fatalf("control: a memo filled to its cap holds %d entries (oldest present: %v), want all %d", len(memo.m), ok, writeConfigMemoCap)
	}

	memo.put("one more", memoWriteConfig{})
	if _, ok := memo.get("0"); ok {
		t.Error("the oldest entry outlived the cap")
	}
	for _, key := range []string{"1", "one more"} {
		if _, ok := memo.get(key); !ok {
			t.Errorf("entry %q was evicted, want only the oldest gone", key)
		}
	}

	// Past the first eviction too: a queue that kept the evicted key at its head
	// would evict nothing from here on.
	for i := range writeConfigMemoCap {
		memo.put("later "+strconv.Itoa(i), memoWriteConfig{})
	}
	for _, key := range []string{"1", strconv.Itoa(writeConfigMemoCap - 1), "one more"} {
		if _, ok := memo.get(key); ok {
			t.Errorf("entry %q outlived a full cap of newer ones", key)
		}
	}
	if len(memo.m) != writeConfigMemoCap || len(memo.order) != writeConfigMemoCap {
		t.Errorf("past its cap the memo holds %d entries in %d slots, want %d of each", len(memo.m), len(memo.order), writeConfigMemoCap)
	}
}

// A write reached through a symlink lands in the project around the link's
// target. A link in project B that points into a nested strict project C was
// judged by B, so C's strict mode and dirty guard were skipped for it.
func TestLandingGuardsFor_FollowASymlinkIntoANestedProject(t *testing.T) {
	c := newCallerScopeConn(t, nil)
	nested := filepath.Join(c.rootB, "sub")
	writeProjectConfig(t, c.rootB, "[edits]\nstrict = false\n")
	writeProjectConfig(t, nested, "[edits]\nstrict = true\n")
	if err := os.MkdirAll(filepath.Join(nested, "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(c.rootB, "link")
	if err := os.Symlink(filepath.Join(nested, "deep"), link); err != nil {
		t.Skipf("symlink: %v", err)
	}
	c.s.mutate(func(v *sessionView) { v.acquiredRoot, v.configRoot = c.rootA, c.rootA })
	c.pinB(t)

	// Strict is the discriminator: both keys only tighten, and the dirty guard
	// is on by default whichever project a path lands in. Controls: the plain
	// path is the nested project's, and a path in B proper is B's.
	if strict, _ := c.s.landingGuardsFor(c.ctxB, filepath.Join(nested, "deep", "y.txt")); !strict {
		t.Fatal("control: the plain path into the nested strict project is not strict")
	}
	if strict, _ := c.s.landingGuardsFor(c.ctxB, filepath.Join(c.rootB, "z.txt")); strict {
		t.Fatal("control: a path in B itself is strict, but B is not")
	}
	if strict, _ := c.s.landingGuardsFor(c.ctxB, filepath.Join(link, "y.txt")); !strict {
		t.Error("a path through a symlink into the nested strict project is not strict: it was judged by the project around the link")
	}
}
