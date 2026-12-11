package tools

// post_write_diag_pull.go — the pull/hybrid half of post-write diagnostics.
// After a write is notified via DidChangeWatchedFiles, a push-mode connection
// waits for the server's next publishDiagnostics (post_write_diag.go); a
// pull/hybrid connection instead pulls the edited URI directly — the server
// processes the change notification before the pull on the same connection,
// so the answer reflects this write (a server that defers the notification,
// as gopls v0.25 does, has its adapter apply it first) — and runs the SAME differential
// attribution (diffFileDiagnostics) on the pulled results. Related documents
// the pull carries are folded into the cache, and the cross-file sweep uses a
// bounded workspace pull ONLY when the server advertises both
// interFileDependencies and workspaceDiagnostics; otherwise the sweep is
// honestly labelled non-exhaustive.
//
// SAFETY INVARIANT: a failed pull never reads as a clean pass — the ✓ line is
// only emitted after a successful pull, and failures surface an explicit
// "state unverified" note instead of an empty (implicitly clean) suffix.

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
)

// postWritePuller is the mode-and-pull surface the post-write path needs from
// WriteDeps.Client. The session routing proxy implements it; bare test
// clients do not, which routes them to the push machinery.
type postWritePuller interface {
	DiagnosticsMode(uri string) string
	Diagnostic(ctx context.Context, params protocol.DocumentDiagnosticParams) (*protocol.DocumentDiagnosticReport, error)
}

// postWriteWorkspacePuller adds the capability probe and workspace pull used
// by the cross-file sweep.
type postWriteWorkspacePuller interface {
	DiagnosticCapabilities(uri string) (interFileDependencies, workspaceDiagnostics bool)
	WorkspaceDiagnostic(ctx context.Context, uri string, params protocol.WorkspaceDiagnosticParams) (*protocol.WorkspaceDiagnosticReport, error)
}

// pullPostWriteDiagnostics runs the post-write diagnostics pass for a
// pull/hybrid-mode URI. handled=false hands the call back to the push
// machinery: the client is not mode-aware, the mode is not pull/hybrid, the
// post-write window is disabled, or the connection was downgraded (-32601)
// mid-call.
func (d WriteDeps) pullPostWriteDiagnostics(ctx context.Context, uri, before, content string, opt postWriteDiagOpts, baseline *diagBaseline) (out postWriteDiagResult, handled bool) {
	pp, ok := d.Client.(postWritePuller)
	if !ok || !pullModeActive(pp.DiagnosticsMode(uri)) {
		return postWriteDiagResult{}, false
	}
	ceiling := d.postWriteDiagWindow(ctx)
	if ceiling < 0 {
		return postWriteDiagResult{}, false // post-write diagnostics disabled: the push body's honest handling applies
	}
	if ceiling == 0 {
		ceiling = defaultPostWriteDiagWindow
	}
	if opt.awaitFresh && ceiling < longPostWriteDiagWindow {
		ceiling = longPostWriteDiagWindow
	}
	// The pull goes through the session's ROUTING proxy, whose boundary guard is
	// ctx-aware; a Background context would resolve the CONNECTION's pin, so a
	// sharded agent's own file was refused. Inherit the caller's identity.
	wctx, cancel := context.WithTimeout(ctx, ceiling)
	defer cancel()

	pulled, unresolved, err := d.pullEdited(wctx, pp, uri)
	if err != nil {
		if !pullModeActive(pp.DiagnosticsMode(uri)) {
			// Downgraded (-32601 on a negotiated pull): this is a push
			// connection now — let the push machinery finish this call.
			return postWriteDiagResult{}, false
		}
		return pullFailureResult(opt, err), true
	}
	return d.pullDifferentialResult(wctx, uri, before, content, opt, baseline, pulled, unresolved), true
}

// pullFailureResult renders a failed post-write pull.
//
// SAFETY INVARIANT: an explicit unverified note, never an empty (implicitly
// clean) suffix and never the ✓ line. Its own fixed label — neither
// authoritative nor a pre-write snapshot: the pull failed outright, so there is
// no diagnostics data of any age to report. The delta says the same thing
// structurally, so fail_on_new_errors reads "not confirmed" and leaves the write
// alone.
func pullFailureResult(opt postWriteDiagOpts, err error) postWriteDiagResult {
	r := postWriteDiagResult{delta: unconfirmedDelta(diagScopeUnverified)}
	r.text = postWriteDiagLabel(postWriteDiagLabelUnverified) +
		fmt.Sprintf("\ndiagnostics: pull after write failed (%v) — state unverified; call diagnostics() to confirm", err)
	if opt.structured {
		r.text += r.delta.line()
	}
	return r
}

// pullDifferentialResult differences a successful pull against the pre-write
// baseline and renders the block plus the structured delta — the pull-mode twin
// of freshDiagResult.
func (d WriteDeps) pullDifferentialResult(ctx context.Context, uri, before, content string, opt postWriteDiagOpts, baseline *diagBaseline, pulled []protocol.Diagnostic, unresolved []string) postWriteDiagResult {
	var pre []protocol.Diagnostic
	if baseline != nil {
		pre = baseline.editedPre
	}
	lo, hi, touched := changedLineRange(before, content)
	freshNew, likelyStale := diffFileDiagnostics(pre, pulled, lo, hi, touched, goMissingImport(paths.URIToPath(uri), content))
	errs, warns, stale := splitDifferential(freshNew, likelyStale, lineCount(content))
	text := renderDifferential(errs, warns, stale)
	crossText, breaks, crossScope := d.pullCrossFileDiagnostics(ctx, uri, baseline)
	text += crossText
	if len(unresolved) > 0 {
		text += "\n" + unverifiedPullNote(unresolved)
	}
	if opt.awaitFresh && text == "" {
		text = "\n✓ fresh diagnostics pass — this edit introduced no new errors or warnings"
	}
	preExisting := standingPreExistingErrors(pre, pulled, lo, hi, touched)
	owed := owedErrors(baseline, pulled, lo, hi, touched)
	text += standingNote(baseline, owed, preExisting)

	delta := buildDelta(uri, errs, pre, pulled, breaks, crossScope, preExisting)
	delta.OwedErrors, _ = newDiagEntries(uri, owed)
	if slices.Contains(unresolved, uri) {
		// The edited file's own report came back unresolved: what the cache holds
		// for it was NOT validated by this pull, so the delta above describes an
		// unconfirmed set. Say so structurally — the prose already hedges — so
		// fail_on_new_errors cannot roll a write back on it.
		delta = unconfirmedDelta(diagScopeUnverified)
	}
	r := postWriteDiagResult{delta: delta}
	if opt.structured {
		text += r.delta.line()
	}
	if text == "" {
		return r
	}
	// A successful pull is synchronous with this write (the change
	// notification is processed before the pull on the same connection), so
	// the result is always authoritative — never a stale snapshot.
	r.text = postWriteDiagLabel(postWriteDiagLabelAuthoritative) + text
	return r
}

// pullEdited pulls the edited URI (previousResultId from the cache, unknown-ID
// retry rule applied, results — related documents included — recorded) and
// returns the diagnostics that now apply to it. A validated "unchanged" answer
// serves the cached snapshot, which the validation just proved current.
func (d WriteDeps) pullEdited(ctx context.Context, pp postWritePuller, uri string) ([]protocol.Diagnostic, []string, error) {
	rec, _ := d.Diag.(pullStateSource)
	result, err := pullAndRecord(ctx, pp, rec, uri)
	if err != nil {
		return nil, nil, err
	}
	return d.Diag.Diagnostics(uri), result.unresolved, nil
}

// pullCrossFileDiagnostics is the pull-mode cross-file sweep. Gated exactly
// like the push sweep (enabled + baseline + a workspace-capable Diag source).
// When the owning server advertises interFileDependencies AND
// workspaceDiagnostics, a bounded workspace pull refreshes the cache first and
// the sweep is exhaustive; otherwise the sweep only sees the files this
// write's pull reported on (related documents), and says so — but only when
// there is actually a delta to hedge: an empty result means the sweep found
// nothing to report, so the non-exhaustive caveat would be pure noise (and
// would wrongly make the caller's out non-empty, suppressing the
// awaitFresh ✓ clean-pass line for every gopls-class server).
func (d WriteDeps) pullCrossFileDiagnostics(ctx context.Context, editedURI string, baseline *diagBaseline) (string, []crossFileBreak, string) {
	if baseline == nil || !d.crossFileEnabled(ctx) {
		return "", nil, diagScopeNotChecked
	}
	// The capability check comes FIRST, but the SNAPSHOT comes after the
	// workspace pull below: the pull is what refreshes the invalidator's cache
	// for the other files, and a snapshot taken before it would diff the
	// baseline against the very state the baseline was captured from — the
	// sweep would report nothing at all.
	if _, ok := d.Diag.(crossFileDiagSource); !ok {
		return "", nil, diagScopeNotChecked
	}
	exhaustive := false
	failNote := ""
	if wp, ok := d.Client.(postWriteWorkspacePuller); ok {
		if interFile, wsPull := wp.DiagnosticCapabilities(editedURI); interFile && wsPull {
			if err := d.workspacePullInto(ctx, wp, editedURI); err != nil {
				failNote = fmt.Sprintf("\n(cross-file sweep incomplete: workspace pull failed (%v) — other files were NOT re-checked)", err)
			} else {
				exhaustive = true
			}
		}
	}
	post, postTimes, ok := crossFileSnapshot(ctx, d.Diag)
	if !ok {
		return "", nil, diagScopeNotChecked
	}
	breaks := computeCrossFileDelta(baseline, post, postTimes, editedURI)
	out := formatCrossFileDiagnostics(breaks, d.workspaceRoot())
	scope := diagScopeIncomplete
	if exhaustive {
		scope = diagScopeFresh
	}
	if failNote != "" {
		return out + failNote, breaks, diagScopeIncomplete
	}
	if !exhaustive && out != "" {
		out += "\n(cross-file check limited to files this pull reported on — not exhaustive in pull mode)"
	}
	return out, breaks, scope
}

// workspacePullInto issues one bounded workspace/diagnostic request (previous
// result IDs from the cache) and records every per-document report. The
// caller's ctx bounds it — the same window that bounds the edited-file pull.
func (d WriteDeps) workspacePullInto(ctx context.Context, wp postWriteWorkspacePuller, uri string) error {
	rec, ok := d.Diag.(pullStateSource)
	if !ok {
		return errors.New("no pull-capable cache on this connection")
	}
	rep, err := wp.WorkspaceDiagnostic(ctx, uri, protocol.WorkspaceDiagnosticParams{
		PreviousResultIDs: rec.AllPullResultIDs(),
	})
	if err != nil {
		return err
	}
	if rep == nil {
		return errors.New("language server returned an empty workspace diagnostic response")
	}
	var unresolved []string
	for _, item := range rep.Items {
		// ctx-carrying record: the write's own ctx names the logical agent, so a
		// workspace report item lands only where THAT agent's policy admits it
		// (see ctxPullStateSource).
		_, itemUnresolved := recordPullResult(ctx, rec, item.URI, protocol.DocumentDiagnosticReport{
			Kind:     item.Kind,
			ResultID: item.ResultID,
			Items:    item.Items,
		}, 0, false)
		unresolved = append(unresolved, itemUnresolved...)
	}
	unresolved = uniqueSortedURIs(unresolved)
	if len(unresolved) > 0 {
		return fmt.Errorf("workspace pull incomplete: %d report(s) remain unverified", len(unresolved))
	}
	return nil
}
