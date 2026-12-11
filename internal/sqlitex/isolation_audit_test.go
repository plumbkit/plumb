//go:build unix

package sqlitex_test

// isolation_audit_test.go — an attack test from an adversarial audit of the
// isolation surface, red before database files were created private.
//
// Every plumb database is opened through this package: stats.db holds the
// recorded input and output text of every tool call in every project, history.db
// the before/after of every write, collab-xproject.db mail bodies, and
// session_state.db every pin and identity. Open created the parent directory
// 0700 when it did not exist, but set no mode on the files, so under the usual
// umask they were 0644; and a data directory that already existed kept whatever
// mode it had (0755 observed). Where the path above the data directory is
// traversable by other local users (a Linux home at 0755), any of them could read
// every project's recorded tool traffic.

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/plumbkit/plumb/internal/sqlitex"
)

func TestIsolationAudit_DatabaseFilesAreNotReadableByOtherUsers(t *testing.T) {
	old := syscall.Umask(0o022) // the default on macOS and most Linux distributions
	defer syscall.Umask(old)

	path := filepath.Join(t.TempDir(), "plumb", "stats.db")
	db, err := sqlitex.Open(path, sqlitex.Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE t (x TEXT); INSERT INTO t VALUES ('recorded tool output')`); err != nil {
		t.Fatalf("write: %v", err)
	}
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Stat(name)
		if err != nil {
			continue // a sidecar that was not created is not readable either
		}
		if perm := info.Mode().Perm(); perm&0o077 != 0 {
			t.Errorf("%s is mode %04o: group and other users can read it", filepath.Base(name), perm)
		}
	}
}
