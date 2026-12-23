package tools

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/textfmt"
)

// mutationtest_queue.go is the line behind mutation_test's single run slot.
//
// A second caller used to be refused, which left the agent to poll: retry, read who
// holds the slot, sleep, retry, with every attempt a full tool call and nothing to say
// when the run in front would end. It now waits its turn, first in and first out,
// reporting progress (so a client's idle timer does not drop it) and giving way to a
// cancel; and a wait that outlasts mutationQueueWait ends with the same facts a
// refusal carried (who holds the slot, how far they have got, roughly how long is
// left) so the caller can decide to retry rather than guess.
//
// ONE RUN AT A TIME stays exact. The slot is handed from a finished run straight to
// the head of the line, never released and re-contested, so a late arrival cannot
// jump the queue and no two runs ever mutate the tree together (see mutationRun for
// why that matters).

var (
	// mutationQueueWait is how long a call waits for its turn before giving up with
	// a timeout that names the holder. A var only so a test can shorten it.
	mutationQueueWait = 10 * time.Minute
	// mutationSilentQueueWait is the shorter wait of a call that asked for no progress.
	// Nothing tells its client the call is alive, so a client with an idle timeout drops
	// it without a cancel (5 minutes for an http or sse server) and the call would later
	// take the slot, and run, for a report nobody can receive. A var only so a test can
	// shorten it.
	mutationSilentQueueWait = 4 * time.Minute
	// mutationQueueMax is how many calls may wait at once; one more is refused
	// outright. A queue is for a few agents taking turns, and a long one means runs
	// are piling up faster than they finish. A var only so a test can shorten it.
	mutationQueueMax = 8
)

// mutationWaiter is one call in line: its holder record, which becomes the slot's the
// moment the slot is handed over, and the channel that hand-over closes.
type mutationWaiter struct {
	holder mutationHolder
	ready  chan struct{}
}

// acquire takes the slot for h, waiting behind earlier callers when it is held. The
// returned release must run exactly once when the run is over: it hands the slot to
// the next caller in line, or frees it. The error is non-nil, and nothing is held, when
// the line is full, the wait timed out, or ctx was cancelled first.
func (s *mutationSlot) acquire(ctx context.Context, h mutationHolder) (release func(), err error) {
	w, immediate, err := s.enqueue(h)
	switch {
	case err != nil:
		return nil, err
	case immediate:
		return s.release, nil
	}
	return s.await(ctx, w)
}

// enqueue takes the slot when it is free (immediate), or joins the line. The line is
// empty whenever the slot is free, because release hands over rather than frees
// while anyone waits, so a free slot never has a caller to be fair to.
func (s *mutationSlot) enqueue(h mutationHolder) (w *mutationWaiter, immediate bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.held {
		s.held, s.holder = true, h
		s.runs++
		return nil, true, nil
	}
	if len(s.queue) >= mutationQueueMax {
		return nil, false, s.holder.queueFullError(time.Now(), len(s.queue))
	}
	w = &mutationWaiter{holder: h, ready: make(chan struct{})}
	s.queue = append(s.queue, w)
	return w, false, nil
}

// await blocks until w is handed the slot, reporting progress every
// mutationHeartbeat, and gives up on ctx's cancellation or after mutationQueueWait.
func (s *mutationSlot) await(ctx context.Context, w *mutationWaiter) (func(), error) {
	limit, silent := mutationQueueWait, !mcp.HasProgress(ctx)
	if silent {
		limit = min(limit, mutationSilentQueueWait)
	}
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	tick := time.NewTicker(mutationHeartbeat)
	defer tick.Stop()
	s.reportQueued(ctx, w, 0)
	for beat := 1; ; beat++ {
		select {
		case <-w.ready:
			return s.release, nil
		case <-ctx.Done():
			s.abandon(w)
			return nil, fmt.Errorf("mutation_test: cancelled while waiting for its turn; nothing was run: %w", ctx.Err())
		case <-deadline.C:
			select {
			case <-w.ready: // the turn came as the wait ran out: take it
				return s.release, nil
			default:
			}
			err := s.timeoutError(w, limit, silent)
			s.abandon(w)
			return nil, err
		case <-tick.C:
			s.reportQueued(ctx, w, beat)
		}
	}
}

// release ends the holder's run: the slot goes to the first caller in line, with its
// own holder record and a start time of now, or is freed when nobody waits.
func (s *mutationSlot) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.passOnLocked()
}

func (s *mutationSlot) passOnLocked() {
	if len(s.queue) == 0 {
		s.held, s.holder = false, mutationHolder{}
		return
	}
	next := s.queue[0]
	s.queue = s.queue[1:]
	next.holder.started = time.Now()
	s.holder = next.holder
	s.runs++
	close(next.ready)
}

// abandon takes w out of the line. When w was handed the slot in the instant before
// it gave up (the hand-over and the cancel raced), the slot is now its own and nobody
// will run in it: pass it on, or the daemon's one slot would stay held for ever.
func (s *mutationSlot) abandon(w *mutationWaiter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i := slices.Index(s.queue, w); i >= 0 {
		s.queue = slices.Delete(s.queue, i, i+1)
		return
	}
	s.passOnLocked()
}

// queued reports the line as w sees it: its 1-based position, how many calls wait in
// all, and the run in front. Position 0 means w left the line (it was handed the slot).
func (s *mutationSlot) queued(w *mutationWaiter) (position, total int, holder mutationHolder) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Index(s.queue, w) + 1, len(s.queue), s.holder
}

// reportQueued tells a client that asked for progress that its call is waiting, and for
// whom. Every value stays below 1, so the first report of the run itself (enterStep's,
// which starts at 1) still strictly exceeds them, as progress must.
func (s *mutationSlot) reportQueued(ctx context.Context, w *mutationWaiter, beat int) {
	position, total, h := s.queued(w)
	if position == 0 {
		return
	}
	progress := 1 - 1/float64(beat+2) // 0.5, 0.67, 0.75, … < 1
	mcp.ReportProgress(ctx, progress, 0, fmt.Sprintf("mutation_test: queued, %d of %d waiting; in front: %s", position, total, h.describeBriefly(time.Now())))
}

// timeoutError is the answer to a call that waited limit without a turn. silent says
// the call asked for no progress, which is why its limit was the shorter one.
func (s *mutationSlot) timeoutError(w *mutationWaiter, limit time.Duration, silent bool) error {
	position, total, h := s.queued(w)
	now := time.Now()
	why := ""
	if silent {
		why = " This call asked for no progress, so its wait is capped where a client's idle timeout could drop it; send a progressToken to wait longer."
	}
	return fmt.Errorf("mutation_test: waited %s for its turn and did not get one — %s%s. Nothing was run and no file was touched. "+
		"Runs go one at a time, in the order they arrived, and this one was %d of %d in line. Retry when the run in front is done.%s %s",
		limit, h.describe(now), h.etaClause(now), position, total, why, slotFreesNote)
}

// queueFullError is the refusal for a call that finds the line already at its limit.
func (h mutationHolder) queueFullError(now time.Time, waiting int) error {
	return fmt.Errorf("mutation_test: %d %s already waiting for their turn behind %s%s. Nothing was run. "+
		"Runs go one at a time, so a line this long means they are arriving faster than they finish: retry later. %s",
		waiting, textfmt.Plural(waiting, "call is", "calls are"), h.describe(now), h.etaClause(now), slotFreesNote)
}

// slotFreesNote says how the slot comes free, including the case that frees nothing:
// the sentence the old refusal carried, which stays true of the holder a waiter queues
// behind.
const slotFreesNote = "The run in front is cancelled, and the slot freed, as soon as its client cancels the call or its connection closes; " +
	"a client that silently stops waiting (Claude Code's idle timeout on a call that reports no progress) does neither, " +
	"and its run then holds the slot until it finishes."

// stepIndex numbers the step the holder is in over its whole run: the unmutated
// baseline is mutant 0, and each mutant is a compile step then a test step. It is
// enterStep's progress counter, and the basis of etaClause.
func (h mutationHolder) stepIndex() int {
	i := 2 * h.current
	if h.step == stepTest {
		i++
	}
	return i
}

// etaClause estimates how long the holder's run has left from the pace it has kept so
// far: " (about 12m left at its pace so far)". "" while there is no pace to go on (it is
// still checking its mutants, or in the baseline's first step).
func (h mutationHolder) etaClause(now time.Time) string {
	done, total := h.stepIndex(), 2*(h.mutants+1)
	if h.step == stepPreflight || h.step == "" || done == 0 {
		return ""
	}
	left := time.Duration(float64(now.Sub(h.started)) * float64(total-done) / float64(done))
	return fmt.Sprintf(" (about %s left at its pace so far)", roughDuration(left))
}

// describeBriefly is describe without the session, for a progress message: where the
// run in front has got to.
func (h mutationHolder) describeBriefly(now time.Time) string {
	switch {
	case h.step == stepPreflight || h.step == "":
		return "a run still checking its mutants"
	case h.current == 0:
		return fmt.Sprintf("a run in its baseline %s%s", h.step, h.etaClause(now))
	}
	return fmt.Sprintf("a run at mutant %d/%d%s", h.current, h.mutants, h.etaClause(now))
}
