package mcp

import (
	"fmt"
	"sort"
	"strings"
)

// foldTarget is where a folded label goes, and how long that text may grow.
type foldTarget struct {
	into string
	// maxBytes bounds the text after the prefix is added (0 = unbounded). The tool
	// enforces its own limit, but the fold runs first, so a note that fits alone
	// must not be pushed over by the label and refused for a length it never had.
	maxBytes int
}

// foldedLabels maps a label parameter that has no field of its own to the
// free-text parameter it is folded into, as a "[label] " prefix. tool_feedback
// has `tool`, `missing`, `noise` and `note`, but agents sent a `category` ("bug",
// "limitation", "missing_capability") 8 times in 60 days, each refused as an
// unknown parameter. There is no clean field to rename it to: its values are
// free-form, and none says "missing" or "noise". Dropping it silently would lose
// the label the agent chose, which the table's rule against dropping a VALUE
// forbids (see the comment after paramAliases), so the label travels inside the
// text.
//
// The 1000 mirrors tools.toolFeedbackHardMaxBytes, the size at which the tool
// refuses a note (it keeps one past its 500-byte guide, with a nudge): the label
// is dropped only where keeping it would get the note refused. This package is
// transport and cannot import the application layer, so
// TestToolsCall_ToolFeedbackCategoryRespectsTheNoteLimit reads the real tool's
// published limit and fails if the two drift apart.
var foldedLabels = map[string]foldTarget{"category": {into: "note", maxBytes: 1000}}

// foldLabels folds each label key of foldedLabels into its text parameter when
// this tool declares the text parameter but not the label, and both hold real
// text. It runs after alias resolution (a `feedback` already renamed to `note` is
// what the label prefixes) and before validation. A label with nothing to prefix,
// a blank label, a blank text, or a value that is not a string is left for
// validation's rejection: folding there would invent a note the agent never
// wrote. Returns whether it changed anything.
func foldLabels(sh *shape, obj map[string]any, warnings *[]string) bool {
	froms := make([]string, 0, len(foldedLabels))
	for from := range foldedLabels {
		froms = append(froms, from)
	}
	sort.Strings(froms)
	changed := false
	for _, from := range froms {
		if foldLabel(sh, obj, from, foldedLabels[from], warnings) {
			changed = true
		}
	}
	return changed
}

// foldLabel folds one label into its text parameter; see foldLabels. When the
// prefixed text would pass the target's limit, the note keeps its exact words and
// the label is dropped, with a notice that says so: refusing a note that was
// valid on its own, over a label it did not need, would be the worse answer.
func foldLabel(sh *shape, obj map[string]any, from string, to foldTarget, warnings *[]string) bool {
	if _, declared := sh.props[from]; declared {
		return false
	}
	if _, declared := sh.props[to.into]; !declared {
		return false
	}
	label, labelOK := obj[from].(string)
	text, textOK := obj[to.into].(string)
	label = strings.TrimSpace(label)
	if !labelOK || !textOK || label == "" || strings.TrimSpace(text) == "" {
		return false
	}
	folded := "[" + label + "] " + text
	delete(obj, from)
	if to.maxBytes > 0 && len(folded) > to.maxBytes {
		*warnings = append(*warnings, fmt.Sprintf("dropped %q: folding it into %q would pass its %d-byte limit", from, to.into, to.maxBytes))
		return true
	}
	obj[to.into] = folded
	*warnings = append(*warnings, fmt.Sprintf("folded %q into %q as a prefix", from, to.into))
	return true
}
