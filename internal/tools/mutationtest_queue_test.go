package tools

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// shortQueue shortens the queue's limits for one test and restores them after.
func shortQueue(t *testing.T, wait time.Duration, limit int) {
	t.Helper()
	prevWait, prevMax := mutationQueueWait, mutationQueueMax
	mutationQueueWait, mutationQueueMax = wait, limit
	t.Cleanup(func() { mutationQueueWait, mutationQueueMax = prevWait, prevMax })
}

func queueLen(s *mutationSlot) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queue)
}

func waitQueueLen(t *testing.T, s *mutationSlot, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for queueLen(s) != n {
		if time.Now().After(deadline) {
			t.Fatalf("queue length is %d, want %d", queueLen(s), n)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func slotHeld(s *mutationSlot) bool {
	_, held := s.snapshot()
	return held
}

// timeoutErrorFor is the timeout a caller queued behind holder would get.
func timeoutErrorFor(t *testing.T, holder mutationHolder) error {
	t.Helper()
	s := &mutationSlot{held: true, holder: holder}
	w := &mutationWaiter{ready: make(chan struct{})}
	s.queue = []*mutationWaiter{w}
	return s.timeoutError(w, time.Minute, false)
}

// The slot goes to callers in the order they arrived, not in whatever order the
// scheduler happens to wake them: a caller that has waited longest runs first.
func TestMutationQueue_ServesCallersInArrivalOrder(t *testing.T) {
	shortQueue(t, time.Minute, 8)
	var s mutationSlot
	release, err := s.acquire(context.Background(), mutationHolder{session: "first"})
	if err != nil {
		t.Fatal(err)
	}

	const n = 5
	var mu sync.Mutex
	var order []int
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rel, err := s.acquire(context.Background(), mutationHolder{session: strconv.Itoa(i)})
			if err != nil {
				t.Errorf("caller %d: %v", i, err)
				return
			}
			mu.Lock()
			order = append(order, i)
			mu.Unlock()
			rel()
		}()
		waitQueueLen(t, &s, i+1) // arrive strictly one after another
	}
	release()
	wg.Wait()

	for i, got := range order {
		if got != i {
			t.Fatalf("callers ran in order %v, want arrival order 0..%d", order, n-1)
		}
	}
	if len(order) != n {
		t.Fatalf("only %d of %d callers ran: %v", len(order), n, order)
	}
	if slotHeld(&s) || queueLen(&s) != 0 {
		t.Errorf("the slot should be free and the line empty once everyone has run; held=%v queued=%d", slotHeld(&s), queueLen(&s))
	}
}

// A queue that let two runs mutate the tree together would trade the one guarantee
// the slot exists for for convenience. However many callers contend, one is in the
// critical section at a time.
func TestMutationQueue_NeverRunsTwoAtOnce(t *testing.T) {
	shortQueue(t, time.Minute, 64)
	var s mutationSlot
	var inside, peak atomic.Int32
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rel, err := s.acquire(context.Background(), mutationHolder{})
			if err != nil {
				t.Error(err)
				return
			}
			n := inside.Add(1)
			for {
				old := peak.Load()
				if n <= old || peak.CompareAndSwap(old, n) {
					break
				}
			}
			time.Sleep(time.Millisecond)
			inside.Add(-1)
			rel()
		}()
	}
	wg.Wait()
	if p := peak.Load(); p != 1 {
		t.Fatalf("%d runs held the slot at once, want exactly 1", p)
	}
}

// The line is bounded: a call that finds it full is turned away at once, with the
// holder named, rather than joining a wait nobody could estimate.
func TestMutationQueue_FullLineIsRefusedAtOnce(t *testing.T) {
	shortQueue(t, time.Minute, 2)
	var s mutationSlot
	release, err := s.acquire(context.Background(), mutationHolder{session: "front", step: stepTest, current: 1, mutants: 3, started: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if rel, err := s.acquire(ctx, mutationHolder{}); err == nil {
				rel()
			}
		}()
		waitQueueLen(t, &s, i+1)
	}

	start := time.Now()
	_, err = s.acquire(context.Background(), mutationHolder{})
	if err == nil {
		t.Fatal("a call past the line's limit must be refused")
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("a full line should refuse at once, took %s", took)
	}
	for _, want := range []string{"2 calls are already waiting", "front", "Nothing was run"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal is missing %q:\n%v", want, err)
		}
	}
	cancel()
	wg.Wait()
	release()
	if queueLen(&s) != 0 || slotHeld(&s) {
		t.Errorf("leftover state after the line drained: held=%v queued=%d", slotHeld(&s), queueLen(&s))
	}
}

// A caller that gives up (cancelled, or its connection closed) leaves the line
// without disturbing it, and never inherits the slot it stopped waiting for.
func TestMutationQueue_CancelledWaiterLeavesTheLine(t *testing.T) {
	shortQueue(t, time.Minute, 8)
	var s mutationSlot
	release, err := s.acquire(context.Background(), mutationHolder{session: "front"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errs := make(chan error, 1)
	go func() {
		_, err := s.acquire(ctx, mutationHolder{session: "gone"})
		errs <- err
	}()
	waitQueueLen(t, &s, 1)
	cancel()

	select {
	case err := <-errs:
		if err == nil || !strings.Contains(err.Error(), "cancelled while waiting") || !strings.Contains(err.Error(), "nothing was run") {
			t.Fatalf("a cancelled waiter should say so and that nothing ran, got: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a cancelled waiter kept waiting")
	}
	if got := queueLen(&s); got != 0 {
		t.Fatalf("the cancelled waiter is still in line (%d)", got)
	}
	if h, held := s.snapshot(); !held || h.session != "front" {
		t.Fatalf("the holder must keep the slot; held=%v holder=%+v", held, h)
	}
	release()
	if slotHeld(&s) {
		t.Error("the slot should be free once the holder is done and nobody waits")
	}
}

// The hand-over and the cancel can race: the waiter is given the slot in the instant
// it gives up. Nobody would run in it, so it must go on to the next caller, or the
// daemon's one slot would stay held for ever.
func TestMutationQueue_SlotHandedToAGivenUpWaiterMovesOn(t *testing.T) {
	var s mutationSlot
	release, err := s.acquire(context.Background(), mutationHolder{session: "front"})
	if err != nil {
		t.Fatal(err)
	}
	gone := &mutationWaiter{holder: mutationHolder{session: "gone"}, ready: make(chan struct{})}
	next := &mutationWaiter{holder: mutationHolder{session: "next"}, ready: make(chan struct{})}
	s.queue = []*mutationWaiter{gone, next}

	release() // hands the slot to gone
	select {
	case <-gone.ready:
	default:
		t.Fatal("setup: the slot should have been handed to the first waiter")
	}
	s.abandon(gone) // gone gave up in that same instant

	select {
	case <-next.ready:
	default:
		t.Fatal("the slot stopped at a waiter that gave up; the next in line never got it")
	}
	if h, held := s.snapshot(); !held || h.session != "next" {
		t.Fatalf("the slot should now be next's; held=%v holder=%+v", held, h)
	}
	s.release()
	if slotHeld(&s) {
		t.Error("the slot leaked: still held after the last caller released it")
	}
}

// The same give-up with nobody behind frees the slot rather than leaving it held.
func TestMutationQueue_SlotHandedToAGivenUpLastWaiterIsFreed(t *testing.T) {
	var s mutationSlot
	release, err := s.acquire(context.Background(), mutationHolder{})
	if err != nil {
		t.Fatal(err)
	}
	gone := &mutationWaiter{ready: make(chan struct{})}
	s.queue = []*mutationWaiter{gone}
	release()
	s.abandon(gone)
	if slotHeld(&s) {
		t.Fatal("a slot handed to a caller that then gave up must be freed")
	}
}

// A turn can arrive in the very instant the wait runs out. The caller has then been
// handed the slot, so it must take it: reporting a timeout for a turn it was given
// would drop a run that could have started, and the caller would queue again at the
// back. select chooses at random when the deadline and the hand-over are both ready,
// so each of these iterations has an even chance of reaching that branch.
func TestMutationQueue_ATurnThatArrivesAsTheWaitExpiresIsTaken(t *testing.T) {
	shortQueue(t, time.Nanosecond, 8)
	for i := range 200 {
		var s mutationSlot
		release, err := s.acquire(context.Background(), mutationHolder{session: "front"})
		if err != nil {
			t.Fatal(err)
		}
		w, immediate, err := s.enqueue(mutationHolder{session: "back"})
		if err != nil || immediate {
			t.Fatalf("setup: the second caller should have joined the line, got immediate=%v err=%v", immediate, err)
		}
		release() // hands the slot to w, and the nanosecond wait is long over

		done, err := s.await(context.Background(), w)
		if err != nil {
			t.Fatalf("iteration %d: the slot was handed over, yet the call reported: %v", i, err)
		}
		done()
		if slotHeld(&s) {
			t.Fatalf("iteration %d: the slot leaked", i)
		}
	}
}

func TestMutationHolder_ETAFollowsThePaceSoFar(t *testing.T) {
	now := time.Now()
	// Baseline compile + test done and mutant 1 (of 4) compile done: 3 steps of 10 in 6 minutes.
	h := mutationHolder{started: now.Add(-6 * time.Minute), mutants: 4, current: 1, step: stepTest}
	if got := h.stepIndex(); got != 3 {
		t.Fatalf("stepIndex = %d, want 3", got)
	}
	if got := h.etaClause(now); !strings.Contains(got, "about 14m left") {
		t.Errorf("7 steps left at 2m each should be about 14m, got %q", got)
	}
	for name, unknown := range map[string]mutationHolder{
		"preflight":  {started: now, mutants: 4, step: stepPreflight},
		"first step": {started: now, mutants: 4, step: stepCompile},
	} {
		if got := unknown.etaClause(now); got != "" {
			t.Errorf("%s: no pace to go on, so no estimate; got %q", name, got)
		}
	}
}

// slowSlotScript holds a MUTATED run's test step for a while, marking when it began.
const slowSlotScript = `if grep -q '43' "$(dirname "$0")/target.txt"; then
    touch "$(dirname "$0")/test-started"
    sleep 1
fi
exit 0`

// A second mutation_test call used to be refused; it now waits, and says why.
func TestMutationTest_SecondCallWaitsItsTurn(t *testing.T) {
	front := newMutationEnv(t, "answer = 42\n")
	front.installScript(t, front.testScript, slowSlotScript)
	front.commitAll(t)
	back := newMutationEnv(t, "answer = 42\n")
	back.commitAll(t)
	shortQueue(t, time.Minute, 8)
	prev := mutationHeartbeat
	mutationHeartbeat = 30 * time.Millisecond
	t.Cleanup(func() { mutationHeartbeat = prev })

	frontDone := make(chan error, 1)
	go func() {
		_, err := front.tool.Execute(context.Background(), oneMutant(t, front.file))
		frontDone <- err
	}()
	waitForFile(t, filepath.Join(front.root, "test-started"))

	send, frames := servedMutationTool(t, back)
	send(mutationCall(1, oneMutant(t, back.file), map[string]any{"progressToken": "q"}))
	resp, progress := awaitResponse(t, frames, 1, 30*time.Second)

	if err := <-frontDone; err != nil {
		t.Fatalf("the run in front: %v", err)
	}
	if strings.Contains(resp, `"isError":true`) || !strings.Contains(resp, "SURVIVED") {
		t.Fatalf("the queued call should run to its own verdict once the slot frees, got:\n%s", resp)
	}
	var queued int
	last := -1.0
	for _, p := range progress {
		msg, _ := p["message"].(string)
		v, _ := p["progress"].(float64)
		if v <= last {
			t.Errorf("progress must strictly increase: %v after %v (%s)", v, last, msg)
		}
		last = v
		if strings.Contains(msg, "queued, 1 of 1 waiting") {
			queued++
			if v >= 1 {
				t.Errorf("queued progress %v must stay below the run's own first report (1)", v)
			}
		}
	}
	if queued < 2 {
		t.Errorf("a queued call should report progress while it waits (at the start and on each heartbeat), got %d: %v", queued, progress)
	}
	if got := back.content(t); got != "answer = 42\n" {
		t.Errorf("the queued call's file should be restored after its run: %q", got)
	}
}

// A call that outwaits mutationQueueWait is told who it waited for, how far they
// had got, where it stood, and that nothing ran.
func TestMutationTest_QueueTimeoutNamesTheHolder(t *testing.T) {
	front := newMutationEnv(t, "answer = 42\n")
	front.installScript(t, front.testScript, holdSlotScript)
	front.commitAll(t)
	back := newMutationEnv(t, "answer = 42\n")
	back.commitAll(t)
	shortQueue(t, 150*time.Millisecond, 8)

	holder := front.tool.WithSession(
		func(context.Context) string { return "holder-bison" },
		func(context.Context) string { return "sess-holder-1" },
	)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := holder.Execute(ctx, oneMutant(t, front.file))
		done <- err
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Logf("slot holder returned after cancellation: %v", err)
		}
	})
	waitForFile(t, filepath.Join(front.root, "test-started"))

	_, err := back.tool.Execute(context.Background(), oneMutant(t, back.file))
	if err == nil {
		t.Fatal("a call that never gets a turn must time out")
	}
	for _, want := range []string{
		"waited 150ms",
		"holder-bison", "sess-holder-1", front.root, "mutant 1 of 1", "test command", // who, where, how far
		"1 of 1 in line",
		"Nothing was run",
		"holds the slot until it finishes",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("timeout is missing %q:\n%v", want, err)
		}
	}
	if got := back.content(t); got != "answer = 42\n" {
		t.Errorf("a call that never ran must not touch its file: %q", got)
	}
	if n := queueLen(&mutationRun); n != 0 {
		t.Errorf("the timed-out call is still in line (%d)", n)
	}
}

// Two real calls at once must run one after the other, each to its own verdict:
// where the slot to let both mutate together, the guard script below would see the
// other's run in progress and fail the baseline.
func TestMutationTest_ConcurrentCallsRunOneAtATime(t *testing.T) {
	shortQueue(t, time.Minute, 8)
	env := newMutationEnv(t, "answer = 42\n")
	env.installScript(t, env.testScript,
		`d="$(dirname "$0")/.busy"; mkdir "$d" 2>/dev/null || { echo OVERLAP; exit 1; }; sleep 0.3; rmdir "$d"; exit 0`)
	env.commitAll(t)
	raw, err := json.Marshal(map[string]any{
		"mutants": []map[string]any{{"file_path": env.file, "old_string": "42", "new_string": "43"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	outs, errs := make([]string, 2), make([]error, 2)
	start := make(chan struct{})
	for i := range outs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			outs[i], errs[i] = env.tool.Execute(context.Background(), raw)
		}()
	}
	close(start)
	wg.Wait()

	for i := range outs {
		if errs[i] != nil {
			t.Fatalf("call %d: both calls must complete, one after the other: %v", i, errs[i])
		}
		if !strings.Contains(outs[i], "SURVIVED") {
			t.Errorf("call %d should reach its own verdict:\n%s", i, outs[i])
		}
	}
}

// A call that asked for no progress is capped lower than one that did: nothing tells
// its client it is alive, so a client with an idle timeout would drop it without a
// cancel and its run would later take the slot for a report nobody can receive.
func TestMutationTest_SilentCallWaitsLessThanOneThatReportsProgress(t *testing.T) {
	front := newMutationEnv(t, "answer = 42\n")
	front.installScript(t, front.testScript, holdSlotScript)
	front.commitAll(t)
	back := newMutationEnv(t, "answer = 42\n")
	back.commitAll(t)
	shortQueue(t, 600*time.Millisecond, 8)
	prev := mutationSilentQueueWait
	mutationSilentQueueWait = 100 * time.Millisecond
	t.Cleanup(func() { mutationSilentQueueWait = prev })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := front.tool.Execute(ctx, oneMutant(t, front.file))
		done <- err
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Logf("slot holder returned after cancellation: %v", err)
		}
	})
	waitForFile(t, filepath.Join(front.root, "test-started"))

	send, frames := servedTool(t, back.tool)
	send(toolCallFrame("mutation_test", 1, oneMutant(t, back.file), map[string]any{"progressToken": "p"}))
	withProgress, _ := awaitResponse(t, frames, 1, 30*time.Second)
	send(toolCallFrame("mutation_test", 2, oneMutant(t, back.file), nil))
	silent, _ := awaitResponse(t, frames, 2, 30*time.Second)

	if !strings.Contains(withProgress, "waited 600ms") || strings.Contains(withProgress, "asked for no progress") {
		t.Errorf("a call that reports progress waits the full limit:\n%s", withProgress)
	}
	if !strings.Contains(silent, "waited 100ms") || !strings.Contains(silent, "asked for no progress") {
		t.Errorf("a call that asked for no progress is capped lower, and says why:\n%s", silent)
	}
}
