package cli

// conn_stale_attribution_gaps_test.go — the ways history.db can be missing a write
// that did happen, and the rule that a missing write is "unknown", never "outside
// plumb". Same rig as conn_stale_attribution_test.go: real sessions, the real write
// tools, the real history writer and a real history.db.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/history"
	"github.com/plumbkit/plumb/internal/sqlitex"
)

// holdHistoryWriteLock takes the write lock on history.db from a second handle and
// holds it until the test ends, so the daemon's history writer stalls on a write it
// has already accepted. It is the practical way to make history lag from the cli
// package, which cannot pause the writer itself. The caller opens the store first
// (the file must exist) and the lock is released before the rig closes the store.
func holdHistoryWriteLock(t *testing.T) {
	t.Helper()
	db, err := sqlitex.Open(history.DBPath(), sqlitex.Options{MaxOpenConns: 1})
	if err != nil {
		t.Fatalf("open history.db for the lock: %v", err)
	}
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("lock connection: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "BEGIN EXCLUSIVE"); err != nil {
		t.Fatalf("take the history.db write lock: %v", err)
	}
	t.Cleanup(func() {
		_, _ = conn.ExecContext(ctx, "ROLLBACK")
		_ = conn.Close()
		_ = db.Close()
	})
}

// A peer's write that the history writer has accepted but not yet committed is a
// write history cannot show. The refusal then says unknown: reading the file's
// history before that row lands would find the chain unbroken-looking-empty and
// blame an editor, formatter or git for what a peer did. The lock below keeps the
// writer from committing, so flushHistory times out with the row still pending.
//
// Control: the same sequence with the writer free names the peer, so the lag is
// what changes the answer.
func TestStaleAttribution_LaggingHistoryIsUnknown(t *testing.T) {
	t.Run("a write still queued is unknown, never outside plumb", func(t *testing.T) {
		rig := newAttribRig(t)
		a, b := rig.session("a"), rig.session("b")
		path := rig.file("shared.txt", "alpha\nbeta\n")
		mtime, _ := rig.read(a, path)
		store := rig.hs.store()
		if store == nil {
			t.Fatal("the shared history store did not open")
		}
		holdHistoryWriteLock(t)

		if out, err := rig.edit(b, path, "alpha", "alpha (B)", nil); err != nil {
			t.Fatalf("B's edit: %v\n%s", err, out)
		}
		if got := store.Pending(); got != 1 {
			t.Fatalf("setup: B's write must still be queued behind the lock, Pending = %d", got)
		}

		msg := rig.refuseUnsettled(a, path, "beta", "beta (A)", map[string]any{"expected_mtime": mtime})
		requireAll(t, msg, "cause: unknown", "history unavailable")
		requireNone(t, msg, "outside plumb", "cause: peer", "cause: self")
	})

	t.Run("control: with the writer free the same sequence names the peer", func(t *testing.T) {
		rig := newAttribRig(t)
		a, b := rig.session("a"), rig.session("b")
		path := rig.file("shared.txt", "alpha\nbeta\n")
		mtime, _ := rig.read(a, path)
		if rig.hs.store() == nil {
			t.Fatal("the shared history store did not open")
		}

		if out, err := rig.edit(b, path, "alpha", "alpha (B)", nil); err != nil {
			t.Fatalf("B's edit: %v\n%s", err, out)
		}
		msg := rig.refuse(a, path, "beta", "beta (A)", map[string]any{"expected_mtime": mtime})
		requireAll(t, msg, "cause: peer", b.sessionName())
		requireNone(t, msg, "outside plumb", "cause: unknown")
	})
}

// leastFlushWait is the least a lookup may wait for its flush before it says history is
// not there yet: a little under writersFlushBudget, spelt out so a budget too short for a
// commit shows.
const leastFlushWait = 200 * time.Millisecond

// A lookup flushes the queue before it reads history.db. The store here commits
// nothing by itself for an hour, so only that flush can land B's write and let the
// refusal name B. On a loaded machine one lookup may run out of time before the
// commit; the refusal changes nothing, so it is asked again. But a lookup that gives
// up sooner did not wait for the flush, and that is a failure.
func TestStaleAttribution_ALookupFlushesTheQueue(t *testing.T) {
	rig := newAttribRig(t)
	store := rig.openHistory(history.Options{BatchWait: time.Hour})
	a, b := rig.session("a"), rig.session("b")
	path := rig.file("shared.txt", "alpha\nbeta\n")
	mtime, _ := rig.read(a, path)
	if out, err := rig.edit(b, path, "alpha", "alpha (B)", nil); err != nil {
		t.Fatalf("B's edit: %v\n%s", err, out)
	}
	if got := store.Pending(); got != 1 {
		t.Fatalf("setup: B's write must still be queued, Pending = %d", got)
	}

	var msg string
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		asked := time.Now()
		msg = rig.refuseUnsettled(a, path, "beta", "beta (A)", map[string]any{"expected_mtime": mtime})
		if !strings.Contains(msg, "history unavailable") {
			break
		}
		if took := time.Since(asked); took < leastFlushWait {
			t.Fatalf("the lookup gave up on the flush after %v, want it to wait at least %v:\n%s", took, leastFlushWait, msg)
		}
		time.Sleep(300 * time.Millisecond) // a refused edit counts against the write rate limit
	}
	requireAll(t, msg, "cause: peer", b.sessionName())
	requireNone(t, msg, "outside plumb", "cause: unknown")
}

// The first refusal after a daemon starts can come before any write has opened the
// history store, so the lookup opens it. The rig's settle does that ahead of every
// other refusal here, which would hide a lookup that did not.
func TestStaleAttribution_ALookupOpensTheStore(t *testing.T) {
	rig := newAttribRig(t)
	a := rig.session("a")
	if rig.hs.s != nil {
		t.Fatal("setup: the shared history store is already open")
	}
	if !a.flushHistory(context.Background()) {
		t.Fatal("the lookup's flush reported nothing to read, want it to open the store")
	}
	if rig.hs.s == nil {
		t.Fatal("the lookup's flush left the shared history store closed")
	}
}

// openHistory swaps the rig's shared store for one opened with opts. Call it before
// any write.
func (r *attribRig) openHistory(opts history.Options) *history.Store {
	r.t.Helper()
	if r.hs.s != nil {
		r.t.Fatal("the shared history store is already open")
	}
	s, err := history.Open(history.DBPath(), opts)
	if err != nil {
		r.t.Fatalf("open the history store: %v", err)
	}
	r.hs.s = s
	return s
}

// overflowingHistory swaps the rig's shared store for one that keeps one queued
// change as an overflow marker and drops the next, and never flushes by itself, so
// a drop is two writes with nothing between them. Call it before any write.
func (r *attribRig) overflowingHistory() *history.Store {
	r.t.Helper()
	return r.openHistory(history.Options{QueueSize: 1, OverflowCap: 1, MaxQueuedBytes: 1, BatchWait: time.Hour})
}

// editTwice is two edits by s: the first is kept (as the one overflow marker), the
// second is dropped by an overflowing store, so history ends at the first while the
// file holds the second.
func (r *attribRig) editTwice(s *connSession, path string) {
	r.t.Helper()
	for _, e := range [][2]string{{"alpha", "alpha (B1)"}, {"alpha (B1)", "alpha (B2)"}} {
		if out, err := r.edit(s, path, e[0], e[1], nil); err != nil {
			r.t.Fatalf("edit %q: %v\n%s", e[1], err, out)
		}
	}
}

// A peer's newest write that the history writer dropped leaves no row, and no later
// row carries the gap flag either, so the chain ends one write short of the file. That
// must read as unknown: calling it "outside plumb" would blame an editor for what a
// peer did.
//
// Controls, in both directions: the same store with no drop names the peer; a drop
// from before the caller read the file is not in play and the verdict stays outside
// plumb; and a drop only history.db remembers (an earlier run) still counts.
func TestStaleAttribution_DroppedNewestWriteIsUnknown(t *testing.T) {
	t.Run("a dropped newest write is unknown, never outside plumb", func(t *testing.T) {
		rig := newAttribRig(t)
		store := rig.overflowingHistory()
		a, b := rig.session("a"), rig.session("b")
		path := rig.file("shared.txt", "alpha\nbeta\n")
		mtime, _ := rig.read(a, path)
		rig.editTwice(b, path)
		if store.LastDrop().IsZero() {
			t.Fatal("setup: B's second write must have been dropped")
		}

		msg := rig.refuse(a, path, "beta", "beta (A)", map[string]any{"expected_mtime": mtime})
		requireAll(t, msg, "cause: unknown", "history dropped a write")
		requireNone(t, msg, "outside plumb", "cause: peer")
	})

	t.Run("control: the same store with no drop names the peer", func(t *testing.T) {
		rig := newAttribRig(t)
		store := rig.overflowingHistory()
		a, b := rig.session("a"), rig.session("b")
		path := rig.file("shared.txt", "alpha\nbeta\n")
		mtime, _ := rig.read(a, path)
		if out, err := rig.edit(b, path, "alpha", "alpha (B1)", nil); err != nil {
			t.Fatalf("B's edit: %v\n%s", err, out)
		}
		if !store.LastDrop().IsZero() {
			t.Fatal("control: one write must not drop")
		}

		msg := rig.refuse(a, path, "beta", "beta (A)", map[string]any{"expected_mtime": mtime})
		requireAll(t, msg, "cause: peer", b.sessionName())
		requireNone(t, msg, "outside plumb", "cause: unknown")
	})

	t.Run("control: a drop before the caller read the file is not in play", func(t *testing.T) {
		rig := newAttribRig(t)
		store := rig.overflowingHistory()
		a, b := rig.session("a"), rig.session("b")
		path := rig.file("shared.txt", "alpha\nbeta\n")
		rig.editTwice(b, path)
		if store.LastDrop().IsZero() {
			t.Fatal("setup: B's second write must have been dropped")
		}
		// A reads what the dropped write left. The pause keeps the read clearly after the
		// drop on a clock that can tie within a millisecond.
		time.Sleep(10 * time.Millisecond)
		mtime, _ := rig.read(a, path)
		rig.nativeWrite(path, "alpha (native)\nbeta\n")

		msg := rig.refuse(a, path, "beta", "beta (A)", map[string]any{"expected_mtime": mtime})
		requireAll(t, msg, "cause: outside plumb")
		requireNone(t, msg, "cause: unknown", "cause: peer")
	})

	t.Run("a drop only history.db remembers still counts", func(t *testing.T) {
		rig := newAttribRig(t)
		store := rig.overflowingHistory()
		a, b := rig.session("a"), rig.session("b")
		path := rig.file("shared.txt", "alpha\nbeta\n")
		mtime, _ := rig.read(a, path)
		rig.editTwice(b, path)
		tok := map[string]any{"expected_mtime": mtime}
		requireAll(t, rig.refuse(a, path, "beta", "beta (A)", tok), "history dropped a write") // flushes the drop into meta

		// A restarted daemon: a new store that has dropped nothing itself.
		if err := store.Close(context.Background()); err != nil {
			t.Fatalf("close the first store: %v", err)
		}
		fresh, err := history.Open(history.DBPath(), history.Options{})
		if err != nil {
			t.Fatal(err)
		}
		rig.hs.s = fresh
		if !fresh.LastDrop().IsZero() {
			t.Fatal("setup: the new store has dropped nothing in this run")
		}

		msg := rig.refuse(a, path, "beta", "beta (A)", tok)
		requireAll(t, msg, "cause: unknown", "history dropped a write")
		requireNone(t, msg, "outside plumb")
	})
}

// historyCoverage's LastDrop is the later of the store's own record and history.db's,
// and it says false when there is no store or no readable file to ask.
func TestHistoryCoverage(t *testing.T) {
	ctx := context.Background()
	coverage := func(rig *attribRig, s *connSession) (history.Coverage, bool) {
		return s.historyCoverage(ctx, filepath.Join(rig.root, "f"))
	}
	t.Run("no store cannot say", func(t *testing.T) {
		rig := newAttribRig(t)
		s := rig.session("a")
		s.historyStore = nil
		if cov, ok := coverage(rig, s); ok || cov != (history.Coverage{}) {
			t.Fatalf("got (%v, %v), want (zero, false)", cov, ok)
		}
	})
	t.Run("a store that has dropped nothing says so", func(t *testing.T) {
		rig := newAttribRig(t)
		rig.hs.store() // open history.db
		if cov, ok := coverage(rig, rig.session("a")); !ok || !cov.LastDrop.IsZero() {
			t.Fatalf("got (%v, %v), want no drop and true", cov, ok)
		}
	})
	t.Run("a history.db that is gone cannot say", func(t *testing.T) {
		rig := newAttribRig(t)
		rig.hs.store() // open history.db
		s := rig.session("a")
		if _, ok := coverage(rig, s); !ok {
			t.Fatal("control: a present history.db answers")
		}
		if err := os.Remove(history.DBPath()); err != nil {
			t.Fatal(err)
		}
		if cov, ok := coverage(rig, s); ok || cov != (history.Coverage{}) {
			t.Fatalf("got (%v, %v), want (zero, false): the file that records drops is gone", cov, ok)
		}
	})
	t.Run("a history.db that cannot be read cannot say", func(t *testing.T) {
		rig := newAttribRig(t)
		rig.hs.store() // open history.db
		s := rig.session("a")
		if _, ok := coverage(rig, s); !ok {
			t.Fatal("control: a readable history.db answers")
		}
		db, err := sqlitex.Open(history.DBPath(), sqlitex.Options{MaxOpenConns: 1})
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec("DROP TABLE changes"); err != nil {
			t.Fatalf("break history.db: %v", err)
		}
		if cov, ok := coverage(rig, s); ok || cov != (history.Coverage{}) {
			t.Fatalf("got (%v, %v), want (zero, false): a drop that cannot be read cannot be ruled out", cov, ok)
		}
	})
	t.Run("a drop the store has not yet persisted is still reported", func(t *testing.T) {
		rig := newAttribRig(t)
		store := rig.overflowingHistory()
		change := history.Change{Op: history.OpCreate, Kind: history.KindFile, Path: filepath.Join(rig.root, "f"), After: history.SideFromBytes([]byte("xx"))}
		before := time.Now()
		for range 2 { // the first is kept as the one overflow marker, the second dropped
			store.Enqueue(history.Item{Change: change, Workspace: rig.root})
		}
		mem := store.LastDrop()
		if mem.Before(before) {
			t.Fatal("setup: the second enqueue must have dropped")
		}
		// Nothing has been flushed, so history.db knows of no drop: the answer can only
		// come from the store itself.
		cov, ok := coverage(rig, rig.session("a"))
		if !ok || !cov.LastDrop.Equal(mem) {
			t.Fatalf("got (%v, %v), want the store's own drop %v", cov, ok, mem)
		}
	})
}
