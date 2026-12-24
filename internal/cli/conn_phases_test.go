package cli

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/callphase"
	"github.com/plumbkit/plumb/internal/stats"
	"github.com/plumbkit/plumb/internal/testkit"
)

// The real OnAfterTool hook lifts the call's phase timings off its context
// into the stored row, where `plumb trace` reads them back.
func TestAfterToolFromCtxRecordsThePhases(t *testing.T) {
	store, ss := newOriginStore(t)
	root := testkit.TempDir(t)
	testkit.GitDir(t, root)
	s := newPersistSession(t, store, ss, "proxy-phases")
	s.statsStore = newStatsStore()
	if _, err := s.repinWorkspace(context.Background(), "file://"+root, "", false, false); err != nil {
		t.Fatalf("pin: %v", err)
	}
	ctx, rec := callphase.With(context.Background())
	rec.Add(callphase.DiagWait, 290*time.Millisecond)
	args, _ := json.Marshal(map[string]any{"file_path": root + "/a.go"})
	s.afterToolFromCtx(ctx, "edit_file", args, "applied", "", 300*time.Millisecond, false, nil)
	s.statsStore.Close()

	db, err := stats.Open()
	if err != nil {
		t.Fatalf("stats.Open: %v", err)
	}
	defer db.Close()
	calls, err := db.TraceCalls(stats.TraceSelector{SessionID: s.sessionID()})
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0].Phases[callphase.DiagWait] != 290 {
		t.Fatalf("recorded calls = %+v, want one edit_file with diag_wait 290 ms", calls)
	}
}
