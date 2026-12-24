package lsppool

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/plumbkit/plumb/internal/testkit"
)

// The weak-marker set is small, promiscuous and — unlike the strong one —
// routinely claimed by two languages at once: an ordinary frontend app ships
// `index.html` beside `package.json`, and a Python service with a frontend ships
// `requirements.txt` beside it. weakLangAt took the first match in the pool's
// language order, which is go-first-then-alphabetical, so "html" won every tie
// it appeared in and vscode-html-language-server was started for applications
// whose sources it cannot serve. These tests pin the tie on the same evidence
// strongLangAt uses: what the project actually contains.

// TestWeakLangAt_IndexHTMLBesidePackageJSONFollowsSources: the reported shape.
// Alphabetical order alone answers html; the sources answer typescript.
func TestWeakLangAt_IndexHTMLBesidePackageJSONFollowsSources(t *testing.T) {
	dir := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(dir, "index.html"), "<html></html>\n")
	testkit.WriteFile(t, filepath.Join(dir, "package.json"), "{}")
	testkit.WriteFile(t, filepath.Join(dir, "about.html"), "<html></html>\n")
	for i := range 5 {
		testkit.WriteFile(t, filepath.Join(dir, "src", fmt.Sprintf("mod%d.ts", i)), "export const x = 1\n")
	}

	if got := defaultsPool(t, "typescript", "html").weakLangAt(dir); got != "typescript" {
		t.Errorf("weakLangAt = %q, want typescript — 5 .ts sources against 1 other "+
			"page decide this root, not the fact that \"html\" sorts first", got)
	}
}

// TestWeakLangAt_ContestedMarkerDoesNotVoteForItself: `index.html` is html's
// weak marker AND an html source file, so counted it arrives as one vote for the
// language it just put in the running — a marker settling the tie its own
// presence created. Strong markers were already discounted for exactly this
// reason (`build.gradle.kts` is Kotlin by extension); weak ones must be too.
//
// The fixture is deliberately balanced at one file each so nothing but the
// discount can decide it.
func TestWeakLangAt_ContestedMarkerDoesNotVoteForItself(t *testing.T) {
	dir := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(dir, "index.html"), "<html></html>\n")
	testkit.WriteFile(t, filepath.Join(dir, "package.json"), "{}")
	testkit.WriteFile(t, filepath.Join(dir, "src", "app.ts"), "export const x = 1\n")

	if got := defaultsPool(t, "typescript", "html").weakLangAt(dir); got != "typescript" {
		t.Errorf("weakLangAt = %q, want typescript — index.html is the marker that "+
			"created this tie and must not also cast the vote that settles it", got)
	}
}

// TestWeakLangAt_RequirementsBesidePackageJSONFollowsSources: the shape the
// python weak markers were added for — a service whose frontend lives in a
// subdirectory. Both directions, because the interesting one is the direction
// language order does NOT already produce ("python" sorts before "typescript",
// so a python answer proves nothing on its own).
func TestWeakLangAt_RequirementsBesidePackageJSONFollowsSources(t *testing.T) {
	tests := []struct {
		name    string
		py, ts  int
		want    string
		because string
	}{
		{"python sources win", 9, 1, "python", "a service with a small build script"},
		{"typescript sources win", 1, 9, "typescript", "a frontend with one deployment script"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := testkit.TempDir(t)
			testkit.WriteFile(t, filepath.Join(dir, "requirements.txt"), "flask\n")
			testkit.WriteFile(t, filepath.Join(dir, "package.json"), "{}")
			for i := range tt.py {
				testkit.WriteFile(t, filepath.Join(dir, "src", fmt.Sprintf("m%d.py", i)), "x = 1\n")
			}
			for i := range tt.ts {
				testkit.WriteFile(t, filepath.Join(dir, "web", fmt.Sprintf("m%d.ts", i)), "export const x = 1\n")
			}
			if got := defaultsPool(t, "python", "typescript").weakLangAt(dir); got != tt.want {
				t.Errorf("weakLangAt = %q, want %s (%s)", got, tt.want, tt.because)
			}
		})
	}
}

// TestWeakLangAt_TruncatedTieDoesNotFallBackToMarkup is the one place the two
// tie-breaks differ, and it is deliberate. strongLangAt discards a truncated
// count and falls back to language order, because every strong candidate brought
// a build file of its own and no ordering of peers is systematically wrong.
// Weak candidates are not peers: "html" sorts first, so the same fallback hands
// html EVERY tie as soon as the tree is big enough to hit the cap — and a tree
// that big is precisely the one least likely to be a static HTML page.
//
// The fixture mirrors TestStrongLangAt_TieBreakStillTruncatesAboveItsBudget:
// the walk is a LIFO over sorted listings, so it pops web/ (200 TypeScript
// modules), then spends the budget in docs/ and stops. 20500 is literal for the
// same reason it is there — a symbolic count scales with the constant and can
// never pin it.
func TestWeakLangAt_TruncatedTieDoesNotFallBackToMarkup(t *testing.T) {
	dir := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(dir, "index.html"), "<html></html>\n")
	testkit.WriteFile(t, filepath.Join(dir, "package.json"), "{}")
	for i := range 200 {
		testkit.WriteFile(t, filepath.Join(dir, "web", "src", fmt.Sprintf("mod%05d.ts", i)), "export const x = 1\n")
	}
	manyFiles(t, dir, "docs", "page", ".png", 20500)

	if got := defaultsPool(t, "typescript", "html").weakLangAt(dir); got != "typescript" {
		t.Errorf("weakLangAt = %q, want typescript — the walk stopped at the %d-file "+
			"cap, and the partial count it did manage (200 .ts) is evidence where "+
			"the language order is only a bias towards markup", got, tieScanMaxFiles)
	}
}

// A single weak claimant is unchanged by the tie-break: it is still that
// language, and no scan runs. Pinned because collecting ALL matches instead of
// returning the first is the change that made a tie possible at all.
func TestWeakLangAt_SingleClaimantIsUnchanged(t *testing.T) {
	dir := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(dir, "package.json"), "{}")
	// A directory of .html files must not move the answer: html claims no weak
	// marker here, so it is not a candidate and dominantAmong never sees it.
	for i := range 20 {
		testkit.WriteFile(t, filepath.Join(dir, "public", fmt.Sprintf("p%02d.html", i)), "<html></html>\n")
	}

	if got := defaultsPool(t, "typescript", "html").weakLangAt(dir); got != "typescript" {
		t.Errorf("weakLangAt = %q, want typescript — only package.json matched, so "+
			"there is no tie for the sources to settle", got)
	}
}

// TestWeakLangAt_PyLockResolvesPython pins the python lock-file marker, which is
// a glob (MarkerPresent supports those). It names the directory it sits in.
func TestWeakLangAt_PyLockResolvesPython(t *testing.T) {
	dir := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(dir, "app.py.lock"), "{}\n")

	if got := defaultsPool(t, "python", "typescript").weakLangAt(dir); got != "python" {
		t.Errorf("weakLangAt = %q, want python — *.py.lock names this directory", got)
	}
}

// TestPyLockIsWeak_ALockedHelperDoesNotClaimAForeignRepo is why that marker is
// weak rather than strong, and it is the regression an adversarial review
// caught before this shipped.
//
// `uv lock --script foo.py` exists FOR loose standalone scripts — exactly the
// deploy/release helpers that live in tools/ or scripts/ inside repositories
// written in some other language. As a STRONG marker it beat weakLangAt
// outright with no tie-break and no source count, so a Node app carrying one
// locked deploy.py resolved python and left every TypeScript source unserved:
// the precise failure this whole change exists to remove, reintroduced by it.
func TestPyLockIsWeak_ALockedHelperDoesNotClaimAForeignRepo(t *testing.T) {
	dir := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(dir, "package.json"), "{}\n")
	testkit.WriteFile(t, filepath.Join(dir, "deploy.py"), "print(1)\n")
	testkit.WriteFile(t, filepath.Join(dir, "deploy.py.lock"), "{}\n")
	for i := range 20 {
		testkit.WriteFile(t, filepath.Join(dir, "src", fmt.Sprintf("m%02d.ts", i)), "export const x = 1\n")
	}
	p := defaultsPool(t, "python", "typescript")

	if got := p.strongLangAt(dir); got != "" {
		t.Errorf("strongLangAt = %q, want \"\" — a per-script lock file must not assert a project root", got)
	}
	// Both weak markers match, so the tie-break counts the sources, and 20 .ts
	// against 1 .py is not close.
	if got := p.weakLangAt(dir); got != "typescript" {
		t.Errorf("weakLangAt = %q, want typescript — the sources must settle a weak tie", got)
	}
}

// The other path the strong marker reached: DiscoverChildLanguages matches
// STRONG markers in subdirectories up to child_scan_depth and, finding any,
// elects one as the connection primary WITHOUT ever consulting the content
// sniff (conn_attach.go only reaches ExtLangAt when discovery returns nothing).
// So one incidentally-locked helper under tools/ could make a manifest-less
// TypeScript monorepo attach pyright rooted at tools/. Weak markers are never
// consulted by child discovery, which closes that path by construction.
func TestPyLockIsWeak_ALockedHelperIsNotADiscoverableChildRoot(t *testing.T) {
	dir := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(dir, "tools", "release.py.lock"), "{}\n")

	if got := defaultsPool(t, "python", "typescript").DiscoverChildLanguages(dir, 2); len(got) != 0 {
		t.Errorf("DiscoverChildLanguages = %v, want none — a per-script lock file must not be elected a monorepo primary", got)
	}
}

// uv.lock is the weak half of the same addition: it travels with a
// pyproject.toml in a well-formed project and without one in a scripts repo, so
// it names the directory it sits in rather than claiming an ancestor.
func TestWeakLangAt_UvLockResolvesPython(t *testing.T) {
	dir := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(dir, "uv.lock"), "version = 1\n")

	if got := defaultsPool(t, "python", "typescript").weakLangAt(dir); got != "python" {
		t.Errorf("weakLangAt = %q, want python — uv.lock is a python weak root marker", got)
	}
}

// TestWeakLangAt_SvelteWithPackageJSONBeatsIndexHTML pins the reported shape:
// a pure Svelte app with package.json, index.html, and .svelte components.
// index.html and package.json are contested weak markers. Before the census
// recognized .svelte files as counting toward the typescript/web ecosystem,
// .svelte files cast zero votes, leaving index.html to win by alphabetical order.
// With .svelte counting in the census, package.json's candidate (typescript) wins.
func TestWeakLangAt_SvelteWithPackageJSONBeatsIndexHTML(t *testing.T) {
	dir := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(dir, "index.html"), "<html></html>\n")
	testkit.WriteFile(t, filepath.Join(dir, "package.json"), "{}")
	for i := range 10 {
		testkit.WriteFile(t, filepath.Join(dir, "src", fmt.Sprintf("Component%d.svelte", i)), "<script></script>\n")
	}

	if got := defaultsPool(t, "typescript", "html").weakLangAt(dir); got != "typescript" {
		t.Errorf("weakLangAt = %q, want typescript — 10 .svelte components settle the tie for package.json, "+
			"not static index.html", got)
	}
}

// TestWeakLangAt_VueWithPackageJSONBeatsIndexHTML tests the same for Vue.
func TestWeakLangAt_VueWithPackageJSONBeatsIndexHTML(t *testing.T) {
	dir := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(dir, "index.html"), "<html></html>\n")
	testkit.WriteFile(t, filepath.Join(dir, "package.json"), "{}")
	for i := range 10 {
		testkit.WriteFile(t, filepath.Join(dir, "src", fmt.Sprintf("Component%d.vue", i)), "<template></template>\n")
	}

	if got := defaultsPool(t, "typescript", "html").weakLangAt(dir); got != "typescript" {
		t.Errorf("weakLangAt = %q, want typescript — 10 .vue components settle the tie for package.json", got)
	}
}
