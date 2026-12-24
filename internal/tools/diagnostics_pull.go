package tools

// diagnostics_pull.go — the mode-aware pull half of the diagnostics tool.
// When the connection's resolved diagnostics mode for a URI is "pull" or
// "hybrid" (a negotiated, config-gated outcome — see [lsp.<lang>] diagnostics),
// the tool pulls on demand via textDocument/diagnostic instead of relying on
// pushed publishDiagnostics, records the results in the session cache (result
// IDs included), and serves the merged view. Push mode keeps the historical
// open-and-wait behaviour byte for byte.
//
// SAFETY INVARIANT (card product-contract #4): a pull failure must NEVER turn
// a clean cache into a false "No issues" result. Every error path below either
// falls back to the push machinery only after a genuine downgrade (-32601) or
// degrades explicitly: the error text is surfaced, cached diagnostics are
// shown clearly labelled, and an empty cache is reported as UNVERIFIED.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
)

// Resolved diagnostics-mode vocabulary (the pool's product-contract strings;
// internal/tools cannot import internal/cli without inverting the layering).
const (
	diagModePush   = "push"
	diagModePull   = "pull"
	diagModeHybrid = "hybrid"
)

// maxConcurrentPulls bounds how many textDocument/diagnostic requests a
// multi-URI query keeps in flight at once.
const maxConcurrentPulls = 4

// diagnosticsModer exposes the per-URI resolved diagnostics mode. The session
// routing proxy implements it; older or narrow openers do not, which reads as
// mode "" (push behaviour).
type diagnosticsModer interface {
	DiagnosticsMode(uri string) string
}

// workspacePuller is the optional workspace-pull surface of the opener. uri
// selects the owning server ("" = the connection's primary).
type workspacePuller interface {
	DiagnosticCapabilities(uri string) (interFileDependencies, workspaceDiagnostics bool)
	WorkspaceDiagnostic(ctx context.Context, uri string, params protocol.WorkspaceDiagnosticParams) (*protocol.WorkspaceDiagnosticReport, error)
}

// pullStateSource is the pull-recording surface of the diagnostics source.
// *cache.Invalidator implements it natively; the session lsppool.RoutingInvProxy
// implements it with per-URI routing.
type pullStateSource interface {
	PullResultID(uri string) (string, bool)
	RecordPullResult(uri string, report protocol.DocumentDiagnosticReport) (applied, unresolved []string)
	AllPullResultIDs() []protocol.PreviousResultID
}

// generationalPullStateSource is the optional generation-guarded record surface.
// The real sources (*cache.Invalidator, the session lsppool.RoutingInvProxy) implement
// it; pullAndRecord captures the generation before the request and records under
// it, so a report whose pull state was cleared mid-flight (a server (re)start or
// workspace/diagnostic/refresh) is dropped rather than re-seeding a stale result
// ID. A source without it degrades to the plain RecordPullResult path.
type generationalPullStateSource interface {
	PullGeneration(uri string) uint64
	RecordPullResultAt(uri string, report protocol.DocumentDiagnosticReport, gen uint64) (applied, unresolved []string)
}

// ctxPullStateSource is the optional ctx-aware pull-record surface. The pull
// path always holds the caller's ctx — the same one the
// textDocument/diagnostic request was issued under — so a source that can
// attribute a call to a logical agent takes it here.
//
// It is not an optimisation. On a shared connection the ctx-less surface can
// only answer "is this URI inside SOME root pinned on this connection?", which
// is true for a PEER agent's shard root: a server-supplied relatedDocuments key
// (or workspace-report item) under that peer's root would be admitted and
// recorded into the PEER's cache, while the caller is shown nothing of it. The
// ctx names the caller, so the caller's own policy decides whether a report may
// be recorded and into whose cache it lands (issue #499).
type ctxPullStateSource interface {
	PullResultIDFor(ctx context.Context, uri string) (string, bool)
	PullGenerationFor(ctx context.Context, uri string) uint64
	RecordPullResultFor(ctx context.Context, uri string, report protocol.DocumentDiagnosticReport) (applied, unresolved []string)
	RecordPullResultAtFor(ctx context.Context, uri string, report protocol.DocumentDiagnosticReport, gen uint64) (applied, unresolved []string)
}

// pullResultIDFor asks rec for uri's previous result ID, through the ctx-aware
// surface when it has one.
func pullResultIDFor(ctx context.Context, rec pullStateSource, uri string) (string, bool) {
	if c, ok := rec.(ctxPullStateSource); ok {
		return c.PullResultIDFor(ctx, uri)
	}
	return rec.PullResultID(uri)
}

// pullGenerationFor captures the generation a record for uri must be made
// under. ok=false means rec carries no generation guard at all, and the record
// takes the plain (unguarded) path.
func pullGenerationFor(ctx context.Context, rec pullStateSource, uri string) (uint64, bool) {
	if c, ok := rec.(ctxPullStateSource); ok {
		return c.PullGenerationFor(ctx, uri), true
	}
	if g, ok := rec.(generationalPullStateSource); ok {
		return g.PullGeneration(uri), true
	}
	return 0, false
}

// recordPullResult writes one report to rec, preferring the ctx-aware surface
// so the CALLING agent's policy decides whether — and into whose cache — the
// report may be recorded.
func recordPullResult(ctx context.Context, rec pullStateSource, uri string, rep protocol.DocumentDiagnosticReport, gen uint64, genOK bool) (applied, unresolved []string) {
	if c, ok := rec.(ctxPullStateSource); ok {
		if genOK {
			return c.RecordPullResultAtFor(ctx, uri, rep, gen)
		}
		return c.RecordPullResultFor(ctx, uri, rep)
	}
	if g, ok := rec.(generationalPullStateSource); ok && genOK {
		return g.RecordPullResultAt(uri, rep, gen)
	}
	return rec.RecordPullResult(uri, rep)
}

// modeFor returns the resolved diagnostics mode for uri, or "" when the opener
// cannot report one (push behaviour).
func (t *Diagnostics) modeFor(uri string) string {
	dm, ok := t.opener.(diagnosticsModer)
	if !ok {
		return ""
	}
	return dm.DiagnosticsMode(uri)
}

// pullModeActive reports whether mode calls for on-demand pulls.
func pullModeActive(mode string) bool {
	return mode == diagModePull || mode == diagModeHybrid
}

// documentPuller is the narrow request surface pullAndRecord needs — both the
// diagnostics tool's opener and a write tool's WriteDeps.Client satisfy it.
type documentPuller interface {
	Diagnostic(ctx context.Context, params protocol.DocumentDiagnosticParams) (*protocol.DocumentDiagnosticReport, error)
}

type pullRecordResult struct {
	applied    []string
	unresolved []string
	// complete is the primary document's diagnostics when the report was full and
	// complete (protocol.DocumentDiagnosticReport.Complete); hasComplete says so.
	// They are the answer: the cache may already have let go of the report, because
	// a file changed meanwhile, and a push it holds may be about an earlier write.
	complete    []protocol.Diagnostic
	hasComplete bool
	// stamp is the cache's PullGeneration when the pull was asked for: it tells a push
	// about the same state of the files from one about an earlier state.
	stamp uint64
	// published is the publish for the primary document that was waited for. It is kept
	// because the cache lets go of it when another agent asks about the same file.
	published []protocol.Diagnostic
}

// answer is what is now known of the primary document uri: the report itself when it was
// complete, with what the server has pushed about the same state of the files, else
// what src holds now that the report is recorded.
func (r pullRecordResult) answer(uri string, src interface {
	Diagnostics(uri string) []protocol.Diagnostic
},
) []protocol.Diagnostic {
	if !r.hasComplete {
		return src.Diagnostics(uri)
	}
	return slices.Concat(r.complete, pushedBesides(uri, r, src))
}

func (r pullRecordResult) related(primary string) []string {
	related := make([]string, 0, len(r.applied))
	for _, uri := range r.applied {
		if uri != primary {
			related = append(related, uri)
		}
	}
	return related
}

// pullAndRecord pulls diagnostics for uri, records the primary and every related
// report, and returns the cache's validation outcome. An unknown primary
// unchanged result retries exactly once without previousResultId. Unresolved
// related reports do not recurse: they remain explicit and unverified, avoiding
// unbounded server-controlled pull fan-out.
func pullAndRecord(ctx context.Context, pd documentPuller, rec pullStateSource, uri string) (pullRecordResult, error) {
	prevID := ""
	gen, genOK := uint64(0), false
	if rec != nil {
		prevID, _ = pullResultIDFor(ctx, rec, uri)
		// Capture the pull-state generation BEFORE the request round-trip, so a
		// clear that lands while the pull is in flight makes the record drop rather
		// than re-seed a stale result ID (the whole operation belongs to one server
		// generation; the retry below reuses the same captured value on purpose).
		gen, genOK = pullGenerationFor(ctx, rec, uri)
	}
	rep, err := pd.Diagnostic(ctx, protocol.DocumentDiagnosticParams{
		TextDocument:     protocol.TextDocumentIdentifier{URI: uri},
		PreviousResultID: prevID,
	})
	if err != nil {
		return pullRecordResult{}, err
	}
	if rep == nil {
		return pullRecordResult{}, errors.New("language server returned an empty diagnostic response")
	}
	switch rep.Kind {
	case protocol.DiagnosticReportFull:
		return recordPullReport(ctx, rec, uri, rep, gen, genOK), nil
	case protocol.DiagnosticReportUnchanged:
		recorded := recordPullReport(ctx, rec, uri, rep, gen, genOK)
		if containsURI(recorded.applied, uri) {
			return recorded, nil
		}
		rep2, err2 := pd.Diagnostic(ctx, protocol.DocumentDiagnosticParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri},
		})
		if err2 != nil {
			return pullRecordResult{}, fmt.Errorf("server answered %q for an unknown result ID and the retry without previousResultId failed: %w", rep.Kind, err2)
		}
		if rep2 == nil || rep2.Kind != protocol.DiagnosticReportFull {
			return pullRecordResult{}, fmt.Errorf("server answered %q for an unknown result ID and the retry did not return a full report", rep.Kind)
		}
		return recordPullReport(ctx, rec, uri, rep2, gen, genOK), nil
	default:
		return pullRecordResult{}, fmt.Errorf("unrecognised diagnostic report kind %q", rep.Kind)
	}
}

// recordPullReport records one report through the ctx-aware surface when rec
// has one (see ctxPullStateSource), so the caller's policy decides the record.
func recordPullReport(ctx context.Context, rec pullStateSource, uri string, rep *protocol.DocumentDiagnosticReport, gen uint64, genOK bool) pullRecordResult {
	result := pullRecordResult{stamp: gen}
	if rec != nil {
		result.applied, result.unresolved = recordPullResult(ctx, rec, uri, *rep, gen, genOK)
		if rep.Complete && rep.Kind == protocol.DiagnosticReportFull && containsURI(result.applied, uri) {
			result.complete, result.hasComplete = rep.Items, true
		}
		return result
	}
	if rep.Kind == protocol.DiagnosticReportFull {
		result.applied = []string{uri}
	} else {
		result.unresolved = []string{uri}
	}
	for relatedURI := range rep.RelatedDocuments {
		result.unresolved = append(result.unresolved, relatedURI)
	}
	result.applied = uniqueSortedURIs(result.applied)
	result.unresolved = uniqueSortedURIs(result.unresolved)
	return result
}

func containsURI(uris []string, target string) bool {
	i := sort.SearchStrings(uris, target)
	return i < len(uris) && uris[i] == target
}

// pullDocument pulls diagnostics for uri. The result names only related URIs that
// passed this connection's cache/routing boundary, plus any accepted reports
// whose unchanged result ID could not be validated. On a server that publishes what a
// pull leaves out (gopls) it waits for that, and names uri itself as not validated when
// it does not come.
func (t *Diagnostics) pullDocument(ctx context.Context, uri string) (pullRecordResult, error) {
	pd, ok := t.opener.(pullDiagnoser)
	if !ok {
		return pullRecordResult{}, errors.New("pull diagnostics unavailable on this connection")
	}
	rec, _ := t.inv.(pullStateSource)
	result, err := pullAndRecord(ctx, pd, rec, uri)
	if err == nil && result.hasComplete && pushesWhilePulling(t.opener, uri) {
		var ok bool
		if result.published, ok = t.awaitPublish(ctx, uri, result.stamp); !ok {
			// The report misses what only the publish has, so it is no clean verdict.
			result.unresolved = uniqueSortedURIs(append(result.unresolved, uri))
		}
	}
	return result, err
}

// awaitPublish waits, at most settleBound, until the server has published for uri about
// the files as they were when stamp was issued. The adapter sees to it that it will.
func (t *Diagnostics) awaitPublish(ctx context.Context, uri string, stamp uint64) ([]protocol.Diagnostic, bool) {
	src, okSrc := t.inv.(pushedSinceSource)
	waiter, okWait := t.inv.(anyDiagnosticsWaiter)
	if !okSrc || !okWait {
		return nil, true
	}
	return awaitPublish(ctx, src, waiter, uri, stamp, time.Now().Add(settleBound))
}

// pullNotForThisFile reports whether a failed pull of uri should be answered from
// push instead: the connection has been downgraded, or the server does not answer
// pulls for this document.
func (t *Diagnostics) pullNotForThisFile(uri string, err error) bool {
	return errors.Is(err, lsp.ErrNoPullAnswer) || t.modeFor(uri) == diagModePush
}

// singleURIPull pulls immediately and serves the merged cache view for the
// primary plus every accepted related document.
func (t *Diagnostics) singleURIPull(ctx context.Context, uri string) string {
	result, err := t.pullDocument(ctx, uri)
	if err != nil {
		if t.pullNotForThisFile(uri, err) {
			return t.singleURIPush(ctx, uri)
		}
		return t.pullDegraded(uri, err)
	}
	byURI := map[string][]protocol.Diagnostic{uri: result.answer(uri, t.inv)}
	for _, relatedURI := range result.related(uri) {
		byURI[relatedURI] = t.inv.Diagnostics(relatedURI)
	}
	if len(result.unresolved) > 0 {
		return formatPullIncomplete(byURI, nil, result.unresolved)
	}
	total := 0
	for _, ds := range byURI {
		total += len(ds)
	}
	if total == 0 {
		return "No issues found — pulled from the language server, file is clean."
	}
	return formatDiagnostics(byURI, t.routed) + "\n(source=lsp-pull)"
}

// pullDegraded renders the explicit degradation result for a failed pull: the
// error itself, plus the last-known cached diagnostics labelled as possibly
// stale — or, when the cache holds nothing, an unmissable statement that the
// file's state is unverified. It never contains the phrase "No issues".
func (t *Diagnostics) pullDegraded(uri string, err error) string {
	path := paths.URIToPath(uri)
	var sb strings.Builder
	fmt.Fprintf(&sb, "diagnostics pull failed for %s: %v", path, err)
	cached := t.inv.Diagnostics(uri)
	if len(cached) == 0 {
		sb.WriteString("\nNo cached diagnostics are available — this file's state is UNVERIFIED; do not treat it as clean. Retry, or run a build to confirm.")
		return sb.String()
	}
	sb.WriteString("\nShowing the last-known cached diagnostics (possibly stale):\n")
	sb.WriteString(formatDiagnostics(map[string][]protocol.Diagnostic{uri: cached}, t.routed))
	return sb.String()
}

// multiURI reports on requested files plus every accepted related document.
func (t *Diagnostics) multiURI(ctx context.Context, uris []string) string {
	uris = uniqueSortedURIs(uris)
	batch := t.pullAll(ctx, uris)
	allURIs := uniqueSortedURIs(append(append([]string{}, uris...), batch.related...))
	merged := make(map[string][]protocol.Diagnostic, len(allURIs))
	for _, uri := range allURIs {
		merged[uri] = batch.diagnosticsFor(uri, t.inv)
	}
	if len(batch.notes) == 0 && len(batch.unresolved) == 0 {
		return formatDiagnostics(merged, t.routed)
	}
	return formatPullIncomplete(merged, batch.notes, batch.unresolved)
}

type pullBatchResult struct {
	related    []string
	unresolved []string
	notes      []string
	// settled holds the answer the batch itself fixed for each push-mode URI, by
	// URI: the snapshot it took of a tracked file when it started, or what its
	// open-and-wait obtained. Such a file is reported from here rather than from the
	// cache at the end: a close — the batch's own, or a concurrent call's on the
	// same file — leaves the document not tracked, so by then the cache no longer
	// has the answer.
	settled map[string][]protocol.Diagnostic
}

// diagnosticsFor is the diagnostics the batch reports for uri: the answer it
// settled, else the cache's.
func (r pullBatchResult) diagnosticsFor(uri string, inv diagnosticsSource) []protocol.Diagnostic {
	if diags, ok := r.settled[uri]; ok {
		return diags
	}
	return inv.Diagnostics(uri)
}

// pullEntry is the outcome of one batch entry's pull or verification.
type pullEntry struct {
	related    []string
	unresolved []string
	note       string
	// verified is set when the entry's answer is fixed here rather than read from
	// the cache at the end: it was verified by open-and-wait, or a complete pull
	// report answered for it. diags is then that answer.
	verified bool
	diags    []protocol.Diagnostic
}

// pullAll pulls every pull/hybrid URI with at most maxConcurrentPulls in flight.
// Per-worker results are combined only after all workers finish, keeping the
// output deterministic and race-free.
func (t *Diagnostics) pullAll(ctx context.Context, uris []string) pullBatchResult {
	result := pullBatchResult{settled: make(map[string][]protocol.Diagnostic, len(uris))}
	// Verification needs at least a file opener; the pull request surface is
	// additionally required for pull/hybrid URIs (checked per-URI below).
	_, canPull := t.opener.(pullDiagnoser)
	perURI := make([]pullEntry, len(uris))
	sem := make(chan struct{}, maxConcurrentPulls)
	var wg sync.WaitGroup
	for i, uri := range uris {
		pull := canPull && pullModeActive(t.modeFor(uri))
		if !pull {
			// A tracked push-mode URI is answered from the cache, keeping the common
			// path fast — from the snapshot taken now, not a read at the end of the
			// batch, which a concurrent close on the file would have emptied. One whose
			// empty report is still unconfirmed (a background check is in flight) is
			// not clean either: it is listed as unverified rather than settled.
			if diags, tracked, confirmed := t.trackedSnapshot(ctx, uri); tracked {
				if confirmed {
					result.settled[uri] = diags
				} else {
					// An empty report whose check is still running is not clean. The batch
					// verdict already says these files are not to be treated as clean; one
					// list entry is enough, and no pull was attempted to blame.
					result.unresolved = append(result.unresolved, uri)
				}
				continue
			}
			// An untracked one needs active verification — otherwise it renders clean in
			// the merged batch view without ever being checked, unlike the single-URI
			// push path (singleURIPush → openAndWait) — but only a file opener can.
			if t.opener == nil {
				continue
			}
		}
		wg.Add(1)
		go func(i int, uri string, pull bool) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				perURI[i].note = fmt.Sprintf("%s: pull cancelled: %v", paths.URIToPath(uri), ctx.Err())
				return
			}
			perURI[i] = t.pullOrVerify(ctx, uri, pull)
		}(i, uri, pull)
	}
	wg.Wait()

	for i, per := range perURI {
		result.related = append(result.related, per.related...)
		result.unresolved = append(result.unresolved, per.unresolved...)
		if per.note != "" {
			result.notes = append(result.notes, per.note)
		}
		if per.verified {
			result.settled[uris[i]] = per.diags
		}
	}
	result.related = uniqueSortedURIs(result.related)
	result.unresolved = uniqueSortedURIs(result.unresolved)
	return result
}

// pullOrVerify runs one batch entry's work (already inside the concurrency
// semaphore): a pull for a pull/hybrid URI, or an open-and-wait verification for
// an untracked push-mode URI. It returns the accepted related and unresolved
// URIs, what a verification obtained and, when the entry could not be verified, a
// single UNVERIFIED note.
func (t *Diagnostics) pullOrVerify(ctx context.Context, uri string, pull bool) pullEntry {
	path := paths.URIToPath(uri)
	if !pull {
		// Push-mode untracked URI: verify via the same open-and-wait the single-URI
		// path uses. Success is reported from what it returned (see
		// pullBatchResult.verified); a failure is surfaced as UNVERIFIED, never
		// silent-clean.
		diags, verr := t.openAndWaitVerify(ctx, uri)
		if verr != nil {
			return pullEntry{note: fmt.Sprintf("%s: %v", path, verr)}
		}
		return pullEntry{verified: true, diags: diags}
	}
	result, err := t.pullDocument(ctx, uri)
	if err == nil {
		return pullEntry{
			related: result.related(uri), unresolved: result.unresolved,
			verified: result.hasComplete, diags: result.answer(uri, t.inv),
		}
	}
	if t.pullNotForThisFile(uri, err) {
		// The server does not answer pulls for this file, or the error downgraded
		// this URI to push mid-batch (or a shared-server peer's -32601 did). Re-verify
		// via the same open-and-wait the single-URI path uses instead of only marking
		// it unverified; keep the UNVERIFIED note only when that verification itself
		// cannot complete (safety invariant above).
		diags, verr := t.openAndWaitVerify(ctx, uri)
		if verr != nil {
			return pullEntry{note: fmt.Sprintf("%s: not answered by a pull (%v); verification through push failed: %v", path, err, verr)}
		}
		return pullEntry{verified: true, diags: diags}
	}
	return pullEntry{note: fmt.Sprintf("%s: %v", path, err)}
}

func uniqueSortedURIs(uris []string) []string {
	set := make(map[string]struct{}, len(uris))
	for _, uri := range uris {
		if uri != "" {
			set[uri] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for uri := range set {
		out = append(out, uri)
	}
	sort.Strings(out)
	return out
}

func formatPullIncomplete(byURI map[string][]protocol.Diagnostic, notes, unresolved []string) string {
	total := 0
	for _, diags := range byURI {
		total += len(diags)
	}
	var sb strings.Builder
	if total == 0 {
		sb.WriteString("No verified diagnostic findings were returned for the files that could be checked.")
	} else {
		// Issues exist here, so no clean verdict is composed and no routing is needed.
		sb.WriteString(formatDiagnostics(byURI, nil))
	}
	if len(notes) > 0 {
		fmt.Fprintf(&sb, "\n⚠ pull failed for %d file(s) — their state is UNVERIFIED (any cached entries above may be stale):", len(notes))
		for _, note := range notes {
			sb.WriteString("\n  ")
			sb.WriteString(note)
		}
	}
	if len(unresolved) > 0 {
		sb.WriteString("\n")
		sb.WriteString(unverifiedPullNote(unresolved))
	}
	return sb.String()
}

func unverifiedPullNote(uris []string) string {
	uris = uniqueSortedURIs(uris)
	var sb strings.Builder
	fmt.Fprintf(&sb, "⚠ %d diagnostic report(s) could not be validated — state unverified (UNVERIFIED); do not treat these files as clean:", len(uris))
	for _, uri := range uris {
		sb.WriteString("\n  ")
		sb.WriteString(paths.URIToPath(uri))
	}
	return sb.String()
}
