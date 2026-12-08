package callphase

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestBegin_AddsUpByNameAndDropsSubMillisecond(t *testing.T) {
	ctx, r := With(context.Background())
	end := Begin(ctx, "lock_wait")
	time.Sleep(3 * time.Millisecond)
	end()
	r.Add("lock_wait", 10*time.Millisecond)
	r.Add("render", 500*time.Microsecond) // under 1 ms: left out
	r.Add("git", -time.Second)            // ignored
	got := r.Millis()
	if len(got) != 1 || got["lock_wait"] < 13 {
		t.Fatalf("Millis = %v, want only lock_wait at 13 ms or more", got)
	}
	if names := r.Names(); !slices.Equal(names, []string{"lock_wait", "render"}) {
		t.Errorf("Names = %v, want lock_wait and render (entered, however briefly), not git", names)
	}
}

func TestWithoutRecorder_IsANoOp(t *testing.T) {
	Begin(context.Background(), "x")() // must not panic
	var r *Recorder
	r.Add("x", time.Second)
	if r.Millis() != nil || From(context.Background()) != nil {
		t.Error("a nil Recorder reported something")
	}
	_, empty := With(context.Background())
	if empty.Millis() != nil {
		t.Error("an empty Recorder must report nil, so the stats row stays empty")
	}
}

func TestRecorder_ConcurrentPhases(t *testing.T) {
	ctx, r := With(context.Background())
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() { From(ctx).Add("lsp", 2*time.Millisecond) })
	}
	wg.Wait()
	if got := r.Millis()["lsp"]; got != 100 {
		t.Errorf("lsp = %d ms, want 100", got)
	}
}
