package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"
)

// daemonBoot is what the daemon records about its own start and hands to
// every connection: the start time (the txlog cutoff, see
// connSession.daemonStartedAt) and the executable as exec loaded it.
type daemonBoot struct {
	startedAt time.Time
	exe       exeSnapshot
}

// exeSnapshot is the daemon's executable as it was at exec: its path and the
// identity of the file there, taken first thing in runDaemon (PLAN-609). The
// "binary on disk" row compares what is at that path now against it.
type exeSnapshot struct {
	path string
	id   fileIdentity
	err  error // naming or statting the executable failed at start
}

// snapshotExecutable takes the snapshot. It runs before the launch locks and
// config load, so an install landing while the daemon starts up is caught:
// what it records is the file exec loaded, unless a replacement lands in the
// window before it runs: Go runtime start-up and command-line parsing, which
// then reads "unchanged".
func snapshotExecutable(exe func() (string, error), stat func(string) (fileIdentity, error)) exeSnapshot {
	path, err := exe()
	if err != nil {
		return exeSnapshot{err: fmt.Errorf("cannot name this daemon's executable: %w", err)}
	}
	id, err := stat(path)
	return exeSnapshot{path: path, id: id, err: err}
}

// binaryOnDiskRow is daemon_info's "binary on disk" row: whether the
// executable this daemon was started from has been replaced since (PLAN-601).
// After `make install` or a Homebrew upgrade the daemon keeps running the old
// code until `plumb restart`, and nothing said so: the only restart row was
// the config store's.
func (s *connSession) binaryOnDiskRow() string {
	return binaryOnDiskRowFor(s.exeAtStart, statFileIdentity)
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

// binaryOnDiskRowFor decides the row by comparing the file at the exec-time
// path now with the snapshot of it taken at exec: device, inode and change
// time. An install that renames a file into place gives a new inode; one that
// copies over the old file, and a link repointed at a new keg, change the
// change time (a bottle's extracted binary keeps its build-time mtime, so the
// modification time would miss it). Comparing identities needs no clock, so
// the old startup window (an install between exec and the start time read
// "unchanged") is gone. Anything that cannot be read says "unknown", never
// "unchanged".
//
// Known limits:
//   - Anything else that changes the inode (chmod, a new hard link, touch)
//     also moves the change time and reads as REPLACED.
//   - On Linux os.Executable is the resolved /proc/self/exe path, so a
//     repointed link that leaves the old target in place is not seen; on
//     darwin it is the invoked path, and the link is followed.
func binaryOnDiskRowFor(snap exeSnapshot, stat func(string) (fileIdentity, error)) string {
	if snap.err != nil {
		return fmt.Sprintf("unknown (at start: %v)", snap.err)
	}
	if snap.path == "" {
		// The zero snapshot: handleConn never handed this session the one
		// runDaemon took. Saying "this platform reports no file identity"
		// would blame the platform for plumb's own wiring.
		return "unknown (no start-up snapshot reached this session)"
	}
	if !snap.id.known() || snap.id.ctime == 0 {
		return "unknown (this platform reports no file identity)"
	}
	id, err := stat(snap.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Sprintf("gone from %s since this daemon started — check the install, then run `plumb restart`", snap.path)
	case err != nil:
		return fmt.Sprintf("unknown (%v)", err)
	case id == snap.id:
		return "unchanged since this daemon started (" + snap.path + ")"
	}
	return fmt.Sprintf("REPLACED at %s, after this daemon started (%s) — run `plumb restart` to run the new build",
		time.Unix(0, id.ctime).Format(time.RFC3339), snap.path)
}
