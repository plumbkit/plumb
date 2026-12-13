package tools_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/adapters/base"
	"github.com/plumbkit/plumb/internal/lsp/jsonrpc"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/tools"
)

// languageOfFile is what a server must be told a file is when a tool opens it for a
// request: the one mapping protocol.LanguageIDForPath, whichever tool does the opening.
// A server keys its parser off it, and "plaintext" for TypeScript is a document it will
// not analyse as TypeScript.
var languageOfFile = map[string]string{
	"a.go":    "go",
	"b.py":    "python",
	"c.ts":    "typescript",
	"d.tsx":   "typescriptreact",
	"e.js":    "javascript",
	"f.txt":   "plaintext",
	"g.weird": "plaintext",
}

// writeLanguageFixture writes name under a fresh directory and returns its path.
func writeLanguageFixture(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestFindReferences_OpensEachFileUnderItsLanguage pins the languageId find_references
// sends for the file it opens, through an adapter that adds none of its own (every
// adapter whose tracker names a language overrides this one, so only a plain one shows
// what the tool itself says).
func TestFindReferences_OpensEachFileUnderItsLanguage(t *testing.T) {
	for name, want := range languageOfFile {
		t.Run(name, func(t *testing.T) {
			path := writeLanguageFixture(t, name)
			conn := jsonrpc.NewMockCaller()
			raw, err := json.Marshal(map[string]any{"uri": path, "line": 0, "character": 0})
			if err != nil {
				t.Fatal(err)
			}

			// The answer does not matter: the request after the open fails on the empty mock.
			_, _ = tools.NewFindReferences(base.New(conn, "stub"), nil, time.Minute, 0).Execute(context.Background(), raw)

			requireLanguageSent(t, conn.Calls(), want)
		})
	}
}

// TestDiagnostics_PushOpenAndWait_OpensEachFileUnderItsLanguage is the same pin for the
// document the diagnostics tool opens to verify a file the server was not tracking.
func TestDiagnostics_PushOpenAndWait_OpensEachFileUnderItsLanguage(t *testing.T) {
	for name, want := range languageOfFile {
		t.Run(name, func(t *testing.T) {
			path := writeLanguageFixture(t, name)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var got []string
			opener := &modeOpener{defaultMode: "push"}
			opener.onDidOpen = func(p protocol.DidOpenTextDocumentParams) {
				got = append(got, p.TextDocument.LanguageID)
				cancel() // nothing will answer: the call gives up as soon as the file is open
			}
			raw, err := json.Marshal(map[string]any{"uri": protocol.FileURI(path)})
			if err != nil {
				t.Fatal(err)
			}

			if _, err := tools.NewDiagnosticsWithOpener(newTestInvalidator(t), opener).Execute(ctx, raw); err != nil {
				t.Fatalf("diagnostics: %v", err)
			}

			if len(got) != 1 || got[0] != want {
				t.Fatalf("%s opened with languageIds %q, want exactly one, %q", name, got, want)
			}
		})
	}
}

// requireLanguageSent fails unless calls holds a didOpen carrying languageID want.
func requireLanguageSent(t *testing.T, calls []jsonrpc.RecordedCall, want string) {
	t.Helper()
	for _, c := range calls {
		if c.Method != protocol.MethodDidOpen {
			continue
		}
		var p protocol.DidOpenTextDocumentParams
		if err := json.Unmarshal(c.Params, &p); err != nil {
			t.Fatal(err)
		}
		if p.TextDocument.LanguageID != want {
			t.Fatalf("didOpen languageId = %q, want %q", p.TextDocument.LanguageID, want)
		}
		return
	}
	t.Fatal("no didOpen was sent")
}
