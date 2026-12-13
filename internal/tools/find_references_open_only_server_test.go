package tools_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/adapters/pyright"
	ts "github.com/plumbkit/plumb/internal/lsp/adapters/typescript"
	"github.com/plumbkit/plumb/internal/lsp/jsonrpc"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/tools"
)

// openOnlyServer is a fake language server that answers a per-document request only
// for a document it holds open, as pyright and typescript-language-server do: for one
// that is not open, documentSymbol, references and the rest answer with nothing, which
// find_references by name reads as "No symbol named". Whether the document is open is
// worked out from the didOpen and didClose notifications the adapter has sent, in order.
func openOnlyServer(uri string) *jsonrpc.MockCaller {
	conn := jsonrpc.NewMockCaller()
	open := func() bool {
		held := false
		for _, c := range conn.Calls() {
			if c.Method != protocol.MethodDidOpen && c.Method != protocol.MethodDidClose {
				continue
			}
			var p struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
			}
			if json.Unmarshal(c.Params, &p) == nil && p.TextDocument.URI == uri {
				held = c.Method == protocol.MethodDidOpen
			}
		}
		return held
	}
	target := protocol.Range{Start: protocol.Position{Line: 2, Character: 5}, End: protocol.Position{Line: 2, Character: 11}}
	conn.Handle(protocol.MethodDocumentSymbols, func(json.RawMessage) (any, error) {
		if !open() {
			return []any{}, nil
		}
		return []protocol.DocumentSymbol{{Name: "Target", Kind: protocol.SKFunction, Range: target, SelectionRange: target}}, nil
	})
	conn.Handle(protocol.MethodReferences, func(json.RawMessage) (any, error) {
		if !open() {
			return []any{}, nil
		}
		return []protocol.Location{{URI: uri, Range: target}}, nil
	})
	return conn
}

// TestFindReferences_ByName_OnAServerThatAnswersOnlyForOpenDocuments is the report
// against typescript-language-server: find_references by symbol_name asked for the
// file's symbols before the file was open, got none, and answered "No symbol named" for
// a symbol that exists. The adapter must hold the document for the request, and the
// call must still leave nothing open that its own open and close did not account for.
func TestFindReferences_ByName_OnAServerThatAnswersOnlyForOpenDocuments(t *testing.T) {
	for _, srv := range []struct {
		name string
		file string
		new  func(jsonrpc.Caller) lsp.Client
	}{
		{"typescript-language-server", "target.ts", func(c jsonrpc.Caller) lsp.Client { return ts.New(c) }},
		{"pyright", "target.py", func(c jsonrpc.Caller) lsp.Client { return pyright.New(c) }},
	} {
		t.Run(srv.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), srv.file)
			if err := os.WriteFile(path, []byte("\n\nfunction Target() {}\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			uri := protocol.FileURI(path)
			conn := openOnlyServer(uri)
			raw, err := json.Marshal(map[string]any{"uri": uri, "symbol_name": "Target"})
			if err != nil {
				t.Fatal(err)
			}

			out, err := tools.NewFindReferences(srv.new(conn), nil, time.Minute, 0).Execute(context.Background(), raw)
			if err != nil {
				t.Fatalf("find_references = %v", err)
			}
			if strings.Contains(out, "No symbol named") || !strings.Contains(out, srv.file) {
				t.Fatalf("find_references by name = %q, want the reference to Target found", out)
			}
			opens, closes := 0, 0
			for _, c := range conn.Calls() {
				switch c.Method {
				case protocol.MethodDidOpen:
					opens++
				case protocol.MethodDidClose:
					closes++
				}
			}
			if opens == 0 || opens != closes {
				t.Errorf("the server saw %d didOpen and %d didClose, want the call to leave the document closed again", opens, closes)
			}
		})
	}
}
