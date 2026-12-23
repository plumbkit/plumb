package tools

// overlay_go.go — compiling Go files that are not on disk.
//
// `go list -export` type-checks and compiles the packages it lists, and `-overlay`
// makes it read chosen files from somewhere else, so plumb can ask the compiler about
// a change before anything touches the workspace.
//
// Why `go list -export` and not `go build` or `go vet`. One command answers all
// three questions the caller has: which files this host compiles at all, whether they
// compile, and (with -test) whether the package's tests do. It never links, so a main
// package leaves no binary behind, and a test package in a directory that exists only
// in the overlay works. `go build` says nothing about _test.go files, and `go vet`
// stops at the first type error, which makes "was this error already there?"
// unanswerable.
//
// The command is plumb's own argv: it never reads a project's [tasks.go], so an
// untrusted project cannot steer it. Known limit: it uses the host's default build
// tags and platform, and a file those leave out is reported as not compiled, never as
// passing.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/paths"
)

// overlayFile is one file as a change would leave it.
type overlayFile struct {
	path    string // absolute, as the caller spelled it
	content []byte
	absent  bool // the change leaves no such file
}

// goOverlay is a set of overlayFiles staged for the go command: the contents under
// dir, and the JSON map that -overlay reads. Close removes both.
type goOverlay struct {
	dir  string
	json string
	real map[string]string // staged file → the path it stands in for
}

// goOverlayDirName is the directory under paths.StateDir that holds the overlays. It
// is outside every workspace, so no watcher, index, search or `git add -A` sees it.
const goOverlayDirName = "overlay"

func newGoOverlay(files []overlayFile) (*goOverlay, error) {
	parent := filepath.Join(paths.StateDir(), goOverlayDirName)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, fmt.Errorf("overlay: %w", err)
	}
	dir, err := os.MkdirTemp(parent, "")
	if err != nil {
		return nil, fmt.Errorf("overlay: %w", err)
	}
	o := &goOverlay{dir: dir, json: filepath.Join(dir, "overlay.json"), real: make(map[string]string, len(files))}
	replace := make(map[string]string, len(files))
	for i, f := range files {
		if f.absent {
			replace[f.path] = "" // go's spelling for a file that is not there
			continue
		}
		// One directory per file, so that two files with one base name keep it: the
		// compiler prints the staged name.
		sub := filepath.Join(dir, strconv.Itoa(i))
		staged := filepath.Join(sub, filepath.Base(f.path))
		if err := errors.Join(os.Mkdir(sub, 0o700), os.WriteFile(staged, f.content, 0o600)); err != nil {
			o.Close()
			return nil, fmt.Errorf("overlay: %w", err)
		}
		o.real[staged], replace[f.path] = f.path, staged
	}
	b, err := json.Marshal(map[string]any{"Replace": replace})
	if err == nil {
		err = os.WriteFile(o.json, b, 0o600)
	}
	if err != nil {
		o.Close()
		return nil, fmt.Errorf("overlay: %w", err)
	}
	return o, nil
}

func (o *goOverlay) Close() { _ = os.RemoveAll(o.dir) }

// goOverlayMaxAge is far beyond the longest check, so no overlay in use is that old.
const goOverlayMaxAge = 24 * time.Hour

// PruneGoOverlays removes overlays that a daemon killed during a check left behind: they
// are copies of the project's source, and nothing else would ever delete them.
func PruneGoOverlays(now time.Time) {
	parent := filepath.Join(paths.StateDir(), goOverlayDirName)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return // no check was ever made
	}
	for _, e := range entries {
		if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > goOverlayMaxAge {
			_ = os.RemoveAll(filepath.Join(parent, e.Name()))
		}
	}
}

// goCompileError is one error the compiler or the loader placed in a file.
type goCompileError struct {
	path      string // absolute; the real path, never the staged one
	line, col int
	msg       string
}

// goListPkg is the part of `go list -json` a compile check reads.
type goListPkg struct {
	ImportPath     string
	Dir            string
	Imports        []string
	ForTest        string
	Export         string // set only when the package compiled
	GoFiles        []string
	CgoFiles       []string
	TestGoFiles    []string
	XTestGoFiles   []string
	InvalidGoFiles []string
	Error          *goListErr
	DepsErrors     []*goListErr
}

type goListErr struct{ Pos, Err string }

const goListFields = "-json=ImportPath,Dir,ForTest,Export,GoFiles,CgoFiles,TestGoFiles,XTestGoFiles,InvalidGoFiles,Error,DepsErrors"

// goCompile is one answer from the compiler about a set of package directories.
type goCompile struct {
	pkgs []goListPkg
	errs []goCompileError
}

// compileGo compiles the packages in dirs, which lie in the module at root, and their
// tests when withTests is set. o is nil to ask about the files on disk. The error means
// that the go command gave no answer, not that the code does not compile.
func compileGo(ctx context.Context, root string, dirs []string, withTests bool, o *goOverlay, timeout time.Duration) (goCompile, error) {
	res, err := compileGoOnce(ctx, root, dirs, withTests, o, false, timeout)
	if err != nil || !res.gaveUpEarly() {
		return res, err
	}
	// The compiler stops at ten errors a package. The full list needs -e, which is a
	// different build of the package, so it is asked for only when it can matter.
	return compileGoOnce(ctx, root, dirs, withTests, o, true, timeout)
}

func compileGoOnce(ctx context.Context, root string, dirs []string, withTests bool, o *goOverlay, allErrors bool, timeout time.Duration) (goCompile, error) {
	flags := []string{"-export", goListFields}
	if withTests {
		flags = append(flags, "-test")
	}
	if allErrors {
		flags = append(flags, "-gcflags=-e")
	}
	patterns := make([]string, 0, len(dirs))
	for _, d := range dirs {
		rel, err := filepath.Rel(root, d)
		if err != nil {
			return goCompile{}, fmt.Errorf("%s is not under its module %s", d, root)
		}
		patterns = append(patterns, "./"+filepath.ToSlash(rel))
	}
	pkgs, err := goList(ctx, root, flags, patterns, o, timeout)
	if err != nil {
		return goCompile{}, err
	}
	return goCompile{pkgs: pkgs, errs: locateGoErrors(pkgs, root, o)}, nil
}

// goList runs go list -e in root over the files on disk, or over o when it is set.
func goList(ctx context.Context, root string, flags, patterns []string, o *goOverlay, timeout time.Duration) ([]goListPkg, error) {
	// Without -buildvcs=false the go command runs git in the project to stamp a main
	// package, and git runs what the project's .git/config names (core.fsmonitor).
	argv := append([]string{"go", "list", "-e", "-buildvcs=false"}, flags...)
	if o != nil {
		argv = append(argv, "-overlay="+o.json)
	}
	argv = append(append(argv, "--"), patterns...)
	res, err := runArgvUncapped(ctx, root, argv, nil, nil, timeout, true)
	switch {
	case err != nil:
		return nil, err
	case res.TimedOut:
		return nil, fmt.Errorf("go list took longer than %s", timeout)
	case res.Cancelled:
		return nil, errors.New("the call was cancelled")
	case res.ExitCode != 0:
		return nil, fmt.Errorf("go list failed: %s", firstLine(res.Stderr))
	}
	return decodeGoList(res.Stdout)
}

func decodeGoList(out string) ([]goListPkg, error) {
	var pkgs []goListPkg
	dec := json.NewDecoder(strings.NewReader(out))
	for {
		var p goListPkg
		err := dec.Decode(&p)
		if errors.Is(err, io.EOF) {
			return pkgs, nil
		}
		if err != nil {
			return nil, fmt.Errorf("reading go list's answer: %w", err)
		}
		pkgs = append(pkgs, p)
	}
}

const goTooManyErrors = "too many errors"

// gaveUpEarly reports whether the compiler gave up before listing every error.
func (c goCompile) gaveUpEarly() bool {
	return slices.ContainsFunc(c.pkgs, func(p goListPkg) bool {
		return slices.ContainsFunc(p.errors(), func(e *goListErr) bool { return strings.Contains(e.Err, goTooManyErrors) })
	})
}

func (p goListPkg) errors() []*goListErr {
	if p.Error == nil {
		return p.DepsErrors
	}
	return append([]*goListErr{p.Error}, p.DepsErrors...)
}

// holds reports whether p is built from the file name in its directory.
func (p goListPkg) holds(name string) bool {
	for _, l := range [][]string{p.GoFiles, p.CgoFiles, p.TestGoFiles, p.XTestGoFiles, p.InvalidGoFiles} {
		if slices.Contains(l, name) {
			return true
		}
	}
	return false
}

// goErrorLine is one compiler diagnostic: file:line[:col]: message.
var goErrorLine = regexp.MustCompile(`^(.+?\.go):(\d+)(?::(\d+))?: (.*)$`)

// locateGoErrors collects every error that names a place, once each: a package, its
// test variant and everything that imports them all repeat the same one.
func locateGoErrors(pkgs []goListPkg, root string, o *goOverlay) []goCompileError {
	var out []goCompileError
	seen := map[goCompileError]bool{}
	for _, p := range pkgs {
		for _, e := range p.errors() {
			text := e.Err
			if e.Pos != "" {
				text = e.Pos + ": " + text
			}
			for line := range strings.SplitSeq(text, "\n") {
				ce, ok := parseGoError(line, root, o)
				if ok && !seen[ce] {
					seen[ce] = true
					out = append(out, ce)
				}
			}
		}
	}
	return out
}

// parseGoError reads one diagnostic line. The compiler names an overlaid file by the
// staged copy's path, relative to root; the loader (a missing import) names the path it
// stands in for. Both come back as the real path.
func parseGoError(line, root string, o *goOverlay) (goCompileError, bool) {
	m := goErrorLine.FindStringSubmatch(line)
	if m == nil {
		return goCompileError{}, false
	}
	path := m[1]
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	if o != nil {
		path = o.realPath(path)
	}
	ln, _ := strconv.Atoi(m[2])
	col, _ := strconv.Atoi(m[3])
	return goCompileError{path: path, line: ln, col: col, msg: m[4]}, true
}

// realPath maps a staged file back to the path it stands in for. The match is on the
// overlay's own directory name, which is unique: the go command may spell the state
// directory through a symlink that plumb did not follow, or the other way round.
func (o *goOverlay) realPath(p string) string {
	if path, ok := o.real[p]; ok {
		return path
	}
	id := string(filepath.Separator) + filepath.Base(o.dir) + string(filepath.Separator)
	if _, tail, ok := strings.Cut(p, id); ok {
		if path, ok := o.real[filepath.Join(o.dir, tail)]; ok {
			return path
		}
	}
	return p
}

func (e goCompileError) at(root string) string {
	path := e.path
	if rel, err := filepath.Rel(root, path); err == nil && filepath.IsLocal(rel) {
		path = rel
	}
	if e.col == 0 {
		return fmt.Sprintf("%s:%d: %s", path, e.line, e.msg)
	}
	return fmt.Sprintf("%s:%d:%d: %s", path, e.line, e.col, e.msg)
}

// newGoErrors returns the errors in after that before does not have. An edit moves
// lines, so an error is known by its file and message; one that before has twice
// accounts for two.
func newGoErrors(before, after []goCompileError) []goCompileError {
	type key struct{ path, msg string }
	known := map[key]int{}
	for _, e := range before {
		known[key{e.path, e.msg}]++
	}
	var out []goCompileError
	for _, e := range after {
		k := key{e.path, e.msg}
		if known[k] > 0 {
			known[k]--
			continue
		}
		out = append(out, e)
	}
	return out
}
