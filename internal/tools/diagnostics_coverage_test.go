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
func verdictViaBothSites(t *testing.T, uris []string, routed tools.RoutedLanguageFn) (aggregate, batch string) {
	t.Helper()
	inv := newTestInvalidator(t)
	for _, u := range uris {
		pushDiagnostics(t, inv, u, []protocol.Diagnostic{})
	}
	tool := tools.NewDiagnostics(inv).WithRoutedLanguage(routed)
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

// everythingGoesTo is the routing of a project whose root language is lang: with
// no file owned by an active language of its own, every file goes to that server.
func everythingGoesTo(lang string) tools.RoutedLanguageFn {
	return func(string) string { return lang }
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
	// A Go project with a Swift project nested in it: what is under swift/ goes to
	// sourcekit-lsp, the rest to gopls.
	nestedSwift := func(uri string) string {
		if strings.Contains(uri, "/swift/") {
			return "swift"
		}
		return "go"
	}
	for _, tt := range []struct {
		name   string
		files  []string
		routed tools.RoutedLanguageFn // nil: routing is not known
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
		// A file with no checker of its own goes to its project's server, and only a
		// server documented to read that kind of file leaves it unconfirmed. A C file in
		// a Go project reached gopls, which does not read it: not checked, and no
		// other server named. These are the false case and its controls, in both
		// directions.
		{
			name:   "C in a Go project went to gopls, so it is not checked and names no other server",
			files:  []string{"main.go", "a.c", "b.cpp"},
			routed: everythingGoesTo("go"),
			want:   []string{"clean (Go); not checked: c (1 file), cpp (1 file), because plumb has no language server or checker for those languages"},
			absent: []string{"unconfirmed", "sourcekit-lsp", "all tracked files are clean"},
		},
		{
			name:   "C in a Swift project went to sourcekit-lsp, so it is unconfirmed and names it",
			files:  []string{"App.swift", "a.c"},
			routed: everythingGoesTo("swift"),
			want:   []string{"Partial verdict — clean (Swift); unconfirmed: c (1 file), because they go to sourcekit-lsp, and plumb cannot tell whether it checks them."},
			absent: []string{"not checked", "No issues found", "all tracked files are clean"},
		},
		{
			name:   "a tsconfig.json in a Go project is not checked: gopls does not read it",
			files:  []string{"main.go", "web/tsconfig.json"},
			routed: everythingGoesTo("go"),
			want:   []string{"clean (Go); not checked: json (1 file)"},
			absent: []string{"unconfirmed", "typescript-language-server"},
		},
		{
			name:   "a pom.xml beside go.mod is not checked: gopls does not read it",
			files:  []string{"main.go", "pom.xml"},
			routed: everythingGoesTo("go"),
			want:   []string{"clean (Go); not checked: xml (1 file)"},
			absent: []string{"unconfirmed", "jdtls"},
		},
		{
			name:   "a tsconfig.json in a TypeScript project is unconfirmed, and nothing else was checked",
			files:  []string{"app/tsconfig.json", "lib/tsconfig.json"},
			routed: everythingGoesTo("typescript"),
			want:   []string{"No verdict — unconfirmed: tsconfig.json (2 files), because they go to typescript-language-server, and plumb cannot tell whether it checks them; the absence of issues says nothing about them."},
			absent: []string{"No issues found", "not checked"},
		},
		{
			name:   "a pom.xml in a Java project is unconfirmed",
			files:  []string{"Main.java", "pom.xml"},
			routed: everythingGoesTo("java"),
			want:   []string{"Partial verdict — clean (Java); unconfirmed: pom.xml (1 file), because they go to jdtls, and plumb cannot tell whether it checks them."},
			absent: []string{"not checked", "No issues found"},
		},
		{
			name:  "two servers are named as two servers",
			files: []string{"main.go", "pom.xml", "web/tsconfig.json"},
			routed: func(uri string) string {
				if strings.HasSuffix(uri, "pom.xml") {
					return "java"
				}
				return "typescript"
			},
			want:   []string{"unconfirmed: pom.xml (1 file), tsconfig.json (1 file), because they go to jdtls and typescript-language-server, and plumb cannot tell whether they check them."},
			absent: []string{"jdtls, typescript-language-server", "No issues found"},
		},
		{
			name:   "unconfirmed and not checked are told apart in one verdict",
			files:  []string{"main.go", "pom.xml", "App.svelte"},
			routed: everythingGoesTo("java"),
			want:   []string{"Partial verdict — clean (Go); not checked: svelte (1 file), because plumb has no language server or checker for that language; unconfirmed: pom.xml (1 file), because they go to jdtls"},
			absent: []string{"all tracked files are clean", "No issues found"},
		},
		{
			// Where routing is not known (the daemon's control-socket report) no server is
			// named: it would be a guess about a project nothing was asked of.
			name:   "with routing unknown, C is unconfirmed and names no server",
			files:  []string{"main.go", "a.c"},
			want:   []string{"Partial verdict — clean (Go); unconfirmed: c (1 file), because they are checked only if the project's own language server reads that kind of file, and plumb cannot tell from here whether it does."},
			absent: []string{"sourcekit-lsp", "gopls", "No issues found", "not checked"},
		},
		{
			// The controls for the cases above, in the other direction: a json file that
			// is no project's configuration, and an xml file that is not a pom, are read by
			// no server whatever the project, so they stay plainly not checked even where
			// the project is TypeScript or Java.
			name:   "other json and xml stay not checked",
			files:  []string{"main.go", "data/config.json", "build/other.xml"},
			routed: everythingGoesTo("typescript"),
			want:   []string{"clean (Go); not checked: json (1 file), xml (1 file)"},
			absent: []string{"unconfirmed"},
		},
		// One label in both lists reads as a contradiction ("not checked: c ... unconfirmed:
		// c"), so the files are named, relative to the directory the two lists share.
		// The controls: different labels in each list stay bare, and a label alone in its
		// list stays bare even beside a repeated one.
		{
			name:   "the same label in both lists names its files",
			files:  []string{"main.go", "a.c", "swift/Sources/shim.c"},
			routed: nestedSwift,
			want: []string{"Partial verdict — clean (Go); not checked: c (1 file: a.c), because plumb has no language server or checker for that language; " +
				"unconfirmed: c (1 file: swift/Sources/shim.c), because they go to sourcekit-lsp, and plumb cannot tell whether it checks them."},
		},
		{
			name:   "the files are named relative to the directory both lists share",
			files:  []string{"main.go", "svc/goside/a.c", "svc/swift/shim.c"},
			routed: nestedSwift,
			want:   []string{"not checked: c (1 file: goside/a.c)", "unconfirmed: c (1 file: swift/shim.c)"},
			absent: []string{"svc/"},
		},
		{
			name:   "a long list of files for a repeated label says how many more",
			files:  []string{"main.go", "d.c", "c.c", "b.c", "a.c", "swift/shim.c"},
			routed: nestedSwift,
			want:   []string{"not checked: c (4 files: a.c, b.c, c.c and 1 more)", "unconfirmed: c (1 file: swift/shim.c)"},
			absent: []string{"d.c"},
		},
		{
			name:   "a file list of exactly the limit names them all",
			files:  []string{"main.go", "c.c", "b.c", "a.c", "swift/shim.c"},
			routed: nestedSwift,
			want:   []string{"not checked: c (3 files: a.c, b.c, c.c)"},
			absent: []string{"more)"},
		},
		{
			name:   "different labels in each list stay bare",
			files:  []string{"main.go", "a.c", "swift/Sources/shim.cpp"},
			routed: nestedSwift,
			want:   []string{"not checked: c (1 file), because", "unconfirmed: cpp (1 file), because"},
			absent: []string{"a.c)", "shim.cpp", "file:"},
		},
		{
			name:   "a label alone in its list stays bare beside a repeated one",
			files:  []string{"main.go", "a.c", "x.md", "swift/shim.c"},
			routed: nestedSwift,
			want:   []string{"not checked: c (1 file: a.c), markdown (1 file), because"},
			absent: []string{"x.md"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			aggregate, batch := verdictViaBothSites(t, trackedCleanSet(t, tt.files...), tt.routed)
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
		aggregate, _ := verdictViaBothSites(t, trackedCleanSet(t, s.files...), nil)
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
