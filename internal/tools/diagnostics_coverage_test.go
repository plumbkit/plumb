package tools_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/tools"
)

// legacyCleanVerdict is what diagnostics has always said of a clean tracked set.
const legacyCleanVerdict = "No issues found — all tracked files are clean."

// trackedCleanSet pushes an empty diagnostics list for each file, which is how a
// server reports a file it analysed and found clean.
func trackedCleanSet(t *testing.T, files ...string) []string {
	t.Helper()
	uris := make([]string, 0, len(files))
	for _, f := range files {
		uris = append(uris, "file:///p/"+f)
	}
	return uris
}

// verdictViaBothSites asks diagnostics for the tracked set twice: with no uris
// (the whole-workspace aggregate, which formats with timestamps) and with the
// files listed (the batch merge). The clean verdict is built at a different site
// on each path, and both must say the same thing.
func verdictViaBothSites(t *testing.T, uris []string) (aggregate, batch string) {
	t.Helper()
	inv := newTestInvalidator(t)
	for _, u := range uris {
		pushDiagnostics(t, inv, u, []protocol.Diagnostic{})
	}
	tool := tools.NewDiagnostics(inv)
	run := func(args map[string]any) string {
		raw, _ := json.Marshal(args)
		out, err := tool.Execute(context.Background(), raw)
		if err != nil {
			t.Fatalf("diagnostics: %v", err)
		}
		return out
	}
	aggregate = run(map[string]any{})
	// A batch of one is the single-file path, which has its own wording; the batch
	// merge needs two or more, so pad a one-file set with a file of the same kind.
	// The aggregate above is taken first so the padding cannot change its count.
	batchURIs := uris
	if len(uris) == 1 {
		batchURIs = append(append([]string{}, uris...), uris[0]+".copy"+extensionOf(uris[0]))
		pushDiagnostics(t, inv, batchURIs[1], []protocol.Diagnostic{})
	}
	return aggregate, run(map[string]any{"uris": batchURIs})
}

func extensionOf(uri string) string {
	if i := strings.LastIndex(uri, "."); i >= 0 {
		return uri[i:]
	}
	return ""
}

// "All tracked files are clean" is only true of files something checks. A language
// with no server reports nothing because nothing looked, which reads exactly like
// a clean file, so the verdict must say what was not checked.
func TestDiagnostics_CleanVerdictNamesWhatWasNotChecked(t *testing.T) {
	for _, tt := range []struct {
		name   string
		files  []string
		want   []string
		absent []string
	}{
		{
			name:   "svelte only: nothing was checked",
			files:  []string{"App.svelte", "Page.svelte"},
			want:   []string{"not checked: svelte (2 files)"},
			absent: []string{"all tracked files are clean", "No issues found"},
		},
		{
			name:   "go clean beside svelte",
			files:  []string{"main.go", "App.svelte"},
			want:   []string{"clean (Go); not checked: svelte (1 file)"},
			absent: []string{"all tracked files are clean"},
		},
		{
			name:   "several unchecked languages, one checked label for ts and tsx",
			files:  []string{"main.go", "a.ts", "b.tsx", "x.md", "y.md", "App.svelte"},
			want:   []string{"clean (Go, TypeScript); not checked: markdown (2 files), svelte (1 file)", "for those languages"},
			absent: []string{"all tracked files are clean"},
		},
		{
			name:  "go only keeps the legacy text",
			files: []string{"main.go"},
			want:  []string{legacyCleanVerdict},
		},
		{
			name:  "go beside go.mod keeps the legacy text: a type plumb does not recognise is no claim",
			files: []string{"main.go", "go.mod"},
			want:  []string{legacyCleanVerdict},
		},
		{
			// The control for the svelte cases: the same shape of tracked set with a
			// language that has a server must NOT carry the warning. If the verdict
			// ignored the extension, this and the svelte case would read alike.
			name:  "two go files are all checked",
			files: []string{"a.go", "b.go"},
			want:  []string{legacyCleanVerdict},
		},
		// Files a language server is sent although their language names none. They
		// are not "not checked" (the project's server reads them) and not clean (a
		// server handed a file does not thereby report on it: typescript-language-server
		// publishes nothing for a broken tsconfig.json).
		{
			name:   "a tsconfig.json beside go is unconfirmed, not unchecked",
			files:  []string{"main.go", "app/tsconfig.json"},
			want:   []string{"clean (Go); unconfirmed: tsconfig.json (1 file)", "typescript-language-server", "cannot tell whether it checks them"},
			absent: []string{"not checked", "all tracked files are clean"},
		},
		{
			name:   "C and Objective-C are unconfirmed, and nothing else was checked",
			files:  []string{"a.c", "b.c", "c.m"},
			want:   []string{"No verdict — unconfirmed: c (2 files), objc (1 file)", "sourcekit-lsp", "says nothing about them"},
			absent: []string{"No issues found", "not checked"},
		},
		{
			name:   "unconfirmed and not checked are told apart in one verdict",
			files:  []string{"main.go", "pom.xml", "App.svelte"},
			want:   []string{"clean (Go); not checked: svelte (1 file), because", "unconfirmed: pom.xml (1 file), because jdtls"},
			absent: []string{"all tracked files are clean"},
		},
		{
			// The controls for the three above, in the other direction: a json file that
			// is no project's configuration, and an xml file that is not a pom, have no
			// server sent them, so they stay plainly not checked.
			name:   "other json and xml stay not checked",
			files:  []string{"main.go", "data/config.json", "build/other.xml"},
			want:   []string{"clean (Go); not checked: json (1 file), xml (1 file)"},
			absent: []string{"unconfirmed"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			aggregate, batch := verdictViaBothSites(t, trackedCleanSet(t, tt.files...))
			for site, out := range map[string]string{"whole-workspace": aggregate, "batch": batch} {
				for _, w := range tt.want {
					if !strings.Contains(out, w) {
						t.Errorf("%s: verdict lacks %q:\n%s", site, w, out)
					}
				}
				for _, u := range tt.absent {
					if strings.Contains(out, u) {
						t.Errorf("%s: verdict must not carry %q:\n%s", site, u, out)
					}
				}
			}
		})
	}
}

// Measurement. The clean verdict was recorded for workspaces whose primary
// language was svelte, markdown, html and json. Construct a tracked set for each
// (plus the ordinary Go case) and count the verdicts that change. Svelte, markdown
// and json have no language server in the registry, so their verdicts change; html
// has one, so the verdict stays. This is a constructed set, not a replay of the
// recorded calls.
func TestDiagnostics_CleanVerdictOverConstructedTrackedSets(t *testing.T) {
	sets := []struct {
		name    string
		files   []string
		changes bool
	}{
		{"svelte workspace", []string{"src/App.svelte", "src/Page.svelte", "src/lib/Nav.svelte"}, true},
		{"markdown workspace", []string{"README.md", "docs/guide.md"}, true},
		{"json workspace", []string{"data/config.json"}, true},
		{"html workspace", []string{"index.html", "about.html"}, false},
		{"go workspace", []string{"main.go", "util.go", "go.mod"}, false},
		{"go with a svelte frontend", []string{"main.go", "web/App.svelte"}, true},
	}
	changed := 0
	for _, s := range sets {
		aggregate, _ := verdictViaBothSites(t, trackedCleanSet(t, s.files...))
		differs := aggregate != legacyCleanVerdict
		if differs {
			changed++
		}
		if differs != s.changes {
			t.Errorf("%s: verdict changed = %v, want %v:\n%s", s.name, differs, s.changes, aggregate)
		}
		t.Logf("%-26s %s", s.name+":", aggregate)
	}
	t.Logf("verdicts that differ from the legacy text: %d of %d constructed tracked sets", changed, len(sets))
}
