//go:build integration

package tools_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/tools"
)

// stressTally is what a stress run counts of the diagnostics answers it collects.
// Safe for concurrent use.
type stressTally struct {
	mu          sync.Mutex
	answers     int
	falseClean  int // a file with an error reported clean
	falseError  int // a clean file reported with an error
	timeouts    int // an answer that gave up waiting for the server
	slowest     time.Duration
	description []string
}

func (s *stressTally) record(run, op int, file string, wantError bool, got string, took time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answers++
	s.slowest = max(s.slowest, took)
	fail := func(what string) {
		s.description = append(s.description, fmt.Sprintf("run %d op %d %s: %s: %q (took %v)", run, op, file, what, got, took))
	}
	switch {
	case strings.Contains(got, "timed out") || strings.HasPrefix(got, "ERR "):
		s.timeouts++
		fail("no answer")
	case wantError && !strings.Contains(got, "oops"):
		s.falseClean++
		fail("FALSE CLEAN")
	case !wantError && strings.Contains(got, "oops"):
		s.falseError++
		fail("false error")
	}
}

// stressSize reads a size from the environment so a longer run can be asked for
// without editing the test; the defaults are what a routine run costs.
func stressSize(name string, fallback int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return fallback
}

// TestIntegration_Diagnostics_RandomInterleavingWithFindReferences_Gopls hammers one
// real gopls (push mode) with find_references and diagnostics on a broken file and a
// clean one, in a random order drawn from a fixed seed per run, some calls in
// parallel and some after the last with no pause. gopls publishes a document's
// diagnostics in stages, so a diagnostics call that takes the first, empty,
// publication as its answer reports the broken file clean; and callers sharing an
// open see no new publication, so one that has the document taken from under it waits
// out its timeout. The run asserts neither happens.
//
// PLUMB_STRESS_RUNS and PLUMB_STRESS_OPS lengthen it (runs of ops operations each).
func TestIntegration_Diagnostics_RandomInterleavingWithFindReferences_Gopls(t *testing.T) {
	runs, ops := stressSize("PLUMB_STRESS_RUNS", 5), stressSize("PLUMB_STRESS_OPS", 50)
	tally := &stressTally{}

	for run := range runs {
		ws := t.TempDir()
		write := func(name, src string) string {
			path := filepath.Join(ws, name)
			if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
				t.Fatal(err)
			}
			return path
		}
		write("go.mod", "module stress\n\ngo 1.23\n")
		broken := write("broken.go", "package stress\n\nfunc Broken() int { return \"oops\" }\n\nfunc Use() int { return Broken() }\n")
		clean := write("clean.go", "package stress\n\nfunc Clean() int { return 1 }\n\nfunc UseClean() int { return Clean() }\n")
		files := []struct {
			path, symbol string
			wantError    bool
		}{{broken, "Broken", true}, {clean, "Clean", false}}

		ad := startGoplsAdapter(t, ws, false)
		inv := newTestInvalidator(t).WithSettling(200*time.Millisecond, 2*time.Second)
		ad.Subscribe(inv.Handle)
		refs := tools.NewFindReferences(ad, nil, time.Minute, 30*time.Second)
		diag := tools.NewDiagnosticsWithOpener(inv, ad)

		if out, err := runNavUntil(t, func(ctx context.Context) (string, error) {
			return refs.Execute(ctx, navArgs(t, map[string]any{"uri": broken, "symbol_name": "Broken"}))
		}, time.Now().Add(45*time.Second)); err != nil {
			t.Fatalf("run %d: find_references warm-up: out=%q err=%v", run, out, err)
		}

		rng := rand.New(rand.NewPCG(uint64(run)+1, 42))
		var wg sync.WaitGroup
		for op := range ops {
			f := files[rng.IntN(len(files))]
			diagnose, byName, parallel := rng.IntN(2) == 0, rng.IntN(2) == 0, rng.IntN(2) == 0
			call := func() {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				if diagnose {
					start := time.Now()
					got, err := diag.Execute(ctx, navArgs(t, map[string]any{"uri": f.path}))
					if err != nil {
						got = "ERR " + err.Error()
					}
					tally.record(run, op, filepath.Base(f.path), f.wantError, got, time.Since(start))
					return
				}
				args := map[string]any{"uri": f.path, "line": 2, "character": 5}
				if byName {
					args = map[string]any{"uri": f.path, "symbol_name": f.symbol}
				}
				_, _ = refs.Execute(ctx, navArgs(t, args))
			}
			if parallel {
				wg.Add(1)
				go func() { defer wg.Done(); call() }()
			} else {
				call()
			}
		}
		wg.Wait()
	}

	for _, d := range tally.description {
		t.Log(d)
	}
	t.Logf("gopls stress: %d runs x %d ops: %d diagnostics answers, %d false-clean, %d false-error, %d timeouts, slowest answer %v",
		runs, ops, tally.answers, tally.falseClean, tally.falseError, tally.timeouts, tally.slowest.Round(time.Millisecond))
	if tally.answers == 0 {
		t.Fatal("no diagnostics answers were collected: the run measured nothing")
	}
	if tally.falseClean+tally.falseError+tally.timeouts > 0 {
		t.Fatalf("%d false-clean, %d false-error, %d timed-out answers of %d", tally.falseClean, tally.falseError, tally.timeouts, tally.answers)
	}
}
