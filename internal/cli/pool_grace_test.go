package cli

import (
	"testing"
	"time"
)

// TestPool_GraceCountsFromTheLastCallWhenItsReArmIsLate is PLAN-571, the macOS
// CI flake in TestPool_GraceCountsFromTheLastCall: a call's end re-arms the
// idle teardown on a goroutine of its own (onIdle), and a starved scheduler can
// leave the release's teardown to fire first. The teardown itself must count
// the grace from the last call, so the server still stays a full grace after
// it. The re-arm is held back for good here, which makes that race certain.
// (Whether it is what failed on CI is not proven: an oversleeping test
// goroutine fits the same symptom, so that test's margins are widened too.)
func TestPool_GraceCountsFromTheLastCallWhenItsReArmIsLate(t *testing.T) {
	const grace = 2 * time.Second
	pool, ctx := fastWarmingPool(t, grace)
	defer pool.close()
	const root = "/tmp/plumb-lease-late-rearm"

	e, err := pool.acquireLang(ctx, root, "go", true)
	if err != nil {
		t.Fatalf("pinned acquire: %v", err)
	}
	_, done, err := pool.acquireCall(ctx, root, "go")
	if err != nil {
		t.Fatalf("acquireCall: %v", err)
	}
	e.proxy.onIdle = func() {} // the call's own re-arm never comes
	released := time.Now()
	pool.release(root, "go") // arms a teardown for released+grace
	time.Sleep(time.Second)
	done() // the call ends inside the release's grace; its own runs to ~3000 ms

	// Look between the two: the release's grace has expired, the call's has
	// not, with 500 ms of margin on each side.
	time.Sleep(time.Until(released.Add(grace + 500*time.Millisecond)))
	if pool.lookup(root, "go") == nil {
		t.Fatal("reaped on the release's clock, although a call ended after the release")
	}
	// And the deferred teardown still comes, a grace after the call (~3000 ms),
	// not a whole grace after the release's timer fired (~4000 ms).
	waitEntryGone(t, pool, root, time.Until(released.Add(grace+1700*time.Millisecond)))
}

// TestPool_GraceLeftIsBounded: no call means no grace is owed, a call one grace
// ago owes none, a recent one owes the rest, and a last call stamped in the
// future (a wall clock stepped backwards) owes none either.
func TestPool_GraceLeftIsBounded(t *testing.T) {
	const grace = time.Minute
	pool := &workspacePool{idleGrace: grace}
	e := &poolEntry{proxy: &clientProxy{}}
	if got := pool.graceLeft(e); got != 0 {
		t.Errorf("never used: graceLeft = %v, want 0", got)
	}
	for _, tc := range []struct {
		name     string
		ago      time.Duration
		min, max time.Duration
	}{
		{"a grace ago", grace + time.Second, -2 * time.Second, 0},
		{"just now", time.Second, grace - 5*time.Second, grace - time.Second},
		{"in the future", -10 * grace, 0, 0},
	} {
		e.proxy.lastUsed.Store(time.Now().Add(-tc.ago).UnixNano())
		if got := pool.graceLeft(e); got < tc.min || got > tc.max {
			t.Errorf("%s: graceLeft = %v, want within [%v, %v]", tc.name, got, tc.min, tc.max)
		}
	}
}
