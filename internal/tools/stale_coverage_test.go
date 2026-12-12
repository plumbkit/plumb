package tools

// stale_coverage_test.go — a chain with no row for the change is "outside plumb" only
// if history was recording when the change was made and has lost nothing since: a
// plumb write made before history began, or one a prune removed, looks exactly like
// an editor's. Driven by a fake coverage, like stale_drop_test.go; the end-to-end
// version with a real history.db and a real prune is in
// internal/cli/conn_stale_attribution_marks_test.go.

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/history"
)

func TestHistoryGap(t *testing.T) {
	held := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	began := history.Coverage{Started: held.Add(-day)}
	with := func(c history.Coverage, f func(*history.Coverage)) history.Coverage { f(&c); return c }

	cases := []struct {
		name string
		cov  history.Coverage
		held time.Time
		want string
	}{
		{"recorded since before the read, nothing lost", began, held, ""},
		{"no start recorded vouches for nothing", history.Coverage{}, held, "history unavailable"},
		{"no start recorded, whatever else is known", history.Coverage{PrunedThrough: held.Add(-day)}, held, "history unavailable"},

		{"history began after the read", history.Coverage{Started: held.Add(time.Hour)}, held, "history begins after your read"},
		{"history began a moment after the read", history.Coverage{Started: held.Add(time.Second)}, held, "history begins after your read"},
		{"history began at the instant of the read", history.Coverage{Started: held}, held, "history begins after your read"},
		{"history began within the clock slack before the read", history.Coverage{Started: held.Add(-historyClockSlack / 2)}, held, "history begins after your read"},
		{"history began a whole slack before the read", history.Coverage{Started: held.Add(-historyClockSlack)}, held, ""},

		{"a prune after the read", with(began, func(c *history.Coverage) { c.PrunedThrough = held.Add(time.Minute) }), held, "history pruned"},
		{"a prune at the instant of the read", with(began, func(c *history.Coverage) { c.PrunedThrough = held }), held, "history pruned"},
		{"a prune before the read", with(began, func(c *history.Coverage) { c.PrunedThrough = held.Add(-time.Minute) }), held, ""},
		{"no prune", with(began, func(c *history.Coverage) { c.PrunedThrough = time.Time{} }), held, ""},

		{"a drop after the read", with(began, func(c *history.Coverage) { c.LastDrop = held.Add(time.Minute) }), held, "history dropped a write"},
		{"a drop before the read", with(began, func(c *history.Coverage) { c.LastDrop = held.Add(-time.Minute) }), held, ""},

		{"a prune is named before a drop", with(began, func(c *history.Coverage) {
			c.PrunedThrough, c.LastDrop = held.Add(time.Minute), held.Add(time.Minute)
		}), held, "history pruned"},
		{"a loss is named before a late start", with(history.Coverage{Started: held.Add(time.Hour)}, func(c *history.Coverage) {
			c.PrunedThrough = held.Add(time.Minute)
		}), held, "history pruned"},

		{"read time unknown, nothing lost", began, time.Time{}, "your read time is not recorded"},
		{"read time unknown, a prune", with(began, func(c *history.Coverage) { c.PrunedThrough = held }), time.Time{}, "history pruned"},
		{"read time unknown, a drop", with(began, func(c *history.Coverage) { c.LastDrop = held }), time.Time{}, "history dropped a write"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := historyGap(tc.cov, tc.held); got != tc.want {
				t.Errorf("historyGap(%+v, %v) = %q, want %q", tc.cov, tc.held, got, tc.want)
			}
		})
	}
}

// coverageRig is a file the caller read and something then changed behind its back,
// with a history whose coverage the test chooses and which records the path asked.
type coverageRig struct {
	*dropRig
	mu    sync.Mutex
	asked []string
}

// newCoverageRig is newDropRig (a chain with no row for the change) over the given
// coverage.
func newCoverageRig(t *testing.T, cov history.Coverage) *coverageRig {
	t.Helper()
	r := &coverageRig{dropRig: newDropRig(t, false, time.Time{})}
	r.deps.CoverageFn = func(_ context.Context, path string) (history.Coverage, bool) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.asked = append(r.asked, path)
		return cov, true
	}
	return r
}

func TestStaleAttribution_OutsideNeedsHistoryThatWasRecording(t *testing.T) {
	now := time.Now()
	cause := func(t *testing.T, cov history.Coverage) string {
		t.Helper()
		r := newCoverageRig(t, cov)
		got := r.refuse(t, nil)
		if len(r.asked) != 1 || r.asked[0] != r.path {
			t.Errorf("coverage was asked for %v, want the refused file %q once", r.asked, r.path)
		}
		return got
	}

	t.Run("history that began after the read is unknown, not outside plumb", func(t *testing.T) {
		got := cause(t, history.Coverage{Started: now.Add(time.Hour)})
		if !strings.Contains(got, "cause: unknown (history begins after your read)") || strings.Contains(got, "outside plumb") {
			t.Errorf("a change before history began is unknown: %s", got)
		}
	})
	t.Run("a prune after the read is unknown, not outside plumb", func(t *testing.T) {
		got := cause(t, history.Coverage{Started: now.Add(-24 * time.Hour), PrunedThrough: now.Add(time.Hour)})
		if !strings.Contains(got, "cause: unknown (history pruned)") || strings.Contains(got, "outside plumb") {
			t.Errorf("a pruned history is unknown: %s", got)
		}
	})
	t.Run("a start with no recorded time vouches for nothing", func(t *testing.T) {
		got := cause(t, history.Coverage{})
		if !strings.Contains(got, "cause: unknown (history unavailable)") || strings.Contains(got, "outside plumb") {
			t.Errorf("a history with no start mark cannot say it was recording: %s", got)
		}
	})
	t.Run("control: history recording since before the read, with a prune from before it", func(t *testing.T) {
		got := cause(t, history.Coverage{Started: now.Add(-24 * time.Hour), PrunedThrough: now.Add(-time.Hour)})
		if !strings.Contains(got, "cause: outside plumb") || strings.Contains(got, "unknown") {
			t.Errorf("a complete history is outside plumb: %s", got)
		}
	})
}

// The start and the prune only matter to a verdict that would have been "outside
// plumb". A chain that reaches the caller's read names the writer however late
// history began or however much was pruned, and coverage is never asked for.
func TestStaleAttribution_ARecordedPeerWriteStandsOverTheMarks(t *testing.T) {
	r := newDropRig(t, true, time.Time{})
	calls := 0
	r.deps.CoverageFn = func(context.Context, string) (history.Coverage, bool) {
		calls++
		return history.Coverage{Started: time.Now().Add(time.Hour), PrunedThrough: time.Now().Add(time.Hour)}, true
	}
	got := r.refuse(t, nil)
	if !strings.Contains(got, "cause: peer") || !strings.Contains(got, "otter-7") || strings.Contains(got, "unknown") {
		t.Errorf("the first peer write after history began names the peer: %s", got)
	}
	if calls != 0 {
		t.Errorf("a reached chain needs no coverage, but it was asked %d times", calls)
	}
}
