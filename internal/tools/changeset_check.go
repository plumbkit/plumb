package tools

// changeset_check.go — whether a change set compiles, together with everything in its
// modules that depends on it.
//
// This is the check behind change_set check and commit. It differs from the gate on a
// single write (overlay_gate.go) in two ways. It also compiles the packages that import
// the changed ones, because a set is a finished change and has no "second half" to come.
// And doubt is reported as such: a set that could not be checked is not a set that passed.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/textfmt"
)

type setVerdictKind string

const (
	setPass    setVerdictKind = "PASS"
	setFail    setVerdictKind = "FAIL"
	setUnknown setVerdictKind = "UNKNOWN"
)

// setVerdict is the answer about a whole set.
type setVerdict struct {
	kind      setVerdictKind
	why       string   // for setUnknown
	errs      []string // new errors, wherever they are
	known     int      // errors the tree already had
	packages  int
	importers int
	unchecked []string // files the compiler was not asked about, each with the reason
	took      time.Duration
}

// overlayFiles reads the set's drafts.
func (cs *changeSet) overlayFiles() ([]overlayFile, error) {
	out := make([]overlayFile, 0, len(cs.Files))
	for _, f := range cs.Files {
		draft, err := cs.draft(f)
		if err != nil {
			return nil, fmt.Errorf("reading the draft of %q: %w", f.Path, err)
		}
		out = append(out, overlayFile{path: f.Path, content: []byte(draft)})
	}
	return out, nil
}

// checkChangeSet compiles the set over the files on disk.
func checkChangeSet(ctx context.Context, cs *changeSet, timeout time.Duration) setVerdict {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	files, err := cs.overlayFiles()
	if err != nil {
		return setVerdict{kind: setUnknown, why: err.Error()}
	}
	v := setVerdict{kind: setPass}
	for _, m := range setModules(cs.Workspace, files, &v) {
		if err := m.check(ctx, timeout, &v); err != nil {
			v.kind, v.why = setUnknown, err.Error()
			break
		}
	}
	switch {
	case v.kind == setUnknown:
	case len(v.errs) > 0:
		v.kind = setFail
	case v.packages == 0 && slices.ContainsFunc(files, func(f overlayFile) bool { return filepath.Ext(f.path) == ".go" }):
		v.kind, v.why = setUnknown, "the set's Go files are in no Go module"
	}
	v.took = time.Since(start).Round(100 * time.Millisecond)
	return v
}

// setModule is the part of a set in one Go module. all goes into the overlay, so that a
// staged go.mod or embedded file is seen; only the Go files are checked.
type setModule struct {
	root string
	all  []overlayFile
	goes []overlayFile
}

func setModules(workspace string, files []overlayFile, v *setVerdict) []*setModule {
	var out []*setModule
	for _, f := range files {
		root := goModuleRoot(workspace, f.path)
		if root == "" {
			v.unchecked = append(v.unchecked, relTo(workspace, f.path)+" (in no Go module)")
			continue
		}
		i := slices.IndexFunc(out, func(m *setModule) bool { return m.root == root })
		if i < 0 {
			i, out = len(out), append(out, &setModule{root: root})
		}
		out[i].all = append(out[i].all, f)
		if filepath.Ext(f.path) == ".go" {
			out[i].goes = append(out[i].goes, f)
		} else {
			v.unchecked = append(v.unchecked, relTo(workspace, f.path)+" (not Go)")
		}
	}
	return out
}

// changesModule reports whether the set edits the module's own files, which can change
// how any of its packages builds.
func (m *setModule) changesModule() bool {
	return slices.ContainsFunc(m.all, func(f overlayFile) bool {
		return f.path == filepath.Join(m.root, "go.mod") || f.path == filepath.Join(m.root, "go.sum")
	})
}

// check compiles the changed packages with their tests and the packages that import them
// without, and adds what is new to v. An error means there is no answer.
func (m *setModule) check(ctx context.Context, timeout time.Duration, v *setVerdict) error {
	if len(m.goes) == 0 && !m.changesModule() {
		return nil
	}
	runs, active := mutationRun.interferes(m.root)
	if active {
		return errors.New("a mutation_test run is changing files here")
	}
	o, err := newGoOverlay(m.all)
	if err != nil {
		return err
	}
	defer o.Close()
	touched := goDirs(m.goes)
	importers, err := goImporterDirs(ctx, m.root, touched, m.changesModule(), o, timeout)
	if err != nil {
		return err
	}
	after, err := compileTouchedAndImporters(ctx, m.root, touched, importers, o, timeout)
	if err != nil {
		return err
	}
	if err := m.compare(ctx, after, importers, timeout, v); err != nil {
		return err
	}
	if now, _ := mutationRun.interferes(m.root); now != runs {
		return errors.New("a mutation_test run changed files here meanwhile")
	}
	v.packages += len(touched)
	v.importers += len(importers)
	return nil
}

func (m *setModule) compare(ctx context.Context, after goCompile, importers []string, timeout time.Duration, v *setVerdict) error {
	compiled := make([]overlayFile, 0, len(m.goes))
	for _, f := range m.goes {
		if after.compiles(f.path) {
			compiled = append(compiled, f)
		} else {
			v.unchecked = append(v.unchecked, relTo(m.root, f.path)+" (not compiled on this host)")
		}
	}
	if len(m.goes) > 0 && len(compiled) == 0 {
		return errors.New("this host compiles none of the set's Go files")
	}
	if len(after.errs) > 0 {
		before, err := compileTouchedAndImporters(ctx, m.root, existingGoDirs(m.goes), importers, nil, timeout)
		if err != nil {
			return err
		}
		fresh := newGoErrors(before.errs, after.errs)
		for _, e := range fresh {
			v.errs = append(v.errs, e.at(m.root))
		}
		v.known += len(after.errs) - len(fresh)
		if len(fresh) > 0 {
			return nil
		}
	}
	return after.allChecked(compiled)
}

// compileTouchedAndImporters is one answer about both groups. Importers are compiled
// without their tests, which would cost a second build of each.
func compileTouchedAndImporters(ctx context.Context, root string, touched, importers []string, o *goOverlay, timeout time.Duration) (goCompile, error) {
	var out goCompile
	for _, part := range []struct {
		dirs  []string
		tests bool
	}{{touched, true}, {importers, false}} {
		if len(part.dirs) == 0 {
			continue
		}
		res, err := compileGo(ctx, root, part.dirs, part.tests, o, timeout)
		if err != nil {
			return goCompile{}, err
		}
		out.pkgs = append(out.pkgs, res.pkgs...)
		for _, e := range res.errs { // an importer repeats the errors of what it imports
			if !slices.Contains(out.errs, e) {
				out.errs = append(out.errs, e)
			}
		}
	}
	return out, nil
}

// goImporterDirs is the directories of the module's packages that import one of touched,
// directly or through others, as the module would be with the overlay. With all set it is
// every package that is not itself touched.
func goImporterDirs(ctx context.Context, root string, touched []string, all bool, o *goOverlay, timeout time.Duration) ([]string, error) {
	pkgs, err := goList(ctx, root, []string{"-json=ImportPath,Dir,Imports"}, []string{"./..."}, o, timeout)
	if err != nil {
		return nil, err
	}
	byPath := make(map[string]goListPkg, len(pkgs))
	importedBy := map[string][]string{}
	var queue []string
	for _, p := range pkgs {
		byPath[p.ImportPath] = p
		for _, imp := range p.Imports {
			importedBy[imp] = append(importedBy[imp], p.ImportPath)
		}
		if slices.ContainsFunc(touched, func(d string) bool { return paths.Canonical(d) == paths.Canonical(p.Dir) }) {
			queue = append(queue, p.ImportPath)
		}
	}
	isTouched := make(map[string]bool, len(queue))
	for _, p := range queue {
		isTouched[p] = true
	}
	reached := map[string]bool{}
	if all {
		for p := range byPath {
			reached[p] = true
		}
	}
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		for _, p := range importedBy[next] {
			if !reached[p] {
				reached[p] = true
				queue = append(queue, p)
			}
		}
	}
	var dirs []string
	for p := range reached {
		if !isTouched[p] {
			dirs = append(dirs, byPath[p].Dir)
		}
	}
	slices.Sort(dirs)
	return dirs, nil
}

func relTo(root, path string) string {
	if rel, err := filepath.Rel(root, path); err == nil && filepath.IsLocal(rel) {
		return rel
	}
	return path
}

// render words the verdict. The second line on is only what the reader has to act on.
func (v setVerdict) render() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "verdict %s", v.kind)
	switch v.kind {
	case setUnknown:
		fmt.Fprintf(&sb, " (%s): not checked", v.why)
	case setFail:
		fmt.Fprintf(&sb, ": %d new %s", len(v.errs), textfmt.Plural(len(v.errs), "error", "errors"))
	case setPass:
		if v.packages+v.importers == 0 {
			return "verdict PASS: the set holds no Go file, so there was nothing to compile\n"
		}
		fmt.Fprintf(&sb, ": %d changed %s compile with their tests, and so do %d importing %s; no test was run",
			v.packages, textfmt.Plural(v.packages, "package", "packages"), v.importers, textfmt.Plural(v.importers, "package", "packages"))
	}
	fmt.Fprintf(&sb, " · go · %s\n%s", v.took, listGoErrors(v.errs))
	if v.known > 0 {
		fmt.Fprintf(&sb, "%d %s already in the tree, not counted\n", v.known, textfmt.Plural(v.known, "error is", "errors are"))
	}
	if len(v.unchecked) > 0 {
		fmt.Fprintf(&sb, "not checked: %s\n", joinCappedNames(v.unchecked, gateErrorsShown))
	}
	return sb.String()
}
