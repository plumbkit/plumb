package coord

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/plumbkit/plumb/internal/textdiff"
)

// share.go divides a file that several agents changed: it follows every line through
// the recorded writes, then says what the file would hold with one writer's changes and
// nobody else's.
//
// Everything here refuses rather than guesses. A line two writers shaped, or an
// insertion whose place depends on somebody else's deletion, is an error naming the line;
// so is a committed version that the recorded writes do not lead to.

// Step is one recorded write: who made it, and the file as it left it.
type Step struct {
	By    string
	After string
}

// Trace is a file's lines with the writer of each, deleted lines included.
type Trace struct {
	lines []tracedLine
	by    []string // by[n] made step n; step 0 is the oldest known version
}

type tracedLine struct {
	text string // with its terminator
	ins  int    // the step that added it
	del  int    // the step that deleted it, 0 while the line lives
	// unplaced marks an insertion made beside an older deletion, or beside a line so
	// marked: nothing records on which side of the deleted lines it belongs.
	unplaced bool
}

func (l tracedLine) gone() bool { return l.del != 0 }

// NewTrace follows floor, a committed version, through steps, oldest first.
func NewTrace(floor string, steps []Step) *Trace {
	t := &Trace{by: []string{""}}
	for _, l := range terminatedLines(floor) {
		t.lines = append(t.lines, tracedLine{text: l})
	}
	for _, s := range steps {
		t.apply(s)
	}
	return t
}

func terminatedLines(s string) []string {
	if s == "" {
		return nil
	}
	return slices.Collect(strings.Lines(s))
}

// living are the indices of the lines the newest version holds, and their text.
func (t *Trace) living() (at []int, text []string) {
	for i, l := range t.lines {
		if !l.gone() {
			at, text = append(at, i), append(text, l.text)
		}
	}
	return at, text
}

func (t *Trace) apply(s Step) {
	_, now := t.living()
	n := len(t.by)
	t.by = append(t.by, s.By)
	a := applier{lines: t.lines, out: make([]tracedLine, 0, len(t.lines))}
	for _, op := range textdiff.Compute(now, terminatedLines(s.After)) {
		switch op.Op {
		case textdiff.Insert:
			a.added = append(a.added, tracedLine{text: op.Text, ins: n})
		case textdiff.Delete:
			a.older()
			l := a.lines[a.next]
			l.del = n
			a.out = append(a.out, l)
			a.replaces, a.vague = true, a.vague || l.unplaced
			a.next++
		default:
			a.flush()
			a.older()
			a.out = append(a.out, a.lines[a.next])
			a.next++
		}
	}
	a.flush()
	a.older()
	t.lines = keepOwnBlanks(a.out, n)
}

// applier rewrites a trace's lines for one step.
type applier struct {
	lines, out []tracedLine
	next       int // the first of lines not yet in out

	// The change being collected, up to the next unchanged line. Its additions follow
	// its deletions whatever order the diff names them in, so that a replacement stands
	// where the replaced lines stood.
	added    []tracedLine
	replaces bool
	vague    bool // a line it replaces had no certain place itself
}

// older copies the deletions of earlier steps, which keep their place.
func (a *applier) older() {
	for ; a.next < len(a.lines) && a.lines[a.next].gone(); a.next++ {
		a.out = append(a.out, a.lines[a.next])
	}
}

func (a *applier) flush() {
	open := a.next < len(a.lines) && (a.lines[a.next].gone() || a.lines[a.next].unplaced)
	for _, l := range a.added {
		l.unplaced = open && (!a.replaces || a.vague)
		a.out = append(a.out, l)
	}
	a.added, a.replaces, a.vague = nil, false, false
}

// keepOwnBlanks settles which of two equal blank lines belongs to the block step just
// inserted below another writer's. A diff may as well say that the block ends with the
// blank line as that it begins with it; the writer added a separator before a block, and
// taking the other line would leave the block stuck to whatever precedes it.
func keepOwnBlanks(lines []tracedLine, step int) []tracedLine {
	for end := 0; end < len(lines); end++ {
		if lines[end].ins != step {
			continue
		}
		start := end
		for end+1 < len(lines) && lines[end+1].ins == step {
			end++
		}
		if start == 0 {
			continue
		}
		above, last := &lines[start-1], &lines[end]
		if !above.gone() && above.ins != 0 && above.text == last.text && strings.TrimSpace(last.text) == "" {
			above.ins, last.ins = last.ins, above.ins
		}
	}
	return lines
}

// Share is one writer's part of a file.
type Share struct {
	Content string // the file with that writer's changes and no other
	Mine    bool   // Content differs from the committed version
	Others  []string
	// Held is the last of that writer's steps that the committed version holds, counted
	// from 1 in the order NewTrace was given them; 0 for none.
	Held int
}

// SharedLineError is a change that cannot be divided. Line counts in the newest version.
type SharedLineError struct {
	Line int
	By   string // the other writer
}

func (e *SharedLineError) Error() string { return fmt.Sprintf("line %d was changed by both", e.Line) }

// ErrNotFromRecord means that no selection of the recorded writes gives the committed
// version: something else had a part in it.
var ErrNotFromRecord = errors.New("the committed version does not follow from the recorded writes")

// maxCommitGuesses bounds the search for the writes a committed version holds.
const maxCommitGuesses = 20000

// Of is me's share of the difference between head, the committed version, and the
// newest version. head need not be a version of the trace: a commit of one writer's
// share never was the file on disk.
func (t *Trace) Of(me, head string) (Share, error) {
	upTo, ok := t.committed(head)
	if !ok {
		return Share{}, ErrNotFromRecord
	}
	d := divider{t: t, me: me, upTo: upTo}
	line, from, start := 1, 0, 1
	for i, l := range t.lines {
		if l.gone() {
			continue
		}
		if d.holds(l.ins) {
			d.gap(t.lines[from:i], start)
			from, start = i+1, line+1
		}
		line++
	}
	d.gap(t.lines[from:], start)
	return d.share(head)
}

// committed finds how much of each writer's work head holds. A commit takes the whole
// file or all of one writer's part of it, so for each writer that is every step up to
// one of theirs. Lines are never matched by their text, because code repeats itself: one
// function's body would pass for another's. The latest steps are tried first.
func (t *Trace) committed(head string) (upTo map[string]int, ok bool) {
	steps := map[string][]int{}
	for n, by := range slices.Backward(t.by[1:]) {
		steps[by] = append(steps[by], n+1)
	}
	writers := slices.Sorted(maps.Keys(steps))
	upTo = make(map[string]int, len(writers))
	if t.gives(upTo, head) { // the usual case: the floor is the last commit
		return upTo, true
	}
	guesses := 0
	var try func(i int) bool
	try = func(i int) bool {
		if i == len(writers) {
			guesses++
			return t.gives(upTo, head)
		}
		for _, n := range append(steps[writers[i]], 0) {
			if upTo[writers[i]] = n; try(i + 1) {
				return true
			}
			if guesses >= maxCommitGuesses {
				return false
			}
		}
		return false
	}
	return upTo, try(0)
}

// gives reports whether the steps in upTo, and no others, turn the floor into head.
func (t *Trace) gives(upTo map[string]int, head string) bool {
	for _, l := range t.lines {
		if !t.within(upTo, l.ins) || (l.gone() && t.within(upTo, l.del)) {
			continue
		}
		rest, ok := strings.CutPrefix(head, l.text)
		if !ok {
			return false
		}
		head = rest
	}
	return head == ""
}

func (t *Trace) within(upTo map[string]int, step int) bool {
	return step == 0 || step <= upTo[t.by[step]]
}

type divider struct {
	t      *Trace
	me     string
	upTo   map[string]int
	mine   bool
	others []string
	clash  *SharedLineError
}

// holds reports whether the committed version has step's work.
func (d *divider) holds(step int) bool { return d.t.within(d.upTo, step) }

// lineFate is what an uncommitted line means for me's share.
type lineFate int

const (
	settled   lineFate = iota // committed as it is, or of no consequence
	inserted                  // on disk and not committed
	deleted                   // committed and no longer on disk
	entangled                 // came and went between commits, by me and another writer
)

// fate returns what became of l and whose doing it is; for an entangled line, the
// writer who is not me.
func (d *divider) fate(l tracedLine) (lineFate, string) {
	ins, del := d.t.by[l.ins], d.t.by[l.del]
	switch {
	case !l.gone():
		return inserted, ins // gap never sees a living line that is committed
	case d.holds(l.del):
		return settled, ""
	case d.holds(l.ins):
		return deleted, del
	case ins != del && ins == d.me:
		return entangled, del
	case ins != del && del == d.me:
		return entangled, ins
	}
	return settled, ""
}

// gap judges the lines between two that are both committed and on disk; at is where they
// begin in the newest version.
func (d *divider) gap(lines []tracedLine, at int) {
	var changed, unplaced bool
	var restores, shared string // whose deletion my share leaves out; who shared a line with me
	for _, l := range lines {
		fate, by := d.fate(l)
		switch {
		case fate == settled:
			continue
		case fate == entangled:
			shared = by
			continue
		case by == d.me:
			d.mine = true
			unplaced = unplaced || (fate == inserted && l.unplaced)
		default:
			d.other(by)
			if fate == deleted {
				restores = by
			}
		}
		changed = true
	}
	switch {
	case d.clash != nil:
	case shared != "" && changed:
		d.clash = &SharedLineError{Line: at, By: shared}
	case unplaced && restores != "":
		d.clash = &SharedLineError{Line: at, By: restores}
	}
}

func (d *divider) other(by string) {
	if !slices.Contains(d.others, by) {
		d.others = append(d.others, by)
	}
}

func (d *divider) share(head string) (Share, error) {
	if d.clash != nil {
		return Share{}, d.clash
	}
	if !d.mine {
		return Share{Content: head, Others: d.others, Held: d.upTo[d.me]}, nil
	}
	var sb strings.Builder
	above, line := tracedLine{text: "\n"}, 1
	for _, l := range d.t.lines {
		keep := !l.gone() || (!d.holds(l.del) && d.t.by[l.del] != d.me)
		if !d.holds(l.ins) {
			keep = !l.gone() && d.t.by[l.ins] == d.me
		}
		if keep && !strings.HasSuffix(above.text, "\n") {
			// One of them ended the file without a line break, and the other's writer left
			// it out of the newest version: together they would read as one line.
			return Share{}, &SharedLineError{Line: line, By: d.t.by[max(above.del, l.del)]}
		}
		if keep {
			sb.WriteString(l.text)
			above = l
		}
		if !l.gone() {
			line++
		}
	}
	return Share{Content: sb.String(), Mine: true, Others: d.others, Held: d.upTo[d.me]}, nil
}
