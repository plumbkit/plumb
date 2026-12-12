package cli

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/plumbkit/plumb/internal/history"
)

// historyStore is the daemon-global, lazily opened history writer (the
// statsStore pattern): opened on the first write, retried at most once a
// minute after a failure, so the daemon never fails because of history.
//
// Concurrency: safe for concurrent use; mu guards every field except those a
// rootMark guards for itself.
type historyStore struct {
	mu       sync.Mutex
	s        *history.Store
	closed   bool
	failedAt time.Time
	// disabled is set for the daemon's life when history.db was written by a
	// newer plumb: retrying cannot succeed until plumb is upgraded, so it is not
	// retried (or re-logged) every minute.
	disabled bool
	maxDiff  func() int64
	// marks is this store's view of history.db's marks, per project root
	// (history_store_marks.go).
	marks map[string]*rootMark
	// now is the clock the back-off and the marks read; nil is time.Now. A test sets
	// it so a retry window passes without a sleep.
	now func() time.Time
	// setRecording writes a root's marks; nil is history.SetRecording. A test sets it
	// to hold a write open and see what else gets in.
	setRecording func(path, root string, on bool, at time.Time) error
}

func newHistoryStore(maxDiff func() int64) *historyStore { return &historyStore{maxDiff: maxDiff} }

// clock is the time now, by the store's clock.
func (h *historyStore) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// retryAfter is how long a failure to use history.db is left alone before the next try.
const retryAfter = time.Minute

// usable reports whether history.db may be tried now (mu held).
func (h *historyStore) usable() bool {
	return !h.closed && !h.disabled && (h.failedAt.IsZero() || h.clock().Sub(h.failedAt) >= retryAfter)
}

// degrade records why history.db cannot be used (mu held): a file from a newer
// plumb for the daemon's life, any other failure for retryAfter. msg is the
// warning for the second kind.
func (h *historyStore) degrade(err error, msg string) {
	if errors.Is(err, history.ErrNewerSchema) {
		h.disabled = true
		slog.Warn("history: history.db was written by a newer plumb; write history is off until plumb is upgraded", "err", err)
		return
	}
	h.failedAt = h.clock()
	slog.Warn(msg, "err", err)
}

func (h *historyStore) store() *history.Store {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.s != nil || !h.usable() {
		return h.s
	}
	s, err := history.Open(history.DBPath(), history.Options{MaxDiffBytes: h.maxDiff})
	if err != nil {
		h.degrade(err, "history: cannot open history.db; recording disabled for now")
		return nil
	}
	h.s = s
	return s
}

// Enqueue hands it to the store (never blocks).
func (h *historyStore) Enqueue(it history.Item) {
	if s := h.store(); s != nil {
		s.Enqueue(it)
	}
}

// Close drains within 2 s (spec §9) and closes. Idempotent.
func (h *historyStore) Close() {
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	s := h.s
	h.s = nil
	h.mu.Unlock()
	if s == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.Close(ctx); err != nil {
		slog.Warn("history: close", "err", err)
	}
}
