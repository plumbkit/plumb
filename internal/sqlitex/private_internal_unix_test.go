//go:build unix

package sqlitex

import (
	"os"
	"path/filepath"
	"testing"
)

func modeOf(t *testing.T, name string) os.FileMode {
	t.Helper()
	info, err := os.Lstat(name)
	if err != nil {
		t.Fatalf("stat %s: %v", name, err)
	}
	return info.Mode().Perm()
}

// makePrivate itself, before SQLite has a chance to touch a file: SQLite
// recreates or re-modes some sidecars on its own, which would hide a sidecar
// makePrivate forgot when the check runs after Open.
func TestMakePrivateTightensEverySidecarAnEarlierReleaseLeft(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.WriteFile(name, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(name, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	makePrivate(path, false)
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		if got := modeOf(t, name); got != FilePerm {
			t.Errorf("%s is %04o after makePrivate, want %04o", filepath.Base(name), got, FilePerm)
		}
	}
}

// tighten only ever removes bits: a file the user made read-only must stay
// read-only, not be handed the owner-write bit FilePerm happens to include.
func TestTightenOnlyRemovesBits(t *testing.T) {
	name := filepath.Join(t.TempDir(), "readonly.db")
	if err := os.WriteFile(name, nil, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(name, 0o444); err != nil {
		t.Fatal(err)
	}
	tighten(name, FilePerm)
	if got := modeOf(t, name); got != 0o400 {
		t.Errorf("a 0444 file is %04o after tighten, want 0400 (group/other read removed, nothing added)", got)
	}
}
