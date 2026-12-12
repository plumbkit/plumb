package cli

// history_store_marks_test.go — historyStore.noteRecording keeps history.db's start
// marks in step with [history] enabled. The end-to-end cases (a config switch changing
// a refusal) are in conn_stale_attribution_marks_test.go; these pin the store's own
// contract: a restart keeps the start, a known state costs no database work, and a
// database that cannot be marked degrades quietly instead of failing a session.

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/history"
	"github.com/plumbkit/plumb/internal/sqlitex"
)

// startedAt is when history began for root, per history.db (zero: not recording,
// which is also what a history.db that does not exist says).
func startedAt(t *testing.T, root string) time.Time {
	t.Helper()
	if _, err := os.Stat(history.DBPath()); os.IsNotExist(err) {
		return time.Time{}
	}
	r, err := history.OpenReadOnly()
	if err != nil {
		t.Fatalf("open history.db: %v", err)
	}
	defer r.Close()
	c, err := r.CoverageOf(root)
	if err != nil {
		t.Fatalf("coverage of %s: %v", root, err)
	}
	return c.Started
}

func TestNoteRecording(t *testing.T) {
	t.Run("a restart with history still on keeps the start", func(t *testing.T) {
		t.Setenv("XDG_DATA_HOME", t.TempDir())
		root := t.TempDir()
		newHistoryStore(nil).noteRecording(root, true)
		first := startedAt(t, root)
		if first.IsZero() {
			t.Fatal("history switched on left no start mark")
		}
		pastAMillisecond()
		// A new daemon is a new store that has not yet noted anything.
		newHistoryStore(nil).noteRecording(root, true)
		if got := startedAt(t, root); !got.Equal(first) {
			t.Errorf("start moved from %v to %v across a restart: every restart would make all earlier history unknown", first, got)
		}
	})
	t.Run("off then on again restarts the clock", func(t *testing.T) {
		t.Setenv("XDG_DATA_HOME", t.TempDir())
		root := t.TempDir()
		h := newHistoryStore(nil)
		h.noteRecording(root, true)
		first := startedAt(t, root)
		pastAMillisecond()
		h.noteRecording(root, false)
		if got := startedAt(t, root); !got.IsZero() {
			t.Errorf("start = %v with history off, want none", got)
		}
		pastAMillisecond()
		h.noteRecording(root, true)
		if got := startedAt(t, root); !got.After(first) {
			t.Errorf("start = %v after switching back on, want later than %v: what was written while off has no row", got, first)
		}
	})
	t.Run("a state already noted costs no database work", func(t *testing.T) {
		t.Setenv("XDG_DATA_HOME", t.TempDir())
		root := t.TempDir()
		h := newHistoryStore(nil)
		h.noteRecording(root, true)
		if err := os.Remove(history.DBPath()); err != nil {
			t.Fatal(err)
		}
		h.noteRecording(root, true)
		if _, err := os.Stat(history.DBPath()); !os.IsNotExist(err) {
			t.Errorf("a repeat of the noted state touched history.db: %v", err)
		}
		// Control: a store that has not noted the state does write, so the check above
		// can fail.
		newHistoryStore(nil).noteRecording(root, true)
		if _, err := os.Stat(history.DBPath()); err != nil {
			t.Errorf("control: an unnoted state must reach history.db: %v", err)
		}
	})
	t.Run("history off for a project that never recorded makes no database", func(t *testing.T) {
		t.Setenv("XDG_DATA_HOME", t.TempDir())
		newHistoryStore(nil).noteRecording(t.TempDir(), false)
		if _, err := os.Stat(history.DBPath()); !os.IsNotExist(err) {
			t.Errorf("a disabled history created history.db: %v", err)
		}
	})
	t.Run("a nil store and an empty root are no-ops", func(t *testing.T) {
		t.Setenv("XDG_DATA_HOME", t.TempDir())
		var nilStore *historyStore
		nilStore.noteRecording(t.TempDir(), true)
		newHistoryStore(nil).noteRecording("", true)
		if _, err := os.Stat(history.DBPath()); !os.IsNotExist(err) {
			t.Errorf("a no-op created history.db: %v", err)
		}
	})
}

// A history.db that cannot be marked must not fail the session that asked, and a
// file from a newer plumb is left alone for the daemon's life.
func TestNoteRecordingDegradesQuietly(t *testing.T) {
	t.Run("a file from a newer plumb is disabled, not retried", func(t *testing.T) {
		t.Setenv("XDG_DATA_HOME", t.TempDir())
		root := t.TempDir()
		newHistoryStore(nil).noteRecording(root, true) // creates the file
		db, err := sqlitex.Open(history.DBPath(), sqlitex.Options{MaxOpenConns: 1})
		if err != nil {
			t.Fatal(err)
		}
		if err := sqlitex.StampVersion(db, history.SchemaVersion+1); err != nil {
			t.Fatal(err)
		}
		_ = db.Close()

		h := newHistoryStore(nil)
		h.noteRecording(root, true)
		if !h.disabled {
			t.Error("a newer history.db must disable history for the daemon's life")
		}
		if h.store() != nil {
			t.Error("a disabled store must not be opened")
		}
		if st := h.markFor(root).state; st != markUnknown {
			t.Errorf("a refused mark was recorded as written: state %d", st)
		}
	})
	t.Run("an unusable data directory backs off", func(t *testing.T) {
		// XDG_DATA_HOME names a regular file, so history.db has no directory to live in.
		blocker := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(blocker, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_DATA_HOME", blocker)
		root := t.TempDir()
		h := newHistoryStore(nil)
		h.noteRecording(root, true)
		if h.failedAt.IsZero() {
			t.Error("a failed mark must start the back-off")
		}
		if st := h.markFor(root).state; st != markUnknown {
			t.Errorf("a failed mark was recorded as written: state %d", st)
		}
		// Within the back-off nothing is retried; this is the same gate store() uses.
		h.mu.Lock()
		usable := h.usable()
		h.mu.Unlock()
		if usable {
			t.Error("history.db was offered again inside the back-off")
		}
	})
}
