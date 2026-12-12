package tools

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/plumbkit/plumb/internal/langsupport"
	"github.com/plumbkit/plumb/internal/paths"
)

// cleanVerdictAllChecked is the verdict when every tracked file has a checker.
// It is the text diagnostics has always returned for a clean tracked set.
const cleanVerdictAllChecked = "No issues found — all tracked files are clean."

// diagnosticsCoverage is how a set of tracked files divides by whether plumb has
// a checker for each file's language. A third group sits between the two: files
// of a language with no adapter that the project's own language server is sent
// anyway (a pom.xml, a tsconfig.json, C beside Swift). Sending is not checking, so
// they are neither "checked" nor "not checked" and the verdict says so.
type diagnosticsCoverage struct {
	checked     []string       // display labels of languages with a language server, sorted
	unchecked   map[string]int // language name -> files, for languages with no adapter
	unconfirmed map[string]int // subject -> files, for files a server is sent without checking being known
	servers     []string       // the servers those files go to, sorted and distinct
}

// coverageOf classifies the tracked URIs. A file whose type langsupport does not
// recognise (go.mod, a Makefile) counts toward neither side: plumb cannot say it
// is unchecked, and gopls does check go.mod, so listing it would turn the clean
// verdict of an ordinary Go workspace into a false alarm.
func coverageOf(uris []string) diagnosticsCoverage {
	cov := diagnosticsCoverage{unchecked: map[string]int{}, unconfirmed: map[string]int{}}
	labels := map[string]struct{}{}
	servers := map[string]struct{}{}
	for _, uri := range uris {
		path := paths.URIToPath(uri)
		lang, known := langsupport.ByPath(path)
		if !known {
			continue
		}
		fb, hasFallback := langsupport.FallbackFor(path)
		switch {
		case langsupport.HasChecker(path):
			labels[checkedLanguageLabel(lang.Name)] = struct{}{}
		case hasFallback:
			cov.unconfirmed[fb.Subject]++
			servers[fb.Server] = struct{}{}
		default:
			cov.unchecked[lang.Name]++
		}
	}
	cov.servers = slices.Sorted(maps.Keys(servers))
	cov.checked = slices.Sorted(maps.Keys(labels))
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
func (c diagnosticsCoverage) notChecked() string { return fileCounts(c.unchecked) }

// fileCounts renders a count of files per name in name order.
func fileCounts(byName map[string]int) string {
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		n := byName[name]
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
	switch {
	case len(cov.unchecked) == 0 && len(cov.unconfirmed) == 0:
		return cleanVerdictAllChecked
	case len(cov.unconfirmed) > 0:
		return cov.unconfirmedVerdict()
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

// unconfirmedVerdict is the verdict when some tracked file went to a language
// server that may or may not check it. That server is the project's own, so the
// file is not "not checked"; but a server that was handed a file is not thereby
// reporting on it (typescript-language-server publishes nothing for a broken
// tsconfig.json), so it is not "clean" either. Both groups, when both are present,
// are named in one sentence each.
func (c diagnosticsCoverage) unconfirmedVerdict() string {
	var gaps []string
	if len(c.unchecked) > 0 {
		reason := "plumb has no language server or checker for that language"
		if len(c.unchecked) > 1 {
			reason = "plumb has no language server or checker for those languages"
		}
		gaps = append(gaps, fmt.Sprintf("not checked: %s, because %s", c.notChecked(), reason))
	}
	gaps = append(gaps, fmt.Sprintf("unconfirmed: %s, because %s (the project's own language server) is sent those files and plumb cannot tell whether it checks them",
		fileCounts(c.unconfirmed), strings.Join(c.servers, ", ")))
	if len(c.checked) == 0 {
		return "No verdict — " + strings.Join(gaps, "; ") + "; the absence of issues says nothing about them."
	}
	return fmt.Sprintf("No issues found — clean (%s); %s.", strings.Join(c.checked, ", "), strings.Join(gaps, "; "))
}
