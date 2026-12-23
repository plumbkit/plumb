package coord

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

func TestTrace_Share(t *testing.T) {
	const head = "a\nb\nc\nd\ne\n"
	fn := func(name string) string { return "\nfunc " + name + "() {\n\tx()\n}\n" }
	for name, tc := range map[string]struct {
		head, floor string
		steps       []Step
		want        string // "" with wantBy unset means: nothing of mine
		others      []string
		clash       bool
		wantErr     error
		wantBy      string
	}{
		"separate lines": {
			head: head, floor: head,
			steps: []Step{{"me", "A\nb\nc\nd\ne\n"}, {"p", "A\nb\nc\nd\nE\n"}},
			want:  "A\nb\nc\nd\ne\n", others: []string{"p"},
		},
		"the peer first": {
			head: head, floor: head,
			steps: []Step{{"p", "a\nb\nc\nd\nE\nf\n"}, {"me", "a\nc\nd\nE\nf\n"}},
			want:  "a\nc\nd\ne\n", others: []string{"p"},
		},
		"only the peer": {
			head: head, floor: head,
			steps: []Step{{"p", "a\nb\nc\nd\n"}}, others: []string{"p"},
		},
		"two functions at the end, mine last": {
			head: "x\n", floor: "x\n",
			steps: []Step{{"p", "x\n" + fn("P")}, {"me", "x\n" + fn("P") + fn("M")}},
			want:  "x\n" + fn("M"), others: []string{"p"},
		},
		"two functions at the end, mine before": {
			head: "x\n", floor: "x\n",
			steps: []Step{{"p", "x\n" + fn("P")}, {"me", "x\n" + fn("M") + fn("P")}},
			want:  "x\n" + fn("M"), others: []string{"p"},
		},
		"the peer's line inside my new function": {
			head: "x\n", floor: "x\n",
			steps: []Step{{"me", "x\nf {\n1\n2\n}\n"}, {"p", "x\nf {\n1\np\n2\n}\n"}},
			want:  "x\nf {\n1\n2\n}\n", others: []string{"p"},
		},
		"I rewrote the peer's line": {
			head: head, floor: head,
			steps: []Step{{"p", "a\nB\nc\nd\ne\n"}, {"me", "a\nBB\nc\nd\ne\n"}}, clash: true, wantBy: "p",
		},
		"the peer rewrote my line": {
			head: head, floor: head,
			steps: []Step{{"me", "a\nB\nc\nd\ne\n"}, {"p", "a\nBB\nc\nd\ne\n"}}, clash: true, wantBy: "p",
		},
		"the peer undid my line": {
			head: head, floor: head,
			steps: []Step{{"me", "a\nb\nm\nc\nd\ne\n"}, {"p", "a\nb\nc\nd\nE\n"}}, others: []string{"p"},
		},
		"neighbouring lines replaced": {
			head: head, floor: head,
			steps: []Step{{"p", "a\nb\nC\nd\ne\n"}, {"me", "a\nB\nC\nd\ne\n"}},
			want:  "a\nB\nc\nd\ne\n", others: []string{"p"},
		},
		"my line where the peer deleted": {
			head: head, floor: head,
			steps: []Step{{"p", "a\nb\nd\ne\n"}, {"me", "a\nb\nm\nd\ne\n"}}, clash: true, wantBy: "p",
		},
		"a commit the record does not lead to": {
			head: head, floor: "a\nb\nc\nZ\ne\n",
			steps: []Step{{"me", "A\nb\nc\nZ\ne\n"}}, clash: true, wantErr: ErrNotFromRecord,
		},
		"my replaced line where the peer deleted": {
			head: head, floor: head,
			steps: []Step{{"p", "a\nb\nc\nd\n"}, {"me", "a\nb\nc\nd\nm\n"}, {"me", "a\nb\nc\nd\nmm\n"}}, clash: true, wantBy: "p",
		},
		"after my share was committed": {
			head: "A\nb\nc\nd\ne\n", floor: head,
			steps: []Step{{"me", "A\nb\nc\nd\ne\n"}, {"p", "A\nb\nc\nd\nE\n"}}, others: []string{"p"},
		},
		"after the peer's share was committed": {
			head: "a\nb\nc\nd\nE\n", floor: head,
			steps: []Step{{"me", "A\nb\nc\nd\ne\n"}, {"p", "A\nb\nc\nd\nE\n"}}, want: "A\nb\nc\nd\nE\n",
		},
		"the peer's committed line, rewritten": {
			head: "a\nB\nc\nd\ne\n", floor: head,
			steps: []Step{{"me", "a\nb\nc\nd\nE\n"}, {"p", "a\nB\nc\nd\nE\n"}, {"me", "a\nBB\nc\nd\nE\n"}},
			want:  "a\nBB\nc\nd\nE\n",
		},
		"a new file": {
			head: "", floor: "",
			steps: []Step{{"me", "1\n2\n"}, {"p", "1\n2\n3\n"}}, want: "1\n2\n", others: []string{"p"},
		},
		"no final newline": {
			head: "a\nb", floor: "a\nb",
			steps: []Step{{"me", "A\nb"}, {"p", "A\nx\nb"}}, want: "A\nb", others: []string{"p"},
		},
		"no final newline, the peer added one and I went on": {
			head: "a\nb", floor: "a\nb",
			steps: []Step{{"p", "a\nb\n"}, {"me", "a\nb\nm\n"}}, clash: true, wantBy: "p",
		},
		"no final newline, mine below the peer's line": {
			head: "a\nb", floor: "a\nb",
			steps: []Step{{"p", "a\nb\np\n"}, {"me", "a\nb\np\nm\n"}}, clash: true, wantBy: "p",
		},
		"no final newline, and the peer committed first": {
			head: "a\nb\np\n", floor: "a\nb",
			steps: []Step{{"p", "a\nb\np\n"}, {"me", "a\nb\np\nm\n"}}, want: "a\nb\np\nm\n",
		},
		"I took the final newline away above a line the peer deleted": {
			head: "a\nb\nc\n", floor: "a\nb\nc\n",
			steps: []Step{{"p", "a\nb\n"}, {"me", "a\nb"}}, clash: true, wantBy: "p",
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := NewTrace(tc.floor, tc.steps).Of("me", tc.head)
			var clash *SharedLineError
			if (err != nil) != tc.clash || (errors.As(err, &clash) && clash.By != tc.wantBy) || (clash == nil && !errors.Is(err, tc.wantErr)) {
				t.Fatalf("got %+v, %v; want clash %v with %q", got, err, tc.clash, tc.wantBy)
			}
			if tc.clash {
				return
			}
			want := tc.want
			if want == "" {
				want = tc.head
			}
			if got.Content != want || got.Mine != (tc.want != "") || !slices.Equal(got.Others, tc.others) {
				t.Errorf("got %+v, want content %q others %v", got, want, tc.others)
			}
		})
	}
}

// Two writers edit random places of one file and commit their shares in between. Every
// line is different, so the right share is known without a diff: the committed file minus
// the lines I deleted, plus the lines I added. It must be that or a refusal.
func TestTrace_SharesOfRandomEdits(t *testing.T) {
	const cases = 4000
	type line struct {
		text, ins, del string
		inHead         bool
	}
	divided, later, open := 0, 0, 0
	for seed := range uint64(cases) {
		r := rand.New(rand.NewPCG(seed, 1))
		var truth []line
		for i := range 12 {
			truth = append(truth, line{text: fmt.Sprintf("base %d\n", i), inHead: true})
		}
		if seed%2 == 0 {
			truth[11].text = "base 11" // as a file without a final newline
		}
		render := func(keep func(line) bool) string {
			var sb strings.Builder
			for _, l := range truth {
				if keep(l) {
					sb.WriteString(l.text)
				}
			}
			return sb.String()
		}
		alive := func(l line) bool { return l.del == "" }
		floor, commits := render(alive), 0
		var steps []Step
		for n := range 3 + r.IntN(5) {
			by := []string{"me", "p"}[r.IntN(2)]
			if r.IntN(4) > 0 || len(steps) == 0 {
				i := r.IntN(len(truth))
				if truth[i].text == "base 11" && truth[i].del == "" { // whoever writes below it ends it first
					truth[i].del = by
					truth = slices.Insert(truth, i+1, line{text: "base 11\n", ins: by})
					i++
				} else if r.IntN(3) > 0 && truth[i].del == "" {
					truth[i].del = by
				}
				if r.IntN(3) > 0 {
					truth = slices.Insert(truth, i+1, line{text: fmt.Sprintf("%s %d\n", by, n), ins: by})
				}
				steps = append(steps, Step{by, render(alive)})
				continue
			}
			committed := func(l line) bool { return l.inHead }
			mine := func(l line) bool { return (l.inHead && l.del != by) || (!l.inHead && l.ins == by && l.del == "") }
			got, err := NewTrace(floor, steps).Of(by, render(committed))
			if err != nil {
				continue
			}
			if i := strings.Index(got.Content, "base 11"); i >= 0 {
				if rest := got.Content[i+len("base 11"):]; rest == "" {
					open++
				} else if rest[0] != '\n' {
					t.Fatalf("seed %d: the share of %s joins two lines\n%s\nsteps %+v", seed, by, got.Content, steps)
				}
			}
			if want := render(mine); got.Content != want {
				t.Fatalf("seed %d: the share of %s\n%s\nwant\n%s\nsteps %+v", seed, by, got.Content, want, steps)
			}
			for i := range truth {
				truth[i].inHead = mine(truth[i])
			}
			divided++
			if commits++; commits > 1 {
				later++
			}
		}
	}
	if divided < cases/2 || later < cases/20 || open < cases/20 {
		t.Errorf("%d shares taken, %d of them after another commit, %d without a final newline: the test proves little", divided, later, open)
	}
}

// Real code repeats itself: every function here has the same body, so a diff can pair
// the lines of one with those of another. My share must still be a file that parses and
// holds exactly the functions I left it with.
func TestTrace_SharesOfWholeFunctions(t *testing.T) {
	type fn struct {
		name, ins, del string
	}
	divided := 0
	for seed := range uint64(2000) {
		r := rand.New(rand.NewPCG(seed, 2))
		truth := []fn{{name: "A"}, {name: "B"}, {name: "C"}}
		file := func(keep func(fn) bool) (src string, names []string) {
			var sb strings.Builder
			sb.WriteString("package p\n")
			for _, f := range truth {
				if keep(f) {
					sb.WriteString("\nfunc " + f.name + "() {\n\tif x {\n\t\ty()\n\t}\n}\n")
					names = append(names, f.name)
				}
			}
			return sb.String(), names
		}
		alive := func(f fn) bool { return f.del == "" }
		head, _ := file(alive)
		steps := make([]Step, 0, 5)
		for n := range 2 + r.IntN(4) {
			by := []string{"me", "p"}[r.IntN(2)]
			if i := r.IntN(len(truth)); r.IntN(4) == 0 && truth[i].del == "" && truth[i].ins == "" {
				truth[i].del = by
			} else {
				truth = slices.Insert(truth, r.IntN(len(truth)+1), fn{name: fmt.Sprintf("New%d", n), ins: by})
			}
			src, _ := file(alive)
			steps = append(steps, Step{by, src})
		}
		got, err := NewTrace(head, steps).Of("me", head)
		if err != nil {
			continue
		}
		_, want := file(func(f fn) bool { return (f.ins == "" && f.del != "me") || f.ins == "me" })
		parsed, err := parser.ParseFile(token.NewFileSet(), "p.go", got.Content, 0)
		if err != nil {
			t.Fatalf("seed %d: my share does not parse: %v\n%s\nsteps %+v", seed, err, got.Content, steps)
		}
		names := make([]string, 0, len(parsed.Decls))
		for _, d := range parsed.Decls {
			names = append(names, d.(*ast.FuncDecl).Name.Name)
		}
		slices.Sort(names)
		slices.Sort(want)
		if !slices.Equal(names, want) {
			t.Fatalf("seed %d: my share holds %v, want %v\n%s", seed, names, want, got.Content)
		}
		divided++
	}
	if divided < 1000 {
		t.Errorf("only %d of 2000 cases were divided: the test proves little", divided)
	}
}

func TestTrace_ShareSaysWhatIsHeld(t *testing.T) {
	tr := NewTrace("a\nb\n", []Step{{"me", "A\nb\n"}, {"p", "A\nb\nc\n"}, {"me", "A\nb\nc\nd\n"}})
	for head, want := range map[string]int{"a\nb\n": 0, "A\nb\n": 1, "a\nb\nc\n": 0, "A\nb\nc\n": 1, "A\nb\nc\nd\n": 3} {
		if s, err := tr.Of("me", head); err != nil || s.Held != want {
			t.Errorf("%q: held %d, %v; want %d", head, s.Held, err, want)
		}
	}
}
