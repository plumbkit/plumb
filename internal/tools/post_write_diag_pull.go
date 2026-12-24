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
// interFileDependencies and workspaceDiagnostics. Without that, a hybrid
// connection whose server pushes all it finds sweeps those pushes
// (post_write_diag_settle.go); any other is honestly labelled non-exhaustive.
//
// SAFETY INVARIANT: a failed pull never reads as a clean pass — the ✓ line is
// only emitted after a successful pull, and failures surface an explicit
// "state unverified" note instead of an empty (implicitly clean) suffix.

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/plumbkit/plumb/internal/lsp"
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

	result, err := d.pullEdited(wctx, pp, uri)
	if err != nil {
		if errors.Is(err, lsp.ErrNoPullAnswer) {
			// The server has just said that it analyses no such file. It can still
			// publish an empty list for it, which must not be read as a clean pass.
			return notAnalysedResult(opt, diagScopeNoSource,
				"diagnostics: not analysed — the language server has no package for this file: its build constraints leave it out on this platform, or the workspace did not load; call diagnostics() for the reason"), true
		}
		if !pullModeActive(pp.DiagnosticsMode(uri)) {
			// Downgraded (-32601 on a negotiated pull): this is a push
			// connection now — let the push machinery finish this call.
			return postWriteDiagResult{}, false
		}
		if pushesWhilePulling(d.Client, uri) && errors.Is(err, context.DeadlineExceeded) {
			// The window ran out, not the pull: the server is still working on this
			// write and pushes what it finds, so the answer is pending, exactly as
			// when a push is late.
			return staleDiagResult(editedPre(baseline), opt, false), true
		}
		return pullFailureResult(opt, err), true
	}
	return d.pullDifferentialResult(wctx, uri, before, content, opt, baseline, result), true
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
func (d WriteDeps) pullDifferentialResult(ctx context.Context, uri, before, content string, opt postWriteDiagOpts, baseline *diagBaseline, result pullRecordResult) postWriteDiagResult {
	others := pushesNone
	if result.hasComplete && baseline != nil && d.crossFileEnabled(ctx) {
		result.published, others = d.settlePushes(ctx, uri, result.stamp)
	}
	// Read after the wait: what the server has pushed for this file by now counts too.
	pulled, unresolved := result.answer(uri, d.Diag), result.unresolved
	pre := editedPre(baseline)
	lo, hi, touched := changedLineRange(before, content)
	freshNew, likelyStale := diffFileDiagnostics(pre, pulled, lo, hi, touched, goMissingImport(paths.URIToPath(uri), content))
	errs, warns, stale := splitDifferential(freshNew, likelyStale, lineCount(content))
	if result.hasComplete {
		errs, warns, stale = exactDifferential(before, content, freshNew, likelyStale)
	}
	text := renderDifferential(errs, warns, stale)
	crossText, breaks, crossScope := d.pullCrossFileDiagnostics(ctx, uri, baseline, others)
	text += crossText
	if len(unresolved) > 0 {
		text += "\n" + unverifiedPullNote(unresolved)
	}
	if opt.awaitFresh {
		text = passLine(text, others)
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

// passLine is text, or the clean-pass line when there is none. The ✓ covers the other
// files as well, so it is not given while the server is still checking them.
func passLine(text string, others pushState) string {
	if others == pushesLate {
		if text == "" {
			text = "\nno new errors or warnings in this file"
		}
		return text + "\n(other files not confirmed: the language server was still checking them when the wait ended — call diagnostics() for them)"
	}
	if text == "" {
		return "\n✓ fresh diagnostics pass — this edit introduced no new errors or warnings"
	}
	return text
}

// exactDifferential sorts the differential for a complete report, which is about the
// files exactly as the write left them. An error on a written line of the kind a server
// that lags behind reports is then real, and is not put down to lag.
//
// A warning on a line the write did not touch was there before: gopls runs its analysers
// for a pull and not for a push of a closed file, so a baseline that came from a push
// has none of the file's old warnings, and each would be reported as this write's. With
// no earlier content to compare with (a new file, or one too large to keep a copy of)
// every warning is shown.
func exactDifferential(before, content string, fresh, likelyStale []protocol.Diagnostic) (errs, warns, stale []protocol.Diagnostic) {
	errs, warns, stale = splitDifferential(append(fresh, likelyStale...), nil, lineCount(content))
	if before == "" {
		return errs, warns, stale
	}
	lo, hi, touched := changedLineRange(before, content)
	warns = slices.DeleteFunc(warns, func(w protocol.Diagnostic) bool {
		return !touched || !lineWithin(int(w.Range.Start.Line), lo, hi)
	})
	return errs, warns, stale
}

// pullEdited pulls the edited URI (previousResultId from the cache, unknown-ID
// retry rule applied, results — related documents included — recorded). The
// result's answer is the diagnostics that now apply to it. A validated "unchanged"
// answer serves the cached snapshot, which the validation just proved current.
func (d WriteDeps) pullEdited(ctx context.Context, pp postWritePuller, uri string) (pullRecordResult, error) {
	rec, _ := d.Diag.(pullStateSource)
	return pullAndRecord(ctx, pp, rec, uri)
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
func (d WriteDeps) pullCrossFileDiagnostics(ctx context.Context, editedURI string, baseline *diagBaseline, others pushState) (string, []crossFileBreak, string) {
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
	exhaustive, failNote := d.refreshByWorkspacePull(ctx, editedURI)
	post, postTimes, ok := crossFileSnapshot(ctx, d.Diag)
	if !ok {
		return "", nil, diagScopeNotChecked
	}
	breaks := computeCrossFileDelta(baseline, post, postTimes, editedURI)
	out := formatCrossFileDiagnostics(breaks, d.workspaceRoot())
	scope := diagScopeIncomplete
	switch {
	case exhaustive:
		scope = diagScopeFresh
	case others == pushesLate:
		scope = diagScopeUnconfirmed
	}
	if failNote != "" {
		return out + failNote, breaks, diagScopeIncomplete
	}
	if !exhaustive && others == pushesNone && out != "" {
		out += "\n(cross-file check limited to files this pull reported on — not exhaustive in pull mode)"
	}
	return out, breaks, scope
}

// refreshByWorkspacePull refreshes the cache for the whole workspace when the
// server answers a pull for it: exhaustive says it did, failNote why it failed.
// Both are zero for a server that does not offer one.
func (d WriteDeps) refreshByWorkspacePull(ctx context.Context, editedURI string) (exhaustive bool, failNote string) {
	wp, ok := d.Client.(postWriteWorkspacePuller)
	if !ok {
		return false, ""
	}
	if interFile, wsPull := wp.DiagnosticCapabilities(editedURI); !interFile || !wsPull {
		return false, ""
	}
	if err := d.workspacePullInto(ctx, wp, editedURI); err != nil {
		return false, fmt.Sprintf("\n(cross-file sweep incomplete: workspace pull failed (%v) — other files were NOT re-checked)", err)
	}
	return true, ""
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
