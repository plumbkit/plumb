package lsppool

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/testkit"
)

func goOnlyPool() *Pool {
	return &Pool{
		entries:  make(map[poolKey]*Entry),
		baseCtx:  context.Background(),
		cacheTTL: time.Minute,
		langs: []Language{
			{Name: "go", Config: config.LSPConfig{RootMarkers: []string{"go.mod"}, Enabled: true}},
		},
	}
}

// TestExtLangAt_PythonAtRoot: a directory of .py files sniffs as Python when
// pyright is active — the reported gitlab/ism-app case (a repo with no manifest).
func TestExtLangAt_PythonAtRoot(t *testing.T) {
	dir := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(dir, "app.py"), "print('hi')\n")
	if lang := detectTestPool().ExtLangAt(dir); lang != "python" {
		t.Errorf("ExtLangAt: got %q, want python", lang)
	}
}

// TestExtLangAt_PythonInSubdir: the sniff descends into subdirectories, so a
// repo whose .py files live under src/ still resolves as Python.
func TestExtLangAt_PythonInSubdir(t *testing.T) {
	dir := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(dir, "src", "pkg", "mod.py"), "x = 1\n")
	if lang := detectTestPool().ExtLangAt(dir); lang != "python" {
		t.Errorf("ExtLangAt: got %q, want python", lang)
	}
}

// TestExtLangAt_InactiveLanguageEmpty: the sniff only fires for an ACTIVE
// language. A pool without Python returns "" for a .py directory.
func TestExtLangAt_InactiveLanguageEmpty(t *testing.T) {
	dir := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(dir, "app.py"), "print('hi')\n")
	if lang := goOnlyPool().ExtLangAt(dir); lang != "" {
		t.Errorf("ExtLangAt: got %q, want \"\" (python not active)", lang)
	}
}

// TestExtLangAt_DepthBound: a source file buried below extScanDepth is not
// found.
func TestExtLangAt_DepthBound(t *testing.T) {
	dir := testkit.TempDir(t)
	// dir/a/b/c/deep.py is 3 levels below the root; extScanDepth is 2.
	testkit.WriteFile(t, filepath.Join(dir, "a", "b", "c", "deep.py"), "x = 1\n")
	if lang := detectTestPool().ExtLangAt(dir); lang != "" {
		t.Errorf("ExtLangAt: got %q, want \"\" (below depth bound)", lang)
	}
}

// TestExtLangAt_DominantLanguageWins: with more .py than .go files, Python wins;
// on an equal count the deterministic order puts Go first.
func TestExtLangAt_DominantLanguageWins(t *testing.T) {
	many := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(many, "a.py"), "")
	testkit.WriteFile(t, filepath.Join(many, "b.py"), "")
	testkit.WriteFile(t, filepath.Join(many, "main.go"), "package main\n")
	if lang := detectTestPool().ExtLangAt(many); lang != "python" {
		t.Errorf("ExtLangAt (2 py, 1 go): got %q, want python", lang)
	}

	tie := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(tie, "a.py"), "")
	testkit.WriteFile(t, filepath.Join(tie, "main.go"), "package main\n")
	if lang := detectTestPool().ExtLangAt(tie); lang != "go" {
		t.Errorf("ExtLangAt (1 py, 1 go tie): got %q, want go (go-first)", lang)
	}
}

// TestDetect_GitRepoWithPyStaysNoneAtDetect locks the architecture: Detect walks
// up only and never content-sniffs — a .py git repo resolves as LanguageNone at
// Detect, and the content sniff happens later, at attach, after child discovery.
func TestDetect_GitRepoWithPyStaysNoneAtDetect(t *testing.T) {
	dir := testkit.TempDir(t)
	testkit.Mkdir(t, filepath.Join(dir, ".git"))
	testkit.WriteFile(t, filepath.Join(dir, "app.py"), "print('hi')\n")
	_, lang, err := detectTestPool().Detect(dir)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if lang != LanguageNone {
		t.Errorf("Detect language: got %q, want %s (sniff must not run in Detect)", lang, LanguageNone)
	}
}

// TestFileLanguage_SvelteCastsVoteInSniff pins the separation between routing
// and the content sniff. langsupport recognises .svelte and .vue as single-file
// components. For ROUTING, fileLanguage returns "" because plumb configures no
// server that can parse them (passing them to typescript-language-server would
// fail). But for the CENSUS (ExtLangAt and weak marker tie-breaks), they count
// toward the typescript/web ecosystem: a project dominated by .svelte files
// resolves typescript when typescript is active, rather than letting a single
// stray .py file hijack the repository or static index.html winning by default.
func TestFileLanguage_SvelteCastsVoteInSniff(t *testing.T) {
	pool := defaultsPool(t, "python", "typescript", "html")
	for _, name := range []string{"App.svelte", "Card.vue"} {
		if got := pool.fileLanguage(name); got != "" {
			t.Errorf("fileLanguage(%q) = %q, want \"\" — no configured server owns it", name, got)
		}
	}

	dir := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(dir, "app.py"), "x = 1\n")
	for i := range 20 {
		testkit.WriteFile(t, filepath.Join(dir, "src", fmt.Sprintf("C%02d.svelte", i)), "<script></script>\n")
	}
	if got := pool.ExtLangAt(dir); got != "typescript" {
		t.Errorf("ExtLangAt = %q, want typescript — 20 .svelte files count toward typescript in census, "+
			"outvoting the one .py file", got)
	}

	// When typescript is inactive, ExtLangAt must stay silent rather than
	// letting the outvoted .py file win.
	if got := goOnlyPool().ExtLangAt(dir); got != "" {
		t.Errorf("ExtLangAt (typescript inactive) = %q, want \"\" — outvoted .py file must not win", got)
	}
}
