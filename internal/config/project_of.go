package config

import (
	"os"
	"path/filepath"

	"github.com/plumbkit/plumb/internal/paths"
)

// ProjectOf returns the closest directory at or above dir that holds a
// .plumb/config.toml, the project a file in dir belongs to, or "" when none
// does. The walk stops below the home directory and the filesystem root: a
// config there is a machine-wide one in the wrong place, not a project.
// nearestProjectAbove is this walk from a workspace's parent.
//
// The walk starts from dir's symlink-free spelling (paths.Canonical), so a
// directory reached through a symlink belongs to the project around its target,
// not the one around the link: a link in an outer project that points into a
// nested strict project resolves to the nested one, whose strict mode then
// applies. The home directory is canonicalised the same way, so the bound holds
// when HOME is itself reached through a symlink. The result is the canonical
// spelling of the project root.
func ProjectOf(dir string) string {
	if dir == "" {
		return ""
	}
	home := ""
	if h, err := os.UserHomeDir(); err == nil {
		home = paths.Canonical(canonRoot(h))
	}
	for d := paths.Canonical(canonRoot(dir)); d != home && filepath.Dir(d) != d; d = filepath.Dir(d) {
		if fileExists(ProjectConfigPath(d)) {
			return d
		}
	}
	return ""
}
