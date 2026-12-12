package config

// trust_spellings.go is the trust store's half of finding a record through any
// spelling of its directory; the lookup itself is shared with the other stores
// that key by directory (spellings.go). A grant is bound to content as well as to
// the directory, so another spelling borrows nothing but the directory's own
// grant: a changed config, a different directory, or a spelling that has since
// been pointed at one, is still refused.

// grantFor reports whether root holds a record that match accepts, under any
// spelling of it, or else shares one through a linked worktree's repository
// (sharedWorktreeGrant). inheritedFrom names the other checkout in that case and
// is "" for root's own record.
func grantFor(m map[string]trustRecord, root string, match func(trustRecord) bool) (trusted bool, inheritedFrom string) {
	for _, key := range lookupOf(m, root).found {
		if match(m[key]) {
			return true, ""
		}
	}
	from := sharedWorktreeGrant(m, root, match)
	return from != "", from
}
