// Package lsptest provides a deterministic, scenario-driven fake LSP server at
// the adapter's jsonrpc.Caller boundary. It proves Plumb's protocol behavior;
// real language-server binaries remain the final validation gate.
package lsptest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/jsonrpc"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// DiagnosticsMode selects what the fake advertises and how it answers
// diagnostics-related methods: Push (publishDiagnostics notifications only),
// Pull (advertises diagnosticProvider and answers textDocument/diagnostic),
// or Hybrid (both — a server that pulls AND still pushes, the shape
// internal/cli's diagnosticsHybridFlip detects and records).
type DiagnosticsMode string

const (
	Push   DiagnosticsMode = "push"
	Pull   DiagnosticsMode = "pull"
	Hybrid DiagnosticsMode = "hybrid"
)

// Scenario is the portable contract exercised against an adapter. Every field
// beyond the original Name/RootURI/DocumentURI/LanguageID/Source/Mode/
// Diagnostic/RegisterWatch is an OPTIONAL growth axis: a conformance test
// leaves it zero-valued unless it specifically exercises that behaviour, so
// existing push-baseline scenarios (gopls/kotlin) need no changes.
type Scenario struct {
	Name          string
	RootURI       string
	DocumentURI   string
	LanguageID    string
	Source        string
	Mode          DiagnosticsMode
	Diagnostic    protocol.Diagnostic // back-compat: the scenario's sole/first diagnostic
	RegisterWatch bool

	// Diagnostics, when non-empty, is the full diagnostic set for
	// DocumentURI in place of the single Diagnostic field — proving a
	// caller handles more than one diagnostic per document. Read the
	// effective set via AllDiagnostics.
	Diagnostics []protocol.Diagnostic

	// DiagnosticOptions, meaningful only when Mode is Pull or Hybrid,
	// advertises the options-object form of diagnosticProvider
	// (identifier / interFileDependencies / workspaceDiagnostics) instead
	// of the bare `true`. Nil keeps today's shape
	// (`"diagnosticProvider":true`).
	DiagnosticOptions *protocol.DiagnosticOptions

	// PullReports scripts a sequence of textDocument/diagnostic responses
	// for DocumentURI: call N is served PullReports[N], clamped to the
	// final entry once the script is exhausted. The script honours the
	// incoming previousResultId exactly like a real server: a scripted
	// "unchanged" entry is served ONLY when the incoming
	// DocumentDiagnosticParams.PreviousResultID matches the PRECEDING
	// entry's ResultID (the ID a client consuming the script in order
	// would hold); on a mismatched or omitted previousResultId the fake
	// substitutes a fresh full report instead — the most recent full
	// entry at or before that position, falling back to the default
	// synthesis below when no earlier full entry exists — because a real
	// server must never claim "nothing changed" to a client whose
	// baseline it cannot verify. The call counter advances either way.
	// Full entries are always served as scripted.
	//
	// Nil synthesises a single stable full report (ResultID "scenario-1")
	// from AllDiagnostics(), degrading to "unchanged" under the same
	// matching rule against that exact ID.
	PullReports []protocol.DocumentDiagnosticReport

	// RelatedDocuments, when non-nil, decorates every FULL report served
	// for DocumentURI (scripted or synthesised, whichever does not
	// already carry its own RelatedDocuments) with these per-document
	// diagnostics.
	RelatedDocuments map[string]protocol.DocumentDiagnosticReport

	// WorkspaceReports scripts a sequence of workspace/diagnostic
	// responses, served in the same per-call sequence as PullReports. Nil
	// means the fake does not support workspace pulls at all: a call
	// answers method-not-found, matching most real servers (only gopls
	// implements WorkspaceDiagnostic today).
	WorkspaceReports []protocol.WorkspaceDiagnosticReport

	// MethodNotFound lists request methods that must answer with a
	// genuine *jsonrpc.MethodNotFoundError instead of their normal
	// handling — used to simulate a server that advertised a capability
	// at Initialize but does not actually implement it (e.g.
	// typescript-language-server's real -32601 on
	// textDocument/diagnostic), proving the -32601 downgrade path.
	MethodNotFound map[string]bool

	// Delay adds a fixed latency, keyed by method name, before the fake
	// answers a Call — proving a caller's timeout/cancellation handling.
	// The wait is context-aware: a cancelled/expired ctx returns ctx.Err()
	// immediately rather than waiting out the full delay.
	Delay map[string]time.Duration
}

// AllDiagnostics returns the diagnostics this scenario models for its primary
// document: Diagnostics when set, else the single back-compat Diagnostic.
// Exported so conformance assertions and the fake's own synthesis share one
// definition of "the scenario's diagnostics".
func (s Scenario) AllDiagnostics() []protocol.Diagnostic {
	if len(s.Diagnostics) > 0 {
		return s.Diagnostics
	}
	return []protocol.Diagnostic{s.Diagnostic}
}

// allowedNotificationMethods are the client-to-server notifications every
// adapter is expected to send as part of the standard LSP lifecycle this
// fake models. Anything else is recorded as unexpected (see
// Caller.UnexpectedNotifications) rather than rejected outright — Notify has
// no error return path a real server could use to signal rejection, so the
// harness fails the test AFTER the exchange instead (per the card's
// strictness contract: unexpected requests fail immediately with
// method-not-found; unexpected notifications are recorded and fail later).
var allowedNotificationMethods = map[string]bool{
	protocol.MethodInitialized:           true,
	protocol.MethodDidOpen:               true,
	protocol.MethodDidChange:             true,
	protocol.MethodDidClose:              true,
	protocol.MethodDidChangeWatchedFiles: true,
	protocol.MethodExit:                  true,
}

// Caller is a fake server exposed through the adapter-facing Caller interface.
type Caller struct {
	mu                      sync.Mutex
	calls                   []jsonrpc.RecordedCall
	unexpectedNotifications []string
	onNotify                func(string, json.RawMessage)
	onRequest               jsonrpc.RequestHandler
	scenario                Scenario
	pullCalls               int
	wsCalls                 int
}

func NewCaller(s Scenario) *Caller { return &Caller{scenario: s} }

func (c *Caller) Call(ctx context.Context, method string, params, result any) error {
	paramsBytes, err := json.Marshal(params)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.calls = append(c.calls, jsonrpc.RecordedCall{Method: method, Params: paramsBytes})
	c.mu.Unlock()

	if d, ok := c.scenario.Delay[method]; ok && d > 0 {
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if c.scenario.MethodNotFound[method] {
		return &jsonrpc.MethodNotFoundError{Method: method}
	}

	response, handled, err := c.buildResponse(method, paramsBytes, result)
	if handled {
		return err
	}
	if result != nil && response != nil {
		b, err := json.Marshal(response)
		if err != nil {
			return err
		}
		return json.Unmarshal(b, result)
	}
	return nil
}

// buildResponse dispatches method to its canned/scripted response. Methods
// whose handling already fully decodes into result (MethodDiagnostic,
// MethodWorkspaceDiagnostic — both need scenario-specific wire-shape care;
// see respondDiagnostic/respondWorkspaceDiagnostic) return handled=true with
// their own error; every other method returns handled=false and a plain Go
// value for Call's shared marshal/unmarshal step. An unrecognised method
// answers a proper method-not-found — the strictness contract for an
// unexpected request. Split out of Call purely to keep cyclomatic complexity
// down; no behavioural difference.
func (c *Caller) buildResponse(method string, paramsBytes []byte, result any) (response any, handled bool, err error) {
	switch method {
	case protocol.MethodInitialize:
		caps := protocol.ServerCapabilities{}
		if c.scenario.Mode == Pull || c.scenario.Mode == Hybrid {
			caps.DiagnosticProvider = c.diagnosticProviderCapability()
		}
		return protocol.InitializeResult{Capabilities: caps}, false, nil
	case protocol.MethodDocumentSymbols:
		return []protocol.DocumentSymbol{}, false, nil
	case protocol.MethodWorkspaceSymbols:
		return []protocol.SymbolInformation{}, false, nil
	case protocol.MethodDefinition, protocol.MethodReferences:
		return []protocol.Location{}, false, nil
	case protocol.MethodHover, protocol.MethodShutdown:
		return nil, false, nil
	case protocol.MethodDiagnostic:
		return nil, true, c.respondDiagnostic(paramsBytes, result)
	case protocol.MethodWorkspaceDiagnostic:
		return nil, true, c.respondWorkspaceDiagnostic(result)
	default:
		return nil, true, &jsonrpc.MethodNotFoundError{Method: method}
	}
}

// respondDiagnostic answers a textDocument/diagnostic call: decode the
// incoming params (best-effort — a malformed/absent params value degrades to
// the zero value, matching the existing pull-request tests that call with
// nil params), compute the report, and encode it via diagnosticReportJSON so
// a full report's items key survives even when empty. Split out of Call
// purely to keep its cyclomatic complexity down; no behavioural difference.
func (c *Caller) respondDiagnostic(paramsBytes []byte, result any) error {
	var p protocol.DocumentDiagnosticParams
	_ = json.Unmarshal(paramsBytes, &p)
	raw, err := diagnosticReportJSON(c.pullReport(p))
	if err != nil {
		return err
	}
	if result == nil {
		return nil
	}
	return json.Unmarshal(raw, result)
}

// respondWorkspaceDiagnostic answers a workspace/diagnostic call: absent any
// scripted WorkspaceReports, method-not-found (matching most real servers —
// only gopls implements workspace pulls today); otherwise the next scripted
// report, encoded via workspaceDiagnosticReportJSON so a full document
// entry's items key survives even when empty. Split out of Call purely to
// keep its cyclomatic complexity down; no behavioural difference.
func (c *Caller) respondWorkspaceDiagnostic(result any) error {
	if len(c.scenario.WorkspaceReports) == 0 {
		return &jsonrpc.MethodNotFoundError{Method: protocol.MethodWorkspaceDiagnostic}
	}
	raw, err := workspaceDiagnosticReportJSON(c.workspaceReport())
	if err != nil {
		return err
	}
	if result == nil {
		return nil
	}
	return json.Unmarshal(raw, result)
}

// diagnosticProviderCapability builds the InitializeResult's
// diagnosticProvider capability for a Pull or Hybrid scenario: the
// options-object form when DiagnosticOptions is set, else the bare `true`
// (today's default shape).
func (c *Caller) diagnosticProviderCapability() *protocol.BoolOrOptions {
	if c.scenario.DiagnosticOptions == nil {
		return &protocol.BoolOrOptions{Enabled: true}
	}
	raw, err := json.Marshal(c.scenario.DiagnosticOptions)
	if err != nil {
		return &protocol.BoolOrOptions{Enabled: true}
	}
	return &protocol.BoolOrOptions{Enabled: true, Raw: raw}
}

// pullReport computes the textDocument/diagnostic response for one call: it
// serves the next entry from a declarative PullReports script when one is
// set (honouring the incoming previousResultId — see scriptedPullLocked),
// else synthesises a single stable full report that degrades to "unchanged"
// ONLY when params.PreviousResultID matches exactly what this fake would
// have handed out — see Scenario.PullReports.
func (c *Caller) pullReport(params protocol.DocumentDiagnosticParams) protocol.DocumentDiagnosticReport {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.scenario.PullReports) > 0 {
		return c.scriptedPullLocked(params)
	}
	const resultID = "scenario-1"
	if params.PreviousResultID == resultID {
		return protocol.DocumentDiagnosticReport{Kind: protocol.DiagnosticReportUnchanged, ResultID: resultID}
	}
	return protocol.DocumentDiagnosticReport{
		Kind:             protocol.DiagnosticReportFull,
		ResultID:         resultID,
		Items:            c.scenario.AllDiagnostics(),
		RelatedDocuments: c.scenario.RelatedDocuments,
	}
}

// scriptedPullLocked serves the next PullReports entry, honouring the
// incoming previousResultId per Scenario.PullReports' contract: an
// "unchanged" entry requires the incoming ID to match the PRECEDING entry's
// ResultID; on a mismatched or omitted ID a fresh full report is substituted
// (lastScriptedFullLocked) — the fake never claims "nothing changed" to a
// caller whose baseline it cannot verify. Full entries are served as
// scripted. The call counter advances on every call, matching "call N is
// served PullReports[N]" (clamped once exhausted). Caller must hold c.mu.
func (c *Caller) scriptedPullLocked(params protocol.DocumentDiagnosticParams) protocol.DocumentDiagnosticReport {
	idx := c.pullCalls
	if idx >= len(c.scenario.PullReports) {
		idx = len(c.scenario.PullReports) - 1
	}
	c.pullCalls++
	report := c.scenario.PullReports[idx]
	if report.Kind == protocol.DiagnosticReportUnchanged {
		prevID := ""
		if idx > 0 {
			prevID = c.scenario.PullReports[idx-1].ResultID
		}
		if params.PreviousResultID == "" || params.PreviousResultID != prevID {
			report = c.lastScriptedFullLocked(idx)
		}
	}
	if report.Kind == protocol.DiagnosticReportFull && report.RelatedDocuments == nil {
		report.RelatedDocuments = c.scenario.RelatedDocuments
	}
	return report
}

// lastScriptedFullLocked returns the most recent full entry at or before idx
// in the PullReports script — the document state a real server would
// recompute and send in full when it cannot validate the client's
// previousResultId. When the script has no full entry at or before idx
// (pathological: it opens with "unchanged"), it falls back to the default
// synthesis from AllDiagnostics. Caller must hold c.mu.
func (c *Caller) lastScriptedFullLocked(idx int) protocol.DocumentDiagnosticReport {
	for i := idx; i >= 0; i-- {
		if c.scenario.PullReports[i].Kind == protocol.DiagnosticReportFull {
			return c.scenario.PullReports[i]
		}
	}
	return protocol.DocumentDiagnosticReport{
		Kind:     protocol.DiagnosticReportFull,
		ResultID: "scenario-1",
		Items:    c.scenario.AllDiagnostics(),
	}
}

// workspaceReport returns the next scripted workspace/diagnostic response,
// clamped to the final entry once WorkspaceReports is exhausted. Only called
// when len(WorkspaceReports) > 0 — see Call's MethodWorkspaceDiagnostic case.
func (c *Caller) workspaceReport() protocol.WorkspaceDiagnosticReport {
	c.mu.Lock()
	defer c.mu.Unlock()
	idx := c.wsCalls
	if idx >= len(c.scenario.WorkspaceReports) {
		idx = len(c.scenario.WorkspaceReports) - 1
	}
	c.wsCalls++
	return c.scenario.WorkspaceReports[idx]
}

// diagnosticReportJSON encodes report as textDocument/diagnostic wire bytes.
// protocol.DocumentDiagnosticReport.Items carries `omitempty` — correct for
// an "unchanged" report (no items key at all) but wrong for a "full" report
// with zero diagnostics, a distinct and meaningful signal ("this document has
// no problems") that still requires the items key on the wire per LSP 3.17.
// omitempty cannot distinguish "nil, omit" from "empty, keep", so a full
// report is marshalled through a local mirror type without the tag instead of
// changing the shared protocol type (whose omitempty is exactly right for
// every other caller, which only ever decodes this type).
func diagnosticReportJSON(report protocol.DocumentDiagnosticReport) ([]byte, error) {
	if report.Kind != protocol.DiagnosticReportFull {
		return json.Marshal(report)
	}
	items := report.Items
	if items == nil {
		items = []protocol.Diagnostic{}
	}
	return json.Marshal(struct {
		Kind             string                                       `json:"kind"`
		ResultID         string                                       `json:"resultId,omitempty"`
		Items            []protocol.Diagnostic                        `json:"items"`
		RelatedDocuments map[string]protocol.DocumentDiagnosticReport `json:"relatedDocuments,omitempty"`
	}{report.Kind, report.ResultID, items, report.RelatedDocuments})
}

// workspaceDiagnosticReportJSON encodes a workspace/diagnostic response,
// applying diagnosticReportJSON's full-report items-key fix per document
// entry (protocol.WorkspaceDocumentDiagnosticReport.Items has the identical
// omitempty gap).
func workspaceDiagnosticReportJSON(report protocol.WorkspaceDiagnosticReport) ([]byte, error) {
	rawItems := make([]json.RawMessage, len(report.Items))
	for i, item := range report.Items {
		if item.Kind != protocol.DiagnosticReportFull {
			b, err := json.Marshal(item)
			if err != nil {
				return nil, err
			}
			rawItems[i] = b
			continue
		}
		items := item.Items
		if items == nil {
			items = []protocol.Diagnostic{}
		}
		b, err := json.Marshal(struct {
			Kind     string                `json:"kind"`
			ResultID string                `json:"resultId,omitempty"`
			Items    []protocol.Diagnostic `json:"items"`
			URI      string                `json:"uri"`
			Version  *int32                `json:"version"`
		}{item.Kind, item.ResultID, items, item.URI, item.Version})
		if err != nil {
			return nil, err
		}
		rawItems[i] = b
	}
	return json.Marshal(struct {
		Items []json.RawMessage `json:"items"`
	}{rawItems})
}

func (c *Caller) Notify(_ context.Context, method string, params any) error {
	p, err := json.Marshal(params)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.calls = append(c.calls, jsonrpc.RecordedCall{Method: method, Params: p})
	if !allowedNotificationMethods[method] {
		c.unexpectedNotifications = append(c.unexpectedNotifications, method)
	}
	c.mu.Unlock()
	return nil
}

func (c *Caller) SetNotificationHandler(fn func(string, json.RawMessage)) {
	c.mu.Lock()
	c.onNotify = fn
	c.mu.Unlock()
}

func (c *Caller) SetRequestHandler(fn jsonrpc.RequestHandler) {
	c.mu.Lock()
	c.onRequest = fn
	c.mu.Unlock()
}

func (c *Caller) Close() error { return nil }

func (c *Caller) Calls() []jsonrpc.RecordedCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]jsonrpc.RecordedCall(nil), c.calls...)
}

// UnexpectedNotifications returns any client-sent notification methods this
// fake did not recognise as part of the standard LSP lifecycle it models
// (see allowedNotificationMethods). RunConformance checks this after every
// subtest's exchange and fails the test if non-empty.
func (c *Caller) UnexpectedNotifications() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.unexpectedNotifications...)
}

// PushDiagnostics delivers a server notification to the adapter subscriber.
func (c *Caller) PushDiagnostics() error {
	c.mu.Lock()
	fn := c.onNotify
	c.mu.Unlock()
	if fn == nil {
		return errors.New("lsptest: adapter did not install a notification handler")
	}
	p, err := json.Marshal(protocol.PublishDiagnosticsParams{URI: c.scenario.DocumentURI, Diagnostics: c.scenario.AllDiagnostics()})
	if err != nil {
		return err
	}
	fn(protocol.MethodPublishDiagnostics, p)
	return nil
}

// serverRequest delivers a server-initiated request to the adapter's request
// handler and returns the handler's answer. A handler that does not answer before
// ctx ends is reported as such, not waited on for ever: a real server blocks on
// an unanswered request, and a conformance run must name that rather than hang.
func (c *Caller) serverRequest(ctx context.Context, method string, params json.RawMessage) error {
	c.mu.Lock()
	fn := c.onRequest
	c.mu.Unlock()
	if fn == nil {
		return errors.New("lsptest: adapter did not install a request handler")
	}
	answered := make(chan error, 1)
	go func() {
		_, err := fn(ctx, method, params)
		answered <- err
	}()
	select {
	case err := <-answered:
		return err
	case <-ctx.Done():
		return fmt.Errorf("lsptest: the adapter never answered the server's %s request: %w", method, ctx.Err())
	}
}

// RegisterWatcher simulates the dynamic watcher request used by Kotlin and
// several other servers and returns the adapter's response.
func (c *Caller) RegisterWatcher(ctx context.Context) error {
	params := json.RawMessage(`{"registrations":[{"id":"watch-1","method":"workspace/didChangeWatchedFiles","registerOptions":{"watchers":[{"globPattern":"**/*.kt"}]}}]}`)
	return c.serverRequest(ctx, protocol.MethodRegisterCapability, params)
}

// WorkDoneProgressCreate simulates the window/workDoneProgress/create request a
// server sends a client whose handshake advertised window.workDoneProgress, as
// rust-analyzer, gopls, jdtls, kotlin-lsp, sourcekit-lsp and
// typescript-language-server do (pyright, zls and the HTML server send none),
// and returns the adapter's answer: nil for the empty success a server needs
// before it reports on token.
func (c *Caller) WorkDoneProgressCreate(ctx context.Context, token string) error {
	params, err := json.Marshal(map[string]string{"token": token})
	if err != nil {
		return err
	}
	return c.serverRequest(ctx, protocol.MethodWorkDoneProgressCreate, params)
}

// Progress delivers one $/progress notification for token to the adapter's
// subscribers, the way a server reports work-done progress. value is the raw JSON
// of the begin, report or end.
func (c *Caller) Progress(token, value string) error {
	c.mu.Lock()
	fn := c.onNotify
	c.mu.Unlock()
	if fn == nil {
		return errors.New("lsptest: adapter did not install a notification handler")
	}
	params, err := json.Marshal(protocol.ProgressParams{Token: json.RawMessage(token), Value: json.RawMessage(value)})
	if err != nil {
		return err
	}
	fn(protocol.MethodProgress, params)
	return nil
}

// Refresh simulates a server-initiated workspace/diagnostic/refresh request —
// the mechanism a real server uses to tell the client "something changed;
// re-pull". Production wires the actual HANDLING of this one layer above the
// adapter: internal/cli/pool_diagnostics.go's wrapServerRequest, applied in
// poolOnStart, wraps every adapter's own server-request handler in front to
// intercept refresh before it ever reaches the adapter — that one conn-level
// wiring point covers all nine adapters without touching any of them, which is
// why the shared HandleServerRequest helper needs no per-adapter extension
// point for refresh. This harness sits
// at the SAME adapter/conn seam that wrapper decorates, one layer below
// internal/cli, so it cannot exercise the wrapper itself — calling Refresh
// through the adapter's own (unmediated) request handler instead proves the
// adapter's base-case contract: an adapter that does not special-case
// refresh answers it exactly like any other unhandled server-initiated
// method, with a proper method-not-found — which is exactly the fallback
// wrapServerRequest itself uses for every method it does not intercept.
func (c *Caller) Refresh(ctx context.Context) error {
	return c.serverRequest(ctx, protocol.MethodWorkspaceDiagnosticRefresh, json.RawMessage(`null`))
}
