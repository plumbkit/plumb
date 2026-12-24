//go:build integration

package smoke_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSmoke_PullDiagnosticsModes exercises the public configuration contract
// over a real MCP connection and gopls process. The default for Go negotiates
// hybrid mode and serves a clean result from an actual textDocument/diagnostic
// request; an explicit [lsp.go] opt-out goes back to push.
func TestSmoke_PullDiagnosticsModes(t *testing.T) {
	requireGopls(t)
	plumbBin := buildPlumb(t)

	t.Run("explicit push is honoured", func(t *testing.T) {
		fixture := makeFixture(t)
		config := []byte("[lsp.go]\ndiagnostics = \"push\"\n")
		if err := os.WriteFile(filepath.Join(fixture, ".plumb", "config.toml"), config, 0o644); err != nil {
			t.Fatal("write fixture config:", err)
		}
		tmpHome := mkTmpHome(t)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()

		client := newMCPClient(t, ctx, plumbBin, tmpHome, fixture)
		client.initialize(t, fixture)
		sessionOut := client.call(t, "session_start",
			map[string]any{"workspace": fixture}, sessionStartTimeout)

		assertContains(t, "push session_start", sessionOut, "LSP is ready")
		if strings.Contains(sessionOut, "(diagnostics:") {
			t.Fatalf("push is not annotated; session_start reported another mode:\n%s", sessionOut)
		}
	})

	t.Run("default is hybrid", func(t *testing.T) {
		fixture := makeFixture(t)
		tmpHome := mkTmpHome(t)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()

		client := newMCPClient(t, ctx, plumbBin, tmpHome, fixture)
		client.initialize(t, fixture)
		sessionOut := client.call(t, "session_start",
			map[string]any{"workspace": fixture}, sessionStartTimeout)
		assertContains(t, "default session_start", sessionOut, "LSP is ready (diagnostics: hybrid)")

		mainGo := filepath.Join(fixture, "main.go")
		diagnosticsOut := client.call(t, "diagnostics",
			map[string]any{"uri": mainGo}, toolTimeout)
		assertContains(t, "pull diagnostics", diagnosticsOut, "pulled from the language server")
		assertContains(t, "pull diagnostics", diagnosticsOut, "file is clean")

		// A real write exercises the pulled post-write path: the finding is this
		// write's for certain, and the label says so.
		brokenGo := filepath.Join(fixture, "broken.go")
		writeOut := client.call(t, "write_file", map[string]any{
			"file_path":         brokenGo,
			"content":           "package main\n\nfunc broken() int { return \"oops\" }\n",
			"await_diagnostics": true,
		}, toolTimeout)
		assertContains(t, "pull post-write diagnostics", writeOut, "new since this edit")
		assertContains(t, "pull post-write diagnostics", writeOut, "authoritative post-write pass")
		if strings.Contains(writeOut, "UNVERIFIED") {
			t.Fatalf("successful gopls post-write pull was reported unverified:\n%s", writeOut)
		}

		assertContains(t, "hybrid daemon_info",
			client.call(t, "daemon_info", map[string]any{}, toolTimeout), "diagnostics: hybrid")
		client.call(t, "delete_file", map[string]any{"file_path": brokenGo}, toolTimeout)
	})
}
