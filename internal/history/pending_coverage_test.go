package history

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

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
