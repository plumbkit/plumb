package mcp

import (
	"fmt"
	"sort"
	"strings"
)

// foldedLabels maps a label parameter that has no field of its own to the
// free-text parameter it is folded into, as a "[label] " prefix. tool_feedback
// has `tool`, `missing`, `noise` and `note`, but agents sent a `category` ("bug",
// "limitation", "missing_capability") 8 times in 60 days, each refused as an
// unknown parameter. There is no clean field to rename it to: its values are
// free-form, and none says "missing" or "noise". Dropping it would lose the label
// the agent chose, which the table's rule against dropping a VALUE forbids (see
// the comment after paramAliases), so the label travels inside the text.
var foldedLabels = map[string]string{"category": "note"}

// foldLabels folds each label key of foldedLabels into its text parameter when
// this tool declares the text parameter but not the label, and both hold real
// text. It runs after alias resolution (a `feedback` already renamed to `note` is
// what the label prefixes) and before validation. A label with nothing to prefix,
// a blank label, or a value that is not a string is left for validation's
// rejection: folding there would invent a note the agent never wrote. Returns
// whether it changed anything.
func foldLabels(sh *shape, obj map[string]any, warnings *[]string) bool {
	froms := make([]string, 0, len(foldedLabels))
	for from := range foldedLabels {
		froms = append(froms, from)
	}
	sort.Strings(froms)
	changed := false
	for _, from := range froms {
		into := foldedLabels[from]
		if _, declared := sh.props[from]; declared {
			continue
		}
		if _, declared := sh.props[into]; !declared {
			continue
		}
		label, labelOK := obj[from].(string)
		text, textOK := obj[into].(string)
		label = strings.TrimSpace(label)
		if !labelOK || !textOK || label == "" || strings.TrimSpace(text) == "" {
			continue
		}
		obj[into] = "[" + label + "] " + text
		delete(obj, from)
		*warnings = append(*warnings, fmt.Sprintf("folded %q into %q as a prefix", from, into))
		changed = true
	}
	return changed
}
