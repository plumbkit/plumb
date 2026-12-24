package tools

// diagnostics_pull_workspace.go — the diagnostics tool's no-URI (whole-workspace)
// answer under each diagnostics mode. Split from diagnostics_pull.go, which pulls
// for named files, to keep both within the file-size cap.

import (
	"context"
	"strings"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// allFiles is the no-URI (whole-workspace) path.
func (t *Diagnostics) allFiles(ctx context.Context) string {
	// A server that pushes everything it finds is answered from its pushes, exactly as
	// in push mode.
	if pullModeActive(t.modeFor("")) && !pushesWhilePulling(t.opener, "") {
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
