package cli

// history_store_marks_flow_test.go — how noteRecording behaves over time: the
// one-minute back-off (driven by an injected clock, never a sleep), an off that did
// not land, requests that overtake each other, and a root first met by a write.

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/history"
)

// newFakeClock is namespaces_test.go's settable clock, set to a whole millisecond
// (history.db keeps no finer time).
func newFakeClock() *fakeClock {
	c := &fakeClock{}
	c.t.Store(time.UnixMilli(1_790_000_000_000).UnixNano())
	return c
}

// dataDirs is a data directory history.db lives in, and a way to make it unusable
// and usable again: XDG_DATA_HOME names the directory, or a regular file, which no
// database can be created under.
type dataDirs struct {
	t           *testing.T
	good, block string
}

func newDataDirs(t *testing.T) *dataDirs {
	t.Helper()
	d := &dataDirs{t: t, good: t.TempDir(), block: filepath.Join(t.TempDir(), "file")}
	if err := os.WriteFile(d.block, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	d.heal()
	return d
}

func (d *dataDirs) heal()  { d.t.Helper(); d.t.Setenv("XDG_DATA_HOME", d.good) }
func (d *dataDirs) wreck() { d.t.Helper(); d.t.Setenv("XDG_DATA_HOME", d.block) }

// A failure to write the marks is not retried until retryAfter has passed. The
// clock is the test's, so the window passes without a sleep and a retry that never
// comes is told from one that is only slow.
func TestNoteRecordingRetriesAfterTheBackOff(t *testing.T) {
	dirs, clock, root := newDataDirs(t), newFakeClock(), t.TempDir()
	base := clock.now()
	h := newHistoryStore(nil)
	h.now = clock.now

	dirs.wreck()
	h.noteRecording(root, true) // fails: the back-off starts at base
	dirs.heal()

	clock.advance(retryAfter - time.Second)
	h.noteRecording(root, true)
	if _, err := os.Stat(history.DBPath()); !os.IsNotExist(err) {
		t.Fatalf("inside the back-off history.db was tried again: %v", err)
	}

	clock.advance(2 * time.Second) // retryAfter + 1s since the failure
	h.noteRecording(root, true)
	if got := startedAt(t, root); !got.Equal(base.Add(retryAfter + time.Second)) {
		t.Errorf("start = %v, want %v: the retry after the back-off must happen and stamp the time it did", got, base.Add(retryAfter+time.Second))
	}
}

// An off that is asked for and does not land leaves history.db's old start in place,
// and an on keeps an existing start. If the store believed it had written the off,
// the on that follows would be skipped as already on, or would keep that start;
// either way a read made while history was off would read as covered.
func TestAnOffThatDoesNotLandIsNotForgotten(t *testing.T) {
	const gap = 2 * retryAfter
	for _, tc := range []struct {
		name string
		// failOff makes the off request fail or be skipped, and says what the clock
		// has done by the time it is made.
		failOff func(t *testing.T, dirs *dataDirs, h *historyStore, clock *fakeClock, root string)
	}{
		{"the write fails", func(t *testing.T, dirs *dataDirs, h *historyStore, _ *fakeClock, root string) {
			t.Helper()
			dirs.wreck()
			h.noteRecording(root, false)
			dirs.heal()
		}},
		{"history.db is backing off", func(t *testing.T, dirs *dataDirs, h *historyStore, clock *fakeClock, root string) {
			t.Helper()
			dirs.wreck()
			h.noteRecording(t.TempDir(), true) // another project's failure starts the back-off
			dirs.heal()
			clock.advance(time.Second)
			h.noteRecording(root, false) // skipped: nothing is tried while backing off
			if got := startedAt(t, root); got.IsZero() {
				t.Fatal("setup: the skipped off must not have landed")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dirs, clock, root := newDataDirs(t), newFakeClock(), t.TempDir()
			h := newHistoryStore(nil)
			h.now = clock.now

			h.noteRecording(root, true)
			first := startedAt(t, root)
			if first.IsZero() {
				t.Fatal("setup: history switched on left no start mark")
			}
			clock.advance(time.Second)
			tc.failOff(t, dirs, h, clock, root)
			if st := h.markFor(root).state; st == markOn {
				t.Fatal("an off that did not land left the store believing the mark is on")
			}

			clock.advance(gap) // past the back-off
			h.noteRecording(root, true)
			if got := startedAt(t, root); !got.After(first) {
				t.Errorf("start = %v after history was off and on again, want later than %v: "+
					"the old start would cover a read made while it was off", got, first)
			}
		})
	}
	t.Run("control: an off that lands is not owed", func(t *testing.T) {
		newDataDirs(t)
		h, root := newHistoryStore(nil), t.TempDir()
		h.noteRecording(root, true)
		h.noteRecording(root, false)
		if st := h.markFor(root).state; st != markOff {
			t.Errorf("state = %d after a landed off, want markOff", st)
		}
	})
}

// The newest request for a root is the one that is applied, whichever call gets to
// write first. An on that was asked for before an off, and is slow to reach the
// lock, must not land after it and leave the mark on while history is off: the next
// real on would then be skipped as already on.
func TestNoteRecordingAppliesTheNewestRequest(t *testing.T) {
	newDataDirs(t)
	root := t.TempDir()
	if err := history.SetRecording(history.DBPath(), t.TempDir(), true, time.Now()); err != nil {
		t.Fatal(err) // gives the file the marks are read from
	}
	h := newHistoryStore(nil)

	stale := h.request(root, true) // asked for first ...
	h.request(root, false)         // ... then overtaken by an off ...
	h.apply(stale, root)           // ... which lands, ...
	h.apply(stale, root)           // ... before the slow on gets to write.
	if got := startedAt(t, root); !got.IsZero() {
		t.Errorf("start = %v, want none: a stale on landed after the off", got)
	}
	if st := h.markFor(root).state; st != markOff {
		t.Errorf("state = %d, want markOff", st)
	}

	// Control: the same two requests the other way round do end on.
	h.request(root, false)
	h.request(root, true)
	h.apply(h.markFor(root), root)
	if got := startedAt(t, root); got.IsZero() {
		t.Error("control: an on that is the newest request must be marked")
	}
}

// Requests for one root from many callers leave the mark and the store's belief
// agreeing, and under -race touch the root's state only under its lock.
func TestNoteRecordingIsSerialPerRoot(t *testing.T) {
	newDataDirs(t)
	root := t.TempDir()
	if err := history.SetRecording(history.DBPath(), t.TempDir(), true, time.Now()); err != nil {
		t.Fatal(err) // the file exists whatever order the requests land in
	}
	h := newHistoryStore(nil)

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := range 12 {
				h.noteRecording(root, (g+i)%2 == 0)
			}
		}(g)
	}
	wg.Wait()

	rm := h.markFor(root)
	rm.write.Lock()
	state := rm.state
	rm.write.Unlock()
	if on := !startedAt(t, root).IsZero(); on != (state == markOn) {
		t.Errorf("the mark is on = %v but the store believes state %d: the two drifted apart", on, state)
	}
}

// A project first reached by a write (an absolute path into a sibling of the
// pinned project, never attached) goes through historyConfigFor, not the attach
// path, and is marked there. Otherwise the first refusal in it would find no start
// and could only say "unavailable", or, with a stale mark, "outside plumb".
func TestHistoryConfigForMarksAProjectFirstSeenByAWrite(t *testing.T) {
	t.Run("recording", func(t *testing.T) {
		rig := newAttribRig(t)
		s := rig.session("a")
		sibling := freshTempDir(t)
		mustGitDir(t, sibling)
		if got := startedAt(t, sibling); !got.IsZero() {
			t.Fatalf("setup: %s already has a start %v", sibling, got)
		}
		if !s.historyConfigFor(sibling).Enabled {
			t.Fatal("setup: history is on by default")
		}
		if got := startedAt(t, sibling); got.IsZero() {
			t.Error("a write into a project first seen there left no start mark")
		}
	})
	t.Run("control: not recording", func(t *testing.T) {
		rig := newAttribRig(t)
		rig.setGlobalHistory(false)
		s := rig.session("a")
		sibling := freshTempDir(t)
		mustGitDir(t, sibling)
		if s.historyConfigFor(sibling).Enabled {
			t.Fatal("setup: history is off globally")
		}
		if got := startedAt(t, sibling); !got.IsZero() {
			t.Errorf("a project with history off was marked as recording from %v", got)
		}
	})
}
