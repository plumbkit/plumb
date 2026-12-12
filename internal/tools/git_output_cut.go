package tools

import (
	"fmt"
	"sort"
	"strings"

	"github.com/plumbkit/plumb/internal/answer"
	"github.com/plumbkit/plumb/internal/textfmt"
)

// maxGitLogLines bounds an unwindowed log or blame answer. The cap exists for the
// default call, where the caller named no lines; a window is exempt from it.
const maxGitLogLines = 200

// formatGitOutput caps a git answer and leads with a notice when it cut. It is
// formatGitOutputCut for a result no window has already cut.
func formatGitOutput(sub, result string, windowed bool) string {
	return formatGitOutputCut(sub, result, windowed, answer.Cut{})
}

// formatGitOutputCut is formatGitOutput for a result a window may already have
// cut (windowCut, the zero Cut when it did not). Two cuts on one answer are
// reported once: a second notice would send the reader to the first line to find
// the second.
//
// The log/blame line cap bounds an unbounded DEFAULT answer. A window is not that:
// the caller named the lines they want, so a pattern matching 300 of them must
// not have its tail silently dropped here.
func formatGitOutputCut(sub, result string, windowed bool, windowCut answer.Cut) string {
	whole := result
	var causes []string
	if !windowed && (sub == "log" || sub == "blame") {
		if result = keepFirstLines(result, maxGitLogLines); len(result) < len(whole) {
			causes = append(causes, fmt.Sprintf("cut at the %d-line %s cap", maxGitLogLines, sub))
		}
	}
	if len(result) > maxGitBytes {
		result = keepWholeLines(result, maxGitBytes)
		causes = append(causes, "cut at the "+textfmt.HumanBytes(maxGitBytes)+" response cap")
	}
	if strings.TrimSpace(result) == "" {
		return "(no output)"
	}
	if len(causes) == 0 {
		return withTruncationBanner(result, windowCut)
	}
	return withTruncationBanner(result, gitOutputCut(result, whole, strings.Join(causes, " and again "), windowed, windowCut))
}

// gitOutputCut describes a git answer the line or byte cap cut: kept is what is
// shown and whole the output before either cap. When a window already cut the
// answer too, its cause is kept beside this one.
func gitOutputCut(kept, whole, cause string, windowed bool, windowCut answer.Cut) answer.Cut {
	shown := displayLineCount(kept)
	c := answer.Cut{
		Unit: "lines", Shown: shown, Total: displayLineCount(whole),
		ShownBytes: len(kept), TotalBytes: len(whole),
		Cause:  cause,
		Narrow: []string{"pattern", "start_line", "end_line"},
	}
	switch {
	case windowed:
		// The lines the caller sees are a slice, so the line after them is not a
		// line number the caller can ask for: the way on is a smaller window.
		c.Regrow = "a narrower start_line/end_line or pattern window"
	case shown >= c.Total:
		// The cut fell inside the last line, so no later line exists to start from.
		c.Regrow = "a pattern, which selects lines: this one line is over the cap"
	default:
		c.Regrow = fmt.Sprintf("start_line=%d", shown+1)
	}
	if !windowCut.IsZero() {
		c.Cause += "; the window was also cut: " + windowCut.Cause
	}
	return c
}

// keepFirstLines returns the first n lines of s, or s whole when it has no more.
func keepFirstLines(s string, n int) string {
	idx := 0
	for range n {
		next := strings.IndexByte(s[idx:], '\n')
		if next < 0 {
			return s
		}
		idx += next + 1
	}
	if idx >= len(s) {
		return s
	}
	return s[:idx-1]
}

// keepWholeLines returns the longest prefix of s that fits budget bytes and ends
// at a line boundary, so a cut never leaves half a line or half a rune. A single
// line longer than the budget is cut on a rune boundary instead, so a result is
// never empty because one line was long.
func keepWholeLines(s string, budget int) string {
	if len(s) <= budget {
		return s
	}
	head := textfmt.TruncateBytes(s, budget)
	if s[len(head)] == '\n' {
		return head
	}
	if i := strings.LastIndexByte(head, '\n'); i > 0 {
		return head[:i]
	}
	return head
}

const (
	// maxStagedPaths and maxStagedSummaryBytes bound what a `git add` answers with.
	// The summary is feedback ("what is now staged"), not a listing: a stage of
	// several thousand paths (a vendored tree, a generated directory) once answered
	// with every one of them, over 300 KB, while git status and git diff already
	// list the paths in full for anyone who wants them.
	maxStagedPaths        = 40
	maxStagedSummaryBytes = 12 * 1024
)

// formatStagedSummary renders `git diff --cached --name-status` output as the
// feedback for add. A stage that fits answers as it always did: the count, then
// every path. A larger one leads with the cut notice, then counts the paths by
// status, then lists the first few, all within maxStagedSummaryBytes.
func formatStagedSummary(nameStatus string) string {
	trimmed := strings.TrimSpace(nameStatus)
	if trimmed == "" {
		return "nothing staged"
	}
	lines := strings.Split(trimmed, "\n")
	if len(lines) <= maxStagedPaths && len(trimmed) <= maxStagedSummaryBytes {
		return fmt.Sprintf("staged %d file(s):\n%s", len(lines), trimmed)
	}

	counts := fmt.Sprintf("staged %d file(s): %s", len(lines), stagedStatusCounts(lines))
	listed := strings.Join(lines[:min(len(lines), maxStagedPaths)], "\n")

	// The notice is sized from a first estimate of how many paths are shown, then
	// the listing is cut to what is left of the budget; the line count the notice
	// states is recomputed from the listing it sits above.
	cut := stagedCut(len(lines), min(len(lines), maxStagedPaths))
	room := max(0, maxStagedSummaryBytes-len(answer.Lead(cut))-len(counts)-len("\n\n\n"))
	listed = keepWholeLines(listed, room)
	shown := 0
	if listed != "" {
		shown = strings.Count(listed, "\n") + 1
	}
	return answer.Lead(stagedCut(len(lines), shown)) + "\n\n" + counts + "\n" + listed
}

// stagedCut describes a stage summary that lists shown of total paths.
func stagedCut(total, shown int) answer.Cut {
	return answer.Cut{
		Unit: "files", Shown: shown, Total: total,
		Cause:  fmt.Sprintf("the summary lists at most %d paths in %s", maxStagedPaths, textfmt.HumanBytes(maxStagedSummaryBytes)),
		Regrow: fmt.Sprintf("the git tool: subcommand=diff, args=[--cached --name-status], start_line=%d", shown+1),
		Narrow: []string{"a path after -- in args"},
	}
}

// stagedStatusCounts tallies name-status lines by their status letter ("R100" and
// "R087" are both renames), in git's own order of familiarity, then any other.
func stagedStatusCounts(lines []string) string {
	byStatus := map[byte]int{}
	for _, l := range lines {
		if l != "" {
			byStatus[l[0]]++
		}
	}
	order := []byte("AMDRCTU")
	var rest []byte
	for s := range byStatus {
		if !strings.ContainsRune("AMDRCTU", rune(s)) {
			rest = append(rest, s)
		}
	}
	sort.Slice(rest, func(i, j int) bool { return rest[i] < rest[j] })
	var parts []string
	for _, s := range append(order, rest...) {
		if n := byStatus[s]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %c", n, s))
		}
	}
	return strings.Join(parts, ", ")
}
