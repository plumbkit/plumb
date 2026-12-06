//go:build unix

package config

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A project config planted as a FIFO or as a symlink to /dev/zero, in a shared
// directory above a workspace, must neither hang the attach nor read without
// end (PR #740 review, SF1). The inheritance walk reads every such directory.
func TestProjectConfig_ANonRegularFileIsRefusedNotRead(t *testing.T) {
	plant := map[string]func(t *testing.T, path string){
		"fifo": func(t *testing.T, path string) {
			t.Helper()
			if err := syscall.Mkfifo(path, 0o644); err != nil {
				t.Skipf("mkfifo: %v", err)
			}
		},
		"symlink to /dev/zero": func(t *testing.T, path string) {
			t.Helper()
			if err := os.Symlink("/dev/zero", path); err != nil {
				t.Skipf("symlink: %v", err)
			}
		},
	}
	for name, plantAt := range plant {
		t.Run(name, func(t *testing.T) {
			tempTrustStore(t)
			shared := realTempDir(t)
			mkdir(t, filepath.Join(shared, ".plumb"))
			plantAt(t, ProjectConfigPath(shared))
			ws := mkdir(t, filepath.Join(shared, "wt"))

			done := make(chan GitConfig, 1)
			go func() {
				g, _ := loadGit(t, ws) // the workspace's own load: no config, nothing to fail
				done <- g
			}()
			select {
			case g := <-done:
				if g.AllowPush {
					t.Error("a planted non-regular ancestor config granted push")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("loading a workspace under a planted ancestor config hung")
			}
			if _, _, err := LoadProjectWithPolicy(Defaults(), shared); err == nil {
				t.Error("loading the planted config itself must fail, not succeed")
			}
		})
	}
}
