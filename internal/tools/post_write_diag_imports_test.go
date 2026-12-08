package tools

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
)

const missingImportBefore = "package p\n\nimport \"fmt\"\n\nfunc f() { fmt.Println() }\n"

// missingImportAfter uses context (never imported), fmt (imported), and helper
// (a local name the server may simply not have indexed yet).
const missingImportAfter = "package p\n\nimport \"fmt\"\n\nfunc f() { fmt.Println(); _ = context.Background(); helper() }\n"

func TestGoMissingImport(t *testing.T) {
	dir := t.TempDir()
	sibling := "package p\n\nimport (\n\tlg \"github.com/x/lipgloss/v2\"\n\t\"github.com/x/plumb/internal/paths\"\n)\n"
	if err := os.WriteFile(filepath.Join(dir, "sibling.go"), []byte(sibling), 0o600); err != nil {
		t.Fatal(err)
	}
	edited := filepath.Join(dir, "edited.go")
	content := "package p\n\nimport (\n\t\"fmt\"\n\tjs \"encoding/json\"\n)\n\n" +
		"var _ = context.TODO\nvar _ = paths.X\nvar _ = lg.Y\nvar _ = fmt.Sprint\nvar _ = js.Valid\nvar _ = json.Valid\nvar _ = helper\nvar _ = strings\n"
	pred := goMissingImport(edited, content)
	if pred == nil {
		t.Fatal("a parseable Go file must yield a predicate")
	}
	for name, want := range map[string]bool{
		"context": true,  // std, used as a qualifier, not imported
		"paths":   true,  // a sibling file imports it
		"lg":      true,  // a sibling's alias
		"json":    true,  // the file binds encoding/json as js, so json is unbound
		"fmt":     false, // imported
		"js":      false, // imported under this alias
		"helper":  false, // not a package anywhere: plausible lag
		"strings": false, // std, but never used as a qualifier
		"a.b":     false, // not an identifier
	} {
		if got := pred(name); got != want {
			t.Errorf("missing import %q = %v, want %v", name, got, want)
		}
	}

	if err := os.Symlink(filepath.Join(dir, "sibling.go"), filepath.Join(dir, "link.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "sibling.go"), filepath.Join(t.TempDir(), "only_link.go")); err != nil {
		t.Fatal(err)
	}
	if goMissingImport(edited, content) == nil {
		t.Fatal("predicate lost after adding a symlinked sibling")
	}

	if goMissingImport("edited.ts", content) != nil {
		t.Error("a non-Go file must keep the old behaviour (nil predicate)")
	}
	if goMissingImport(edited, "package p\n\nimport (\n") != nil {
		t.Error("an import block that does not parse must keep the old behaviour (nil predicate)")
	}
}

func TestPackageNameOf(t *testing.T) {
	for path, want := range map[string]string{
		"fmt":                                  "fmt",
		"encoding/json":                        "json",
		"github.com/charmbracelet/lipgloss/v2": "lipgloss",
		"gopkg.in/yaml.v3":                     "yaml",
		"github.com/x/go-isatty":               "go_isatty",
	} {
		if got := packageNameOf(path); got != want {
			t.Errorf("packageNameOf(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestDiffFileDiagnostics_MissingImportIsNeverStale(t *testing.T) {
	post := []protocol.Diagnostic{
		mkDiag(protocol.SevError, "undefined: context", 4),
		mkDiag(protocol.SevError, "undefined: helper", 4),
	}
	pred := func(name string) bool { return name == "context" }
	fresh, stale := diffFileDiagnostics(nil, post, 4, 4, true, pred)
	if !hasMsg(fresh, "undefined: context") || hasMsg(stale, "undefined: context") {
		t.Errorf("a missing import must be fresh, got fresh=%v stale=%v", msgsOf(fresh), msgsOf(stale))
	}
	if !hasMsg(stale, "undefined: helper") {
		t.Errorf("an undefined local name on a touched line stays stale?, got fresh=%v stale=%v", msgsOf(fresh), msgsOf(stale))
	}
}

// TestPostWriteDiagnostics_MissingImportCountsAsNewError drives the push path
// end to end: the delta's new_errors (what fail_on_new_errors rolls back for)
// carries the missing import and not the plausible-lag local name.
func TestPostWriteDiagnostics_MissingImportCountsAsNewError(t *testing.T) {
	edited := "file:///ws/edited.go"
	f := &fakeCrossDiag{all: map[string][]protocol.Diagnostic{edited: {}}, times: map[string]time.Time{}}
	d := WriteDeps{Diag: f}
	baseline := d.capturePreWriteBaseline(context.Background(), edited)
	f.all[edited] = []protocol.Diagnostic{errAt("undefined: context", 4), errAt("undefined: helper", 4)}

	r := d.postWriteDiagnostics(context.Background(), edited, missingImportBefore, missingImportAfter,
		postWriteDiagOpts{awaitFresh: true, structured: true}, baseline)
	assertNewErrorsAre(t, r, "undefined: context")
}

// TestPullPostWrite_MissingImportCountsAsNewError is the pull-mode twin.
func TestPullPostWrite_MissingImportCountsAsNewError(t *testing.T) {
	inv := newPullInv(t)
	client := &pullModeLSP{mode: "pull"}
	client.respond = func(protocol.DocumentDiagnosticParams) (*protocol.DocumentDiagnosticReport, error) {
		return &protocol.DocumentDiagnosticReport{
			Kind:  protocol.DiagnosticReportFull,
			Items: []protocol.Diagnostic{errAt("undefined: context", 4), errAt("undefined: helper", 4)},
		}, nil
	}
	d := WriteDeps{Client: client, Diag: inv, PostWriteDiagWindow: 50 * time.Millisecond}
	baseline := d.capturePreWriteBaseline(context.Background(), pwURI)

	r := d.postWriteDiagnostics(context.Background(), pwURI, missingImportBefore, missingImportAfter,
		postWriteDiagOpts{awaitFresh: true, structured: true}, baseline)
	assertNewErrorsAre(t, r, "undefined: context")
}

func assertNewErrorsAre(t *testing.T, r postWriteDiagResult, want string) {
	t.Helper()
	if len(r.delta.NewErrors) != 1 || r.delta.NewErrors[0].Message != want {
		t.Fatalf("new_errors = %+v, want exactly %q\n%s", r.delta.NewErrors, want, r.text)
	}
}

// TestSiblingImportNames_ReadsOnlyRegularFiles: a symlink (which could point out
// of the workspace) or a FIFO named *.go is never opened — opening a FIFO with no
// writer would block the write tool.
func TestSiblingImportNames_ReadsOnlyRegularFiles(t *testing.T) {
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "o.go"), []byte("package q\n\nimport \"github.com/x/secretpkg\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(outside, "o.go"), filepath.Join(dir, "link.go")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe.go"), 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	done := make(chan map[string]bool, 1)
	go func() { done <- siblingImportNames(filepath.Join(dir, "edited.go")) }()
	select {
	case got := <-done:
		if got["secretpkg"] {
			t.Errorf("a symlinked sibling was read: %v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("siblingImportNames blocked on a FIFO named *.go")
	}
}

// TestPostWriteDiagnostics_SiblingImportWiring drives the push path with a real
// file URI, so the call site's URI-to-path conversion reaches the sibling check:
// `paths` is no std name, only a sibling import makes it a missing one.
func TestPostWriteDiagnostics_SiblingImportWiring(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sibling.go"), []byte("package p\n\nimport \"github.com/x/internal/paths\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	edited := paths.PathToURI(filepath.Join(dir, "edited.go"))
	f := &fakeCrossDiag{all: map[string][]protocol.Diagnostic{edited: {}}, times: map[string]time.Time{}}
	d := WriteDeps{Diag: f}
	baseline := d.capturePreWriteBaseline(context.Background(), edited)
	f.all[edited] = []protocol.Diagnostic{errAt("undefined: paths", 4), errAt("undefined: helper", 4)}

	after := "package p\n\nimport \"fmt\"\n\nfunc f() { fmt.Println(); _ = paths.X; helper() }\n"
	r := d.postWriteDiagnostics(context.Background(), edited, missingImportBefore, after,
		postWriteDiagOpts{awaitFresh: true, structured: true}, baseline)
	assertNewErrorsAre(t, r, "undefined: paths")
}
