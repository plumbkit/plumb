//go:build integration

package tools_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/cache"
	"github.com/plumbkit/plumb/internal/lsp/adapters/gopls"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/tools"
)

// hybridGopls is a real gopls as the daemon's routing proxy presents it under the
// Go default: pulled, and still pushing.
type hybridGopls struct{ *gopls.Adapter }

func (hybridGopls) DiagnosticsMode(uri string) string {
	if uri != "" && !strings.HasSuffix(uri, ".go") {
		return "push"
	}
	return "hybrid"
}

func (g hybridGopls) PushesWhilePulling(uri string) bool { return g.DiagnosticsMode(uri) == "hybrid" }

func (hybridGopls) DiagnosticCapabilities(string) (interFile, workspace bool) { return true, false }

func (hybridGopls) WorkspaceDiagnostic(context.Context, string, protocol.WorkspaceDiagnosticParams) (*protocol.WorkspaceDiagnosticReport, error) {
	return nil, errors.New("gopls answers no workspace pull")
}

// goplsWorkspace is a module on disk with a real gopls and the write tools over it, set
// up as the daemon does by default.
type goplsWorkspace struct {
	t    *testing.T
	root string
	inv  *cache.Invalidator
	deps tools.WriteDeps
}

func newGoplsWorkspace(t *testing.T, files map[string]string) *goplsWorkspace {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := &goplsWorkspace{t: t, root: root}
	w.put("go.mod", "module example.com/hybrid\n\ngo 1.23\n")
	for name, src := range files {
		w.put(name, src)
	}
	adapter := startGoplsAdapter(t, root, true)
	c := cache.New(time.Hour, 0)
	t.Cleanup(c.Close)
	w.inv = cache.NewInvalidator(c)
	adapter.Subscribe(w.inv.Handle)
	w.deps = tools.WriteDeps{
		Client: hybridGopls{adapter}, Diag: w.inv,
		Undo:          tools.NewUndoStore(),
		CrossFileDiag: true, CrossFileSettle: 200 * time.Millisecond,
		WorkspaceFn: func(context.Context) string { return root },
	}
	return w
}

func (w *goplsWorkspace) path(name string) string {
	return filepath.Join(w.root, filepath.FromSlash(name))
}

func (w *goplsWorkspace) uri(name string) string { return protocol.FileURI(w.path(name)) }

func (w *goplsWorkspace) put(name, src string) {
	w.t.Helper()
	if err := os.MkdirAll(filepath.Dir(w.path(name)), 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(w.path(name), []byte(src), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

// save writes name through write_file, with extra arguments merged in.
func (w *goplsWorkspace) save(name, src string, extra map[string]any) (string, error) {
	w.t.Helper()
	args := map[string]any{"file_path": w.path(name), "content": src, "overwrite": true, "force": true}
	maps.Copy(args, extra)
	raw, err := json.Marshal(args)
	if err != nil {
		w.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return tools.NewWriteFile(w.deps).Execute(ctx, raw)
}

func (w *goplsWorkspace) mustSave(name, src string) string {
	w.t.Helper()
	out, err := w.save(name, src, map[string]any{"await_diagnostics": true})
	if err != nil {
		w.t.Fatal(err)
	}
	return out
}

// echo tells gopls again of a change to name, as the file watcher does after a write.
func (w *goplsWorkspace) echo(name string) {
	w.t.Helper()
	err := w.deps.Client.DidChangeWatchedFiles(context.Background(), protocol.DidChangeWatchedFilesParams{
		Changes: []protocol.FileEvent{{URI: w.uri(name), Type: protocol.FileChanged}},
	})
	if err != nil {
		w.t.Fatal(err)
	}
}

const (
	authoritativePass = "[diagnostics: authoritative post-write pass]"
	cleanPass         = "✓ fresh diagnostics pass"
	libSource         = "package lib\n\nfunc Name() string { return \"n\" }\n"
)

// What an agent sees after a write to a Go file: this write's errors and no other's,
// however soon after the last one it came, and the errors it caused elsewhere.
func TestIntegration_PostWrite_HybridGopls(t *testing.T) {
	w := newGoplsWorkspace(t, map[string]string{
		"lib/lib.go": libSource,
		"app/app.go": "package app\n\nimport \"example.com/hybrid/lib\"\n\nfunc Use() string { return lib.Name() }\n",
	})
	// Each write lands while gopls may still be publishing for the one before.
	for i := range 8 {
		out := w.mustSave("lib/lib.go", libSource+fmt.Sprintf("\nfunc extra() int { return \"broken %d\" }\n", i))
		if !strings.Contains(out, authoritativePass) || !strings.Contains(out, fmt.Sprintf("broken %d", i)) {
			t.Fatalf("round %d, a write that breaks the file:\n%s", i, out)
		}
		time.Sleep(time.Duration(i*20) * time.Millisecond)
		out = w.mustSave("lib/lib.go", libSource+fmt.Sprintf("\n// fixed %d\n", i))
		if !strings.Contains(out, authoritativePass) || !strings.Contains(out, cleanPass) {
			t.Fatalf("round %d, a write that fixes it is described by the one before:\n%s", i, out)
		}
	}
	for i := range 4 {
		out := w.mustSave("lib/lib.go", strings.ReplaceAll(libSource, "Name", fmt.Sprintf("Renamed%d", i)))
		if !strings.Contains(out, "new errors in 1 other file") || !strings.Contains(out, "app/app.go") {
			t.Errorf("round %d: the break in app/app.go is missing:\n%s", i, out)
		}
		out = w.mustSave("lib/lib.go", libSource+fmt.Sprintf("\n// mended %d\n", i))
		if strings.Contains(out, "other file") || !strings.Contains(out, cleanPass) {
			t.Errorf("round %d: a write that mends app/app.go reported errors there:\n%s", i, out)
		}
	}
	// A package gopls has never seen.
	if out := w.mustSave("fresh/fresh.go", "package fresh\n\nfunc F() int { return \"x\" }\n"); !strings.Contains(out, authoritativePass) || !strings.Contains(out, "cannot use") {
		t.Errorf("a new file's error is missing:\n%s", out)
	}
	// gopls has no package for a file this platform excludes, and refuses to pull it.
	out := w.mustSave("lib/other.go", "//go:build ignore_me\n\npackage lib\n\nvar X = 1\n")
	if !strings.Contains(out, "not analysed") || strings.Contains(out, "failed") || strings.Contains(out, cleanPass) {
		t.Errorf("a file outside the build:\n%s", out)
	}
}

// An error the file had before the write stays the file's, whatever is still on its way
// from gopls when the write comes. Read as new, it would roll a good write back.
func TestIntegration_PostWrite_AnOldErrorIsNeverThisWrites(t *testing.T) {
	broken := libSource + "\nfunc broken() int { return \"x\" }\n"
	w := newGoplsWorkspace(t, map[string]string{"lib/lib.go": broken})
	w.mustSave("lib/lib.go", broken+"\n// first\n")
	for i, ms := range []int{0, 5, 15, 30, 60, 120, 300} {
		pause := time.Duration(ms) * time.Millisecond
		w.mustSave("lib/lib.go", broken+fmt.Sprintf("\nfunc a%d() {}\n", i))
		w.echo("lib/lib.go")
		time.Sleep(pause)
		src := broken + fmt.Sprintf("\nfunc b%d() {}\n", i)
		out, err := w.save("lib/lib.go", src, map[string]any{"fail_on_new_errors": true})
		if err != nil {
			t.Fatalf("%v after the watcher's echo, a good write was refused: %v\n%s", pause, err, out)
		}
		if got, _ := os.ReadFile(w.path("lib/lib.go")); string(got) != src {
			t.Fatalf("%v after the watcher's echo, a good write was rolled back:\n%s", pause, out)
		}
	}
	if out, err := w.save("lib/lib.go", broken+"\nfunc c() int { return \"new\" }\n", map[string]any{"fail_on_new_errors": true}); err == nil && !strings.Contains(out, "new") {
		t.Errorf("control: a write with a new error passed:\n%s", out)
	}
}

// gopls pulls and pushes different sets for one file. A warning of the file's own is not
// this write's; a helper only tests use is not unused; and an error that needs the tests
// to be seen is reported.
func TestIntegration_PostWrite_WhereGoplsPullAndPushDiffer(t *testing.T) {
	src := "package a\n\nimport \"fmt\"\n\nfunc F() { fmt.Printf(\"%d\\n\", \"x\") }\n\nfunc helper() int { return 1 }\n"
	w := newGoplsWorkspace(t, map[string]string{
		"a/a.go":      src,
		"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) { helper() }\n\nfunc onlyInTests() {}\n",
	})
	for i := range 3 {
		if out := w.mustSave("a/a.go", src+fmt.Sprintf("\n// %d\n", i)); !strings.Contains(out, cleanPass) {
			t.Errorf("write %d reported the file's old findings as its own:\n%s", i, out)
		}
		w.echo("a/a.go")
	}
	tool := tools.NewDiagnosticsWithOpener(w.inv, w.deps.Client.(hybridGopls))
	raw, err := json.Marshal(map[string]any{"uris": []string{w.uri("a/a.go")}})
	if err != nil {
		t.Fatal(err)
	}
	out, err := tool.Execute(context.Background(), raw)
	if err != nil || strings.Contains(out, "is unused") || !strings.Contains(out, "Printf") {
		t.Errorf("err = %v; want the vet warning and no unused helper:\n%s", err, out)
	}
	if out := w.mustSave("a/a.go", src+"\nfunc onlyInTests() {}\n"); !strings.Contains(out, "redeclared") {
		t.Errorf("a clash with a test file is missing:\n%s", out)
	}
}

// Whatever happened to the document before, the clean verdict on a write is taken as one:
// after a call that opened the file and closed it again, and while one still has it open.
func TestIntegration_PostWrite_AfterAndDuringAnOpenDocument(t *testing.T) {
	broken := libSource + "\nfunc broken() int { return \"x\" }\n"
	w := newGoplsWorkspace(t, map[string]string{
		"lib/lib.go": broken,
		"app/app.go": "package app\n\nimport \"example.com/hybrid/lib\"\n\nfunc Use() string { return lib.Name() }\n",
	})
	ctx := context.Background()
	open := func(text string) {
		t.Helper()
		if err := w.deps.Client.DidOpen(ctx, protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{
			URI: w.uri("lib/lib.go"), LanguageID: "go", Version: 1, Text: text,
		}}); err != nil {
			t.Fatal(err)
		}
	}
	shut := func() {
		t.Helper()
		if err := w.deps.Client.DidClose(ctx, protocol.DidCloseTextDocumentParams{TextDocument: protocol.TextDocumentIdentifier{URI: w.uri("lib/lib.go")}}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 3 {
		w.mustSave("lib/lib.go", broken+fmt.Sprintf("\n// %d\n", i))
		open(broken + fmt.Sprintf("\n// %d\n", i))
		shut()
		time.Sleep(150 * time.Millisecond) // gopls answers the close with the errors
		start := time.Now()
		if out := w.mustSave("lib/lib.go", libSource+fmt.Sprintf("\n// mended %d\n", i)); !strings.Contains(out, cleanPass) || time.Since(start) > 3*time.Second {
			t.Errorf("round %d: want a prompt clean pass, got after %v:\n%s", i, time.Since(start), out)
		}
	}
	open(libSource)
	out := w.mustSave("lib/lib.go", strings.ReplaceAll(broken, "Name", "Renamed"))
	if !strings.Contains(out, "cannot use") || !strings.Contains(out, "app/app.go") {
		t.Errorf("a write to a document held open was judged by its old text:\n%s", out)
	}
	if out = w.mustSave("lib/lib.go", libSource+"\n// clean\n"); !strings.Contains(out, cleanPass) {
		t.Errorf("a write that mends it was judged by its old text:\n%s", out)
	}
	shut()
	if out = w.mustSave("lib/lib.go", broken); !strings.Contains(out, "cannot use") {
		t.Errorf("a write after the document was closed:\n%s", out)
	}
}

// Other changes, a peer's or the watcher's echo of this very write, take nothing from
// this write's answer whenever they come.
func TestIntegration_PostWrite_ChangesDuringTheWait(t *testing.T) {
	src := "package a\n\nfunc F() int { return 1 }\n"
	w := newGoplsWorkspace(t, map[string]string{
		"a/a.go":      src,
		"a/a_test.go": "package a\n\nfunc onlyInTests() {}\n",
		"b/b.go":      "package b\n",
	})
	w.mustSave("a/a.go", src+"\n// first\n")
	for i := range 40 {
		name := []string{"a/a.go", "b/b.go"}[i%2]
		if name == "b/b.go" {
			w.put(name, fmt.Sprintf("package b\n\n// %d\n", i))
		}
		timer := time.AfterFunc(time.Duration(5+i*2)*time.Millisecond, func() { w.echo(name) })
		start := time.Now()
		out := w.mustSave("a/a.go", src+fmt.Sprintf("\nfunc onlyInTests() {}\n\n// %d\n", i))
		timer.Stop()
		if _, after, _ := strings.Cut(out, `"new_errors":[`); !strings.HasPrefix(after, "{") || time.Since(start) > 3*time.Second {
			t.Fatalf("round %d, %s changed after %d ms: the clash with the test file is missing, after %v:\n%s", i, name, 5+i*2, time.Since(start), out)
		}
		if out = w.mustSave("a/a.go", src+fmt.Sprintf("\n// mended %d\n", i)); !strings.Contains(out, cleanPass) {
			t.Fatalf("round %d: want a clean pass:\n%s", i, out)
		}
	}
}

// A pull that runs out of time while gopls is busy leaves no document open and no change
// unread: later answers are about the files as they are.
func TestIntegration_PostWrite_AfterPullsThatRanOutOfTime(t *testing.T) {
	w := newGoplsWorkspace(t, map[string]string{
		"lib/lib.go": libSource,
		"app/app.go": "package app\n\nimport \"example.com/hybrid/lib\"\n\nfunc Use() string { return lib.Name() }\n",
	})
	w.mustSave("lib/lib.go", libSource+"\n// first\n")
	client := w.deps.Client.(hybridGopls)
	pull := func(ctx context.Context, name string) (*protocol.DocumentDiagnosticReport, error) {
		return client.Diagnostic(ctx, protocol.DocumentDiagnosticParams{TextDocument: protocol.TextDocumentIdentifier{URI: w.uri(name)}})
	}
	for i := range 10 {
		w.put("lib/lib.go", strings.ReplaceAll(libSource, "Name", fmt.Sprintf("Renamed%d", i)))
		w.echo("lib/lib.go")
		for _, limit := range []time.Duration{0, 50 * time.Microsecond, 300 * time.Microsecond, time.Millisecond} {
			ctx, cancel := context.WithTimeout(context.Background(), limit)
			_, _ = pull(ctx, "lib/lib.go")
			cancel()
		}
		rep, err := pull(context.Background(), "app/app.go")
		if err != nil || len(rep.Items) == 0 {
			t.Fatalf("round %d: err = %v; the rename in lib.go was lost: app.go reads clean", i, err)
		}
		// lib.go is broken behind the tools' back. Left open, it would still read clean.
		w.put("lib/lib.go", libSource+fmt.Sprintf("\nfunc broken%d() int { return \"x\" }\n", i))
		w.echo("lib/lib.go")
		if _, err := pull(context.Background(), "app/app.go"); err != nil {
			t.Fatal(err)
		}
		if rep, err = pull(context.Background(), "lib/lib.go"); err != nil || len(rep.Items) == 0 {
			t.Fatalf("round %d: err = %v; lib.go reads clean though it is broken", i, err)
		}
	}
}

// diagnose asks the diagnostics tool about one file.
func (w *goplsWorkspace) diagnose(name string) string {
	w.t.Helper()
	args, err := json.Marshal(map[string]any{"uris": []string{w.uri(name)}})
	if err != nil {
		w.t.Fatal(err)
	}
	out, err := tools.NewDiagnosticsWithOpener(w.inv, w.deps.Client.(hybridGopls)).Execute(context.Background(), args)
	if err != nil {
		w.t.Fatal(err)
	}
	return out
}

// An error gopls only publishes stays known while other files change, and a later write
// is not refused as if it had caused it.
func TestIntegration_Diagnostics_AnErrorOnlyPublishedOutlivesOtherChanges(t *testing.T) {
	src := "package a\n\nfunc F() int { return 1 }\n\nfunc onlyInTests() {}\n"
	w := newGoplsWorkspace(t, map[string]string{
		"a/a.go":      src,
		"a/a_test.go": "package a\n\nfunc onlyInTests() {}\n",
		"b/b.go":      "package b\n",
	})
	for i := range 8 {
		if out := w.diagnose("a/a.go"); !strings.Contains(out, "redeclared") {
			t.Fatalf("round %d: the clash with the test file is missing:\n%s", i, out)
		}
		w.mustSave("b/b.go", fmt.Sprintf("package b\n\n// %d\n", i))
		if i%2 == 0 {
			time.Sleep(200 * time.Millisecond) // long enough for gopls to have nothing left to say
		}
	}
	w.diagnose("a/a.go")
	if out, err := w.save("a/a.go", src+"\n// harmless\n", map[string]any{"fail_on_new_errors": true}); err != nil {
		t.Errorf("a harmless write was refused: %v\n%s", err, out)
	}
}

// A document held open is judged by what is on disk, whichever pull told gopls of it.
func TestIntegration_Diagnostics_AHeldDocumentAfterAnotherFilesPull(t *testing.T) {
	w := newGoplsWorkspace(t, map[string]string{
		"lib/lib.go": libSource,
		"app/app.go": "package app\n\nimport \"example.com/hybrid/lib\"\n\nfunc Use() string { return lib.Name() }\n",
		"b/b.go":     "package b\n",
	})
	w.mustSave("b/b.go", "package b\n\n// first\n")
	if err := w.deps.Client.DidOpen(context.Background(), protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{
		URI: w.uri("lib/lib.go"), LanguageID: "go", Version: 1, Text: libSource,
	}}); err != nil {
		t.Fatal(err)
	}
	w.put("lib/lib.go", strings.ReplaceAll(libSource, "Name", "Renamed")+"\nfunc broken() int { return \"x\" }\n")
	w.echo("lib/lib.go")
	w.diagnose("b/b.go")
	if out := w.diagnose("app/app.go"); !strings.Contains(out, "lib.Name") {
		t.Errorf("a file that depends on the held one was judged by its old text:\n%s", out)
	}
	if out := w.diagnose("lib/lib.go"); !strings.Contains(out, "cannot use") {
		t.Errorf("the held document was judged by its old text:\n%s", out)
	}
}
