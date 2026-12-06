package txlog

import (
	"encoding/hex"
	"os"
	"time"

	"github.com/plumbkit/plumb/internal/history"
)

// WriteVersion identifies the staged file a transaction is about to publish.
// Atomic rename preserves its identity and modification time. A later write
// that reuses the inode and has the same timestamp and bytes is indistinguishable
// on filesystems with coarse modification times.
type WriteVersion struct {
	SHA      string    `json:"sha"`
	Mtime    time.Time `json:"mtime"`
	Identity string    `json:"identity,omitempty"`
}

func VersionOf(info os.FileInfo, sha string) WriteVersion {
	return WriteVersion{SHA: sha, Mtime: info.ModTime(), Identity: fileIdentity(info)}
}

// Match checks content and metadata together. An atomic replacement may land
// while we read, so compare the path's identity on both sides of the read.
func (v WriteVersion) Match(path string) (history.Side, bool, error) {
	before, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return history.Side{}, false, nil
	}
	if err != nil {
		return history.Side{}, false, err
	}
	if !before.Mode().IsRegular() {
		return history.Side{}, false, nil
	}
	side, err := history.SideFromFile(path)
	if err != nil || !side.Exists {
		return side, false, err
	}
	after, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return side, false, nil
	}
	if err != nil {
		return side, false, err
	}
	matches := os.SameFile(before, after) && before.ModTime().Equal(after.ModTime()) &&
		before.Size() == after.Size() && v.Mtime.Equal(after.ModTime()) &&
		v.Identity == fileIdentity(after) && v.SHA == hex.EncodeToString(side.SHA())
	return side, matches, nil
}
