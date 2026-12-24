package lsppool

import (
	"context"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/testkit"
)

// detectTestPoolMonorepo builds a pool with go, swift, and zig enabled — the
// languages exercised by the nested-monorepo child-discovery tests.
func detectTestPoolMonorepo() *Pool {
	return &Pool{
		entries:  make(map[poolKey]*Entry),
		baseCtx:  context.Background(),
		cacheTTL: time.Minute,
		langs: []Language{
			{Name: "go", Config: config.LSPConfig{RootMarkers: []string{"go.mod", "go.work"}, Enabled: true}},
			{Name: "swift", Config: config.LSPConfig{RootMarkers: []string{"Package.swift", "*.xcodeproj"}, Enabled: true}},
			{Name: "zig", Config: config.LSPConfig{RootMarkers: []string{"build.zig", "build.zig.zon"}, Enabled: true}},
		},
	}
}

// langsOf returns the sorted distinct languages of a discovered set, for stable
// comparison regardless of directory-walk order.
func langsOf(ds []DiscoveredRoot) []string {
	out := make([]string, 0, len(ds))
	for _, d := range ds {
		out = append(out, d.Language)
	}
	sort.Strings(out)
	return out
}

// TestDiscoverChildLanguages_Monorepo is the pauta repro: a .plumb/ root with no
// marker of its own, a zig project in core/ and a swift project in app/. Detect
// still resolves the root as LanguageNone (it only walks up), while
// DiscoverChildLanguages finds both children.
func TestDiscoverChildLanguages_Monorepo(t *testing.T) {
	root := testkit.TempDir(t)
	testkit.Mkdir(t, filepath.Join(root, ".plumb"))
	testkit.Mkdir(t, filepath.Join(root, "core"))
	testkit.WriteFile(t, filepath.Join(root, "core", "build.zig"), "")
	testkit.WriteFile(t, filepath.Join(root, "core", "build.zig.zon"), "")
	testkit.Mkdir(t, filepath.Join(root, "app"))
	testkit.WriteFile(t, filepath.Join(root, "app", "Package.swift"), "")

	p := detectTestPoolMonorepo()

	if _, lang, err := p.Detect(root); err != nil || lang != LanguageNone {
		t.Fatalf("Detect(root) = (%q, %v), want (%q, nil) — detection must not descend", lang, err, LanguageNone)
	}

	got := p.DiscoverChildLanguages(root, 2)
	if want := []string{"swift", "zig"}; !equalStrings(langsOf(got), want) {
		t.Errorf("discovered languages = %v, want %v", langsOf(got), want)
	}
	for _, d := range got {
		switch d.Language {
		case "zig":
			if d.Root != filepath.Join(root, "core") {
				t.Errorf("zig root = %s, want %s", d.Root, filepath.Join(root, "core"))
			}
		case "swift":
			if d.Root != filepath.Join(root, "app") {
				t.Errorf("swift root = %s, want %s", d.Root, filepath.Join(root, "app"))
			}
		}
	}
}

// TestDiscoverChildLanguages_DepthBoundary: a marker one level deeper than
// maxDepth is invisible; raising maxDepth finds it.
func TestDiscoverChildLanguages_DepthBoundary(t *testing.T) {
	root := testkit.TempDir(t)
	// build.zig sits in root/a/b/c — its dir is at depth 3 (a=1, b=2, c=3), one
	// level beyond maxDepth 2.
	deep := filepath.Join(root, "a", "b", "c")
	testkit.Mkdir(t, deep)
	testkit.WriteFile(t, filepath.Join(deep, "build.zig"), "")

	p := detectTestPoolMonorepo()
	if got := p.DiscoverChildLanguages(root, 2); len(got) != 0 {
		t.Errorf("depth 2 found %v, want none (marker is below the bound)", got)
	}
	if got := p.DiscoverChildLanguages(root, 3); len(got) != 1 || got[0].Language != "zig" {
		t.Errorf("depth 3 = %v, want one zig root", got)
	}
}

// TestDiscoverChildLanguages_SkipsNoiseDirs: a marker inside a pruned dir
// (node_modules, .build, zig-cache) is ignored.
func TestDiscoverChildLanguages_SkipsNoiseDirs(t *testing.T) {
	root := testkit.TempDir(t)
	for _, noise := range []string{"node_modules", ".build", "zig-cache", "build"} {
		d := filepath.Join(root, noise)
		testkit.Mkdir(t, d)
		testkit.WriteFile(t, filepath.Join(d, "build.zig"), "")
	}
	p := detectTestPoolMonorepo()
	if got := p.DiscoverChildLanguages(root, 3); len(got) != 0 {
		t.Errorf("discovered %v inside pruned dirs, want none", got)
	}
}

// TestDiscoverChildLanguages_DuplicateLanguage: two subdirs naming the same
// language yield two distinct discovered roots (distinct pool entries).
func TestDiscoverChildLanguages_DuplicateLanguage(t *testing.T) {
	root := testkit.TempDir(t)
	for _, sub := range []string{"core", "tools"} {
		d := filepath.Join(root, sub)
		testkit.Mkdir(t, d)
		testkit.WriteFile(t, filepath.Join(d, "build.zig"), "")
	}
	p := detectTestPoolMonorepo()
	got := p.DiscoverChildLanguages(root, 2)
	if len(got) != 2 {
		t.Fatalf("discovered %d roots, want 2", len(got))
	}
	if l := DistinctLanguages(got); !equalStrings(l, []string{"zig"}) {
		t.Errorf("distinct languages = %v, want [zig]", l)
	}
}

// TestDiscoverChildLanguages_StopsAtMatchedRoot: a language project root is a
// boundary — the walk does not descend into it to find a nested marker.
func TestDiscoverChildLanguages_StopsAtMatchedRoot(t *testing.T) {
	root := testkit.TempDir(t)
	core := filepath.Join(root, "core")
	testkit.Mkdir(t, core)
	testkit.WriteFile(t, filepath.Join(core, "build.zig"), "")
	// A nested Package.swift below the matched zig root must not be reported.
	nested := filepath.Join(core, "vendored")
	testkit.Mkdir(t, nested)
	testkit.WriteFile(t, filepath.Join(nested, "Package.swift"), "")

	p := detectTestPoolMonorepo()
	got := p.DiscoverChildLanguages(root, 5)
	if len(got) != 1 || got[0].Language != "zig" {
		t.Errorf("discovered %v, want a single zig root (the matched root is a boundary)", got)
	}
}

// TestDiscoverChildLanguages_DepthZeroDisables: maxDepth 0 disables discovery.
func TestDiscoverChildLanguages_DepthZeroDisables(t *testing.T) {
	root := testkit.TempDir(t)
	testkit.Mkdir(t, filepath.Join(root, "core"))
	testkit.WriteFile(t, filepath.Join(root, "core", "build.zig"), "")
	if got := detectTestPoolMonorepo().DiscoverChildLanguages(root, 0); got != nil {
		t.Errorf("maxDepth 0 discovered %v, want nil", got)
	}
}

// TestElectPrimary_Order: go wins, else alphabetical by language, tie-broken by
// root path — matching New's deterministic ordering.
func TestElectPrimary_Order(t *testing.T) {
	cases := []struct {
		name string
		in   []DiscoveredRoot
		want DiscoveredRoot
	}{
		{
			name: "alphabetical: swift beats zig",
			in:   []DiscoveredRoot{{Root: "/w/core", Language: "zig"}, {Root: "/w/app", Language: "swift"}},
			want: DiscoveredRoot{Root: "/w/app", Language: "swift"},
		},
		{
			name: "go wins over alphabetically-earlier",
			in:   []DiscoveredRoot{{Root: "/w/app", Language: "swift"}, {Root: "/w/svc", Language: "go"}},
			want: DiscoveredRoot{Root: "/w/svc", Language: "go"},
		},
		{
			name: "same language: lexicographic root",
			in:   []DiscoveredRoot{{Root: "/w/tools", Language: "zig"}, {Root: "/w/core", Language: "zig"}},
			want: DiscoveredRoot{Root: "/w/core", Language: "zig"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ElectPrimary(c.in); got != c.want {
				t.Errorf("ElectPrimary = %+v, want %+v", got, c.want)
			}
		})
	}
}

// TestElectPrimary_MarkerBeatsSniffed pins the compatibility guarantee for the
// markerless census. Language order is alphabetical, so "python" sorts ahead of
// "typescript": without the tier a censused python would take the primary of
// every workspace whose marker-backed primary is typescript, swapping the server
// and the identity line of a project whose files did not move. Asserted in both
// slice orders, because ElectPrimary folds left and a rule that only held when
// the marker-backed entry happened to come first would be no rule at all.
func TestElectPrimary_MarkerBeatsSniffed(t *testing.T) {
	marker := DiscoveredRoot{Root: "/w/app", Language: "typescript"}
	sniffed := DiscoveredRoot{Root: "/w", Language: "python", sniffed: true}

	for _, in := range [][]DiscoveredRoot{{marker, sniffed}, {sniffed, marker}} {
		if got := ElectPrimary(in); got != marker {
			t.Errorf("ElectPrimary(%v) = %+v, want the marker-backed typescript root — "+
				"a file count must not displace a manifest", orderedLangs(in), got)
		}
	}
}

// TestElectPrimary_AllSniffedFollowsFileCount is the regression pin for a defect
// review caught in the first version of the census: with NO marker anywhere,
// every entry is sniffed, and ordering the tier alphabetically elected "html"
// over a "python" owning three times as many files — vscode-html-language-server
// started for a Django-shaped repo, its sources unserved. That is the defect
// weakLangAt's doc comment records as already fixed once, and it was also a
// silent behaviour change: this path used to be ExtLangAt, which picks the
// dominant language.
//
// Counts contradict alphabetical order deliberately, so the assertion cannot be
// satisfied by the order it is meant to rule out.
func TestElectPrimary_AllSniffedFollowsFileCount(t *testing.T) {
	in := []DiscoveredRoot{
		{Root: "/w", Language: "html", sniffed: true, files: 30},
		{Root: "/w", Language: "python", sniffed: true, files: 100},
	}
	want := in[1]
	for _, order := range [][]DiscoveredRoot{in, {in[1], in[0]}} {
		if got := ElectPrimary(order); got != want {
			t.Errorf("ElectPrimary = %+v, want the dominant python — \"html\" sorts first "+
				"alphabetically and must not win on that", got)
		}
	}
}

// TestElectPrimary_SniffedTieFallsBackToLanguageOrder: the count decides only
// when the counts DIFFER. On an equal count the usual go-first-then-alphabetical
// order still picks, or the choice would be arbitrary for that workspace.
func TestElectPrimary_SniffedTieFallsBackToLanguageOrder(t *testing.T) {
	in := []DiscoveredRoot{
		{Root: "/w", Language: "typescript", sniffed: true, files: 12},
		{Root: "/w", Language: "python", sniffed: true, files: 12},
	}
	if got := ElectPrimary(in); got != in[1] {
		t.Errorf("ElectPrimary = %+v, want python — on an equal count the language order stands", got)
	}
}

// TestElectPrimary_MarkerBeatsSniffedRegardlessOfCount: the tier outranks the
// count, not the other way round. A sniffed language owning far more files than
// the marker-backed one still does not take the primary — otherwise the count
// clause would quietly undo the compatibility guarantee the tier exists for.
func TestElectPrimary_MarkerBeatsSniffedRegardlessOfCount(t *testing.T) {
	marker := DiscoveredRoot{Root: "/w/app", Language: "typescript"}
	sniffed := DiscoveredRoot{Root: "/w", Language: "python", sniffed: true, files: 5000}
	if got := ElectPrimary([]DiscoveredRoot{sniffed, marker}); got != marker {
		t.Errorf("ElectPrimary = %+v, want the marker-backed typescript root", got)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
