package lsppool

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/testkit"
)

// detectTestPoolSwift builds a pool with go (go.mod) and swift (Package.swift +
// the *.xcodeproj/*.xcworkspace globs) to exercise glob root-marker matching.
func detectTestPoolSwift() *Pool {
	return &Pool{
		entries:  make(map[poolKey]*Entry),
		baseCtx:  context.Background(),
		cacheTTL: time.Minute,
		langs: []Language{
			{Name: "go", Config: config.LSPConfig{RootMarkers: []string{"go.mod"}, Enabled: true}},
			{Name: "swift", Config: config.LSPConfig{
				RootMarkers: []string{"Package.swift", "*.xcodeproj", "*.xcworkspace"},
				Enabled:     true,
			}},
		},
	}
}

// TestDetect_XcodeProjMarker: an Xcode app — a *.xcodeproj directory with no
// SwiftPM Package.swift — resolves as swift via the glob root marker.
func TestDetect_XcodeProjMarker(t *testing.T) {
	dir := testkit.TempDir(t)
	testkit.Mkdir(t, filepath.Join(dir, "NoCaps.xcodeproj"))

	_, lang, err := detectTestPoolSwift().Detect(dir)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if lang != "swift" {
		t.Errorf("language: got %s, want swift (*.xcodeproj glob marker)", lang)
	}
}

// TestDetect_XcodeProjFromSubdir: the .xcodeproj sits at the project root while
// sources live in a subdirectory; the strong glob marker is found ancestrally.
func TestDetect_XcodeProjFromSubdir(t *testing.T) {
	root := testkit.TempDir(t)
	testkit.Mkdir(t, filepath.Join(root, "App.xcodeproj"))
	sub := filepath.Join(root, "Sources", "Views")
	testkit.Mkdir(t, sub)

	gotRoot, lang, err := detectTestPoolSwift().Detect(sub)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if lang != "swift" {
		t.Errorf("language: got %s, want swift (ancestral *.xcodeproj)", lang)
	}
	if gotRoot != root {
		t.Errorf("root: got %s, want %s", gotRoot, root)
	}
}

// TestDetect_XcworkspaceMarker: a *.xcworkspace also resolves as swift.
func TestDetect_XcworkspaceMarker(t *testing.T) {
	dir := testkit.TempDir(t)
	testkit.Mkdir(t, filepath.Join(dir, "MyApp.xcworkspace"))

	_, lang, err := detectTestPoolSwift().Detect(dir)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if lang != "swift" {
		t.Errorf("language: got %s, want swift (*.xcworkspace glob marker)", lang)
	}
}
