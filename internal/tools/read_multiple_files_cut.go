package tools

import (
	"fmt"
	"strings"

	"github.com/plumbkit/plumb/internal/answer"
)

// maxCutPathsNamed bounds how many cut files the aggregate notice names. The
// batch is at most 20 paths, but a notice that lists all of them is no longer
// one line to read.
const maxCutPathsNamed = 5

// fileCutInHeader reports whether one file's rendered read carries its own
// truncation banner. read_file puts the banner in the header block, the lines
// that follow its plumb-read line and end at the first blank one, so the scan
// stops there: file content that quotes the marker sits below the blank line,
// behind a line-number gutter, and must not count.
func fileCutInHeader(rest string) bool {
	for line := range strings.SplitSeq(rest, "\n") {
		if line == "" {
			return false
		}
		if strings.HasPrefix(line, truncationMarker) {
			return true
		}
	}
	return false
}

// batchCut describes a batch read in which some files were cut, or the zero Cut
// when none were. Every cut file already carries its own notice with the line
// that continues it; this one is the answer to "is anything missing from this
// whole response", which a reader would otherwise have to find by scanning every
// file's header for the marker.
func batchCut(files int, cut []string) answer.Cut {
	if len(cut) == 0 {
		return answer.Cut{}
	}
	named := cut
	more := ""
	if len(named) > maxCutPathsNamed {
		named, more = named[:maxCutPathsNamed], fmt.Sprintf(", and %d more", len(cut)-maxCutPathsNamed)
	}
	return answer.Cut{
		Unit: "files", Shown: files - len(cut), Total: files,
		Cause:  fmt.Sprintf("%d cut, shown in part only: %s%s", len(cut), strings.Join(named, ", "), more),
		Regrow: "read_file on each cut file, from the start_line its own notice names",
		Narrow: []string{"start_line", "end_line", "pattern"},
	}
}
