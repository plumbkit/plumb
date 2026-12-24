package gopls

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/adapters/base"
	"github.com/plumbkit/plumb/internal/lsp/jsonrpc"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
)

// goplsOptions holds gopls-specific initialization options.
// See https://github.com/golang/tools/blob/master/gopls/doc/settings.md
type goplsOptions struct {
	Analyses      map[string]bool `json:"analyses,omitempty"`
	StaticCheck   bool            `json:"staticcheck,omitempty"`
	Hints         map[string]bool `json:"hints,omitempty"`
	VerboseOutput bool            `json:"verboseOutput,omitempty"`
	// PullDiagnostics enables gopls's experimental LSP 3.17 pull model
	// (textDocument/diagnostic). Set via EnablePullDiagnostics when the resolved
	// [lsp.go] diagnostics mode is "pull", which is what "auto" means for Go.
	PullDiagnostics bool `json:"pullDiagnostics,omitempty"`
	// DiagnosticsDelay is how long gopls waits after the latest change before it
	// computes its diagnostics. plumb's writes reach gopls as
	// didChangeWatchedFiles, not through the open-document lifecycle, and under
	// gopls's 1s default the post-write wait for an edit on internal/cli was
	// 1.4-1.7s, which no default edit's 300ms window could meet. With "0s" and
	// nothing else changed, the same waits took 0.22-0.40s, cross-file settle
	// included; the one middle value tried, "50ms", was slower (0.28-0.54s).
	//
	// The cost is the debounce the delay provided: gopls cancels and restarts
	// its diagnosis on every change, so a burst of per-file notifications (a
	// find_replace or transaction_apply over many files) costs it more CPU, and a
	// file can be published briefly with an error a later write in the same
	// burst fixes. transaction_apply checks diagnostics only after its last
	// write, so that transient state reaches the cache, not a verdict.
	DiagnosticsDelay string `json:"diagnosticsDelay,omitempty"`
}

// goplsDiagnosticsDelay is the default DiagnosticsDelay; see that field.
const goplsDiagnosticsDelay = "0s"

// Adapter implements lsp.Client for gopls.
//
// The 23 lsp.Client methods come from base.Adapter, which labels each error
// "gopls <label>: <cause>". On top of those this package declares gopls's own
// pull-diagnostics surface: EnablePullDiagnostics (the only lsp.PullInitializer
// in the tree), SupportsPullDiagnostics, Diagnostic and WorkspaceDiagnostic.
// They are declared HERE, not on the base, because an exported base method is
// promoted into all nine adapters at once and plumb resolves these capabilities
// structurally (see the base package doc). DidChangeWatchedFiles is the one
// lsp.Client method overridden: it records that gopls may hold changes it has
// not applied, so Diagnostic can make it apply them first (watched_sync.go).
//
// Concurrency: all exported methods are safe for concurrent use.
// Capabilities() is safe to call concurrently with any other method.
type Adapter struct {
	*base.Adapter

	// watched tracks didChangeWatchedFiles that gopls may not have applied yet.
	// A named field, never embedded: embedding would promote its methods into
	// the exported surface plumb resolves structurally.
	watched watchedSync
}

// Compile-time contract check: a mis-signed method fails here, in this package,
// rather than as a confusing error wherever the adapter is used as an lsp.Client.
// gopls is the only adapter that also customises its own pull negotiation, and
// internal/cli resolves that structurally, so pin it at build time too.
var (
	_ lsp.Client          = (*Adapter)(nil)
	_ lsp.PullInitializer = (*Adapter)(nil)
)

// New creates an Adapter wired to conn. The caller must call Initialize before
// any query method.
func New(conn jsonrpc.Caller) *Adapter {
	return &Adapter{Adapter: base.New(conn, "gopls"), watched: watchedSync{flushing: make(chan struct{}, 1), current: make(map[string]struct{})}}
}

// unusedFuncAnalyser is the source gopls gives a finding of its unusedfunc analyser.
const unusedFuncAnalyser = "unusedfunc"

// dropUncertainUnused removes from a pull report the findings that a function, type or
// constant is unused, when the file's directory holds tests. gopls answers a pull from
// the package without its tests, so a helper only they use is reported as unused, and an
// agent that believes it deletes code that is needed.
func dropUncertainUnused(uri string, report *protocol.DocumentDiagnosticReport) {
	isUnused := func(d protocol.Diagnostic) bool { return d.Source == unusedFuncAnalyser }
	if report == nil || !slices.ContainsFunc(report.Items, isUnused) {
		return
	}
	tests, err := filepath.Glob(filepath.Join(filepath.Dir(paths.URIToPath(uri)), "*_test.go"))
	if err != nil || len(tests) > 0 {
		report.Items = slices.DeleteFunc(report.Items, isUnused)
	}
}

// EnablePullDiagnostics reconfigures params for the LSP 3.17 pull-diagnostics
// model: it advertises the pull client capability (via
// protocol.ClientCapabilitiesFor) and sets gopls's experimental
// "pullDiagnostics" initialization option so gopls answers
// textDocument/diagnostic. It implements lsp.PullInitializer; the pool calls it
// only when the resolved diagnostics mode for Go is "pull". Pull is additive:
// the push capability is preserved, so gopls keeps pushing publishDiagnostics
// too (the pool records "hybrid" if it does). Safe on any params shape: the
// typed goplsOptions default gets the flag set directly; a user-configured
// [lsp.go] initialization_options map gets the flag injected into a clone
// (unless the user set the key themselves); anything else only swaps the
// client capability.
func (a *Adapter) EnablePullDiagnostics(params *protocol.InitializeParams) {
	params.Capabilities = protocol.ClientCapabilitiesFor(true)
	switch opts := params.InitializationOptions.(type) {
	case goplsOptions:
		opts.PullDiagnostics = true
		params.InitializationOptions = opts
	case map[string]any:
		// A user-configured [lsp.go] initialization_options table replaces the
		// typed defaults, but pull mode still needs gopls's experimental flag —
		// inject it into a clone (never mutating the user's config map) unless
		// the user set the key themselves, either way.
		if _, set := opts["pullDiagnostics"]; !set {
			merged := maps.Clone(opts)
			merged["pullDiagnostics"] = true
			params.InitializationOptions = merged
		}
	}
}

// DefaultInitParams returns InitializeParams suitable for gopls.
func DefaultInitParams(rootURI string) protocol.InitializeParams {
	return protocol.InitializeParams{
		ProcessID:    protocol.ProcessID(),
		ClientInfo:   &protocol.ClientInfo{Name: "plumb", Version: "dev"},
		RootURI:      rootURI,
		Capabilities: protocol.DefaultClientCapabilities(),
		InitializationOptions: goplsOptions{
			Analyses: map[string]bool{
				"unusedresult": true,
				"unusedparams": true,
			},
			StaticCheck:      false,
			DiagnosticsDelay: goplsDiagnosticsDelay,
		},
	}
}

// ── Diagnostics (pull) ───────────────────────────────────────────────────────

// SupportsPullDiagnostics reports whether gopls advertised the
// textDocument/diagnostic pull model at initialize, which it does when asked to
// (EnablePullDiagnostics). Returns false before Initialize.
func (a *Adapter) SupportsPullDiagnostics() bool {
	caps := a.Capabilities()
	return caps != nil && caps.PullDiagnosticsEnabled()
}

// Diagnostic requests diagnostics for a single document via the LSP 3.17 pull
// model (textDocument/diagnostic). Callers should gate this on
// SupportsPullDiagnostics: gopls only advertises (and answers) it when the
// resolved [lsp.go] diagnostics mode is "pull" (EnablePullDiagnostics). A file it
// has no package for is refused with lsp.ErrNoPullAnswer.
//
// A pull that follows a write must see the write, so any didChangeWatchedFiles
// gopls has not applied yet is flushed first; see watched_sync.go for why gopls
// v0.25 needs that and v0.24 did not.
func (a *Adapter) Diagnostic(ctx context.Context, params protocol.DocumentDiagnosticParams) (*protocol.DocumentDiagnosticReport, error) {
	a.flushWatchedFiles(ctx, params.TextDocument.URI)
	result, err := base.CallPtr[protocol.DocumentDiagnosticReport](ctx, a.Adapter, "diagnostic", protocol.MethodDiagnostic, params)
	if err != nil {
		if strings.Contains(err.Error(), noPackageMetadata) {
			base.AnnounceNotAnalysed(a.Adapter, params.TextDocument.URI)
			return nil, fmt.Errorf("%w: %w", lsp.ErrNoPullAnswer, err)
		}
		return nil, err
	}
	normaliseDiagnosticReport(result)
	dropUncertainUnused(params.TextDocument.URI, result)
	return result, nil
}

// noPackageMetadata is how gopls refuses to pull a Go file that no package it has
// loaded contains, such as one excluded by its build constraints.
const noPackageMetadata = "no package metadata"

// normaliseDiagnosticReport settles two gopls facts at the adapter boundary.
//
// gopls v0.23 omits kind on an otherwise-valid clean full report; the generic pull
// cache intentionally rejects unknown kinds because it cannot safely infer them for
// arbitrary servers.
//
// Its reports are also complete (protocol.DocumentDiagnosticReport.Complete). A pull
// type-checks the document's package and runs the analysers (vet) on it. A push for a
// document that is not open runs no analysers, but checks the package together with its
// tests, so it can carry an error the pull does not: a name declared both in the file
// and in a _test.go file.
func normaliseDiagnosticReport(result *protocol.DocumentDiagnosticReport) {
	if result == nil {
		return
	}
	if result.Kind == "" {
		result.Kind = protocol.DiagnosticReportFull
	}
	result.Complete = true
	for uri, related := range result.RelatedDocuments {
		related.Complete = true
		result.RelatedDocuments[uri] = related
	}
}

// WorkspaceDiagnostic requests diagnostics for the whole workspace via
// workspace/diagnostic (LSP 3.17). Callers must gate on the server advertising
// DiagnosticOptions.WorkspaceDiagnostics (see ServerCapabilities); a server
// without it answers -32601, which the pool treats as a downgrade signal. Only
// reachable when pull diagnostics were negotiated.
func (a *Adapter) WorkspaceDiagnostic(ctx context.Context, params protocol.WorkspaceDiagnosticParams) (*protocol.WorkspaceDiagnosticReport, error) {
	return base.CallPtr[protocol.WorkspaceDiagnosticReport](ctx, a.Adapter, "workspace diagnostic", protocol.MethodWorkspaceDiagnostic, params)
}
