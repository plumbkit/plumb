package tools

import (
	"fmt"
	"math/rand/v2"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

var ownTag = regexp.MustCompile(`(me|peer|native)-\d+`)

// ownRun is one random history of two agents on a shared tree. Every line written is
// unique and names its writer, so a commit can be checked line by line.
type ownRun struct {
	*sharedTree
	rnd       *rand.Rand
	n         int
	log       []string
	committed map[string]bool // tags some commit held
	natives   bool
	landed    int // commits of own changes
}

func (r *ownRun) files() []string {
	entries, err := os.ReadDir(r.root)
	if err != nil {
		r.t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out
}

// edited is content with one random line added, replaced or removed for who.
func (r *ownRun) edited(who, content string) string {
	lines := slices.Collect(strings.Lines(content))
	r.n++
	line := fmt.Sprintf("%s-%d\n", who, r.n)
	if len(lines) == 0 {
		return line
	}
	last := &lines[len(lines)-1]
	switch at := r.rnd.IntN(len(lines)); r.rnd.IntN(6) {
	case 0:
		lines[at] = line
	case 1:
		lines = slices.Delete(lines, at, at+1)
	case 2: // below the last line, which may have to be ended first
		*last = strings.TrimSuffix(*last, "\n") + "\n"
		lines = append(lines, line)
	default:
		lines = slices.Insert(lines, at, line)
	}
	return strings.Join(lines, "")
}

func (r *ownRun) step() {
	r.t.Helper()
	who := []string{"me", "peer"}[r.rnd.IntN(2)]
	files := r.files()
	to := string(rune('a'+r.rnd.IntN(6))) + ".txt"
	if len(files) == 0 {
		r.write(who, to, r.edited(who, ""))
		return
	}
	f := files[r.rnd.IntN(len(files))]
	what := r.rnd.IntN(20)
	r.log = append(r.log, fmt.Sprintf("%s %d %s %s", who, what, f, to))
	switch {
	case what < 9:
		r.write(who, f, r.edited(who, r.read(f).content))
	case what < 11 && f != to:
		r.copy(who, f, to)
	case what < 13 && f != to:
		if slices.Contains(files, to) {
			r.remove(who, to)
		}
		r.move(who, f, to)
	case what < 14:
		r.remove(who, f)
	case what < 15 && r.natives:
		r.native(f, r.edited("native", r.read(f).content))
	case what < 15:
		r.age()
		gitExec(r.t, r.root, "add", "-A") // they agreed, and one commits it all
		gitExec(r.t, r.root, "commit", "--allow-empty", "-m", "all")
		r.held()
	case what < 16:
		r.age()
	default:
		var limit []string
		if r.rnd.IntN(3) > 0 {
			limit = []string{f}
		}
		r.tryCommit(who, limit)
	}
}

// joined is a line that holds two: every line written has one tag or none.
var joined = regexp.MustCompile(`(?m)^.*\S(me|peer|native)-\d+.*$|^.*-\d+[^\d\n].*$`)

// held notes the tags HEAD holds and returns those that no commit held before.
func (r *ownRun) held() []string {
	r.t.Helper()
	var fresh []string
	for _, f := range strings.Fields(r.out("ls-tree", "-r", "--name-only", "HEAD")) {
		content := r.out("show", "HEAD:"+f)
		if two := joined.FindString(content); two != "" {
			r.t.Fatalf("%s holds a line nobody wrote: %q\n%s", f, two, strings.Join(r.log, "\n"))
		}
		for _, tag := range ownTag.FindAllString(content, -1) {
			if !r.committed[tag] {
				fresh, r.committed[tag] = append(fresh, tag), true
			}
		}
	}
	return fresh
}

func (r *ownRun) tryCommit(who string, limit []string) {
	r.t.Helper()
	state := func() string { return r.out("rev-parse", "HEAD") + r.out("status", "--porcelain") }
	disk := map[string]version{}
	for _, f := range r.files() {
		disk[f] = r.read(f)
	}
	before := state()
	out, err := r.commit(who, limit...)
	for _, f := range r.files() {
		if r.read(f) != disk[f] {
			r.t.Fatalf("a commit changed %s on disk", f)
		}
	}
	if err != nil {
		if after := state(); after != before {
			r.t.Fatalf("a refusal changed something: %v\n%s\nwas\n%s", err, after, before)
		}
		return
	}
	r.landed++
	for _, tag := range r.held() {
		if by, _, _ := strings.Cut(tag, "-"); by != who && by != "native" {
			r.t.Fatalf("%s committed %s\n%s\n%s", who, tag, out, strings.Join(r.log, "\n"))
		}
	}
	if limit != nil || r.natives {
		return
	}
	for f, v := range disk { // and nothing of its own is left out in silence
		for _, tag := range ownTag.FindAllString(v.content, -1) {
			// A line of its own in a file the report leaves to the other got there by a copy.
			if strings.HasPrefix(tag, who+"-") && !r.committed[tag] && !strings.Contains(out, f+" (") {
				r.t.Fatalf("%s's %s in %s was left out\n%s\n%s", who, tag, f, out, strings.Join(r.log, "\n"))
			}
		}
	}
}

// Whatever two agents do, a commit of one never holds a line only the other wrote.
func TestOwnCommit_RandomHistories(t *testing.T) {
	t.Parallel()
	var landed atomic.Int64
	t.Cleanup(func() {
		if landed.Load() < ownRandomRuns { // or it proves little
			t.Errorf("only %d commits went through in %d runs", landed.Load(), ownRandomRuns)
		}
	})
	for seed := range uint64(ownRandomRuns) {
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			t.Parallel()
			s := newSharedTree(t, map[string]string{"a.txt": tenLines, "b.txt": "x\ny\nz"})
			r := &ownRun{sharedTree: s, rnd: rand.New(rand.NewPCG(seed, 1)), committed: map[string]bool{}, natives: seed%2 == 0} //nolint:gosec // G404: a repeatable test
			for range 40 {
				r.step()
			}
			landed.Add(int64(r.landed))
		})
	}
}

const ownRandomRuns = 12
