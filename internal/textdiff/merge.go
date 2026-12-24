package textdiff

import (
	"slices"
	"strings"
)

// Merge applies the changes from base to ours and from base to theirs together. It is
// exact to the byte, line terminators included.
//
// Two changes clash when they share a line or a boundary: with no unchanged line between
// them their order is a guess. They also clash when one can be read at several places
// (see Edit.Pure) and which one is meant makes a difference. A change both sides made is
// taken once, unless it too can be read at several places: two agents that each remove
// one of five blank lines may have meant two.
//
// clashes holds the 1-based line of ours at which each clash starts, and merged is ""
// unless it is empty.
func Merge(base, ours, theirs string) (merged string, clashes []int) {
	old := splitKeepEOL(base)
	a, b := placedEdits(old, splitKeepEOL(ours)), placedEdits(old, splitKeepEOL(theirs))
	shift := 0 // how far ours has moved against base
	for _, e := range a {
		if slices.ContainsFunc(b, e.clashes) {
			clashes = append(clashes, e.At+shift+1)
		}
		shift += len(e.Ins) - e.Del
	}
	if len(clashes) > 0 {
		return "", clashes
	}
	var out []string
	pos := 0
	for len(a) > 0 || len(b) > 0 {
		var next placedEdit
		switch {
		case len(b) == 0 || (len(a) > 0 && a[0].At < b[0].At):
			next, a = a[0], a[1:]
		case len(a) == 0 || b[0].At < a[0].At:
			next, b = b[0], b[1:]
		default: // no clash, so the two are the same
			next, a, b = a[0], a[1:], b[1:]
		}
		out = append(append(out, old[pos:next.At]...), next.Ins...)
		pos = next.End()
	}
	return strings.Join(append(out, old[pos:]...), ""), nil
}

// placedEdit is an edit with the highest place it can be read at. Compute reads it at the
// lowest, so a change both sides made is found at the same place in both.
type placedEdit struct {
	Edit
	top int
}

func (e placedEdit) clashes(o placedEdit) bool {
	if e.At == o.At && e.Del == o.Del && slices.Equal(e.Ins, o.Ins) {
		return e.top != e.At
	}
	touch := e.At <= o.End() && o.At <= e.End()
	if e.Del == 0 && o.Del == 0 { // which of two insertions comes first is always a guess
		touch = e.top <= o.At && o.top <= e.At
	}
	return touch || (e.top < o.End() && o.top < e.End())
}

// placedEdits is the edits from old to lines.
func placedEdits(old, lines []string) []placedEdit {
	edits := Edits(Compute(old, lines))
	out := make([]placedEdit, len(edits))
	for i, e := range edits {
		top := e
		for ok := e.Pure(); ok; {
			top, ok = top.SlideUp(old)
		}
		out[i] = placedEdit{Edit: e, top: top.At}
	}
	return out
}
