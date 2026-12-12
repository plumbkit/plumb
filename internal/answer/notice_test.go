package answer

import (
	"regexp"
	"strings"
	"testing"
)

// leadGrammar is the promise in the package comment: every leading notice,
// whatever the site, is found by this one expression.
var leadGrammar = regexp.MustCompile(`^⚠ TRUNCATED — (\d+) of (\d+)(\+?) (\w+) shown`)

func TestLead_RendersTheGrammar(t *testing.T) {
	cases := []struct {
		name string
		cut  Cut
		want string
	}{
		{
			name: "a floor total, the old remedy and the narrowing parameters",
			cut:  Cut{Unit: "hits", Shown: 200, Total: 200, TotalIsFloor: true, Regrow: "max_results=N", Narrow: []string{"glob", "path", "pattern"}},
			want: "⚠ TRUNCATED — 200 of 200+ hits shown. More: none kept; re-run with max_results=N. Narrow: glob, path, pattern.",
		},
		{
			name: "sizes, and a kept copy instead of a re-run",
			cut:  Cut{Unit: "hits", Shown: 108, Total: 271, TotalIsFloor: true, ShownBytes: 9728, TotalBytes: 22835, Handle: "more:k7f3a2", Narrow: []string{"glob"}},
			want: "⚠ TRUNCATED — 108 of 271+ hits shown (9.5 KiB of 22.3 KiB). More: more:k7f3a2. Narrow: glob.",
		},
		{
			name: "an unknown total reads as a floor of what was shown",
			cut:  Cut{Unit: "nodes", Shown: 12, Total: -1, Regrow: "max_nodes=N"},
			want: "⚠ TRUNCATED — 12 of 12+ nodes shown. More: none kept; re-run with max_nodes=N.",
		},
		{
			name: "a cause alone, and nothing to regrow or narrow",
			cut:  Cut{Unit: "lines", Shown: 40, Total: 90, Cause: "the output budget"},
			want: "⚠ TRUNCATED — 40 of 90 lines shown (the output budget). More: none kept.",
		},
		{
			name: "sizes and a cause share one parenthesis",
			cut:  Cut{Unit: "files", Shown: 3, Total: 9, ShownBytes: 100, TotalBytes: 900, Cause: "search timed out after 30s", Regrow: "path=<subdirectory>"},
			want: "⚠ TRUNCATED — 3 of 9 files shown (100 B of 900 B; search timed out after 30s). More: none kept; re-run with path=<subdirectory>.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Lead(tc.cut)
			if got != tc.want {
				t.Errorf("Lead() =\n %q\nwant\n %q", got, tc.want)
			}
			if !leadGrammar.MatchString(got) {
				t.Errorf("Lead() = %q does not match the grammar %v", got, leadGrammar)
			}
		})
	}
}

// The control for every case above: a Cut that names no unit is not a cut, and
// renders nothing, so a caller can build one unconditionally.
func TestLead_AZeroCutRendersNothing(t *testing.T) {
	for _, c := range []Cut{{}, {Unit: "  "}, {Shown: 4, Total: 9, Regrow: "max_results=N"}} {
		if !c.IsZero() {
			t.Errorf("%+v: IsZero() = false, want true", c)
		}
		if got := Lead(c); got != "" {
			t.Errorf("Lead(%+v) = %q, want empty", c, got)
		}
		if got := Tail(c); got != "" {
			t.Errorf("Tail(%+v) = %q, want empty", c, got)
		}
	}
	if (Cut{Unit: "hits"}).IsZero() {
		t.Error("a Cut that names its unit is a cut")
	}
}

func TestLead_IsOneLineWhateverTheFieldsHold(t *testing.T) {
	c := Cut{
		Unit: "hits\nand more", Shown: 1, Total: 2,
		Cause:  "first\nsecond\r\nthird",
		Regrow: "max_results=N\n\nthen again",
		Handle: "",
		Narrow: []string{"glob\n", "  ", "path"},
	}
	got := Lead(c)
	if strings.ContainsAny(got, "\r\n") {
		t.Fatalf("Lead() spans lines: %q", got)
	}
	if !leadGrammar.MatchString(got) {
		t.Errorf("a unit with whitespace must still match the grammar's \\w+: %q", got)
	}
	if !strings.Contains(got, "Narrow: glob, path.") {
		t.Errorf("blank narrowing names must be dropped: %q", got)
	}
	for _, line := range []string{Tail(c), Tail(Cut{Unit: "hits", Handle: "more:a\nb"})} {
		if strings.ContainsAny(line, "\r\n") {
			t.Errorf("Tail() spans lines: %q", line)
		}
	}
}

func TestLead_ClampsNumbersThatCannotBeTrue(t *testing.T) {
	cases := []struct {
		name string
		cut  Cut
		want string
	}{
		{"a total below what was shown is raised to it", Cut{Unit: "hits", Shown: 9, Total: 4}, "9 of 9 hits shown"},
		{"a negative shown count is zero", Cut{Unit: "hits", Shown: -3, Total: 4}, "0 of 4 hits shown"},
		{"a total of zero is a count, raised to what was shown", Cut{Unit: "hits", Shown: 5, Total: 0}, "5 of 5 hits shown"},
		{"a negative total is the unknown one, and reads as a floor", Cut{Unit: "hits", Shown: 5, Total: -1}, "5 of 5+ hits shown"},
		{"more bytes shown than exist is the whole", Cut{Unit: "hits", Shown: 1, Total: 2, ShownBytes: 5000, TotalBytes: 2048}, "(2.0 KiB of 2.0 KiB)"},
		{"no total size, no size parenthesis", Cut{Unit: "hits", Shown: 1, Total: 2, ShownBytes: 5000}, "1 of 2 hits shown. More"},
		{"a size beside a total size", Cut{Unit: "hits", Shown: 1, Total: 2, ShownBytes: 512, TotalBytes: 2048}, "(512 B of 2.0 KiB)"},
		{"a negative shown size is zero bytes", Cut{Unit: "hits", Shown: 1, Total: 2, ShownBytes: -512, TotalBytes: 2048}, "(0 B of 2.0 KiB)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Lead(tc.cut); !strings.Contains(got, tc.want) {
				t.Errorf("Lead() = %q, want it to contain %q", got, tc.want)
			}
		})
	}
}

// A notice with no remedy is the failure the grammar exists to prevent, so the
// "More:" clause is present however little the site could offer.
func TestLead_AlwaysSaysHowToGetTheRest(t *testing.T) {
	for _, c := range []Cut{
		{Unit: "hits", Shown: 1, Total: 2},
		{Unit: "hits", Shown: 1, Total: 2, Regrow: "max_results=N"},
		{Unit: "hits", Shown: 1, Total: 2, Handle: "more:k7f3a2"},
	} {
		got := Lead(c)
		if !strings.Contains(got, ". More: ") {
			t.Errorf("Lead(%+v) = %q names no way to the rest", c, got)
		}
		if strings.Contains(got, "Narrow:") {
			t.Errorf("Lead(%+v) = %q names parameters the site never gave", c, got)
		}
	}
	// A handle wins over a regrow: it is the cheaper way, and the old remedy
	// would re-run the call from the top.
	got := Lead(Cut{Unit: "hits", Shown: 1, Total: 2, Handle: "more:k7f3a2", Regrow: "max_results=N"})
	if !strings.Contains(got, "More: more:k7f3a2.") || strings.Contains(got, "re-run") {
		t.Errorf("a kept copy must replace the re-run advice: %q", got)
	}
}

func TestTail_RepeatsOnlyTheRemedy(t *testing.T) {
	cases := []struct {
		name string
		cut  Cut
		want string
	}{
		{"a kept copy with sizes", Cut{Unit: "hits", Handle: "more:k7f3a2", ShownBytes: 9728, TotalBytes: 22835}, "# plumb-more: more:k7f3a2 holds 12.8 KiB more."},
		{"a kept copy of unknown size", Cut{Unit: "hits", Handle: "more:k7f3a2"}, "# plumb-more: more:k7f3a2 holds the rest."},
		{"a kept copy of no more than was shown", Cut{Unit: "hits", Handle: "more:k7f3a2", ShownBytes: 900, TotalBytes: 900}, "# plumb-more: more:k7f3a2 holds the rest."},
		// Sized so the unclamped figure reads differently: 2048 - (-1024) is 3.0 KiB, which
		// a clamp that was dropped would print; a shortfall of 5 bytes rounds to the same
		// 2.0 KiB either way and proved nothing.
		{"a negative shown size counts as none", Cut{Unit: "hits", Handle: "more:k7f3a2", ShownBytes: -1024, TotalBytes: 2048}, "# plumb-more: more:k7f3a2 holds 2.0 KiB more."},
		{"a shown size equal to the total leaves nothing more", Cut{Unit: "hits", Handle: "more:k7f3a2", ShownBytes: 2048, TotalBytes: 2048}, "# plumb-more: more:k7f3a2 holds the rest."},
		{"one byte unshown is a byte more", Cut{Unit: "hits", Handle: "more:k7f3a2", ShownBytes: 2047, TotalBytes: 2048}, "# plumb-more: more:k7f3a2 holds 1 B more."},
		{"the old remedy", Cut{Unit: "hits", Regrow: "max_results=N", Narrow: []string{"glob"}}, "# plumb-more: none kept; re-run with max_results=N."},
		{"narrowing only", Cut{Unit: "hits", Narrow: []string{"glob", "path"}}, "# plumb-more: none kept; narrow with glob, path."},
		{"nothing to offer", Cut{Unit: "hits"}, "# plumb-more: none kept."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Tail(tc.cut)
			if got != tc.want {
				t.Errorf("Tail() =\n %q\nwant\n %q", got, tc.want)
			}
			if !strings.HasPrefix(got, TailPrefix) {
				t.Errorf("Tail() = %q must open with %q", got, TailPrefix)
			}
		})
	}
}
