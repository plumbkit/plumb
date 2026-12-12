package config

import (
	"slices"

	"github.com/plumbkit/plumb/internal/paths"
)

// trust_spellings.go finds a trust record through any spelling of the directory
// it was recorded for.
//
// A record is keyed by the spelling `plumb trust` ran in: absolute and cleaned,
// symlinks left alone (canonRoot). One directory has more than one spelling. On
// macOS a temp directory is /var/... and /private/var/... alike, and a
// workspace reached through a symlink is its target. ProjectOf and
// nearestProjectAbove answer with the symlink-free spelling, so a grant recorded
// under the other one was not found, and a project trusted through a symlinked
// path silently stopped lending its [git] tiers to the workspaces below it. A
// lookup now matches a key on the canonical spelling of both sides.
//
// Reading never rewrites the file: a record stays under the spelling it was
// recorded with, and another spelling is only a way to find it. Writing keeps
// one record per directory (a grant replaces it in place and a revoke removes
// every spelling of it), because a revoke that left the other spelling's record
// behind would be found through it, and an old grant left behind would approve
// content the user has since replaced.

// trustSpellings returns the keys of m that name root's directory: root's own
// spelling first when it is recorded, then any other spelling of the same
// directory in lexical order, so the answer never depends on map order.
func trustSpellings(m map[string]trustRecord, root string) []string {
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

// grantFor reports whether root holds a record that match accepts, under any
// spelling of it, or else shares one through a linked worktree's repository
// (sharedWorktreeGrant). inheritedFrom names the other checkout in that case and
// is "" for root's own record.
func grantFor(m map[string]trustRecord, root string, match func(trustRecord) bool) (trusted bool, inheritedFrom string) {
	for _, key := range trustSpellings(m, root) {
		if match(m[key]) {
			return true, ""
		}
	}
	from := sharedWorktreeGrant(m, root, match)
	return from != "", from
}
