//go:build unix

package sqlitex

import (
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

// makePrivate makes the database at path readable by its owner alone before
// SQLite opens it.
//
// A missing database file is created empty with FilePerm, so the umask never
// decides its mode and SQLite, which gives its -wal and -shm sidecars the main
// file's mode, creates those private too. An existing file, and any sidecar an
// earlier release left behind, is tightened to FilePerm. With privateDir the
// parent directory is tightened to DirPerm as well.
//
// Safe for an existing install: it changes only a regular file or a directory
// the current user owns, only ever REMOVES group and other bits, never follows
// a symlink to chmod, and never fails the open. A file it cannot create or
// tighten is left for SQLite to open or refuse exactly as before.
//
// A deliberately group-shared location is left alone: when the directory, or
// an existing database file, is group-writable or setgid, other users are
// meant to open it, and making it private would lock them out. That is logged
// once, at Info.
func makePrivate(path string, privateDir bool) {
	dir := filepath.Dir(path)
	if groupShared(dir) || groupShared(path) {
		logSharedOnce(dir)
		return
	}
	if privateDir {
		tighten(dir, DirPerm)
	}
	if f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, FilePerm); err == nil {
		_ = f.Close()
	}
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		tighten(name, FilePerm)
	}
}

// tighten clears the permission bits of name that perm does not grant, when
// name is a regular file or directory owned by the current user and not
// group-shared.
//
// It opens name with O_NOFOLLOW and decides and changes the mode on that
// descriptor alone. A check by path followed by a chmod by path is a race: a
// user who can write the directory (a shared project's .plumb/) could swap the
// file for a symlink in between and have the chmod land on the link's target,
// a file of the victim's. O_NONBLOCK keeps a FIFO planted at name from
// blocking the open.
func tighten(name string, perm fs.FileMode) {
	f, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return // a symlink (ELOOP), absent, or unreadable: leave it as it is
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return
	}
	mode, change := tightenedMode(info, os.Getuid(), perm)
	if !change {
		return
	}
	if beforeChmod != nil {
		beforeChmod(name)
	}
	_ = f.Chmod(mode) // fchmod; best effort: a failure leaves the mode as it was
}

// tightenedMode decides tighten's change for a file described by info, as seen
// by the user uid: the mode to set, and whether to set it at all. Only a
// regular file or a directory uid owns, that is not group-shared and that
// grants a bit perm does not, is changed; and only by removing bits.
func tightenedMode(info fs.FileInfo, uid int, perm fs.FileMode) (fs.FileMode, bool) {
	m := info.Mode()
	if !m.IsRegular() && !m.IsDir() {
		return 0, false
	}
	if !ownedBy(info, uid) || sharedMode(m) {
		return 0, false
	}
	cur := m.Perm()
	if cur&^perm == 0 {
		return 0, false
	}
	return cur & perm, true
}

// ownedBy reports whether info describes a file uid owns.
func ownedBy(info fs.FileInfo, uid int) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == uid
}

// sharedMode reports a mode that says other users are meant to write here:
// group-writable, or setgid (new files inherit the group).
func sharedMode(m fs.FileMode) bool {
	return m.Perm()&0o020 != 0 || m&fs.ModeSetgid != 0
}

// groupShared reports whether the existing name is group-shared. Stat, not
// Lstat: a data directory reached through a symlink is judged by what it is.
func groupShared(name string) bool {
	info, err := os.Stat(name)
	return err == nil && sharedMode(info.Mode())
}

var sharedLogged sync.Once

// logSharedOnce says, once per process, why a database was left as it is.
func logSharedOnce(dir string) {
	sharedLogged.Do(func() {
		slog.Info("sqlitex: database location is group-shared (group-writable or setgid); leaving its permissions as they are",
			"dir", dir)
	})
}

// beforeChmod is a test seam: when set, it runs between tighten's decision and
// its chmod, so a test can swap the file in that window.
var beforeChmod func(name string)
