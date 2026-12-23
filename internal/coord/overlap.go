package coord

import "slices"

// Verdict is how two changes to the same tree relate.
type Verdict int

const (
	// Unknown: there is no common ground to compare them on.
	Unknown Verdict = iota
	// Disjoint: no symbol in common; for a degraded pair, no line in common.
	Disjoint
	// Same: a symbol in common; for a degraded pair, a line in common.
	Same
)

// Overlap compares two changes. Symbol names are stable across versions of a
// file, so two symbol-level results compare by selector whatever bytes each was
// mapped on; file scope never counts, since two edits outside every symbol have
// nothing to say about each other. When either side is degraded only line
// numbers are left, and those compare only over the same pre-write bytes.
func Overlap(a, b Result) Verdict {
	switch {
	case a.Path != b.Path:
		return Disjoint
	case a.Degraded == "" && b.Degraded == "":
		return verdict(slices.ContainsFunc(a.Selectors, func(s string) bool {
			return s != FileScope(a.Path) && slices.Contains(b.Selectors, s)
		}))
	case a.PreSHA == "" || a.PreSHA != b.PreSHA:
		return Unknown
	}
	return verdict(slices.ContainsFunc(a.Ranges, func(x LineRange) bool {
		return slices.ContainsFunc(b.Ranges, x.meets)
	}))
}

func verdict(shared bool) Verdict {
	if shared {
		return Same
	}
	return Disjoint
}

// meets reports whether two runs share a line. An insertion shares one with a
// run that surrounds its gap, and with an insertion into the same gap.
func (x LineRange) meets(y LineRange) bool {
	if x == y {
		return true
	}
	// An insertion's End is Start-1, so this strict form holds only when the gap
	// lies inside the other run.
	xIns, yIns := x.End < x.Start, y.End < y.Start
	switch {
	case xIns && yIns:
		return false
	case xIns:
		return y.Start < x.Start && x.Start <= y.End
	case yIns:
		return x.Start < y.Start && y.Start <= x.End
	}
	return x.Start <= y.End && y.Start <= x.End
}
