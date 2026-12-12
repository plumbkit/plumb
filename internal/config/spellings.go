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
// A spelling can also change what it names. A symlink pointed somewhere else
// names a directory that was never granted, and a grant that followed it would
// lend what the user approved for one directory to another. So a record also
// carries the directory its spelling named when it was written (Target), and a
// lookup ignores a record whose spelling names a different directory now: the
// grant belongs to the directory it was made for, and follows neither the link nor
// the old target. The record is ignored and not removed, so pointing the link back
// restores it, and a revoke through the directory it was granted for, or through
// the spelling it was recorded under, still removes it.
//
// A record written before targets were remembered has none to compare, and is
// judged as it always was, by where its spelling points now. Writing a record
// stamps its target, so a store fixes itself as it is used; until then a legacy
// record that is a symlink still follows it.
//
// Reading never rewrites the file: a record stays under the spelling it was
// recorded with, and another spelling is only a way to find it. Writing keeps one
// record per directory (a write replaces it in place and a removal deletes every
// spelling of it), because a removal that left the other spelling's record behind
// would be found through it again.

// spelled is a record keyed by a directory's spelling that remembers the
// directory that spelling named when the record was written.
type spelled interface {
	// pointedAt is that directory, symlink-free, or "" for a record written before
	// it was remembered.
	pointedAt() string
}

// lookup is what a store keyed by spellings finds for one directory.
type lookup struct {
	own string // root's own spelling (canonRoot)
	dir string // the directory, symlink-free: what a stamped record's target is
	// found is the keys a lookup of the directory finds: root's own spelling first
	// when it is recorded and still names the directory, then any other spelling of
	// it in lexical order, so the answer never depends on map order.
	found []string
	// held is found plus the keys a write must also remove: root's own spelling
	// when it is recorded but names another directory now, and any record granted
	// for this directory whose spelling points elsewhere now. A lookup ignores
	// those; a revoke that left them would see them granted again when the spelling
	// is pointed back.
	held []string
}

// lookupOf finds root's directory in m.
//
// Cost: a key that remembers a target other than root's directory is skipped
// without touching the filesystem, so a store of records written since targets
// were remembered costs one resolution for root and one per record that is for
// root's directory. Only a legacy record, which has no target to compare, is
// resolved on every lookup (measured in BenchmarkLookupOf). A cheaper test on the
// spelling alone, such as a shared basename, would miss a link that is named
// differently from its target.
func lookupOf[V spelled](m map[string]V, root string) lookup {
	own := canonRoot(root)
	lk := lookup{own: own, dir: paths.Canonical(own)}
	var others, stale []string
	ownFound, ownStale := false, false
	for key, rec := range m {
		switch {
		case lk.finds(key, rec.pointedAt()):
			if key == own {
				ownFound = true
			} else {
				others = append(others, key)
			}
		case key == own:
			ownStale = true
		case rec.pointedAt() == lk.dir:
			stale = append(stale, key)
		}
	}
	slices.Sort(others)
	slices.Sort(stale)
	if ownFound {
		lk.found = append(lk.found, own)
	}
	lk.found = append(lk.found, others...)
	lk.held = slices.Clone(lk.found)
	if ownStale {
		lk.held = append(lk.held, own)
	}
	lk.held = append(lk.held, stale...)
	return lk
}

// finds reports whether a record keyed key, which remembers target, is for this
// directory: its spelling names the directory now and, when the record remembers
// one, named it when it was written.
func (lk lookup) finds(key, target string) bool {
	if retargeted(target, lk.dir) {
		return false
	}
	return key == lk.own || paths.Canonical(key) == lk.dir
}

// retargeted reports whether a record that remembers target, keyed by a spelling
// that names dir now, was written for another directory: the spelling has been
// pointed elsewhere since. A record that remembers none is never retargeted, so
// it is judged as it always was. The one test serves the lookup above and every
// other place that reads a record's key off the disk (trust_worktree.go), so no
// reader follows a link a record was not made for.
func retargeted(target, dir string) bool {
	return target != "" && target != dir
}

// key is the key a write to the directory's record uses: the spelling it is
// already recorded under, so an existing record is changed in place, or root's own
// when there is none.
func (lk lookup) key() string {
	if len(lk.found) > 0 {
		return lk.found[0]
	}
	return lk.own
}
