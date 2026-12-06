//go:build darwin || linux

package txlog

import (
	"fmt"
	"os"
	"syscall"
)

func fileIdentity(info os.FileInfo) string {
	if state, ok := info.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprintf("%d:%d", state.Dev, state.Ino)
	}
	return ""
}
