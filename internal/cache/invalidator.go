package cache

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"sync"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// Invalidator subscribes to LSP server notifications, evicts cache entries
// when a document changes, and stores the latest diagnostics per document.
//
// It holds two independent per-URI snapshots: the PUSH snapshot (diags,
// populated by textDocument/publishDiagnostics via Handle) and the PULL snapshot
// (pullDiags, populated by textDocument/diagnostic reports via RecordPull*, see
// invalidator_pull.go). The readers below expose the deduplicated union of the
// two, so a URI reported by either channel — or both — presents as one view.
//
// Concurrency: Handle, the RecordPull* methods, and all accessor methods are
// safe for concurrent use; every field below is guarded by diagsMu.
//
// Waiter contract: only push notifications (Handle) wake WaitDiagnostics /
// WaitNextDiagnostics subscribers. The RecordPull* methods deliberately never
// signal subs — a pull is a client-initiated request/response, not a
// server-initiated event, and the post-write path relies on WaitNextDiagnostics
// meaning strictly "a new publishDiagnostics push arrived". A pull-mode caller
// reads the recorded snapshot directly (Diagnostics/AllDiagnostics) rather than
// waiting.
type Invalidator struct {
	cache     *Cache
	diagsMu   sync.RWMutex
	diags     map[string][]protocol.Diagnostic // push snapshot, keyed by document URI
	diagTimes map[string]time.Time             // last publishDiagnostics time per URI
	subs      map[string][]chan struct{}       // WaitDiagnostics subscribers

	// closes holds, per document, the closes the adapter has sent and the server has
	// not yet been heard to answer. See DocumentClosed.
	closes map[string]closeGuard
	// versioned is set once the server has published diagnostics carrying a document
	// version. A server that does is one whose publish without a version is not an
	// analysis of an open document. See DocumentClosed.
	versioned bool
	now       func() time.Time // time.Now; a test moves it past closeReplyWindow

	// lastPush is when the server last published for each document, whether or not
	// the publish was recorded. ambiguousSince is when it last published an empty
	// report for a reopened document that might have been the answer to a close
	// rather than an analysis, and nothing has been published since. settle and
	// ambiguity are how long WaitDiagnostics holds an empty report back after each.
	// See quietWaitLocked. lastPush and ambiguousSince are forgotten with the closes,
	// after closeGuardTTL (see sweepClosesLocked), and when the server restarts.
	lastPush       map[string]time.Time
	ambiguousSince map[string]time.Time
	settle         time.Duration
	ambiguity      time.Duration
	lastSweep      time.Time // when sweepClosesLocked last ran

	findings map[string][]protocol.Diagnostic // what Published returns; also guarded by diagsMu

	// Pull-diagnostics state (see invalidator_pull.go), also guarded by diagsMu.
	pullDiags     map[string][]protocol.Diagnostic // pull snapshot per URI
	pullResultIDs map[string]string                // last non-empty result ID per URI
	pullTimes     map[string]time.Time             // last pull update time per URI

	// What tells a complete pull report from the pushes around it (see
	// invalidator_complete.go). changeSeq counts the file changes the adapter has
	// announced, and takenIn is the latest of them the server is known to have taken in.
	// The maps hold the value of changeSeq when a complete report was asked for, that of
	// takenIn when the latest push arrived, and the documents the server has yet to
	// publish for.
	changeSeq    uint32
	takenIn      uint32
	completeAt   map[string]uint32
	pushedAt     map[string]uint32
	publishesDue map[string]time.Time

	// pullGen is the pull-state generation counter. ClearPullState bumps it (a
	// server (re)start or workspace/diagnostic/refresh invalidates every result
	// ID this process issued). A pull caller captures the generation BEFORE the
	// request and passes it to RecordPullResultAt; a report whose generation no
	// longer matches is dropped rather than re-seeded, closing the window where an
	// in-flight pull completing just after a clear re-seeds a stale result ID from
	// the previous server generation.
	pullGen uint32
}

// NewInvalidator creates an Invalidator backed by c.
// Register its Handle method via adapter.Subscribe to receive notifications.
func NewInvalidator(c *Cache) *Invalidator {
	return &Invalidator{
		cache:          c,
		diags:          make(map[string][]protocol.Diagnostic),
		diagTimes:      make(map[string]time.Time),
		findings:       make(map[string][]protocol.Diagnostic),
		closes:         make(map[string]closeGuard),
		now:            time.Now,
		lastPush:       make(map[string]time.Time),
		ambiguousSince: make(map[string]time.Time),
		settle:         settleQuiet,
		ambiguity:      closeReplyWindow,
		pullDiags:      make(map[string][]protocol.Diagnostic),
		pullResultIDs:  make(map[string]string),
		pullTimes:      make(map[string]time.Time),
		completeAt:     make(map[string]uint32),
		pushedAt:       make(map[string]uint32),
		publishesDue:   make(map[string]time.Time),
	}
}

// Handle processes one notification from the adapter. It evicts cache entries
// and stores diagnostics on textDocument/publishDiagnostics, and it applies the
// adapter's own notes that it has sent didOpen or didClose for a document (see
// DocumentOpened); it is a no-op for all other methods.
func (inv *Invalidator) Handle(method string, params json.RawMessage) {
	if inv.handleDocumentEvent(method, params) || method != protocol.MethodPublishDiagnostics {
		return
	}
	var p protocol.PublishDiagnosticsParams
	if err := json.Unmarshal(params, &p); err != nil {
		return
	}
	if p.URI == "" {
		return
	}
	inv.cache.InvalidateByPath(p.URI)

	inv.diagsMu.Lock()
	defer inv.diagsMu.Unlock()
	inv.versioned = inv.versioned || p.Version != nil
	inv.lastPush[p.URI] = inv.now()
	delete(inv.ambiguousSince, p.URI) // answersCloseLocked says whether this one is
	if !inv.answersCloseLocked(p) {
		inv.diags[p.URI] = p.Diagnostics
		inv.diagTimes[p.URI] = time.Now()
		if len(p.Diagnostics) > 0 {
			inv.findings[p.URI] = p.Diagnostics
		} else {
			delete(inv.findings, p.URI)
		}
	}
	inv.pushedLocked(p.URI)
	inv.wakeLocked(p.URI)
}

// wakeLocked wakes every waiter a publish for uri concerns: the ones waiting on
// uri, and the ones waiting on any file — which is what the cross-file sweep
// needs, since it cares that SOMETHING re-published, not which. A publish wakes
// them whether or not it was recorded: WaitNextDiagnostics means "the server has
// spoken", and WaitDiagnostics checks for itself that it has been given an
// analysis. The caller must hold diagsMu.
func (inv *Invalidator) wakeLocked(uri string) {
	inv.wakeSubscribersLocked(uri)
	if uri != AnyURI {
		inv.wakeSubscribersLocked(AnyURI)
	}
}

// wakeSubscribersLocked signals and clears every one-shot waiter on key. The
// caller must hold diagsMu.
func (inv *Invalidator) wakeSubscribersLocked(key string) {
	for _, ch := range inv.subs[key] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	delete(inv.subs, key)
}

// Diagnostics returns a copy of the latest diagnostics for the given URI: the
// deduplicated union of its push and pull snapshots, or the pull snapshot alone when
// it supersedes the push one (see mergedLocked). Returns nil if neither
// channel has reported on that URI yet.
func (inv *Invalidator) Diagnostics(uri string) []protocol.Diagnostic {
	inv.diagsMu.RLock()
	defer inv.diagsMu.RUnlock()
	return inv.mergedLocked(uri)
}

// WaitDiagnostics blocks until the language server publishes diagnostics for
// uri, then returns a copy. Returns immediately if uri is already tracked.
// Returns (nil, ctx.Err()) when the context is cancelled or times out.
//
// It returns only for a tracked URI: a publish that was not recorded (a server's
// answer to a close, see DocumentClosed) wakes it, finds the URI still not
// tracked, and it goes back to waiting for the analysis.
//
// An empty report is not given out at once. It says the file is clean, and a server
// that publishes in stages (gopls) opens with an empty one before the errors it is
// still working out, so the report is held back until the server has been quiet
// about the document (see quietWaitLocked); a publish that arrives meanwhile
// replaces it.
//
// The subscriber channel is registered while diagsMu is held, so no
// publishDiagnostics notification can be missed between the "not tracked"
// check and the channel registration.
func (inv *Invalidator) WaitDiagnostics(ctx context.Context, uri string) ([]protocol.Diagnostic, error) {
	diags, _, err := inv.await(ctx, uri, true)
	return diags, err
}

// SettledDiagnostics is WaitDiagnostics for a URI that is already tracked, when what
// the caller wants is to be sure the report it holds is the server's last word: it
// waits only for the server to settle (see WaitDiagnostics) and reports false the
// moment uri is not tracked, or stops being, rather than wait for an analysis that a
// close has made it start again. It also reports false when ctx ends first.
func (inv *Invalidator) SettledDiagnostics(ctx context.Context, uri string) ([]protocol.Diagnostic, bool) {
	diags, tracked, err := inv.await(ctx, uri, false)
	return diags, tracked && err == nil
}

// await is the loop behind WaitDiagnostics and SettledDiagnostics. A URI that is not
// tracked is waited for when waitUntracked says so, and otherwise reported as not
// tracked at once. It returns the diagnostics and whether the URI was tracked when
// they were taken.
func (inv *Invalidator) await(ctx context.Context, uri string, waitUntracked bool) ([]protocol.Diagnostic, bool, error) {
	for {
		ch := make(chan struct{}, 1)

		inv.diagsMu.Lock()
		var settling time.Duration
		if inv.trackedLocked(uri) {
			// Already reported on via either channel — serve the deduplicated
			// push+pull union rather than the push-only snapshot, so a URI a
			// pull-only server answered (no push ever arrives) is not left blocking.
			out := inv.mergedLocked(uri)
			if settling = inv.quietWaitLocked(uri, out); settling <= 0 {
				inv.diagsMu.Unlock()
				return out, true, nil
			}
		} else if !waitUntracked {
			inv.diagsMu.Unlock()
			return nil, false, nil
		}
		inv.subscribeLocked(uri, ch)
		inv.diagsMu.Unlock()

		err := waitFor(ctx, ch, settling)
		inv.unsubscribe(uri, ch)
		if err != nil {
			return nil, false, err
		}
	}
}

// waitFor blocks until ch is signalled, or d has passed when d is positive, or ctx
// is done, in which case it returns ctx's error.
func waitFor(ctx context.Context, ch <-chan struct{}, d time.Duration) error {
	var elapsed <-chan time.Time
	if d > 0 {
		timer := time.NewTimer(d)
		defer timer.Stop()
		elapsed = timer.C
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-ch:
	case <-elapsed:
	}
	return nil
}

// AnyURI is the sentinel key for a waiter that should be woken by the next
// diagnostics publish for ANY file. It cannot collide with a real URI: every
// real one carries a scheme, and an empty p.URI is rejected before it reaches
// the subscriber wake-up.
const AnyURI = ""

// WaitForAnyDiagnostics blocks until any file's diagnostics are republished, or
// ctx expires. It exists so the post-write cross-file sweep can wait for the
// dependent files to re-publish and then proceed IMMEDIATELY, instead of
// sleeping out a fixed grace period on every single edit.
func (inv *Invalidator) WaitForAnyDiagnostics(ctx context.Context) error {
	ch := make(chan struct{}, 1)

	inv.diagsMu.Lock()
	inv.subscribeLocked(AnyURI, ch)
	inv.diagsMu.Unlock()

	defer inv.unsubscribe(AnyURI, ch)

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-ch:
		return nil
	}
}

// WaitNextDiagnostics blocks until the language server publishes the next
// diagnostics notification for uri, then returns a copy. Unlike WaitDiagnostics
// it never returns immediately when the URI is already tracked — it always waits
// for the next publishDiagnostics push, making it suitable for post-write refresh
// where the cached (pre-write) snapshot must not be returned.
//
// On context cancellation or timeout the most-recent diagnostics for uri are
// returned alongside ctx.Err().
func (inv *Invalidator) WaitNextDiagnostics(ctx context.Context, uri string) ([]protocol.Diagnostic, error) {
	if uri == AnyURI {
		// Guard the sentinel: an empty URI would otherwise subscribe under the
		// wildcard key and be woken by an unrelated file's publish. No caller does
		// this today, but the collision would be silent if one ever did.
		return nil, errors.New("WaitNextDiagnostics: uri must not be empty")
	}
	ch := make(chan struct{}, 1)

	inv.diagsMu.Lock()
	inv.subscribeLocked(uri, ch)
	inv.diagsMu.Unlock()

	defer inv.unsubscribe(uri, ch)

	select {
	case <-ctx.Done():
		return inv.Diagnostics(uri), ctx.Err()
	case <-ch:
		return inv.Diagnostics(uri), nil
	}
}

// subscribeLocked registers ch as a one-shot waiter for uri's next diagnostics
// notification. The caller must hold diagsMu.
func (inv *Invalidator) subscribeLocked(uri string, ch chan struct{}) {
	if inv.subs == nil {
		inv.subs = make(map[string][]chan struct{})
	}
	inv.subs[uri] = append(inv.subs[uri], ch)
}

// unsubscribe removes ch from uri's waiter list, dropping the map entry when the
// last waiter leaves. It acquires diagsMu, so the caller must not hold it.
func (inv *Invalidator) unsubscribe(uri string, ch chan struct{}) {
	inv.diagsMu.Lock()
	defer inv.diagsMu.Unlock()
	chans := inv.subs[uri]
	for i, c := range chans {
		if c == ch {
			inv.subs[uri] = append(chans[:i], chans[i+1:]...)
			break
		}
	}
	if len(inv.subs[uri]) == 0 {
		delete(inv.subs, uri)
	}
}

// Tracked reports whether the language server has reported diagnostics for uri
// via either channel (a pushed publishDiagnostics or a pull report, including an
// empty full report — a real "no issues" answer), and plumb has not closed the
// document since (see DocumentClosed). It is cheaper than AllDiagnostics()[uri]
// for an existence check.
func (inv *Invalidator) Tracked(uri string) bool {
	inv.diagsMu.RLock()
	defer inv.diagsMu.RUnlock()
	return inv.trackedLocked(uri)
}

// trackedLocked reports whether either channel has reported on uri. The caller
// must hold diagsMu (read or write).
func (inv *Invalidator) trackedLocked(uri string) bool {
	if _, ok := inv.diags[uri]; ok {
		return true
	}
	_, ok := inv.pullDiags[uri]
	return ok
}

// AllDiagnostics returns a copy of every URI → diagnostics entry received so
// far, each as the deduplicated union of its push and pull snapshots.
func (inv *Invalidator) AllDiagnostics() map[string][]protocol.Diagnostic {
	inv.diagsMu.RLock()
	defer inv.diagsMu.RUnlock()
	out := make(map[string][]protocol.Diagnostic, len(inv.diags)+len(inv.pullDiags))
	for uri := range inv.diags {
		out[uri] = inv.mergedLocked(uri)
	}
	for uri := range inv.pullDiags {
		if _, done := out[uri]; !done {
			out[uri] = inv.mergedLocked(uri)
		}
	}
	return out
}

// AllDiagnosticTimes returns a copy of the last-received timestamp for each
// tracked URI — the more recent of its push and pull update times. Use
// alongside AllDiagnostics to detect entries that may be stale relative to the
// file's current mtime.
func (inv *Invalidator) AllDiagnosticTimes() map[string]time.Time {
	inv.diagsMu.RLock()
	defer inv.diagsMu.RUnlock()
	out := make(map[string]time.Time, len(inv.diagTimes)+len(inv.pullTimes))
	maps.Copy(out, inv.diagTimes)
	for k, v := range inv.pullTimes {
		if cur, ok := out[k]; !ok || v.After(cur) {
			out[k] = v
		}
	}
	return out
}
