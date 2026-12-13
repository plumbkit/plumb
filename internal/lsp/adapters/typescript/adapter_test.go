package typescript_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	ts "github.com/plumbkit/plumb/internal/lsp/adapters/typescript"
	"github.com/plumbkit/plumb/internal/lsp/jsonrpc"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// initResult is a canned Initialize response.
var initResult = protocol.InitializeResult{
	Capabilities: protocol.ServerCapabilities{
		TextDocumentSync: &protocol.TextDocumentSyncOptions{
			OpenClose: true,
			Change:    protocol.SyncFull,
		},
		HoverProvider:          &protocol.BoolOrOptions{Enabled: true},
		DefinitionProvider:     &protocol.BoolOrOptions{Enabled: true},
		ReferencesProvider:     &protocol.BoolOrOptions{Enabled: true},
		DocumentSymbolProvider: &protocol.BoolOrOptions{Enabled: true},
	},
	ServerInfo: &protocol.ServerInfo{Name: "typescript-language-server", Version: "4.0.0"},
}

// newAdapter sets up a MockCaller with sensible defaults and returns the adapter.
func newAdapter(t *testing.T) (*ts.Adapter, *jsonrpc.MockCaller) {
	t.Helper()
	mock := jsonrpc.NewMockCaller()
	mock.HandleOK(protocol.MethodInitialize, initResult)
	mock.Handle(protocol.MethodInitialized, func(_ json.RawMessage) (any, error) { return nil, nil })
	mock.Handle(protocol.MethodShutdown, func(_ json.RawMessage) (any, error) { return nil, nil })
	mock.Handle(protocol.MethodExit, func(_ json.RawMessage) (any, error) { return nil, nil })
	return ts.New(mock), mock
}

// sourceURI writes a source file and returns its URI. The adapter opens a document
// itself before the requests the server answers only for an open one, and reads the
// file to do so, so a made-up URI would fail those requests before they were sent.
func sourceURI(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("export class Greeter {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return protocol.FileURI(path)
}

func TestAdapter_Initialize(t *testing.T) {
	ad, mock := newAdapter(t)
	ctx := context.Background()

	result, err := ad.Initialize(ctx, ts.DefaultInitParams("file:///project"))
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	if result.ServerInfo == nil || result.ServerInfo.Name != "typescript-language-server" {
		t.Fatalf("unexpected server info: %v", result.ServerInfo)
	}
	caps := ad.Capabilities()
	if caps == nil {
		t.Fatal("expected capabilities to be stored after Initialize")
	}
	if caps.HoverProvider == nil || !caps.HoverProvider.Enabled {
		t.Fatal("expected hover to be enabled")
	}

	calls := mock.Calls()
	if len(calls) != 1 || calls[0].Method != protocol.MethodInitialize {
		t.Fatalf("unexpected calls: %v", calls)
	}
}

func TestAdapter_Initialized(t *testing.T) {
	ad, mock := newAdapter(t)
	ctx := context.Background()

	if _, err := ad.Initialize(ctx, ts.DefaultInitParams("file:///project")); err != nil {
		t.Fatal(err)
	}
	if err := ad.Initialized(ctx); err != nil {
		t.Fatalf("Initialized: %v", err)
	}
	var found bool
	for _, c := range mock.Calls() {
		if c.Method == protocol.MethodInitialized {
			found = true
		}
	}
	if !found {
		t.Fatal("initialized notification not sent")
	}
}

func TestAdapter_DidChangeWatchedFiles(t *testing.T) {
	ad, mock := newAdapter(t)
	ctx := context.Background()
	mock.Handle(protocol.MethodDidChangeWatchedFiles, func(_ json.RawMessage) (any, error) { return nil, nil })

	if _, err := ad.Initialize(ctx, ts.DefaultInitParams("file:///p")); err != nil {
		t.Fatal(err)
	}
	err := ad.DidChangeWatchedFiles(ctx, protocol.DidChangeWatchedFilesParams{
		Changes: []protocol.FileEvent{
			{URI: "file:///p/src/index.ts", Type: protocol.FileChanged},
			{URI: "file:///p/src/new.ts", Type: protocol.FileCreated},
		},
	})
	if err != nil {
		t.Fatalf("DidChangeWatchedFiles: %v", err)
	}
	var found bool
	for _, c := range mock.Calls() {
		if c.Method == protocol.MethodDidChangeWatchedFiles {
			found = true
			var got protocol.DidChangeWatchedFilesParams
			if err := json.Unmarshal(c.Params, &got); err != nil {
				t.Fatalf("unmarshal params: %v", err)
			}
			if len(got.Changes) != 2 {
				t.Fatalf("expected 2 changes, got %d", len(got.Changes))
			}
			if got.Changes[0].Type != protocol.FileChanged {
				t.Errorf("change[0].type = %d, want FileChanged(2)", got.Changes[0].Type)
			}
		}
	}
	if !found {
		t.Fatal("didChangeWatchedFiles notification not sent")
	}
}

func TestAdapter_DidOpenDidClose(t *testing.T) {
	ad, mock := newAdapter(t)
	ctx := context.Background()
	mock.Handle(protocol.MethodDidOpen, func(_ json.RawMessage) (any, error) { return nil, nil })
	mock.Handle(protocol.MethodDidClose, func(_ json.RawMessage) (any, error) { return nil, nil })

	if _, err := ad.Initialize(ctx, ts.DefaultInitParams("file:///p")); err != nil {
		t.Fatal(err)
	}
	if err := ad.Initialized(ctx); err != nil {
		t.Fatal(err)
	}
	if err := ad.DidOpen(ctx, protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI: "file:///p/src/index.ts", LanguageID: "typescript", Version: 1, Text: "const x = 1;\n",
		},
	}); err != nil {
		t.Fatalf("DidOpen: %v", err)
	}
	if err := ad.DidClose(ctx, protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: "file:///p/src/index.ts"},
	}); err != nil {
		t.Fatalf("DidClose: %v", err)
	}
}

func TestAdapter_DocumentSymbols(t *testing.T) {
	ad, mock := newAdapter(t)
	ctx := context.Background()

	expected := []protocol.DocumentSymbol{
		{Name: "Greeter", Kind: protocol.SKClass, Range: protocol.Range{}},
		{Name: "greet", Kind: protocol.SKMethod, Range: protocol.Range{}},
	}
	mock.HandleOK(protocol.MethodDocumentSymbols, expected)

	if _, err := ad.Initialize(ctx, ts.DefaultInitParams("file:///p")); err != nil {
		t.Fatal(err)
	}

	syms, err := ad.DocumentSymbols(ctx, protocol.DocumentSymbolParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: sourceURI(t, "index.ts")},
	})
	if err != nil {
		t.Fatalf("DocumentSymbols: %v", err)
	}
	if len(syms) != len(expected) {
		t.Fatalf("got %d symbols, want %d", len(syms), len(expected))
	}
	if syms[0].Name != "Greeter" {
		t.Fatalf("first symbol: got %q, want %q", syms[0].Name, "Greeter")
	}
}

func TestAdapter_WorkspaceSymbols(t *testing.T) {
	ad, mock := newAdapter(t)
	ctx := context.Background()

	expected := []protocol.SymbolInformation{
		{Name: "Greeter", Kind: protocol.SKClass, Location: protocol.Location{URI: "file:///p/src/index.ts"}},
	}
	mock.HandleOK(protocol.MethodWorkspaceSymbols, expected)

	if _, err := ad.Initialize(ctx, ts.DefaultInitParams("file:///p")); err != nil {
		t.Fatal(err)
	}

	syms, err := ad.WorkspaceSymbols(ctx, protocol.WorkspaceSymbolParams{Query: "Greet"})
	if err != nil {
		t.Fatalf("WorkspaceSymbols: %v", err)
	}
	if len(syms) != 1 || syms[0].Name != "Greeter" {
		t.Fatalf("unexpected symbols: %v", syms)
	}
}

func TestAdapter_Definition(t *testing.T) {
	ad, mock := newAdapter(t)
	ctx := context.Background()

	expected := []protocol.Location{
		{URI: "file:///p/src/index.ts", Range: protocol.Range{Start: protocol.Position{Line: 3}}},
	}
	mock.HandleOK(protocol.MethodDefinition, expected)

	if _, err := ad.Initialize(ctx, ts.DefaultInitParams("file:///p")); err != nil {
		t.Fatal(err)
	}

	locs, err := ad.Definition(ctx, protocol.DefinitionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: sourceURI(t, "index.ts")},
		Position:     protocol.Position{Line: 12, Character: 4},
	})
	if err != nil {
		t.Fatalf("Definition: %v", err)
	}
	if len(locs) != 1 {
		t.Fatalf("got %d locations, want 1", len(locs))
	}
}

func TestAdapter_References(t *testing.T) {
	ad, mock := newAdapter(t)
	ctx := context.Background()

	expected := []protocol.Location{
		{URI: "file:///p/src/index.ts", Range: protocol.Range{Start: protocol.Position{Line: 10}}},
		{URI: "file:///p/src/index.ts", Range: protocol.Range{Start: protocol.Position{Line: 14}}},
	}
	mock.HandleOK(protocol.MethodReferences, expected)

	if _, err := ad.Initialize(ctx, ts.DefaultInitParams("file:///p")); err != nil {
		t.Fatal(err)
	}

	refs, err := ad.References(ctx, protocol.ReferenceParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: sourceURI(t, "index.ts")},
		Position:     protocol.Position{Line: 3, Character: 6},
		Context:      protocol.ReferenceContext{IncludeDeclaration: true},
	})
	if err != nil {
		t.Fatalf("References: %v", err)
	}
	if len(refs) != 2 {
		t.Fatalf("got %d refs, want 2", len(refs))
	}
}

func TestAdapter_Hover(t *testing.T) {
	ad, mock := newAdapter(t)
	ctx := context.Background()

	expected := protocol.Hover{
		Contents: protocol.MarkupContent{Kind: "markdown", Value: "```typescript\nclass Greeter\n```"},
	}
	mock.HandleOK(protocol.MethodHover, expected)

	if _, err := ad.Initialize(ctx, ts.DefaultInitParams("file:///p")); err != nil {
		t.Fatal(err)
	}

	hover, err := ad.Hover(ctx, protocol.HoverParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: sourceURI(t, "index.ts")},
		Position:     protocol.Position{Line: 3, Character: 6},
	})
	if err != nil {
		t.Fatalf("Hover: %v", err)
	}
	if hover == nil {
		t.Fatal("expected non-nil hover")
	}
	if hover.Contents.Kind != "markdown" {
		t.Fatalf("got kind %q, want markdown", hover.Contents.Kind)
	}
}

func TestAdapter_Rename(t *testing.T) {
	ad, mock := newAdapter(t)
	ctx := context.Background()

	expected := protocol.WorkspaceEdit{
		Changes: map[string][]protocol.TextEdit{
			"file:///p/src/index.ts": {
				{Range: protocol.Range{Start: protocol.Position{Line: 3}}, NewText: "Welcomer"},
			},
		},
	}
	mock.HandleOK(protocol.MethodPrepareRename, protocol.PrepareRenameResult{
		Range:       protocol.Range{Start: protocol.Position{Line: 3}},
		Placeholder: "Greeter",
	})
	mock.HandleOK(protocol.MethodRename, expected)

	if _, err := ad.Initialize(ctx, ts.DefaultInitParams("file:///p")); err != nil {
		t.Fatal(err)
	}

	prep, err := ad.PrepareRename(ctx, protocol.PrepareRenameParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: sourceURI(t, "index.ts")},
		Position:     protocol.Position{Line: 3, Character: 6},
	})
	if err != nil {
		t.Fatalf("PrepareRename: %v", err)
	}
	if prep.Placeholder != "Greeter" {
		t.Fatalf("got placeholder %q, want Greeter", prep.Placeholder)
	}

	edit, err := ad.Rename(ctx, protocol.RenameParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: sourceURI(t, "index.ts")},
		Position:     protocol.Position{Line: 3, Character: 6},
		NewName:      "Welcomer",
	})
	if err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if edit == nil {
		t.Fatal("expected non-nil edit")
	}
	if len(edit.Changes["file:///p/src/index.ts"]) != 1 {
		t.Fatalf("unexpected edit: %v", edit)
	}
}

func TestAdapter_Subscribe(t *testing.T) {
	ad, mock := newAdapter(t)
	ctx := context.Background()

	received := make(chan string, 1)
	unsubscribe := ad.Subscribe(func(method string, _ json.RawMessage) {
		received <- method
	})

	if _, err := ad.Initialize(ctx, ts.DefaultInitParams("file:///p")); err != nil {
		t.Fatal(err)
	}

	if err := mock.Push(protocol.MethodPublishDiagnostics, protocol.PublishDiagnosticsParams{
		URI:         "file:///p/src/index.ts",
		Diagnostics: []protocol.Diagnostic{},
	}); err != nil {
		t.Fatal(err)
	}

	select {
	case method := <-received:
		if method != protocol.MethodPublishDiagnostics {
			t.Fatalf("got %q, want publishDiagnostics", method)
		}
	default:
		t.Fatal("notification not delivered to subscriber")
	}

	unsubscribe()
	if err := mock.Push(protocol.MethodPublishDiagnostics, protocol.PublishDiagnosticsParams{}); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-received:
		t.Fatalf("received notification after unsubscribe: %q", m)
	default:
	}
}

func TestAdapter_Diagnostic_Pull(t *testing.T) {
	ad, mock := newAdapter(t)
	ctx := context.Background()

	report := protocol.DocumentDiagnosticReport{
		Kind:     protocol.DiagnosticReportFull,
		ResultID: "r1",
		Items: []protocol.Diagnostic{
			{
				Range:    protocol.Range{Start: protocol.Position{Line: 2, Character: 6}},
				Severity: protocol.SevError,
				Message:  "Type 'string' is not assignable to type 'number'.",
			},
		},
	}
	mock.HandleOK(protocol.MethodDiagnostic, report)

	if _, err := ad.Initialize(ctx, ts.DefaultInitParams("file:///p")); err != nil {
		t.Fatal(err)
	}

	got, err := ad.Diagnostic(ctx, protocol.DocumentDiagnosticParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: "file:///p/src/broken.ts"},
	})
	if err != nil {
		t.Fatalf("Diagnostic: %v", err)
	}
	if got.Kind != protocol.DiagnosticReportFull {
		t.Fatalf("kind = %q, want full", got.Kind)
	}
	if len(got.Items) != 1 || got.Items[0].Severity != protocol.SevError {
		t.Fatalf("unexpected items: %#v", got.Items)
	}

	// The request must carry the document identifier on the wire.
	var found bool
	for _, c := range mock.Calls() {
		if c.Method == protocol.MethodDiagnostic {
			found = true
			var p protocol.DocumentDiagnosticParams
			if err := json.Unmarshal(c.Params, &p); err != nil {
				t.Fatalf("unmarshal params: %v", err)
			}
			if p.TextDocument.URI != "file:///p/src/broken.ts" {
				t.Fatalf("uri = %q, want file:///p/src/broken.ts", p.TextDocument.URI)
			}
		}
	}
	if !found {
		t.Fatal("textDocument/diagnostic request not sent")
	}
}

func TestAdapter_SupportsPullDiagnostics(t *testing.T) {
	ctx := context.Background()

	// Server that advertises diagnosticProvider → pull supported.
	pullCaps := initResult
	pullCaps.Capabilities.DiagnosticProvider = &protocol.BoolOrOptions{Enabled: true}
	mock := jsonrpc.NewMockCaller()
	mock.HandleOK(protocol.MethodInitialize, pullCaps)
	ad := ts.New(mock)
	if ad.SupportsPullDiagnostics() {
		t.Fatal("expected false before Initialize")
	}
	if _, err := ad.Initialize(ctx, ts.DefaultInitParams("file:///p")); err != nil {
		t.Fatal(err)
	}
	if !ad.SupportsPullDiagnostics() {
		t.Fatal("expected pull diagnostics support when server advertises diagnosticProvider")
	}

	// Push-only server (the default initResult) → pull not supported.
	adPush, _ := newAdapter(t)
	if _, err := adPush.Initialize(ctx, ts.DefaultInitParams("file:///p")); err != nil {
		t.Fatal(err)
	}
	if adPush.SupportsPullDiagnostics() {
		t.Fatal("expected pull diagnostics unsupported when server omits diagnosticProvider")
	}
}

func TestAdapter_Capabilities_NilBeforeInitialize(t *testing.T) {
	mock := jsonrpc.NewMockCaller()
	ad := ts.New(mock)
	if ad.Capabilities() != nil {
		t.Fatal("expected nil capabilities before Initialize")
	}
}

// TestAdapter_OpensEachDocumentUnderItsOwnLanguage pins what one adapter serving
// TypeScript and JavaScript, each with and without JSX, must tell the server: the
// languageId of the document it opens, taken from the document's own extension.
func TestAdapter_OpensEachDocumentUnderItsOwnLanguage(t *testing.T) {
	for name, want := range map[string]string{
		"a.ts": "typescript", "b.tsx": "typescriptreact", "c.js": "javascript", "d.jsx": "javascriptreact",
	} {
		t.Run(name, func(t *testing.T) {
			ad, mock := newAdapter(t)
			mock.HandleOK(protocol.MethodDocumentSymbols, []protocol.DocumentSymbol{})
			if _, err := ad.Initialize(context.Background(), ts.DefaultInitParams("file:///p")); err != nil {
				t.Fatal(err)
			}

			if _, err := ad.DocumentSymbols(context.Background(), protocol.DocumentSymbolParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: sourceURI(t, name)},
			}); err != nil {
				t.Fatalf("DocumentSymbols: %v", err)
			}

			for _, c := range mock.Calls() {
				if c.Method != protocol.MethodDidOpen {
					continue
				}
				var p protocol.DidOpenTextDocumentParams
				if err := json.Unmarshal(c.Params, &p); err != nil {
					t.Fatal(err)
				}
				if p.TextDocument.LanguageID != want {
					t.Fatalf("%s opened as %q, want %q", name, p.TextDocument.LanguageID, want)
				}
				return
			}
			t.Fatal("no didOpen was sent for a document the server was never told about")
		})
	}
}

// TestAdapter_ADocumentTheServerGoesQuietAboutIsClosedAndOpenedAgain is the adapter
// wiring base.PublishWatch in, with the clock that ships: typescript-language-server
// keeps the report it last held for a file, so a document opened again after its
// analysis finished late publishes nothing, and the only way to hear from it is to
// close it and open it again. The document comes back under its own language, from
// the file, and only until the server has been asked twice.
func TestAdapter_ADocumentTheServerGoesQuietAboutIsClosedAndOpenedAgain(t *testing.T) {
	ad, mock := newAdapter(t)
	for _, m := range []string{protocol.MethodDidOpen, protocol.MethodDidClose} {
		mock.Handle(m, func(_ json.RawMessage) (any, error) { return nil, nil })
	}
	uri := sourceURI(t, "view.tsx")
	if err := ad.DidOpen(context.Background(), protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri, LanguageID: "typescriptreact", Version: 1, Text: "export class Greeter {}\n"},
	}); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for countCalls(mock, protocol.MethodDidOpen) < 3 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	// A third re-sync, if the watch allowed one, would come a second after the second.
	time.Sleep(1300 * time.Millisecond)

	var sequence []string
	for _, c := range mock.Calls() {
		if c.Method != protocol.MethodDidOpen && c.Method != protocol.MethodDidClose {
			continue
		}
		sequence = append(sequence, c.Method)
		if c.Method != protocol.MethodDidOpen {
			continue
		}
		var p protocol.DidOpenTextDocumentParams
		if err := json.Unmarshal(c.Params, &p); err != nil {
			t.Fatal(err)
		}
		if p.TextDocument.LanguageID != "typescriptreact" || p.TextDocument.Text != "export class Greeter {}\n" {
			t.Errorf("didOpen = %q %q, want the document under its own language, with the file's text", p.TextDocument.LanguageID, p.TextDocument.Text)
		}
	}
	want := []string{
		protocol.MethodDidOpen,
		protocol.MethodDidClose, protocol.MethodDidOpen,
		protocol.MethodDidClose, protocol.MethodDidOpen,
	}
	if !reflect.DeepEqual(sequence, want) {
		t.Fatalf("sent %q, want the open and then two re-syncs, each a close and an open: %q", sequence, want)
	}
}

func countCalls(mock *jsonrpc.MockCaller, method string) int {
	n := 0
	for _, c := range mock.Calls() {
		if c.Method == method {
			n++
		}
	}
	return n
}

// TestAdapter_PublishWatchIsOneSecondTwice pins the figures the watch ships with,
// because each is a trade the real server decides. The server publishes 0.3 to 0.4 s
// after an open, so a second does not re-sync a healthy document; and an answer that
// had to be healed takes the second, the server's analysis and the two seconds the
// diagnostics cache holds an empty report that could be a close's answer, about 3.4 s,
// where the real-server test allows 5 s. Change them with a run of that test under
// load.
func TestAdapter_PublishWatchIsOneSecondTwice(t *testing.T) {
	got := ts.ShippedPublishWatch()

	if got.After != time.Second || got.Max != 2 {
		t.Fatalf("publish watch = %+v, want After 1s and Max 2", got)
	}
}
