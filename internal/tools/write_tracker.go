package tools

import (
	"os"
	"sync"
	"time"
)

// WriteTracker records the set of file paths plumb has written during a single
// MCP session, so the dirty-guard never blocks a re-edit of a file plumb itself
// produced this session — while a file left dirty before plumb touched it
// (uncommitted work plumb did not create) still requires dirty_ok. The daemon
// creates one tracker per MCP connection so session A's writes don't leak into
// session B's guard; it is never process-global.
//
// Paths are canonicalised through lockPathKey (file:// strip, then
// paths.CanonicalKey) so a path and its symlink, relative, and — where the
// filesystem folds case — case-variant spellings collapse to the same key,
// matching the per-path write lock.
//
// Concurrency: all methods are safe for concurrent use.
type WriteTracker struct {
	mu sync.Mutex
	// written maps a canonical path to the file's mtime (UnixNano) at the moment
	// plumb last wrote it this session. The mtime lets a later read detect a
	// concurrent external edit (a peer wrote the file after us); presence in the
	// map is what the dirty-guard consults.
	written map[string]int64
}

// NewWriteTracker returns an empty tracker. Pass nil into write-tool
// constructors when session-aware dirty tracking is not required (tests, dev):
// every method is nil-safe, and the guard then behaves as if plumb has written
// nothing this session (any dirty file blocks unless dirty_ok is set).
func NewWriteTracker() *WriteTracker {
	return &WriteTracker{written: make(map[string]int64)}
}

// Record marks path as written by plumb this session, capturing the file's
// current mtime so a later read can spot a concurrent external edit. The write
// tools record through recordAt (via WriteDeps.recordWritten) with the mtime
// they wrote instead of a fresh stat. nil-safe.
func (w *WriteTracker) Record(path string) {
	if w == nil {
		return
	}
	var mtime time.Time
	if info, err := os.Stat(path); err == nil {
		mtime = info.ModTime()
	}
	w.recordAt(path, mtime)
}

// recordAt is Record with the mtime the writer already knows — the version it
// wrote, not whatever a stat of the path would find by now (issue #528). A zero
// mtime records the write with its mtime unknown. nil-safe.
func (w *WriteTracker) recordAt(path string, mtime time.Time) {
	if w == nil {
		return
	}
	key := lockPathKey(path)
	var ns int64
	if !mtime.IsZero() {
		ns = mtime.UnixNano()
	}
	w.mu.Lock()
	w.written[key] = ns
	w.mu.Unlock()
}

// Reset forgets every recorded path. nil-safe.
func (w *WriteTracker) Reset() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.written = make(map[string]int64)
	w.mu.Unlock()
}

// RetainUnder forgets every recorded path outside root, keeping those beneath it.
// Called on a workspace move so the dirty-guard starts clean for the new project:
// a file already dirty there, which plumb did not write, must still require
// dirty_ok. What plumb DID write this session and that now lies inside the new
// root stays exempt, because the guard exists to protect work plumb did not make,
// and the move did not make these files anyone else's — an agent that wrote into a
// worktree from the repository root, then re-pinned onto the worktree, was refused
// its own files as uncommitted changes. nil-safe.
func (w *WriteTracker) RetainUnder(root string) {
	if w == nil {
		return
	}
	rootKey := lockPathKey(root)
	w.mu.Lock()
	defer w.mu.Unlock()
	for key := range w.written {
		if !dirWithinRoot(key, rootKey) {
			delete(w.written, key)
		}
	}
}

// Wrote reports whether plumb has written path this session. nil-safe (false).
func (w *WriteTracker) Wrote(path string) bool {
	if w == nil {
		return false
	}
	key := lockPathKey(path)
	w.mu.Lock()
	_, ok := w.written[key]
	w.mu.Unlock()
	return ok
}

// WroteMtime returns the mtime (UnixNano) plumb recorded when it last wrote
// path this session, and whether plumb wrote it at all. A caller compares this
// against the file's current mtime to detect a concurrent external edit since
// the session's last write. nil-safe (0, false).
func (w *WriteTracker) WroteMtime(path string) (int64, bool) {
	if w == nil {
		return 0, false
	}
	key := lockPathKey(path)
	w.mu.Lock()
	mtime, ok := w.written[key]
	w.mu.Unlock()
	return mtime, ok
}

// unchangedUnder is the before-image of a git operation plumb itself runs in
// the repository at root: every path recorded under root whose file is still
// exactly as plumb last left it (on-disk mtime equal to the recorded one, 0 for
// a missing file), with that mtime. A path already changed by someone else is
// left out, so a later rerecord can never launder an edit made before it.
// nil-safe (nil).
func (w *WriteTracker) unchangedUnder(root string) map[string]int64 {
	if w == nil {
		return nil
	}
	rootKey := lockPathKey(root)
	w.mu.Lock()
	candidates := make(map[string]int64)
	for key, mtime := range w.written {
		if dirWithinRoot(key, rootKey) {
			candidates[key] = mtime
		}
	}
	w.mu.Unlock()
	out := make(map[string]int64, len(candidates))
	for key, recorded := range candidates {
		if statMtime(key) == recorded {
			out[key] = recorded
		}
	}
	return out
}

// unchangedAt is unchangedUnder for one file: the before-image of an operation
// plumb runs on that path alone (mutation_test's mutate-and-restore). Empty when
// plumb has not written the file this session, or when it already changed since.
// nil-safe (nil).
func (w *WriteTracker) unchangedAt(path string) map[string]int64 {
	if w == nil {
		return nil
	}
	key := lockPathKey(path)
	w.mu.Lock()
	recorded, ok := w.written[key]
	w.mu.Unlock()
	if !ok || statMtime(key) != recorded {
		return nil
	}
	return map[string]int64{key: recorded}
}

// changedSince returns each path in before (from unchangedUnder) whose mtime
// has moved since, with its current mtime — the candidates for re-recording
// once the caller has decided which of those changes were its own.
func changedSince(before map[string]int64) map[string]int64 {
	out := make(map[string]int64)
	for key, was := range before {
		if now := statMtime(key); now != was {
			out[key] = now
		}
	}
	return out
}

// rerecord records each path in now at its new mtime: plumb itself made that
// change, so the next read must not attribute it to a peer. A record some
// concurrent plumb write already replaced since before was taken is left as
// that write recorded it. nil-safe.
func (w *WriteTracker) rerecord(before, now map[string]int64) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for key, mtime := range now {
		if recorded, ok := w.written[key]; ok && recorded == before[key] {
			w.written[key] = mtime
		}
	}
}

// statMtime is path's mtime (UnixNano), or 0 when it cannot be stat'd — the
// value Record stores for a missing file.
func statMtime(path string) int64 {
	if info, err := os.Stat(path); err == nil {
		return info.ModTime().UnixNano()
	}
	return 0
}
