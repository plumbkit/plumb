package tools

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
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
	if budget <= 2*noteRoom {
		return text, false // a limit too small to cut usefully: let the client handle it
	}
	cut := text[:budget-noteRoom]
	if i := strings.LastIndexByte(cut, '\n'); i > 0 {
		cut = cut[:i+1]
	} else {
		cut = trimPartialRune(cut) + "\n"
	}
	kept, total := len(cut)/1024, len(text)/1024
	if tool == "read_file" {
		last, ok := lastGutterLine(cut)
		if !ok && gutterAnywhere.MatchString(text) {
			// A numbered read whose first kept line alone is over the limit: a
			// start_line could only land on that line again, so the client's own
			// spill is the better answer.
			return text, false
		}
		if ok {
			return cut + fmt.Sprintf("# plumb-note: response cut after line %d (%d of %d KiB): the whole of it is over "+
				"%s's MCP result limit (~%d tokens), and the client would save it to a file outside plumb's tools. "+
				"Continue with start_line=%d (repeating any pattern), or use file_outline for the structure.\n",
				last, kept, total, client, maxTokens, last+1), true
		}
	}
	note := fmt.Sprintf("# plumb-note: response cut at %d of %d KiB to fit %s's MCP result limit (~%d tokens), "+
		"which would otherwise save it to a file outside plumb's tools. The call itself completed; narrow it to "+
		"see the rest (a path, glob, max_results, line window or fewer files).\n", kept, total, client, maxTokens)
	if tool == "run_command" {
		// run_command's verdict (→ ok / → exit N) is its last line: keep it.
		if tail := lastLine(text); tail != "" && len(tail) <= 256 {
			note += "# plumb-note: its last line, the command's verdict:\n" + tail + "\n"
		}
	}
	return cut + note, true
}

// gutterAnywhere finds a read_file gutter line anywhere in a result.
var gutterAnywhere = regexp.MustCompile(`(?m)^ *[0-9]+\t`)

// trimPartialRune drops an incomplete UTF-8 sequence a byte cut left at the
// end of s, so a cut never hands the client invalid text.
func trimPartialRune(s string) string {
	for i := len(s) - 1; i >= 0 && i >= len(s)-utf8.UTFMax; i-- {
		if utf8.RuneStart(s[i]) {
			if !utf8.FullRuneInString(s[i:]) {
				return s[:i]
			}
			break
		}
	}
	return s
}

// lastLine is s's last non-empty line.
func lastLine(s string) string {
	s = strings.TrimRight(s, "\r\n")
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	return strings.TrimRight(s, "\r")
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
