package mcp

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/plumbkit/plumb/internal/toolerror"
)

// A path the caller named that does not exist is the caller's argument to fix,
// whichever tool reported it, as long as the tool wrapped the stat error with %w.
func TestClassifyOnce_MissingPathFallsBackToInvalidArguments(t *testing.T) {
	_, statErr := os.Stat(filepath.Join(t.TempDir(), "absent.go"))
	err := fmt.Errorf("read_file: %w", statErr)

	te := classifyOnce(err, "read_file")
	if te == nil {
		t.Fatal("a missing-path failure was left unclassified")
	}
	if te.Kind != toolerror.KindInvalidArguments || te.Remediation.Class != toolerror.ClassFixArguments {
		t.Errorf("got %s/%s, want invalid_arguments/fix_arguments", te.Kind, te.Remediation.Class)
	}
	if te.Op != "read_file" {
		t.Errorf("Op = %q, want read_file", te.Op)
	}
	if te.Error() != err.Error() {
		t.Errorf("classification changed the text: %q", te.Error())
	}
}

// The fallback only fills silence: a site's own claim stands, and an error that
// is not a missing path stays unclassified rather than being guessed at.
func TestClassifyOnce_FallbackNeverOverridesOrGuesses(t *testing.T) {
	_, statErr := os.Stat(filepath.Join(t.TempDir(), "absent.go"))
	claimed := toolerror.Wrap(fmt.Errorf("x: %w", statErr), toolerror.KindWorkspaceBoundary, toolerror.ClassRepinWorkspace)
	if te := classifyOnce(claimed, "read_file"); te == nil || te.Kind != toolerror.KindWorkspaceBoundary {
		t.Errorf("site claim overridden: %+v", te)
	}
	if te := classifyOnce(errors.New("lsp: connection reset"), "find_references"); te != nil {
		t.Errorf("unrelated failure was classified as %s", te.Kind)
	}
	if te := classifyOnce(nil, "read_file"); te != nil {
		t.Errorf("nil error classified as %s", te.Kind)
	}
}
