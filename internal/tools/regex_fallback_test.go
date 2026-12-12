package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const wantRegexFallbackLabel = "no literal match; matched as a regex instead"

func searchFallbackDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func runSearchFallback(t *testing.T, args map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	out, err := NewSearchInFiles(nil, nil, nil, 0).Execute(context.Background(), raw)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	return out
}

// TestSearchInFiles_RegexFallback pins the zero-hit retry: a literal search
// that found nothing, whose pattern carries regex syntax, is retried once as a
// regex rather than answering "No matches" and leaving the agent to repeat the
// call with use_regex.
func TestSearchInFiles_RegexFallback(t *testing.T) {
	dir := searchFallbackDir(t, map[string]string{
		"a.txt": "foo here\nnothing\nbar here\n",
		"b.txt": "xray\nnot x\nGet(arg)\n",
	})
	for _, tc := range []struct {
		name    string
		pattern string
		want    []string // substrings the output must carry
		notWant []string
	}{
		{"alternation", "foo|bar", []string{"foo here", "bar here"}, []string{"nothing"}},
		{"anchor", "^x", []string{"xray"}, []string{"not x"}},
		{"escaped paren", `Get\(`, []string{"Get(arg)"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := runSearchFallback(t, map[string]any{"pattern": tc.pattern, "path": dir})
			if !strings.HasPrefix(out, "Note: "+wantRegexFallbackLabel) {
				t.Errorf("the output should lead with the fallback label:\n%s", out)
			}
			for _, w := range tc.want {
				if !strings.Contains(out, w) {
					t.Errorf("missing %q:\n%s", w, out)
				}
			}
			for _, w := range tc.notWant {
				if strings.Contains(out, w) {
					t.Errorf("unexpected %q:\n%s", w, out)
				}
			}
			if strings.Contains(out, "No matches") || strings.Contains(out, "matched literally") {
				t.Errorf("a result found by the retry must not also carry the no-match text or the literal hint:\n%s", out)
			}
		})
	}
}

// TestSearchInFiles_RegexFallbackNeverOverridesALiteralHit pins literal intent:
// a pattern that matches as text keeps its exact meaning and gets no label,
// even though read as a regex it would match other lines too.
func TestSearchInFiles_RegexFallbackNeverOverridesALiteralHit(t *testing.T) {
	dir := searchFallbackDir(t, map[string]string{"a.txt": "a|b literal\nplain a\nplain b\n"})
	out := runSearchFallback(t, map[string]any{"pattern": "a|b", "path": dir})
	if strings.Contains(out, wantRegexFallbackLabel) {
		t.Errorf("a literal hit must not be relabelled:\n%s", out)
	}
	if !strings.Contains(out, "a|b literal") || strings.Contains(out, "plain a") || strings.Contains(out, "plain b") {
		t.Errorf("only the literal line may match:\n%s", out)
	}
}

// TestSearchInFiles_RegexFallbackLeavesTodaysOutputWhenItCannotHelp covers the
// three ways the retry must stay out of the way. Each keeps the no-match answer and
// carries the note that fits why the retry did not help: both readings were tried,
// the pattern is not a regex at all, or it was never retried.
func TestSearchInFiles_RegexFallbackLeavesTodaysOutputWhenItCannotHelp(t *testing.T) {
	dir := searchFallbackDir(t, map[string]string{"a.txt": "alpha\nbeta\n"})
	for _, tc := range []struct {
		name     string
		args     map[string]any
		wantNote string
	}{
		{"regex finds nothing either", map[string]any{"pattern": "zeta|omega"}, "tried both as literal text and as a Go RE2 regex"},
		{"invalid regex", map[string]any{"pattern": "alpha|(beta"}, "does not compile (missing closing )"},
		// "zzz|" is a valid regex that matches the empty string, so a retry would
		// match every line: worse than saying nothing matched.
		{"regex matches the empty string", map[string]any{"pattern": "zzz|"}, "use_regex is false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.args["path"] = dir
			out := runSearchFallback(t, tc.args)
			if !strings.Contains(out, "No matches for") || !strings.Contains(out, tc.wantNote) {
				t.Errorf("want the no-match output with the note %q:\n%s", tc.wantNote, out)
			}
			if strings.Contains(out, wantRegexFallbackLabel) {
				t.Errorf("no label expected:\n%s", out)
			}
		})
	}
}

// TestSearchInFiles_ExplicitRegexIsNeverRelabelled pins that use_regex:true
// searches are untouched.
func TestSearchInFiles_ExplicitRegexIsNeverRelabelled(t *testing.T) {
	dir := searchFallbackDir(t, map[string]string{"a.txt": "foo here\nbar here\n"})
	out := runSearchFallback(t, map[string]any{"pattern": "foo|bar", "path": dir, "use_regex": true})
	if strings.Contains(out, wantRegexFallbackLabel) || strings.Contains(out, "No matches") {
		t.Errorf("an explicit regex search is not a fallback:\n%s", out)
	}
}

// TestSearchInFiles_RegexFallbackOnASingleFile covers the path-names-a-file
// branch, which prefixes its own note.
func TestSearchInFiles_RegexFallbackOnASingleFile(t *testing.T) {
	dir := searchFallbackDir(t, map[string]string{"a.txt": "foo here\nbar here\n"})
	out := runSearchFallback(t, map[string]any{"pattern": "foo|bar", "path": filepath.Join(dir, "a.txt")})
	if !strings.Contains(out, "path was a file") || !strings.Contains(out, wantRegexFallbackLabel) ||
		!strings.Contains(out, "foo here") || !strings.Contains(out, "bar here") {
		t.Errorf("want the file note, the label and both matches:\n%s", out)
	}
}

// TestReadFile_Search_RegexFallback is the same retry in read_file's pattern
// mode, whose header lines are "# plumb-*" comments.
func TestReadFile_Search_RegexFallback(t *testing.T) {
	path := writeTextFile(t, "foo here\nnothing\nbar here\n")

	out, err := callReadFile(t, map[string]any{"file_path": path, "pattern": "foo|bar"})
	if err != nil {
		t.Fatalf("read_file: %v", err)
	}
	if !strings.HasPrefix(out, "# plumb-read ") {
		t.Errorf("the plumb-read header must stay first:\n%s", out)
	}
	if !strings.Contains(out, "# plumb-note: "+wantRegexFallbackLabel) {
		t.Errorf("missing the fallback label:\n%s", out)
	}
	if !strings.Contains(out, "# plumb-search: 2 matches") || !strings.Contains(out, "bar here") || strings.Contains(out, "nothing") {
		t.Errorf("want the two regex matches only:\n%s", out)
	}
	if strings.Contains(out, "matched literally") {
		t.Errorf("a retried result must not carry the literal hint:\n%s", out)
	}

	// A literal hit keeps its exact meaning.
	lit := writeTextFile(t, "a|b literal\nplain a\n")
	out, err = callReadFile(t, map[string]any{"file_path": lit, "pattern": "a|b"})
	if err != nil {
		t.Fatalf("read_file: %v", err)
	}
	if strings.Contains(out, wantRegexFallbackLabel) || !strings.Contains(out, "# plumb-search: 1 match") {
		t.Errorf("a literal hit must stay literal:\n%s", out)
	}

	// An invalid regex is not retried, and the note says why use_regex cannot help.
	out, err = callReadFile(t, map[string]any{"file_path": path, "pattern": "foo|(bar"})
	if err != nil {
		t.Fatalf("read_file: %v", err)
	}
	if !strings.Contains(out, "No matches for") || !strings.Contains(out, "does not compile (missing closing )") || strings.Contains(out, wantRegexFallbackLabel) {
		t.Errorf("an invalid regex must keep the no-match output and say it does not compile:\n%s", out)
	}
}

// weakTierCases are ordinary code fragments that merely LOOK like a regex.
// Each file holds the line the regex reading would wrongly return.
var weakTierCases = []struct {
	name, pattern, file, wrongLine string
}{
	{"index", "args[0]", "args0\n", "args0"},
	{"call", "foo(bar)", "foobar\n", "foobar"},
	{"class", "[x]", "xray\n", "xray"},
	{"quantifier", "x{2}", "xx\n", "xx"},
	{"trailing dollar", "end$", "the end\n", "the end"},
}

// TestSearchInFiles_WeakTierNeverRetries pins that a pattern whose only regex
// syntax is common in ordinary code is not retried: the retry would change the
// answer (`args[0]` -> lines with `args0`), so the honest "No matches" and its
// hint stand.
func TestSearchInFiles_WeakTierNeverRetries(t *testing.T) {
	for _, tc := range weakTierCases {
		t.Run(tc.name, func(t *testing.T) {
			dir := searchFallbackDir(t, map[string]string{"a.txt": tc.file})
			out := runSearchFallback(t, map[string]any{"pattern": tc.pattern, "path": dir})
			if !strings.Contains(out, "No matches for") || !strings.Contains(out, "use_regex is false") {
				t.Errorf("want today's no-match output with its hint:\n%s", out)
			}
			if strings.Contains(out, wantRegexFallbackLabel) || strings.Contains(out, tc.wrongLine) {
				t.Errorf("the weak tier must not retry:\n%s", out)
			}
		})
	}
}

// TestReadFile_Search_WeakTierNeverRetries is the same for read_file's pattern mode.
func TestReadFile_Search_WeakTierNeverRetries(t *testing.T) {
	for _, tc := range weakTierCases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := callReadFile(t, map[string]any{"file_path": writeTextFile(t, tc.file), "pattern": tc.pattern})
			if err != nil {
				t.Fatalf("read_file: %v", err)
			}
			if !strings.Contains(out, "No matches for") || !strings.Contains(out, "use_regex is false") {
				t.Errorf("want today's no-match output with its hint:\n%s", out)
			}
			if strings.Contains(out, wantRegexFallbackLabel) || strings.Contains(out, "# plumb-search: 1 match") {
				t.Errorf("the weak tier must not retry:\n%s", out)
			}
		})
	}
}

// TestRegexFallback_ExplicitFalseStaysLiteral pins that use_regex:false is a
// decision, not a default: the same alternation that is retried when the key is
// absent is left alone when the caller said false, in every tool that retries.
func TestRegexFallback_ExplicitFalseStaysLiteral(t *testing.T) {
	body := "foo here\nbar here\n"

	dir := searchFallbackDir(t, map[string]string{"a.txt": body})
	out := runSearchFallback(t, map[string]any{"pattern": "foo|bar", "path": dir, "use_regex": false})
	if !strings.Contains(out, "No matches for") || strings.Contains(out, wantRegexFallbackLabel) {
		t.Errorf("search_in_files: explicit use_regex:false must not retry:\n%s", out)
	}

	out, err := callReadFile(t, map[string]any{"file_path": writeTextFile(t, body), "pattern": "foo|bar", "use_regex": false})
	if err != nil {
		t.Fatalf("read_file: %v", err)
	}
	if !strings.Contains(out, "No matches for") || strings.Contains(out, wantRegexFallbackLabel) {
		t.Errorf("read_file: explicit use_regex:false must not retry:\n%s", out)
	}

	// read_multiple_files forwards the key as-is, so an omitted one still retries
	// and an explicit false does not.
	path := writeTextFile(t, body)
	for _, tc := range []struct {
		name      string
		args      map[string]any
		wantRetry bool
	}{
		{"omitted", map[string]any{"paths": []string{path}, "pattern": "foo|bar"}, true},
		{"explicit false", map[string]any{"paths": []string{path}, "pattern": "foo|bar", "use_regex": false}, false},
	} {
		out, err := NewReadMultipleFiles(nil).Execute(context.Background(), mustJSON(tc.args))
		if err != nil {
			t.Fatalf("read_multiple_files %s: %v", tc.name, err)
		}
		if got := strings.Contains(out, wantRegexFallbackLabel); got != tc.wantRetry {
			t.Errorf("read_multiple_files %s: retried=%v, want %v:\n%s", tc.name, got, tc.wantRetry, out)
		}
	}
}

// TestRegexFallback_ForwardsExplicitCaseSensitive pins that the retry compiles
// with the caller's case_sensitive rather than falling back to smart-case, in
// both directions: an explicit false finds the lower-case line for an
// upper-case pattern, and an explicit true misses the upper-case line for a
// lower-case one (smart-case alone would match it).
func TestRegexFallback_ForwardsExplicitCaseSensitive(t *testing.T) {
	for _, tc := range []struct {
		name, pattern, body string
		caseSensitive       bool
		wantMatch           bool
	}{
		{"false finds the other case", "Foo|Zzz", "foo here\n", false, true},
		{"true misses the other case", "foo|zzz", "FOO here\n", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := searchFallbackDir(t, map[string]string{"a.txt": tc.body})
			out := runSearchFallback(t, map[string]any{"pattern": tc.pattern, "path": dir, "case_sensitive": tc.caseSensitive})
			if got := strings.Contains(out, wantRegexFallbackLabel); got != tc.wantMatch {
				t.Errorf("search_in_files: retried=%v, want %v:\n%s", got, tc.wantMatch, out)
			}

			out, err := callReadFile(t, map[string]any{"file_path": writeTextFile(t, tc.body), "pattern": tc.pattern, "case_sensitive": tc.caseSensitive})
			if err != nil {
				t.Fatalf("read_file: %v", err)
			}
			if got := strings.Contains(out, wantRegexFallbackLabel); got != tc.wantMatch {
				t.Errorf("read_file: retried=%v, want %v:\n%s", got, tc.wantMatch, out)
			}
		})
	}
}

// TestReadFile_Search_RegexFallbackThatFindsNothingEither pins read_file's
// zero-result retry: a regex that matches nothing too must leave today's
// no-match output, with its hint and no fallback label.
func TestReadFile_Search_RegexFallbackThatFindsNothingEither(t *testing.T) {
	out, err := callReadFile(t, map[string]any{"file_path": writeTextFile(t, "alpha\nbeta\n"), "pattern": "zeta|omega"})
	if err != nil {
		t.Fatalf("read_file: %v", err)
	}
	if !strings.Contains(out, "# plumb-search: no matches for") || !strings.Contains(out, "No matches for") || !strings.Contains(out, "use_regex is false") {
		t.Errorf("want the no-match output and its hint:\n%s", out)
	}
	if strings.Contains(out, wantRegexFallbackLabel) || strings.Contains(out, "plumb-note") {
		t.Errorf("no label expected when the retry finds nothing:\n%s", out)
	}
}

// TestRegexRetryMatcher_Eligibility pins the retry's gate in one place: only an
// omitted use_regex is eligible, and only strong or escaped syntax qualifies.
func TestRegexRetryMatcher_Eligibility(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		name     string
		pattern  string
		useRegex *bool
		want     bool
	}{
		{"alternation omitted", "a|b", nil, true},
		{"alternation explicit false", "a|b", &no, false},
		{"alternation explicit true", "a|b", &yes, false},
		{"escaped paren", `Get\(`, nil, true},
		{"weak class", "args[0]", nil, false},
		{"plain text", "abc", nil, false},
		{"matches empty", "a|", nil, false},
		{"invalid", "a|(b", nil, false},
		// A bar with space on both sides is a bitwise or or a pipe, not alternation.
		{"spaced bar", "flags | mask", nil, false},
		{"several spaced bars", "a | b | c", nil, false},
		{"adjacent spaced bars", "a | | b", nil, false},
		{"spaced bar beside real syntax", `flags | Get\(`, nil, true},
		{"half-spaced bar is alternation", "flags |mask", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := regexRetryMatcher(tc.pattern, tc.useRegex, nil) != nil; got != tc.want {
				t.Errorf("regexRetryMatcher(%q) retry=%v, want %v", tc.pattern, got, tc.want)
			}
		})
	}
}

// TestRegexFallback_SchemasDeclareNoUseRegexDefault: a client that fills in
// schema defaults would send use_regex:false on every call, and an explicit
// false turns the retry off, so the schemas must not declare one.
func TestRegexFallback_SchemasDeclareNoUseRegexDefault(t *testing.T) {
	for name, schema := range map[string]json.RawMessage{
		"search_in_files":     (&SearchInFiles{}).InputSchema(),
		"read_file":           (&ReadFile{}).InputSchema(),
		"read_multiple_files": (&ReadMultipleFiles{}).InputSchema(),
	} {
		var s struct {
			Properties map[string]map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(schema, &s); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		prop, ok := s.Properties["use_regex"]
		if !ok {
			t.Fatalf("%s: no use_regex property", name)
		}
		if _, has := prop["default"]; has {
			t.Errorf("%s: use_regex declares a default; a client filling it would disable the regex retry", name)
		}
	}
}
