//go:build unix

package sqlitex

import (
	"io/fs"
	"os"
	"path/filepath"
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
func makePrivate(path string, privateDir bool) {
	if privateDir {
		tighten(filepath.Dir(path), DirPerm)
	}
	if f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, FilePerm); err == nil {
		_ = f.Close()
	}
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		tighten(name, FilePerm)
	}
}

// tighten clears the permission bits of name that perm does not grant, when
// name is a regular file or directory owned by the current user. Lstat, so a
// symlink is never followed: chmod would change its target, which plumb may
// not own and did not create.
func tighten(name string, perm fs.FileMode) {
	info, err := os.Lstat(name)
	if err != nil || (!info.Mode().IsRegular() && !info.IsDir()) {
		return
	}
	if !ownedByMe(info) {
		return
	}
	cur := info.Mode().Perm()
	if cur&^perm == 0 {
		return
	}
	_ = os.Chmod(name, cur&perm) // best effort: a failure leaves the mode as it was
}

// ownedByMe reports whether info describes a file the current user owns.
func ownedByMe(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}
