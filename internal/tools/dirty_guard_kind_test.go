package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/toolerror"
)

// A refusal for a check that could not run is a different failure from one for a
// file that is dirty, and a client branching on the kind must be able to tell
// them apart: the second says "there is work here", the first says only "plumb
// could not look", and its remedy is to fix git or to opt out with dirty_ok.

// dirtyGuardSurfaces are the paths that apply the guard and classify what it
// refuses, each as the tool presents it: a function that runs the tool on f and
// returns the refusal.
var dirtyGuardSurfaces = map[string]func(t *testing.T, f string) error{
	"write_file": func(t *testing.T, f string) error {
		t.Helper()
		_, err := callWriteFile(t, map[string]any{"file_path": f, "content": "new\n"})
		return err
	},
	"transaction_apply": func(t *testing.T, f string) error {
		t.Helper()
		return txDirtyCheck(context.Background(), WriteDeps{}, []string{f}, false)
	},
	"the symbol edits": func(t *testing.T, f string) error {
		t.Helper()
		return semanticWritePreflight(context.Background(), &WriteDeps{}, "replace_symbol_body", f, false, false)
	},
	"rename_symbol": func(t *testing.T, f string) error {
		t.Helper()
		tool := &RenameSymbol{deps: WriteDeps{}, hasDeps: true}
		return tool.preflightTargets(context.Background(), []string{f}, renameSymbolArgs{})
	},
	"find_replace": func(t *testing.T, f string) error {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"path": filepath.Dir(f), "pattern": "committed", "replacement": "changed", "dry_run": false})
		if err != nil {
			t.Fatal(err)
		}
		_, err = NewFindReplace().Execute(context.Background(), raw)
		return err
	},
}

func TestDirtyGuard_ACheckThatCouldNotRunHasItsOwnKind(t *testing.T) {
	for name, breakGit := range gitBreakers {
		for surface, run := range dirtyGuardSurfaces {
			t.Run(name+"/"+surface, func(t *testing.T) {
				repo := initGitRepo(t)
				f := committedFile(t, repo)
				breakGit(t, repo)

				te := mustClassify(t, run(t, f))
				if te.Kind != toolerror.KindDirtyCheckFailed {
					t.Errorf("kind = %q, want %q: the refusal says the check could not run, and must not read as a dirty file", te.Kind, toolerror.KindDirtyCheckFailed)
				}
				if te.Remediation.Class != toolerror.ClassPassDirtyOk || !te.Retryable() {
					t.Errorf("remediation = %q (retryable %v), want %q, which the caller can act on", te.Remediation.Class, te.Retryable(), toolerror.ClassPassDirtyOk)
				}
				for _, want := range []string{"could not run", "dirty_ok"} {
					if !strings.Contains(te.Remediation.Reason, want) {
						t.Errorf("the remediation's reason lacks %q: %q", want, te.Remediation.Reason)
					}
				}
			})
		}
	}
}

// TestDirtyGuard_ADirtyFileKeepsTheDirtyKind is the control: the same surfaces,
// with git healthy and the file really modified, are still dirty_file. Without it
// a kind that had simply been changed for every refusal would pass the test above.
func TestDirtyGuard_ADirtyFileKeepsTheDirtyKind(t *testing.T) {
	for surface, run := range dirtyGuardSurfaces {
		t.Run(surface, func(t *testing.T) {
			repo := initGitRepo(t)
			f := committedFile(t, repo)
			if err := os.WriteFile(f, []byte("committed\nand then edited\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			te := mustClassify(t, run(t, f))
			if te.Kind != toolerror.KindDirtyFile {
				t.Errorf("kind = %q, want %q for a file with uncommitted changes", te.Kind, toolerror.KindDirtyFile)
			}
			if te.Remediation.Class != toolerror.ClassPassDirtyOk {
				t.Errorf("remediation = %q, want %q", te.Remediation.Class, toolerror.ClassPassDirtyOk)
			}
		})
	}
}
