package stats

import (
	"log/slog"
	"sync/atomic"
	"time"
)

const (
	// writerBufferSize bounds queued-but-unwritten commands. A sustained storm
	// that outpaces SQLite drops the overflow (counted) rather than blocking the
	// caller's response path.
	writerBufferSize = 2048
	// writerMaxBatch caps how many inserts ride in one transaction.
	writerMaxBatch = 256
	// writerFlushPeriod is the longest a buffered insert waits before commit.
	writerFlushPeriod = 200 * time.Millisecond
	// checkpointEvery counts flush ticks between WAL truncations (~30 s at the
	// flush period) so the WAL cannot grow unbounded between autocheckpoints.
	checkpointEvery = 150
)

// writerCommand is one unit of work for the writer goroutine: either an insert
// or a session rename. Exactly one field is non-nil.
type writerCommand struct {
	call     *Call
	rename   *renameCommand
	episodic *Episodic
	purge    *string // a namespace to purge (PLAN-520)
	use      *subsystemUse
}

// subsystemUse is one counted use of a non-tool subsystem (subsystem_uses.go).
type subsystemUse struct {
	subsystem Subsystem
	at        time.Time
	version   string
}

type renameCommand struct {
	sessionID string
	name      string
}

// Writer is the single owner of the read-write stats database. Every write
// funnels through one goroutine that batches inserts into transactions, so the
// writer never contends with itself — the cause of the SQLITE_BUSY storm under
// concurrent sessions.
//
// Concurrency: Record and RenameSession are safe for concurrent use and never
// block on SQLite (they enqueue onto a buffered channel). Close is called once
// at shutdown and drains the queue before returning.
type Writer struct {
	db   *DB
	ch   chan writerCommand
	stop chan struct{}
	done chan struct{}

	closed  atomic.Bool
	dropped atomic.Int64
	// loggedDropped is touched only by the writer goroutine (logDropped); it
	// tracks how many drops have already been reported so the warning logs the
	// new delta rather than re-counting.
	loggedDropped int64
}

// NewWriter opens the global stats database read-write and starts the writer
// goroutine. The caller owns the returned Writer and must Close it.
func NewWriter() (*Writer, error) {
	db, err := Open()
	if err != nil {
		return nil, err
	}
	w := newWriter(db, writerBufferSize)
	go w.run()
	return w, nil
}

// newWriter builds a Writer around an open DB without starting its goroutine.
// NewWriter is the production entry point; tests use this to size the buffer
// and exercise the drop path deterministically.
func newWriter(db *DB, buffer int) *Writer {
	return &Writer{
		db:   db,
		ch:   make(chan writerCommand, buffer),
		stop: make(chan struct{}),
		done: make(chan struct{}),
	}
}

// Record enqueues a call for batched insertion. Non-blocking: a full buffer
// drops the call and increments the drop counter rather than stalling.
func (w *Writer) Record(c Call) {
	if w == nil || w.closed.Load() {
		return
	}
	select {
	case w.ch <- writerCommand{call: &c}:
	default:
		w.dropped.Add(1)
	}
}

// RenameSession enqueues a session-name backfill, ordered behind any pending
// inserts so it names rows that are already stored.
func (w *Writer) RenameSession(sessionID, name string) {
	if w == nil || w.closed.Load() || sessionID == "" {
		return
	}
	select {
	case w.ch <- writerCommand{rename: &renameCommand{sessionID: sessionID, name: name}}:
	default:
		w.dropped.Add(1)
	}
}

// RecordEpisodic enqueues an episodic summary insert, ordered behind any pending
// tool-call inserts. Non-blocking: a full buffer drops it (counted).
func (w *Writer) RecordEpisodic(e Episodic) {
	if w == nil || w.closed.Load() || e.Workspace == "" {
		return
	}
	select {
	case w.ch <- writerCommand{episodic: &e}:
	default:
		w.dropped.Add(1)
	}
}

// PurgeNamespace enqueues the deletion of every row of namespace ns (PLAN-520),
// ordered behind the inserts already queued so they are purged too. It waits for
// room in the buffer rather than dropping: a lost purge would leave the
// namespace's rows behind for good.
func (w *Writer) PurgeNamespace(ns string) {
	if w == nil || w.closed.Load() || ns == "" {
		return
	}
	select {
	case w.ch <- writerCommand{purge: &ns}:
	case <-w.stop:
	}
}

// RecordSubsystemUse enqueues one use of subsystem s, stamped now with the
// running plumb version. Non-blocking: a full buffer drops it (counted).
func (w *Writer) RecordSubsystemUse(s Subsystem, version string) {
	if w == nil || w.closed.Load() {
		return
	}
	select {
	case w.ch <- writerCommand{use: &subsystemUse{subsystem: s, at: time.Now(), version: version}}:
	default:
		w.dropped.Add(1)
	}
}

// Dropped reports the cumulative number of commands dropped because the buffer
// was full. Exposed for tests and diagnostics.
func (w *Writer) Dropped() int64 {
	if w == nil {
		return 0
	}
	return w.dropped.Load()
}

// Close stops the writer, drains and flushes buffered work, truncates the WAL,
// and closes the database. Idempotent.
func (w *Writer) Close() {
	if w == nil || w.closed.Swap(true) {
		return
	}
	close(w.stop)
	<-w.done
	w.db.checkpoint()
	w.db.Close()
}

// applyOther runs one non-insert command, after the pending batch is flushed:
// a rename names rows already stored, an episodic insert follows the calls it
// summarises, and a namespace purge takes the namespace's queued rows too.
func (w *Writer) applyOther(cmd writerCommand) {
	switch {
	case cmd.rename != nil:
		if err := w.db.RenameSession(cmd.rename.sessionID, cmd.rename.name); err != nil {
			slog.Warn("stats: rename session failed", "session", cmd.rename.sessionID, "err", err)
		}
	case cmd.episodic != nil:
		if err := w.db.recordEpisodic(*cmd.episodic); err != nil {
			slog.Warn("stats: record episodic failed", "workspace", cmd.episodic.Workspace, "err", err)
		}
	case cmd.purge != nil:
		if _, err := w.db.PurgeNamespace(*cmd.purge); err != nil {
			slog.Warn("stats: purge namespace failed", "namespace", *cmd.purge, "err", err)
		}
	case cmd.use != nil:
		if err := w.db.recordSubsystemUse(cmd.use.subsystem, cmd.use.at, cmd.use.version); err != nil {
			slog.Warn("stats: record subsystem use failed", "subsystem", cmd.use.subsystem, "err", err)
		}
	}
}

// run accumulates inserts and commits them in batches — on the size threshold
// or the periodic tick — until Close signals stop, then drains and returns.
func (w *Writer) run() {
	defer close(w.done)
	ticker := time.NewTicker(writerFlushPeriod)
	defer ticker.Stop()

	batch := make([]Call, 0, writerMaxBatch)
	ticks := 0
	flush := func() {
		if len(batch) == 0 {
			return
		}
		skipped, err := w.db.RecordBatch(batch)
		if err != nil {
			slog.Warn("stats: batch insert failed", "n", len(batch), "err", err)
		}
		// A skipped row is telemetry that silently never existed. Nothing should
		// reach here — the daemon always supplies a workspace, session and tool —
		// so a non-zero count is a bug upstream, and the only way to learn of it
		// is to say so.
		if skipped > 0 {
			slog.Warn("stats: dropped unstorable rows from a batch", "skipped", skipped, "n", len(batch))
		}
		batch = batch[:0]
	}
	apply := func(cmd writerCommand) {
		switch {
		case cmd.call != nil:
			batch = append(batch, *cmd.call)
			if len(batch) >= writerMaxBatch {
				flush()
			}
		default:
			flush() // every other command acts on rows already inserted
			w.applyOther(cmd)
		}
	}

	for {
		select {
		case cmd := <-w.ch:
			apply(cmd)
		case <-ticker.C:
			flush()
			if ticks++; ticks >= checkpointEvery {
				w.db.checkpoint()
				ticks = 0
			}
			w.logDropped()
		case <-w.stop:
			w.drain(apply, flush)
			return
		}
	}
}

// drain consumes every buffered command without blocking, then flushes — the
// shutdown path, so a clean Close never loses queued stats.
func (w *Writer) drain(apply func(writerCommand), flush func()) {
	for {
		select {
		case cmd := <-w.ch:
			apply(cmd)
		default:
			flush()
			return
		}
	}
}

// logDropped emits a single warning carrying the newly-dropped count, so a
// sustained overflow is visible without one log line per dropped row.
func (w *Writer) logDropped() {
	if total := w.dropped.Load(); total > w.loggedDropped {
		slog.Warn("stats: dropped calls — write buffer full", "dropped", total-w.loggedDropped, "total", total)
		w.loggedDropped = total
	}
}
