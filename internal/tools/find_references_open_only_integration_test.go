//go:build integration

package tools_test

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/tools"
)

// TestIntegration_FindReferences_ByName_OnServersThatAnswerOnlyForOpenDocuments runs
// find_references by symbol_name against the real pyright and typescript-language-server,
// each started cold on a file nothing has opened. Both answer a documentSymbol request
// for a document that is not open with no symbols, and the call asks for the file's
// symbols before it opens the file, so a symbol that exists was reported as "No symbol
// named". The adapter now holds the document for that request.
func TestIntegration_FindReferences_ByName_OnServersThatAnswerOnlyForOpenDocuments(t *testing.T) {
	for _, srv := range []struct {
		name  string
		start func(t *testing.T, ws string) lsp.Client
		file  string
		src   string
		extra map[string]string
	}{
		{
			name:  "typescript-language-server",
			start: startTypeScriptAdapter,
			file:  "a.ts",
			src:   "export function foo(): number { return 1 }\nexport const x = foo()\n",
			extra: map[string]string{"tsconfig.json": "{\"compilerOptions\": {\"strict\": true}, \"include\": [\"*.ts\"]}\n"},
		},
		{
			name: "pyright",
			start: func(t *testing.T, ws string) lsp.Client {
				t.Helper()
				return startPyrightAdapter(t, ws, newTestInvalidator(t))
			},
			file: "m.py",
			src:  "def foo():\n    pass\n\n\nfoo()\n",
		},
	} {
		t.Run(srv.name, func(t *testing.T) {
			ws := t.TempDir()
			written := map[string]string{srv.file: srv.src}
			maps.Copy(written, srv.extra)
			for name, src := range written {
				if err := os.WriteFile(filepath.Join(ws, name), []byte(src), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			refs := tools.NewFindReferences(srv.start(t, ws), nil, time.Minute, 30*time.Second)
			path := filepath.Join(ws, srv.file)

			// A server answers nothing until it has loaded the project, so ask until it
			// has: the first answer that is not "No symbol named" is the one that counts.
			var out string
			for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				out, _ = refs.Execute(ctx, navArgs(t, map[string]any{"uri": path, "symbol_name": "foo"}))
				cancel()
				if strings.Contains(out, "reference") {
					break
				}
				time.Sleep(500 * time.Millisecond)
			}
			if !strings.Contains(out, "reference") {
				t.Fatalf("find_references by name never found foo: last answer %q", out)
			}

			// And it keeps finding it, call after call: each one finds the document closed
			// again, as the one before left it.
			for i := 1; i <= 5; i++ {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				got, err := refs.Execute(ctx, navArgs(t, map[string]any{"uri": path, "symbol_name": "foo"}))
				cancel()
				if err != nil || !strings.Contains(got, "reference") {
					t.Fatalf("call %d after the first: %q err=%v, want foo's references", i, got, err)
				}
			}
		})
	}
}
