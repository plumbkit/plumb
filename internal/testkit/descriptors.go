//go:build !windows

package testkit

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// lockProbeEnv names the file a lock-probe child process inspects.
const lockProbeEnv = "PLUMB_TEST_FCNTL_PROBE"

// LockProbe is the body of the child process LockedByUs starts. A test
// binary that uses LockedByUs declares it as TestHelperFcntlLockProbe.
func LockProbe(t *testing.T) {
	t.Helper()
	path := os.Getenv(lockProbeEnv)
	if path == "" {
		t.Skip("helper process for the lock tests")
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0) //nolint:gosec // the path comes from the parent test
	if err != nil {
		fmt.Println("probe-error:", err)
		return
	}
	defer f.Close()
	lk := syscall.Flock_t{Type: syscall.F_WRLCK}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &lk); err != nil {
		fmt.Println("probe-error:", err)
		return
	}
	if lk.Type == syscall.F_UNLCK {
		fmt.Println("probe:unlocked")
	} else {
		fmt.Println("probe:locked")
	}
}

// LockedByUs asks a child process whether this process still holds its fcntl
// lock on path.
func LockedByUs(t *testing.T, path string) bool {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperFcntlLockProbe$", "-test.count=1") //nolint:gosec // re-runs this test binary
	cmd.Env = append(os.Environ(), lockProbeEnv+"="+path)
	out, err := cmd.CombinedOutput()
	switch {
	case strings.Contains(string(out), "probe:locked"):
		return true
	case strings.Contains(string(out), "probe:unlocked"):
		return false
	default:
		t.Fatalf("lock probe gave no answer (err %v): %s", err, out)
		return false
	}
}

// HoldLock takes a whole-file write lock on path, as SQLite does on its
// database and shared-memory files, and keeps it until the test ends.
func HoldLock(t *testing.T, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	lk := syscall.Flock_t{Type: syscall.F_WRLCK}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk); err != nil {
		t.Fatal(err)
	}
}

// WriteSQLiteSiblings creates empty files named like a database and its WAL
// sidecars in dir, and returns their paths.
func WriteSQLiteSiblings(t *testing.T, dir, name string) []string {
	t.Helper()
	out := make([]string, 0, 3)
	for _, p := range []string{name, name + "-wal", name + "-shm"} {
		path := filepath.Join(dir, p)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		out = append(out, path)
	}
	return out
}

// DescriptorsOn reports how many of this process's descriptors refer to the
// file at path, by fstat-ing each descriptor /dev/fd lists and comparing its
// device and inode with path's. (Statting the /dev/fd entries by name does not
// work: on macOS that describes the entry, not the open file.) Matching by file rather than counting all descriptors keeps
// the count blind to everything else the process opens meanwhile, such as the
// runtime's network poller, which Go starts on the first timer and which the
// watch loop's own debounce timer can therefore open mid-test. An entry that
// cannot be statted is skipped: it is the listing's own descriptor, or one
// another goroutine closed between the listing and the stat, and neither is
// path. A descriptor number reused for another file in that gap compares
// unequal, so it can only lower the count.
func DescriptorsOn(t *testing.T, path string) int {
	t.Helper()
	var want syscall.Stat_t
	if err := syscall.Stat(path, &want); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Open("/dev/fd")
	if err != nil {
		t.Fatalf("open /dev/fd: %v", err)
	}
	names, err := dir.Readdirnames(-1)
	_ = dir.Close()
	if err != nil {
		t.Fatalf("read /dev/fd: %v", err)
	}
	n := 0
	for _, name := range names {
		fd, err := strconv.Atoi(name)
		if err != nil {
			continue
		}
		var st syscall.Stat_t
		if syscall.Fstat(fd, &st) == nil && st.Dev == want.Dev && st.Ino == want.Ino {
			n++
		}
	}
	return n
}
