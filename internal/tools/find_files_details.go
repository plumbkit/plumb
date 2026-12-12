package tools

// find_files_details.go holds find_files' entry model, ordering, and the two
// output renderings. The detailed one is list_directory's, carried over intact
// when that tool was folded into find_files: a [FILE]/[DIR]/[LINK] marker, a
// size column, a modified column, and a directory/file tally.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/answer"
	"github.com/plumbkit/plumb/internal/textfmt"
)

// findFileHit is one entry find_files matched. The stat-derived fields are
// filled in only when the call needs them (include_details, or a size/modified
// sort) — an extra lstat per hit is not worth paying for a plain path list.
type findFileHit struct {
	rel      string
	isDir    bool
	symlink  bool
	target   string // symlink target, raw as stored; empty for non-links
	size     int64
	modified int64 // UnixNano
}

// newFindFileHit builds a hit, stat-ing the entry only when stat is true. A
// failed stat leaves the zero values rather than dropping the entry: the path
// is still a true result, only its metadata is unavailable.
func newFindFileHit(path, rel string, d fs.DirEntry, isDir, stat bool) findFileHit {
	h := findFileHit{rel: rel, isDir: isDir}
	if !stat {
		return h
	}
	if fi, err := d.Info(); err == nil {
		// A directory's stat size is its inode's own bookkeeping, not the size of
		// anything the caller can see: the detailed rendering leaves the column
		// blank for a directory, so ranking one by it would order the list by a
		// number that is never shown. Zero keeps directories in walk order among
		// themselves under sort_by="size".
		if !isDir {
			h.size = fi.Size()
		}
		h.modified = fi.ModTime().UnixNano()
	}
	if d.Type()&os.ModeSymlink != 0 {
		h.symlink = true
		if tgt, err := os.Readlink(path); err == nil {
			h.target = tgt
		}
	}
	return h
}

// sortFindFileHits orders the flat result list. The orders are list_directory's
// — directories first for name and size, newest first for modified — applied to
// the whole, possibly recursive, result set rather than to one directory level.
// Under the default type ("file") no directory is ever in the list, so the
// dirs-first rule only fires for a caller who explicitly asked for them.
func sortFindFileHits(hits []findFileHit, sortBy string) {
	switch sortBy {
	case "size":
		sort.SliceStable(hits, func(i, j int) bool {
			if hits[i].isDir != hits[j].isDir {
				return hits[i].isDir
			}
			return hits[i].size > hits[j].size
		})
	case "modified":
		sort.SliceStable(hits, func(i, j int) bool {
			return hits[i].modified > hits[j].modified
		})
	default: // "name"
		sort.SliceStable(hits, func(i, j int) bool {
			if hits[i].isDir != hits[j].isDir {
				return hits[i].isDir
			}
			return hits[i].rel < hits[j].rel
		})
	}
}

// formatFindFilesOutput renders a non-empty result set: a bare relative-path
// list by default, or the detailed table when include_details is set.
func formatFindFilesOutput(hits []findFileHit, a findFilesArgs, root string, truncated bool, why findFilesWhy, walkErr error) string {
	var sb strings.Builder
	if a.IncludeDetails {
		writeFindFilesDetailRows(&sb, hits, root)
	} else {
		for _, h := range hits {
			sb.WriteString(h.rel)
			sb.WriteByte('\n')
		}
	}
	writeFindFilesSummary(&sb, a, hits, truncated, walkErr)
	// A capped file listing reads as "these are the files", which is the one
	// conclusion it does not support. Say so before the list, not after it.
	var cut answer.Cut
	if truncated {
		cut = findFilesCut(hits, a, why)
	}
	return withTruncationBanner(sb.String(), cut)
}

// findFilesWhy is what the notice needs to know beyond "the list is short".
type findFilesWhy struct {
	// scanCapped: a size or modified ranking whose walk stopped at the scan cap.
	scanCapped bool
	// rankedOf is how many matches a finished ranking chose among before max_results
	// kept the first few; zero when the walk stopped first or nothing was ranked.
	rankedOf int
	// walkErr is why a ranking's walk ended before the tree did (its deadline, or an
	// error), and reached how many matches it had collected by then; both are
	// zero unless max_results then trimmed the ranking of those.
	walkErr error
	reached int
}

// findFilesWhyOf decides what a short list was cut from, from what the walk reported
// before the list is trimmed to max_results and the walk's own stop is forgotten: a
// ranking whose walk stopped did so at the scan cap, not at max_results, and ranked
// only the matches it reached; one whose walk finished ranked every match, and
// max_results kept the first few. A walk that ended on its deadline or an error
// found only some matches: a ranking of those says so, and does not claim to have
// ranked the tree. matches is how many the walk collected.
func findFilesWhyOf(a findFilesArgs, stopped bool, walkErr error, matches int) findFilesWhy {
	if stopped {
		return findFilesWhy{scanCapped: a.ranked() && a.MaxResults <= findFilesSortScanCap}
	}
	if matches <= a.MaxResults {
		return findFilesWhy{}
	}
	if walkErr != nil {
		if !a.ranked() {
			return findFilesWhy{}
		}
		return findFilesWhy{walkErr: walkErr, reached: matches}
	}
	return findFilesWhy{rankedOf: matches}
}

// walkEndedPhrase says how a walk ended early, in the words the summary line uses.
func walkEndedPhrase(walkErr error) string {
	if errors.Is(walkErr, context.DeadlineExceeded) {
		return fmt.Sprintf("timed out after %s", findFilesDefaultDeadline)
	}
	return fmt.Sprintf("stopped on %v", walkErr)
}

// findFilesCut is the notice for a short list. Four different things shorten one,
// and each has its own cause and its own way on: a name-ordered walk that stopped at
// max_results; a ranking whose walk stopped at the scan cap, so the order is the
// order of the first matches reached; a ranking whose walk ended on its deadline,
// so the order is that of what it reached; and a ranking that saw every match and
// kept only max_results of them.
func findFilesCut(hits []findFileHit, a findFilesArgs, why findFilesWhy) answer.Cut {
	cut := answer.Cut{
		Unit: "results", Shown: len(hits), Total: len(hits), TotalIsFloor: true,
		Cause:  fmt.Sprintf("the walk stopped at max_results=%d", a.MaxResults),
		Regrow: "max_results=N", Narrow: []string{"pattern", "max_depth", "path"},
	}
	switch {
	case why.scanCapped:
		// max_results cannot help here, and the order is the thing in doubt: the walk
		// gave up after findFilesSortScanCap matches, so "largest first" is the largest
		// of those, not of the tree.
		cut.Total = findFilesSortScanCap
		cut.Cause = fmt.Sprintf("sort_by=%s ranked only the first %d matches the walk found, then it stopped", a.SortBy, findFilesSortScanCap)
		cut.Regrow = "a narrower pattern or path"
	case why.walkErr != nil:
		// The walk ended on its deadline, or an error, with only some of the tree read,
		// and max_results then kept the first few of those: the matches reached are a
		// floor, not the total, and the order is the order of what was reached.
		cut.Total = why.reached
		cut.Cause = fmt.Sprintf("the walk %s, so sort_by=%s ranked only the %d matches it reached", walkEndedPhrase(why.walkErr), a.SortBy, why.reached)
		cut.Regrow = "a narrower pattern or path"
	case why.rankedOf > 0:
		// The walk did not stop: every match was found and ranked, and the list is the
		// top of that ranking, so the total is known and nothing about the order is.
		cut.Total, cut.TotalIsFloor = why.rankedOf, false
		cut.Cause = fmt.Sprintf("sort_by=%s ranked all %d matches and max_results=%d kept the first %d", a.SortBy, why.rankedOf, a.MaxResults, a.MaxResults)
	}
	return cut
}

func writeFindFilesDetailRows(sb *strings.Builder, hits []findFileHit, root string) {
	fmt.Fprintf(sb, "%s\n\n", root)
	for _, h := range hits {
		mt := time.Unix(0, h.modified).Format("2006-01-02 15:04")
		name := h.rel
		if h.symlink && h.target != "" {
			name = h.rel + " -> " + h.target
		}
		switch {
		case h.symlink:
			fmt.Fprintf(sb, "[LINK] %-40s  %12s  %s\n", name, "", mt)
		case h.isDir:
			fmt.Fprintf(sb, "[DIR]  %-40s  %12s  %s\n", name, "", mt)
		default:
			fmt.Fprintf(sb, "[FILE] %-40s  %12s  %s\n", name, textfmt.HumanBytes(h.size), mt)
		}
	}
}

func writeFindFilesSummary(sb *strings.Builder, a findFilesArgs, hits []findFileHit, truncated bool, walkErr error) {
	count := findFilesCountLabel(a, hits)
	switch {
	case truncated:
		// The tally leads here too: a truncation note ALONE loses the one number
		// every other branch reports, and a detailed listing would lose its
		// directory/file split entirely.
		fmt.Fprintf(sb, "\n%s (truncated at %d result%s — use a more specific pattern or set max_depth)",
			count, a.MaxResults, textfmt.Plural(a.MaxResults, "", "s"))
	case errors.Is(walkErr, context.DeadlineExceeded):
		fmt.Fprintf(sb, "\n%s (partial — walk timed out after %s; narrow with path or max_depth)", count, findFilesDefaultDeadline)
	case walkErr != nil:
		fmt.Fprintf(sb, "\n%s (partial — walk stopped: %v)", count, walkErr)
	default:
		fmt.Fprintf(sb, "\n%s", count)
	}
}

// findFilesCountLabel is "N result(s)" for the plain list and list_directory's
// "N directories, M files" tally for the detailed one. A symlink counts as
// neither, exactly as list_directory counted it.
func findFilesCountLabel(a findFilesArgs, hits []findFileHit) string {
	if !a.IncludeDetails {
		return fmt.Sprintf("%d result(s)", len(hits))
	}
	dirs, files := 0, 0
	for _, h := range hits {
		switch {
		case h.symlink: // counted as neither
		case h.isDir:
			dirs++
		default:
			files++
		}
	}
	return fmt.Sprintf("%d director%s, %d file%s",
		dirs, textfmt.Plural(dirs, "y", "ies"),
		files, textfmt.Plural(files, "", "s"),
	)
}
