package history

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// pauseWriterUntilCleanup holds the writer, and lets it go again when the test ends
// whether it resumed it or failed first: a store closed with its writer still held
// waits out the writer's grace period, which turns a failed assertion into a hang.
func pauseWriterUntilCleanup(t *testing.T, s *Store) {
	t.Helper()
	s.pauseWriter()
	t.Cleanup(func() {
		s.mu.Lock()
		held := s.pause != nil
		s.mu.Unlock()
		if held {
			s.resumeWriter()
		}
	})
}

// A writer already blocked in its select when the test pauses it must still be
// parked before pauseWriter returns. Before the hook handshook with the writer it
// took the next item first, so the queue had one more slot than the test counted
// and a drop the test relied on never happened (seen on macOS CI runners).
func TestPauseWriterParksAWriterAlreadyWaiting(t *testing.T) {
	s := openTestStore(t, Options{QueueSize: 1, OverflowCap: 1, BatchWait: time.Hour})
	if err := s.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond) // let the writer settle into its select
	pauseWriterUntilCleanup(t, s)
	p := filepath.Join(t.TempDir(), "f.txt")
	for i := range 3 {
		s.Enqueue(item(OpUpdate, p, []byte{byte('a' + i), '\n'}, []byte{byte('b' + i), '\n'}))
	}
	if s.LastDrop().IsZero() {
		t.Fatal("the third change fitted: the paused writer took one off the queue")
	}
}

// LastDrop is the store's own, in-memory record of its most recent drop: a reader
// of history.db sees a drop only once a later batch has persisted it.
func TestStoreLastDropIsTheMostRecentDropNotYetPersisted(t *testing.T) {
	s := openTestStore(t, Options{QueueSize: 1, OverflowCap: 1, BatchWait: time.Hour})
	if d := s.LastDrop(); !d.IsZero() {
		t.Fatalf("a new store has dropped at %v", d)
	}
	pauseWriterUntilCleanup(t, s)
	p := filepath.Join(t.TempDir(), "f.txt")
	write := func(i int) { s.Enqueue(item(OpUpdate, p, []byte{byte('a' + i), '\n'}, []byte{byte('b' + i), '\n'})) }
	write(0) // the channel
	write(1) // the overflow list
	if d := s.LastDrop(); !d.IsZero() {
		t.Fatalf("control: two changes fit, yet LastDrop = %v", d)
	}
	before := time.Now()
	write(2) // dropped
	first := s.LastDrop()
	if first.Before(before) {
		t.Fatalf("LastDrop = %v after a drop that happened at or after %v", first, before)
	}
	time.Sleep(2 * time.Millisecond)
	write(3) // dropped again
	if second := s.LastDrop(); !second.After(first) {
		t.Fatalf("LastDrop = %v, want the later drop, after %v", second, first)
	}
	// The writer persisting the drop must not forget it in memory: a reader takes the
	// later of this and what history.db holds.
	latest := s.LastDrop()
	s.resumeWriter()
	if err := s.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := s.LastDrop(); !got.Equal(latest) {
		t.Fatalf("LastDrop = %v after the writer persisted it, want %v", got, latest)
	}
}

// Pending is what lets a reader of history.db tell "no row for that write" from
// "the row is on its way".
func TestStorePendingCountsWhatIsAcceptedButNotYetSettled(t *testing.T) {
	s := openTestStore(t, Options{QueueSize: 2, OverflowCap: 2, BatchWait: time.Hour})
	if got := s.Pending(); got != 0 {
		t.Fatalf("a new store has %d pending", got)
	}
	s.pauseWriter() // nothing settles while paused
	p := filepath.Join(t.TempDir(), "f.txt")
	for i := range 3 { // two fit the channel, the third joins the overflow list
		s.Enqueue(item(OpUpdate, p, []byte{byte('a' + i), '\n'}, []byte{byte('b' + i), '\n'}))
	}
	if got := s.Pending(); got != 3 {
		t.Fatalf("pending = %d, want 3 (channel and overflow both count)", got)
	}
	// Past the overflow cap a change is dropped, and a drop is never pending: no
	// row is on its way for it.
	s.Enqueue(item(OpUpdate, p, []byte("x\n"), []byte("y\n"))) // fills the overflow list (cap 2)
	s.Enqueue(item(OpUpdate, p, []byte("y\n"), []byte("z\n"))) // dropped
	if got := s.Pending(); got != 4 {
		t.Fatalf("pending = %d, want 4 (the dropped change must not count)", got)
	}
	s.resumeWriter()
	if err := s.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := s.Pending(); got != 0 {
		t.Fatalf("pending = %d after Sync, want 0", got)
	}
}

func TestCoverage(t *testing.T) {
	t.Run("a nil or schema-less reader has none", func(t *testing.T) {
		var r *Reader
		c, err := r.Coverage()
		if err != nil || !c.Empty() || !c.LastDrop.IsZero() {
			t.Fatalf("nil reader: %+v, %v", c, err)
		}
	})

	t.Run("an empty history has none", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "history.db")
		s, err := Open(dbPath, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		r, err := OpenReadOnlyAt(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if c, err := r.Coverage(); err != nil || !c.Empty() {
			t.Fatalf("an empty history reported %+v, %v", c, err)
		}
	})

	t.Run("the oldest row is where it starts, and an undropped history has no drop", func(t *testing.T) {
		dbPath, _ := seedStore(t) // two rows, at 1000 ms and 2000 ms
		r, err := OpenReadOnlyAt(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		c, err := r.Coverage()
		if err != nil {
			t.Fatal(err)
		}
		if c.Empty() || c.First.UnixMilli() != 1000 {
			t.Fatalf("First = %v, want 1000 ms (the oldest, not the newest)", c.First)
		}
		if !c.LastDrop.IsZero() {
			t.Fatalf("LastDrop = %v on a history that dropped nothing", c.LastDrop)
		}
	})

	t.Run("a drop is visible", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "history.db")
		s, err := Open(dbPath, Options{QueueSize: 1, OverflowCap: 1, BatchWait: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		s.pauseWriter()
		p := filepath.Join(t.TempDir(), "f")
		before := time.Now()
		for range 5 {
			s.Enqueue(item(OpUpdate, p, []byte("a\n"), []byte("b\n")))
		}
		s.resumeWriter()
		if err := s.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		r, err := OpenReadOnlyAt(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		c, err := r.Coverage()
		if err != nil {
			t.Fatal(err)
		}
		if c.LastDrop.IsZero() || c.LastDrop.Before(before.Add(-time.Second)) {
			t.Fatalf("LastDrop = %v, want a time at or after %v", c.LastDrop, before)
		}
	})
}
