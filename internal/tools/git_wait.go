package tools

import (
	"context"
	"fmt"
	"time"

	"github.com/plumbkit/plumb/internal/mcp"
)

// git_wait.go is how a caller waits on a git write that outlived its call, and how a
// call that is deliberately waiting stays alive while it does.
//
// A write past [git] detach_after is detached, not failed (git_background.go), and
// the caller's only way to learn the outcome used to be to poll with reads until
// the next call happened to carry it. `wait: true` on a read now JOINS the running
// write: it waits, for at most the foreground deadline, and leads its output with
// the outcome. The wait is bounded by that deadline and ends at once if the call is
// cancelled, so it can be repeated but never blocks a client past its own timeout.

// gitHeartbeat is how often a call that is deliberately waiting re-reports
// progress, when the client asked for it (see mutationHeartbeat for the clients'
// idle windows; a git call waits at most [git] write_timeout, ten minutes by
// default). A var only so a test can shorten it.
var gitHeartbeat = 15 * time.Second

// beatWhileWaiting reports progress every gitHeartbeat until stop is called, so a
// client that treats progress as activity does not drop a call that is waiting on
// purpose. what names what is being waited for and since when it has been running.
// Without a progress token it does nothing. stop returns once no heartbeat can
// still be sent.
func beatWhileWaiting(ctx context.Context, what string, since time.Time) (stop func()) {
	if !mcp.HasProgress(ctx) {
		return func() {}
	}
	quit, finished := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		tick := time.NewTicker(gitHeartbeat)
		defer tick.Stop()
		for beat := 1.0; ; beat++ {
			select {
			case <-quit:
				return
			case <-ctx.Done():
				return
			case <-tick.C:
				mcp.ReportProgress(ctx, beat, 0, fmt.Sprintf("%s (%s so far)", what, roughDuration(time.Since(since))))
			}
		}
	}()
	return func() {
		close(quit)
		<-finished
	}
}

// joinGitBackground waits for the write left running in the background on repoRoot,
// for at most limit, and returns when it finishes, the limit passes or ctx ends. It
// does not report the outcome itself: gitBackgroundNotice does, on the same call, and
// says "still running" when the limit passed first. Nothing is waited for when
// nothing is running or limit is not positive.
func joinGitBackground(ctx context.Context, repoRoot string, limit time.Duration) {
	op := gitBackgroundFor(repoRoot)
	if limit <= 0 || op == nil || !op.running() {
		return
	}
	stop := beatWhileWaiting(ctx, fmt.Sprintf("git %s still running in the background", op.sub), op.started)
	defer stop()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-op.done:
	case <-timer.C:
	case <-ctx.Done():
	}
}
