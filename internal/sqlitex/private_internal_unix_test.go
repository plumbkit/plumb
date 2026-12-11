//go:build unix

package sqlitex

import (
	"bytes"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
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
	tighten(name, FilePerm, false)
	if got := modeOf(t, name); got != 0o400 {
		t.Errorf("a 0444 file is %04o after tighten, want 0400 (group/other read removed, nothing added)", got)
	}
}

// The swap race: tighten decides on the file at name, and before it changes the
// mode the file is replaced by a symlink to a file the attacker wants made
// private-to-its-owner (here the victim is ours, so the chmod would succeed).
// A path chmod follows the new link; a chmod on the descriptor tighten decided
// on changes only the file it inspected.
func TestTightenDoesNotChmodAFileSwappedForASymlink(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	name := filepath.Join(dir, "state.db")
	for _, p := range []string{victim, name} {
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	swapped := false
	beforeChmod = func(n string) {
		if n != name || swapped {
			return
		}
		swapped = true
		if err := os.Remove(name); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victim, name); err != nil {
			t.Skipf("symlink: %v", err)
		}
	}
	t.Cleanup(func() { beforeChmod = nil })

	tighten(name, FilePerm, false)

	if !swapped {
		t.Fatal("control: the race seam never ran, so the swap was not exercised")
	}
	info, err := os.Stat(victim)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o644 {
		t.Errorf("the symlink's target was chmodded to %04o through a file swapped in after the check", got)
	}
}

// fakeInfo is a FileInfo whose owner and mode a test chooses: an unprivileged
// test cannot create a file another user owns, so the owner check is tested on
// the decision itself.
type fakeInfo struct {
	mode fs.FileMode
	uid  uint32
}

func (f fakeInfo) Name() string       { return "f" }
func (f fakeInfo) Size() int64        { return 0 }
func (f fakeInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeInfo) ModTime() time.Time { return time.Time{} }
func (f fakeInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeInfo) Sys() any           { return &syscall.Stat_t{Uid: f.uid} }

func TestTightenedModeChangesOnlyTheCallersOwnUnsharedFiles(t *testing.T) {
	const me = 501
	cases := []struct {
		name   string
		info   fs.FileInfo
		want   fs.FileMode
		change bool
	}{
		{"own world-readable file", fakeInfo{mode: 0o644, uid: me}, 0o600, true},
		{"own world-readable dir", fakeInfo{mode: fs.ModeDir | 0o755, uid: me}, 0o700, true},
		{"another user's file", fakeInfo{mode: 0o644, uid: me + 1}, 0, false},
		{"already private", fakeInfo{mode: 0o600, uid: me}, 0, false},
		{"group-writable file keeps its group bits", fakeInfo{mode: 0o664, uid: me}, 0o660, true},
		{"setgid dir keeps its group bits and setgid", fakeInfo{mode: fs.ModeDir | fs.ModeSetgid | 0o755, uid: me}, fs.ModeSetgid | 0o750, true},
		{"world-writable file", fakeInfo{mode: 0o666, uid: me}, 0o600, true},
		{"sticky world-writable dir", fakeInfo{mode: fs.ModeDir | fs.ModeSticky | 0o777, uid: me}, 0o700, true},
		{"sticky group-writable dir", fakeInfo{mode: fs.ModeDir | fs.ModeSticky | 0o775, uid: me}, 0o700, true},
		{"symlink", fakeInfo{mode: fs.ModeSymlink | 0o777, uid: me}, 0, false},
		{"fifo", fakeInfo{mode: fs.ModeNamedPipe | 0o644, uid: me}, 0, false},
	}
	for _, c := range cases {
		perm := FilePerm
		if c.info.IsDir() {
			perm = DirPerm
		}
		got, change := tightenedMode(c.info, me, perm, false)
		if change != c.change || got != c.want {
			t.Errorf("%s: tightenedMode = (%04o, %v), want (%04o, %v)", c.name, got, change, c.want, c.change)
		}
	}
	// A Sys() that is not a Stat_t proves no owner.
	if _, change := tightenedMode(plainInfo{fakeInfo{mode: 0o644, uid: me}}, me, FilePerm, false); change {
		t.Error("a file whose owner cannot be read was changed")
	}
	// On the shared path a file keeps its group bits and loses the others'.
	if got, change := tightenedMode(fakeInfo{mode: 0o644, uid: me}, me, FilePerm, true); !change || got != 0o640 {
		t.Errorf("shared path: tightenedMode(0644) = (%04o, %v), want (0640, true)", got, change)
	}
	if _, change := tightenedMode(fakeInfo{mode: 0o640, uid: me}, me, FilePerm, true); change {
		t.Error("shared path: a file with no bits for other users was changed")
	}
	if _, change := tightenedMode(fakeInfo{mode: 0o644, uid: me + 1}, me, FilePerm, true); change {
		t.Error("shared path: another user's file was changed")
	}
}

type plainInfo struct{ fakeInfo }

func (plainInfo) Sys() any { return nil }

// A group-shared data directory: the group is meant to open the databases in
// it, so the directory and an existing database keep their group access and
// lose only the others', and why is logged once.
func TestOpenKeepsOnlyGroupAccessInAGroupSharedLocation(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	sharedLogged = sync.Once{}

	dir := filepath.Join(t.TempDir(), "shared")
	if err := os.Mkdir(dir, 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o775); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "state.db")
	if err := os.WriteFile(path, nil, 0o664); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o664); err != nil {
		t.Fatal(err)
	}
	makePrivate(path, true)
	makePrivate(path, true)
	if got := modeOf(t, dir); got != 0o770 {
		t.Errorf("a group-writable data directory is %04o, want 0770 (group kept, others removed)", got)
	}
	if got := modeOf(t, path); got != 0o660 {
		t.Errorf("a database in a group-shared directory is %04o, want 0660 (group kept, others removed)", got)
	}
	if n := strings.Count(buf.String(), "group-shared"); n != 1 {
		t.Errorf("the group-shared location was logged %d times, want once: %q", n, buf.String())
	}
	if !strings.Contains(buf.String(), "level=INFO") {
		t.Errorf("the log line is not at Info: %q", buf.String())
	}

	// Control: the same files in a directory that is not shared are tightened.
	plain := filepath.Join(t.TempDir(), "plain")
	if err := os.Mkdir(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	p2 := filepath.Join(plain, "state.db")
	if err := os.WriteFile(p2, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	makePrivate(p2, true)
	if modeOf(t, plain) != DirPerm || modeOf(t, p2) != FilePerm {
		t.Errorf("control: an unshared location was not tightened (dir %04o, file %04o)", modeOf(t, plain), modeOf(t, p2))
	}
}

// A group-writable database file in a private directory is shared on purpose
// too: it and its sidecars keep their group access and lose only the others'.
func TestMakePrivateKeepsAGroupWritableDatabasesGroupAccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	if err := os.WriteFile(path, nil, 0o664); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o664); err != nil {
		t.Fatal(err)
	}
	// Its sidecar is part of the shared database: narrowing it to the owner
	// would lock the group out of the write-ahead log.
	if err := os.WriteFile(path+"-wal", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path+"-wal", 0o644); err != nil {
		t.Fatal(err)
	}
	makePrivate(path, false)
	if got := modeOf(t, path); got != 0o660 {
		t.Errorf("a group-writable database is %04o, want 0660", got)
	}
	if got := modeOf(t, path+"-wal"); got != 0o640 {
		t.Errorf("the -wal of a group-writable database is %04o, want 0640 (its group bits kept)", got)
	}
}

// A world-writable sticky directory such as /tmp (1777) is group-writable too,
// but nobody shares a database through it on purpose: a database created there
// must still be private, never left to the umask.
func TestMakePrivateInAWorldWritableStickyDirectoryCreatesAPrivateFile(t *testing.T) {
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)
	dir := filepath.Join(t.TempDir(), "tmp")
	if err := os.Mkdir(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777|fs.ModeSticky); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "state.db")
	makePrivate(path, false)
	if got := modeOf(t, path); got != FilePerm {
		t.Errorf("a database created in a 1777 directory is %04o, want %04o", got, FilePerm)
	}
}

// In a genuinely group-shared directory a NEW database is created for the
// group (0660) with an explicit mode, never the umask's 0644; only an existing
// file is left as it is.
func TestMakePrivateInAGroupSharedDirectoryCreatesAGroupFile(t *testing.T) {
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)
	dir := filepath.Join(t.TempDir(), "shared")
	if err := os.Mkdir(dir, 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o775); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "state.db")
	makePrivate(path, true)
	if got := modeOf(t, path); got != SharedFilePerm {
		t.Errorf("a new database in a group-shared directory is %04o, want %04o", got, SharedFilePerm)
	}
	// Control: an existing file there keeps the mode it had.
	existing := filepath.Join(dir, "old.db")
	if err := os.WriteFile(existing, nil, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(existing, 0o640); err != nil {
		t.Fatal(err)
	}
	makePrivate(existing, true)
	if got := modeOf(t, existing); got != 0o640 {
		t.Errorf("control: an existing database in a group-shared directory was changed to %04o", got)
	}
}

// Group sharing justifies keeping a database's GROUP access, never access for
// every user: on the shared path an existing database and its sidecars lose
// their "other" bits and keep their group bits.
func TestMakePrivateClearsOtherBitsOnTheSharedPath(t *testing.T) {
	writeMode := func(t *testing.T, name string, mode fs.FileMode) {
		t.Helper()
		if err := os.WriteFile(name, nil, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(name, mode); err != nil {
			t.Fatal(err)
		}
	}
	// A world-readable database and its sidecars in a group-shared directory.
	dir := filepath.Join(t.TempDir(), "shared")
	if err := os.Mkdir(dir, 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o775); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "state.db")
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		writeMode(t, name, 0o644)
	}
	makePrivate(path, false)
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		if got := modeOf(t, name); got != 0o640 {
			t.Errorf("%s in a group-shared directory is %04o, want 0640 (group kept, others removed)", filepath.Base(name), got)
		}
	}

	// A group-writable database in an unshared directory.
	gw := filepath.Join(t.TempDir(), "state.db")
	writeMode(t, gw, 0o664)
	makePrivate(gw, false)
	if got := modeOf(t, gw); got != 0o660 {
		t.Errorf("a group-writable database is %04o, want 0660 (group kept, others removed)", got)
	}
}

// A group-writable database in a directory that is not itself group-shared:
// with privateDir the directory keeps its group bits too, or the group could
// not reach the database it shares.
func TestMakePrivateKeepsTheDirectoryOfAGroupWritableDatabaseReachable(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "state.db")
	if err := os.WriteFile(path, nil, 0o664); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o664); err != nil {
		t.Fatal(err)
	}
	makePrivate(path, true)
	if got := modeOf(t, dir); got != 0o750 {
		t.Errorf("the directory of a group-writable database is %04o, want 0750 (group kept, others removed)", got)
	}
	if got := modeOf(t, path); got != 0o660 {
		t.Errorf("the group-writable database is %04o, want 0660", got)
	}
}
