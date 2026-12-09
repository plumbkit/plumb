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
// three ways the retry must stay out of the way.
func TestSearchInFiles_RegexFallbackLeavesTodaysOutputWhenItCannotHelp(t *testing.T) {
	dir := searchFallbackDir(t, map[string]string{"a.txt": "alpha\nbeta\n"})
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"regex finds nothing either", map[string]any{"pattern": "zeta|omega"}},
		{"invalid regex", map[string]any{"pattern": "alpha|(beta"}},
		// "zzz|" is a valid regex that matches the empty string, so a retry would
		// match every line: worse than saying nothing matched.
		{"regex matches the empty string", map[string]any{"pattern": "zzz|"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.args["path"] = dir
			out := runSearchFallback(t, tc.args)
			if !strings.Contains(out, "No matches for") || !strings.Contains(out, "use_regex is false") {
				t.Errorf("want today's no-match output with its hint:\n%s", out)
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

	// An invalid regex leaves today's output.
	out, err = callReadFile(t, map[string]any{"file_path": path, "pattern": "foo|(bar"})
	if err != nil {
		t.Fatalf("read_file: %v", err)
	}
	if !strings.Contains(out, "No matches for") || !strings.Contains(out, "use_regex is false") || strings.Contains(out, wantRegexFallbackLabel) {
		t.Errorf("an invalid regex must keep the no-match output and hint:\n%s", out)
	}
}
