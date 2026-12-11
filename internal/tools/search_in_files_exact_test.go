package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A search whose match count equals max_results is complete, and must not say
// "more matches exist": the cap used to be declared reached the moment the pool
// ran dry, whether or not another match was there. One match more is a real
// cut: the control half. Spread over several files, so the walk has to keep
// going after the pool is spent to find out.
func TestSearchInFiles_ExactlyMaxResultsIsNotTruncated(t *testing.T) {
	for _, tc := range []struct {
		name      string
		hits      int
		truncated bool
	}{
		{"exactly the cap", 6, false},
		{"one past the cap", 7, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for i := range tc.hits {
				// One hit per file, each file padded so the hit is not first.
				body := fmt.Sprintf("filler\nfiller\nneedle %d\n", i)
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%02d.txt", i)), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			out := runSearchCap(t, map[string]any{"pattern": "needle", "path": dir, "max_results": 6})
			if got := len(searchHitLineRE.FindAllString(out, -1)); got != 6 {
				t.Errorf("want 6 match lines, got %d:\n%s", got, out)
			}
			// The leading banner is the instrument: the trailing summary also says
			// "limit reached", so matching it would pass with the banner deleted.
			cut := strings.HasPrefix(out, "\u26a0 TRUNCATED")
			if cut != tc.truncated {
				t.Errorf("reported a cut = %v, want %v:\n%s", cut, tc.truncated, out)
			}
		})
	}
}
