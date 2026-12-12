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

	// closed holds the documents plumb has closed on the server and whose answer to
	// that close it has not yet seen. See DocumentClosed.
	closed map[string]struct{}

	// Pull-diagnostics state (see invalidator_pull.go), also guarded by diagsMu.
	pullDiags     map[string][]protocol.Diagnostic // pull snapshot per URI
	pullResultIDs map[string]string                // last non-empty result ID per URI
	pullTimes     map[string]time.Time             // last pull update time per URI

	// pullGen is the pull-state generation counter. ClearPullState bumps it (a
	// server (re)start or workspace/diagnostic/refresh invalidates every result
	// ID this process issued). A pull caller captures the generation BEFORE the
	// request and passes it to RecordPullResultAt; a report whose generation no
	// longer matches is dropped rather than re-seeded, closing the window where an
	// in-flight pull completing just after a clear re-seeds a stale result ID from
	// the previous server generation.
	pullGen uint64
}

// NewInvalidator creates an Invalidator backed by c.
// Register its Handle method via adapter.Subscribe to receive notifications.
func NewInvalidator(c *Cache) *Invalidator {
	return &Invalidator{
		cache:         c,
		diags:         make(map[string][]protocol.Diagnostic),
		diagTimes:     make(map[string]time.Time),
		closed:        make(map[string]struct{}),
		pullDiags:     make(map[string][]protocol.Diagnostic),
		pullResultIDs: make(map[string]string),
		pullTimes:     make(map[string]time.Time),
	}
}

// Handle processes one server-initiated notification. It evicts cache entries
// and stores diagnostics on textDocument/publishDiagnostics; it is a no-op
// for all other methods.
func (inv *Invalidator) Handle(method string, params json.RawMessage) {
	if method != protocol.MethodPublishDiagnostics {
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
	if !inv.answersCloseLocked(p.URI, p.Diagnostics) {
		inv.diags[p.URI] = p.Diagnostics
		inv.diagTimes[p.URI] = time.Now()
	}
	inv.wakeLocked(p.URI)
}

// DocumentOpened tells the Invalidator that plumb is about to send didOpen for
// uri. It must be called BEFORE the notification goes out: the publish the open
// provokes can arrive before the caller's next line runs, and it is an analysis
// of the document that WaitDiagnostics is waiting for.
//
// It ends any close guard on uri (see DocumentClosed) and leaves what the server
// has already said about the document alone: a server that analyses closed files
// (gopls) has a report for it that stays good.
func (inv *Invalidator) DocumentOpened(uri string) {
	inv.diagsMu.Lock()
	defer inv.diagsMu.Unlock()
	delete(inv.closed, uri)
}

// DocumentClosed tells the Invalidator that plumb is about to send didClose for
// uri. Like DocumentOpened it must be called BEFORE the notification goes out.
//
// A server that analyses only the documents that are open (pyright by default)
// answers the close by clearing the document: an empty publishDiagnostics,
// because nothing about it is open any more. That is not an analysis of the file,
// yet Handle used to record it as one, and the diagnostics tool then answered
// "tracked and clean" for a file with an error in it. So a close leaves the
// document not tracked, which is the state that makes the diagnostics tool verify
// it again (open, wait, close), and the first EMPTY publish for it afterwards is
// taken as the server's answer to the close: it is not recorded. A publish with
// diagnostics in it is recorded as usual, which is what a server that analyses
// closed files (gopls) sends.
//
// Only the push snapshot is affected. A pull report answers a request plumb made
// and is not withdrawn by a close.
//
// One gap remains, by design. If plumb reopens a document before the server has
// answered the earlier close, DocumentOpened has already ended the guard (the
// open's own publish must count), so the close's late answer is recorded as the
// open's analysis. It takes two tool calls on the same file inside the server's
// reply time; telling the two publishes apart would take a document version on
// each open and each publish, which plumb neither sends nor reads.
func (inv *Invalidator) DocumentClosed(uri string) {
	inv.diagsMu.Lock()
	defer inv.diagsMu.Unlock()
	delete(inv.diags, uri)
	delete(inv.diagTimes, uri)
	inv.closed[uri] = struct{}{}
}

// answersCloseLocked reports whether a publish of diags for uri is the server's
// answer to a didClose plumb sent, and when it is, drops the snapshot so the
// document is not tracked: an answer that may sit behind a real publish (one the
// close crossed on the wire) must not leave that publish standing as the
// document's current state. A publish with diagnostics is never the answer and
// leaves the guard armed for the empty one still to come. The caller must hold
// diagsMu.
func (inv *Invalidator) answersCloseLocked(uri string, diags []protocol.Diagnostic) bool {
	if _, closed := inv.closed[uri]; !closed || len(diags) > 0 {
		return false
	}
	delete(inv.closed, uri)
	delete(inv.diags, uri)
	delete(inv.diagTimes, uri)
	return true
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
// deduplicated union of its push and pull snapshots. Returns nil if neither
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
// answer to a close plumb sent, see DocumentClosed) wakes it, finds the URI still
// not tracked, and it goes back to waiting for the analysis.
//
// The subscriber channel is registered while diagsMu is held, so no
// publishDiagnostics notification can be missed between the "not tracked"
// check and the channel registration.
func (inv *Invalidator) WaitDiagnostics(ctx context.Context, uri string) ([]protocol.Diagnostic, error) {
	for {
		ch := make(chan struct{}, 1)

		inv.diagsMu.Lock()
		if inv.trackedLocked(uri) {
			// Already reported on via either channel — serve the deduplicated
			// push+pull union rather than the push-only snapshot, so a URI a
			// pull-only server answered (no push ever arrives) is not left blocking.
			out := inv.mergedLocked(uri)
			inv.diagsMu.Unlock()
			return out, nil
		}
		inv.subscribeLocked(uri, ch)
		inv.diagsMu.Unlock()

		select {
		case <-ctx.Done():
			inv.unsubscribe(uri, ch)
			return nil, ctx.Err()
		case <-ch:
			inv.unsubscribe(uri, ch)
		}
	}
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
