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
	started := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	exe := func() (string, error) { return "/opt/homebrew/bin/plumb", nil }
	at := func(ts time.Time) func(string) (fileIdentity, error) {
		return func(string) (fileIdentity, error) { return fileIdentity{dev: 1, ino: 2, ctime: ts.UnixNano()}, nil }
	}
	for _, c := range []struct {
		name string
		exe  func() (string, error)
		stat func(string) (fileIdentity, error)
		want string
	}{
		{"installed after start", exe, at(started.Add(time.Minute)), "REPLACED at " + started.Add(time.Minute).Local().Format(time.RFC3339)},
		{"same file", exe, at(started.Add(-time.Hour)), "unchanged since this daemon started (/opt/homebrew/bin/plumb)"},
		{"removed", exe, func(string) (fileIdentity, error) { return fileIdentity{}, fs.ErrNotExist }, "gone from /opt/homebrew/bin/plumb"},
		{"stat fails", exe, func(string) (fileIdentity, error) { return fileIdentity{}, errors.New("EACCES") }, "unknown (EACCES)"},
		{"no change time", exe, func(string) (fileIdentity, error) { return fileIdentity{dev: 1, ino: 2}, nil }, "unknown (this platform"},
		{"no executable", func() (string, error) { return "", errors.New("no proc") }, at(started), "unknown (cannot name"},
	} {
		if got := binaryOnDiskRowFor(c.exe, c.stat, started); !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want it to contain %q", c.name, got, c.want)
		}
	}
}

// The real stat path, both directions: a file created before the start time
// is unchanged, and replacing it after the start time is reported.
func TestBinaryOnDiskRowFor_RealFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plumb")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if id, err := statFileIdentity(path); err != nil || id.ctime == 0 {
		t.Skipf("no change time on this platform (%v)", err)
	}
	exe := func() (string, error) { return path, nil }
	started := time.Now().Add(time.Second)
	if got := binaryOnDiskRowFor(exe, statFileIdentity, started); !strings.HasPrefix(got, "unchanged") {
		t.Fatalf("file older than the start: %q", got)
	}

	// An install renames a new file into place.
	next := path + ".new"
	if err := os.WriteFile(next, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, path); err != nil {
		t.Fatal(err)
	}
	if got := binaryOnDiskRowFor(exe, statFileIdentity, started.Add(-2*time.Second)); !strings.HasPrefix(got, "REPLACED") {
		t.Errorf("file renamed into place after the start: %q", got)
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
	if id, err := statFileIdentity(link); err != nil || id.ctime == 0 {
		t.Skipf("no change time on this platform (%v)", err)
	}
	started := time.Now()
	time.Sleep(20 * time.Millisecond) // the target's new change time must land after the start
	next := target + ".new"
	if err := os.WriteFile(next, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, target); err != nil {
		t.Fatal(err)
	}
	exe := func() (string, error) { return link, nil }
	if got := binaryOnDiskRowFor(exe, statFileIdentity, started); !strings.HasPrefix(got, "REPLACED") {
		t.Errorf("target replaced behind an unchanged link: %q", got)
	}
}
