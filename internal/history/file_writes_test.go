package history

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// One file recorded under two workspaces, renamed, and a neighbour whose name ends alike.
func TestFileWrites(t *testing.T) {
	ws := t.TempDir()
	db := filepath.Join(t.TempDir(), "history.db")
	s, err := Open(db, Options{})
	if err != nil {
		t.Fatal(err)
	}
	inner := filepath.Join(ws, "sub")
	f, moved, other := filepath.Join(inner, "f.txt"), filepath.Join(ws, "moved.txt"), filepath.Join(ws, "f.txt")
	for i, it := range []Item{
		item(OpUpdate, f, []byte("1\n"), []byte("2\n")),
		item(OpUpdate, f, []byte("2\n"), []byte("3\n")),
		item(OpUpdate, other, []byte("x\n"), []byte("y\n")),
		item(OpRename, moved, []byte("3\n"), []byte("3\n")),
	} {
		it.At, it.Workspace = time.UnixMilli(int64(1000+i)), ws
		if i == 0 {
			it.Workspace = inner
		}
		if it.Op == OpRename {
			it.From = f
		}
		s.Enqueue(it)
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	r, err := OpenReadOnlyAt(db)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got, err := r.FileWrites([]string{f, moved, filepath.Join(ws, "never.txt")}, 10)
	if err != nil || len(got) != 2 {
		t.Fatalf("got %d files, %v", len(got), err)
	}
	if w := got[f]; len(w) != 3 || !w[0].MovedAway || w[1].MovedAway || w[2].MovedAway ||
		!strings.Contains(w[1].Diff, "+3") || !strings.Contains(w[2].Diff, "-1") {
		t.Errorf("the source: %+v", w)
	}
	if w := got[moved]; len(w) != 1 || w[0].MovedAway || w[0].SourcePath() != w[0].Workspace+"/sub/f.txt" {
		t.Errorf("the destination: %+v", w)
	}
	if got, err := r.FileWrites([]string{f}, 1); err != nil || len(got[f]) != 1 || !got[f][0].MovedAway {
		t.Errorf("the limit keeps the newest: %+v, %v", got, err)
	}
}
