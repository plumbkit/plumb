package textdiff

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestMerge(t *testing.T) {
	const base = "a\nb\nc\nd\ne\n"
	for _, tc := range []struct {
		name, base, ours, theirs, want string
		clashes                        []int
	}{
		{"apart", base, "a\nB\nc\nd\ne\n", "a\nb\nc\nD\ne\n", "a\nB\nc\nD\ne\n", nil},
		{"only ours", base, "x\n" + base, base, "x\n" + base, nil},
		{"only theirs", base, base, "a\nb\n", "a\nb\n", nil},
		{"the same change", base, "a\nX\nc\nd\ne\n", "a\nX\nc\nd\nE\n", "a\nX\nc\nd\nE\n", nil},
		{"the same line", base, "a\nX\nc\nd\ne\n", "a\nY\nc\nd\ne\n", "", []int{2}},
		{"touching lines", base, "a\nB\nc\nd\ne\n", "a\nb\nC\nd\ne\n", "", []int{2}},
		{"one gap, two insertions", base, "a\nx\nb\nc\nd\ne\n", "a\ny\nb\nc\nd\ne\n", "", []int{2}},
		{"changed inside a deletion", base, "a\ne\n", "a\nb\nC\nd\ne\n", "", []int{2}},
		{"a clash is numbered in ours", base, "x\ny\na\nb\nc\nd\nE\n", "a\nb\nc\nd\nF\n", "", []int{7}},
		{"every clash is listed", base, "A\nb\nc\nd\nE\n", "Z\nb\nc\nd\nY\n", "", []int{1, 5}},
		{"no final newline kept", "a\nb\nc", "A\nb\nc", "a\nb\nc", "A\nb\nc", nil},
		{"final newline added", "a\nb\nc", "A\nb\nc", "a\nb\nc\n", "A\nb\nc\n", nil},
		{"appended after an unended line", "a\nb\nc", "a\nb\nc\nd", "a\nb\nc\ne", "", []int{3}},
		{"line endings are content", "a\r\nb\r\nc\r\n", "A\r\nb\r\nc\r\n", "a\r\nb\r\nc\n", "A\r\nb\r\nc\n", nil},
		{"both emptied", base, "", "", "", nil},
		// Read as an insertion before the brace, the new function would touch the edit above it.
		{"an insertion among the places of another", "a\n\n\n\nb\n", "a\n\n\n\n\nb\n", "a\n\nx\n\n\nb\n", "", []int{5}},
		{"a line replaced among those places", "a\nx\ny\nx\ny\nb\n", "a\nx\ny\nx\ny\nx\ny\nb\n", "a\nx\nz\nx\ny\nb\n", "", []int{6}},
		{"two insertions, one reaching up to the other", "}\n\nz\n", "}\n\ng\n\nz\n", "}\nw\n\nz\n", "", []int{3}},
		{"one of several equal lines removed by both", "a\n\n\n\nb\n", "a\n\n\nb\n", "a\n\n\nb\n", "", []int{4}},
		{"the same new line from both", base, "a\nx\nb\nc\nd\ne\n", "a\nx\nb\nc\nD\ne\n", "a\nx\nb\nc\nD\ne\n", nil},
		{
			"a function added after an edited one", "f {\n 1\n}\n\nz\n", "f {\n 1\n}\n\ng {\n 2\n}\n\nz\n", "f {\n 9\n}\n\nz\n",
			"f {\n 9\n}\n\ng {\n 2\n}\n\nz\n", nil,
		},
	} {
		got, clashes := Merge(tc.base, tc.ours, tc.theirs)
		if got != tc.want || !slices.Equal(clashes, tc.clashes) {
			t.Errorf("%s: got %q %v, want %q %v", tc.name, got, clashes, tc.want, tc.clashes)
		}
	}
}

// Merge depends on it: a change that can be read at several places is read at the lowest.
func TestComputeReadsEditsAtTheLowestPlace(t *testing.T) {
	texts := []string{""}
	for i := 0; len(texts[i]) < 2*6; i++ {
		texts = append(texts, texts[i]+"a\n", texts[i]+"}\n")
	}
	pure := 0
	for _, before := range texts {
		old := splitKeepEOL(before)
		for _, after := range texts {
			edits := Edits(Compute(old, splitKeepEOL(after)))
			for i, e := range edits {
				if !e.Pure() || (i+1 < len(edits) && e.End()+1 == edits[i+1].At) {
					continue
				}
				pure++
				if lower, ok := e.SlideDown(old); ok {
					t.Fatalf("%q to %q: %+v can be read lower, as %+v", before, after, e, lower)
				}
			}
		}
	}
	if pure < 1000 {
		t.Fatalf("only %d edits to look at", pure)
	}
}

// Every line is unique, so each change can be followed: a merge has all of both sides and
// nothing else, in the order each side had.
func TestMergeLosesNothing(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	clean := 0
	for range 20000 {
		base := make([]string, 3+r.IntN(12))
		for i := range base {
			base[i] = fmt.Sprintf("b%d\n", i)
		}
		ours, theirs := editLines(r, base, "o"), editLines(r, base, "t")
		merged, clashes := Merge(strings.Join(base, ""), strings.Join(ours, ""), strings.Join(theirs, ""))
		if len(clashes) > 0 {
			continue
		}
		clean++
		got := splitKeepEOL(merged)
		for _, l := range slices.Concat(base, ours, theirs) {
			inBase, inOurs, inTheirs := slices.Contains(base, l), slices.Contains(ours, l), slices.Contains(theirs, l)
			if want := !inBase || (inOurs && inTheirs); slices.Contains(got, l) != want {
				t.Fatalf("line %q kept=%v\nbase %q\nours %q\ntheirs %q\ngot %q", l, !want, base, ours, theirs, got)
			}
		}
		for _, side := range [][]string{ours, theirs} {
			keep := func(from, in []string) []string {
				return slices.DeleteFunc(slices.Clone(from), func(l string) bool { return !slices.Contains(in, l) })
			}
			if !slices.Equal(keep(got, side), keep(side, got)) {
				t.Fatalf("order changed\nside %q\ngot %q", side, got)
			}
		}
	}
	if clean < 1000 {
		t.Fatalf("only %d of the merges were clean, too few to prove anything", clean)
	}
}

func editLines(r *rand.Rand, base []string, tag string) []string {
	out := slices.Clone(base)
	for k := range 1 + r.IntN(3) {
		i := r.IntN(len(out) + 1)
		switch r.IntN(3) {
		case 0:
			out = slices.Insert(out, i, fmt.Sprintf("%s%d\n", tag, k))
		case 1:
			if i < len(out) {
				out = slices.Delete(out, i, i+1)
			}
		default:
			if i < len(out) {
				out[i] = fmt.Sprintf("%s%d\n", tag, k)
			}
		}
	}
	return out
}

// With few distinct lines a diff is ambiguous, and an independent implementation is the
// judge: what both accept must come out the same. Either may refuse what the other
// accepts, because they choose different diffs.
// (A file of almost only closing braces still has cases where both are guessing;
// TestMergeIsWhatTheAgentsMeant is the test on real source.)
func TestMergeAgreesWithGit(t *testing.T) {
	const mergesAgainstGit = 120
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	seed := uint64(4)
	if v, err := strconv.ParseUint(os.Getenv("MERGE_SEED"), 10, 64); err == nil {
		seed = v
	}
	r := rand.New(rand.NewPCG(3, seed))
	dir := t.TempDir()
	clean := 0
	for range mergesAgainstGit {
		base := make([]string, 6+r.IntN(20))
		for i := range base {
			base[i] = []string{"}\n", "\n", "x\n", fmt.Sprintf("b%d\n", i)}[r.IntN(4)]
		}
		sides := [3]string{strings.Join(editLines(r, base, "o"), ""), strings.Join(base, ""), strings.Join(editLines(r, base, "t"), "")}
		merged, clashes := Merge(sides[1], sides[0], sides[2])
		if len(clashes) > 0 {
			continue
		}
		args := append(make([]string, 0, 3+len(sides)), "merge-file", "-p", "-q")
		for i, s := range sides {
			p := filepath.Join(dir, string(rune('a'+i)))
			if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
				t.Fatal(err)
			}
			args = append(args, p)
		}
		out, err := exec.Command(git, args...).Output()
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() > 0 && exit.ExitCode() < 128 {
			continue // the number of conflicts git sees
		}
		clean++
		if err != nil || string(out) != merged {
			t.Errorf("git disagrees (%v)\nbase   %q\nours   %q\ntheirs %q\nmerged %q\ngit    %q", err, sides[1], sides[0], sides[2], merged, out)
		}
	}
	if clean < 25 {
		t.Fatalf("only %d of the merges were clean, too few to prove anything", clean)
	}
}

// tracked is a line that knows which base line it is, or -1 for a new one.
type tracked struct {
	id   int
	text string
}

// On real source, with every edit followed by the line it was made to, a merge is what the
// two agents meant or a clash. It is never a third text.
func TestMergeIsWhatTheAgentsMeant(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) < 4 {
		t.Fatalf("no source files to work on: %v, %v", files, err)
	}
	seed := uint64(1)
	if v, err := strconv.ParseUint(os.Getenv("MERGE_SEED"), 10, 64); err == nil {
		seed = v
	}
	r := rand.New(rand.NewPCG(5, seed))
	clean, clashed, needless := 0, 0, 0
	for n := range 1500 {
		src, err := os.ReadFile(files[n%len(files)])
		if err != nil {
			t.Fatal(err)
		}
		lines := splitKeepEOL(string(src))
		from := r.IntN(max(1, len(lines)-80))
		lines = lines[from:min(len(lines), from+80)]
		base := make([]tracked, len(lines))
		for i, l := range lines {
			base[i] = tracked{i, l}
		}
		ours, theirs := editSource(r, base, "ours"), editSource(r, base, "theirs")
		want, other := meant(base, ours, theirs)
		got, clashes := Merge(textOf(base), textOf(ours), textOf(theirs))
		switch {
		case len(clashes) > 0:
			clashed++
			if want == other {
				needless++
			}
		case got != want && got != other:
			t.Errorf("not what was meant\nours   %q\ntheirs %q\nwrong  %q", Unified(textOf(base), textOf(ours)), Unified(textOf(base), textOf(theirs)), Unified(want, got))
		default:
			clean++
		}
	}
	t.Logf("%d clean, %d clashes, %d of them needless", clean, clashed, needless)
	if clean < 500 || clashed < 50 {
		t.Errorf("%d clean merges and %d clashes are too few of one kind to prove anything", clean, clashed)
	}
}

func textOf(lines []tracked) string {
	var sb strings.Builder
	for _, l := range lines {
		sb.WriteString(l.text)
	}
	return sb.String()
}

// editSource makes one to three edits of the kinds agents make: a line replaced, lines
// removed, a statement added, a whole function added after a closing brace.
func editSource(r *rand.Rand, base []tracked, tag string) []tracked {
	out := slices.Clone(base)
	added := func(texts ...string) []tracked {
		ls := make([]tracked, len(texts))
		for i, s := range texts {
			ls[i] = tracked{-1, s}
		}
		return ls
	}
	for k := range 1 + r.IntN(3) {
		i := r.IntN(len(out))
		switch r.IntN(4) {
		case 0:
			out[i] = added(fmt.Sprintf("\t%s = %d\n", tag, k))[0]
		case 1:
			out = slices.Delete(out, i, min(len(out), i+1+r.IntN(4)))
		case 2:
			out = slices.Insert(out, i, added(fmt.Sprintf("\t%s += %d\n", tag, k))...)
		default:
			if j := slices.IndexFunc(out[i:], func(l tracked) bool { return l.text == "}\n" }); j >= 0 {
				out = slices.Insert(out, i+j+1, added("\n", fmt.Sprintf("func %s%d() {\n", tag, k), "\treturn\n", "}\n")...)
			}
		}
	}
	return out
}

// meant merges by the identity of the lines. Where both sides added lines in one gap,
// either order is right: first has ours first, second theirs.
func meant(base, ours, theirs []tracked) (first, second string) {
	gaps := func(side []tracked) (added map[int]string, kept map[int]bool) {
		added, kept = map[int]string{}, map[int]bool{}
		var pending string
		last := -1
		for _, l := range side {
			if l.id < 0 {
				pending += l.text
				continue
			}
			added[last], pending = added[last]+pending, ""
			kept[l.id], last = true, l.id
		}
		added[last] += pending
		return added, kept
	}
	oa, ok := gaps(ours)
	ta, tk := gaps(theirs)
	var one, two strings.Builder
	for i := -1; i < len(base); i++ {
		if i >= 0 && ok[i] && tk[i] {
			one.WriteString(base[i].text)
			two.WriteString(base[i].text)
		}
		one.WriteString(oa[i] + ta[i])
		two.WriteString(ta[i] + oa[i])
	}
	return one.String(), two.String()
}
