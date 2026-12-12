package tools

import (
	"fmt"
	"strings"
	"testing"
)

const driftedIndentFile = "func f() {\n" +
	"\tif ok {\n" +
	"\t\t\tdo()\n" + // four tabs in the file
	"\t}\n" +
	"}\n"

// The usual reason a multi-line old_string misses is a tab depth lost on the way.
// The hint must say WHICH line and what depth the file has, not just "not found".
func TestNotAppliedHint_NamesTheLineWhoseIndentDrifted(t *testing.T) {
	old := "\tif ok {\n\t\tdo()\n\t}" // three-tab line written with two
	got := notAppliedHint(driftedIndentFile, old, "f.go", false)

	for _, want := range []string{
		"line 2 of old_string has 2 tabs where file line 3 has 3 tabs",
		"closest match",
		"-\t\tdo()",
		"+\t\t\tdo()",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("hint should carry %q, got:\n%s", want, got)
		}
	}
}

// A path whose content a response withholds gets the position and no text: neither
// the indentation note (it quotes the file's whitespace) nor the diff.
func TestNotAppliedHint_WithholdsASensitiveFile(t *testing.T) {
	got := notAppliedHint(driftedIndentFile, "\tif ok {\n\t\tdo()\n\t}", "secrets.env", true)
	if strings.Contains(got, "do()") || strings.Contains(got, "tabs") {
		t.Errorf("a withheld path must not echo file content:\n%s", got)
	}
	if !strings.Contains(got, "closest match in the file is near line") {
		t.Errorf("the position is still useful and reveals nothing:\n%s", got)
	}
}

// edit_file can retry a near miss in RANGE mode; mutation_test takes an old_string
// and a new_string and nothing else. Advice to use a mode the tool does not have
// sends the caller looking for a parameter that is not there, so the withheld hint
// names the lines to compare against and the one thing that can be done: correct
// old_string.
func TestNotAppliedHint_WithheldAdviceUsesOnlyWhatMutationTestAccepts(t *testing.T) {
	got := notAppliedHint(driftedIndentFile, "\tif ok {\n\t\tdo()\n\t}", "secrets.env", true)
	for _, banned := range []string{"RANGE", "start_line", "end_line", "new_string\": ..."} {
		if strings.Contains(got, banned) {
			t.Errorf("mutation_test has no %q to retry with:\n%s", banned, got)
		}
	}
	if !strings.Contains(got, "old_string") || !strings.Contains(got, "lines ") {
		t.Errorf("the hint should send the caller back to old_string, against named lines:\n%s", got)
	}
}

// A text unlike anything in the file has no near match to offer, and says nothing
// rather than point at noise.
func TestNotAppliedHint_SaysNothingWhenNothingIsClose(t *testing.T) {
	if got := notAppliedHint(driftedIndentFile, "zzzzqqqq wwww", "f.go", false); got != "" {
		t.Errorf("nothing is similar, so there is nothing to say:\n%s", got)
	}
}

func TestDescribeIndent(t *testing.T) {
	for in, want := range map[string]string{
		"":         "no indentation",
		"\t":       "1 tab",
		"\t\t\t":   "3 tabs",
		"    ":     "4 spaces",
		"\t    ":   "1 tab and 4 spaces",
		"\t\t  ":   "2 tabs and 2 spaces",
		" ":        "1 space",
		"\t\t\t\t": "4 tabs",
	} {
		if got := describeIndent(in); got != want {
			t.Errorf("describeIndent(%q) = %q, want %q", in, got, want)
		}
	}
}

// An old_string that matches more than once names where, so the caller can see which
// they meant instead of guessing at a longer string.
func TestAmbiguousHint_ListsTheMatchLines(t *testing.T) {
	content := "a\nx = 1\nb\nx = 1\nc\nx = 1\n"
	got := ambiguousHint(content, "x = 1")
	if !strings.Contains(got, "matches at line 2, 4, 6") {
		t.Errorf("hint should list the lines:\n%s", got)
	}

	var many strings.Builder
	for i := range 9 {
		fmt.Fprintf(&many, "x = 1 // %d\n", i)
	}
	got = ambiguousHint(many.String(), "x = 1")
	if !strings.Contains(got, "and 4 more") {
		t.Errorf("past %d matches the hint says how many more:\n%s", maxAmbiguousLines, got)
	}
	if ambiguousHint("only once\n", "once") != "" {
		t.Error("a unique match has nothing to disambiguate")
	}
}

// A mutant that deletes the last read of a variable fails to compile, and the compiler
// says so in words an agent can act on only if the report names the variable.
func TestCompileHint_NamesTheUnusedSymbol(t *testing.T) {
	for _, tc := range []struct {
		name, out string
		want      []string
	}{
		{"go 1.20 form", "# pkg\ninternal/tools/x.go:42:2: declared and not used: total\n", []string{`"total"`, "x.go:42", "_ = total"}},
		{"older form", "x.go:7:2: count declared and not used\n", []string{`"count"`, "x.go:7"}},
		{"older but form", "x.go:7:2: count declared but not used\n", []string{`"count"`}},
		{"unused import", "x.go:4:2: \"strings\" imported and not used\n", []string{`"strings"`, "x.go:4", "_ = strings.Name"}},
		{"aliased import", "x.go:4:2: \"example.com/a/b\" imported as c and not used\n", []string{"_ = c.Name"}},
		{"path import", "x.go:4:2: \"example.com/a/b\" imported and not used\n", []string{"_ = b.Name"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := compileHint(tc.out)
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("hint should contain %q, got: %q", w, got)
				}
			}
		})
	}
	for _, other := range []string{"", "x.go:3:1: syntax error: unexpected }", "undefined: foo"} {
		if got := compileHint(other); got != "" {
			t.Errorf("compileHint(%q) = %q, want nothing for a different failure", other, got)
		}
	}
}

// End to end: the hints reach the report beside the verdict they explain.
func TestMutationTest_ReportCarriesTheInvalidHints(t *testing.T) {
	env := newMutationEnv(t, "func f() {\n\tif ok {\n\t\t\tdo()\n\t}\n}\n")
	env.commitAll(t)
	out, err := env.run(t, "\tif ok {\n\t\tdo()\n\t}", "\tif ok {\n\t}")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "line 2 of old_string has 2 tabs where file line 3 has 3 tabs") {
		t.Errorf("the report should name the drifted line:\n%s", out)
	}

	env = newMutationEnv(t, "total := 1\nuse(total)\n")
	env.installScript(t, env.compileScript,
		`grep -q "BROKEN" "$(dirname "$0")/target.txt" && { echo 'pkg/x.go:2:5: declared and not used: total'; exit 2; }; exit 0`)
	env.commitAll(t)
	out, err = env.run(t, "use(total)", "BROKEN")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, `leaves "total" declared and not used`) {
		t.Errorf("the report should name the unused variable:\n%s", out)
	}
}
