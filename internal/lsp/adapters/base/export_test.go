package base

import (
	"context"
	"sync"
	"time"
)

// MaxUnheldDocuments is the bound on the documents the tracker keeps open for its
// own queries that nobody holds, for the tests that step past it.
const MaxUnheldDocuments = maxUnheldDocuments

// TrackerOf is the adapter's open-document tracker, which a LazyAdapter keeps private.
// It is a function, not a method, so that the adapter's exported surface stays the
// lsp.Client one (see TestLazyAdapter_ExportsExactlyTheLSPClientSurface).
func TrackerOf(a *LazyAdapter) *OpenTracker { return a.open }

// ManualTimers are the timers of a publish watch that fire when a test says so, in
// place of the clock.
type ManualTimers struct {
	mu     sync.Mutex
	timers []*manualTimer
}

type manualTimer struct {
	after   time.Duration
	f       func()
	stopped bool
	fired   bool
}

func (m *ManualTimers) timer(d time.Duration, f func()) func() bool {
	t := &manualTimer{after: d, f: f}
	m.mu.Lock()
	m.timers = append(m.timers, t)
	m.mu.Unlock()
	return func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		cancelled := !t.stopped && !t.fired
		t.stopped = true
		return cancelled
	}
}

// Armed is how many timers are running: neither fired nor stopped.
func (m *ManualTimers) Armed() int {
	return len(m.Delays())
}

// Delays are the durations the timers running now were started with.
func (m *ManualTimers) Delays() []time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []time.Duration
	for _, t := range m.timers {
		if !t.stopped && !t.fired {
			out = append(out, t.after)
		}
	}
	return out
}

// Fire runs the timers that are running now, and reports how many it ran. A timer the
// callbacks start is left for the next call.
func (m *ManualTimers) Fire() int { return m.fire(false) }

// FireStopped runs the timers that were stopped and had not run, as a timer that began
// to run as it was stopped does: time.Timer.Stop cannot recall a function already under
// way.
func (m *ManualTimers) FireStopped() int { return m.fire(true) }

func (m *ManualTimers) fire(stopped bool) int {
	m.mu.Lock()
	var due []*manualTimer
	for _, t := range m.timers {
		if !t.fired && t.stopped == stopped {
			t.fired = true
			due = append(due, t)
		}
	}
	m.mu.Unlock()
	for _, t := range due {
		t.f()
	}
	return len(due)
}

// WithManualPublishWatch is WithPublishWatch with timers the test fires.
func WithManualPublishWatch(cfg PublishWatch, m *ManualTimers) LazyOption {
	return withPublishWatch(cfg, m.timer)
}

// Resync is what the watch's timer does to uri, reported as whether it closed the
// document and opened it again.
func Resync(ctx context.Context, t *OpenTracker, uri string) bool {
	return t.resync(ctx, uri) == resyncDone
}
