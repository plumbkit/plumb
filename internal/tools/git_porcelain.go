package tools

import "strings"

// porcelainEntry is one record of `git status --porcelain=v1 -z`.
type porcelainEntry struct {
	// xy is the two status characters: the index state, then the work-tree state.
	xy string
	// path is the file as git spells it, relative to the repository root, with its
	// bytes exactly as stored: -z never C-quotes a name, so a space, a quote, a
	// newline or a non-ASCII character arrives as itself.
	path string
}

// untracked reports whether the entry is an untracked file ("??").
func (e porcelainEntry) untracked() bool { return e.xy == "??" }

// parsePorcelainZ reads the output of `git status --porcelain=v1 -z`: records
// separated by NUL, each "XY path". A rename or copy is followed by one more
// record that is the source path alone, with no status code, and it belongs to
// the entry before it: read as an entry of its own it would lose its first three
// characters and name a file that is not there, or swallow the next real entry.
// Git writes R or C in either column (a rename staged in the index, or one found
// in the work tree), so both are checked.
//
// The one parser serves every caller that reads status: it is the only reading
// that cannot be fooled by a name git would otherwise quote. A malformed or empty
// record is skipped.
func parsePorcelainZ(out []byte) []porcelainEntry {
	records := strings.Split(string(out), "\x00")
	entries := make([]porcelainEntry, 0, len(records))
	for i := 0; i < len(records); i++ {
		rec := records[i]
		if len(rec) < 4 || rec[2] != ' ' {
			continue
		}
		entry := porcelainEntry{xy: rec[:2], path: rec[3:]}
		if strings.ContainsAny(entry.xy, "RC") {
			i++ // the rename or copy source, which is not an entry
		}
		entries = append(entries, entry)
	}
	return entries
}
