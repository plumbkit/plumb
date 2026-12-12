package tools

import (
	"context"
	"time"

	"github.com/plumbkit/plumb/internal/mcp"
)

// heartbeat re-reports progress every interval until the returned stop is called, for
// a call that is deliberately waiting on something slow (a git hook running past the
// foreground deadline, a mutation run's compile or test step). A client that treats
// progress as activity does not drop such a call as idle, however long it waits.
//
// beat builds the k-th report (k counts from 1): its progress value, total (0 for
// none) and message. Progress must strictly increase, so beat owns the choice of
// values; the caller owns the interval, because each kind of wait is paced to the
// idle window of the clients it serves. Without a progress token nothing is sent and
// no goroutine started. stop returns once no heartbeat can still be sent, so the call
// can finish without a report landing after its result.
func heartbeat(ctx context.Context, interval time.Duration, beat func(k int) (progress, total float64, message string)) (stop func()) {
	if !mcp.HasProgress(ctx) {
		return func() {}
	}
	quit, finished := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		tick := time.NewTicker(interval)
		defer tick.Stop()
		for k := 1; ; k++ {
			select {
			case <-quit:
				return
			case <-ctx.Done():
				return
			case <-tick.C:
				progress, total, message := beat(k)
				mcp.ReportProgress(ctx, progress, total, message)
			}
		}
	}()
	return func() {
		close(quit)
		<-finished
	}
}
