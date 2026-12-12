package cli

// history_store_marks.go — keeping history.db's start marks in step with each
// project's [history] enabled. Stale-read attribution reads them to tell "no write
// was recorded" from "history was not recording", so a switch must reach them before
// any later read does, and what this store believes the marks hold must never drift
// from what they do.

import (
	"sync"
	"sync/atomic"

	"github.com/plumbkit/plumb/internal/history"
)

// markState is what this store knows history.db's marks hold for one root.
type markState uint8

const (
	markUnknown markState = iota // nothing written by this store yet
	markOn                       // a start is marked
	markOff                      // no start is marked
	// markOffOwed is an off that was asked for and not written (the write failed, or
	// history.db was backing off): the marks may still show the old start.
	markOffOwed
)

// is reports whether the state is already the one on asks for.
func (m markState) is(on bool) bool {
	return (on && m == markOn) || (!on && m == markOff)
}

// rootMark is one project root's marks, as this store keeps them.
//
// Concurrency: want is atomic; state is guarded by write, which is held across
// every marks write for the root, so writes for it land one at a time.
type rootMark struct {
	write sync.Mutex
	want  atomic.Bool // the newest state asked for, stored before write is taken
	state markState
}

// markFor is root's marks, made on first use.
func (h *historyStore) markFor(root string) *rootMark {
	h.mu.Lock()
	defer h.mu.Unlock()
	rm := h.marks[root]
	if rm == nil {
		if h.marks == nil {
			h.marks = make(map[string]*rootMark)
		}
		rm = &rootMark{}
		h.marks[root] = rm
	}
	return rm
}

// noteRecording keeps history.db's marks in step with root's [history] enabled: on
// when history began recording there (kept as it was if it already was), off when it
// stopped, so a later on begins again.
//
// A state already written costs a map read; a change is one short write under the
// root's own lock, never the store's, so it holds up neither Enqueue nor another
// root. Calls for a root are serial and the newest request wins, whichever call gets
// the lock first, so a slow on that was asked for before an off cannot land after
// it. A failure is logged and retried after retryAfter; until then the project may
// have no start mark, which reads as unknown, and an off that did not land is
// remembered (markOffOwed) so the on that follows still begins history again
// instead of keeping a start from before history was off. Safe on a nil receiver.
func (h *historyStore) noteRecording(root string, on bool) {
	if h == nil || root == "" {
		return
	}
	h.apply(h.request(root, on), root)
}

// request records that root should now be on and returns its marks. It is the
// ordering point: the newest request is the one apply acts on.
func (h *historyStore) request(root string, on bool) *rootMark {
	rm := h.markFor(root)
	rm.want.Store(on)
	return rm
}

// apply brings root's marks to the newest state asked for.
func (h *historyStore) apply(rm *rootMark, root string) {
	rm.write.Lock()
	defer rm.write.Unlock()
	on := rm.want.Load()
	if rm.state.is(on) {
		return
	}
	h.mu.Lock()
	usable := h.usable()
	h.mu.Unlock()
	if usable {
		err := h.writeMarks(rm, root, on)
		if err == nil {
			return
		}
		h.mu.Lock()
		h.degrade(err, "history: cannot record the project's history marks; a stale-read refusal will answer unknown")
		h.mu.Unlock()
	}
	if !on {
		rm.state = markOffOwed
	}
}

// writeMarks writes root's marks to on and records what landed in rm (write held).
func (h *historyStore) writeMarks(rm *rootMark, root string, on bool) error {
	path, at := history.DBPath(), h.clock()
	set := h.setRecording
	if set == nil {
		set = history.SetRecording
	}
	if on && rm.state == markOffOwed {
		// The off that never landed left the old start in place, and an on keeps an
		// existing start: land the off first so this on begins history again.
		if err := set(path, root, false, at); err != nil {
			return err
		}
		rm.state = markOff
	}
	if err := set(path, root, on, at); err != nil {
		return err
	}
	rm.state = markOff
	if on {
		rm.state = markOn
	}
	return nil
}
