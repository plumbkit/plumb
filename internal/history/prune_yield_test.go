package history

// prune_yield_test.go — between two chunks a prune lets go of the lock for a moment
// (pruneYield), so the daemon's writer, which retries on a growing sleep, can take it
// instead of being told it is busy by a prune that starts its next chunk at once. The
// tests replace the sleep (pruneHooks.sleep) to see when and for how long a prune
// yields, and what it does when cancelled while it does.

import (
	"context"
	"errors"
	"testing"
	"time"
)

// rows is how many changes the rig's history.db holds.
func (r *pruneRig) rows() int {
	r.t.Helper()
	var n int
	if err := r.writer.QueryRow(`SELECT COUNT(*) FROM changes`).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

// A prune yields once between each pair of chunks and not after the last, for
// pruneYield, and with the lock free: a writer commits during the yield. A yield taken
// before a chunk's commit would leave the writer refused, so the writer landing here is
// what places it.
func TestPruneYieldsBetweenChunksWithTheLockFree(t *testing.T) {
	if pruneYield <= 0 || pruneYield > 50*time.Millisecond {
		t.Fatalf("pruneYield = %v, want a few milliseconds: none is no yield, and a long one stalls a prune", pruneYield)
	}
	rig := newPruneRig(t, 120) // chunks of 50: 50 + 50 + whatever is left
	if _, err := rig.writer.Exec(`PRAGMA busy_timeout = 20`); err != nil {
		t.Fatal(err)
	}
	var yields []time.Duration
	var refused []error
	hooks := pruneHooks{sleep: func(_ context.Context, d time.Duration) error {
		yields = append(yields, d)
		if _, err := rig.tryLand(); err != nil {
			refused = append(refused, err)
		}
		return nil
	}}
	res, err := pruneWith(t.Context(), rig.prune, time.UnixMilli(pruneCutoff), "", 50, hooks)
	if err != nil {
		t.Fatal(err)
	}
	if len(yields) != 2 {
		t.Fatalf("yielded %d times, want 2: once between each pair of the three chunks, and none after the last", len(yields))
	}
	for i, d := range yields {
		if d != pruneYield {
			t.Errorf("yield %d was %v, want pruneYield (%v)", i, d, pruneYield)
		}
	}
	if len(refused) != 0 {
		t.Errorf("a writer was refused during the yield: %v", refused)
	}
	// Control: each row landed in a yield was in scope of the chunk after it, so the
	// prune ran on past the yields and took them, rather than stopping at one.
	if want := int64(120 + len(yields)); res.Changes != want || rig.rows() != 0 {
		t.Errorf("removed %d, %d left; want %d removed (the 120 seeded and %d landed in the yields) and none left",
			res.Changes, rig.rows(), want, len(yields))
	}
}

// Cancelling while the prune yields stops it there. What it deleted was marked in the
// same transactions that deleted it, so the stopped prune is marked exactly as far as
// it got, and what it did not reach is still there.
func TestPruneStopsWhenCancelledDuringTheYield(t *testing.T) {
	rig := newPruneRig(t, 120) // chunks of 50
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var yields int
	hooks := pruneHooks{sleep: func(ctx context.Context, _ time.Duration) error {
		yields++
		cancel() // the cancel arrives while the prune is yielding
		<-ctx.Done()
		return ctx.Err()
	}}
	res, err := pruneWith(ctx, rig.prune, time.UnixMilli(pruneCutoff), "", 50, hooks)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if yields != 1 {
		t.Errorf("yielded %d times, want 1: a cancelled prune must not go on to the next chunk", yields)
	}
	if res.Changes != 50 || rig.rows() != 70 {
		t.Errorf("removed %d with %d left, want the first chunk only: 50 removed, 70 left", res.Changes, rig.rows())
	}
	if got := rig.watermark(); got != 50 {
		t.Errorf("PrunedThrough = %d, want 50, the newest row the first chunk deleted", got)
	}
}

// A prune that is already cancelled when it begins deletes nothing and marks nothing.
func TestPruneCancelledBeforeItBeginsDoesNothing(t *testing.T) {
	rig := newPruneRig(t, 120)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	res, err := pruneWith(ctx, rig.prune, time.UnixMilli(pruneCutoff), "", 50, pruneHooks{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if pt := coverageOf(t, rig.path, pruneRigRoot).PrunedThrough; res.Changes != 0 || rig.rows() != 120 || !pt.IsZero() {
		t.Errorf("removed %d, %d left, PrunedThrough %v; want nothing touched and no watermark", res.Changes, rig.rows(), pt)
	}
}

// sleepCtx waits out its duration, and stops at once when its context is cancelled
// instead of waiting for it.
func TestSleepCtx(t *testing.T) {
	t.Run("waits the whole duration", func(t *testing.T) {
		const d = 3 * time.Millisecond
		start := time.Now()
		if err := sleepCtx(t.Context(), d); err != nil {
			t.Fatal(err)
		}
		if got := time.Since(start); got < d {
			t.Errorf("returned after %v, want at least %v", got, d)
		}
	})
	t.Run("stops when cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- sleepCtx(ctx, time.Hour) }()
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v, want context.Canceled", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("sleepCtx went on sleeping after its context was cancelled")
		}
	})
}
