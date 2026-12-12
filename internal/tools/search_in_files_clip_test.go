package tools

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// A changelog bullet or a minified bundle is one line of thousands of characters.
// Shown whole, a handful of them spent the output budget and hid every other hit,
// so a line over the clip threshold is cut to a window around the match.
func TestSearchInFiles_LongLineIsClippedAroundTheMatch(t *testing.T) {
	line := strings.Repeat("a", 1000) + "NEEDLE" + strings.Repeat("b", 1000)
	dir := searchFallbackDir(t, map[string]string{"a.txt": "before\n" + line + "\nafter\n"})
	out := runSearchFallback(t, map[string]any{"pattern": "NEEDLE", "path": dir})

	if !strings.Contains(out, "NEEDLE") {
		t.Fatalf("the match must stay in the window:\n%s", out)
	}
	if len(out) > 3*searchClipBytes {
		t.Errorf("a 2 KB line cost %d bytes of output, want about %d:\n%s", len(out), searchClipBytes, out)
	}
	if !strings.Contains(out, "2:> …") || !strings.Contains(out, "b…\n") {
		t.Errorf("both cut sides should carry an ellipsis:\n%s", out)
	}
	if !strings.Contains(out, "1 long line(s) clipped") {
		t.Errorf("the response should count the clipped line:\n%s", out)
	}
}

// Ordinary source is under the threshold and must read exactly as before: no
// ellipsis, no note.
func TestSearchInFiles_ShortLinesAreNeverClipped(t *testing.T) {
	line := strings.Repeat("a", searchClipBytes-len("NEEDLE")) + "NEEDLE"
	dir := searchFallbackDir(t, map[string]string{"a.txt": line + "\n"})
	out := runSearchFallback(t, map[string]any{"pattern": "NEEDLE", "path": dir})

	if !strings.Contains(out, line) {
		t.Errorf("a line at the threshold must be shown whole:\n%s", out)
	}
	if strings.Contains(out, "clipped") || strings.Contains(out, "…") {
		t.Errorf("an unclipped result must carry no clip note or ellipsis:\n%s", out)
	}
}

// A match near either end clips on one side only, and a match longer than the
// window starts the window at the match rather than centring on its middle.
func TestSearchInFiles_ClipWindowFollowsTheMatch(t *testing.T) {
	tail := strings.Repeat("z", 2000)
	for _, tc := range []struct {
		name    string
		line    string
		pattern string
		prefix  string // what the shown text must start with, after the line marker
		suffix  string // what it must end with
	}{
		{"match at the start", "NEEDLE" + tail, "NEEDLE", "NEEDLE", "z…"},
		{"match at the end", tail + "NEEDLE", "NEEDLE", "…z", "NEEDLE"},
		{"match longer than the window", "x" + strings.Repeat("Q", 1500) + "y", "Q+", "…Q", "Q…"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := searchFallbackDir(t, map[string]string{"a.txt": tc.line + "\n"})
			out := runSearchFallback(t, map[string]any{"pattern": tc.pattern, "path": dir, "use_regex": true})
			var shown string
			for _, l := range strings.Split(out, "\n") {
				if _, after, ok := strings.Cut(l, ":> "); ok {
					shown = after
				}
			}
			if !strings.HasPrefix(shown, tc.prefix) || !strings.HasSuffix(shown, tc.suffix) {
				t.Errorf("shown text should run %q ... %q, got %.20q ... %.20q", tc.prefix, tc.suffix, shown, shown[max(0, len(shown)-20):])
			}
			if n := len(shown); n > searchClipBytes+2*len("…") {
				t.Errorf("window is %d bytes, want at most %d", n, searchClipBytes+2*len("…"))
			}
		})
	}
}

// A context line is as long as any other: it is clipped too, from its start, since
// there is no match in it to keep in view.
func TestSearchInFiles_LongContextLineIsClipped(t *testing.T) {
	dir := searchFallbackDir(t, map[string]string{"a.txt": strings.Repeat("c", 3000) + "\nNEEDLE\n"})
	out := runSearchFallback(t, map[string]any{"pattern": "NEEDLE", "path": dir, "context_lines": 1})

	if len(out) > 3*searchClipBytes {
		t.Errorf("a 3 KB context line cost %d bytes of output:\n%.300s", len(out), out)
	}
	if !strings.Contains(out, "1:  ccc") || !strings.Contains(out, "2:> NEEDLE") {
		t.Errorf("want the clipped context line and the whole match line:\n%.300s", out)
	}
	if !strings.Contains(out, "1 long line(s) clipped") {
		t.Errorf("the context line should be counted:\n%.300s", out)
	}
}

// clipWindow is the one place a rune could be split: every cut it makes lands on a
// boundary, wherever the match sits relative to multi-byte runes.
func TestClipWindow_NeverSplitsARune(t *testing.T) {
	for offset := range 8 {
		data := []byte(strings.Repeat("a", offset) + strings.Repeat("é→", 600) + "NEEDLE" + strings.Repeat("ü→", 600))
		at := strings.Index(string(data), "NEEDLE")
		got := clipWindow(data, []int{at, at + len("NEEDLE")})
		if !utf8.ValidString(got) {
			t.Fatalf("offset %d: clipped text is not valid UTF-8: %q", offset, got)
		}
		if !strings.Contains(got, "NEEDLE") {
			t.Fatalf("offset %d: the match fell out of the window", offset)
		}
	}
}

// A search whose pattern RE2 cannot compile says what RE2 objected to and where, and
// what to do instead, rather than "error parsing regexp" with plumb's own flag
// prefix leading it.
func TestSearchInFiles_InvalidRegexNamesTheProblem(t *testing.T) {
	dir := searchFallbackDir(t, map[string]string{"a.txt": "formatOutput(x)\n"})
	for _, tc := range []struct {
		name, pattern string
		want          []string
	}{
		{"unbalanced paren", "formatOutput(", []string{"missing closing )", "`formatOutput(`", "omit use_regex"}},
		{"grep alternation", `foo\|bar(`, []string{`\| is a literal bar`}},
		{"word boundary", `\<word\>(`, []string{`no \< or \>`, `\b`}},
		{"lookahead", `foo(?=bar)`, []string{"no lookahead"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := mustJSON(map[string]any{"pattern": tc.pattern, "path": dir, "use_regex": true})
			_, err := NewSearchInFiles(nil, nil, nil, 0).Execute(t.Context(), raw)
			if err == nil {
				t.Fatal("an invalid regex must be refused")
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error should mention %q, got: %v", w, err)
				}
			}
			if strings.Contains(err.Error(), "(?i)") {
				t.Errorf("plumb's own case flag must not leak into the message: %v", err)
			}
		})
	}
}

// With use_regex omitted the pattern is searched as text, so an invalid regex is not
// an error; but the "Pass use_regex: true" advice would send the caller straight into
// one. The note says why the pattern cannot be a regex instead.
func TestSearchInFiles_UnparseableRegexLikeTextExplainsItself(t *testing.T) {
	dir := searchFallbackDir(t, map[string]string{"a.txt": "alpha\n"})
	out := runSearchFallback(t, map[string]any{"pattern": "formatOutput(|formatSearchOutput(", "path": dir})

	if !strings.Contains(out, "does not compile") || !strings.Contains(out, "missing closing )") {
		t.Errorf("the note should say the pattern is not a valid regex, and why:\n%s", out)
	}
	if strings.Contains(out, "Pass use_regex: true") {
		t.Errorf("use_regex: true would be refused for this pattern, so it must not be advised:\n%s", out)
	}
}

// When both readings were tried, say so: "matched literally, pass use_regex: true"
// would invite a call that cannot differ from the retry already made.
func TestSearchInFiles_NoMatchSaysBothReadingsWereTried(t *testing.T) {
	dir := searchFallbackDir(t, map[string]string{"a.txt": "alpha\nbeta\n"})
	out := runSearchFallback(t, map[string]any{"pattern": "zeta|omega", "path": dir})

	if !strings.Contains(out, "tried both as literal text and as a Go RE2 regex") {
		t.Errorf("the answer should say both readings were tried:\n%s", out)
	}
	if strings.Contains(out, "use_regex is false") || strings.Contains(out, "Pass use_regex") {
		t.Errorf("the literal-mode advice no longer applies:\n%s", out)
	}
}

// A window is worth its bytes only if it is the full width, with the match in the
// middle of it: context on both sides, and no short window when the match sits near
// the end of a long line.
func TestClipWindow_CentresTheMatchAndFillsTheWindow(t *testing.T) {
	core := func(s string) string { return strings.TrimSuffix(strings.TrimPrefix(s, "…"), "…") }
	const needle = "NEEDLE"
	for _, tc := range []struct {
		name         string
		before, tail int
		even         bool // the match has the same amount of text either side
	}{
		{"middle of the line", 1000, 1000, true},
		{"near the end", 1000, 50, false},
		{"near the start", 50, 1000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(strings.Repeat("a", tc.before) + needle + strings.Repeat("b", tc.tail))
			got := core(clipWindow(data, []int{tc.before, tc.before + len(needle)}))
			if len(got) != searchClipBytes {
				t.Errorf("the window is %d bytes, want the full %d", len(got), searchClipBytes)
			}
			left := strings.Index(got, needle)
			right := len(got) - left - len(needle)
			if tc.even && (left < 190 || right < 190 || left-right > 1 || right-left > 1) {
				t.Errorf("the match should sit in the middle, with %d bytes before it and %d after", left, right)
			}
		})
	}
}
