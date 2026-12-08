package mcp

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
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

// A configured command that could not start (its binary or working directory
// is missing) also wraps fs.ErrNotExist, but the caller passed neither path, so
// the fallback must not blame its arguments.
func TestClassifyOnce_ExecStartFailureIsNotTheCallersPath(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent")
	binErr := exec.Command(missing).Run()
	dirCmd := exec.Command(os.Args[0], "-test.run=^$")
	dirCmd.Dir = missing
	dirErr := dirCmd.Run()
	for name, err := range map[string]error{"missing binary": binErr, "missing working dir": dirErr} {
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s: control failed, the error does not wrap fs.ErrNotExist: %v", name, err)
		}
		if te := classifyOnce(fmt.Errorf("run_task: run %q: %w", missing, err), "run_task"); te != nil {
			t.Errorf("%s classified as %s/%s", name, te.Kind, te.Remediation.Class)
		}
	}
}
