package syncx

import (
	"log/slog"
	"time"
)

// WaitTimeout blocks until done is closed or d elapses, returning true when
// the component stopped in time and false — after logging a warn that names it —
// when it did not. It is the bounded-teardown primitive the orderly-shutdown
// call sites (topologyPool.StopAll, lsppool.Pool.Close) wrap around an
// otherwise-unbounded component stop, so a wedged indexer or supervisor is
// abandoned at its budget instead of blocking until the shutdown watchdog forces
// a hard exit. Abandoning is safe only because the process is exiting: the
// leaked goroutine (and any child process the supervisor still owns) is reclaimed
// by process exit, which the watchdog guarantees. A healthy component closes done
// in microseconds, so the warn only ever fires on a genuine wedge — never on a
// normal stop.
func WaitTimeout(done <-chan struct{}, d time.Duration, what string) bool {
	select {
	case <-done:
		return true
	case <-time.After(d):
		slog.Warn("daemon: shutdown step did not finish within its budget; abandoning it (process is exiting)", "step", what, "budget", d)
		return false
	}
}
