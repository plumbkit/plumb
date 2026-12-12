package tools

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/plumbkit/plumb/internal/textfmt"
)

// mutationtest_hints.go says how to FIX an INVALID mutant. An invalid verdict proves
// nothing, so the caller's next step is always to correct the mutant and run again,
// and a bare "old_string not found" or a compile error buried in tool output leaves
// them to find out what was wrong by trial: which line of a multi-line old_string
// missed, or which variable the mutant left unused. These hints name it.

// maxAmbiguousLines is how many match positions an "appears more than once" hint
// lists before it says "and N more".
const maxAmbiguousLines = 5

// notAppliedHint explains a mutant whose old_string matched nowhere in the file: the
// line that drifted, when the drift is leading whitespace (the usual cause: a tab
// depth lost between the file and the JSON), and the nearest region of the file as a
// diff. withhold replaces the file's text with the sensitive-path marker, as it does
// for edit_file's near-match hint. "" when the file has nothing similar.
func notAppliedHint(content, old, display string, withhold bool) string {
	old = matchLineEndings(old, content)
	var b strings.Builder
	if !withhold {
		if note := indentDriftNote(content, old); note != "" {
			b.WriteString("    hint: " + note + "\n")
		}
	}
	if hint := closestRegionHint(content, old, display, withhold); hint != "" {
		b.WriteString(indentBlock(strings.TrimRight(hint, "\n"), "    ") + "\n")
	}
	return b.String()
}

// closestRegionHint is the nearest region of the file to a mutant's old_string: as a
// diff, or, for a path whose content a response withholds, as line numbers alone.
// edit_file's own withheld hint offers a RANGE-mode retry, which mutation_test does
// not have: a mutant is an old_string and a new_string, so the only retry is a
// corrected old_string, and the lines say where to look.
func closestRegionHint(content, old, display string, withhold bool) string {
	if !withhold {
		return closestMatchDiff(content, old, display, false)
	}
	r, ok := locateClosest(content, old)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%s\n  %s\n  Correct old_string to match lines %d\u2013%d exactly and run again; no file content is shown for a sensitive path.\n",
		r.position(), withheldSensitiveNote, r.start+1, r.end)
}

// indentDriftNote names the first line of old that matches the file's nearest
// region except for its leading whitespace, with both indents spelled out: "line 3 of
// old_string has 3 tabs where file line 41 has 4 tabs". "" when no line differs
// only in indentation there.
func indentDriftNote(content, old string) string {
	oldLines, contentLines := diffSplitLines(old), diffSplitLines(content)
	start, score := bestClosestWindow(oldLines, contentLines)
	if start < 0 || score < minClosestSimilarity {
		return ""
	}
	for i, ol := range oldLines {
		if start+i >= len(contentLines) {
			break
		}
		cl := contentLines[start+i]
		if ol != cl && strings.TrimSpace(ol) != "" && strings.TrimSpace(ol) == strings.TrimSpace(cl) {
			return fmt.Sprintf("line %d of old_string has %s where file line %d has %s: the text matches but the indentation does not. "+
				"Copy the lines from read_file (it reports the file's indent style), or make old_string a single line.",
				i+1, describeIndent(leadingSpace(ol)), start+i+1, describeIndent(leadingSpace(cl)))
		}
	}
	return ""
}

// leadingSpace is the run of spaces and tabs a line starts with.
func leadingSpace(line string) string {
	return line[:len(line)-len(strings.TrimLeft(line, " \t"))]
}

// describeIndent spells a leading-whitespace run out in words: "no indentation",
// "3 tabs", "8 spaces", "1 tab and 4 spaces".
func describeIndent(ws string) string {
	tabs := strings.Count(ws, "\t")
	spaces := len(ws) - tabs
	var parts []string
	if tabs > 0 {
		parts = append(parts, fmt.Sprintf("%d %s", tabs, textfmt.Plural(tabs, "tab", "tabs")))
	}
	if spaces > 0 {
		parts = append(parts, fmt.Sprintf("%d %s", spaces, textfmt.Plural(spaces, "space", "spaces")))
	}
	if len(parts) == 0 {
		return "no indentation"
	}
	return strings.Join(parts, " and ")
}

// ambiguousHint lists where an old_string that matched more than once matched, so
// the caller can see which line they meant and extend the text to make it unique.
func ambiguousHint(content, old string) string {
	old = matchLineEndings(old, content)
	var lines []string
	total := 0
	for from := 0; ; {
		i := strings.Index(content[from:], old)
		if i < 0 {
			break
		}
		at := from + i
		total++
		if len(lines) < maxAmbiguousLines {
			lines = append(lines, strconv.Itoa(1+strings.Count(content[:at], "\n")))
		}
		from = at + max(1, len(old))
	}
	if total < 2 {
		return ""
	}
	more := ""
	if total > len(lines) {
		more = fmt.Sprintf(" and %d more", total-len(lines))
	}
	return fmt.Sprintf("    hint: old_string matches at line %s%s. Add the line before or after it to old_string until only the line you mean matches.\n",
		strings.Join(lines, ", "), more)
}

// indentBlock prefixes every line of s with prefix.
func indentBlock(s, prefix string) string {
	return prefix + strings.ReplaceAll(s, "\n", "\n"+prefix)
}

// Go's compiler refuses a variable or an import that is no longer used, and a mutant
// that deletes the one use of either trips it: the mutant is invalid, not killed.
// Go 1.20 and later print "declared and not used: x"; earlier releases print "x
// declared but not used" (and, between them, "declared and not used").
var (
	unusedVarPattern    = regexp.MustCompile(`(?m)^(\S+?):(\d+):\d+: (?:declared (?:and|but) not used: (\w+)|(\w+) declared (?:and|but) not used)`)
	unusedImportPattern = regexp.MustCompile(`(?m)^(\S+?):(\d+):\d+: "([^"]+)" imported(?: as (\w+))? and not used`)
)

// compileHint reads a compile gate's output for the failures a mutant causes by
// removing the last use of something, and says how to keep the mutant compiling. ""
// when the output holds neither.
func compileHint(output string) string {
	if m := unusedVarPattern.FindStringSubmatch(output); m != nil {
		name := m[3]
		if name == "" {
			name = m[4]
		}
		return fmt.Sprintf("    hint: the mutant leaves %q declared and not used (%s:%s), which Go refuses. "+
			"Keep it referenced in new_string (for example a following `_ = %s`), or mutate the expression that reads it instead of deleting the read.\n",
			name, m[1], m[2], name)
	}
	if m := unusedImportPattern.FindStringSubmatch(output); m != nil {
		use := m[3]
		if m[4] != "" {
			use = m[4]
		} else if i := strings.LastIndex(use, "/"); i >= 0 {
			use = use[i+1:]
		}
		return fmt.Sprintf("    hint: the mutant removes the last use of the import %q (%s:%s), which Go refuses. "+
			"Keep a reference to it in new_string (for example `_ = %s.Name`), or mutate something other than the line that uses it.\n",
			m[3], m[1], m[2], use)
	}
	return ""
}
