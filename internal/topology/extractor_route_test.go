package topology

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestLooksLikeObjC(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  string
		want bool
	}{
		{"interface", "#import <Foundation/Foundation.h>\n\n@interface Widget : NSObject\n@end\n", true},
		{"protocol", "@protocol Hooks <NSObject>\n- (void)spin;\n@end\n", true},
		{"implementation", "@implementation Widget\n@end\n", true},
		{"forward declaration of a class", "@class Widget;\nvoid draw(void);\n", true},
		{"module import", "@import Foundation;\n", true},
		{"indented", "#if __OBJC__\n    @interface Widget : NSObject\n    @end\n#endif\n", true},
		{"after C declarations", "typedef int Handle;\nvoid draw(Handle h);\n\n@interface Widget : NSObject\n@end\n", true},
		{"carriage returns", "typedef int Handle;\r\n@interface Widget : NSObject\r\n@end\r\n", true},
		{"after a one-line comment", "/* Widgets. */ @interface Widget : NSObject\n@end\n", true},
		{"after a block comment that ends on its line", "/* Widgets.\n   More. */ @interface Widget : NSObject\n@end\n", true},
		{"a block comment closed on its own line", "/* a */\n@interface Widget\n@end\n", true},
		{"line after a block comment", "/* Widgets.\n@class Doc\n*/\n@class Widget;\n", true},
		{"directive that ends the file", "int x;\n@interface", true},

		{"empty", "", false},
		{"plain C", "#ifndef W_H\n#define W_H\ntypedef struct widget widget;\nvoid widget_spin(widget *w);\n#endif\n", false},
		{"C++", "#pragma once\nnamespace gfx {\nclass Widget {\n public:\n  void Spin();\n};\n}\n", false},
		{"a doc comment that names a class", "/*\n@class Widget\n@interface Widget\n*/\nvoid draw(void);\n", false},
		{"a doc comment with a leading star", "/**\n * @class Widget\n * @protocol Hooks\n */\nvoid draw(void);\n", false},
		{"a line comment", "// @interface Widget\nvoid draw(void);\n", false},
		{"a line comment after a block one", "/* c */ // @interface Widget\nvoid draw(void);\n", false},
		{"a longer word", "@interfaces\n@classify Widget\n@protocols\n", false},
		{"a word that goes on in capitals, digits or underscores", "@interfaceX\n@protocol9\n@class_\n@importFoo\n", false},
		{"a block comment opener that shares its star", "/*/ @interface Widget\n*/\nvoid draw(void);\n", false},
		{"not at the start of a line", "#define NAME(x) @interface x\nconst char *s = \"@interface\";\n", false},
		{"an at sign alone", "@\n@ interface\n", false},
		{"assembler comments", "@ saved registers\n@ end of the routine\n", false},
	} {
		if got := looksLikeObjC([]byte(tc.src)); got != tc.want {
			t.Errorf("%s: looksLikeObjC = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// langStub claims patterns and tags what it extracts with its language, so a test
// can tell which extractor read a file.
type langStub struct {
	lang string
	exts []string
}

func (s langStub) Language() string     { return s.lang }
func (s langStub) Extensions() []string { return s.exts }
func (s langStub) Extract(_ context.Context, path string, _ []byte) ([]Node, []Edge, error) {
	return []Node{{Kind: KindFunction, Name: s.lang, Qualified: s.lang, Language: s.lang, Path: path}}, nil, nil
}

func routeRegistry() []Extractor {
	return []Extractor{
		langStub{"c", []string{".c", ".h"}},
		langStub{"cpp", []string{".cc", ".cpp", ".hpp"}},
		langStub{"objc", []string{".m", ".mm"}},
	}
}

const (
	objcHeader  = "#import <Foundation/Foundation.h>\n@interface Widget : NSObject\n@end\n"
	plainHeader = "typedef int Handle;\nvoid draw(Handle h);\n"
)

func TestRefineExtractor(t *testing.T) {
	exts := routeRegistry()
	for _, tc := range []struct {
		name, path, src, want string
	}{
		{"a header that declares Objective-C", "ui/Widget.h", objcHeader, "objc"},
		{"the same with a capital extension", "ui/Widget.H", objcHeader, "objc"},
		{"a header that is plain C", "ui/draw.h", plainHeader, "c"},
		{"an empty header", "ui/empty.h", "", "c"},
		{"a C source that holds Objective-C is not retried", "ui/widget.c", objcHeader, "c"},
		{"a C++ header is not retried", "ui/widget.hpp", objcHeader, "cpp"},
		{"an implementation file stays Objective-C", "ui/Widget.m", plainHeader, "objc"},
		{"an Objective-C++ file stays Objective-C", "ui/Widget.mm", plainHeader, "objc"},
	} {
		ex := refineExtractor(findExtractor(tc.path, exts), tc.path, []byte(tc.src), exts)
		if ex == nil || ex.Language() != tc.want {
			got := "nil"
			if ex != nil {
				got = ex.Language()
			}
			t.Errorf("%s: extractor = %s, want %s", tc.name, got, tc.want)
		}
	}
}

// Only C's choice is corrected: a registry that gives a `.h` to another language
// keeps it there.
func TestRefineExtractor_LeavesAnotherLanguagesHeader(t *testing.T) {
	exts := []Extractor{
		langStub{"cpp", []string{".h", ".hpp"}},
		langStub{"c", []string{".c"}},
		langStub{"objc", []string{".m", ".mm"}},
	}
	if ex := refineExtractor(findExtractor("Widget.h", exts), "Widget.h", []byte(objcHeader), exts); ex == nil || ex.Language() != "cpp" {
		t.Errorf("a header another extractor claims is left with it, got %v", ex)
	}
}

func TestRefineExtractor_NeedsBothExtractors(t *testing.T) {
	onlyC := []Extractor{langStub{"c", []string{".c", ".h"}}}
	if ex := refineExtractor(findExtractor("Widget.h", onlyC), "Widget.h", []byte(objcHeader), onlyC); ex == nil || ex.Language() != "c" {
		t.Errorf("with no Objective-C extractor registered the header keeps C's, got %v", ex)
	}
	onlyObjC := []Extractor{langStub{"objc", []string{".m", ".mm"}}}
	if ex := refineExtractor(findExtractor("Widget.h", onlyObjC), "Widget.h", []byte(objcHeader), onlyObjC); ex != nil {
		t.Errorf("with no C extractor registered a header has none, got %v", ex.Language())
	}
}

// The indexer records the language of the extractor that read a file, which is
// what the index reports it as and what its symbols are filed under.
func TestIndexer_ReadsAnObjectiveCHeaderWithTheObjectiveCExtractor(t *testing.T) {
	dir := t.TempDir()
	writeIndexTree(t, dir, map[string]string{
		"ui/Widget.h": objcHeader,
		"ui/draw.h":   plainHeader,
		"ui/draw.c":   objcHeader,
	})
	db, err := openDB(filepath.Join(dir, ".plumb", "topology.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	idx := newIndexer(dir, db, routeRegistry(), 0, 0)
	ctx := context.Background()
	for _, rel := range []string{"ui/Widget.h", "ui/draw.h", "ui/draw.c"} {
		if err := idx.processUpsert(ctx, rel); err != nil {
			t.Fatalf("processUpsert(%s): %v", rel, err)
		}
	}
	for rel, want := range map[string]string{"ui/Widget.h": "objc", "ui/draw.h": "c", "ui/draw.c": "c"} {
		var file, node string
		if err := db.QueryRow(`SELECT language FROM topology_files WHERE path = ?`, rel).Scan(&file); err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		if err := db.QueryRow(`SELECT n.language FROM topology_nodes n JOIN topology_files f ON f.id = n.file_id WHERE f.path = ?`, rel).Scan(&node); err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		if file != want || node != want {
			t.Errorf("%s: file language %q, symbol language %q, want %q", rel, file, node, want)
		}
	}
}

func TestStoreExtractSource_ReadsAnObjectiveCHeaderWithTheObjectiveCExtractor(t *testing.T) {
	s := &Store{workspace: t.TempDir(), idx: &Indexer{extractors: routeRegistry()}}
	ctx := context.Background()
	for _, tc := range []struct{ path, src, want string }{
		{"Widget.h", objcHeader, "objc"},
		{"draw.h", plainHeader, "c"},
	} {
		nodes, err := s.ExtractSource(ctx, tc.path, []byte(tc.src))
		if err != nil || len(nodes) != 1 || nodes[0].Language != tc.want {
			t.Errorf("ExtractSource(%s) = %+v, %v; want one %s symbol", tc.path, nodes, err, tc.want)
		}
	}
}

func TestStoreExtractFileGraph_ReadsAnObjectiveCHeaderWithTheObjectiveCExtractor(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "Widget.h"), []byte(objcHeader), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &Store{workspace: root, idx: &Indexer{extractors: routeRegistry(), versionOf: ExtractorVersion}}
	nodes, _, err := s.ExtractFileGraph(context.Background(), "Widget.h")
	if err != nil || len(nodes) != 1 || nodes[0].Language != "objc" {
		t.Errorf("ExtractFileGraph = %+v, %v; want one objc symbol", nodes, err)
	}
}
