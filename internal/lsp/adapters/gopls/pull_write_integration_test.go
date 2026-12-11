//go:build integration

package gopls_test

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
)

// writeThenPull is what plumb does after an agent writes a file: put the bytes on
// disk, tell gopls with didChangeWatchedFiles, and pull the file's diagnostics at
// once. It returns the error-severity messages the pull reported, or the pull's
// own error.
func writeThenPull(ctx context.Context, t *testing.T, ad *gopls.Adapter, path, src string, change protocol.FileChangeType) ([]string, error) {
	t.Helper()
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	uri := protocol.FileURI(path)
	if err := ad.DidChangeWatchedFiles(ctx, protocol.DidChangeWatchedFilesParams{
		Changes: []protocol.FileEvent{{URI: uri, Type: change}},
	}); err != nil {
		t.Fatal("DidChangeWatchedFiles:", err)
	}
	rep, err := ad.Diagnostic(ctx, protocol.DocumentDiagnosticParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri},
	})
	if err != nil {
		return nil, err
	}
	var errs []string
	for _, d := range rep.Items {
		if d.Severity == protocol.SevError {
			errs = append(errs, d.Message)
		}
	}
	return errs, nil
}

// TestIntegration_ForcedPull_ReflectsWriteImmediately is the contract the
// post-write report depends on: a pull sent straight after a write's
// didChangeWatchedFiles answers for the bytes just written. gopls v0.24 held that
// by applying the notification before reading the next message; v0.25 debounces
// it, so without the adapter's flush the pull is answered from the snapshot
// before the write — a created file is refused with "no package metadata" and
// stays refused, and an edited file is served with its previous text, so an
// introduced error goes unreported and a fixed one is reported still.
//
// Each case repeats so a timing race cannot pass by luck.
func TestIntegration_ForcedPull_ReflectsWriteImmediately(t *testing.T) {
	ad := startGopls(t)
	ws := goFixtureWS(t)
	enablePullInit(t, ad, ws)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	const rounds = 6
	const clean = "package main\n\nfunc %s() int { return 0 }\n"
	const broken = "package main\n\nfunc %s() int { return \"oops\" }\n"

	// Created files, clean and broken, each in a fresh name so gopls has never
	// seen the path.
	t.Run("created files", func(t *testing.T) {
		for i := range rounds {
			name := fmt.Sprintf("created_clean_%d", i)
			errs, err := writeThenPull(ctx, t, ad, filepath.Join(ws, name+".go"), fmt.Sprintf(clean, name), protocol.FileCreated)
			if err != nil || len(errs) != 0 {
				t.Fatalf("round %d, new clean file: errors=%v err=%v, want a clean report", i, errs, err)
			}
			name = fmt.Sprintf("created_broken_%d", i)
			errs, err = writeThenPull(ctx, t, ad, filepath.Join(ws, name+".go"), fmt.Sprintf(broken, name), protocol.FileCreated)
			if err != nil || len(errs) != 1 || !strings.Contains(errs[0], "oops") {
				t.Fatalf("round %d, new broken file: errors=%v err=%v, want the one compiler error", i, errs, err)
			}
		}
	})

	// One existing file edited back and forth: each pull must match the write
	// before it, in both directions (error introduced, then fixed).
	t.Run("edited file", func(t *testing.T) {
		target := filepath.Join(ws, "main.go")
		original, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		for i := range rounds {
			errs, err := writeThenPull(ctx, t, ad, target, string(original)+"\nfunc edited() int { return \"oops\" }\n", protocol.FileChanged)
			if err != nil || len(errs) != 1 || !strings.Contains(errs[0], "oops") {
				t.Fatalf("round %d, edit introducing an error: errors=%v err=%v, want it reported (a stale answer reads as clean)", i, errs, err)
			}
			errs, err = writeThenPull(ctx, t, ad, target, string(original), protocol.FileChanged)
			if err != nil || len(errs) != 0 {
				t.Fatalf("round %d, edit fixing the error: errors=%v err=%v, want a clean report (a stale answer still shows the error)", i, errs, err)
			}
		}
	})
}

// TestIntegration_ForcedPull_UnloadableFileFailsFast covers a file gopls will
// never load: one the build excludes has no package metadata, permanently. The
// pull must say so straight away — not wait for metadata that is not coming — and
// the document the flush opened must not be left open, or the next edit of the
// same file would be answered from the overlay.
func TestIntegration_ForcedPull_UnloadableFileFailsFast(t *testing.T) {
	ad := startGopls(t)
	ws := goFixtureWS(t)
	enablePullInit(t, ad, ws)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	excluded := filepath.Join(ws, "only_windows.go")
	for i := range 3 {
		started := time.Now()
		_, err := writeThenPull(ctx, t, ad, excluded,
			fmt.Sprintf("package main\n\nfunc onlyWindows%d() int { return 0 }\n", i), protocol.FileChanged)
		if elapsed := time.Since(started); elapsed > 10*time.Second {
			t.Fatalf("round %d: the pull of a file no package contains took %v; it must not wait", i, elapsed)
		}
		// Observed, not required: both gopls v0.24 and v0.25 refuse with "no
		// package metadata for file"; a gopls that analyses it instead is a
		// change to record, not a defect.
		t.Logf("OBSERVED excluded-file pull %d: err=%v", i, err)
		if err != nil && !strings.Contains(err.Error(), "no package metadata") {
			t.Fatalf("round %d: unexpected pull error: %v", i, err)
		}
	}

	// The refusals above must not have broken later pulls: a normal edit right
	// after still gets a correct answer.
	errs, err := writeThenPull(ctx, t, ad, filepath.Join(ws, "after.go"),
		"package main\n\nfunc after() int { return \"oops\" }\n", protocol.FileCreated)
	if err != nil || len(errs) != 1 {
		t.Fatalf("pull after the excluded file: errors=%v err=%v, want the one compiler error", errs, err)
	}
}
