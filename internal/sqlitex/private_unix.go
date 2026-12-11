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
// A deliberately group-shared location (see sharedMode) is treated as such: a
// group-shared directory, or an existing group-writable database in any
// directory. There a NEW database is created for the group with SharedFilePerm,
// and the directory, the database and its sidecars KEEP their group bits, since
// the group is meant to open them, but lose their bits for other users: group
// sharing justifies group access, never access for every user. That is logged
// once, at Info. Either way a file plumb creates gets an explicit mode: the umask
// never decides it.
func makePrivate(path string, privateDir bool) {
	dir := filepath.Dir(path)
	shared := groupShared(dir) || groupShared(path)
	if shared {
		logSharedOnce(dir)
	}
	if privateDir {
		tighten(dir, DirPerm, shared)
	}
	create := FilePerm
	if shared {
		create = SharedFilePerm
	}
	createWithMode(path, create)
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		tighten(name, FilePerm, shared)
	}
}

// createWithMode creates path, when it does not exist yet, with exactly mode:
// O_EXCL so an existing file (or a symlink planted at path) is never opened,
// and an fchmod after the create because the umask may have removed bits mode
// grants (0660 under a 022 umask would otherwise be 0640). SQLite gives the
// -wal and -shm sidecars the main file's mode, so they follow.
func createWithMode(path string, mode fs.FileMode) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return
	}
	_ = f.Chmod(mode)
	_ = f.Close()
}

// tighten clears the permission bits of name that perm does not grant, when
// name is a regular file or directory owned by the current user. With
// keepGroup, or for a name that is itself group-shared, its group bits are kept
// (see tightenedMode).
//
// It opens name with O_NOFOLLOW and decides and changes the mode on that
// descriptor alone. A check by path followed by a chmod by path is a race: a
// user who can write the directory (a shared project's .plumb/) could swap the
// file for a symlink in between and have the chmod land on the link's target,
// a file of the victim's. O_NONBLOCK keeps a FIFO planted at name from
// blocking the open.
func tighten(name string, perm fs.FileMode, keepGroup bool) {
	f, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return // a symlink (ELOOP), absent, or unreadable: leave it as it is
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return
	}
	mode, change := tightenedMode(info, os.Getuid(), perm, keepGroup)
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
// regular file or a directory uid owns that grants a bit perm does not is
// changed, and only by removing bits. On the shared path (keepGroup, or a file
// that is itself group-shared) the file's own group bits are added to perm, so
// only the bits for other users go, and a setgid bit is kept.
func tightenedMode(info fs.FileInfo, uid int, perm fs.FileMode, keepGroup bool) (fs.FileMode, bool) {
	m := info.Mode()
	if !m.IsRegular() && !m.IsDir() {
		return 0, false
	}
	if !ownedBy(info, uid) {
		return 0, false
	}
	cur := m.Perm()
	if keepGroup || sharedMode(m) {
		perm |= cur & 0o070
	}
	if cur&^perm == 0 {
		return 0, false
	}
	return cur&perm | m&fs.ModeSetgid, true
}

// ownedBy reports whether info describes a file uid owns.
func ownedBy(info fs.FileInfo, uid int) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == uid
}

// sharedMode reports a mode that says a GROUP is meant to write here:
// group-writable, or setgid (new files inherit the group). A world-writable or
// sticky location (/tmp is 1777, so group-writable too) says nothing of the
// sort: anyone may write there, so a database in it is made private as usual.
func sharedMode(m fs.FileMode) bool {
	if m.Perm()&0o002 != 0 || m&fs.ModeSticky != 0 {
		return false
	}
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
		slog.Info("sqlitex: database location is group-shared (group-writable or setgid); keeping its group access and removing access for other users",
			"dir", dir)
	})
}

// beforeChmod is a test seam: when set, it runs between tighten's decision and
// its chmod, so a test can swap the file in that window.
var beforeChmod func(name string)
