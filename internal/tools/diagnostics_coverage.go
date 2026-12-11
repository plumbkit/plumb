package tools

import (
	"fmt"
	"sort"
	"strings"

	"github.com/plumbkit/plumb/internal/langsupport"
	"github.com/plumbkit/plumb/internal/paths"
)

// cleanVerdictAllChecked is the verdict when every tracked file has a checker.
// It is the text diagnostics has always returned for a clean tracked set.
const cleanVerdictAllChecked = "No issues found — all tracked files are clean."

// diagnosticsCoverage is how a set of tracked files divides by whether plumb has
// a checker for each file's language.
type diagnosticsCoverage struct {
	checked   []string       // display labels of languages with a language server, sorted
	unchecked map[string]int // language name -> files, for languages with no adapter
}

// coverageOf classifies the tracked URIs. A file whose type langsupport does not
// recognise (go.mod, a Makefile) counts toward neither side: plumb cannot say it
// is unchecked, and gopls does check go.mod, so listing it would turn the clean
// verdict of an ordinary Go workspace into a false alarm.
func coverageOf(uris []string) diagnosticsCoverage {
	cov := diagnosticsCoverage{unchecked: map[string]int{}}
	labels := map[string]struct{}{}
	for _, uri := range uris {
		path := paths.URIToPath(uri)
		lang, known := langsupport.ByPath(path)
		switch {
		case !known:
			continue
		case langsupport.HasChecker(path):
			labels[checkedLanguageLabel(lang.Name)] = struct{}{}
		default:
			cov.unchecked[lang.Name]++
		}
	}
	for label := range labels {
		cov.checked = append(cov.checked, label)
	}
	sort.Strings(cov.checked)
	return cov
}

// checkedLanguageLabel is the display label for a language that has a checker.
// tsx is the registry's name for the JSX/TSX half of the TypeScript adapter, which
// the reader knows as TypeScript.
func checkedLanguageLabel(name string) string {
	if name == "tsx" {
		return "TypeScript"
	}
	return labelForLSPKey(name)
}

// notChecked renders the unchecked side: "markdown (2 files), svelte (1 file)".
func (c diagnosticsCoverage) notChecked() string {
	names := make([]string, 0, len(c.unchecked))
	for name := range c.unchecked {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		n := c.unchecked[name]
		noun := "files"
		if n == 1 {
			noun = "file"
		}
		parts = append(parts, fmt.Sprintf("%s (%d %s)", name, n, noun))
	}
	return strings.Join(parts, ", ")
}

// cleanVerdict is the verdict line for a tracked set that holds no diagnostics.
// "All tracked files are clean" is only true of files something checks: a
// language with no language server reports nothing because nothing looked, which
// reads exactly like a clean file. When any tracked file is of such a language the
// verdict says what was and was not checked; when none is, the legacy text stands.
func cleanVerdict(uris []string) string {
	cov := coverageOf(uris)
	if len(cov.unchecked) == 0 {
		return cleanVerdictAllChecked
	}
	reason := "plumb has no language server or checker for that language"
	if len(cov.unchecked) > 1 {
		reason = "plumb has no language server or checker for those languages"
	}
	if len(cov.checked) == 0 {
		return fmt.Sprintf("No verdict — not checked: %s; %s, so the absence of issues says nothing about them.",
			cov.notChecked(), reason)
	}
	return fmt.Sprintf("No issues found — clean (%s); not checked: %s, because %s.",
		strings.Join(cov.checked, ", "), cov.notChecked(), reason)
}
