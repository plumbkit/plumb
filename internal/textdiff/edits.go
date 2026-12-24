package textdiff

import "slices"

// Edit is one contiguous change: Del lines from 0-based index At are replaced by Ins.
type Edit struct {
	At, Del int
	Ins     []string
}

// End is the index of the first line after those the edit replaces.
func (e Edit) End() int { return e.At + e.Del }

// Edits folds a script into its changes, in order. At least one unchanged line lies
// between two of them.
func Edits(script Script) []Edit {
	var out []Edit
	at, open := 0, false
	change := func() *Edit {
		if !open {
			out, open = append(out, Edit{At: at}), true
		}
		return &out[len(out)-1]
	}
	for _, l := range script {
		switch l.Op {
		case Equal:
			at, open = at+1, false
		case Delete:
			change().Del++
			at++
		case Insert:
			e := change()
			e.Ins = append(e.Ins, l.Text)
		}
	}
	return out
}

// Pure reports whether e only inserts or only deletes. Such an edit can often be read at
// several places: adding a function after another can equally be read as adding it before
// that function's closing brace. SlideUp and SlideDown move between those readings.
func (e Edit) Pure() bool { return (e.Del > 0) != (len(e.Ins) > 0) }

// SlideUp is the pure edit e read one line further up in old, if the result is the same.
func (e Edit) SlideUp(old []string) (Edit, bool) {
	if e.At == 0 {
		return e, false
	}
	prev := old[e.At-1]
	if e.Del > 0 {
		if prev != old[e.End()-1] {
			return e, false
		}
	} else {
		if prev != e.Ins[len(e.Ins)-1] {
			return e, false
		}
		e.Ins = append([]string{prev}, e.Ins[:len(e.Ins)-1]...)
	}
	e.At--
	return e, true
}

// SlideDown is SlideUp one line further down.
func (e Edit) SlideDown(old []string) (Edit, bool) {
	if e.End() >= len(old) {
		return e, false
	}
	next := old[e.End()]
	if e.Del > 0 {
		if next != old[e.At] {
			return e, false
		}
	} else {
		if next != e.Ins[0] {
			return e, false
		}
		e.Ins = append(slices.Clone(e.Ins[1:]), next)
	}
	e.At++
	return e, true
}
