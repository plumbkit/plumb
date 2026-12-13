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
	"sort"
	"strings"
	"sync"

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
// *cache.Invalidator implements it natively; the session routingInvProxy
// implements it with per-URI routing.
type pullStateSource interface {
	PullResultID(uri string) (string, bool)
	RecordPullResult(uri string, report protocol.DocumentDiagnosticReport) (applied, unresolved []string)
	AllPullResultIDs() []protocol.PreviousResultID
}

// generationalPullStateSource is the optional generation-guarded record surface.
// The real sources (*cache.Invalidator, the session routingInvProxy) implement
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
	var result pullRecordResult
	if rec != nil {
		result.applied, result.unresolved = recordPullResult(ctx, rec, uri, *rep, gen, genOK)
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

// pullDocument pulls diagnostics for uri and returns only related URIs that
// passed this connection's cache/routing boundary, plus any accepted reports
// whose unchanged result ID could not be validated.
func (t *Diagnostics) pullDocument(ctx context.Context, uri string) (related, unresolved []string, err error) {
	pd, ok := t.opener.(pullDiagnoser)
	if !ok {
		return nil, nil, errors.New("pull diagnostics unavailable on this connection")
	}
	rec, _ := t.inv.(pullStateSource)
	result, err := pullAndRecord(ctx, pd, rec, uri)
	if err != nil {
		return nil, nil, err
	}
	return result.related(uri), result.unresolved, nil
}

// singleURIPull pulls immediately and serves the merged cache view for the
// primary plus every accepted related document.
func (t *Diagnostics) singleURIPull(ctx context.Context, uri string) string {
	related, unresolved, err := t.pullDocument(ctx, uri)
	if err != nil {
		if t.modeFor(uri) == diagModePush {
			return t.singleURIPush(ctx, uri)
		}
		return t.pullDegraded(uri, err)
	}
	byURI := map[string][]protocol.Diagnostic{uri: t.inv.Diagnostics(uri)}
	for _, relatedURI := range related {
		byURI[relatedURI] = t.inv.Diagnostics(relatedURI)
	}
	if len(unresolved) > 0 {
		return formatPullIncomplete(byURI, nil, unresolved)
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
	// verified is set when the entry was verified by open-and-wait rather than
	// pulled; diags is then what that obtained.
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
	related, unresolved, err := t.pullDocument(ctx, uri)
	if err == nil {
		return pullEntry{related: related, unresolved: unresolved}
	}
	if t.modeFor(uri) == diagModePush {
		// The error downgraded this URI to push mid-batch (or a shared-server peer's
		// -32601 did). Re-verify via the same open-and-wait the single-URI path uses
		// instead of only marking it unverified; keep the UNVERIFIED note only when
		// that verification itself cannot complete (safety invariant above).
		diags, verr := t.openAndWaitVerify(ctx, uri)
		if verr != nil {
			return pullEntry{note: fmt.Sprintf("%s: pull downgraded to push mid-batch (%v); re-verification failed: %v", path, err, verr)}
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

// allFiles is the no-URI (whole-workspace) path.
func (t *Diagnostics) allFiles(ctx context.Context) string {
	if pullModeActive(t.modeFor("")) {
		return t.allFilesPull(ctx)
	}
	return t.allFilesCached(ctx)
}

// allFilesCached is the push-mode no-URI body. It takes ctx because the
// whole-workspace aggregate is per-agent: a shared connection's URI-less query
// must answer from the CALLING agent's workspace, not the connection's primary.
func (t *Diagnostics) allFilesCached(ctx context.Context) string {
	if _, ok := t.inv.(timedDiagnosticsSource); ok {
		return formatDiagnosticsWithTimes(allDiagnosticsAt(ctx, t.inv), allDiagnosticTimesAt(ctx, t.inv), t.routed)
	}
	return formatDiagnostics(allDiagnosticsAt(ctx, t.inv), t.routed)
}

// allFilesPull serves the whole-workspace query under pull/hybrid mode. A
// workspace/diagnostic pull is issued ONLY when the owning (primary) server
// advertises workspaceDiagnostics; otherwise the cached view is served with
// one honest note — the tool never scans the repository and never claims
// completeness it cannot back.
func (t *Diagnostics) allFilesPull(ctx context.Context) string {
	wp, ok := t.opener.(workspacePuller)
	rec, okRec := t.inv.(pullStateSource)
	if !ok || !okRec {
		return t.allFilesCachedHonest(ctx)
	}
	if _, wsPull := wp.DiagnosticCapabilities(""); !wsPull {
		return t.allFilesCachedHonest(ctx)
	}
	rep, err := wp.WorkspaceDiagnostic(ctx, "", protocol.WorkspaceDiagnosticParams{
		PreviousResultIDs: rec.AllPullResultIDs(),
	})
	if err != nil {
		if t.modeFor("") == diagModePush {
			return t.allFilesCached(ctx)
		}
		return "workspace diagnostics pull failed: " + err.Error() +
			"\nShowing cached diagnostics — POSSIBLY INCOMPLETE; files not listed are NOT verified.\n" +
			t.allFilesCached(ctx)
	}
	if rep == nil {
		return "workspace diagnostics pull failed: language server returned an empty response" +
			"\nShowing cached diagnostics — POSSIBLY INCOMPLETE; files not listed are NOT verified.\n" +
			t.allFilesCached(ctx)
	}
	var unresolved []string
	for _, item := range rep.Items {
		// ctx-carrying record: a workspace pull for a shared connection answers
		// from the primary server, but the items still land only where the
		// CALLING agent's policy admits them (see ctxPullStateSource).
		_, itemUnresolved := recordPullResult(ctx, rec, item.URI, protocol.DocumentDiagnosticReport{
			Kind:     item.Kind,
			ResultID: item.ResultID,
			Items:    item.Items,
		}, 0, false)
		unresolved = append(unresolved, itemUnresolved...)
	}
	unresolved = uniqueSortedURIs(unresolved)
	if len(unresolved) > 0 {
		return formatPullIncomplete(allDiagnosticsAt(ctx, t.inv), nil, unresolved) +
			"\n(workspace pull incomplete)"
	}
	out := t.allFilesCached(ctx)
	if strings.HasPrefix(out, "No diagnostics received yet") {
		return "No issues found — a workspace pull returned no diagnostics."
	}
	return out + "\n(refreshed via workspace pull)"
}

// allFilesCachedHonest is the cached view plus the one honest note for a
// pull-mode connection whose server cannot answer workspace-wide queries.
func (t *Diagnostics) allFilesCachedHonest(ctx context.Context) string {
	return t.allFilesCached(ctx) +
		"\nnote: this language server provides diagnostics per file on demand (pull mode) and does not support workspace-wide queries — results above cover only files already analysed or pulled; files not listed are NOT verified. Pass uris to check specific files."
}
