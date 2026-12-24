package cli

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/clientsetup"
	"github.com/plumbkit/plumb/internal/tools"
)

// TestBareRepointDoesNotSilentlyDropTheAllowlist is the regression test for the
// review's reproduction: `--lean` writes 21 names, the binary moves, doctor
// warns and prints a fix, the user runs exactly that fix — and their tool
// surface silently widens back to 57 because a bare re-register clears the key.
//
// The fix line is doctor's only actionable output on that path, so it is the
// place the allowlist has to survive: it must carry --lean whenever the client's
// config holds an allowlist today, and must NOT suggest it otherwise (a flag
// that appears unbidden would pin a surface the user never asked to narrow).
func TestBareRepointDoesNotSilentlyDropTheAllowlist(t *testing.T) {
	const (
		movedBin   = "/nonexistent/moved-away/plumb"
		currentBin = "/usr/local/bin/plumb"
	)

	for _, client := range []string{"codex", "gemini"} {
		t.Run(client, func(t *testing.T) {
			target := setupTargetNamed(t, client)
			cfgName := filepath.Base(mustPath(t, target.PathFn))

			leanPath := filepath.Join(t.TempDir(), cfgName)
			if err := registerLean(t, target, leanPath, movedBin, true); err != nil {
				t.Fatalf("lean register: %v", err)
			}
			res := classifyClientBinary(target, leanPath, currentBin)
			if res.fix == "" {
				t.Fatalf("a missing registered binary must carry a fix line: %+v", res)
			}
			wantCmd := "plumb setup " + client + " --lean"
			if !strings.Contains(res.fix, wantCmd) {
				t.Errorf("doctor's repoint fix is %q — following it runs a bare re-register, which clears the allowlist "+
					"and widens the surface from %d tools back to the full registry. Want it to name %q.",
					res.fix, len(tools.LeanToolNames()), wantCmd)
			}

			barePath := filepath.Join(t.TempDir(), cfgName)
			if err := registerLean(t, target, barePath, movedBin, false); err != nil {
				t.Fatalf("bare register: %v", err)
			}
			if bare := classifyClientBinary(target, barePath, currentBin); strings.Contains(bare.fix, "--lean") {
				t.Errorf("a client with no allowlist must be repointed with the plain command, got %q", bare.fix)
			}
		})
	}

	// Kimi preserves the key on a bare re-register, so its repoint was never
	// destructive — and there `--lean` can only make things WORSE, because it
	// REPLACES the list. The suggestion therefore turns on the grade, not on mere
	// presence: only a list that reads as plumb's own aged snapshot is worth
	// refreshing, and a hand-picked one must be left exactly alone.
	t.Run("kimi-code", func(t *testing.T) {
		lean := tools.LeanToolNames()
		for _, tc := range []struct {
			name      string
			allowlist []string
			wantLean  bool
		}{
			{"hand-picked list is not plumb's to replace", []string{"read_file", "edit_file", "git"}, false},
			{"a current snapshot has nothing to refresh", lean, false},
			{"an aged snapshot is worth refreshing", lean[:len(lean)-1], true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "mcp.json")
				writeKimiAllowlist(t, path, movedBin, tc.allowlist)
				res := classifyClientBinary(setupTargetNamed(t, "kimi-code"), path, currentBin)
				if got := strings.Contains(res.fix, "--lean"); got != tc.wantLean {
					t.Errorf("repoint fix %q suggests --lean = %v, want %v — a bare re-register "+
						"preserves the key here, so --lean is the destructive option", res.fix, got, tc.wantLean)
				}
			})
		}
	})
}

// setupTargetNamed is the shipped setup target of a client.
func setupTargetNamed(t *testing.T, use string) clientsetup.Target {
	t.Helper()
	for _, target := range clientsetup.Targets() {
		if target.Use == use {
			return target
		}
	}
	t.Fatalf("no setup target %q", use)
	return clientsetup.Target{}
}

// kimiLean is the lean client for Kimi Code.
func kimiLean(t *testing.T) clientsetup.LeanClient {
	t.Helper()
	c, ok := clientsetup.LeanClientFor("kimi-code")
	if !ok {
		t.Fatal("kimi-code is no lean client")
	}
	return c
}

// registerLean registers bin at path as `plumb setup <client>` does, with or
// without --lean.
func registerLean(t *testing.T, target clientsetup.Target, path, bin string, lean bool) error {
	t.Helper()
	cmd, _, err := rootCmd.Find([]string{"setup", target.Use})
	if err != nil {
		t.Fatal(err)
	}
	flag := cmd.Flags().Lookup("lean")
	if flag == nil {
		t.Fatalf("plumb setup %s has no --lean", target.Use)
	}
	t.Cleanup(func() { _ = flag.Value.Set("false") })
	if err := flag.Value.Set(strconv.FormatBool(lean)); err != nil {
		t.Fatal(err)
	}
	_, _, err = target.IntoFn(path, bin)
	return err
}
