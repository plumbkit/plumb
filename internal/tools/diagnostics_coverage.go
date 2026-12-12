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

// RoutedLanguageFn names the language whose server the daemon sends uri to: the
// file's own language when that is active, else its project root's, which is how
// a C file in a Go project ends up at gopls. "" means no server owns the file. It
// is a lookup of routing policy and starts nothing. Nil where routing is not
// known (the daemon's control-socket report has no connection to ask).
type RoutedLanguageFn func(uri string) string

// diagnosticsCoverage is how a set of tracked files divides by whether plumb has
// a checker for each file's language. A third group sits between the two: files
// of a language with no adapter that reach the one server documented to read them
// (a pom.xml in a Java project, a tsconfig.json in a TypeScript one, C in a Swift
// one). Reading is not checking, so they are neither "checked" nor "not checked"
// and the verdict says so.
type diagnosticsCoverage struct {
	checked     []string       // display labels of languages with a language server, sorted
	unchecked   map[string]int // language name -> files, for languages with no adapter
	unconfirmed map[string]int // subject -> files, for files whose server reads them without checking being known
	servers     []string       // the servers those files go to, sorted and distinct; empty when routing is not known
}

// coverageOf classifies the tracked URIs. A file whose type langsupport does not
// recognise (go.mod, a Makefile) counts toward neither side: plumb cannot say it
// is unchecked, and gopls does check go.mod, so listing it would turn the clean
// verdict of an ordinary Go workspace into a false alarm.
//
// A file with no checker of its own is "unconfirmed" only when the server routing
// sent it to is the one documented to read that kind of file. Routing sends it to
// its project's server, so a C file in a Go project reached gopls, which does not
// read it, and is not checked at all. With routed nil the project is not known, and
// the file is unconfirmed without a server named.
func coverageOf(uris []string, routed RoutedLanguageFn) diagnosticsCoverage {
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
		case hasFallback && (routed == nil || routed(uri) == fb.Language):
			cov.unconfirmed[fb.Subject]++
			if routed != nil {
				servers[fb.Server] = struct{}{}
			}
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

// notCheckedReason says why those languages have no verdict, agreeing in number.
func (c diagnosticsCoverage) notCheckedReason() string {
	if len(c.unchecked) > 1 {
		return "plumb has no language server or checker for those languages"
	}
	return "plumb has no language server or checker for that language"
}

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
// routed resolves which server each file went to (see RoutedLanguageFn); nil
// leaves it unknown.
func cleanVerdict(uris []string, routed RoutedLanguageFn) string {
	cov := coverageOf(uris, routed)
	switch {
	case len(cov.unchecked) == 0 && len(cov.unconfirmed) == 0:
		return cleanVerdictAllChecked
	case len(cov.unconfirmed) > 0:
		return cov.unconfirmedVerdict()
	}
	if len(cov.checked) == 0 {
		return fmt.Sprintf("No verdict — not checked: %s; %s, so the absence of issues says nothing about them.",
			cov.notChecked(), cov.notCheckedReason())
	}
	return fmt.Sprintf("No issues found — clean (%s); not checked: %s, because %s.",
		strings.Join(cov.checked, ", "), cov.notChecked(), cov.notCheckedReason())
}

// unconfirmedVerdict is the verdict when some tracked file reached a server that
// reads it without plumb knowing it checks it. The file is not "not checked", since
// a server read it; but a server handed a file is not thereby reporting on it
// (typescript-language-server publishes nothing for a broken tsconfig.json), so
// the set is not "clean" either, and the verdict does not open with that claim.
// Files plumb has no checker for at all, when present, are named in a sentence of
// their own.
func (c diagnosticsCoverage) unconfirmedVerdict() string {
	var gaps []string
	if len(c.unchecked) > 0 {
		gaps = append(gaps, fmt.Sprintf("not checked: %s, because %s", c.notChecked(), c.notCheckedReason()))
	}
	gaps = append(gaps, c.unconfirmedGap())
	if len(c.checked) == 0 {
		return "No verdict — " + strings.Join(gaps, "; ") + "; the absence of issues says nothing about them."
	}
	return fmt.Sprintf("Partial verdict — clean (%s); %s.", strings.Join(c.checked, ", "), strings.Join(gaps, "; "))
}

// unconfirmedGap is the "unconfirmed: ..." sentence. With the servers known it names
// them; without, it says only what the answer depends on, because naming a server
// the files may never reach would be a claim plumb cannot back.
func (c diagnosticsCoverage) unconfirmedGap() string {
	files := fileCounts(c.unconfirmed)
	switch len(c.servers) {
	case 0:
		return fmt.Sprintf("unconfirmed: %s, because they are checked only if the project's own language server reads that kind of file, and plumb cannot tell from here whether it does", files)
	case 1:
		return fmt.Sprintf("unconfirmed: %s, because they go to %s, and plumb cannot tell whether it checks them", files, c.servers[0])
	default:
		last := len(c.servers) - 1
		return fmt.Sprintf("unconfirmed: %s, because they go to %s and %s, and plumb cannot tell whether they check them",
			files, strings.Join(c.servers[:last], ", "), c.servers[last])
	}
}
