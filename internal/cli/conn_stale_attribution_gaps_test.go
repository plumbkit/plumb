package cli

// conn_stale_attribution_gaps_test.go — the ways history.db can be missing a write
// that did happen, and the rule that a missing write is "unknown", never "outside
// plumb". Same rig as conn_stale_attribution_test.go: real sessions, the real write
// tools, the real history writer and a real history.db.

import (
	"context"
	"testing"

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

		msg := rig.refuse(a, path, "beta", "beta (A)", map[string]any{"expected_mtime": mtime})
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
