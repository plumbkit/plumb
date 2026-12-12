package cli

// daemon_registry_summary_test.go — what the idle reaper does with a summary pass
// that could not settle: it asks again at the next sweep, a bounded number of times,
// and an eviction waits for it, since there is no pass after one.

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/session"
)

// idleSession registers a session whose file says it was last seen two minutes ago,
// so a sweep with a one-minute threshold finds it idle.
func idleSession(t *testing.T) string {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	id, err := registerID(session.Info{Name: "retry-test", DaemonVersion: "test"})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	dir, err := session.Dir()
	if err != nil {
		t.Fatalf("session.Dir: %v", err)
	}
	old := time.Now().Add(-2 * time.Minute)
	if err := os.Chtimes(filepath.Join(dir, id+".json"), old, old); err != nil {
		t.Fatalf("age session: %v", err)
	}
	return id
}

// scriptedSummary is a summary pass that settles on its nth run.
type scriptedSummary struct {
	runs     atomic.Int32
	settleOn int32
}

func (s *scriptedSummary) run() bool { return s.runs.Add(1) >= s.settleOn }

// passResult is what the registry holds for the session once a pass has been dealt
// with: the number of passes that did not settle, and whether the spell is marked
// summarised, which is how a sweep knows to leave it alone.
func (r *connRegistry) passResult(id string) (tries int, marked bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, marked = r.summarisedAt[id]
	return r.summaryTries[id], marked
}

// awaitPass waits until the nth pass has run and been dealt with: unsettled, with
// the spell open again for the next sweep, or over, with it marked summarised.
func awaitPass(t *testing.T, reg *connRegistry, id string, sum *scriptedSummary, n int32, over bool) {
	t.Helper()
	deadline := time.After(episodicWaitDeadline)
	for {
		tries, marked := reg.passResult(id)
		if sum.runs.Load() == n && marked == over && (over || tries == int(n)) {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("after %d passes the registry holds %d unsettled and marked=%v, want over=%v", sum.runs.Load(), tries, marked, over)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// A pass that could not read something it needed is not the spell's summary: the
// next sweep runs it again, until one settles, and then no sweep does.
func TestSummariseIdle_RunsAPassThatDidNotSettleAgain(t *testing.T) {
	id := idleSession(t)
	sum := &scriptedSummary{settleOn: 2}
	reg := newConnRegistry()
	reg.add(id, connHandle{summarise: sum.run})

	reg.summariseIdle(time.Minute)
	awaitPass(t, reg, id, sum, 1, false)
	reg.summariseIdle(time.Minute)
	awaitPass(t, reg, id, sum, 2, true)

	reg.summariseIdle(time.Minute)
	time.Sleep(100 * time.Millisecond)
	if n := sum.runs.Load(); n != 2 {
		t.Errorf("a settled spell was run again: %d passes, want 2", n)
	}
}

// What cannot be read may never be: after summaryAttempts passes the reaper stops
// asking, so a persistent failure is not a pass at every sweep for as long as the
// session sits idle.
func TestSummariseIdle_GivesUpAfterTheAttempts(t *testing.T) {
	id := idleSession(t)
	sum := &scriptedSummary{settleOn: 1 << 20}
	reg := newConnRegistry()
	reg.add(id, connHandle{summarise: sum.run})

	for n := int32(1); n <= summaryAttempts; n++ {
		reg.summariseIdle(time.Minute)
		awaitPass(t, reg, id, sum, n, n == summaryAttempts)
	}
	reg.summariseIdle(time.Minute)
	time.Sleep(100 * time.Millisecond)
	if n := sum.runs.Load(); n != summaryAttempts {
		t.Errorf("%d passes, want %d and then no more", n, summaryAttempts)
	}
}

// An eviction has no later pass, so it does not cancel the session until its summary
// has settled: the next sweep, which still finds the session, runs it again.
func TestEvictIdle_WaitsForTheSummaryToSettleBeforeCancelling(t *testing.T) {
	id := idleSession(t)
	sum := &scriptedSummary{settleOn: 2}
	var cancelled atomic.Int32
	reg := newConnRegistry()
	reg.add(id, connHandle{summarise: sum.run, cancel: func() { cancelled.Add(1) }})

	reg.evictIdle(time.Minute)
	awaitPass(t, reg, id, sum, 1, false)
	if n := cancelled.Load(); n != 0 {
		t.Fatalf("the session was cancelled after a summary that did not settle (%d times)", n)
	}

	reg.evictIdle(time.Minute)
	awaitPass(t, reg, id, sum, 2, true)
	deadline := time.After(episodicWaitDeadline)
	for cancelled.Load() == 0 {
		select {
		case <-deadline:
			t.Fatal("the session was not cancelled once its summary settled")
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// A summary that never settles does not keep a session from being evicted for good.
func TestEvictIdle_StopsWaitingForASummaryThatNeverSettles(t *testing.T) {
	id := idleSession(t)
	sum := &scriptedSummary{settleOn: 1 << 20}
	var cancelled atomic.Int32
	reg := newConnRegistry()
	reg.add(id, connHandle{summarise: sum.run, cancel: func() { cancelled.Add(1) }})

	for n := int32(1); n < summaryAttempts; n++ {
		reg.evictIdle(time.Minute)
		awaitPass(t, reg, id, sum, n, false)
		if c := cancelled.Load(); c != 0 {
			t.Fatalf("the session was cancelled after %d of %d attempts", n, summaryAttempts)
		}
	}
	reg.evictIdle(time.Minute)
	deadline := time.After(episodicWaitDeadline)
	for cancelled.Load() == 0 {
		select {
		case <-deadline:
			t.Fatalf("the session was still not cancelled after %d attempts", sum.runs.Load())
		case <-time.After(5 * time.Millisecond):
		}
	}
}
