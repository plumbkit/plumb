package topology_test

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/odvcencio/gotreesitter/grammars"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/topology"
	goext "github.com/plumbkit/plumb/internal/topology/extractors/golang"
	ts "github.com/plumbkit/plumb/internal/topology/extractors/treesitter"
)

// allExtractors mirrors cli.buildExtractors: every supported structural
// extractor, constructed up front (as on every workspace attach).
//
// It is a hand-written mirror because internal/topology cannot import
// internal/cli, so it drifts silently — TypeScript and TSX were missing from it
// for as long as they have existed. Anything added here must also be added to
// cli.extractorCtors, which TestBuildExtractorsCoversRegistry does pin.
func allExtractors() []topology.Extractor {
	return []topology.Extractor{
		goext.New(),
		ts.NewPython(), ts.NewJavaScript(), ts.NewTypeScript(), ts.NewTSX(),
		ts.NewRuby(), ts.NewC(), ts.NewScala(), ts.NewElixir(), ts.NewCSharp(), ts.NewJSON(), ts.NewCSS(), ts.NewPHP(), ts.NewSCSS(), ts.NewXML(), ts.NewLua(), ts.NewCpp(), ts.NewObjC(), ts.NewDart(), ts.NewRust(), ts.NewZig(), ts.NewKotlin(),
		ts.NewSwift(), ts.NewJava(), ts.NewBash(), ts.NewHCL(), ts.NewSQL(),
		ts.NewDockerfile(), ts.NewTOML(), ts.NewYAML(), ts.NewMarkdown(), ts.NewHTML(),
	}
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

// TestResyncMemoryDiscipline is an end-to-end guard for the two memory fixes,
// driven through the real topology indexer rather than a single extractor:
//
//  1. Lazy grammar loading — a workspace that contains only a few languages must
//     decode only those grammars, not all ~15 supported ones (the eager path
//     carried ~307 MB of unused grammar tables).
//  2. Parse-page recycling — indexing many files of one language must not
//     take a fresh set of tree-sitter pages per file (the eager path churned
//     ~1.6 GB through nodeArena during a cold resync).
//
// The grammar cache and the heap counters are process-global; the package runs
// no parallel tests and this test opens a single store (one indexer goroutine),
// so they reflect only this resync.
func TestResyncMemoryDiscipline(t *testing.T) {
	ws := t.TempDir()

	// A workspace of Go + Python + TOML + Markdown only. The other ~11
	// tree-sitter languages (Rust, Swift, Kotlin, Java, Zig, JS, HTML, SQL, …)
	// are deliberately absent.
	const pyFiles = 200
	for i := range pyFiles {
		writeFile(t, ws, fmt.Sprintf("mod_%d.py", i),
			"def f():\n    return g()\n\n\ndef g():\n    pass\n")
	}
	writeFile(t, ws, "main.go", "package main\n\nfunc main() {}\n")
	writeFile(t, ws, "config.toml", "[server]\nhost = \"localhost\"\nport = 8080\n")
	writeFile(t, ws, "README.md", "# Title\n\n## Section\n\nbody text\n")

	// Start from a clean global state, then watch what the resync actually does.
	grammars.PurgeEmbeddedLanguageCache()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	cfg := config.TopologyConfig{MaxFileSizeBytes: 512 * 1024}
	store, err := topology.Open(ws, cfg, allExtractors())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// The indexer starts in "idle" and transitions to "running" once it picks up
	// the initial resync, so "idle" alone is racy at start. Wait until it is idle
	// AND at least one grammar has decoded (proof the resync actually parsed).
	deadline := time.Now().Add(60 * time.Second)
	var loaded int
	for time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		loaded, _ = grammars.EmbeddedLanguageCacheStats()
		if store.Status().IndexerState == "idle" && loaded > 0 {
			break
		}
	}
	if store.Status().IndexerState != "idle" || loaded == 0 {
		t.Fatalf("indexer did not finish parsing within timeout (state=%s, grammars=%d)",
			store.Status().IndexerState, loaded)
	}

	// (1) Lazy grammars: only the present tree-sitter languages decoded.
	if loaded >= 15 {
		t.Fatalf("all %d grammars decoded — lazy grammar loading is not working; a "+
			"Go/Python/TOML/Markdown workspace must not load Rust/Swift/Kotlin/… grammars", loaded)
	}
	// python + toml + markdown are present; allow a small margin but it must stay
	// far below the full supported set.
	if loaded > 5 {
		t.Fatalf("decoded %d grammars for a 3-tree-sitter-language workspace; expected ~3 — grammars are not loading lazily per language", loaded)
	}

	// (2) Page recycling: pyFiles Python files parsed, but each parse's pages go
	// back to gotreesitter's pool when the extractor releases its tree, so the
	// resync allocates about 75 KiB a file, store and database included. With the
	// release removed from extractWith it allocates about 235 KiB a file: the
	// pages come from the heap, less whatever the collector's finalizers hand
	// back, and 200 files outgrow the pool.
	const perFileCeiling = 144 << 10
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	files := uint64(pyFiles + 3)
	if per := (after.TotalAlloc - before.TotalAlloc) / files; per >= perFileCeiling {
		t.Fatalf("resync allocated %d B a file (ceiling %d B): parse pages are not recycled — tree.Release() is not returning them to the pool", per, perFileCeiling)
	}
}
