package textfmt

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestPlural(t *testing.T) {
	cases := []struct {
		n         int
		one, many string
		want      string
	}{
		{0, "file", "files", "files"},
		{1, "file", "files", "file"},
		{2, "file", "files", "files"},
		{-1, "file", "files", "files"},
		{1, "entry", "entries", "entry"},
		{3, "entry", "entries", "entries"},
	}
	for _, c := range cases {
		if got := Plural(c.n, c.one, c.many); got != c.want {
			t.Errorf("Plural(%d, %q, %q) = %q, want %q", c.n, c.one, c.many, got, c.want)
		}
	}

	// The int64 instantiation is the whole reason this is generic: the TUI
	// counts rows as int64 and could not share the tools package's int helper.
	if got := Plural(int64(1), "tool call", "tool calls"); got != "tool call" {
		t.Errorf("Plural(int64(1)) = %q, want %q", got, "tool call")
	}
	if got := Plural(int64(2), "tool call", "tool calls"); got != "tool calls" {
		t.Errorf("Plural(int64(2)) = %q, want %q", got, "tool calls")
	}
}

func TestEllipsis(t *testing.T) {
	cases := []struct {
		name string
		s    string
		n    int
		want string
	}{
		{"fits exactly", "abcde", 5, "abcde"},
		{"fits with room", "abc", 10, "abc"},
		{"trims", "abcdef", 5, "abcd…"},
		{"budget one", "abcdef", 1, "…"},
		{"budget zero", "abcdef", 0, ""},
		{"budget negative", "abcdef", -3, ""},
		{"empty input", "", 5, ""},
		// A multi-byte string whose byte length exceeds the budget but whose
		// rune count does not must come back untouched. Byte-slicing here is
		// exactly the bug this replaces.
		{"multibyte fits by runes", "日本語テスト", 6, "日本語テスト"},
		{"multibyte trims", "日本語テスト", 4, "日本語…"},
		{"emoji trims", "🌍🌎🌏🌐", 3, "🌍🌎…"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Ellipsis(c.s, c.n)
			if got != c.want {
				t.Errorf("Ellipsis(%q, %d) = %q, want %q", c.s, c.n, got, c.want)
			}
			if !utf8.ValidString(got) {
				t.Errorf("Ellipsis(%q, %d) produced invalid UTF-8: %q", c.s, c.n, got)
			}
			if n := utf8.RuneCountInString(got); c.n > 0 && n > c.n {
				t.Errorf("Ellipsis(%q, %d) = %q is %d runes, over budget", c.s, c.n, got, n)
			}
		})
	}
}

// TestEllipsis_NeverExceedsBudget sweeps every budget against multi-byte input
// so the "result fits a column n cells wide" contract is checked, not assumed.
func TestEllipsis_NeverExceedsBudget(t *testing.T) {
	const s = "aé日🌍bé日🌍cé日🌍"
	for n := range 20 {
		got := Ellipsis(s, n)
		if !utf8.ValidString(got) {
			t.Fatalf("Ellipsis(s, %d) produced invalid UTF-8: %q", n, got)
		}
		if c := utf8.RuneCountInString(got); c > n {
			t.Fatalf("Ellipsis(s, %d) = %q is %d runes, over budget", n, got, c)
		}
	}
}

func TestTruncateBytes(t *testing.T) {
	cases := []struct {
		name string
		s    string
		n    int
		want string
	}{
		{"fits", "abc", 10, "abc"},
		{"exact", "abc", 3, "abc"},
		{"trims ascii", "abcdef", 3, "abc"},
		{"zero budget", "abc", 0, ""},
		{"negative budget", "abc", -1, ""},
		// "é" is two bytes: a budget of 1 must back off to empty rather than
		// return a lone continuation byte.
		{"backs off one byte", "é", 1, ""},
		{"keeps whole rune", "aé", 3, "aé"},
		{"drops partial rune", "aé", 2, "a"},
		{"cjk boundary", "日本語", 4, "日"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := TruncateBytes(c.s, c.n)
			if got != c.want {
				t.Errorf("TruncateBytes(%q, %d) = %q, want %q", c.s, c.n, got, c.want)
			}
			if !utf8.ValidString(got) {
				t.Errorf("TruncateBytes(%q, %d) produced invalid UTF-8: %q", c.s, c.n, got)
			}
			if len(got) > max(c.n, 0) {
				t.Errorf("TruncateBytes(%q, %d) = %q is %d bytes, over budget", c.s, c.n, got, len(got))
			}
		})
	}
}

func TestClampBytes(t *testing.T) {
	cases := []struct {
		name   string
		s      string
		budget int
		want   string
	}{
		{"fits", "abc", 10, "abc"},
		{"zero budget", "abc", 0, "abc"},
		{"negative budget", "abc", -1, "abc"},
		{"trims ascii", "abcdefghij", 6, "abc…"},
		// The ellipsis itself is three bytes, so a budget at or under three
		// leaves no room for it and the marker is dropped.
		{"no room for marker", "abcdef", 3, "abc"},
		{"multibyte", "日本語テスト", 9, "日本…"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ClampBytes(c.s, c.budget)
			if got != c.want {
				t.Errorf("ClampBytes(%q, %d) = %q, want %q", c.s, c.budget, got, c.want)
			}
			if !utf8.ValidString(got) {
				t.Errorf("ClampBytes(%q, %d) produced invalid UTF-8: %q", c.s, c.budget, got)
			}
			if c.budget > 0 && len(got) > c.budget {
				t.Errorf("ClampBytes(%q, %d) = %q is %d bytes, over budget", c.s, c.budget, got, len(got))
			}
		})
	}
}

// TestClampBytes_NeverExceedsBudget is the property the *_bytes config knobs
// promise: whatever the input, the result fits the stated byte budget.
func TestClampBytes_NeverExceedsBudget(t *testing.T) {
	inputs := []string{
		"plain ascii text that is quite long indeed",
		"日本語のテキストはマルチバイトです",
		"mixed é ascii 日本語 🌍 emoji",
		strings.Repeat("🌍", 30),
	}
	for _, s := range inputs {
		for budget := 1; budget <= len(s)+2; budget++ {
			got := ClampBytes(s, budget)
			if len(got) > budget {
				t.Fatalf("ClampBytes(%q, %d) = %q is %d bytes, over budget", s, budget, got, len(got))
			}
			if !utf8.ValidString(got) {
				t.Fatalf("ClampBytes(%q, %d) produced invalid UTF-8: %q", s, budget, got)
			}
		}
	}
}

// TestClampBytesKept_IsAPrefixLengthOfTheInput pins the property callers
// report to a user: kept counts bytes of s, so s[:kept] is exactly what
// survived and s[kept:] is exactly what did not. len(clamped) answers a
// different question — it includes the ellipsis, which carries none of s.
func TestClampBytesKept_IsAPrefixLengthOfTheInput(t *testing.T) {
	inputs := []string{
		"plain ascii text that is quite long indeed",
		"日本語のテキストはマルチバイトです",
		"mixed é ascii 日本語 🌍 emoji",
		strings.Repeat("🌍", 30),
	}
	for _, s := range inputs {
		for budget := -1; budget <= len(s)+2; budget++ {
			clamped, kept := ClampBytesKept(s, budget)
			if kept < 0 || kept > len(s) {
				t.Fatalf("ClampBytesKept(%q, %d) kept = %d, out of range", s, budget, kept)
			}
			if !strings.HasPrefix(clamped, s[:kept]) {
				t.Fatalf("ClampBytesKept(%q, %d) = %q does not start with the first %d bytes", s, budget, clamped, kept)
			}
			if tail := clamped[kept:]; tail != "" && tail != "…" {
				t.Fatalf("ClampBytesKept(%q, %d) = %q carries %q past the input's bytes", s, budget, clamped, tail)
			}
			if !utf8.ValidString(s[:kept]) {
				t.Fatalf("ClampBytesKept(%q, %d) kept = %d cuts mid-rune", s, budget, kept)
			}
			if got := ClampBytes(s, budget); got != clamped {
				t.Fatalf("ClampBytes(%q, %d) = %q disagrees with ClampBytesKept = %q", s, budget, got, clamped)
			}
		}
	}
}

func TestHumanBytes(t *testing.T) {
	cases := []struct {
		b    int64
		want string
	}{
		{0, "0 B"},
		{512, "512 B"},
		{1023, "1023 B"},
		{1024, "1.0 KiB"},
		{1536, "1.5 KiB"},
		{1 << 20, "1.0 MiB"},
		{3 * (1 << 20), "3.0 MiB"},
		{1 << 30, "1.0 GiB"},
		{5 * (1 << 30), "5.0 GiB"},
	}
	for _, c := range cases {
		if got := HumanBytes(c.b); got != c.want {
			t.Errorf("HumanBytes(%d) = %q, want %q", c.b, got, c.want)
		}
	}
}

func TestHumanBytesCompact(t *testing.T) {
	// The compact form drops the fractional digit below GiB so several byte
	// columns fit side by side; GiB keeps it because the range is wide.
	cases := []struct {
		b    uint64
		want string
	}{
		{0, "0 B"},
		{512, "512 B"},
		{1024, "1 KiB"},
		{42 * 1024 * 1024, "42 MiB"},
		{1536 * 1024 * 1024, "1.5 GiB"},
	}
	for _, c := range cases {
		if got := HumanBytesCompact(c.b); got != c.want {
			t.Errorf("HumanBytesCompact(%d) = %q, want %q", c.b, got, c.want)
		}
	}
}

// TestHumanBytes_AcceptsEveryByteCountKind pins the generic instantiation: the
// copies this replaced took int64 and uint64 separately, which is what kept
// them apart.
func TestHumanBytes_AcceptsEveryByteCountKind(t *testing.T) {
	if got := HumanBytes(int64(2048)); got != "2.0 KiB" {
		t.Errorf("HumanBytes(int64) = %q", got)
	}
	if got := HumanBytes(uint64(2048)); got != "2.0 KiB" {
		t.Errorf("HumanBytes(uint64) = %q", got)
	}
	if got := HumanBytes(2048); got != "2.0 KiB" {
		t.Errorf("HumanBytes(int) = %q", got)
	}
}

func TestTerminalSafe(t *testing.T) {
	cases := []struct{ in, want string }{
		{"plain\ntext → ok", "plain\ntext → ok"},
		{"clear\x1b[2Jscreen", "clear^[[2Jscreen"},
		{"\x1b]52;c;ZXZpbA==\x07", "^[]52;c;ZXZpbA==^G"},
		{"a\tb", "a\tb"},
		{"crlf\r\n", "crlf^M\n"},
		{"del\x7f", "del^?"},
		{"c1\u009b31m", "c1�31m"},
		// A raw 0x9B byte (8-bit CSI), alone so no other control trips the
		// scrub: Go decodes it as U+FFFD, a terminal may read it as CSI.
		{"a\x9b2Jb", "a�2Jb"},
		{"literal � stays", "literal � stays"},
		// Bidirectional embeddings, overrides and isolates reorder the text around
		// them: a name "gnp.exe" written with an override reads "exe.png". Each
		// end of both ranges is scrubbed, the rune before and after is not.
		{"evil\u202etxt.exe", "evil�txt.exe"},
		{"\u2029\u202a\u202b\u202c\u202d\u202e\u202f", "\u2029�����\u202f"},
		{"\u2065\u2066\u2067\u2068\u2069\u206a", "\u2065����\u206a"},
		// Controls that only mark a direction, and right-to-left text itself, stay.
		{"a\u200eb\u200fc", "a\u200eb\u200fc"},
		{"שלום עולם", "שלום עולם"},
		// Zero-width characters have no glyph of their own: they can hide part of a
		// name or make two different names look identical, so each is shown as
		// U+FFFD like the bidi controls. The joiner is meaningful in an emoji
		// sequence, and the display loses a join it did not show anyway.
		{"a\u200bb", "a�b"},
		{"a\u200cb", "a�b"},
		{"a\u200db", "a�b"},
		{"a\ufeffb", "a�b"},
		{"👨\u200d👩", "👨�👩"},
	}
	for _, c := range cases {
		if got := TerminalSafe(c.in); got != c.want {
			t.Errorf("TerminalSafe(%q) = %q, want %q", c.in, got, c.want)
		}
		if got := TerminalSafe(c.in); strings.ContainsAny(got, "\x1b\x07\r\x7f\u009b\u202a\u202b\u202c\u202d\u202e\u2066\u2067\u2068\u2069\u200b\u200c\u200d\ufeff") || !utf8.ValidString(got) {
			t.Errorf("TerminalSafe(%q) still holds a control", c.in)
		}
	}
}

func TestTerminalSafeLine(t *testing.T) {
	in := "a.go\n  ∙ forged.go\tx\x1b[2J"
	got := TerminalSafeLine(in)
	if want := "a.go^J  ∙ forged.go x^[[2J"; got != want {
		t.Fatalf("TerminalSafeLine(%q) = %q, want %q", in, got, want)
	}
	if got := TerminalSafeLine("plain"); got != "plain" {
		t.Fatalf("plain text changed: %q", got)
	}
	// A single-line field is scrubbed of bidi controls too: a name must not be
	// displayed reordered.
	if got, want := TerminalSafeLine("photo\u202egpj.exe"), "photo�gpj.exe"; got != want {
		t.Fatalf("TerminalSafeLine kept a bidi override: %q, want %q", got, want)
	}
}
