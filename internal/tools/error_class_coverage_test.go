package tools

// error_class_coverage_test.go — PLAN-580: the failure paths that the stats
// table showed reaching agents with a blank error_kind, each pinned to the
// classification it now carries, plus a lexical guard so an argument-validation
// refusal cannot ship bare again.

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/toolerror"
)

func TestBlankKindPaths_NowClassified(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f.go")
	if err := os.WriteFile(path, []byte("one\ntwo\none\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	edit := func(args map[string]any) error {
		args["file_path"] = path
		args["dirty_ok"] = true
		_, err := NewEditFile(WriteDeps{}).Execute(ctx, mustJSON(args))
		return err
	}
	tests := []struct {
		name string
		run  func() error
		kind toolerror.Kind
	}{
		{"edit_file old_string not found", func() error {
			return edit(map[string]any{"edits": []map[string]string{{"old_string": "absent", "new_string": "x"}}})
		}, toolerror.KindInvalidArguments},
		{"edit_file old_string ambiguous", func() error {
			return edit(map[string]any{"edits": []map[string]string{{"old_string": "one", "new_string": "x"}}})
		}, toolerror.KindInvalidArguments},
		{"edit_file end_anchor before start_anchor", func() error {
			return edit(map[string]any{"start_anchor": "two", "end_anchor": "one\ntwo", "new_string": "x"})
		}, toolerror.KindInvalidArguments},
		{"edit_file no edits", func() error {
			return edit(map[string]any{})
		}, toolerror.KindInvalidArguments},
		{"edit_file missing file_path", func() error {
			_, err := NewEditFile(WriteDeps{}).Execute(ctx, mustJSON(map[string]any{
				"edits": []map[string]string{{"old_string": "a", "new_string": "b"}},
			}))
			return err
		}, toolerror.KindInvalidArguments},
		{"read_file on a directory", func() error {
			_, err := NewReadFile(NewReadTracker()).Execute(ctx, mustJSON(map[string]any{"file_path": dir}))
			return err
		}, toolerror.KindInvalidArguments},
		{"search_in_files context_lines out of range", func() error {
			_, err := NewSearchInFiles(nil, nil, nil, 0).Execute(ctx, mustJSON(map[string]any{
				"pattern": "x", "path": dir, "context_lines": 52,
			}))
			return err
		}, toolerror.KindInvalidArguments},
		{"git add without paths", func() error {
			_, err := NewGit(WriteDeps{}, func() GitPolicy { return GitPolicy{AllowWrites: true} }).Execute(ctx, mustJSON(map[string]any{
				"subcommand": "add", "repo": dir,
			}))
			return err
		}, toolerror.KindInvalidArguments},
		{"git rm refused by design", func() error {
			_, err := NewGit(WriteDeps{}, func() GitPolicy { return GitPolicy{AllowWrites: true} }).Execute(ctx, mustJSON(map[string]any{
				"subcommand": "rm", "repo": dir, "args": []string{"f.go"},
			}))
			return err
		}, toolerror.KindGitPolicy},
		{"session_start unknown detail", func() error {
			_, err := resolveDetail(mustJSON(map[string]any{"detail": "standard"}), false)
			return err
		}, toolerror.KindInvalidArguments},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			te := mustClassify(t, tt.run())
			if te.Kind != tt.kind {
				t.Errorf("Kind = %q, want %q (error: %v)", te.Kind, tt.kind, te)
			}
		})
	}
}

// The not-found refusal has two causes and two remedies: a wrong snippet is the
// caller's argument, a file that moved since the caller's read is a stale view.
func TestEditFileNotFound_ClassifiesByCause(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.go")
	if err := os.WriteFile(path, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tracker := NewReadTracker()
	if _, err := NewReadFile(tracker).Execute(context.Background(), mustJSON(map[string]any{"file_path": path})); err != nil {
		t.Fatal(err)
	}
	editHello := func() error {
		_, err := NewEditFile(WriteDeps{Reads: tracker}).Execute(context.Background(), mustJSON(map[string]any{
			"file_path": path,
			"edits":     []map[string]string{{"old_string": "goodbye", "new_string": "x"}},
		}))
		return err
	}
	assertClassified(t, editHello(), toolerror.KindInvalidArguments, toolerror.ClassFixArguments, true)

	if err := os.WriteFile(path, []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
	err := editHello()
	assertClassified(t, err, toolerror.KindUnreadOrStale, toolerror.ClassReRead, true)
	if !isEditLogicError(err) {
		t.Error("the stale-read classification dropped the editLogicErr marker; the retry loop would re-attempt it")
	}
}

// badArgument must not overwrite a claim made further in: wrapping a whole
// parse step is only safe if a specific site's classification survives it.
func TestBadArgument_KeepsAnInnerClassification(t *testing.T) {
	inner := toolerror.Wrap(os.ErrPermission, toolerror.KindGitPolicy, toolerror.ClassNone)
	if got := toolerror.KindOf(badArgument(inner)); got != toolerror.KindGitPolicy {
		t.Errorf("KindOf = %s, want git_policy", got)
	}
	if badArgument(nil) != nil {
		t.Error("badArgument(nil) must stay nil")
	}
}

// argumentRefusal matches the wording plumb uses for a call whose arguments are
// unusable. A refusal worded like this IS an invalid_arguments failure, so it
// must be built inside a classifier rather than left for the stats table to
// record with a blank kind (over 40% of November 2026's failures had one).
var argumentRefusal = regexp.MustCompile(`is required|must be between|must be one of`)

// classifierCalls are the functions that attach a classification to the error
// built inside them.
var classifierCalls = map[string]bool{
	"badArgument": true, "staleRead": true, "dirtyWrite": true, "staleOverride": true,
	"toolerror.Wrap": true, "toolerror.New": true,
}

// TestArgumentRefusalsAreClassified is the guard: every errors.New / fmt.Errorf
// in this package whose message reads as an argument refusal is lexically an
// argument of a classifier call (or of &editLogicErr{...}, which classifies
// itself). It cannot see a refusal worded some other way; it stops the commonest
// shape from regressing.
func TestArgumentRefusalsAreClassified(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	checked := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		var stack []ast.Node
		ast.Inspect(file, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			stack = append(stack, n)
			call, ok := n.(*ast.CallExpr)
			if !ok || !isErrorConstructor(call) || !argumentRefusal.MatchString(firstStringArg(call)) {
				return true
			}
			checked++
			if !enclosedByClassifier(stack[:len(stack)-1]) {
				t.Errorf("%s: argument refusal %q is built bare; wrap it in badArgument(...) so its failure is classified",
					fset.Position(call.Pos()), firstStringArg(call))
			}
			return true
		})
	}
	// Positive control: the scan must actually reach the sites it guards.
	if checked < 30 {
		t.Fatalf("guard inspected only %d argument refusals; the scan is not reaching the package", checked)
	}
}

func isErrorConstructor(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && ((pkg.Name == "errors" && sel.Sel.Name == "New") || (pkg.Name == "fmt" && sel.Sel.Name == "Errorf"))
}

func firstStringArg(call *ast.CallExpr) string {
	if len(call.Args) == 0 {
		return ""
	}
	lit, ok := call.Args[0].(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return ""
	}
	s, err := strconv.Unquote(lit.Value)
	if err != nil {
		return ""
	}
	return s
}

// enclosedByClassifier walks outward from the constructor to the nearest
// statement, looking for a classifier call or an editLogicErr literal.
func enclosedByClassifier(ancestors []ast.Node) bool {
	for i := len(ancestors) - 1; i >= 0; i-- {
		switch n := ancestors[i].(type) {
		case ast.Stmt:
			return false
		case *ast.CompositeLit:
			if id, ok := n.Type.(*ast.Ident); ok && id.Name == "editLogicErr" {
				return true
			}
		case *ast.CallExpr:
			if classifierCalls[classifierCallee(n.Fun)] {
				return true
			}
		}
	}
	return false
}

func classifierCallee(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		if x, ok := f.X.(*ast.Ident); ok {
			return x.Name + "." + f.Sel.Name
		}
	}
	return ""
}
