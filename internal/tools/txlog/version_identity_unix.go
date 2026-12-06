//go:build darwin || linux

package txlog

import (
	"os"
	"strconv"
	"syscall"
)

// The target path locates the mounted volume. Device numbers can change on
// remount or reboot, so persist the inode without st_dev.
func fileIdentity(info os.FileInfo) string {
	if state, ok := info.Sys().(*syscall.Stat_t); ok {
		return strconv.FormatUint(state.Ino, 10)
	}
	return ""
}
