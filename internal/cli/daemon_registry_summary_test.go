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
	ageSession(t, id, 2*time.Minute)
	return id
}

// ageSession sets when session id was last seen to by ago, as a call to it would
// have left it.
func ageSession(t *testing.T, id string, by time.Duration) {
	t.Helper()
	dir, err := session.Dir()
	if err != nil {
		t.Fatalf("session.Dir: %v", err)
	}
	seen := time.Now().Add(-by)
	if err := os.Chtimes(filepath.Join(dir, id+".json"), seen, seen); err != nil {
		t.Fatalf("age session: %v", err)
	}
}

// scriptedSummary is a summary pass that settles on its nth run.
type scriptedSummary struct {
	runs     atomic.Int32
	settleOn int32
}

func (s *scriptedSummary) run() bool { return s.runs.Add(1) >= s.settleOn }

// passResult is what the registry holds for the session once a pass has been dealt
// with: the number of passes of the spell that did not settle, and whether the spell
// is marked summarised, which is how a sweep knows to leave it alone.
func (r *connRegistry) passResult(id string) (tries int, marked bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, marked = r.summarisedAt[id]
	return r.summaryTries[id].n, marked
}

// awaitPass waits until the nth pass has run and been dealt with: unsettled, with
// the spell open again for the next sweep, or over, with it marked summarised and no
// count kept.
func awaitPass(t *testing.T, reg *connRegistry, id string, sum *scriptedSummary, n int32, over bool) {
	t.Helper()
	tries := int(n)
	if over {
		tries = 0
	}
	awaitSpell(t, reg, id, sum, n, tries, over)
}

// awaitSpell waits until the registry holds, once sum has run runs passes in all,
// tries passes of the spell in hand that did not settle, and the spell marked or not.
func awaitSpell(t *testing.T, reg *connRegistry, id string, sum *scriptedSummary, runs int32, tries int, marked bool) {
	t.Helper()
	deadline := time.After(episodicWaitDeadline)
	for {
		gotTries, gotMarked := reg.passResult(id)
		if sum.runs.Load() == runs && gotTries == tries && gotMarked == marked {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("after %d passes the registry holds %d unsettled and marked=%v, want %d passes, %d unsettled, marked=%v",
				sum.runs.Load(), gotTries, gotMarked, runs, tries, marked)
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

// A session that was active again starts its next idle spell with every attempt
// still to spend: the passes that did not settle in the last are not held against
// it, or its first would be taken for its last.
func TestSummariseIdle_ANewSpellStartsItsAttemptsAfresh(t *testing.T) {
	id := idleSession(t)
	sum := &scriptedSummary{settleOn: 1 << 20}
	reg := newConnRegistry()
	reg.add(id, connHandle{summarise: sum.run})

	for n := int32(1); n < summaryAttempts; n++ { // every attempt but the last, in one spell
		reg.summariseIdle(time.Minute)
		awaitPass(t, reg, id, sum, n, false)
	}
	ageSession(t, id, 90*time.Second) // active again, then idle again: a spell of its own
	reg.summariseIdle(time.Minute)
	awaitSpell(t, reg, id, sum, summaryAttempts, 1, false)
}

// A session removed while its pass runs leaves no count behind when the pass then
// does not settle: there is no spell left to count, and a count written now would
// stay for as long as the daemon runs.
func TestSummariseSpell_ARemovedSessionLeavesNoCount(t *testing.T) {
	for _, tc := range []struct {
		name     string
		remove   bool
		wantOver bool
		wantN    int
	}{
		{"the control: the session is still registered", false, false, 1},
		{"the session was removed while the pass ran", true, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := newConnRegistry()
			const id = "removed-test"
			reg.add(id, connHandle{})
			started, release := make(chan struct{}), make(chan struct{})
			result := make(chan bool, 1)
			go func() {
				result <- reg.summariseSpell(id, time.Now(), func() bool {
					close(started)
					<-release
					return false // could not read something it needed
				})
			}()
			select {
			case <-started:
			case <-time.After(episodicWaitDeadline):
				t.Fatal("the pass did not start")
			}
			if tc.remove {
				reg.remove(id)
			}
			close(release)
			var over bool
			select {
			case over = <-result:
			case <-time.After(episodicWaitDeadline):
				t.Fatal("the pass did not finish")
			}
			if over != tc.wantOver {
				t.Errorf("the spell is over = %v, want %v", over, tc.wantOver)
			}
			if n, _ := reg.passResult(id); n != tc.wantN {
				t.Errorf("the registry holds %d unsettled passes, want %d", n, tc.wantN)
			}
		})
	}
}

// An eviction waits only for a pass its own sweep starts. A spell the idle sweep has
// already started is its pass's to finish, and the session is cancelled at once, not
// when the pass returns.
func TestEvictIdle_DoesNotWaitForAPassTheIdleSweepStarted(t *testing.T) {
	id := idleSession(t)
	started, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	var cancelled atomic.Int32
	reg := newConnRegistry()
	reg.add(id, connHandle{
		summarise: func() bool { close(started); <-release; return true },
		cancel:    func() { cancelled.Add(1) },
	})

	reg.summariseIdle(time.Minute)
	select {
	case <-started:
	case <-time.After(episodicWaitDeadline):
		t.Fatal("the idle sweep's pass did not start")
	}
	reg.evictIdle(time.Minute)
	if n := cancelled.Load(); n != 1 {
		t.Errorf("the session was cancelled %d times while the idle sweep's pass still ran, want once, at once", n)
	}
}

// An eviction has no later pass, so it does not cancel the session until its summary
// has settled: the next sweep, which still finds the session, runs it again.
// (When its own sweep starts that summary: see
// TestEvictIdle_DoesNotWaitForAPassTheIdleSweepStarted.)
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
