package tools

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// capName matches a constant that bounds something a result carries, by any of
// four spellings a cap has taken:
//
//   - a name holding "max" and ending in the unit of what it bounds. "max" is
//     matched anywhere in the name, not only at its start, because several caps
//     put their subject first (searchMaxOutputBytes). Bytes, lines, results,
//     paths, files, nodes, entries, rows, matches and sites are the units the
//     audit started with; symbols, tests, packages, memories and names are the
//     ones it found a cap in that those did not reach (maxWorkspaceSymbols,
//     maxNamedTests);
//   - a name ending in Limit or Cap, with no "max" in it, which the first spelling
//     missed: reachabilitySampleLimit, findFilesSortScanCap, collabNoteBodyCap;
//   - a name that opens with "max" and ends in anything (maxPerCategory);
//   - a name that ends in Budget, Ceiling or Areas, or in Per and one capitalised
//     word (contextGapPerSubject, contextNamedPerPackage, peerDigestAreas,
//     graphNodeBudget). The first three spellings missed all of those, and two of
//     them cut a result with no word of it. Per is matched with its case and must
//     end the name, so "operator" and PerCallIdentityRemedy are not caps.
//
// The four overlap on purpose: a name any one of them matches is audited.
var capName = regexp.MustCompile(`(?i)(max.*(bytes|lines|results|paths|files|nodes|entries|rows|matches|sites|symbols|tests|packages|memories|names)|(limit|cap|budget|ceiling|areas))$|^max|(?-i:Per[A-Z][a-z]+$)`)

// unauditedCaps reports every constant in the .go files of dir (test files
// excluded) whose name reads as a cap and is not in audited. It parses every
// const declaration, those inside function bodies included: two of the real caps
// are function-local.
func unauditedCaps(t *testing.T, dir string, audited map[string]bool) []string {
	t.Helper()
	fset := token.NewFileSet()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	var missing []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(fset, f, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", f, err)
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			gd, ok := n.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				return true
			}
			for _, spec := range gd.Specs {
				for _, id := range spec.(*ast.ValueSpec).Names {
					if capName.MatchString(id.Name) && !audited[id.Name] {
						missing = append(missing, id.Name)
					}
				}
			}
			return true
		})
	}
	slices.Sort(missing)
	return slices.Compact(missing)
}

// auditedCapNames is every constant the audit table or the allow-list accounts for.
func auditedCapNames() map[string]bool {
	names := map[string]bool{}
	for _, row := range cutSites {
		for _, c := range row.consts {
			names[c] = true
		}
	}
	for c := range capAllowList {
		names[c] = true
	}
	return names
}

// TestCapConstantsAreAudited fails for a size cap that no row of the cut-site
// audit covers and no allow-list entry explains. A new cap is a new place a
// result can be cut silently; this makes adding one a decision about what the
// reader is told, taken in the same change.
func TestCapConstantsAreAudited(t *testing.T) {
	if missing := unauditedCaps(t, ".", auditedCapNames()); len(missing) > 0 {
		t.Errorf("%d cap constant(s) are in no row of cutSites and not in capAllowList: %v\n"+
			"Add a row that cuts at the cap and asserts what the reader is told, or allow-list the "+
			"constant with the reason it bounds nothing a reader sees.", len(missing), missing)
	}
}

// TestCapConstantsAreAudited_Control proves the guard can fail, in both
// directions: a testdata package declaring maxFooResults, a function-local
// maxBarLines and one cap of each other spelling (fooSampleLimit, fooScanCap,
// maxFooPerGroup, fooBudget, fooCeiling, fooAreas, fooPerSubject) is reported when
// the table does not know them, and reports
// nothing when it does. Without it a scan that matched no declaration at all
// would pass, and a pattern narrowed back to its first spelling would too.
// retryCount, in the audited fixture, is the negative control: not a cap.
func TestCapConstantsAreAudited_Control(t *testing.T) {
	dir := filepath.Join("testdata", "cutsites", "unaudited")
	got := unauditedCaps(t, dir, auditedCapNames())
	want := []string{"fooAreas", "fooBudget", "fooCeiling", "fooPerSubject", "fooSampleLimit", "fooScanCap", "maxBarLines", "maxFooPerGroup", "maxFooResults"}
	if !slices.Equal(got, want) {
		t.Errorf("unaudited fixture: got %v, want %v", got, want)
	}
	if got := unauditedCaps(t, dir, mapOf(want)); len(got) != 0 {
		t.Errorf("a fixture whose caps are all audited must report nothing, got %v", got)
	}
	if got := unauditedCaps(t, filepath.Join("testdata", "cutsites", "audited"), map[string]bool{"maxFooResults": true}); len(got) != 0 {
		t.Errorf("an audited fixture, and a constant that is not a cap, must report nothing, got %v", got)
	}
}

// mapOf is the set of names in s.
func mapOf(s []string) map[string]bool {
	m := make(map[string]bool, len(s))
	for _, n := range s {
		m[n] = true
	}
	return m
}

// TestCapAuditEntriesAreLive fails for a table row or allow-list entry naming a
// constant that no longer exists: a stale entry would keep the guard quiet about
// a cap that moved or was renamed.
func TestCapAuditEntriesAreLive(t *testing.T) {
	declared := map[string]bool{}
	all := unauditedCaps(t, ".", map[string]bool{})
	for _, c := range all {
		declared[c] = true
	}
	for name := range auditedCapNames() {
		if !declared[name] {
			t.Errorf("%q is audited but no constant by that name matches the cap pattern in internal/tools", name)
		}
	}
	for name, reason := range capAllowList {
		if strings.TrimSpace(reason) == "" {
			t.Errorf("allow-list entry %q has no reason", name)
		}
	}
}
