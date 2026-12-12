package cli

// conn_stale_attribution_marks_test.go — the two ways history.db can be missing a
// plumb write for a reason no row can show: it was recorded before history began
// (or was switched back on) after the caller read the file, or it was recorded and
// then pruned. Same rig as conn_stale_attribution_test.go: real sessions, the real
// write tools, the real history writer and a real history.db.
//
// "Outside plumb" is only a fair verdict for a change made while history was
// recording and not since pruned. Each unknown below has a control that keeps the
// verdict at "outside plumb" or at the peer, so neither answer is a constant.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/history"
)

// setGlobalHistory switches [history] enabled in the global config and publishes
// it, as an edit to the config file does: every live session re-applies its project.
func (r *attribRig) setGlobalHistory(on bool) {
	r.t.Helper()
	r.t.Setenv("XDG_CONFIG_HOME", r.t.TempDir())
	writeGlobalConfig(r.t, fmt.Sprintf("[history]\nenabled = %t\n", on))
	if err := r.store.Reload(); err != nil {
		r.t.Fatalf("reload the global config: %v", err)
	}
}

// pastAMillisecond lets the clock move past a millisecond boundary, so a moment
// taken after it is clearly after one taken before (history.db keeps whole
// milliseconds).
func pastAMillisecond() { time.Sleep(10 * time.Millisecond) }

// flush makes every write enqueued so far a row in history.db.
func (r *attribRig) flush() {
	r.t.Helper()
	if err := r.hs.store().Sync(context.Background()); err != nil {
		r.t.Fatalf("flush history: %v", err)
	}
}

// prune deletes every row recorded before the moment it is called, as
// `plumb history prune --before` does, and reports how many it removed.
func (r *attribRig) prune() int64 {
	r.t.Helper()
	r.flush()
	res, err := history.Prune(r.t.Context(), history.DBPath(), time.Now().Add(time.Millisecond), "")
	if err != nil {
		r.t.Fatalf("prune: %v", err)
	}
	return res.Changes
}

// A write the history recorded and a prune then removed leaves a chain that ends
// short of the file, which looks exactly like a change nothing recorded. It must
// say unknown, not blame an editor for what a peer did.
//
// Controls: a prune from before the caller read the file removed nothing the read
// does not already contain, so a native change after it is still outside plumb;
// and a chain that reaches the caller's read names the peer whether or not an older
// row was pruned.
func TestStaleAttribution_PrunedHistoryIsUnknown(t *testing.T) {
	t.Run("a pruned chain is unknown, never outside plumb", func(t *testing.T) {
		rig := newAttribRig(t)
		a, b := rig.session("a"), rig.session("b")
		path := rig.file("shared.txt", "alpha\nbeta\n")
		mtime, _ := rig.read(a, path)
		if out, err := rig.edit(b, path, "alpha", "alpha (B1)", nil); err != nil {
			t.Fatalf("B's first edit: %v\n%s", err, out)
		}
		rig.flush()
		pastAMillisecond()
		cut := time.Now()
		pastAMillisecond()
		if out, err := rig.edit(b, path, "alpha (B1)", "alpha (B2)", nil); err != nil {
			t.Fatalf("B's second edit: %v\n%s", err, out)
		}
		rig.flush()
		if res, err := history.Prune(t.Context(), history.DBPath(), cut, ""); err != nil || res.Changes != 1 {
			t.Fatalf("setup: the prune must remove B's first row only: %+v, %v", res, err)
		}

		msg := rig.refuse(a, path, "beta", "beta (A)", map[string]any{"expected_mtime": mtime})
		requireAll(t, msg, "cause: unknown (history pruned)")
		requireNone(t, msg, "outside plumb", "cause: peer", "cause: self")
	})

	t.Run("control: a prune from before the caller read the file is not in play", func(t *testing.T) {
		rig := newAttribRig(t)
		a, b := rig.session("a"), rig.session("b")
		path := rig.file("shared.txt", "alpha\nbeta\n")
		if out, err := rig.edit(b, path, "alpha", "alpha (B)", nil); err != nil {
			t.Fatalf("B's edit: %v\n%s", err, out)
		}
		if n := rig.prune(); n != 1 {
			t.Fatalf("setup: the prune must remove B's row, removed %d", n)
		}
		pastAMillisecond()
		mtime, _ := rig.read(a, path)
		rig.nativeWrite(path, "alpha (native)\nbeta\n")

		msg := rig.refuse(a, path, "beta", "beta (A)", map[string]any{"expected_mtime": mtime})
		requireAll(t, msg, "cause: outside plumb")
		requireNone(t, msg, "cause: unknown", "cause: peer")
	})

	t.Run("control: a chain that reaches the caller's read names the peer despite a prune", func(t *testing.T) {
		rig := newAttribRig(t)
		a, b := rig.session("a"), rig.session("b")
		old := rig.file("old.txt", "one\n")
		if out, err := rig.edit(b, old, "one", "two", nil); err != nil { // an older row, for the prune to remove
			t.Fatalf("B's older edit: %v\n%s", err, out)
		}
		if n := rig.prune(); n != 1 {
			t.Fatalf("setup: the prune must remove the older row, removed %d", n)
		}
		pastAMillisecond()
		path := rig.file("shared.txt", "alpha\nbeta\n")
		mtime, _ := rig.read(a, path)
		if out, err := rig.edit(b, path, "alpha", "alpha (B)", nil); err != nil {
			t.Fatalf("B's edit: %v\n%s", err, out)
		}

		msg := rig.refuse(a, path, "beta", "beta (A)", map[string]any{"expected_mtime": mtime})
		requireAll(t, msg, "cause: peer", b.sessionName())
		requireNone(t, msg, "cause: unknown", "outside plumb")
	})
}

// History switched on after the caller read the file cannot show a plumb write made
// before it, so a chain with no row is unknown, not outside plumb. The same goes for
// history switched off and on again: what was written while it was off is missing too.
//
// Controls: history that was already recording when the caller read the file still
// calls a genuine native change outside plumb, with no row anywhere (a first-row
// bound would call it unknown, and call every file's first change unknown with it); a
// first peer write after history began still names the peer; and a read made after
// history was switched back on is covered by it.
func TestStaleAttribution_HistoryBeginningAfterTheReadIsUnknown(t *testing.T) {
	const beginsAfter = "cause: unknown (history begins after your read)"

	t.Run("history switched on after the read is unknown", func(t *testing.T) {
		rig := newAttribRig(t)
		rig.setGlobalHistory(false)
		a := rig.session("a")
		path := rig.file("shared.txt", "alpha\nbeta\n")
		mtime, _ := rig.read(a, path)
		rig.nativeWrite(path, "alpha (native)\nbeta\n") // while history is off
		pastAMillisecond()
		rig.setGlobalHistory(true)

		msg := rig.refuse(a, path, "beta", "beta (A)", map[string]any{"expected_mtime": mtime})
		requireAll(t, msg, beginsAfter)
		requireNone(t, msg, "outside plumb", "cause: peer", "cause: self")
	})

	t.Run("history switched off and on again after the read is unknown", func(t *testing.T) {
		rig := newAttribRig(t)
		a := rig.session("a")
		path := rig.file("shared.txt", "alpha\nbeta\n")
		mtime, _ := rig.read(a, path)
		pastAMillisecond()
		rig.setGlobalHistory(false)
		rig.nativeWrite(path, "alpha (native)\nbeta\n")
		pastAMillisecond()
		rig.setGlobalHistory(true)

		msg := rig.refuse(a, path, "beta", "beta (A)", map[string]any{"expected_mtime": mtime})
		requireAll(t, msg, beginsAfter)
		requireNone(t, msg, "outside plumb", "cause: peer", "cause: self")
	})

	t.Run("control: a native change while history was recording is outside plumb", func(t *testing.T) {
		rig := newAttribRig(t)
		a := rig.session("a")
		path := rig.file("shared.txt", "alpha\nbeta\n")
		pastAMillisecond()
		mtime, _ := rig.read(a, path)
		rig.nativeWrite(path, "alpha (native)\nbeta\n") // no row exists anywhere in history

		msg := rig.refuse(a, path, "beta", "beta (A)", map[string]any{"expected_mtime": mtime})
		requireAll(t, msg, "cause: outside plumb")
		requireNone(t, msg, "cause: unknown", "cause: peer")
	})

	t.Run("control: the first peer write after history began names the peer", func(t *testing.T) {
		rig := newAttribRig(t)
		a, b := rig.session("a"), rig.session("b")
		path := rig.file("shared.txt", "alpha\nbeta\n")
		pastAMillisecond()
		mtime, _ := rig.read(a, path)
		if out, err := rig.edit(b, path, "alpha", "alpha (B)", nil); err != nil { // the first row history ever holds
			t.Fatalf("B's edit: %v\n%s", err, out)
		}

		msg := rig.refuse(a, path, "beta", "beta (A)", map[string]any{"expected_mtime": mtime})
		requireAll(t, msg, "cause: peer", b.sessionName())
		requireNone(t, msg, "cause: unknown", "outside plumb")
	})

	t.Run("control: a read made after history was switched back on is covered", func(t *testing.T) {
		rig := newAttribRig(t)
		a := rig.session("a")
		path := rig.file("shared.txt", "alpha\nbeta\n")
		rig.setGlobalHistory(false)
		pastAMillisecond()
		rig.setGlobalHistory(true)
		pastAMillisecond()
		mtime, _ := rig.read(a, path)
		rig.nativeWrite(path, "alpha (native)\nbeta\n")

		msg := rig.refuse(a, path, "beta", "beta (A)", map[string]any{"expected_mtime": mtime})
		requireAll(t, msg, "cause: outside plumb")
		requireNone(t, msg, "cause: unknown", "cause: peer")
	})
}
