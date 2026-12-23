package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const modulePath = "github.com/plumbkit/plumb"

// extractorHasher computes an extractor's version: a hash of every declaration of this
// module that the extractor can reach, and of the version of every other module those
// declarations use.
//
// Reaching is over-approximate on purpose. Imports are not resolved, so the type of an
// expression that comes from another package is unknown and a method call on it cannot be
// followed; instead, reaching a type reaches all its methods, which covers any call on a
// value of it. Erring that way costs a re-read. Erring the other way would keep stale
// symbols.
type extractorHasher struct {
	t         *testing.T
	root      string
	overlay   map[string]string // absolute path → content to use instead of the file's
	modules   map[string]string // module path → version, from go.mod
	toolchain string            // the Go toolchain go.mod names
	pkgs      map[string]*hashedPackage
}

// hashedPackage is one package of this module, type-checked without its imports.
type hashedPackage struct {
	src     map[*token.File][]byte
	fset    *token.FileSet
	info    *types.Info
	pkg     *types.Package
	decls   map[types.Object]ast.Node
	methods map[types.Object][]types.Object // type → its methods
	onLoad  []types.Object                  // init functions, and blank variables run for their value
}

func newExtractorHasher(t *testing.T, overlay map[string]string) *extractorHasher {
	t.Helper()
	h := &extractorHasher{t: t, root: moduleRoot(t), overlay: overlay, modules: map[string]string{}, pkgs: map[string]*hashedPackage{}}
	require := regexp.MustCompile(`(?m)^\s*(?:require\s+)?(\S+\.\S+/\S+)\s+(v\S+)`)
	goMod := string(h.read(filepath.Join(h.root, "go.mod")))
	for _, m := range require.FindAllStringSubmatch(goMod, -1) {
		h.modules[m[1]] = m[2]
	}
	if m := regexp.MustCompile(`(?m)^toolchain (\S+)`).FindStringSubmatch(goMod); m != nil {
		h.toolchain = m[1]
	} else {
		t.Fatal("go.mod names no toolchain")
	}
	return h
}

func (h *extractorHasher) read(file string) []byte {
	h.t.Helper()
	if src, ok := h.overlay[file]; ok {
		return []byte(src)
	}
	src, err := os.ReadFile(file) //nolint:gosec // G304: a source file of this module
	if err != nil {
		h.t.Fatal(err)
	}
	return src
}

// versions hashes every extractor plumb registers, starting from its entry in
// extractorCtors: the constructor it calls, and what it passes, are part of what the
// extractor does.
func (h *extractorHasher) versions() map[string]string {
	h.t.Helper()
	p := h.check(modulePath+"/internal/cli", []string{filepath.Join(h.root, "internal/cli/topology_pool.go")})
	spec, ok := p.decls[p.pkg.Scope().Lookup("extractorCtors")].(*ast.ValueSpec)
	if !ok || len(spec.Values) != 1 {
		h.t.Fatal("extractorCtors is not a single map literal any more")
	}
	out := make(map[string]string, len(extractorCtors))
	for _, elt := range spec.Values[0].(*ast.CompositeLit).Elts {
		entry := elt.(*ast.KeyValueExpr)
		lang, err := strconv.Unquote(entry.Key.(*ast.BasicLit).Value)
		if err != nil {
			h.t.Fatal(err)
		}
		out[lang] = h.version(p, entry.Value)
	}
	if len(out) != len(extractorCtors) {
		h.t.Fatalf("read %d entries of extractorCtors, want %d", len(out), len(extractorCtors))
	}
	return out
}

// noImports satisfies every import with an empty package, so that a package can be
// checked on its own. What it leaves unresolved is reported as an error and ignored.
type noImports struct{}

func (noImports) Import(p string) (*types.Package, error) {
	pkg := types.NewPackage(p, path.Base(p))
	pkg.MarkComplete()
	return pkg, nil
}

func (h *extractorHasher) load(importPath string) *hashedPackage {
	h.t.Helper()
	if p, ok := h.pkgs[importPath]; ok {
		return p
	}
	dir := filepath.Join(h.root, filepath.FromSlash(strings.TrimPrefix(importPath, modulePath)))
	names, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		h.t.Fatal(err)
	}
	names = slices.DeleteFunc(names, func(name string) bool {
		return strings.HasSuffix(name, "_test.go") || name == filepath.Join(h.root, "internal/topology/extractor_versions_gen.go")
	})
	p := h.check(importPath, names) // every platform's files, so the hash is the same on all of them
	h.pkgs[importPath] = p
	return p
}

// check parses and type-checks files as the package importPath.
func (h *extractorHasher) check(importPath string, names []string) *hashedPackage {
	h.t.Helper()
	p := &hashedPackage{
		src:     map[*token.File][]byte{},
		fset:    token.NewFileSet(),
		info:    &types.Info{Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}},
		decls:   map[types.Object]ast.Node{},
		methods: map[types.Object][]types.Object{},
	}
	files := make([]*ast.File, 0, len(names))
	for _, name := range names {
		src := h.read(name)
		f, err := parser.ParseFile(p.fset, name, src, parser.SkipObjectResolution)
		if err != nil {
			h.t.Fatal(err)
		}
		p.src[p.fset.File(f.Pos())] = src
		files = append(files, f)
	}
	conf := types.Config{Importer: noImports{}, Error: func(err error) {
		// Unresolved imports are expected. A name declared once per platform is not: only
		// one of the declarations would be reached, and changing the other missed.
		if strings.Contains(err.Error(), "redeclared") {
			h.t.Errorf("%v: extractorHasher cannot follow both", err)
		}
	}}
	p.pkg, _ = conf.Check(importPath, p.fset, files, p.info) // errors are the unresolved imports
	for _, f := range files {
		for _, d := range f.Decls {
			p.addDecl(d)
		}
	}
	return p
}

func (p *hashedPackage) addDecl(d ast.Decl) {
	switch d := d.(type) {
	case *ast.FuncDecl:
		fn := p.info.Defs[d.Name]
		p.decls[fn] = d
		if d.Recv == nil && d.Name.Name == "init" {
			p.onLoad = append(p.onLoad, fn)
		}
		if d.Recv != nil && len(d.Recv.List) == 1 {
			recv := p.info.Uses[receiverIdent(d.Recv.List[0].Type)]
			p.methods[recv] = append(p.methods[recv], fn)
		}
	case *ast.GenDecl:
		whole := implicitValues(d)
		for _, spec := range d.Specs {
			node := ast.Node(spec)
			if whole {
				node = d
			}
			switch s := spec.(type) {
			case *ast.TypeSpec:
				p.decls[p.info.Defs[s.Name]] = node
			case *ast.ValueSpec:
				for _, name := range s.Names {
					p.decls[p.info.Defs[name]] = node
					if name.Name == "_" && s.Type == nil { // with a type it is a compile-time assertion
						p.onLoad = append(p.onLoad, p.info.Defs[name])
					}
				}
			}
		}
	}
}

// implicitValues reports whether a constant of the group d can depend on its place in
// it, through iota or by repeating the expression above it.
func implicitValues(d *ast.GenDecl) bool {
	if d.Tok != token.CONST {
		return false
	}
	found := false
	ast.Inspect(d, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Ident:
			found = found || n.Name == "iota"
		case *ast.ValueSpec:
			found = found || len(n.Values) == 0
		}
		return !found
	})
	return found
}

func receiverIdent(e ast.Expr) *ast.Ident {
	for {
		switch x := e.(type) {
		case *ast.StarExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.IndexListExpr:
			e = x.X
		case *ast.Ident:
			return x
		default:
			return nil
		}
	}
}

// version hashes ctor, an expression of p, and everything it reaches.
func (h *extractorHasher) version(p *hashedPackage, ctor ast.Node) string {
	h.t.Helper()
	w := &hashWalk{h: h, seen: map[types.Object]bool{}, entered: map[*hashedPackage]bool{p: true}, parts: map[string]bool{}}
	w.add(p, ctor)
	sum := sha256.New()
	for _, part := range slices.Sorted(maps.Keys(w.parts)) {
		sum.Write([]byte(part + "\x00"))
	}
	return hex.EncodeToString(sum.Sum(nil))[:16]
}

type hashWalk struct {
	h       *extractorHasher
	seen    map[types.Object]bool
	entered map[*hashedPackage]bool
	parts   map[string]bool // each reached declaration's tokens, and each used module's version
}

// reach adds obj, a declaration of p, and everything it uses. An object that is not
// declared at package level (a local, a field) is part of a declaration that is.
func (w *hashWalk) reach(p *hashedPackage, obj types.Object) {
	node, ok := p.decls[obj]
	if !ok || obj == nil || w.seen[obj] {
		return
	}
	w.seen[obj] = true
	if !w.entered[p] { // what runs when the package is loaded can change anything in it
		w.entered[p] = true
		for _, o := range p.onLoad {
			w.reach(p, o)
		}
	}
	for _, m := range p.methods[obj] {
		w.reach(p, m)
	}
	w.add(p, node)
}

// add adds node, a piece of p's source, and everything it uses.
func (w *hashWalk) add(p *hashedPackage, node ast.Node) {
	w.parts[p.pkg.Path()+"\x01"+p.tokens(w.h.t, node)] = true
	ast.Inspect(node, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			if id, ok := n.X.(*ast.Ident); ok {
				if imported, ok := p.info.Uses[id].(*types.PkgName); ok {
					w.reachImported(imported.Imported().Path(), n.Sel.Name)
					return false
				}
			}
		case *ast.Ident:
			w.reach(p, p.info.Uses[n])
		}
		return true
	})
}

func (w *hashWalk) reachImported(importPath, name string) {
	if strings.HasPrefix(importPath, modulePath+"/") {
		p := w.h.load(importPath)
		w.reach(p, p.pkg.Scope().Lookup(name))
		return
	}
	for mod := importPath; strings.Contains(mod, "/"); mod = path.Dir(mod) {
		if v, ok := w.h.modules[mod]; ok {
			w.parts[mod+"@"+v] = true
			return
		}
	}
	switch first, _, _ := strings.Cut(importPath, "/"); {
	case first == "go": // the Go extractor's parser comes with the toolchain
		w.parts["go@"+w.h.toolchain] = true
	case strings.Contains(first, "."):
		w.h.t.Fatalf("no module in go.mod provides %s", importPath)
	}
}

// tokens is node's source without comments or layout, so neither moves a version.
func (p *hashedPackage) tokens(t *testing.T, node ast.Node) string {
	t.Helper()
	file := p.fset.File(node.Pos())
	src := p.src[file][file.Offset(node.Pos()):file.Offset(node.End())]
	fset := token.NewFileSet()
	var s scanner.Scanner
	s.Init(fset.AddFile("", -1, len(src)), src, nil, 0)
	var b strings.Builder
	for {
		_, tok, lit := s.Scan()
		if tok == token.EOF {
			return b.String()
		}
		if tok == token.SEMICOLON || lit == "" {
			lit = tok.String()
		}
		b.WriteString(lit + " ")
	}
}
