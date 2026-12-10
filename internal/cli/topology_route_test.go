package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/topology"
)

// A `.h` is C's by path, and the registry has one extractor for C and one for
// Objective-C, so a header that declares Objective-C reaches the right one only
// through the indexer's content check. This runs the real extractors of the real
// registry: with the check removed the header's class and method are not found.
func TestBuildExtractors_ReadAnObjectiveCHeaderAsObjectiveC(t *testing.T) {
	ws := t.TempDir()
	headers := map[string]string{
		"Widget.h": "@interface Widget : NSObject\n- (void)spin;\n@end\n",
		"draw.h":   "void draw(int handle);\n",
	}
	for name, src := range headers {
		if err := os.WriteFile(filepath.Join(ws, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	st, err := topology.Open(ws, config.TopologyConfig{MaxFileSizeBytes: 512 * 1024}, buildExtractors())
	if err != nil {
		t.Fatalf("topology.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()

	for _, tc := range []struct{ path, lang, kind, name string }{
		{"Widget.h", "objc", "class", "Widget"},
		{"Widget.h", "objc", "method", "spin"},
		{"draw.h", "c", "function", "draw"},
	} {
		fromSource, err := st.ExtractSource(ctx, tc.path, []byte(headers[tc.path]))
		if err != nil {
			t.Fatal(err)
		}
		fromFile, err := st.ExtractFile(ctx, tc.path)
		if err != nil {
			t.Fatal(err)
		}
		for way, nodes := range map[string][]topology.Node{"ExtractSource": fromSource, "ExtractFile": fromFile} {
			found := false
			for _, n := range nodes {
				if string(n.Kind) == tc.kind && n.Name == tc.name && n.Language == tc.lang {
					found = true
				}
			}
			if !found {
				t.Errorf("%s(%s): no %s %s in language %s among %d symbols", way, tc.path, tc.kind, tc.name, tc.lang, len(nodes))
			}
		}
	}
}
