package coord

import (
	"errors"
	"slices"
	"strings"

	"github.com/plumbkit/plumb/internal/minchange"
	"github.com/plumbkit/plumb/internal/textdiff"
)

// block is one contiguous change: del pre-write lines from 0-based index at are
// replaced by ins.
type block struct {
	at, del int
	ins     []string
}

func (b block) lineRange() LineRange { return LineRange{Start: b.at + 1, End: b.at + b.del} }

// blockBuilder folds a run of diff lines into blocks. at is the 0-based index of
// the next pre-write line.
type blockBuilder struct {
	at   int
	open bool
	cur  block
	out  []block
}

func (bb *blockBuilder) change() *block {
	if !bb.open {
		bb.open, bb.cur = true, block{at: bb.at}
	}
	return &bb.cur
}

func (bb *blockBuilder) flush() {
	if bb.open {
		bb.out, bb.open = append(bb.out, bb.cur), false
	}
}

func (bb *blockBuilder) keep() { bb.flush(); bb.at++ }

func (bb *blockBuilder) remove() { bb.change().del++; bb.at++ }

func (bb *blockBuilder) insert(line string) {
	b := bb.change()
	b.ins = append(b.ins, line)
}

func scriptBlocks(script textdiff.Script) []block {
	var bb blockBuilder
	for _, l := range script {
		switch l.Op {
		case textdiff.Equal:
			bb.keep()
		case textdiff.Delete:
			bb.remove()
		case textdiff.Insert:
			bb.insert(l.Text)
		}
	}
	bb.flush()
	return bb.out
}

var errForeignDiff = errors.New("coord: the diff does not apply to the pre-write content")

// diffBlocks reads the hunks of a one-file unified diff, with or without its
// file headers, checking every context and removed line against old.
func diffBlocks(old []string, unified string) ([]block, error) {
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
	var bb blockBuilder
	for _, h := range files[0].Hunks {
		if !bb.hunk(old, h) {
			return nil, errForeignDiff
		}
	}
	bb.flush()
	return bb.out, nil
}

// hunk folds one hunk into the builder, reporting false when it is not a hunk of
// old: out of order, past the end, or naming a line old does not hold there.
func (bb *blockBuilder) hunk(old []string, h minchange.Hunk) bool {
	start := h.OldStart - 1
	if h.OldCount == 0 && len(old) > 0 {
		start = h.OldStart // git numbers a pure insertion by the line before it
	}
	if start < bb.at || start > len(old) {
		return false
	}
	bb.flush()
	bb.at = start
	for _, l := range h.Lines {
		if l.Kind == minchange.Added {
			bb.insert(l.Text)
			continue
		}
		if bb.at >= len(old) || old[bb.at] != l.Text {
			return false
		}
		if l.Kind == minchange.Removed {
			bb.remove()
		} else {
			bb.keep()
		}
	}
	return true
}

// settle picks where a pure insertion or deletion happened. A line diff is often
// ambiguous: adding a function after another can equally be read as adding it
// before that function's closing brace. Of the placements that produce the same
// file, take the one that touches the fewest symbols, so the ambiguity never
// names a function nobody had to change.
func settle(b block, old []string, spans spanSet) block {
	if (b.del > 0) == (len(b.ins) > 0) {
		return b
	}
	best, cost := b, spans.cost(b)
	for _, step := range []func(block, []string) (block, bool){slideUp, slideDown} {
		for next, ok := step(b, old); ok && cost > 0; next, ok = step(next, old) {
			if c := spans.cost(next); c < cost {
				best, cost = next, c
			}
		}
	}
	return best
}

// cost counts the symbols a block touches.
func (s spanSet) cost(b block) int {
	return len(slices.DeleteFunc(s.touched(b), func(n string) bool { return n == "" }))
}

func slideUp(b block, old []string) (block, bool) {
	if b.at == 0 {
		return b, false
	}
	prev := old[b.at-1]
	if b.del > 0 {
		if prev != old[b.at+b.del-1] {
			return b, false
		}
	} else {
		if prev != b.ins[len(b.ins)-1] {
			return b, false
		}
		b.ins = append([]string{prev}, b.ins[:len(b.ins)-1]...)
	}
	b.at--
	return b, true
}

func slideDown(b block, old []string) (block, bool) {
	end := b.at + b.del
	if end >= len(old) {
		return b, false
	}
	next := old[end]
	if b.del > 0 {
		if next != old[b.at] {
			return b, false
		}
	} else {
		if next != b.ins[0] {
			return b, false
		}
		b.ins = append(slices.Clone(b.ins[1:]), next)
	}
	b.at++
	return b, true
}
