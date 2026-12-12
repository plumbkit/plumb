// Package conformance runs a reusable adapter contract against lsptest.
package conformance

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/jsonrpc"
	"github.com/plumbkit/plumb/internal/lsp/lsptest"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// Factory constructs the adapter under test from a fake jsonrpc.Caller.
type Factory func(jsonrpc.Caller) lsp.Client

// InitParamsFactory builds an adapter's push-first default InitializeParams
// for rootURI — each adapter's conformance_test.go passes its own package's
// DefaultInitParams (gopls.DefaultInitParams, zig.DefaultInitParams, …).
// Routing negotiation through the adapter's OWN params (rather than a
// generic literal built inline here) is what makes negotiation part of what
// this harness proves: for a scenario with Mode Pull or Hybrid, newAdapter
// (below) applies the SAME two-step swap internal/cli/pool_adapters.go's
// initParamsFor performs at runtime — an lsp.PullInitializer adapter (gopls)
// customises its own params via EnablePullDiagnostics; every other adapter
// gets the generic protocol.ClientCapabilitiesFor(true) capability swap.
// conformance cannot import internal/cli to reuse initParamsFor directly:
// internal/cli sits above internal/lsp in the layer stack.
type InitParamsFactory func(rootURI string) protocol.InitializeParams

// pullClient is the optional document-pull surface an adapter may expose.
type pullClient interface {
	SupportsPullDiagnostics() bool
	Diagnostic(context.Context, protocol.DocumentDiagnosticParams) (*protocol.DocumentDiagnosticReport, error)
}

// workspacePullClient is the optional workspace-pull surface an adapter may
// expose (only gopls implements it today).
type workspacePullClient interface {
	WorkspaceDiagnostic(context.Context, protocol.WorkspaceDiagnosticParams) (*protocol.WorkspaceDiagnosticReport, error)
}

// WriteFixture materialises files — absolute path to contents — on disk,
// creating parent directories as needed. Both harnesses in this package query
// the document through the adapter, and the adapters that open lazily
// (sourcekit-lsp, zls, vscode-html-language-server) read it from the filesystem
// themselves, so a scenario's files must be real rather than in-memory.
//
// The owner-only modes are gosec's (G301/G306) rather than a fixture
// requirement: only the test process ever reads these files.
func WriteFixture(t *testing.T, files map[string]string) {
	t.Helper()
	for path, body := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// adapterFactory builds a fresh adapter + fake server pair from sc, fully
// initialized (Initialize + Initialized already sent). Subtests that need a
// scenario variant (e.g. forcing method-not-found) build a local copy of the
// outer scenario and pass it here instead of reusing the shared one, so each
// subtest's fake state is isolated even when scenarios share most fields.
type adapterFactory func(t *testing.T, sc lsptest.Scenario) (lsp.Client, *lsptest.Caller, context.Context)

// RunConformance runs independent subtests so one failure never suppresses
// the remainder of the adapter contract. Each subtest is guarded on the
// scenario fields it needs (e.g. "pull-only" skips when Mode is Push) and
// t.Skip states why; when a subtest's prerequisites ARE met it runs to
// completion with real assertions — see the per-subtest functions in this
// file and conformance_pull.go for the branching this comment summarises.
func RunConformance(t *testing.T, factory Factory, initParams InitParamsFactory, s lsptest.Scenario) {
	t.Helper()
	newAdapter := func(t *testing.T, sc lsptest.Scenario) (lsp.Client, *lsptest.Caller, context.Context) {
		t.Helper()
		server := lsptest.NewCaller(sc)
		adapter := factory(server)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		t.Cleanup(cancel)
		t.Cleanup(func() {
			if u := server.UnexpectedNotifications(); len(u) > 0 {
				t.Errorf("adapter sent unexpected notification method(s) %v", u)
			}
		})
		params := initParams(sc.RootURI)
		if sc.Mode == lsptest.Pull || sc.Mode == lsptest.Hybrid {
			if pi, ok := adapter.(lsp.PullInitializer); ok {
				pi.EnablePullDiagnostics(&params)
			} else {
				params.Capabilities = protocol.ClientCapabilitiesFor(true)
			}
		}
		if _, err := adapter.Initialize(ctx, params); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		if err := adapter.Initialized(ctx); err != nil {
			t.Fatalf("Initialized: %v", err)
		}
		return adapter, server, ctx
	}

	t.Run("lifecycle", func(t *testing.T) { runLifecycleSubtest(t, s, newAdapter) })
	t.Run("handshake capabilities", func(t *testing.T) { runHandshakeCapabilitiesSubtest(t, s, newAdapter) })
	t.Run("work-done progress", func(t *testing.T) { runWorkDoneProgressSubtest(t, s, newAdapter) })
	t.Run("document lifecycle and queries", func(t *testing.T) { runDocumentQueriesSubtest(t, s, newAdapter) })
	t.Run("push baseline", func(t *testing.T) { runPushBaselineSubtest(t, s, newAdapter) })
	t.Run("pull-only", func(t *testing.T) { runPullOnlySubtest(t, s, newAdapter) })
	t.Run("hybrid", func(t *testing.T) { runHybridSubtest(t, s, newAdapter) })
	t.Run("unchanged/result-ID", func(t *testing.T) { runUnchangedResultIDSubtest(t, s, newAdapter) })
	t.Run("related documents", func(t *testing.T) { runRelatedDocumentsSubtest(t, s, newAdapter) })
	t.Run("workspace pull", func(t *testing.T) { runWorkspacePullSubtest(t, s, newAdapter) })
	t.Run("refresh", func(t *testing.T) { runRefreshSubtest(t, s, newAdapter) })
	t.Run("method-not-found downgrade", func(t *testing.T) { runMethodNotFoundDowngradeSubtest(t, s, newAdapter) })
	if s.RegisterWatch {
		t.Run("dynamic watcher registration", func(t *testing.T) { runDynamicWatcherSubtest(t, s, newAdapter) })
	}
}

func runLifecycleSubtest(t *testing.T, s lsptest.Scenario, newAdapter adapterFactory) {
	t.Helper()
	adapter, _, ctx := newAdapter(t, s)
	if err := adapter.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := adapter.Exit(ctx); err != nil {
		t.Fatalf("Exit: %v", err)
	}
}

// runHandshakeCapabilitiesSubtest proves the initialize request the adapter
// actually sent advertises the two client capabilities that change what every
// server tells plumb: textDocument.callHierarchy (typescript-language-server
// declares callHierarchyProvider only to a client that has it) and
// window.workDoneProgress (rust-analyzer reports no progress without it). It reads
// the wire form of the recorded request, not the adapter's params struct, so an
// adapter that builds its own capabilities and leaves one out fails here. Runs in
// every diagnostics mode: pull swaps the capabilities, and the swap must keep both.
func runHandshakeCapabilitiesSubtest(t *testing.T, s lsptest.Scenario, newAdapter adapterFactory) {
	t.Helper()
	_, server, _ := newAdapter(t, s)
	var req *jsonrpc.RecordedCall
	for _, c := range server.Calls() {
		if c.Method == protocol.MethodInitialize {
			req = &c
			break
		}
	}
	if req == nil {
		t.Fatal("the adapter sent no initialize request")
	}
	var wire struct {
		Capabilities struct {
			TextDocument struct {
				CallHierarchy *struct {
					DynamicRegistration *bool `json:"dynamicRegistration"`
				} `json:"callHierarchy"`
			} `json:"textDocument"`
			Window struct {
				WorkDoneProgress bool `json:"workDoneProgress"`
			} `json:"window"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(req.Params, &wire); err != nil {
		t.Fatalf("initialize params do not decode: %v", err)
	}
	ch := wire.Capabilities.TextDocument.CallHierarchy
	if ch == nil {
		t.Error("the handshake does not advertise textDocument.callHierarchy: typescript-language-server then declares no call hierarchy")
	} else if ch.DynamicRegistration == nil || *ch.DynamicRegistration {
		t.Errorf("textDocument.callHierarchy.dynamicRegistration = %v, want an explicit false: plumb answers no registration for it", ch.DynamicRegistration)
	}
	if !wire.Capabilities.Window.WorkDoneProgress {
		t.Error("the handshake does not advertise window.workDoneProgress: rust-analyzer then reports no progress")
	}
}

// runWorkDoneProgressSubtest proves an adapter does what a server that was told
// the client accepts work-done progress needs of it. The server's
// window/workDoneProgress/create must be answered with a success (an unanswered
// or refused request can stall the server, or make it drop the progress it meant
// to report), and the $/progress notifications that follow must reach a
// subscriber, where lsp.ProgressTracker turns them into "this server is still
// working". Runs unconditionally: every adapter, in every mode, handles it alike.
func runWorkDoneProgressSubtest(t *testing.T, s lsptest.Scenario, newAdapter adapterFactory) {
	t.Helper()
	adapter, server, ctx := newAdapter(t, s)
	var tracker lsp.ProgressTracker
	unsubscribe := adapter.Subscribe(tracker.Handle)
	defer unsubscribe()

	if err := server.WorkDoneProgressCreate(ctx, "conformance/indexing"); err != nil {
		t.Fatalf("the server's window/workDoneProgress/create was not answered with a success: %v", err)
	}
	if err := server.Progress(`"conformance/indexing"`, `{"kind":"begin","title":"Indexing"}`); err != nil {
		t.Fatal(err)
	}
	if got := tracker.Titles(); len(got) != 1 || got[0] != "Indexing" {
		t.Fatalf("after the server's begin, active work = %q, want [Indexing]: the adapter does not deliver $/progress to its subscribers", got)
	}
	if err := server.Progress(`"conformance/indexing"`, `{"kind":"end"}`); err != nil {
		t.Fatal(err)
	}
	if got := tracker.Titles(); got != nil {
		t.Fatalf("after the server's end, active work = %q, want none", got)
	}
}

func runDocumentQueriesSubtest(t *testing.T, s lsptest.Scenario, newAdapter adapterFactory) {
	t.Helper()
	adapter, _, ctx := newAdapter(t, s)
	doc := protocol.TextDocumentItem{URI: s.DocumentURI, LanguageID: s.LanguageID, Version: 1, Text: s.Source}
	if err := adapter.DidOpen(ctx, protocol.DidOpenTextDocumentParams{TextDocument: doc}); err != nil {
		t.Fatalf("DidOpen: %v", err)
	}
	if _, err := adapter.DocumentSymbols(ctx, protocol.DocumentSymbolParams{TextDocument: protocol.TextDocumentIdentifier{URI: s.DocumentURI}}); err != nil {
		t.Fatalf("DocumentSymbols: %v", err)
	}
	if _, err := adapter.WorkspaceSymbols(ctx, protocol.WorkspaceSymbolParams{Query: "sample"}); err != nil {
		t.Fatalf("WorkspaceSymbols: %v", err)
	}
	if err := adapter.DidClose(ctx, protocol.DidCloseTextDocumentParams{TextDocument: protocol.TextDocumentIdentifier{URI: s.DocumentURI}}); err != nil {
		t.Fatalf("DidClose: %v", err)
	}
}

func runPushBaselineSubtest(t *testing.T, s lsptest.Scenario, newAdapter adapterFactory) {
	t.Helper()
	if s.Mode != lsptest.Push && s.Mode != lsptest.Hybrid {
		t.Skip("scenario does not advertise push")
	}
	adapter, server, ctx := newAdapter(t, s)
	got := make(chan protocol.PublishDiagnosticsParams, 1)
	unsubscribe := adapter.Subscribe(func(method string, raw json.RawMessage) {
		if method != protocol.MethodPublishDiagnostics {
			return
		}
		var p protocol.PublishDiagnosticsParams
		if json.Unmarshal(raw, &p) == nil {
			got <- p
		}
	})
	defer unsubscribe()
	if err := server.PushDiagnostics(); err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-got:
		assertDiagnostics(t, p.Diagnostics, s.AllDiagnostics())
	case <-ctx.Done():
		t.Fatal("push diagnostic not delivered")
	}
}

func runPullOnlySubtest(t *testing.T, s lsptest.Scenario, newAdapter adapterFactory) {
	t.Helper()
	if s.Mode != lsptest.Pull && s.Mode != lsptest.Hybrid {
		t.Skip("scenario does not advertise pull")
	}
	adapter, _, ctx := newAdapter(t, s)
	pull, ok := adapter.(pullClient)
	if !ok || !pull.SupportsPullDiagnostics() {
		t.Fatal("adapter did not expose advertised pull diagnostics")
	}
	if s.DiagnosticOptions != nil {
		opts, enabled := adapter.Capabilities().DiagnosticOptions()
		if !enabled || opts == nil || *opts != *s.DiagnosticOptions {
			t.Fatalf("DiagnosticOptions() = %#v, %v, want %#v, true", opts, enabled, s.DiagnosticOptions)
		}
	}
	report, err := pull.Diagnostic(ctx, protocol.DocumentDiagnosticParams{TextDocument: protocol.TextDocumentIdentifier{URI: s.DocumentURI}})
	if err != nil {
		t.Fatal(err)
	}
	assertDiagnostics(t, report.Items, s.AllDiagnostics())
}

func runHybridSubtest(t *testing.T, s lsptest.Scenario, newAdapter adapterFactory) {
	t.Helper()
	if s.Mode != lsptest.Hybrid {
		t.Skip("scenario is not hybrid")
	}
	adapter, server, ctx := newAdapter(t, s)
	got := make(chan protocol.PublishDiagnosticsParams, 1)
	unsubscribe := adapter.Subscribe(func(method string, raw json.RawMessage) {
		if method != protocol.MethodPublishDiagnostics {
			return
		}
		var p protocol.PublishDiagnosticsParams
		if json.Unmarshal(raw, &p) == nil {
			got <- p
		}
	})
	defer unsubscribe()
	if err := server.PushDiagnostics(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-got:
	case <-ctx.Done():
		t.Fatal("hybrid connection did not deliver its push notification")
	}
	pull, ok := adapter.(pullClient)
	if !ok || !pull.SupportsPullDiagnostics() {
		t.Fatal("hybrid connection did not also expose pull diagnostics")
	}
	if _, err := pull.Diagnostic(ctx, protocol.DocumentDiagnosticParams{TextDocument: protocol.TextDocumentIdentifier{URI: s.DocumentURI}}); err != nil {
		t.Fatalf("hybrid connection's pull call failed: %v", err)
	}
}

func runDynamicWatcherSubtest(t *testing.T, s lsptest.Scenario, newAdapter adapterFactory) {
	t.Helper()
	_, server, ctx := newAdapter(t, s)
	if err := server.RegisterWatcher(ctx); err != nil {
		t.Fatal(err)
	}
}

// assertDiagnostics fails t when got does not carry exactly want's messages,
// in order. Shared by every subtest that compares a delivered/pulled
// diagnostic set against Scenario.AllDiagnostics().
func assertDiagnostics(t *testing.T, got, want []protocol.Diagnostic) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("diagnostics = %#v, want %d item(s)", got, len(want))
	}
	for i, d := range want {
		if got[i].Message != d.Message {
			t.Fatalf("diagnostics[%d] = %#v, want message %q", i, got[i], d.Message)
		}
	}
}
