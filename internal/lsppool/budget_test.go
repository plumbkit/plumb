package lsppool

import (
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/cache"
	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/lsp/lsptest"
)

// These tests pin the pool budget: admission is synchronous, an idle unpinned server
// is evicted before a pinned one, a wake joins the cap, a busy language is
// admitted over its cap and reported, long-hibernated entries are trimmed, and
// the pool's budget is visible.

func TestOverBudgetVictim_UnpinnedBeforePinned(t *testing.T) {
	p := hibernatePool("java", time.Hour, 2)
	installEntryLang(p, "/pinned", "java", &lsptest.Client{})
	installEntryLang(p, "/free", "java", &lsptest.Client{})
	pinned, free := p.lookup("/pinned", "java"), p.lookup("/free", "java")
	now := time.Now()
	pinned.Client.lastUsed.Store(now.Add(-time.Hour).UnixNano()) // older, but leased
	pinned.refs = 1
	free.Client.lastUsed.Store(now.UnixNano())
	if v := p.overBudgetVictimLocked("java", 2, nil); v != free {
		t.Fatalf("victim = %v, want the unpinned /free even though /pinned is older", v)
	}
	free.Client.inflight.Add(1) // busy: never the victim
	if v := p.overBudgetVictimLocked("java", 2, nil); v != pinned {
		t.Fatalf("victim = %v, want the idle pinned /pinned once /free is busy", v)
	}
	if v := p.overBudgetVictimLocked("java", 2, pinned); v != nil {
		t.Fatalf("victim = %v, want none: excluding the entry being woken leaves one running under the cap", v)
	}
}

// TestAdmitLocked_FreesTheSlotUnderTheLock: the victim is already hibernating
// when admitLocked returns — before its teardown runs.
func TestAdmitLocked_FreesTheSlotUnderTheLock(t *testing.T) {
	p := hibernatePool("java", time.Hour, 1)
	installEntryLang(p, "/a", "java", &lsptest.Client{})
	a := p.lookup("/a", "java")
	p.mu.Lock()
	teardown := p.admitLocked("java", 1, nil)
	state := a.state
	p.mu.Unlock()
	if teardown == nil || state != poolHibernating {
		t.Fatalf("admission left the victim %s (teardown %v); want hibernating before the teardown runs", state, teardown != nil)
	}
	teardown()
	if a.state != poolHibernated || a.hibernatedAt.IsZero() {
		t.Fatalf("after the teardown: state %s, hibernatedAt %v", a.state, a.hibernatedAt)
	}
}

// TestAdmitLocked_BusyLanguageIsAdmittedOverItsCapAndReported: with every
// server busy the newcomer is admitted (no victim), the language is reported
// over its cap while it runs over it, and no longer once its servers stop.
func TestAdmitLocked_BusyLanguageIsAdmittedOverItsCapAndReported(t *testing.T) {
	p := hibernatePool("java", time.Hour, 1)
	installEntryLang(p, "/a", "java", &lsptest.Client{})
	installEntryLang(p, "/b", "java", &lsptest.Client{})
	a, b := p.lookup("/a", "java"), p.lookup("/b", "java")
	a.lspCfg.MaxWorkspaces, b.lspCfg.MaxWorkspaces = 1, 1
	a.Client.inflight.Add(1)
	b.Client.inflight.Add(1)
	p.mu.Lock()
	teardown := p.admitLocked("java", 1, nil)
	p.mu.Unlock()
	if teardown != nil {
		t.Fatal("a busy server was chosen as the victim")
	}
	if s := p.BudgetSummary(); !strings.Contains(s, "over max_workspaces: java") {
		t.Fatalf("summary does not report the language over its cap: %q", s)
	}
	a.state, b.state = poolHibernated, poolHibernated // its servers went idle and hibernated
	if s := p.BudgetSummary(); strings.Contains(s, "over max_workspaces") {
		t.Fatalf("the over-cap report outlived the condition: %q", s)
	}
}

// TestAdmitLocked_EvictsUntilUnderTheCap: a language already over its cap sheds
// every idle server it takes to get back under, not just one.
func TestAdmitLocked_EvictsUntilUnderTheCap(t *testing.T) {
	p := hibernatePool("java", time.Hour, 2)
	for _, r := range []string{"/a", "/b", "/c"} {
		installEntryLang(p, r, "java", &lsptest.Client{})
	}
	p.mu.Lock()
	teardown := p.admitLocked("java", 2, nil)
	running := p.runningCountLocked("java", nil)
	p.mu.Unlock()
	if teardown == nil || running != 1 {
		t.Fatalf("after admitting at cap 2 with 3 running: %d still running; want 1 (room for the newcomer)", running)
	}
	teardown()
}

// TestWake_JoinsTheCap: waking a hibernated server at its language's cap
// hibernates another (here the idle one) rather than running over the cap.
func TestWake_JoinsTheCap(t *testing.T) {
	pool, ctx := fastWarmingPool(t, time.Minute)
	defer pool.Close()
	for i := range pool.langs {
		pool.langs[i].Config.MaxWorkspaces = 1
	}
	rootA, rootB := goModRoot(t), goModRoot(t)
	a, err := pool.Acquire(ctx, rootA, "go", true)
	if err != nil {
		t.Fatal(err)
	}
	pool.hibernateEntry(a)
	b, err := pool.Acquire(ctx, rootB, "go", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Acquire(ctx, rootA, "go", true); err != nil { // wakes A
		t.Fatal(err)
	}
	pool.mu.Lock()
	aState := a.state
	pool.mu.Unlock()
	if !aState.running() {
		t.Fatalf("after the wake: A %s, want running", aState)
	}
	waitUntil(t, 5*time.Second, "B was not hibernated (its teardown never ran)", func() bool {
		pool.mu.Lock()
		defer pool.mu.Unlock()
		return b.state == poolHibernated
	})
	pool.mu.Lock()
	reset := a.hibernatedAt.IsZero() && !a.trimmed
	pool.mu.Unlock()
	if !reset {
		t.Fatal("waking A did not reset its hibernation record")
	}
}

// TestStart_JoinsTheCap: starting a new server at the cap hibernates an idle
// one, and its teardown runs.
func TestStart_JoinsTheCap(t *testing.T) {
	pool, ctx := fastWarmingPool(t, time.Minute)
	defer pool.Close()
	for i := range pool.langs {
		pool.langs[i].Config.MaxWorkspaces = 1
	}
	a, err := pool.Acquire(ctx, goModRoot(t), "go", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Acquire(ctx, goModRoot(t), "go", true); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "starting a server at the cap did not hibernate the idle one", func() bool {
		pool.mu.Lock()
		defer pool.mu.Unlock()
		return a.state == poolHibernated
	})
}

// TestJanitorTick_TrimsAndSamples pins the janitor's pool-budget duties.
func TestJanitorTick_TrimsAndSamples(t *testing.T) {
	p := hibernatePool("go", 0, 0)
	installEntryLang(p, "/free", "go", &lsptest.Client{})
	e := p.lookup("/free", "go")
	e.state, e.hibernatedAt = poolHibernated, time.Now().Add(-hibernatedTrimAfter-time.Minute)
	now := time.Now()
	p.janitorTick(now)
	if p.lookup("/free", "go") != nil {
		t.Fatal("the janitor did not trim a long-hibernated entry")
	}
	p.mu.Lock()
	sampled := p.budget.sampledAt
	p.mu.Unlock()
	if !sampled.Equal(now) {
		t.Fatal("the janitor did not sample the budget")
	}
}

func TestTrimLongHibernated(t *testing.T) {
	p := hibernatePool("go", time.Hour, 0)
	installEntryLang(p, "/free", "go", &lsptest.Client{})
	installEntryLang(p, "/leased", "go", &lsptest.Client{})
	installEntryLang(p, "/recent", "go", &lsptest.Client{})
	long := time.Now().Add(-hibernatedTrimAfter - time.Minute)
	for root, at := range map[string]time.Time{"/free": long, "/leased": long, "/recent": time.Now()} {
		e := p.lookup(root, "go")
		e.state, e.hibernatedAt = poolHibernated, at
		e.cache = cache.New(time.Minute, 10)
		e.cache.Set("k", 1, time.Minute)
	}
	p.lookup("/leased", "go").refs = 1
	p.lookup("/recent", "go").refs = 1
	p.trimLongHibernated(time.Now())
	if p.lookup("/free", "go") != nil {
		t.Fatal("a long-hibernated entry no session leases was not removed")
	}
	leased := p.lookup("/leased", "go")
	if leased == nil {
		t.Fatal("a leased entry was removed")
	}
	if _, ok := leased.cache.Get("k"); ok {
		t.Fatal("a long-hibernated leased entry kept its warm cache")
	}
	if _, ok := p.lookup("/recent", "go").cache.Get("k"); !ok {
		t.Fatal("a recently hibernated entry lost its cache")
	}
}

func TestPoolBudget_Over(t *testing.T) {
	for _, c := range []struct {
		b    poolBudget
		want bool
	}{
		{poolBudget{active: softTargetActive, rss: softTargetRSS}, false},
		{poolBudget{active: softTargetActive + 1}, true},
		{poolBudget{rss: softTargetRSS + 1}, true},
	} {
		if got := c.b.over(); got != c.want {
			t.Errorf("%+v.over() = %v, want %v", c.b, got, c.want)
		}
	}
}

func TestSampleBudget_CountsActiveServers(t *testing.T) {
	pool, ctx := fastWarmingPool(t, time.Minute)
	defer pool.Close()
	if _, err := pool.Acquire(ctx, goModRoot(t), "go", true); err != nil {
		t.Fatal(err)
	}
	pool.sampleBudget(time.Now())
	pool.mu.Lock()
	b := pool.budget
	pool.mu.Unlock()
	if b.active != 1 || b.rss == 0 || b.sampledAt.IsZero() {
		t.Fatalf("budget sample = %+v, want one active server and a positive RSS estimate", b)
	}
	if s := pool.BudgetSummary(); !strings.Contains(s, "1 active") || !strings.Contains(s, "est. RSS") {
		t.Fatalf("summary = %q", s)
	}
}

func TestDefaults_EveryLanguageHibernatesWhenIdle(t *testing.T) {
	for name, l := range config.Defaults().LSP {
		if l.IdleTimeout.Duration <= 0 {
			t.Errorf("%s has no default idle timeout", name)
		}
	}
	if got := config.Defaults().LSP["java"].IdleTimeout.Duration; got != 20*time.Minute {
		t.Errorf("java idle timeout = %v, want its own 20m kept", got)
	}
	if got := config.Defaults().LSP["go"].IdleTimeout.Duration; got != 30*time.Minute {
		t.Errorf("go idle timeout = %v, want the 30m default", got)
	}
}

func waitUntil(t *testing.T, within time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestLSPStatusReport_CarriesRefsCallsAndOverCap(t *testing.T) {
	p := hibernatePool("java", time.Hour, 1)
	installEntryLang(p, "/a", "java", &lsptest.Client{})
	a := p.lookup("/a", "java")
	a.refs = 2
	a.Client.inflight.Add(1)
	installEntryLang(p, "/b", "java", &lsptest.Client{}) // two running against a cap of 1
	for _, e := range []*Entry{a, p.lookup("/b", "java")} {
		e.lspCfg.MaxWorkspaces = 1
	}
	if v1 := strings.Split(strings.Split(p.StatusReport(), "\n")[0], "\t"); len(v1) != 7 {
		t.Fatalf("lsp-status (v1) rows have %d fields, want the 7 an older CLI reads", len(v1))
	}
	f := strings.Split(strings.Split(p.StatusReportV2(), "\n")[0], "\t")
	if len(f) != 11 || f[7] != "2" || f[8] != "1" || f[9] != "1" || f[10] != "-1" {
		t.Fatalf("lsp-status fields = %q, want refs 2, calls 1, over-cap 1", f)
	}
}
