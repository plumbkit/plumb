package cli

import (
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/stats"
)

// subsystemCounts closes store (draining its writer) and reads the counts back.
func subsystemCounts(t *testing.T, store *statsStore) map[stats.Subsystem]int {
	t.Helper()
	store.Close()
	db, err := stats.OpenReadOnly()
	if err != nil || db == nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer db.Close()
	counts, err := db.SubsystemUseCounts(time.Time{})
	if err != nil {
		t.Fatalf("SubsystemUseCounts: %v", err)
	}
	return counts
}

// Each counted entry point stores exactly one row per invocation, through the
// same handlers the daemon wires: the TUI's control-socket note, a successful
// web start (a failed one is not a use), and a quality runner (PLAN-580).
func TestSubsystemUse_OneRowPerInvocation(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	store := newStatsStore()
	webErr := error(nil)
	handlers := ctrlHandlers{
		subsystemUse: recordSubsystemUseFn(store),
		webStart: countedWebStart(func(int) (string, error) {
			return "http://127.0.0.1:1", webErr
		}, store),
	}
	sock := filepath.Join(shortTempDir(t, "su"), "c.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	go serveControlSocket(ln, "info", "text", handlers)

	// The TUI's path: noteSubsystemUse is synchronous, so its row is queued
	// before it returns.
	noteSubsystemUse(sock, stats.SubsystemTUI)
	noteSubsystemUse(sock, stats.SubsystemTUI)

	if got := sendCtrl(t, ln, "web-start"); got != "http://127.0.0.1:1" {
		t.Fatalf("web-start = %q", got)
	}
	webErr = errors.New("port in use")
	if got := sendCtrl(t, ln, "web-start"); !strings.HasPrefix(got, "error:") {
		t.Fatalf("failing web-start = %q, want an error", got)
	}
	if got := sendCtrl(t, ln, "subsystem-use invented"); !strings.HasPrefix(got, "error:") {
		t.Fatalf("unknown subsystem = %q, want a refusal", got)
	}

	want := map[stats.Subsystem]int{stats.SubsystemTUI: 2, stats.SubsystemWeb: 1, stats.SubsystemQuality: 0}
	got := subsystemCounts(t, store)
	for s, n := range want {
		if got[s] != n {
			t.Errorf("%s = %d rows, want %d", s, got[s], n)
		}
	}
}

// startQualityRunner counts the runner it starts, and nothing when [quality]
// is off or a runner is already running.
func TestSubsystemUse_QualityRunnerCountedOnce(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	s := newQualityTestSession(t, true)
	v := &sessionView{}
	s.startQualityRunner(v, t.TempDir())
	if v.qualityRunner == nil {
		t.Fatal("no runner started with [quality] enabled")
	}
	t.Cleanup(v.qualityRunner.Stop)
	s.startQualityRunner(v, t.TempDir()) // already running: no second row

	off := newQualityTestSession(t, false)
	off.statsStore = s.statsStore
	off.startQualityRunner(&sessionView{}, t.TempDir())

	if got := subsystemCounts(t, s.statsStore)[stats.SubsystemQuality]; got != 1 {
		t.Errorf("quality = %d rows, want 1", got)
	}
}

// newQualityTestSession is the slice of a connSession startQualityRunner reads:
// the config store (with [quality] on or off, no analysers) and a stats store.
func newQualityTestSession(t *testing.T, enabled bool) *connSession {
	t.Helper()
	cfg := config.Defaults()
	cfg.Quality.Enabled = enabled
	cfg.Quality.Analysers = nil
	return &connSession{store: config.NewStore(cfg), statsStore: newStatsStore()}
}

func TestSubsystemUsesLine_ListsEverySubsystem(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	store := newStatsStore()
	store.RecordSubsystemUse(stats.SubsystemWeb)
	subsystemCounts(t, store)
	db, err := stats.OpenReadOnly()
	if err != nil || db == nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer db.Close()
	line, err := subsystemUsesLine(db, time.Time{}, " (last 7d)")
	if err != nil {
		t.Fatal(err)
	}
	if want := "Other subsystems used (all projects (last 7d)): quality 0 · tui 0 · web 1"; line != want {
		t.Errorf("line = %q\nwant %q", line, want)
	}
}
