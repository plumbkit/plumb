package cli

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBinaryOnDiskRowFor(t *testing.T) {
	at := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	was := fileIdentity{dev: 1, ino: 2, ctime: at.UnixNano()}
	snap := exeSnapshot{path: "/opt/homebrew/bin/plumb", id: was}
	now := func(id fileIdentity) func(string) (fileIdentity, error) {
		return func(string) (fileIdentity, error) { return id, nil }
	}
	later := at.Add(time.Minute)
	for _, c := range []struct {
		name string
		snap exeSnapshot
		stat func(string) (fileIdentity, error)
		want string
	}{
		{"same file", snap, now(was), "unchanged since this daemon started (/opt/homebrew/bin/plumb)"},
		{"renamed into place", snap, now(fileIdentity{dev: 1, ino: 3, ctime: later.UnixNano()}), "REPLACED at " + later.Local().Format(time.RFC3339)},
		// A filesystem with whole-second timestamps gives a file renamed in
		// within the same second the old change time: only the inode tells.
		{"renamed in, same coarse change time", snap, now(fileIdentity{dev: 1, ino: 3, ctime: was.ctime}), "REPLACED"},
		{"copied over in place", snap, now(fileIdentity{dev: 1, ino: 2, ctime: later.UnixNano()}), "REPLACED"},
		{"removed", snap, func(string) (fileIdentity, error) { return fileIdentity{}, fs.ErrNotExist }, "gone from /opt/homebrew/bin/plumb"},
		{"stat fails", snap, func(string) (fileIdentity, error) { return fileIdentity{}, errors.New("EACCES") }, "unknown (EACCES)"},
		{"no identity on this platform", exeSnapshot{path: "/x"}, now(fileIdentity{}), "unknown (this platform"},
		{"no change time", exeSnapshot{path: "/x", id: fileIdentity{dev: 1, ino: 2}}, now(fileIdentity{dev: 1, ino: 2}), "unknown (this platform"},
		{"unnamed at start", exeSnapshot{err: errors.New("cannot name this daemon's executable: no proc")}, now(was), "unknown (at start: cannot name"},
		{"no snapshot handed over", exeSnapshot{}, now(was), "unknown (no start-up snapshot reached this session)"},
	} {
		if got := binaryOnDiskRowFor(c.snap, c.stat); !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want it to contain %q", c.name, got, c.want)
		}
	}
}

func TestSnapshotExecutable(t *testing.T) {
	if s := snapshotExecutable(func() (string, error) { return "", errors.New("no proc") }, statFileIdentity); s.err == nil {
		t.Error("an unnamed executable must be recorded as an error, not an empty identity")
	}
	path := filepath.Join(t.TempDir(), "plumb")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := snapshotExecutable(func() (string, error) { return path, nil }, statFileIdentity)
	if s.err != nil || s.path != path {
		t.Fatalf("snapshot = %+v", s)
	}
}

// The real stat path, both directions, and the case the start-time compare
// missed: a replacement landing straight after the snapshot, with no clock
// between them, still reads as REPLACED.
func TestBinaryOnDiskRowFor_RealFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plumb")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	snap := snapshotExecutable(func() (string, error) { return path, nil }, statFileIdentity)
	if snap.err != nil || snap.id.ctime == 0 {
		t.Skipf("no change time on this platform (%v)", snap.err)
	}
	if got := binaryOnDiskRowFor(snap, statFileIdentity); !strings.HasPrefix(got, "unchanged") {
		t.Fatalf("file as snapshotted: %q", got)
	}

	// An install renames a new file into place, immediately.
	next := path + ".new"
	if err := os.WriteFile(next, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, path); err != nil {
		t.Fatal(err)
	}
	if got := binaryOnDiskRowFor(snap, statFileIdentity); !strings.HasPrefix(got, "REPLACED") {
		t.Errorf("file renamed into place after the snapshot: %q", got)
	}
}

// A link that stays put while its target is replaced (bin/plumb pointing at
// an install directory that `make install` rewrites) is a replacement: the
// row reads the file the link leads to, not the link.
func TestBinaryOnDiskRowFor_FollowsTheLink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "plumb-real")
	if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "plumb")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	snap := snapshotExecutable(func() (string, error) { return link, nil }, statFileIdentity)
	if snap.err != nil || snap.id.ctime == 0 {
		t.Skipf("no change time on this platform (%v)", snap.err)
	}
	next := target + ".new"
	if err := os.WriteFile(next, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, target); err != nil {
		t.Fatal(err)
	}
	if got := binaryOnDiskRowFor(snap, statFileIdentity); !strings.HasPrefix(got, "REPLACED") {
		t.Errorf("target replaced behind an unchanged link: %q", got)
	}
}
