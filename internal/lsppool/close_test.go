package lsppool

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/testkit"
)

// TestWorkspacePoolClose_PromptNoWarn verifies pool.close of a healthy (warming)
// entry — a real supervisor owning a live child process — finishes well under
// CloseGrace+StopGrace and abandons nothing. sup.Stop() cancels the
// supervisor context, which kills the child and unblocks the loop goroutine, so
// the bounded wait returns promptly with no warn.
func TestWorkspacePoolClose_PromptNoWarn(t *testing.T) {
	cmd, args := sleepCommand(t)
	pool := warmingPool(context.Background(), cmd, args)
	pool.startGrace = 20 * time.Millisecond // return the warming entry fast; we only need it created

	root := t.TempDir()
	if _, err := pool.Acquire(context.Background(), root, "go", false); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if pool.lookup(root, "go") == nil {
		t.Fatal("expected a warming entry after Acquire")
	}

	logs := testkit.CaptureLogs(t) // install AFTER acquire so watcher/spawn warns are ignored
	start := time.Now()
	pool.Close()
	elapsed := time.Since(start)

	if elapsed >= CloseGrace+StopGrace {
		t.Errorf("close of a healthy warming entry took %s, want well under CloseGrace+StopGrace (%s)", elapsed, CloseGrace+StopGrace)
	}
	if got := logs.String(); strings.Contains(got, "abandoning it") {
		t.Errorf("a healthy pool close must abandon nothing; got %v", got)
	}
}
