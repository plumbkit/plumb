package config

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// workspace_roots_spellings_test.go covers the store's use of spellings.go: a
// folder granted to a workspace is found through either spelling of the workspace
// (the real path and a symlink to it, the shape of macOS's /var and /private/var),
// in both directions, and a write through either spelling leaves one record.

func newRootsStore(t *testing.T) *WorkspaceRootsStore {
	t.Helper()
	return newWorkspaceRootsStoreAt(filepath.Join(t.TempDir(), "workspace_roots.json"))
}

// rootKeys returns the store's record keys, sorted.
func rootKeys(t *testing.T, s *WorkspaceRootsStore) []string {
	t.Helper()
	m, err := s.load()
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// sorted returns a sorted copy, for comparing lists whose order is not the point.
func sorted(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return out
}

func TestWorkspaceRootsStore_AGrantIsFoundThroughEitherSpellingOfItsWorkspace(t *testing.T) {
	eachDirection(t, func(t *testing.T, f spellings, grantedAs, askedAs string) {
		t.Helper()
		s := newRootsStore(t)
		if err := s.SetExtraRoots(grantedAs, []string{"/data/rw"}); err != nil {
			t.Fatal(err)
		}
		if err := s.SetReadRoots(grantedAs, []string{"/data/ro"}); err != nil {
			t.Fatal(err)
		}
		before, err := os.ReadFile(s.path)
		if err != nil {
			t.Fatal(err)
		}

		// Control: the spelling it was recorded under finds it, so a miss below is
		// the spelling and not the fixture.
		own := s.Get(grantedAs)
		if !slices.Equal(own.ExtraRoots, []string{"/data/rw"}) || !slices.Equal(own.ReadRoots, []string{"/data/ro"}) {
			t.Fatalf("control: the grant is not found under the spelling it was recorded with: %+v", own)
		}
		got := s.Get(askedAs)
		if !slices.Equal(got.ExtraRoots, []string{"/data/rw"}) || !slices.Equal(got.ReadRoots, []string{"/data/ro"}) {
			t.Errorf("the grant is not found through the other spelling of its workspace: %+v", got)
		}

		// Another directory borrows nothing, so the match is not simply "always yes".
		elsewhere := filepath.Join(realTempDir(t), "elsewhere")
		if err := os.MkdirAll(elsewhere, 0o755); err != nil {
			t.Fatal(err)
		}
		if other := s.Get(elsewhere); len(other.ExtraRoots) != 0 || len(other.ReadRoots) != 0 {
			t.Errorf("a different workspace was granted %+v", other)
		}

		// Finding it never rewrites the user's file.
		after, err := os.ReadFile(s.path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(before, after) {
			t.Errorf("a lookup rewrote the store:\nbefore %s\nafter  %s", before, after)
		}
		if keys := rootKeys(t, s); !slices.Equal(keys, []string{canonRoot(grantedAs)}) {
			t.Errorf("records = %q, want only the spelling it was granted under, %q", keys, canonRoot(grantedAs))
		}
	})
}

// A write through the other spelling edits the record the workspace already has,
// keeping what it holds in the field not being set.
func TestWorkspaceRootsStore_AWriteThroughAnotherSpellingChangesTheRecordInPlace(t *testing.T) {
	eachDirection(t, func(t *testing.T, f spellings, grantedAs, askedAs string) {
		t.Helper()
		s := newRootsStore(t)
		if err := s.SetExtraRoots(grantedAs, []string{"/data/rw"}); err != nil {
			t.Fatal(err)
		}
		if err := s.SetReadRoots(askedAs, []string{"/data/ro"}); err != nil {
			t.Fatal(err)
		}
		if keys := rootKeys(t, s); !slices.Equal(keys, []string{canonRoot(grantedAs)}) {
			t.Errorf("records = %q, want the one already held, %q", keys, canonRoot(grantedAs))
		}
		got := s.Get(grantedAs)
		if !slices.Equal(got.ExtraRoots, []string{"/data/rw"}) || !slices.Equal(got.ReadRoots, []string{"/data/ro"}) {
			t.Errorf("the write through the other spelling lost or misplaced a field: %+v", got)
		}
	})
}

// Clearing the last root through the other spelling removes the workspace's
// record: a record left behind under the first spelling would be found again.
func TestWorkspaceRootsStore_ClearingThroughAnotherSpellingPrunesTheRecord(t *testing.T) {
	eachDirection(t, func(t *testing.T, f spellings, grantedAs, askedAs string) {
		t.Helper()
		s := newRootsStore(t)
		if err := s.SetExtraRoots(grantedAs, []string{"/data/rw"}); err != nil {
			t.Fatal(err)
		}
		if got := s.Get(grantedAs); len(got.ExtraRoots) != 1 {
			t.Fatalf("control: the grant is not there to clear: %+v", got)
		}
		if err := s.SetExtraRoots(askedAs, nil); err != nil {
			t.Fatal(err)
		}
		if keys := rootKeys(t, s); len(keys) != 0 {
			t.Errorf("records left after the clear: %q", keys)
		}
		for _, spelling := range []string{f.actual, f.link} {
			if got := s.Get(spelling); len(got.ExtraRoots) != 0 || len(got.ReadRoots) != 0 {
				t.Errorf("cleared through %s, still granted through %s: %+v", askedAs, spelling, got)
			}
		}
	})
}

// A file that already holds the workspace under both spellings (written by a
// version that did not know they were one, or by hand) grants what both record,
// and the next write leaves one record holding both, with only the field being
// set replaced.
func TestWorkspaceRootsStore_ARecordUnderEachSpellingIsHeldTogetherAndWrittenAsOne(t *testing.T) {
	eachDirection(t, func(t *testing.T, f spellings, grantedAs, askedAs string) {
		t.Helper()
		s := newRootsStore(t)
		seed := map[string]WorkspaceRoots{
			canonRoot(f.actual): {ExtraRoots: []string{"/data/a"}, ReadRoots: []string{"/data/shared"}},
			canonRoot(f.link):   {ExtraRoots: []string{"/data/b"}, ReadRoots: []string{"/data/shared", "/data/c"}},
		}
		if err := writeJSONAtomic(s.path, seed); err != nil {
			t.Fatal(err)
		}
		if keys := rootKeys(t, s); len(keys) != 2 {
			t.Fatalf("control: seeded records = %q, want one under each spelling", keys)
		}

		for _, spelling := range []string{f.actual, f.link} {
			got := s.Get(spelling)
			if !slices.Equal(sorted(got.ExtraRoots), []string{"/data/a", "/data/b"}) ||
				!slices.Equal(sorted(got.ReadRoots), []string{"/data/c", "/data/shared"}) {
				t.Errorf("through %s the workspace is granted %+v, want both records' roots once each", spelling, got)
			}
		}

		if err := s.SetExtraRoots(askedAs, []string{"/data/new"}); err != nil {
			t.Fatal(err)
		}
		if keys := rootKeys(t, s); !slices.Equal(keys, []string{canonRoot(askedAs)}) {
			t.Errorf("records = %q, want one under %q after the write", keys, canonRoot(askedAs))
		}
		got := s.Get(grantedAs)
		if !slices.Equal(got.ExtraRoots, []string{"/data/new"}) {
			t.Errorf("ExtraRoots = %q, want only the roots just set", got.ExtraRoots)
		}
		if !slices.Equal(sorted(got.ReadRoots), []string{"/data/c", "/data/shared"}) {
			t.Errorf("ReadRoots = %q, want both records' read roots kept", got.ReadRoots)
		}
	})
}
