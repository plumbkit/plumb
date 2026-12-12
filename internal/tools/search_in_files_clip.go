package tools

import (
	"bytes"
	"fmt"
	"regexp"
	"unicode/utf8"
)

// search_in_files_clip.go keeps one very long line from spending a whole search.
//
// A match on a minified bundle, a generated file or a changelog bullet is
// thousands of characters, and the 200 KiB output budget (searchMaxOutputBytes)
// is spent in whole lines: a dozen such hits crowded the real ones out and cut the
// result for files that were never shown. A line over searchClipBytes is shown as
// a window of that size around the match, with an ellipsis on each cut side, and
// the response counts the lines it clipped. Lines at or under the threshold are
// untouched, so ordinary source reads exactly as it did.

// searchClipBytes is the longest a displayed line is left whole, and the size of
// the window kept around a match in one that is longer.
const searchClipBytes = 400

// searchLineMarkers prefix a displayed line: the matching line, then a context
// line, each after its right-aligned number (see searchDisplayLine).
const (
	searchHitMarker     = ":> "
	searchContextMarker = ":  "
)

// searchDisplayLine renders one line of a file's result as "  12:> text" (a match,
// marker searchHitMarker) or "  12:  text" (context), clipping text to a window
// around loc, the match's [start, end) offsets in data, or around its start when
// loc is nil. It adds one to *clipped when it cuts.
func searchDisplayLine(lineNo int, marker string, data []byte, loc []int, clipped *int) string {
	data = bytes.TrimRight(data, "\r")
	text := string(data)
	if len(data) > searchClipBytes {
		text = clipWindow(data, loc)
		*clipped++
	}
	return fmt.Sprintf("  %d%s%s", lineNo, marker, text)
}

// matchLoc locates re's first match in data, but only for a line long enough to be
// clipped: the common line is never searched twice.
func matchLoc(re *regexp.Regexp, data []byte) []int {
	if len(data) <= searchClipBytes {
		return nil
	}
	return re.FindIndex(data)
}

// clipWindow cuts data down to about searchClipBytes bytes, centred on loc when
// the match fits, starting at the match when it alone is longer than the window,
// and from the line's start when there is no match to keep in view (a context
// line). Cuts land on rune boundaries, and each cut side carries an ellipsis.
func clipWindow(data []byte, loc []int) string {
	start := 0
	if len(loc) == 2 {
		start = loc[0] - max(0, searchClipBytes-(loc[1]-loc[0]))/2
	}
	start = max(0, min(start, len(data)-searchClipBytes))
	end := min(len(data), start+searchClipBytes)
	for start < end && !utf8.RuneStart(data[start]) {
		start++
	}
	for end > start && end < len(data) && !utf8.RuneStart(data[end]) {
		end--
	}
	out := string(data[start:end])
	if start > 0 {
		out = "…" + out
	}
	if end < len(data) {
		out += "…"
	}
	return out
}

// clippedLinesNote says that a result clipped lines, and how to see one whole.
// "" when none were.
func clippedLinesNote(clipped int) string {
	if clipped == 0 {
		return ""
	}
	return fmt.Sprintf("\nNote: %d long line(s) clipped to ~%d bytes around the match (… marks a cut); read_file with start_line/end_line shows a line whole.",
		clipped, searchClipBytes)
}
