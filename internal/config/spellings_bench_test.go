package config

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/plumbkit/plumb/internal/paths"
)

// BenchmarkLookupOf measures one lookup of a directory that is recorded, in a
// store of other directories' records. A record that remembers its directory is
// skipped without touching the filesystem; a legacy record has no target to
// compare and costs one symlink resolution on every lookup, which is what every
// record cost before targets were remembered.
//
// The figures are from an idle 12-core darwin machine: the system was 86% idle
// when the run began and 78% idle when it ended
// (go test -bench LookupOf -benchtime=50x -count=3 ./internal/config), per lookup:
//
//	records    remember a target    legacy (no target)
//	     10          ~ 12 µs              ~ 0.11 ms
//	    100          ~ 14 µs              ~ 1.1  ms
//	   1000          ~ 35 µs              ~ 12   ms
//
// Do not compare them with a run on a busy machine: at a load average of 17, with
// other test suites running, the same benchmark read two to three times slower.
// The legacy figure scales with the number of records. It is paid only by records
// no write has touched since targets were remembered, and falls away as each is
// rewritten.
func BenchmarkLookupOf(b *testing.B) {
	const most = 1000
	base := b.TempDir()
	dirs := make([]string, most)
	for i := range dirs {
		dirs[i] = filepath.Join(base, fmt.Sprintf("proj-%04d", i))
		if err := os.MkdirAll(dirs[i], 0o755); err != nil {
			b.Fatal(err)
		}
	}
	for _, kind := range []struct {
		name     string
		remember bool
	}{
		{"remember a target", true},
		{"legacy", false},
	} {
		for _, n := range []int{10, 100, most} {
			b.Run(fmt.Sprintf("%s/%d records", kind.name, n), func(b *testing.B) {
				m := make(map[string]trustRecord, n)
				for _, dir := range dirs[:n] {
					rec := trustRecord{Trusted: true}
					if kind.remember {
						rec.Target = paths.Canonical(dir)
					}
					m[canonRoot(dir)] = rec
				}
				root := dirs[n-1]
				b.ResetTimer()
				for range b.N {
					if got := lookupOf(m, root).found; len(got) != 1 {
						b.Fatalf("found %q, want only root's own record", got)
					}
				}
			})
		}
	}
}
