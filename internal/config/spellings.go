package config

import (
	"slices"

	"github.com/plumbkit/plumb/internal/paths"
)

// spellings.go finds a record through any spelling of the directory it was
// recorded for. It serves every store that keys a record by a workspace or project
// directory (TrustStore, WorkspaceRootsStore).
//
// A record is keyed by the spelling it was written under: absolute and cleaned,
// symlinks left alone (canonRoot). One directory has more than one spelling. On
// macOS a temp directory is /var/... and /private/var/... alike, and a
// workspace reached through a symlink is its target. ProjectOf and
// nearestProjectAbove answer with the symlink-free spelling, and a session is
// pinned to whichever spelling its client reported, so a record written under
// the other one was not found: a project trusted through a symlinked path
// silently stopped lending its [git] tiers to the workspaces below it, and a
// folder granted to a workspace stopped being granted when it was attached by
// another name. A lookup now matches a key on the canonical spelling of both
// sides.
//
// Reading never rewrites the file: a record stays under the spelling it was
// recorded with, and another spelling is only a way to find it. Writing keeps one
// record per directory (a write replaces it in place and a removal deletes every
// spelling of it), because a removal that left the other spelling's record behind
// would be found through it again.

// spellingsOf returns the keys of m that name root's directory: root's own
// spelling first when it is recorded, then any other spelling of the same
// directory in lexical order, so the answer never depends on map order.
func spellingsOf[V any](m map[string]V, root string) []string {
	own := canonRoot(root)
	var spellings []string
	if _, ok := m[own]; ok {
		spellings = append(spellings, own)
	}
	if len(spellings) == len(m) {
		return spellings
	}
	want := paths.Canonical(own)
	var others []string
	for key := range m {
		if key != own && paths.Canonical(key) == want {
			others = append(others, key)
		}
	}
	slices.Sort(others)
	return append(spellings, others...)
}

// recordKey is the key a write to root's record uses: the spelling it is already
// recorded under, so an existing record is changed in place, or root's own when
// there is none.
func recordKey(spellings []string, root string) string {
	if len(spellings) > 0 {
		return spellings[0]
	}
	return canonRoot(root)
}
