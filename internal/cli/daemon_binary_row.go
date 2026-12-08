package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"
)

// binaryOnDiskRow is daemon_info's "binary on disk" row: whether the
// executable this daemon was started from has been replaced since (PLAN-601).
// After `make install` or a Homebrew upgrade the daemon keeps running the old
// code until `plumb restart`, and nothing said so: the only restart row was
// the config store's.
func (s *connSession) binaryOnDiskRow() string {
	return binaryOnDiskRowFor(os.Executable, statFileIdentity, s.daemonStartedAt)
}

// statFileIdentity stats path, following a symlink (a Homebrew bin/plumb
// link repointed at a new keg is a replacement), and returns its identity.
func statFileIdentity(path string) (fileIdentity, error) {
	info, err := os.Stat(path)
	if err != nil {
		return fileIdentity{}, err
	}
	return identityOf(info), nil
}

// binaryOnDiskRowFor decides the row from the executable's path and the inode
// change time of what is there now. The change time, not the modification
// time: an install that copies or renames a file into place, and a link
// repointed at a new keg, all leave a file whose change time is the moment it
// arrived, while a bottle's extracted binary keeps its build-time mtime. A
// change after the daemon started means the file there is not the one it
// runs. Anything that cannot be read says "unknown", never "unchanged".
//
// Known limits (review of PLAN-601):
//   - started is daemonStartedAt, taken after config load and lock setup, not
//     at exec: an install landing in that startup window reads "unchanged".
//   - Anything else that changes the inode (chmod, a new hard link, touch)
//     also moves the change time and reads as REPLACED.
//   - On Linux os.Executable is the resolved /proc/self/exe path, so a
//     repointed link that leaves the old target in place is not seen; on
//     darwin it is the invoked path, and the link is followed.
func binaryOnDiskRowFor(exe func() (string, error), stat func(string) (fileIdentity, error), started time.Time) string {
	path, err := exe()
	if err != nil {
		return fmt.Sprintf("unknown (cannot name this daemon's executable: %v)", err)
	}
	id, err := stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Sprintf("gone from %s since this daemon started — check the install, then run `plumb restart`", path)
	case err != nil:
		return fmt.Sprintf("unknown (%v)", err)
	case id.ctime == 0:
		return "unknown (this platform reports no change time)"
	}
	if changed := time.Unix(0, id.ctime); changed.After(started) {
		return fmt.Sprintf("REPLACED at %s, after this daemon started (%s) — run `plumb restart` to run the new build",
			changed.Format(time.RFC3339), path)
	}
	return "unchanged since this daemon started (" + path + ")"
}
