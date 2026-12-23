package cli

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/langsupport"
	"github.com/plumbkit/plumb/internal/topology"
	"github.com/plumbkit/plumb/internal/topology/extractors/treesitter"
)

func enabledTopologyConfig() config.TopologyConfig {
	return config.TopologyConfig{
		Enabled:               true,
		MaxFileSizeBytes:      512 * 1024,
		ResyncBatch:           100,
		ResyncPauseMs:         25,
		ResyncIntervalMinutes: 60,
	}
}

func (p *topologyPool) storeCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.stores)
}

// openedConfig returns the effective config the store for root was opened with.
func (p *topologyPool) openedConfig(root string) config.TopologyConfig {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cfgs[root]
}

func TestTopologyPool_ReconcileDisableClosesStores(t *testing.T) {
	dir := t.TempDir()
	p := newTopologyPool(enabledTopologyConfig())
	t.Cleanup(p.StopAll)

	if s := p.Acquire(dir, enabledTopologyConfig()); s == nil {
		t.Fatal("expected a store from an enabled pool")
	}
	if got := p.storeCount(); got != 1 {
		t.Fatalf("store count = %d, want 1 after Acquire", got)
	}

	p.Reconcile(globalWith(config.TopologyConfig{Enabled: false}))

	if got := p.storeCount(); got != 0 {
		t.Errorf("store count = %d, want 0 after disable reconcile", got)
	}
}

func TestTopologyPool_ReconcileNoOpKeepsStore(t *testing.T) {
	dir := t.TempDir()
	cfg := enabledTopologyConfig()
	p := newTopologyPool(cfg)
	t.Cleanup(p.StopAll)

	s1 := p.Acquire(dir, cfg)
	if s1 == nil {
		t.Fatal("expected a store")
	}

	p.Reconcile(globalWith(cfg)) // identical config → no-op

	s2 := p.Acquire(dir, cfg)
	if s1 != s2 {
		t.Error("an unchanged reconcile must keep the same store instance")
	}
}

func TestTopologyPool_ReconcileReopensOnTuningChange(t *testing.T) {
	dir := t.TempDir()
	p := newTopologyPool(enabledTopologyConfig())
	t.Cleanup(p.StopAll)

	s1 := p.Acquire(dir, enabledTopologyConfig())
	if s1 == nil {
		t.Fatal("expected a store")
	}

	changed := enabledTopologyConfig()
	changed.MaxFileSizeBytes = 256 * 1024 // tuning change while still enabled
	p.Reconcile(globalWith(changed))

	if got := p.storeCount(); got != 1 {
		t.Fatalf("store count = %d, want 1 after re-open", got)
	}
	s2 := p.Acquire(dir, changed)
	if s1 == s2 {
		t.Error("a tuning change should re-open the store (new instance)")
	}
}

// globalWith is a global config whose [topology] section is cfg.
func globalWith(cfg config.TopologyConfig) config.Config {
	c := config.Defaults()
	c.Topology = cfg
	return c
}

func projectWithConfig(t *testing.T, body string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".plumb"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".plumb", "config.toml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

// A global reload must re-tune each root under its own project's settings. Re-opening it
// with the bare global config indexed every tree the project excludes, until a session
// next asked for the store and pruned them again.
func TestTopologyPool_ReconcileKeepsProjectSettings(t *testing.T) {
	tuned, off, plain := projectWithConfig(t, "[topology]\nresync_batch = 7\n"),
		projectWithConfig(t, "[topology]\nenabled = false\n"), t.TempDir()
	global := enabledTopologyConfig()
	p := newTopologyPool(global)
	opens := map[string]int{}
	p.openStore = func(root string, cfg config.TopologyConfig) (*topology.Store, error) {
		opens[root]++
		return topology.Open(root, cfg, nil)
	}
	t.Cleanup(p.StopAll)
	for _, root := range []string{tuned, off, plain} { // opened before their files counted
		if p.Acquire(root, global) == nil {
			t.Fatal("expected a store")
		}
	}
	closed := p.get(off)

	changed := global
	changed.ResyncPauseMs = 3
	p.Reconcile(globalWith(changed))

	if got := p.openedConfig(tuned); got.ResyncBatch != 7 || got.ResyncPauseMs != 3 {
		t.Errorf("the tuned root runs %+v, want its own resync_batch and the new global pause", got)
	}
	if opens[tuned] != 2 {
		t.Errorf("the tuned root was opened %d times, want 2 (attach and reload)", opens[tuned])
	}
	if got := p.openedConfig(plain); !reflect.DeepEqual(got, changed) {
		t.Errorf("the plain root runs %+v, want the new global config %+v", got, changed)
	}
	if p.get(off) != nil || !closed.Closed() {
		t.Error("a project with topology off still has an open index after a reload")
	}
}

// A project can turn topology on where the global config has it off, and a reload of the
// global config must not take that away.
func TestTopologyPool_ReconcileKeepsAProjectOptIn(t *testing.T) {
	optedIn, plain := projectWithConfig(t, "[topology]\nenabled = true\n"), t.TempDir()
	on := enabledTopologyConfig()
	p := newTopologyPool(on)
	t.Cleanup(p.StopAll)
	p.Acquire(optedIn, on)
	p.Acquire(plain, on)

	off := on
	off.Enabled = false
	p.Reconcile(globalWith(off))
	if p.get(optedIn) == nil {
		t.Error("turning topology off globally closed the index of a project that turns it on")
	}
	if p.get(plain) != nil {
		t.Error("turning topology off globally left a plain project's index open")
	}

	off.ResyncPauseMs = 3
	p.Reconcile(globalWith(off))
	if got := p.openedConfig(optedIn); got.ResyncPauseMs != 3 {
		t.Errorf("the project runs %+v, want the new global pause", got)
	}
}

// TestTopologyPool_AcquireReopensOnConfigChange is the per-project-config
// regression: Acquire opens the store with the caller's merged config, and a
// later Acquire carrying a different config (the per-project tuning case) closes
// and re-opens the store so the new settings take effect — rather than silently
// returning the store opened with the global config.
func TestTopologyPool_AcquireReopensOnConfigChange(t *testing.T) {
	dir := t.TempDir()
	p := newTopologyPool(enabledTopologyConfig())
	t.Cleanup(p.StopAll)

	s1 := p.Acquire(dir, enabledTopologyConfig())
	if s1 == nil {
		t.Fatal("expected a store")
	}

	projectTuned := enabledTopologyConfig()
	projectTuned.MaxFileSizeBytes = 256 * 1024 // per-project override
	s2 := p.Acquire(dir, projectTuned)
	if s2 == nil {
		t.Fatal("expected a store after re-acquire")
	}
	if s1 == s2 {
		t.Error("Acquire with a different per-project config must re-open the store")
	}
	if got := p.openedConfig(dir); !reflect.DeepEqual(got, projectTuned) {
		t.Errorf("pool tracked config = %+v, want the per-project config %+v", got, projectTuned)
	}
	if got := p.storeCount(); got != 1 {
		t.Errorf("store count = %d, want 1", got)
	}
}

// TestTopologyPool_AcquireForCallerOpensOnDemandAndIsBounded: a caller's own
// root opens the first time it is asked for, and the pool stops at its bound
// instead of opening an index per project; an already-open root still answers at
// the bound, and a disabling sweep frees the slots again.
func TestTopologyPool_AcquireForCallerOpensOnDemandAndIsBounded(t *testing.T) {
	cfg := enabledTopologyConfig()
	p := newTopologyPool(cfg)
	t.Cleanup(p.StopAll)

	roots := make([]string, maxOpenTopologyStores+1)
	for i := range roots {
		roots[i] = t.TempDir()
	}

	first := p.acquireForCaller(roots[0], cfg)
	if first == nil {
		t.Fatal("a caller's root must open on demand")
	}
	if again := p.acquireForCaller(roots[0], cfg); again != first {
		t.Error("a second ask for an open root must reuse the store")
	}
	for i := 1; i < maxOpenTopologyStores; i++ {
		if p.acquireForCaller(roots[i], cfg) == nil {
			t.Fatalf("root %d must open while the pool has room", i)
		}
	}
	if got := p.acquireForCaller(roots[maxOpenTopologyStores], cfg); got != nil {
		t.Error("past the bound a new root must not open an index")
	}
	if p.acquireForCaller(roots[0], cfg) == nil {
		t.Error("an already-open root must still answer at the bound")
	}
	if got := p.storeCount(); got != maxOpenTopologyStores {
		t.Errorf("open stores = %d, want the bound %d", got, maxOpenTopologyStores)
	}

	// A global reload re-tunes every open store; the next caller look must re-tune its
	// root to the config it carries.
	global := enabledTopologyConfig()
	global.ResyncBatch = 999
	p.Reconcile(globalWith(global))
	if got := p.acquireForCaller(roots[0], cfg); got == nil {
		t.Fatal("an already-open root must still answer after a global reload")
	}
	if got := p.openedConfig(roots[0]); !reflect.DeepEqual(got, cfg) {
		t.Errorf("a global reload left root 0 on another config: %+v, want the project's %+v", got, cfg)
	}

	// The idle drain is what frees a slot in production; a disabling sweep stands
	// in for it here.
	p.Reconcile(globalWith(config.TopologyConfig{Enabled: false}))
	if got := p.acquireForCaller(roots[0], cfg); got == nil {
		t.Error("a sweep must free the slots for a later on-demand open")
	}
}

// TestTopologyPool_AcquireSameConfigReturnsSameStore pins the idempotent fast
// path: re-acquiring a root with an unchanged config must reuse the instance,
// not churn the store.
func TestTopologyPool_AcquireSameConfigReturnsSameStore(t *testing.T) {
	dir := t.TempDir()
	cfg := enabledTopologyConfig()
	p := newTopologyPool(cfg)
	t.Cleanup(p.StopAll)

	s1 := p.Acquire(dir, cfg)
	s2 := p.Acquire(dir, cfg)
	if s1 == nil || s1 != s2 {
		t.Error("Acquire with an unchanged config must return the same store instance")
	}
}

// TestBuildExtractorsCoversRegistry guards the silent-failure seam: buildExtractors
// only indexes a language when its langsupport row has a matching extractorCtors
// entry. A row added without a constructor would stop being indexed with no error,
// so this fails loudly if either side drifts.
func TestBuildExtractorsCoversRegistry(t *testing.T) {
	for _, l := range langsupport.All() {
		if l.Structural == langsupport.EngineNone {
			continue
		}
		if _, ok := extractorCtors[l.Name]; !ok {
			t.Errorf("langsupport row %q (engine %v) has no extractorCtors entry — its files would never be indexed", l.Name, l.Structural)
		}
	}
	for name := range extractorCtors {
		l, ok := langsupport.ByName(name)
		if !ok {
			t.Errorf("extractorCtors[%q] has no langsupport row", name)
			continue
		}
		if l.Structural == langsupport.EngineNone {
			t.Errorf("extractorCtors[%q] maps to a langsupport row with EngineNone, so buildExtractors never builds it", name)
		}
	}
}

// TestExtractorRegistryAlignment pins each extractor's Extensions() to its
// langsupport row and its Language() label. The labels match the row Name except
// the intentional tsx alias: the TSX/JSX extractor labels its nodes
// "typescript" so .ts and .tsx symbols search together under one language.
func TestExtractorRegistryAlignment(t *testing.T) {
	langOverride := map[string]string{"tsx": "typescript"}
	for name, ctor := range extractorCtors {
		ex := ctor()
		row, ok := langsupport.ByName(name)
		if !ok {
			t.Errorf("extractorCtors[%q]: no langsupport row", name)
			continue
		}
		want := name
		if o, has := langOverride[name]; has {
			want = o
		}
		if ex.Language() != want {
			t.Errorf("extractor %q Language() = %q, want %q", name, ex.Language(), want)
		}
		if !slices.Equal(ex.Extensions(), row.Extensions) {
			t.Errorf("extractor %q Extensions() = %v, want %v (langsupport row)", name, ex.Extensions(), row.Extensions)
		}
	}
}

// TestExtractorCtors_EngineWiring pins the per-language engine split: TypeScript
// and TSX index through the pure-Go gotreesitter extractor (435/435 corpus
// extraction parity on v0.48.0, zero parse failures), and Swift joined them when
// the WASM bundle was retired (1,709/1,720 corpus extraction parity). Reverting
// either is a production engine change and must not happen silently.
func TestExtractorCtors_EngineWiring(t *testing.T) {
	if _, ok := extractorCtors["typescript"]().(*treesitter.TypeScriptExtractor); !ok {
		t.Errorf("typescript extractor is %T, want *treesitter.TypeScriptExtractor (the TS flip)", extractorCtors["typescript"]())
	}
	if _, ok := extractorCtors["tsx"]().(*treesitter.TypeScriptExtractor); !ok {
		t.Errorf("tsx extractor is %T, want *treesitter.TypeScriptExtractor (the TS flip)", extractorCtors["tsx"]())
	}
	if _, ok := extractorCtors["swift"]().(*treesitter.SwiftExtractor); !ok {
		t.Errorf("swift extractor is %T, want *treesitter.SwiftExtractor (the Swift flip)", extractorCtors["swift"]())
	}
}

// TestTopologyPool_GetNeverCreates pins get as the read-only counterpart to
// Acquire: it reports a store only when one is already open, so a reader (the
// web dashboard's health poll) cannot materialise an index — database file,
// background indexer and all — for a workspace that has none.
func TestTopologyPool_GetNeverCreates(t *testing.T) {
	dir := t.TempDir()
	p := newTopologyPool(enabledTopologyConfig())
	t.Cleanup(p.StopAll)

	if s := p.get(dir); s != nil {
		t.Fatalf("get on an untouched pool = %v, want nil", s)
	}
	if s := p.get(""); s != nil {
		t.Fatalf("get(%q) = %v, want nil", "", s)
	}
	if _, err := os.Stat(topology.DBPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("get touched the filesystem: stat %s = %v, want not-exist", topology.DBPath(dir), err)
	}

	s := p.Acquire(dir, enabledTopologyConfig())
	if s == nil {
		t.Fatal("expected a store from an enabled pool")
	}
	if got := p.get(dir); got != s {
		t.Fatalf("get after Acquire = %v, want the acquired store %v", got, s)
	}

	p.StopAll()
	if got := p.get(dir); got != nil {
		t.Fatalf("get after StopAll = %v, want nil (no store is open)", got)
	}
}

// TestTopologyPool_HealthFor pins the two things the web layer's failing flag
// needs from the pool: ok reports whether there is a LIVE indexer to ask at all
// (a workspace with no open store must not be read as healthy), and the health
// comes from that store's own indexer.
func TestTopologyPool_HealthFor(t *testing.T) {
	dir := t.TempDir()
	p := newTopologyPool(enabledTopologyConfig())
	t.Cleanup(p.StopAll)

	if h, ok := p.healthFor(dir); ok {
		t.Fatalf("healthFor with no open store = (%+v, true), want ok=false", h)
	}
	if _, ok := p.healthFor(""); ok {
		t.Fatal("healthFor(\"\") = ok true, want false")
	}

	s := p.Acquire(dir, enabledTopologyConfig())
	if s == nil {
		t.Fatal("expected a store from an enabled pool")
	}
	h, ok := p.healthFor(dir)
	if !ok {
		t.Fatal("healthFor = ok false, want true for an open store")
	}
	// The store's own indexer: a live one is never "stopped" (that is the nil
	// indexer healthOf reports). Compared by state, not DeepEqual, because
	// LastSync advances underneath the test.
	if h.State == "stopped" {
		t.Errorf("healthFor state = %q for an open store: %+v", h.State, h)
	}

	p.StopAll()
	if _, ok := p.healthFor(dir); ok {
		t.Fatal("healthFor after StopAll = ok true, want false")
	}
}
