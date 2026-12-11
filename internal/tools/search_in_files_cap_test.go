package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// searchHitLineRE matches one rendered match line ("  12:> text"), as opposed
// to a context line ("  12:  text").
var searchHitLineRE = regexp.MustCompile(`(?m)^\s+\d+:> `)

func runSearchCap(t *testing.T, args map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	out, err := NewSearchInFiles(nil, nil, nil, 0).Execute(context.Background(), raw)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	return out
}

// TestSearchInFiles_MaxResultsCapsMatchLinesPerHit pins that max_results caps
// MATCH LINES, not files: a single file holding many hits used to be emitted
// whole (1,070 lines for max_results=3 on a changelog) because the cap was
// applied only between files. The same file-granular cap let a directory
// search overshoot whenever its first file to finish held more than the limit.
func TestSearchInFiles_MaxResultsCapsMatchLinesPerHit(t *testing.T) {
	dir := t.TempDir()
	var body strings.Builder
	for i := range 50 {
		fmt.Fprintf(&body, "needle %d\nfiller\n", i)
	}
	big := filepath.Join(dir, "big.md")
	if err := os.WriteFile(big, []byte(body.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"single file", map[string]any{"pattern": "needle", "path": big, "max_results": 3}},
		{"directory", map[string]any{"pattern": "needle", "path": dir, "max_results": 3}},
		{"single file with context", map[string]any{"pattern": "needle", "path": big, "max_results": 3, "context_lines": 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := runSearchCap(t, tc.args)
			if got := len(searchHitLineRE.FindAllString(out, -1)); got != 3 {
				t.Errorf("want exactly 3 match lines, got %d:\n%s", got, out)
			}
			if !strings.HasPrefix(out, "\u26a0 TRUNCATED \u2014 3 of 3+ hits shown") {
				t.Errorf("the first line should say the first 3 hit(s) are shown:\n%s", out)
			}
			if strings.Contains(out, "needle 3\n") {
				t.Errorf("the fourth hit must not be rendered:\n%s", out)
			}
		})
	}
}

// TestSearchInFiles_MaxResultsSharedAcrossFiles pins that the cap is one pool
// shared by every file, so several files each under the limit still sum to it.
func TestSearchInFiles_MaxResultsSharedAcrossFiles(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("needle one\nneedle two\nneedle three\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out := runSearchCap(t, map[string]any{"pattern": "needle", "path": dir, "max_results": 4})
	if got := len(searchHitLineRE.FindAllString(out, -1)); got != 4 {
		t.Errorf("want exactly 4 match lines across three files, got %d:\n%s", got, out)
	}
}

// TestSearchInFiles_DefaultMaxResultsUnchanged pins the default cap of 200 and
// that a search under the cap is not marked truncated.
func TestSearchInFiles_DefaultMaxResultsUnchanged(t *testing.T) {
	dir := t.TempDir()
	var body strings.Builder
	for i := range 250 {
		fmt.Fprintf(&body, "needle %d\n", i)
	}
	big := filepath.Join(dir, "big.txt")
	if err := os.WriteFile(big, []byte(body.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	out := runSearchCap(t, map[string]any{"pattern": "needle", "path": big})
	if got := len(searchHitLineRE.FindAllString(out, -1)); got != 200 {
		t.Errorf("default cap: want 200 match lines, got %d", got)
	}

	small := filepath.Join(dir, "small.txt")
	if err := os.WriteFile(small, []byte("needle a\nneedle b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out = runSearchCap(t, map[string]any{"pattern": "needle", "path": small})
	if got := len(searchHitLineRE.FindAllString(out, -1)); got != 2 {
		t.Errorf("under the cap: want 2 match lines, got %d:\n%s", got, out)
	}
	if strings.Contains(out, "limit reached") {
		t.Errorf("a search under the cap must not report truncation:\n%s", out)
	}
}
