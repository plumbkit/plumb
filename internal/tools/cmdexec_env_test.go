package tools

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A task child does not inherit the daemon's own variables, but a per-call env
// may still set one on purpose (PLAN-604).
func TestRunTaskArgv_ScrubsTheDaemonsOwnVariables(t *testing.T) {
	t.Setenv("PLUMB_ACCOUNT_AUTHORITY", "true")
	t.Setenv("PLUMB_DAEMON_LOCK_FD", "4")
	t.Setenv("PLUMB_LANE_KEEP", "kept")

	res, err := RunTaskArgv(context.Background(), t.TempDir(), []string{"env"}, nil, nil, 10*time.Second)
	if err != nil {
		t.Fatalf("env: %v", err)
	}
	for _, gone := range []string{"PLUMB_ACCOUNT_AUTHORITY=", "PLUMB_DAEMON_LOCK_FD="} {
		if strings.Contains(res.Stdout, gone) {
			t.Errorf("the child inherited %s…", gone)
		}
	}
	if !strings.Contains(res.Stdout, "PLUMB_LANE_KEEP=kept") {
		t.Error("an ordinary variable was scrubbed too")
	}

	res, err = RunTaskArgv(context.Background(), t.TempDir(), []string{"env"}, []string{"PLUMB_ACCOUNT_AUTHORITY=false"}, nil, 10*time.Second)
	if err != nil {
		t.Fatalf("env: %v", err)
	}
	if !strings.Contains(res.Stdout, "PLUMB_ACCOUNT_AUTHORITY=false") {
		t.Error("a per-call env could not set a scrubbed variable back")
	}
}
