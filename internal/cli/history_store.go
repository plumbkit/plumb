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
// Concurrency: safe for concurrent use; mu guards every field.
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
	// noted is the recording state last written to history.db's marks for each
	// project root, so a state already there costs one map read, not a database open.
	noted map[string]bool
}

func newHistoryStore(maxDiff func() int64) *historyStore { return &historyStore{maxDiff: maxDiff} }

// retryAfter is how long a failure to use history.db is left alone before the next try.
const retryAfter = time.Minute

// usable reports whether history.db may be tried now (mu held).
func (h *historyStore) usable() bool {
	return !h.closed && !h.disabled && (h.failedAt.IsZero() || time.Since(h.failedAt) >= retryAfter)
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
	h.failedAt = time.Now()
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

// noteRecording keeps history.db's marks in step with root's [history] enabled: on
// when history began recording there (kept as it was if it already was), off when it
// stopped, so a later on begins again. Stale-read attribution reads the marks to tell
// "no write recorded" from "history was not recording", so a state change must reach
// them before any later read does.
//
// A state already written costs a map read; a change is one short write, made
// without the lock so it never holds up Enqueue. A failure is logged and retried
// after retryAfter, and until then the project has no start mark, which reads as
// unknown. Safe on a nil receiver.
func (h *historyStore) noteRecording(root string, on bool) {
	if h == nil || root == "" {
		return
	}
	h.mu.Lock()
	prev, seen := h.noted[root]
	if (seen && prev == on) || !h.usable() {
		h.mu.Unlock()
		return
	}
	h.mu.Unlock()
	err := history.SetRecording(history.DBPath(), root, on, time.Now())
	h.mu.Lock()
	defer h.mu.Unlock()
	if err != nil {
		h.degrade(err, "history: cannot record the project's history marks; a stale-read refusal will answer unknown")
		return
	}
	if h.noted == nil {
		h.noted = make(map[string]bool)
	}
	h.noted[root] = on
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
