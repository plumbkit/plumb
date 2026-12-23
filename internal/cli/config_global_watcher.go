package cli

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/plumbkit/plumb/internal/config"
)

// singleFileWatcher watches one file and calls settled (debounced) when it
// changes. The daemon runs two: one on the global config file and one on the
// trust store. It watches the FILE, never its directory: the trust store always
// lives in the data directory, and on a fresh macOS install the global config
// does too, beside stats.db, session_state.db, history.db and
// collab-xproject.db; on kqueue a directory watch opens every file in it, which
// strips the daemon's SQLite locks on them (see configFileWatch). Both plumb's
// own atomic saves (temp file → rename) and external editors (rename-replace)
// swap the inode; the Remove or Rename that raises on the old inode detaches the
// watch and the debounce fire re-attaches it to the new file before settled
// runs. A file created where there was none is attached by a one-second stat
// tick, and settled runs once when Run starts, because the file may have changed
// after it was last read and before the watch existed. Bursts coalesce over a
// short debounce window so a single save settles once.
//
// Self-trigger safety: settled only reads the file. Nothing it reaches writes
// the global config or the trust store back, so it never produces a new write
// event, and the watcher cannot loop on its own (or the daemon's) reloads.
//
// Concurrency: Run blocks until ctx is cancelled and is intended to run in its
// own goroutine for the daemon's lifetime. settled runs on that goroutine.
type singleFileWatcher struct {
	// what names the file in the log: "global config", "trust store".
	what string
	// settled is called when the debounce window elapses, and told whether the
	// file exists.
	settled  func(exists bool)
	dir      string
	base     string
	debounce time.Duration
	// newWatcher builds each OS watcher: fsnotify.NewWatcher, or a test's
	// wrapper that captures each watcher it builds.
	newWatcher func() (*fsnotify.Watcher, error)
	// recreateInterval is watcherRecreateInterval; tests widen it so "lost
	// again straight away" does not depend on scheduling.
	recreateInterval time.Duration
	// testErrs is a test seam: an error sent on it reaches Run exactly as if
	// the OS watcher had reported it. Nil in production (a nil channel never
	// fires in a select).
	testErrs chan error
}

func newSingleFileWatcher(what, path string, settled func(exists bool)) *singleFileWatcher {
	return &singleFileWatcher{
		what:       what,
		settled:    settled,
		dir:        filepath.Dir(path),
		base:       filepath.Base(path),
		debounce:   250 * time.Millisecond,
		newWatcher: fsnotify.NewWatcher,

		recreateInterval: watcherRecreateInterval,
	}
}

// newGlobalConfigWatcher builds the watcher that reloads store when the resolved
// global config file changes. A file that is gone is not reloaded: a missing
// global config resolves to compiled defaults, which a reload cannot improve on,
// so a delete keeps what was loaded, as it always has.
func newGlobalConfigWatcher(store *config.Store) *singleFileWatcher {
	return newSingleFileWatcher("global config", config.GlobalConfigPath(), func(exists bool) {
		if !exists {
			return
		}
		if err := store.Reload(); err != nil {
			slog.Warn("daemon: reload after config file change failed", "err", err)
			return
		}
		slog.Info("daemon: global config reloaded from file change", "generation", store.Generation())
	})
}

// newTrustStoreWatcher builds the watcher that calls reapply when a grant is
// recorded or revoked, whoever wrote it: `plumb trust`, its --revoke, or the TUI.
// None of them touches the project's own config file, so without this the sessions
// already open would keep the old answer until something else re-read it. Unlike
// the global config, a store that is gone counts as a change: it holds no grants,
// so what it granted ends with it.
func newTrustStoreWatcher(reapply func()) *singleFileWatcher {
	return newSingleFileWatcher("trust store", config.TrustStorePath(), func(bool) {
		reapply()
		slog.Info("daemon: trust store read; project settings checked against it")
	})
}

// Run watches the file until ctx is cancelled. A watcher that cannot be
// created is logged and degraded to a no-op (the daemon still runs; the
// control-socket reload-config path remains available, and re-applies both:
// forcedReload). A watcher that loses its own descriptor at runtime is recreated in place (see recreateLost). Run
// returns only after its OS watcher has been closed and its reader has stopped
// delivering (closeFSWatcher).
func (w *singleFileWatcher) Run(ctx context.Context) error {
	if err := os.MkdirAll(w.dir, 0o755); err != nil {
		return fmt.Errorf("creating the %s directory for its watch: %w", w.what, err)
	}
	watcher, err := w.newWatcher()
	if err != nil {
		return fmt.Errorf("creating the %s watcher: %w", w.what, err)
	}
	cfg := configFileWatch{path: filepath.Join(w.dir, w.base), newWatcher: w.newWatcher, watcher: watcher}
	// A closure, not a plain defer: onError swaps the watcher.
	defer func() { closeFSWatcher(cfg.watcher) }()
	cfg.attach()
	slog.Info("daemon: watching "+w.what+" for changes", "dir", w.dir, "file", w.base)

	// Armed from the start: the file was read before this watch existed, so a
	// write in between raised no event here and leaves the same inode for the
	// tick to compare. The first settle catches it, as onError does after a blind
	// recreate.
	timer := time.NewTimer(w.debounce)
	defer timer.Stop()
	tick := time.NewTicker(configFileTick)
	defer tick.Stop()

	var recreatedAt time.Time
	for {
		select {
		case <-ctx.Done():
			return nil
		case event, ok := <-cfg.events():
			if !ok {
				return nil
			}
			cfg.handleEvent(event, timer, w.debounce)
		case err, ok := <-cfg.errs():
			if !ok {
				return nil
			}
			if err := w.onError(&cfg, err, &recreatedAt, timer); err != nil {
				return err
			}
		case err := <-w.testErrs:
			if err := w.onError(&cfg, err, &recreatedAt, timer); err != nil {
				return err
			}
		case <-tick.C:
			cfg.handleTick(timer, w.debounce)
		case <-timer.C:
			w.onSettled(&cfg)
		}
	}
}

// onError handles one watcher error. A lost watcher is recreated
// (recreateLost), its file watch re-attached, and a reload scheduled, because
// the file may have changed while it was blind; a non-nil error means
// recreating failed or was refused, and ends Run. Any other error is only
// logged, as it always was.
func (w *singleFileWatcher) onError(cfg *configFileWatch, err error, recreatedAt *time.Time, timer *time.Timer) error {
	if !fsWatcherLost(err) {
		slog.Warn("daemon: "+w.what+" watcher error", "err", err)
		return nil
	}
	next, err := w.recreateLost(cfg.watcher, err, *recreatedAt)
	if err != nil {
		cfg.watcher = nil // recreateLost closed it
		return err
	}
	*cfg = configFileWatch{path: cfg.path, newWatcher: w.newWatcher, watcher: next}
	cfg.attach()
	*recreatedAt = time.Now()
	rearmProjectTimer(timer, w.debounce)
	return nil
}

// recreateLost replaces a watcher that lost its own descriptor, which would
// otherwise never deliver another event while its reader spins on the same
// error. The old watcher is always closed first — before the replacement
// opens — which shrinks the window in which the replacement could be handed
// the number the old reader closes on its way out; it cannot close it, because
// that reader's final closes can trail closeFSWatcher by microseconds. A
// watcher lost again within recreateInterval of the last recreate is not a
// one-off, so that returns an error instead: this hot reload stops, as it does
// when the watcher cannot start.
func (w *singleFileWatcher) recreateLost(old *fsnotify.Watcher, cause error, last time.Time) (*fsnotify.Watcher, error) {
	closeFSWatcher(old)
	if !last.IsZero() && time.Since(last) < w.recreateInterval {
		return nil, fmt.Errorf("%s watcher lost again straight after a recreate: %w", w.what, cause)
	}
	next, err := w.newWatcher()
	if err != nil {
		return nil, fmt.Errorf("recreating lost %s watcher: %w", w.what, err)
	}
	slog.Warn("daemon: "+w.what+" watcher lost its OS handle — recreated", "err", cause)
	return next, nil
}

// onSettled runs when the debounce window elapses. It re-attaches first, so
// settled reads the file with the watch already live.
func (w *singleFileWatcher) onSettled(cfg *configFileWatch) {
	cfg.attach()
	w.settled(cfg.attached)
}
