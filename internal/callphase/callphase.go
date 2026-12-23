// Package callphase times the phases of one tool call — lock wait, a git
// child, the language server's answer, rendering — so a slow call can say
// where its time went.
//
// The MCP handler attaches a Recorder to each call's context; code on the
// call's path wraps a phase in Begin(ctx, name) and calls the returned func
// when it ends; the stats hook reads the totals after the call. A context with
// no Recorder makes Begin a no-op that costs one context lookup, so code may
// time a phase unconditionally.
//
// Phases are totals by name: a phase entered twice (a retried write, two git
// children) adds up. Phases may nest or overlap, so their sum is not the call's
// duration and is never presented as one.
package callphase

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"
)

// Recorder accumulates phase durations for one call. Safe for concurrent use:
// a tool may time phases from goroutines it starts.
type Recorder struct {
	mu     sync.Mutex
	totals map[string]time.Duration
}

// The phase names plumb records. A name is a stable key in stats rows and in
// `plumb trace --json`: add new ones, never rename.
const (
	LockWait     = "lock_wait"     // waiting for a file's per-path write lock
	DirtyCheck   = "dirty_check"   // asking git whether a file has uncommitted changes
	CompileCheck = "compile_check" // compiling a write before it lands
	DiagBaseline = "diag_baseline" // snapshotting diagnostics before a write
	LSPNotify    = "lsp_notify"    // telling the language server a file changed
	DiagWait     = "diag_wait"     // waiting for post-write diagnostics
	Undo         = "undo"          // snapshotting the file for undo_edit (not the history.db write)
	Quality      = "quality"       // the quality runner's report on a written file
	Render       = "render"        // building the answer (diff, summary)
	GitChild     = "git"           // a git child process run in the foreground
)

type ctxKey struct{}

// With returns ctx carrying a new Recorder, and that Recorder.
func With(ctx context.Context) (context.Context, *Recorder) {
	r := &Recorder{totals: map[string]time.Duration{}}
	return context.WithValue(ctx, ctxKey{}, r), r
}

// From returns ctx's Recorder, or nil.
func From(ctx context.Context) *Recorder {
	if ctx == nil {
		return nil
	}
	r, _ := ctx.Value(ctxKey{}).(*Recorder)
	return r
}

// Begin starts timing phase name on ctx's Recorder and returns the func that
// ends it. Without a Recorder it returns a no-op.
func Begin(ctx context.Context, name string) func() {
	r := From(ctx)
	if r == nil {
		return func() {}
	}
	start := time.Now()
	return func() { r.Add(name, time.Since(start)) }
}

// Add records d against name. nil-safe; a negative d is ignored, and a zero
// one still marks the phase as entered.
func (r *Recorder) Add(name string, d time.Duration) {
	if r == nil || d < 0 {
		return
	}
	r.mu.Lock()
	r.totals[name] += d
	r.mu.Unlock()
}

// Names returns every phase entered, however briefly, sorted. Millis leaves
// sub-millisecond phases out; this is for asserting which code paths ran.
func (r *Recorder) Names() []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Sorted(maps.Keys(r.totals))
}

// Millis returns each phase's total in whole milliseconds, phases under 1 ms
// left out (they explain nothing about a slow call and only add bytes to every
// row). nil when there is nothing to report.
func (r *Recorder) Millis() map[string]int64 {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	totals := maps.Clone(r.totals)
	r.mu.Unlock()
	var out map[string]int64
	for name, d := range totals {
		if ms := d.Milliseconds(); ms >= 1 {
			if out == nil {
				out = map[string]int64{}
			}
			out[name] = ms
		}
	}
	return out
}
