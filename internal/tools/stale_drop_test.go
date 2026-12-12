package tools

// stale_drop_test.go — a plumb write the history writer dropped leaves no row, so a
// refusal whose chain ends short of the current content must not read that as an
// editor or formatter having changed the file. Driven by a fake history, like
// stale_attrib_test.go; the end-to-end version with a real overflowing writer is in
// internal/cli/conn_stale_attribution_gaps_test.go.

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/history"
)

// A read restored after a restart has no recorded time, so its held time falls back
// to the file's mtime. An mtime ahead of the clock must count as unknown, or a drop
// made after the real read would compare as before it and the cause would say the
// change came from outside plumb.
func TestHeldSince(t *testing.T) {
	now := time.Now()
	at := now.Add(-time.Minute)
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)
	cases := []struct {
		name string
		e    readEntry
		want time.Time
	}{
		{"recorded read wins over mtime", readEntry{mtime: past, at: at}, at},
		{"restored read falls back to a past mtime", readEntry{mtime: past}, past},
		{"restored read with a future mtime is unknown", readEntry{mtime: future}, time.Time{}},
		{"recorded read wins over a future mtime", readEntry{mtime: future, at: at}, at},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.e.heldSince(); !got.Equal(tc.want) {
				t.Errorf("heldSince() = %v, want %v", got, tc.want)
			}
		})
	}
	if !lossMayHideWrite(now, readEntry{mtime: future}.heldSince()) {
		t.Error("a drop after a read held under a future mtime must be treated as possibly hiding a write")
	}
}

func TestLossMayHideWrite(t *testing.T) {
	held := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name         string
		dropped, hld time.Time
		want         bool
	}{
		{"never dropped", time.Time{}, held, false},
		{"never dropped, read time unknown", time.Time{}, time.Time{}, false},
		{"dropped, read time unknown", held.Add(-time.Hour), time.Time{}, true},
		{"dropped well before the read", held.Add(-time.Second), held, false},
		{"dropped just past the clock slack before the read", held.Add(-historyClockSlack - time.Millisecond), held, false},
		{"dropped exactly the clock slack before the read", held.Add(-historyClockSlack), held, true},
		{"dropped within the slack of the read", held.Add(-historyClockSlack / 2), held, true},
		{"dropped at the instant of the read", held, held, true},
		{"dropped after the read", held.Add(time.Second), held, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := lossMayHideWrite(tc.dropped, tc.hld); got != tc.want {
				t.Errorf("lossMayHideWrite(%v, %v) = %v, want %v", tc.dropped, tc.hld, got, tc.want)
			}
		})
	}
}

// dropRig is a file the caller read and something then changed behind its back.
type dropRig struct {
	deps  WriteDeps
	path  string
	mtime string
	asked atomic.Int32 // how many times the coverage was asked for
}

// newDropRig reads a file, then changes it. With peer, the history holds the peer's
// write (a chain that reaches the caller's read); without, it is complete and empty,
// the shape of a change nothing recorded.
func newDropRig(t *testing.T, peer bool, dropped time.Time) *dropRig {
	t.Helper()
	ws, path := newAttribFile(t, "alpha\nbeta\n")
	h := &fakeWriterLog{ok: true}
	r := &dropRig{deps: attribDeps(ws, h.fn), path: path}
	var s1 string
	r.mtime, s1 = readAs(t, r.deps, path)
	s2 := writeAsPeer(t, path, "alpha (changed)\nbeta\n")
	if peer {
		h.rows = []Writer{{Seq: 9, Name: "otter-7", AtUnix: time.Now().UnixMilli(), BeforeSHA: s1, AfterSHA: s2}}
	}
	r.deps.CoverageFn = func(context.Context, string) (history.Coverage, bool) {
		r.asked.Add(1)
		return history.Coverage{Started: time.Now().Add(-24 * time.Hour), LastDrop: dropped}, true
	}
	return r
}

func (r *dropRig) refuse(t *testing.T, token map[string]any) string {
	t.Helper()
	if token == nil {
		token = map[string]any{"expected_mtime": r.mtime}
	}
	_, err := editWithToken(r.deps, r.path, "beta", "gamma", token)
	if err == nil {
		t.Fatal("the stale edit must be refused")
	}
	return err.Error()
}

func TestStaleAttribution_DroppedWriteIsUnknownNotOutside(t *testing.T) {
	const droppedUnknown = "cause: unknown (history dropped a write)"

	t.Run("a drop after the read: the missing write may be the one that was dropped", func(t *testing.T) {
		r := newDropRig(t, false, time.Now().Add(time.Second))
		got := r.refuse(t, nil)
		if !strings.Contains(got, droppedUnknown) || strings.Contains(got, "outside plumb") {
			t.Errorf("a drop since the read is unknown, not outside plumb: %s", got)
		}
		if r.asked.Load() != 1 {
			t.Errorf("the coverage was asked %d times, want once", r.asked.Load())
		}
	})
	t.Run("control: no drop at all is outside plumb", func(t *testing.T) {
		got := newDropRig(t, false, time.Time{}).refuse(t, nil)
		if !strings.Contains(got, "cause: outside plumb") || strings.Contains(got, "unknown") {
			t.Errorf("a complete history with no drop is outside plumb: %s", got)
		}
	})
	t.Run("control: a drop before the read lost a write the read already contains", func(t *testing.T) {
		got := newDropRig(t, false, time.Now().Add(-time.Hour)).refuse(t, nil)
		if !strings.Contains(got, "cause: outside plumb") || strings.Contains(got, "unknown") {
			t.Errorf("a drop before the read is not in play: %s", got)
		}
	})
	t.Run("a drop with the read time unknown is unknown", func(t *testing.T) {
		// The sha names a version this session never read, so nothing says when the
		// caller held it and no drop can be ruled out.
		token := map[string]any{"expected_sha": strings.Repeat("ab", 32)}
		got := newDropRig(t, false, time.Now().Add(-time.Hour)).refuse(t, token)
		if !strings.Contains(got, droppedUnknown) {
			t.Errorf("a drop cannot be ruled out without a read time: %s", got)
		}
		// With no drop the read time still matters: history began a day ago, but a
		// version held at an unknown time may predate it (stale_coverage_test.go).
		got = newDropRig(t, false, time.Time{}).refuse(t, token)
		if !strings.Contains(got, "cause: unknown (your read time is not recorded)") {
			t.Errorf("no drop, but an unknown read time cannot be ruled out either: %s", got)
		}
	})
	t.Run("a recorded peer write stands over a drop, and the drop is never asked", func(t *testing.T) {
		r := newDropRig(t, true, time.Now().Add(time.Second))
		got := r.refuse(t, nil)
		if !strings.Contains(got, "cause: peer") || !strings.Contains(got, "otter-7") {
			t.Errorf("a chain that reaches the read is positive evidence: %s", got)
		}
		if r.asked.Load() != 0 {
			t.Errorf("only an outside verdict needs the coverage, but it was asked %d times", r.asked.Load())
		}
	})

	cannotVouch := []struct {
		name   string
		hook   CoverageFn
		panics bool
	}{
		{"an unwired hook", nil, false},
		{"a hook that cannot read", func(context.Context, string) (history.Coverage, bool) { return history.Coverage{}, false }, false},
		{"a hook that panics", func(context.Context, string) (history.Coverage, bool) { panic("history exploded") }, true},
	}
	for _, tc := range cannotVouch {
		t.Run(tc.name+" cannot vouch", func(t *testing.T) {
			logs := captureSlog(t)
			r := newDropRig(t, false, time.Time{})
			r.deps.CoverageFn = tc.hook
			got := r.refuse(t, nil)
			if !strings.Contains(got, "cause: unknown (history unavailable)") || strings.Contains(got, "outside plumb") {
				t.Errorf("unknown, never outside plumb: %s", got)
			}
			// Positive control for the quiet cases: a real panic is logged.
			if logged := strings.Contains(logs.String(), "panicked"); logged != tc.panics {
				t.Errorf("panic logged = %v, want %v: %q", logged, tc.panics, logs.String())
			}
		})
	}
}
