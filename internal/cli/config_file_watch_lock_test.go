//go:build !windows

package cli

// config_file_watch_lock_test.go — a config watcher must never hold
// a descriptor on, and so never drop this process's locks on, the SQLite
// files that share its directory.
//
// On kqueue a watch on a DIRECTORY opens every file in it, and closing any
// descriptor to a file releases every fcntl lock the process holds on it. The
// config watchers used to watch <workspace>/.plumb and the global config
// directory, which hold the daemon's databases; each closed watch silently
// stripped SQLite's locks, and another process then unlinked the WAL the
// daemon was still writing. On Linux inotify holds no per-file descriptor, so
// these tests hold trivially there; they bite on macOS and the BSDs.

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/testkit"
)

// TestHelperFcntlLockProbe is not a test: run as a child process with
// lockProbeEnv set, it reports whether ANOTHER process holds an fcntl lock on
// that file. F_GETLK never reports the caller's own locks, which is why the
// question needs a second process.
func TestHelperFcntlLockProbe(t *testing.T) { testkit.LockProbe(t) }

// TestProjectWatchManager_KeepsSQLiteLocksInPlumbDir is the
// regression, end to end: a lock this process holds on a database in .plumb
// must survive a watch being attached, a sidecar churning, and the watcher
// being closed. Before the fix the close alone released it.
func TestProjectWatchManager_KeepsSQLiteLocksInPlumbDir(t *testing.T) {
	m, sig := testWatchManager(t, nil)
	ws := watchedTempDir(t, m)
	writeProjectCfg(t, ws, "[edits]\nstrict = true\n")
	files := testkit.WriteSQLiteSiblings(t, filepath.Join(ws, ".plumb"), "collab.db")
	db, wal := files[0], files[1]
	testkit.HoldLock(t, db)
	// Positive control: the probe sees a lock that is held. Without it, a
	// probe that always said "unlocked" would make the assertions below
	// impossible to fail for the wrong reason, and one that always said
	// "locked" would make them pass for the wrong reason.
	if !testkit.LockedByUs(t, db) {
		t.Fatal("the probe does not see a lock this process holds")
	}

	m.acquire(ws)
	if err := os.Remove(wal); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wal, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// A config edit proves the watch is live and has handled the churn above.
	writeProjectCfg(t, ws, "[edits]\nstrict = false\n")
	awaitDispatch(t, sig, paths.Canonical(ws))
	m.close() // waits for the watch goroutine to close its OS watchers

	if !testkit.LockedByUs(t, db) {
		t.Fatal("the project config watcher released this process's fcntl lock on .plumb/collab.db: it held a descriptor on a file it does not watch")
	}
}

// TestProjectWatchManager_HoldsNoDescriptorOnPlumbSiblings pins the cause the
// lock test samples: the watcher holds a descriptor on config.toml and on
// nothing else in .plumb. Only kqueue holds per-watch descriptors.
func TestProjectWatchManager_HoldsNoDescriptorOnPlumbSiblings(t *testing.T) {
	if !perWatchDescriptors {
		t.Skip("only kqueue holds a descriptor per watched file")
	}
	m, _ := testWatchManager(t, nil)
	ws := watchedTempDir(t, m)
	writeProjectCfg(t, ws, "[edits]\nstrict = true\n")
	plumbDir := filepath.Join(ws, ".plumb")
	siblings := testkit.WriteSQLiteSiblings(t, plumbDir, "topology.db")
	m.acquire(ws)

	// Positive control: the watch is attached and testkit.DescriptorsOn can see it.
	if n := testkit.DescriptorsOn(t, filepath.Join(plumbDir, "config.toml")); n < 1 {
		t.Fatalf("no descriptor on config.toml after acquire (%d): the file is not watched, so the absence checks below prove nothing", n)
	}
	for _, s := range siblings {
		if n := testkit.DescriptorsOn(t, s); n != 0 {
			t.Errorf("%d descriptor(s) held on %s: the watcher opened a file in .plumb other than config.toml", n, filepath.Base(s))
		}
	}
}

// TestGlobalConfigWatcher_HoldsNoDescriptorOnDataFiles is the same check for
// the global watcher, whose directory on a fresh macOS install is the data
// directory holding stats.db and the other global databases.
func TestGlobalConfigWatcher_HoldsNoDescriptorOnDataFiles(t *testing.T) {
	if !perWatchDescriptors {
		t.Skip("only kqueue holds a descriptor per watched file")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := config.Save(func(c *config.Config) { c.Edits.Strict = true }); err != nil {
		t.Fatalf("Save: %v", err)
	}
	gw := newGlobalConfigWatcher(config.NewStore(config.Defaults()))
	siblings := testkit.WriteSQLiteSiblings(t, gw.dir, "stats.db")
	testkit.HoldLock(t, siblings[0])

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- gw.Run(ctx) }()

	cfgPath := filepath.Join(gw.dir, gw.base)
	for deadline := time.Now().Add(10 * time.Second); testkit.DescriptorsOn(t, cfgPath) < 1; {
		if time.Now().After(deadline) {
			stopGlobalWatcher(t, cancel, done)
			t.Fatal("the global watcher never attached config.toml, so the absence checks below prove nothing")
		}
		time.Sleep(5 * time.Millisecond)
	}
	for i, s := range siblings {
		// stats.db itself is held open once, by testkit.HoldLock.
		want := 0
		if i == 0 {
			want = 1
		}
		if n := testkit.DescriptorsOn(t, s); n != want {
			t.Errorf("%d descriptor(s) held on %s, want %d: the global watcher opened a data file", n, filepath.Base(s), want)
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !testkit.LockedByUs(t, siblings[0]) {
		t.Fatal("the global config watcher released this process's fcntl lock on stats.db")
	}
}
