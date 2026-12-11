//go:build unix

package sqlitex_test

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/plumbkit/plumb/internal/sqlitex"
)

func perm(t *testing.T, name string) os.FileMode {
	t.Helper()
	info, err := os.Lstat(name)
	if err != nil {
		t.Fatalf("stat %s: %v", name, err)
	}
	return info.Mode().Perm()
}

func openAndWrite(t *testing.T, path string, opts sqlitex.Options) {
	t.Helper()
	db, err := sqlitex.Open(path, opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS t (x TEXT); INSERT INTO t VALUES ('row')`); err != nil {
		t.Fatalf("write: %v", err)
	}
}

// An install from before databases were created private: the files and the
// data directory are readable by others. Opening must take group and other
// access away, and must keep the data (a tightened file is the same file).
func TestOpenTightensAnExistingInstall(t *testing.T) {
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)

	dir := filepath.Join(t.TempDir(), "plumb")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "stats.db")
	db, err := sqlitex.Open(path, sqlitex.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE t (x TEXT); INSERT INTO t VALUES ('kept')`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		if _, err := os.Stat(name); err == nil {
			if err := os.Chmod(name, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The stale sidecar case: an -shm an earlier release left world-readable.
	if err := os.WriteFile(path+"-shm", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path+"-shm", 0o644); err != nil {
		t.Fatal(err)
	}

	openAndWrite(t, path, sqlitex.Options{PrivateDir: true})

	if got := perm(t, dir); got != 0o700 {
		t.Errorf("data directory is %04o after Open with PrivateDir, want 0700", got)
	}
	for _, name := range []string{path, path + "-shm"} {
		if got := perm(t, name); got != 0o600 {
			t.Errorf("%s is %04o after Open, want 0600", filepath.Base(name), got)
		}
	}
	db2, err := sqlitex.Open(path, sqlitex.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	var n int
	if err := db2.QueryRow(`SELECT count(*) FROM t WHERE x = 'kept'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("the tightened database lost its rows: n=%d err=%v", n, err)
	}
}

// A database inside a project's .plumb/ directory: the file is plumb's, the
// directory is the project's. Without PrivateDir the directory keeps its mode.
func TestOpenLeavesAProjectDirectoryAlone(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".plumb")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "topology.db")
	openAndWrite(t, path, sqlitex.Options{})
	if got := perm(t, dir); got != 0o755 {
		t.Errorf("a project's .plumb directory was changed to %04o; it is not plumb's to lock down", got)
	}
	if got := perm(t, path); got != 0o600 {
		t.Errorf("topology.db is %04o, want 0600", got)
	}
}

// Tightening only ever removes bits: a file the owner had made MORE private
// stays as it is, and the owner keeps read and write.
func TestOpenNeverWidensAMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	openAndWrite(t, path, sqlitex.Options{})
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	openAndWrite(t, path, sqlitex.Options{})
	if got := perm(t, path); got != 0o600 {
		t.Errorf("x.db is %04o, want 0600 unchanged", got)
	}
}

// A database path that is a symlink: the link's target may not be plumb's, so
// its mode is never changed (chmod would follow the link).
func TestOpenDoesNotChmodThroughASymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "elsewhere.db")
	if err := os.WriteFile(target, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.db")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink: %v", err)
	}
	openAndWrite(t, link, sqlitex.Options{})
	if got := perm(t, target); got != 0o644 {
		t.Errorf("Open chmodded the symlink's target to %04o", got)
	}
}
