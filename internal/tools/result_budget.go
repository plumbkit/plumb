package tools

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// resultBudgetCharsPerToken converts a client's result limit in tokens to a
// byte budget. It is deliberately the dense end, not the average
// (clientcaps' 3.5 for code): the budget must hold for markup, which is what
// spilled. A 79 KB index.html read went over Claude Code's 25,000-token limit,
// so that HTML ran under 3.2 characters a token (PLAN-613).
const resultBudgetCharsPerToken = 2.5

// resultBudgetShare is the part of the client's limit the tool's own text may
// take, leaving room for the note below and for what the connection appends
// after it (path hints, a mailbox preview, a policy notice).
const resultBudgetShare = 0.9

// ResultBudgetBytes is the largest result, in bytes, that stays under a client
// limit of maxTokens. 0 means no limit is known: nothing is cut.
func ResultBudgetBytes(maxTokens int) int {
	if maxTokens <= 0 {
		return 0
	}
	return int(float64(maxTokens) * resultBudgetCharsPerToken * resultBudgetShare)
}

// gutterLine matches a numbered line as read_file prints it: the right-aligned
// line number, a tab, then the text.
var gutterLine = regexp.MustCompile(`^ *([0-9]+)\t`)

// FitResultBudget cuts a successful result that would overflow the client's
// MCP result limit (maxTokens, 0 for none known). Over that limit a client such
// as Claude Code does not show the result: it saves it to a file and hands the
// agent a path, which the agent then opens with its NATIVE read tool. That is a
// forced exit from plumb's lane, plus a turn. A cut result, with a note naming
// how to get the rest, keeps the agent here and is usually all it needed.
//
// The cut falls on a line boundary. For read_file it names the next line, so
// start_line continues the read exactly. JSON is left whole, because half a
// JSON document is worse than a spill, and so is a result already within
// budget. client names the client in the note. The bool reports a cut.
func FitResultBudget(tool, text, client string, maxTokens int) (string, bool) {
	budget := ResultBudgetBytes(maxTokens)
	if budget == 0 || len(text) <= budget {
		return text, false
	}
	if t := strings.TrimLeft(text, " \t\r\n"); strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[") {
		return text, false
	}
	const noteRoom = 512
	cut := text[:budget-noteRoom]
	if i := strings.LastIndexByte(cut, '\n'); i > 0 {
		cut = cut[:i+1]
	} else {
		cut += "\n"
	}
	kept, total := len(cut)/1024, len(text)/1024
	if tool == "read_file" {
		if last, ok := lastGutterLine(cut); ok {
			return cut + fmt.Sprintf("# plumb-note: response cut after line %d (%d of %d KiB): the whole of it is over "+
				"%s's MCP result limit (~%d tokens), and the client would save it to a file outside plumb's tools. "+
				"Continue with start_line=%d, or use file_outline for the structure.\n",
				last, kept, total, client, maxTokens, last+1), true
		}
	}
	return cut + fmt.Sprintf("# plumb-note: response cut at %d of %d KiB to fit %s's MCP result limit (~%d tokens), "+
		"which would otherwise save it to a file outside plumb's tools. The call itself completed; narrow it to "+
		"see the rest (a path, glob, max_results, line window or fewer files).\n", kept, total, client, maxTokens), true
}

// lastGutterLine returns the line number on the last numbered line of s.
func lastGutterLine(s string) (int, bool) {
	s = strings.TrimSuffix(s, "\n")
	for s != "" {
		line := s
		if i := strings.LastIndexByte(s, '\n'); i >= 0 {
			line, s = s[i+1:], s[:i]
		} else {
			s = ""
		}
		if m := gutterLine.FindStringSubmatch(line); m != nil {
			n, err := strconv.Atoi(m[1])
			return n, err == nil
		}
	}
	return 0, false
}
