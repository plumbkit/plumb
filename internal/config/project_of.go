package config

import (
	"os"
	"path/filepath"
)

// ProjectOf returns the closest directory at or above dir that holds a
// .plumb/config.toml, the project a file in dir belongs to, or "" when none
// does. As nearestProjectAbove, the walk stops below the home directory and the
// filesystem root: a config there is a machine-wide one in the wrong place, not
// a project.
func ProjectOf(dir string) string {
	if dir == "" {
		return ""
	}
	home := ""
	if h, err := os.UserHomeDir(); err == nil {
		home = canonRoot(h)
	}
	for d := canonRoot(dir); d != home && filepath.Dir(d) != d; d = filepath.Dir(d) {
		if fileExists(ProjectConfigPath(d)) {
			return d
		}
	}
	return ""
}
