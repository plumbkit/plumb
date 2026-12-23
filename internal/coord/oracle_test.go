package coord

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	goext "github.com/plumbkit/plumb/internal/topology/extractors/golang"
)

// The oracle: change one line of a declaration go/parser found in this
// repository's own code and require the mapper to name that declaration, from
// spans produced by the extractor the index persists. Every oracleStride-th file
// keeps it to a few seconds.
const oracleStride = 7

type oracleDecl struct {
	name string
	line int // a line inside the declaration
}

// declsByParser lists functions and types with a line each, and the lines no
// declaration covers, without the mapper's help.
func declsByParser(t *testing.T, path string, src []byte) (decls []oracleDecl, outside []int) {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	covered := map[int]bool{}
	cover := func(n ast.Node, name string) {
		first, last := fset.Position(n.Pos()).Line, fset.Position(n.End()).Line
		for l := first; l <= last; l++ {
			covered[l] = true
		}
		if name != "" {
			decls = append(decls, oracleDecl{name, (first + last) / 2})
		}
	}
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			name := d.Name.Name
			if d.Recv != nil {
				name = "(" + types.ExprString(d.Recv.List[0].Type) + ")." + name
			}
			cover(d, name)
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					cover(s, s.Name.Name)
				case *ast.ValueSpec:
					cover(s, "")
				}
			}
		}
	}
	for i := range strings.Count(string(src), "\n") {
		if !covered[i+1] {
			outside = append(outside, i+1)
		}
	}
	return decls, outside
}

func changeLine(src []byte, line int) []byte {
	lines := strings.SplitAfter(string(src), "\n")
	lines[line-1] = "§ " + lines[line-1]
	return []byte(strings.Join(lines, ""))
}

// oracleFile returns how many cases it checked and how many the mapper got
// wrong. shift moves every indexed span down, the planted fault of the control.
func oracleFile(t *testing.T, path string, shift int) (checked, wrong int) {
	t.Helper()
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	nodes, _, err := goext.New().Extract(context.Background(), "p.go", src)
	if err != nil {
		t.Fatalf("extract %s: %v", path, err)
	}
	for i := range nodes {
		nodes[i].StartLine += shift
		nodes[i].EndLine += shift
	}
	idx := &fakeIndex{hashes: []string{hashOf(string(src))}, nodes: nodes}
	check := func(line int, want string) {
		got := Map(context.Background(), idx, "p.go", src, changeLine(src, line))
		if got.Degraded == NoIndex && want == "p.go#" {
			return // a file with no declarations has no symbol index
		}
		checked++
		if !slices.Equal(got.Selectors, []string{want}) {
			wrong++
			if shift == 0 {
				t.Errorf("%s:%d: got %v %q, want %s", path, line, got.Selectors, got.Degraded, want)
			}
		}
	}
	decls, outside := declsByParser(t, path, src)
	for _, d := range decls {
		check(d.line, "p.go#"+d.name)
	}
	for i, line := range outside {
		if i%8 == 0 {
			check(line, "p.go#")
		}
	}
	return checked, wrong
}

func TestMapAgainstGoParser(t *testing.T) {
	var files []string
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && (d.Name() == "testdata" || strings.HasPrefix(d.Name(), ".") && path != ".."):
			return filepath.SkipDir
		case !d.IsDir() && strings.HasSuffix(path, ".go"):
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	checked, planted := 0, 0
	for i := 0; i < len(files); i += oracleStride {
		n, _ := oracleFile(t, files[i], 0)
		checked += n
		if i%(oracleStride*10) == 0 {
			_, wrong := oracleFile(t, files[i], 3)
			planted += wrong
		}
	}
	if checked < 500 {
		t.Errorf("the oracle checked %d cases over %d files; it has lost its corpus", checked, len(files))
	}
	if planted == 0 {
		t.Error("control: spans planted three lines off must fail the oracle")
	}
	t.Logf("checked %d cases; planted spans failed %d", checked, planted)
}
