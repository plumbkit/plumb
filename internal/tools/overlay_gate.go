package tools

// overlay_gate.go — fail_on_new_errors for Go, answered before the write.
//
// The gate in fail_on_new_errors.go writes first and then waits for the language
// server to confirm the result, which it often cannot do in time. For Go the compiler
// can be asked beforehand (overlay_go.go), so a change that does not compile is never
// on disk, where a peer's build or an editor would have seen it.
//
// The rules are that file's rules. A write is refused only for an error that is new
// AND in a file this call writes. An error elsewhere in the package is reported and
// does not block, because the first half of a two-step refactor breaks its callers on
// purpose. And doubt never refuses: when the compiler gives no usable answer the
// write goes ahead and the post-write gate decides, exactly as without this one.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/callphase"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/textfmt"
)

// compileGateBudget bounds the whole check, the comparison with the files on disk
// included. Past it the post-write gate decides.
const compileGateBudget = 30 * time.Second

// gateErrorsShown caps the errors a result or a refusal lists.
const gateErrorsShown = 20

// compileGateResult is what the gate leaves for the write that goes ahead.
type compileGateResult struct {
	passed bool   // the compiler answered: the post-write gate has nothing left to decide
	note   string // one or more lines for the tool's result; "" when the gate does not apply
}

// compileGate asks the Go compiler about files as this call would leave them. A
// non-nil error is the refusal; the caller must not have written anything yet, and
// must hold the path locks, so that what was compiled is what lands.
func (d WriteDeps) compileGate(ctx context.Context, tool string, files []overlayFile) (compileGateResult, error) {
	groups, ok := d.compileGateScope(ctx, files)
	if !ok {
		return compileGateResult{}, nil
	}
	defer callphase.Begin(ctx, callphase.CompileCheck)()
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, compileGateBudget)
	defer cancel()

	var blocking, elsewhere []string
	packages := 0
	for _, g := range groups {
		v, err := checkGoFiles(ctx, g.root, g.files)
		if err != nil {
			return compileGateResult{note: "compile check: not made (" + err.Error() + ")"}, nil
		}
		packages += len(g.dirs())
		for _, e := range v.blocking {
			blocking = append(blocking, e.at(g.root))
		}
		for _, e := range v.elsewhere {
			elsewhere = append(elsewhere, e.at(g.root))
		}
	}
	took := time.Since(start).Round(100 * time.Millisecond)
	if n := len(blocking); n > 0 {
		return compileGateResult{}, &editLogicErr{fmt.Errorf(
			"%s: refused, nothing was written: the change does not compile, with %d new %s in the %s it writes (fail_on_new_errors, checked with go in %s).\n%s"+
				"Fix the cause and retry, or drop fail_on_new_errors to land the change anyway",
			tool, n, textfmt.Plural(n, "error", "errors"), textfmt.Plural(len(files), "file", "files"), took, listGoErrors(blocking))}
	}
	note := fmt.Sprintf("compile check: pass (go, %d %s, %s)", packages, textfmt.Plural(packages, "package", "packages"), took)
	if n := len(elsewhere); n > 0 {
		note += fmt.Sprintf("\n%d %s outside the files written, not blocking:\n%s",
			n, textfmt.Plural(n, "error", "errors"), strings.TrimRight(listGoErrors(elsewhere), "\n"))
	}
	return compileGateResult{passed: true, note: note}, nil
}

func listGoErrors(errs []string) string {
	var sb strings.Builder
	for i, e := range errs {
		if i == gateErrorsShown {
			fmt.Fprintf(&sb, "  …(+%d more)\n", len(errs)-i)
			break
		}
		fmt.Fprintf(&sb, "  %s\n", e)
	}
	return sb.String()
}

// goModuleFiles is the part of a change that lies in one Go module.
type goModuleFiles struct {
	root  string
	files []overlayFile
}

func (g goModuleFiles) dirs() []string { return goDirs(g.files) }

func goDirs(files []overlayFile) []string {
	var out []string
	for _, f := range files {
		if d := filepath.Dir(f.path); !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	return out
}

// compileGateScope groups files by module. ok is false when the gate does not apply:
// it is switched off, a file is not Go, or one is in no module of the workspace.
func (d WriteDeps) compileGateScope(ctx context.Context, files []overlayFile) ([]goModuleFiles, bool) {
	if !d.compileGateOn(ctx) || d.WorkspaceFn == nil {
		return nil, false
	}
	return goModulesOf(d.WorkspaceFn(ctx), files)
}

// goModuleRoot is the directory of the Go module path belongs to, or "" when there is
// none inside the workspace.
func goModuleRoot(workspace, path string) string {
	if workspace == "" || !PathWithinWorkspace(workspace, path) {
		return ""
	}
	mod := findUpFile(filepath.Dir(path), "go.mod", workspace)
	// The ceiling stops the search only where both are spelled alike, so a module above
	// the workspace is ruled out here.
	if root := filepath.Dir(mod); mod != "" && PathWithinWorkspace(workspace, root) {
		return root
	}
	return ""
}

func goModulesOf(workspace string, files []overlayFile) ([]goModuleFiles, bool) {
	if workspace == "" || len(files) == 0 {
		return nil, false
	}
	var out []goModuleFiles
	for _, f := range files {
		root := goModuleRoot(workspace, f.path)
		if filepath.Ext(f.path) != ".go" || root == "" {
			return nil, false
		}
		i := slices.IndexFunc(out, func(g goModuleFiles) bool { return g.root == root })
		if i < 0 {
			out = append(out, goModuleFiles{root: root})
			i = len(out) - 1
		}
		out[i].files = append(out[i].files, f)
	}
	return out, true
}

// goVerdict sorts a change's new errors by whether this change may be refused for
// them.
type goVerdict struct {
	blocking  []goCompileError // in a file the change writes
	elsewhere []goCompileError // anywhere else the check looked
}

// checkGoFiles compiles the packages files belong to, with files in place, and
// compares with what is on disk. An error means "no answer", with the reason.
func checkGoFiles(ctx context.Context, root string, files []overlayFile) (goVerdict, error) {
	runs, active := mutationRun.interferes(root)
	if active {
		return goVerdict{}, errors.New("a mutation_test run is changing files here")
	}
	o, err := newGoOverlay(files)
	if err != nil {
		return goVerdict{}, err
	}
	defer o.Close()
	withTests := slices.ContainsFunc(files, func(f overlayFile) bool { return strings.HasSuffix(f.path, "_test.go") })
	after, err := compileGo(ctx, root, goDirs(files), withTests, o, compileGateBudget)
	if err != nil {
		return goVerdict{}, err
	}
	v, err := judgeGoFiles(files, after, func() (goCompile, error) {
		return compileGo(ctx, root, existingGoDirs(files), withTests, nil, compileGateBudget)
	})
	if err != nil {
		return goVerdict{}, err
	}
	if now, _ := mutationRun.interferes(root); now != runs {
		return goVerdict{}, errors.New("a mutation_test run changed files here meanwhile")
	}
	return v, nil
}

// judgeGoFiles turns the compiler's answer into a verdict. base compiles the same
// packages as they are on disk; it runs only when there is an error to compare.
func judgeGoFiles(files []overlayFile, after goCompile, base func() (goCompile, error)) (goVerdict, error) {
	written := make(map[string]bool, len(files))
	for _, f := range files {
		written[f.path] = true
		if !after.compiles(f.path) {
			return goVerdict{}, fmt.Errorf("%s is not compiled on this host", filepath.Base(f.path))
		}
	}
	if len(after.errs) == 0 {
		return goVerdict{}, after.allChecked(files)
	}
	var before goCompile
	if len(existingGoDirs(files)) > 0 {
		var err error
		if before, err = base(); err != nil {
			return goVerdict{}, err
		}
	}
	var v goVerdict
	for _, e := range newGoErrors(before.errs, after.errs) {
		if written[e.path] {
			v.blocking = append(v.blocking, e)
		} else {
			v.elsewhere = append(v.elsewhere, e)
		}
	}
	if len(v.blocking) > 0 {
		// An error is only NEW if the compiler could have shown it before: a syntax
		// error on disk hides every type error behind it, and the edit that repairs it
		// must not be refused for what it uncovers.
		return v, before.allChecked(files)
	}
	return v, after.allChecked(files)
}

// compiles reports whether some listed package is built from the file at path.
func (c goCompile) compiles(path string) bool {
	return slices.ContainsFunc(c.pkgs, func(p goListPkg) bool { return p.owns(path) })
}

func (p goListPkg) owns(path string) bool {
	return p.holds(filepath.Base(path)) && paths.Canonical(p.Dir) == paths.Canonical(filepath.Dir(path))
}

// allChecked returns an error when a package that holds one of files was not
// type-checked, so its silence about the file means nothing. A package c does not
// list is not a reason: it does not exist on that side.
func (c goCompile) allChecked(files []overlayFile) error {
	for _, f := range files {
		for _, p := range c.pkgs {
			if p.owns(f.path) && !p.typeChecked() {
				return fmt.Errorf("package %s was not type-checked: %s", p.ImportPath, p.whyNot())
			}
		}
	}
	return nil
}

// typeChecked reports whether the compiler type-checked p: it either compiled, or its
// own report ("# import/path" and the errors) holds no syntax error, which would have
// stopped it before the types.
func (p goListPkg) typeChecked() bool {
	if p.Export != "" {
		return true
	}
	return p.Error != nil && strings.HasPrefix(p.Error.Err, "# ") && !strings.Contains(p.Error.Err, "syntax error")
}

func (p goListPkg) whyNot() string {
	for _, e := range p.errors() {
		for line := range strings.SplitSeq(e.Err, "\n") {
			if line != "" && !strings.HasPrefix(line, "# ") {
				return line
			}
		}
	}
	return "a package it imports does not compile"
}

// existingGoDirs is goDirs without the directories that hold no Go file on disk yet.
func existingGoDirs(files []overlayFile) []string {
	return slices.DeleteFunc(goDirs(files), func(dir string) bool {
		entries, err := os.ReadDir(dir)
		return err != nil || !slices.ContainsFunc(entries, func(e os.DirEntry) bool { return filepath.Ext(e.Name()) == ".go" })
	})
}
