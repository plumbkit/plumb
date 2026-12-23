package topology

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// recordingExtractor counts the files it is asked to read.
type recordingExtractor struct {
	langStub
	read *[]string
}

func (r recordingExtractor) Extract(_ context.Context, path string, _ []byte) ([]Node, []Edge, error) {
	*r.read = append(*r.read, path)
	return []Node{{Kind: KindFunction, Name: "f", Path: path, StartLine: 1, EndLine: 1}}, nil, nil
}

// A new extractor version must re-read the files of that language, unchanged as they
// are, and no others.
func TestResync_ANewExtractorVersionRereadsOnlyItsLanguage(t *testing.T) {
	dir := t.TempDir()
	writeIndexTree(t, dir, map[string]string{"a.one": "x", "b.one": "x", "c.two": "x", "d.unknown": "x"})
	db, err := openDB(DBPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var read []string
	idx := newIndexer(dir, db, []Extractor{
		recordingExtractor{langStub{lang: "one", exts: []string{".one"}}, &read},
		recordingExtractor{langStub{lang: "two", exts: []string{".two"}}, &read},
	}, 512*1024, 0)
	versions := map[string]string{"one": "v1", "two": "v1"}
	idx.versionOf = func(lang string) string { return versions[lang] }
	resync := func() []string {
		t.Helper()
		read = nil
		if err := idx.processResync(context.Background()); err != nil {
			t.Fatal(err)
		}
		slices.Sort(read)
		return read
	}

	if got := resync(); !slices.Equal(got, []string{"a.one", "b.one", "c.two"}) {
		t.Fatalf("first pass read %v", got)
	}
	if got := resync(); len(got) != 0 {
		t.Errorf("a pass with nothing changed read %v", got)
	}
	versions["one"] = "v2"
	if got := resync(); !slices.Equal(got, []string{"a.one", "b.one"}) {
		t.Errorf("after a new version of one, the pass read %v, want only its files", got)
	}
	if got := resync(); len(got) != 0 {
		t.Errorf("the new version was not recorded: the next pass read %v again", got)
	}
}

// A file can move to another extractor without changing (refineExtractor's rule can),
// and both may carry the same version.
func TestIsStale_AnotherLanguageReadsTheFileNow(t *testing.T) {
	dir := t.TempDir()
	idx, _ := newTestIndexer(t, dir)
	path := filepath.Join(dir, "a.h")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	was := fileStamp{hash: "h", lang: "c", ver: "v"}
	if err := idx.persistFile(0, "a.h", info, was, extractOutput{}); err != nil {
		t.Fatal(err)
	}
	now := was
	now.lang = "objc"
	for stamp, want := range map[fileStamp]bool{was: false, now: true} {
		if got, _, err := idx.isStale("a.h", info, stamp); err != nil || got != want {
			t.Errorf("isStale(%+v) = %v, %v; want %v", stamp, got, err, want)
		}
	}
}
