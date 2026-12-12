package tools

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func reportFixture() (mutationTestArgs, mutationPlan, []mutationResult) {
	args := mutationTestArgs{TestTask: "test", CompileTask: "build"}
	plan := mutationPlan{
		compile: TaskCommand{Steps: [][]string{{"go", "build", "./..."}}, Provenance: "default"},
		test:    TaskCommand{Steps: [][]string{{"go", "test", "./..."}}, Provenance: "default", Notes: []string{"a long resolver note about placeholders"}},
		timeout: time.Minute,
	}
	results := []mutationResult{
		{
			spec: mutantSpec{Old: "a", New: "b"}, display: "x.go", outcome: MutationKilled,
			compile: stepOutcome{ran: true}, test: stepOutcome{ran: true, exitCode: 1, output: "--- FAIL: TestX"},
		},
		{
			spec: mutantSpec{Old: "c", New: "d"}, display: "y.go", outcome: MutationSurvived,
			compile: stepOutcome{ran: true}, test: stepOutcome{ran: true},
		},
	}
	return args, plan, results
}

// The verdict is what the reader came for: it leads, the per-mutant detail follows,
// and the description of the run (commands, scope, resolver notes) comes last.
func TestFormatMutationReport_VerdictLeads(t *testing.T) {
	args, plan, results := reportFixture()
	out := formatMutationReport(args, plan, []string{"x.go is not in a git repository"}, results)

	order := []string{
		"summary: 1 killed · 1 survived · 0 invalid",
		"1 mutant SURVIVED",
		"restored and verified",
		"no git safety net",
		"[1] KILLED",
		"[2] SURVIVED",
		"compile gate:",
		"a long resolver note about placeholders",
	}
	last := -1
	for _, want := range order {
		at := strings.Index(out, want)
		if at < 0 {
			t.Fatalf("report missing %q:\n%s", want, out)
		}
		if at < last {
			t.Errorf("%q is out of order (reading order is %v):\n%s", want, order, out)
		}
		last = at
	}
	if first, _, _ := strings.Cut(out, "\n"); !strings.HasPrefix(first, "mutation_test — summary: ") {
		t.Errorf("the first line should carry the verdict, got %q", first)
	}
	if n := strings.Count(out, "summary:"); n != 1 {
		t.Errorf("the verdict is stated once, found %d summaries:\n%s", n, out)
	}
}

func TestPathShortener(t *testing.T) {
	short := pathShortener([]string{"/w/tree", "/w"}) // longest first, as reportRoots returns them
	for in, want := range map[string]string{
		"/w/tree/pkg/a_test.go:12: boom":                  "pkg/a_test.go:12: boom",
		"/w/other/b.go:3":                                 "other/b.go:3",
		"/w/.testcache/TestFoo1234567/001/out.txt":        "$TMP/out.txt",
		"/w/tree/.testcache/TestBar/002/in/deep/file.txt": "$TMP/in/deep/file.txt",
		"/elsewhere/c.go:9":                               "/elsewhere/c.go:9",
		"/wtree/d.go":                                     "/wtree/d.go", // a sibling sharing a text prefix is not under the root
		"plain text, no paths":                            "plain text, no paths",
	} {
		if got := short(in); got != want {
			t.Errorf("short(%q) = %q, want %q", in, got, want)
		}
	}
}

// End to end: a failing test's absolute, TempDir-laden path reaches the report as a
// short one, while "ran in" (when a re-root happened) keeps the full directory once.
func TestMutationTest_ReportShortensPaths(t *testing.T) {
	env := newMutationEnv(t, "answer = 42\n")
	path := env.root + "/.testcache/TestAnswer1234567/001/answer.txt"
	env.failsOnlyWhenMutated(t, env.testScript, "43", "--- FAIL: TestAnswer: "+path+":1: want 42")
	env.commitAll(t)

	out, err := env.run(t, "42", "43")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if strings.Contains(out, env.root) {
		t.Errorf("the work-tree path should not repeat in the report:\n%s", out)
	}
	if !strings.Contains(out, "FAIL: TestAnswer: $TMP/answer.txt:1: want 42") {
		t.Errorf("the failing path should read relative, with the TempDir collapsed:\n%s", out)
	}
	if !strings.Contains(out, "[1] KILLED") {
		t.Errorf("fixture should kill the mutant:\n%s", out)
	}
}

// One quoted line is bounded: a runner that prints a whole struct on a single line
// must not spend the excerpt on it.
func TestExcerpt_ClipsAnOverlongLine(t *testing.T) {
	long := "FAIL: " + strings.Repeat("é", 1000)
	got := excerpt(long)
	if !utf8.ValidString(got) {
		t.Fatal("clipping split a rune")
	}
	if n := utf8.RuneCountInString(got); n > maxExcerptLineRunes+20 {
		t.Errorf("an excerpt line of %d runes should be clipped near %d", n, maxExcerptLineRunes)
	}
	if !strings.Contains(got, "…") {
		t.Errorf("a clipped line should end in an ellipsis:\n%s", got)
	}
	if short := excerpt("FAIL: TestShort"); !strings.Contains(short, "FAIL: TestShort") || strings.Contains(short, "…") {
		t.Errorf("a short line is untouched: %q", short)
	}
}
