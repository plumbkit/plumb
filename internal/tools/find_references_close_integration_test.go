//go:build integration

package tools_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/adapters/gopls"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/tools"
)

// pullErrorMessages pulls uri's diagnostics from gopls and returns the
// error-severity messages. It fails the test when the pull itself fails: these
// tests are about what a successful pull says, so a refusal is not an answer.
func pullErrorMessages(ctx context.Context, t *testing.T, ad *gopls.Adapter, path string) []string {
	t.Helper()
	rep, err := ad.Diagnostic(ctx, protocol.DocumentDiagnosticParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: protocol.FileURI(path)},
	})
	if err != nil {
		t.Fatalf("pull %s: %v", filepath.Base(path), err)
	}
	var errs []string
	for _, d := range rep.Items {
		if d.Severity == protocol.SevError {
			errs = append(errs, d.Message)
		}
	}
	return errs
}

// TestIntegration_FindReferences_LeavesNoDocumentOpenToGoStale pins the lifetime
// of the document find_references opens. gopls serves an open document from its
// in-memory overlay, which a later write to the file on disk does not update, so
// a document find_references left open answers the next pull with the text it
// read, and an error introduced by the write is reported as clean.
//
// The adapter flushes before a pull, but that flush opens and closes only the
// file being pulled, and only while a change notification is outstanding. So the
// pull that follows an out-of-band write is made of a DIFFERENT file first: it
// spends the flush, and the pull of the subject then has nothing between it and
// the overlay. Control: a file plumb never opened, which must be answered fresh
// whatever find_references does, so a failure for the subject alone is the
// leaked document and nothing else.
func TestIntegration_FindReferences_LeavesNoDocumentOpenToGoStale(t *testing.T) {
	ws := t.TempDir()
	const clean = "package closefix\n\nfunc %s() int { return 0 }\n"
	const broken = "package closefix\n\nfunc %s() int { return \"oops\" }\n"
	files := map[string]string{"subject": "Subject", "control": "Control", "other": "Other"}
	if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module closefix\n\ngo 1.23\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, symbol := range files {
		if err := os.WriteFile(filepath.Join(ws, name+".go"), []byte(fmt.Sprintf(clean, symbol)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	subject, control, other := filepath.Join(ws, "subject.go"), filepath.Join(ws, "control.go"), filepath.Join(ws, "other.go")

	ad := startGoplsAdapter(t, ws, true)
	refs := tools.NewFindReferences(ad, nil, time.Minute, 30*time.Second)

	// find_references on the subject: the call that opens it on gopls.
	out, err := runNavUntil(t, func(ctx context.Context) (string, error) {
		return refs.Execute(ctx, navArgs(t, map[string]any{"uri": subject, "symbol_name": "Subject"}))
	}, time.Now().Add(45*time.Second))
	if err != nil || !strings.Contains(out, "reference") {
		t.Fatalf("find_references on the subject: out=%q err=%v, want its references", out, err)
	}

	// An out-of-band write breaks both files, and plumb tells gopls the way its
	// watcher does for a change it did not make.
	broke := []string{subject, control}
	changes := make([]protocol.FileEvent, 0, len(broke))
	for _, p := range broke {
		symbol := files[strings.TrimSuffix(filepath.Base(p), ".go")]
		if err := os.WriteFile(p, []byte(fmt.Sprintf(broken, symbol)), 0o644); err != nil {
			t.Fatal(err)
		}
		changes = append(changes, protocol.FileEvent{URI: protocol.FileURI(p), Type: protocol.FileChanged})
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := ad.DidChangeWatchedFiles(ctx, protocol.DidChangeWatchedFilesParams{Changes: changes}); err != nil {
		t.Fatal("DidChangeWatchedFiles:", err)
	}

	// The pull the adapter's flush covers. It must come first and must not be
	// either of the broken files.
	if errs := pullErrorMessages(ctx, t, ad, other); len(errs) != 0 {
		t.Fatalf("pull of the untouched file reported %v, want a clean report", errs)
	}

	for _, tc := range []struct{ name, path string }{
		{"control (never opened by plumb)", control},
		{"subject (find_references ran on it)", subject},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errs := pullErrorMessages(ctx, t, ad, tc.path)
			if len(errs) != 1 || !strings.Contains(errs[0], "oops") {
				t.Fatalf("pull after the out-of-band write: errors=%v, want the one compiler error "+
					"(a clean report here is the stale overlay of a document left open)", errs)
			}
		})
	}
}
