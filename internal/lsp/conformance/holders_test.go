package conformance

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/adapters/gopls"
	"github.com/plumbkit/plumb/internal/lsp/adapters/html"
	"github.com/plumbkit/plumb/internal/lsp/adapters/jdtls"
	"github.com/plumbkit/plumb/internal/lsp/adapters/kotlin"
	"github.com/plumbkit/plumb/internal/lsp/adapters/pyright"
	"github.com/plumbkit/plumb/internal/lsp/adapters/rust"
	"github.com/plumbkit/plumb/internal/lsp/adapters/swift"
	"github.com/plumbkit/plumb/internal/lsp/adapters/typescript"
	"github.com/plumbkit/plumb/internal/lsp/adapters/zig"
	"github.com/plumbkit/plumb/internal/lsp/jsonrpc"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
)

// This file pins two properties of how adapters keep documents open for the tool
// calls that open them (find_references, the diagnostics tool's open-and-wait), as
// the base.OpenTracker accounts for them: every adapter counts its holders, and a
// lazy-opening adapter's request keeps its document open while it is in flight.

// everyAdapter builds each of the nine adapters through its own package's New.
func everyAdapter() map[string]func(jsonrpc.Caller) lsp.Client {
	return map[string]func(jsonrpc.Caller) lsp.Client{
		"gopls":      func(c jsonrpc.Caller) lsp.Client { return gopls.New(c) },
		"pyright":    func(c jsonrpc.Caller) lsp.Client { return pyright.New(c) },
		"typescript": func(c jsonrpc.Caller) lsp.Client { return typescript.New(c) },
		"jdtls":      func(c jsonrpc.Caller) lsp.Client { return jdtls.New(c) },
		"rust":       func(c jsonrpc.Caller) lsp.Client { return rust.New(c) },
		"zig":        func(c jsonrpc.Caller) lsp.Client { return zig.New(c) },
		"swift":      func(c jsonrpc.Caller) lsp.Client { return swift.New(c) },
		"kotlin":     func(c jsonrpc.Caller) lsp.Client { return kotlin.New(c) },
		"html":       func(c jsonrpc.Caller) lsp.Client { return html.New(c) },
	}
}

func countNotifications(conn *jsonrpc.MockCaller, method string) int {
	n := 0
	for _, c := range conn.Calls() {
		if c.Method == method {
			n++
		}
	}
	return n
}

// TestAdapters_OverlappingCallsShareOneOpen holds every adapter to the count the
// lazy-opening four used to keep to themselves. Two tool calls open one document
// through lsp.Client.DidOpen and each closes it when it ends. Without the count the
// second open replaces the first call's document and the first close takes it from
// the second call, whichever server it is: typescript-language-server loses it to
// the same race as zls does.
func TestAdapters_OverlappingCallsShareOneOpen(t *testing.T) {
	const uri = "file:///w/src/file.txt"
	for name, newAdapter := range everyAdapter() {
		t.Run(name, func(t *testing.T) {
			conn := jsonrpc.NewMockCaller()
			adapter := newAdapter(conn)
			ctx := context.Background()
			item := protocol.TextDocumentItem{URI: uri, LanguageID: "plaintext", Version: 1, Text: "text"}

			for range 2 { // call A, then call B
				if err := adapter.DidOpen(ctx, protocol.DidOpenTextDocumentParams{TextDocument: item}); err != nil {
					t.Fatalf("DidOpen = %v", err)
				}
			}
			closeIt := func() {
				t.Helper()
				if err := adapter.DidClose(ctx, protocol.DidCloseTextDocumentParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: uri},
				}); err != nil {
					t.Fatalf("DidClose = %v", err)
				}
			}
			closeIt() // call A ends
			if got := countNotifications(conn, protocol.MethodDidClose); got != 0 {
				t.Errorf("sent %d didClose while call B still holds the document, want 0", got)
			}
			if got := countNotifications(conn, protocol.MethodDidOpen); got != 1 {
				t.Errorf("sent %d didOpen for two overlapping calls, want 1", got)
			}

			closeIt() // call B ends
			if got := countNotifications(conn, protocol.MethodDidClose); got != 1 {
				t.Errorf("sent %d didClose once the last holder let go, want 1", got)
			}
		})
	}
	if want := 9; len(everyAdapter()) != want {
		t.Fatalf("table covers %d adapters, want %d: add the new adapter", len(everyAdapter()), want)
	}
}

// TestLazyOpenAdapters_EveryEnsuringRequestHoldsItsDocument is the window the
// lazy-open adapters used to leave: a request that made sure its document was open
// held nothing while the server answered, so another call's last close could pull
// the document out between the open and the answer, and zls then said the symbol
// did not exist. For every method that opens its document first (the matrix in
// lazyOpenMethods), a call that opens and closes the same document start to finish
// while the request is in flight sends no didClose.
func TestLazyOpenAdapters_EveryEnsuringRequestHoldsItsDocument(t *testing.T) {
	for _, m := range lazyOpenMethods(t) {
		t.Run(m.method, func(t *testing.T) {
			for _, a := range lazyOpenAdapters(t) {
				if m.opens[a.name] == 0 {
					continue // this server answers the request without the document open
				}
				t.Run(a.name, func(t *testing.T) {
					conn := jsonrpc.NewMockCaller()
					started, release := make(chan struct{}), make(chan struct{})
					var once sync.Once
					conn.Handle(m.method, func(json.RawMessage) (any, error) {
						once.Do(func() { close(started) })
						<-release
						return m.reply, nil
					})
					adapter := a.newAdapter(conn)
					ctx := context.Background()

					done := make(chan error, 1)
					go func() { done <- m.invoke(ctx, adapter, a.doc) }()
					select {
					case <-started:
					case <-time.After(10 * time.Second):
						t.Fatalf("%s never reached the server", m.method)
					}

					// Another call on the same file, start to finish, mid-request.
					item := protocol.TextDocumentItem{URI: a.doc.URI, LanguageID: "plaintext", Version: 1, Text: "text"}
					if err := adapter.DidOpen(ctx, protocol.DidOpenTextDocumentParams{TextDocument: item}); err != nil {
						t.Fatalf("DidOpen = %v", err)
					}
					if err := adapter.DidClose(ctx, protocol.DidCloseTextDocumentParams{TextDocument: a.doc}); err != nil {
						t.Fatalf("DidClose = %v", err)
					}
					if got := countNotifications(conn, protocol.MethodDidClose); got != 0 {
						t.Errorf("%s on the %s adapter: a call ending mid-request sent %d didClose — the request "+
							"does not hold its document", m.method, a.name, got)
					}

					close(release)
					select {
					case err := <-done:
						if err != nil {
							t.Fatalf("%s = %v, want nil error", m.method, err)
						}
					case <-time.After(10 * time.Second):
						t.Fatalf("%s never finished", m.method)
					}
				})
			}
		})
	}
}

// documentSymbolsNeedTheDocumentOpen records, for every adapter, what its real server
// was measured to do with a documentSymbol request for a document that is not open:
// true when it answers with no symbols at all, so that find_references by symbol_name
// reports a symbol that exists as "No symbol named"; false when it reads the file
// itself. Measured against the installed servers, not assumed from their documents:
// pyright and typescript-language-server were found to belong with the first group by
// exactly that report, gopls, rust-analyzer and jdtls to read the file themselves.
// A new adapter must say which it is.
var documentSymbolsNeedTheDocumentOpen = map[string]bool{
	"gopls": false, "rust": false, "jdtls": false,
	"pyright": true, "typescript": true, "zig": true, "swift": true, "html": true, "kotlin": true,
}

// TestEveryAdapter_DocumentSymbolsOnADocumentNobodyOpened holds each of the nine
// adapters to what its server needs when documentSymbol is asked of a document that
// nobody has opened. Against a fake server that answers the request only while the
// document is open, an adapter whose real server needs that must have opened it for
// the request (the symbols come back); one whose server reads the file itself must not
// have, because a document opened and left open is served from the server's copy, which
// a later write to the file does not update.
func TestEveryAdapter_DocumentSymbolsOnADocumentNobodyOpened(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sample.txt")
	WriteFixture(t, map[string]string{path: "sample\n"})
	doc := protocol.TextDocumentIdentifier{URI: paths.PathToURI(path)}

	for name, newAdapter := range everyAdapter() {
		t.Run(name, func(t *testing.T) {
			needsOpen, stated := documentSymbolsNeedTheDocumentOpen[name]
			if !stated {
				t.Fatalf("no measurement stated for %s: ask its real server for documentSymbol on a document that is not open", name)
			}
			conn := jsonrpc.NewMockCaller()
			conn.Handle(protocol.MethodDocumentSymbols, func(json.RawMessage) (any, error) {
				if countNotifications(conn, protocol.MethodDidOpen) == countNotifications(conn, protocol.MethodDidClose) {
					return []any{}, nil // not open: the server has nothing to say about it
				}
				return []protocol.DocumentSymbol{{Name: "sample", Kind: protocol.SKFunction}}, nil
			})

			syms, err := newAdapter(conn).DocumentSymbols(context.Background(), protocol.DocumentSymbolParams{TextDocument: doc})
			if err != nil {
				t.Fatalf("DocumentSymbols = %v", err)
			}
			opens := countNotifications(conn, protocol.MethodDidOpen)
			switch {
			case needsOpen && len(syms) != 1:
				t.Errorf("DocumentSymbols on the %s adapter returned %d symbols for a document nobody opened, want 1: "+
					"its server answers nothing for a document that is not open, and the adapter did not open it", name, len(syms))
			case !needsOpen && opens != 0:
				t.Errorf("DocumentSymbols on the %s adapter sent %d didOpen, want 0: its server reads the file itself, "+
					"and a document left open would be served from a copy a later write does not update", name, opens)
			}
		})
	}
	if want := 9; len(documentSymbolsNeedTheDocumentOpen) != want {
		t.Fatalf("table covers %d adapters, want %d: add the new adapter", len(documentSymbolsNeedTheDocumentOpen), want)
	}
}
