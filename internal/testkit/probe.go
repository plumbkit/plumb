package testkit

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// MutexProbe records whether a mutex was free when probed.
type MutexProbe struct{ held atomic.Bool }

// mutexProbeWindow is how long mu must stay unavailable for the probe to say
// the caller holds it. One failed TryLock is not evidence: the test's own
// concurrent acquires take mu for a moment, and catching one of them flaked
// CI. A caller that holds mu across the probed call holds it throughout.
const mutexProbeWindow = 200 * time.Millisecond

// Probe checks whether mu is free.
func (lp *MutexProbe) Probe(mu *sync.Mutex) {
	deadline := time.Now().Add(mutexProbeWindow)
	for {
		if mu.TryLock() {
			mu.Unlock()
			return
		}
		if time.Now().After(deadline) {
			lp.held.Store(true)
			return
		}
		time.Sleep(time.Millisecond)
	}
}

// hangGuard bounds a call that a regression would block for good: the work it would
// be stuck behind is released only after the call returns, or never. So it only has
// to be finite, and is long because an honest open of a real store took over two
// seconds on a loaded machine.
const hangGuard = 30 * time.Second

// Within fails the test if fn does not return within hangGuard. fn must not use t: a
// blocked fn can outlive the test, and reporting to a finished test panics the whole
// package.
func Within(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { fn(); close(done) }()
	select {
	case <-done:
	case <-time.After(hangGuard):
		t.Fatalf("%s did not return within %s: blocked", what, hangGuard)
	}
}

// Held reports whether any probe found the mutex held.
func (lp *MutexProbe) Held() bool { return lp.held.Load() }
