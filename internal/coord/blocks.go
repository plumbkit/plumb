package coord

import (
	"errors"
	"slices"
	"strings"

	"github.com/plumbkit/plumb/internal/minchange"
	"github.com/plumbkit/plumb/internal/textdiff"
)

func lineRange(e textdiff.Edit) LineRange { return LineRange{Start: e.At + 1, End: e.End()} }

var errForeignDiff = errors.New("coord: the diff does not apply to the pre-write content")

// diffEdits reads the hunks of a one-file unified diff, with or without its
// file headers, checking every context and removed line against old.
func diffEdits(old []string, unified string) ([]textdiff.Edit, error) {
	if !strings.HasPrefix(unified, "diff --git ") {
		// ParseUnifiedDiff starts a file only at this line. Skip any ---/+++ pair
		// too: it names the file the caller already named.
		if i := strings.Index(unified, "@@ "); i >= 0 {
			unified = "diff --git a/f b/f\n" + unified[i:]
		}
	}
	files := minchange.ParseUnifiedDiff(unified).Files
	if len(files) != 1 || len(files[0].Hunks) == 0 {
		if unified == "" {
			return nil, nil
		}
		return nil, errForeignDiff
	}
	s := hunkScript{old: old}
	for _, h := range files[0].Hunks {
		if !s.hunk(h) {
			return nil, errForeignDiff
		}
	}
	return textdiff.Edits(s.out), nil
}

// hunkScript turns hunks into the edit script they are part of. at is the 0-based index
// of the next line of old.
type hunkScript struct {
	old []string
	at  int
	out textdiff.Script
}

// hunk adds one hunk, reporting false when it is not a hunk of old: out of order, past
// the end, or naming a line old does not hold there.
func (s *hunkScript) hunk(h minchange.Hunk) bool {
	start := h.OldStart - 1
	if h.OldCount == 0 && len(s.old) > 0 {
		start = h.OldStart // git numbers a pure insertion by the line before it
	}
	if start < s.at || start > len(s.old) {
		return false
	}
	for ; s.at < start; s.at++ {
		s.add(textdiff.Equal, s.old[s.at])
	}
	for _, l := range h.Lines {
		if l.Kind == minchange.Added {
			s.add(textdiff.Insert, l.Text)
			continue
		}
		if s.at >= len(s.old) || s.old[s.at] != l.Text {
			return false
		}
		op := textdiff.Equal
		if l.Kind == minchange.Removed {
			op = textdiff.Delete
		}
		s.add(op, l.Text)
		s.at++
	}
	return true
}

func (s *hunkScript) add(op textdiff.Op, line string) {
	s.out = append(s.out, textdiff.Line{Op: op, Text: line})
}

// settle picks where a pure insertion or deletion happened. A line diff is often
// ambiguous: adding a function after another can equally be read as adding it
// before that function's closing brace. Of the placements that produce the same
// file, take the one that touches the fewest symbols, so the ambiguity never
// names a function nobody had to change.
func settle(b textdiff.Edit, old []string, spans spanSet) textdiff.Edit {
	if !b.Pure() {
		return b
	}
	best, cost := b, spans.cost(b)
	for _, step := range []func(textdiff.Edit, []string) (textdiff.Edit, bool){textdiff.Edit.SlideUp, textdiff.Edit.SlideDown} {
		for next, ok := step(b, old); ok && cost > 0; next, ok = step(next, old) {
			if c := spans.cost(next); c < cost {
				best, cost = next, c
			}
		}
	}
	return best
}

// cost counts the symbols an edit touches.
func (s spanSet) cost(b textdiff.Edit) int {
	return len(slices.DeleteFunc(s.touched(b), func(n string) bool { return n == "" }))
}
