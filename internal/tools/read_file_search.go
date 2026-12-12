package tools

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/plumbkit/plumb/internal/answer"
	"github.com/plumbkit/plumb/internal/textfmt"
)

// --- in-file search (pattern mode) ---------------------------------------
//
// When read_file is given a pattern it scans the whole file line-by-line and
// returns matching lines with their 1-based line numbers (and optional
// context), bounded by max_matches and a 200 KiB output cap. The file itself is
// never held in memory whole — only the emitted matches are — so a file well
// over the read cap stays searchable. This mirrors search_in_files' conventions
// (literal-by-default, smart-case) so agents carry one mental model across both.

const (
	readSearchDefaultMaxMatches = 200
	readSearchMaxMaxMatches     = 2000
	// Raised from 10 alongside search_in_files'. read_file's search output is
	// already bounded by maxReadFileBytes (matchCollector.budget), so the ceiling
	// was never the thing keeping the response small.
	readSearchMaxContextLines = 50
)

// matchLine is one emitted line in a search result: a match or a context line.
type matchLine struct {
	lineNo int
	text   string
}

// searchWithinFile implements pattern (grep-within-file) mode. It validates the
// search-specific arguments, restricts the scan to an optional start_line/
// end_line window, records the read (so strict mode is satisfied), and formats
// the bounded, labelled result.
func (t *ReadFile) searchWithinFile(ctx context.Context, fpath, concurrentNote string, a readFileArgs) (string, error) {
	if a.Limit != nil {
		return "", errors.New("read_file: pattern cannot be combined with limit — use max_matches to bound search output, and start_line/end_line to restrict the searched range")
	}
	if a.ContextLines < 0 || a.ContextLines > readSearchMaxContextLines {
		return "", badArgument(fmt.Errorf("read_file: context_lines must be between 0 and %d", readSearchMaxContextLines))
	}
	maxMatches := a.MaxMatches
	if maxMatches <= 0 {
		maxMatches = readSearchDefaultMaxMatches
	}
	if maxMatches > readSearchMaxMaxMatches {
		maxMatches = readSearchMaxMaxMatches
	}

	start := 0
	if a.StartLine != nil {
		start = *a.StartLine
	} else if a.Offset != nil {
		start = *a.Offset
	}
	end := 0
	if a.EndLine != nil {
		end = *a.EndLine
	}

	re, err := compileToolPattern("read_file", a.Pattern, useRegexOn(a.UseRegex), a.CaseSensitive)
	if err != nil {
		return "", err
	}

	matches, matchCount, scanned, truncated, snap, err := scanFileMatches(ctx, fpath, re, start, end, a.ContextLines, maxMatches)
	if err != nil {
		return "", err
	}
	if matchCount == 0 {
		if m, c, s, tr, sn, ok := retryScanAsRegex(ctx, fpath, a, start, end, maxMatches); ok {
			matches, matchCount, scanned, truncated, snap = m, c, s, tr, sn
			// From here on the search is a regex one: no literal-mode hint.
			regexOn := true
			a.UseRegex = &regexOn
			concurrentNote += "# plumb-note: " + regexFallbackLabel + "\n"
		}
	}
	t.readTracker(ctx).Record(fpath, snap.mtime, snap.sha)

	return t.formatSearchOutput(ctx, fpath, snap, concurrentNote, a, matches, matchCount, scanned, truncated, start, end), nil
}

// readHeader renders the plumb-read header line every read_file shape shares
// (whole file, window, pattern search), so the three cannot drift apart: the
// savings scorer and read_multiple_files parse this one line.
func readHeader(mtime, sha, indent, lines string, chars int, baseline int64) string {
	if sha != "" {
		return fmt.Sprintf("# plumb-read mtime=%s sha256=%s indent=%s lines=%s chars=%d baseline=%d\n", mtime, sha, indent, lines, chars, baseline)
	}
	return fmt.Sprintf("# plumb-read mtime=%s indent=%s lines=%s chars=%d baseline=%d\n", mtime, indent, lines, chars, baseline)
}

// linesField renders the header's lines= value: the lines this response carries
// and, when that is only a window of a longer file, how long the file is —
// "41 of 153" — so a slice never passes for the whole file. total is 0 when the
// file's length is unknown, which leaves the bare count.
func linesField(shown, total int) string {
	if total > shown {
		return fmt.Sprintf("%d of %d", shown, total)
	}
	return strconv.Itoa(shown)
}

// retryScanAsRegex rescans fpath as a regex after a literal scan matched nothing
// (see regexRetryMatcher for when that is warranted). ok is false, and the other
// results are zero, when no retry applies, it failed, or it matched nothing too:
// the caller then keeps the literal scan's answer.
func retryScanAsRegex(ctx context.Context, fpath string, a readFileArgs, start, end, maxMatches int) (matches []matchLine, matchCount, scanned int, truncated bool, snap fileSnapshot, ok bool) {
	retry := regexRetryMatcher(a.Pattern, a.UseRegex, a.CaseSensitive)
	if retry == nil {
		return nil, 0, 0, false, fileSnapshot{}, false
	}
	matches, matchCount, scanned, truncated, snap, err := scanFileMatches(ctx, fpath, retry, start, end, a.ContextLines, maxMatches)
	if err != nil || matchCount == 0 {
		return nil, 0, 0, false, fileSnapshot{}, false
	}
	return matches, matchCount, scanned, truncated, snap, true
}

// compileToolPattern builds the matcher for a tool's pattern mode: literal text
// by default (metacharacters quoted), Go RE2 regex when useRegex. Smart-case
// applies only when caseSensitive is nil — an explicit value wins, including
// false, which forces case-insensitivity for an uppercase pattern. Identical
// semantics to search_in_files, find_replace, and search_memories. `tool` names
// the caller in the invalid-regex error, so the refusal points at the tool that
// received the pattern: read_file and git's read-tier output window share this
// one matcher rather than growing a second copy of the same rules.
func compileToolPattern(tool, pattern string, useRegex bool, caseSensitive *bool) (*regexp.Regexp, error) {
	cs := !allLower(pattern)
	if caseSensitive != nil {
		cs = *caseSensitive
	}
	flags := ""
	if !cs {
		flags = "(?i)"
	}
	if useRegex {
		re, err := regexp.Compile(flags + pattern)
		if err != nil {
			// Report the pattern as the caller wrote it: the (?i) prefix is plumb's, and
			// would otherwise lead the position RE2 names.
			if _, bare := regexp.Compile(pattern); bare != nil {
				err = bare
			}
			return nil, invalidRegexError(tool, pattern, err)
		}
		return re, nil
	}
	return regexp.MustCompile(flags + regexp.QuoteMeta(pattern)), nil
}

// scanFileMatches streams fpath line-by-line and collects lines matching re,
// each with contextLines of surrounding context (like rg -C), restricted to the
// 1-based [start, end] window (0 means unbounded on that side). Collection stops
// once maxMatches matches are gathered or the assembled output would exceed the
// 200 KiB cap; either sets truncated. Returns the emitted lines (matches +
// context, in file order), the match count, the number of lines scanned, and
// whether the result was truncated.
// It returns the version of the file the scan read (read_snapshot.go), which is
// what the read records.
func scanFileMatches(ctx context.Context, fpath string, re *regexp.Regexp, start, end, contextLines, maxMatches int) (lines []matchLine, matchCount, scanned int, truncated bool, snap fileSnapshot, err error) {
	var c matchCollector
	snap, err = readSnapshot(fpath, func(r io.Reader) error {
		// Reject binaries via the same null-byte sniff read_file uses, feeding the
		// prefix back through io.MultiReader so no Seek is needed.
		sniff := make([]byte, binarySniffBytes)
		n, _ := io.ReadFull(r, sniff)
		sniff = sniff[:n]
		if bytes.IndexByte(sniff, 0) >= 0 {
			return fmt.Errorf("%q appears to be a binary file", fpath)
		}
		scanner := bufio.NewScanner(io.MultiReader(bytes.NewReader(sniff), r))
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024) // up to 4 MiB per line

		c, scanned = matchCollector{contextLines: contextLines, maxMatches: maxMatches, budget: maxReadFileBytes}, 0
		lineNo := 0
		for scanner.Scan() {
			lineNo++
			if lineNo&0xFFF == 0 {
				if cerr := ctx.Err(); cerr != nil {
					return cerr
				}
			}
			if start > 0 && lineNo < start {
				continue
			}
			if end > 0 && lineNo > end {
				break
			}
			scanned++
			text := scanner.Text()
			if !c.feed(matchLine{lineNo: lineNo, text: text}, re.MatchString(text)) {
				break
			}
		}
		return scanner.Err()
	})
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, 0, 0, false, fileSnapshot{}, cerr
		}
		return nil, 0, 0, false, fileSnapshot{}, fmt.Errorf("read_file: %w", err)
	}
	return c.lines, c.matchCount, scanned, c.truncated, snap, nil
}

// matchCollector accumulates matching lines and their surrounding context as
// scanFileMatches streams a file, keeping the scan loop simple. It maintains a
// before-context ring, a decrementing after-context counter, and a byte budget;
// feed reports whether scanning should continue.
type matchCollector struct {
	contextLines int
	maxMatches   int
	budget       int
	before       []matchLine // pending before-context ring
	after        int         // remaining after-context lines to emit
	lines        []matchLine
	matchCount   int
	truncated    bool
}

func (c *matchCollector) add(sl matchLine) {
	c.lines = append(c.lines, sl)
	c.budget -= len(sl.text) + 1
}

// feed processes one scanned line (matched reports whether it matches the
// pattern) and returns false when scanning should stop (match cap hit with a
// further match present, or the output byte budget exhausted).
func (c *matchCollector) feed(sl matchLine, matched bool) bool {
	switch {
	case matched:
		if c.matchCount >= c.maxMatches {
			c.truncated = true // a further match exists beyond the cap
			return false
		}
		for _, b := range c.before {
			c.add(b)
		}
		c.before = c.before[:0]
		c.add(sl)
		c.matchCount++
		c.after = c.contextLines
	case c.after > 0:
		c.add(sl)
		c.after--
	case c.contextLines > 0:
		c.before = append(c.before, sl)
		if len(c.before) > c.contextLines {
			c.before = c.before[1:]
		}
	}
	if c.budget <= 0 {
		c.truncated = true
		return false
	}
	return true
}

// formatSearchOutput assembles the search response: the plumb-read header (mtime
// + sha + indent classified over the matched text, so the agent knows what
// character to author old_string with), any concurrent-edit/out-of-workspace
// notes, a one-line search summary, then the gutter-rendered matches with rg
// style "--" separators between disjoint groups, and a truncation label when the
// output was bounded.
func (t *ReadFile) formatSearchOutput(ctx context.Context, fpath string, snap fileSnapshot, concurrentNote string, a readFileArgs, matches []matchLine, matchCount, scanned int, truncated bool, start, end int) string {
	rawText := searchRawText(matches)
	body := renderSearchBody(matches)
	var sb strings.Builder
	lines, chars := linesField(displayLineCount(body), snap.lines), utf8.RuneCountInString(body)
	sb.WriteString(readHeader(snap.mtime.Format(time.RFC3339Nano), snap.sha, classifyIndent(rawText), lines, chars, snap.size))
	// The second line, like read_file's own cut: the header stays first for the
	// savings scorer, and the notice still reads before anything it qualifies.
	if truncated && matchCount > 0 {
		sb.WriteString(answer.Lead(searchWithinFileCut(matches, matchCount)))
		sb.WriteByte('\n')
	}
	if concurrentNote != "" {
		sb.WriteString(concurrentNote)
	}
	if label := t.outsideLabel(ctx, fpath); label != "" {
		fmt.Fprintf(&sb, "# plumb-note: read-only — outside the workspace (%s); not editable\n", label)
	}

	rangeNote := ""
	if start > 0 || end > 0 {
		rangeNote = " within lines " + searchRangeLabel(start, end)
	}
	if matchCount == 0 {
		fmt.Fprintf(&sb, "# plumb-search: no matches for %q (scanned %d %s%s)\n\n", a.Pattern, scanned, textfmt.Plural(scanned, "line", "lines"), rangeNote)
		fmt.Fprintf(&sb, "No matches for %q in %s%s.", a.Pattern, filepath.Base(fpath), rangeNote)
		sb.WriteString(literalRegexHint(a.Pattern, useRegexOn(a.UseRegex), false))
		return sb.String()
	}

	countPhrase := fmt.Sprintf("%d %s", matchCount, textfmt.Plural(matchCount, "match", "matches"))
	if truncated {
		countPhrase = "first " + countPhrase
	}
	fmt.Fprintf(&sb, "# plumb-search: %s for %q (scanned %d %s%s)\n\n", countPhrase, a.Pattern, scanned, textfmt.Plural(scanned, "line", "lines"), rangeNote)
	sb.WriteString(body)
	if truncated {
		fmt.Fprintf(&sb, "\n… (search output truncated at %d %s — narrow the pattern, or restrict the scan with start_line/end_line)", matchCount, textfmt.Plural(matchCount, "match", "matches"))
	}
	sb.WriteString(literalRegexHint(a.Pattern, useRegexOn(a.UseRegex), true))
	return sb.String()
}

// searchRawText joins the matched/context line texts (no gutter) so indent
// classification reflects the file's real leading whitespace.
func searchRawText(matches []matchLine) string {
	var sb strings.Builder
	for i, m := range matches {
		if i > 0 {
			sb.WriteByte('\n')
		}
		sb.WriteString(m.text)
	}
	return sb.String()
}

// renderSearchBody prints each emitted line with its own 1-based line-number
// gutter (right-aligned to the widest line number), inserting an rg-style "--"
// separator between groups that are not contiguous.
func renderSearchBody(matches []matchLine) string {
	if len(matches) == 0 {
		return ""
	}
	width := len(strconv.Itoa(matches[len(matches)-1].lineNo))
	var sb strings.Builder
	prev := 0
	for i, m := range matches {
		if i > 0 && m.lineNo != prev+1 {
			sb.WriteString("--\n")
		}
		fmt.Fprintf(&sb, "%*d\t%s\n", width, m.lineNo, m.text)
		prev = m.lineNo
	}
	return sb.String()
}

// searchRangeLabel renders the restricted search window for the summary line.
func searchRangeLabel(start, end int) string {
	switch {
	case start > 0 && end > 0:
		return fmt.Sprintf("%d–%d", start, end)
	case start > 0:
		return fmt.Sprintf("%d–EOF", start)
	default:
		return fmt.Sprintf("1–%d", end)
	}
}
