package clientsetup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/plumbkit/plumb/internal/testkit"
	"github.com/plumbkit/plumb/internal/tools"
)

// wantLeanTools is the allowlist kimiCodeInto must write, as it round-trips
// through JSON ([]any of string). Derived from tools.LeanToolNames(), never a
// literal count — the point is that the allowlist tracks the lean set.
func wantLeanTools() []any {
	names := tools.LeanToolNames()
	out := make([]any, len(names))
	for i, n := range names {
		out[i] = n
	}
	return out
}

// readKimiPlumbEntry returns the plumb server entry from a Kimi-shaped mcp.json.
func readKimiPlumbEntry(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("parsing %s: %v", path, err)
	}
	servers, ok := cfg["mcpServers"].(map[string]any)
	if !ok {
		t.Fatalf("mcpServers missing or not an object in %s: %v", path, cfg)
	}
	entry, ok := servers["plumb"].(map[string]any)
	if !ok {
		t.Fatalf("plumb entry missing or not an object in %s: %v", path, servers)
	}
	return entry
}

func assertLeanAllowlist(t *testing.T, path string) {
	t.Helper()
	got := readKimiPlumbEntry(t, path)["enabledTools"]
	if !reflect.DeepEqual(got, wantLeanTools()) {
		t.Errorf("enabledTools = %v, want %v", got, wantLeanTools())
	}
}

// TestKimiCodeInto_Lean walks the whole --lean contract. The cases that matter
// most are (b) and (d): (b) is the short-circuit defeat — without the
// lean-aware idempotence predicate, --lean would silently do nothing on an
// already-registered machine, which is every existing user; (d) is the
// preservation contract shared with Codex's approval tables — a later bare
// re-register (including `plumb setup --all`) must not drop the allowlist.
func TestKimiCodeInto_Lean(t *testing.T) {
	const bin = "/usr/local/bin/plumb"

	t.Run("fresh config with lean writes the sorted allowlist", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "mcp.json")
		added, preserved, err := kimiCodeInto(path, bin, true)
		if err != nil {
			t.Fatalf("kimiCodeInto: %v", err)
		}
		if !added {
			t.Error("expected added=true for a fresh config")
		}
		if len(preserved) != 0 {
			t.Errorf("expected no preserved servers, got %v", preserved)
		}
		entry := readKimiPlumbEntry(t, path)
		if entry["command"] != bin {
			t.Errorf("command = %v, want %q", entry["command"], bin)
		}
		assertLeanAllowlist(t, path)
	})

	t.Run("already registered without the key: lean adds it", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "mcp.json")
		if _, _, err := kimiCodeInto(path, bin, false); err != nil {
			t.Fatalf("bare register: %v", err)
		}
		if _, has := readKimiPlumbEntry(t, path)["enabledTools"]; has {
			t.Fatal("a bare register must not write enabledTools")
		}
		added, _, err := kimiCodeInto(path, bin, true)
		if err != nil {
			t.Fatalf("lean register: %v", err)
		}
		if !added {
			t.Error("expected added=true — the same-binary short-circuit must not swallow --lean")
		}
		assertLeanAllowlist(t, path)
	})

	t.Run("second lean run is a no-op", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "mcp.json")
		if _, _, err := kimiCodeInto(path, bin, true); err != nil {
			t.Fatalf("first lean run: %v", err)
		}
		added, _, err := kimiCodeInto(path, bin, true)
		if err != nil {
			t.Fatalf("second lean run: %v", err)
		}
		if added {
			t.Error("expected added=false on an identical second --lean run")
		}
		assertLeanAllowlist(t, path)
	})

	t.Run("bare re-register preserves the allowlist", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "mcp.json")
		if _, _, err := kimiCodeInto(path, bin, true); err != nil {
			t.Fatalf("lean register: %v", err)
		}
		added, _, err := kimiCodeInto(path, bin, false)
		if err != nil {
			t.Fatalf("bare re-register: %v", err)
		}
		if added {
			t.Error("expected added=false — the entry already points at this binary")
		}
		assertLeanAllowlist(t, path)
	})

	t.Run("repointing the binary preserves the allowlist", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "mcp.json")
		if _, _, err := kimiCodeInto(path, "/old/plumb", true); err != nil {
			t.Fatalf("lean register: %v", err)
		}
		added, _, err := kimiCodeInto(path, bin, false)
		if err != nil {
			t.Fatalf("repoint: %v", err)
		}
		if !added {
			t.Error("expected added=true — the binary changed")
		}
		entry := readKimiPlumbEntry(t, path)
		if entry["command"] != bin {
			t.Errorf("command = %v, want the new binary %q", entry["command"], bin)
		}
		assertLeanAllowlist(t, path)
	})

	t.Run("lean replaces a hand-edited allowlist", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "mcp.json")
		if _, _, err := kimiCodeInto(path, bin, false); err != nil {
			t.Fatalf("bare register: %v", err)
		}
		custom := map[string]any{"mcpServers": map[string]any{"plumb": map[string]any{
			"command":      bin,
			"args":         []string{"serve"},
			"enabledTools": []string{"read_file"},
		}}}
		if err := WriteJSON(path, custom); err != nil {
			t.Fatalf("writing custom config: %v", err)
		}
		added, _, err := kimiCodeInto(path, bin, true)
		if err != nil {
			t.Fatalf("lean over custom: %v", err)
		}
		if !added {
			t.Error("expected added=true — a custom list must be replaced by --lean")
		}
		assertLeanAllowlist(t, path)
	})

	t.Run("other MCP servers are preserved", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "mcp.json")
		seed := map[string]any{"mcpServers": map[string]any{"other": map[string]any{"command": "/bin/other"}}}
		if err := WriteJSON(path, seed); err != nil {
			t.Fatalf("seeding config: %v", err)
		}
		_, preserved, err := kimiCodeInto(path, bin, true)
		if err != nil {
			t.Fatalf("kimiCodeInto: %v", err)
		}
		if !reflect.DeepEqual(preserved, []string{"other"}) {
			t.Errorf("preserved = %v, want [other]", preserved)
		}
		assertLeanAllowlist(t, path)
	})
}

// setupSubcommand returns the generated `plumb setup <use>` command, failing the
// test when the subcommand does not exist.
func setupSubcommand(t *testing.T, use string) *cobra.Command {
	t.Helper()
	for _, c := range setupCmd.Commands() {
		if c.Name() == use {
			return c
		}
	}
	t.Fatalf("`plumb setup %s` subcommand not found on the command tree", use)
	return nil
}

// TestKimiLeanFlagOnTheCommand pins the CLI seam. Every other test in this file
// calls kimiCodeInto directly, so they all stay green if the generated cobra
// command loses the flag — and `plumb setup kimi-code --lean` then dies with
// "unknown flag" before any of the tested code runs. It asserts three things:
// the flag exists on the kimi-code command, it is bound to the var the target's
// IntoFn actually reads, and it is per-target rather than global (a control
// client must not grow it).
func TestKimiLeanFlagOnTheCommand(t *testing.T) {
	kimi := setupSubcommand(t, "kimi-code")
	flag := kimi.Flags().Lookup("lean")
	if flag == nil {
		t.Fatal("`plumb setup kimi-code` must expose --lean — the Target.flags hook is what registers it")
	}

	t.Cleanup(func() {
		setupKimiLeanFlag = false
		_ = kimi.Flags().Set("lean", "false")
	})
	if setupKimiLeanFlag {
		t.Fatal("setupKimiLeanFlag should default to false")
	}
	if err := kimi.Flags().Set("lean", "true"); err != nil {
		t.Fatalf("setting --lean: %v", err)
	}
	if !setupKimiLeanFlag {
		t.Error("--lean must be bound to setupKimiLeanFlag — the var the Kimi target's IntoFn reads")
	}

	if f := setupSubcommand(t, "cursor").Flags().Lookup("lean"); f != nil {
		t.Error("--lean must be Kimi-only; a target without a flags hook must not get it")
	}
}

// TestRunSetupTargetPrintsTheNote pins the other half of the seam: the note hook
// fires on BOTH of Register's exits. The already-registered path is the
// one that matters — a repeat `plumb setup kimi-code --lean` writes nothing, so
// the note is the only confirmation the user gets that the allowlist is in
// place. A nil hook must stay silent.
func TestRunSetupTargetPrintsTheNote(t *testing.T) {
	const marker = "::note-hook-fired::"
	path := filepath.Join(t.TempDir(), "mcp.json")
	target := Target{
		Use:    "kimi-code",
		Name:   "Test Client",
		PathFn: func() (string, error) { return path, nil },
		IntoFn: func(cfgPath, plumbBin string) (bool, []string, error) {
			return kimiCodeInto(cfgPath, plumbBin, true)
		},
		note: func() string { return marker },
	}

	run := func() string {
		return testkit.CaptureStdout(t, func() {
			if err := Register(target); err != nil {
				t.Errorf("Register: %v", err)
			}
		})
	}

	if out := run(); !strings.Contains(out, marker) {
		t.Errorf("the note must print after a fresh registration:\n%s", out)
	}

	out := run()
	if !strings.Contains(out, "already registered") {
		t.Fatalf("expected the second run to take the already-registered path:\n%s", out)
	}
	if !strings.Contains(out, marker) {
		t.Errorf("the note must print on the already-registered path too:\n%s", out)
	}

	target.note = nil
	if out := run(); strings.Contains(out, marker) {
		t.Errorf("a target with no note hook must print nothing extra:\n%s", out)
	}
}

// TestKimiLeanNote pins the hint to its trigger and its content: silent without
// --lean, and when it fires it must name the refresh command and the tool count,
// because a stale snapshot is the allowlist's only failure mode.
func TestKimiLeanNote(t *testing.T) {
	t.Cleanup(func() { setupKimiLeanFlag = false })

	setupKimiLeanFlag = false
	if got := kimiLeanNote(); got != "" {
		t.Errorf("note without --lean = %q, want empty", got)
	}

	setupKimiLeanFlag = true
	got := kimiLeanNote()
	for _, want := range []string{"enabledTools", "plumb setup kimi-code --lean", "snapshot"} {
		if !strings.Contains(got, want) {
			t.Errorf("note missing %q: %q", want, got)
		}
	}
	if !strings.Contains(got, strconv.Itoa(len(tools.LeanToolNames()))) {
		t.Errorf("note should state the pinned tool count: %q", got)
	}
}

// TestKimiTargetWiresTheNoteHook pins the SHIPPED target, which
// TestRunSetupTargetPrintsTheNote does not: that test builds its own
// Target, so it proves Register honours a note hook rather than that
// the kimi-code entry has one. Delete `note: kimiLeanNote` from
// extraSetupTargets and the whole suite stays green while
// `plumb setup kimi-code --lean` silently stops confirming the allowlist on the
// already-registered path — the path where it writes nothing else, so the note
// is the user's only evidence the allowlist is in place.
func TestKimiTargetWiresTheNoteHook(t *testing.T) {
	t.Cleanup(func() { setupKimiLeanFlag = false })

	kimi := shippedKimiTarget(t)
	if kimi.note == nil {
		t.Fatal("the kimi-code target must wire a note hook — without it `plumb setup kimi-code --lean` confirms nothing on the already-registered path")
	}

	setupKimiLeanFlag = false
	if got := kimi.note(); got != "" {
		t.Errorf("the target's note must stay silent without --lean, got %q", got)
	}

	setupKimiLeanFlag = true
	got := kimi.note()
	for _, want := range []string{"enabledTools", "plumb setup kimi-code --lean", "snapshot"} {
		if !strings.Contains(got, want) {
			t.Errorf("the target's note hook must be kimiLeanNote; missing %q in %q", want, got)
		}
	}
}

// TestKimiTargetWiresTheLeanFlag pins the other half of the shipped target: its
// IntoFn must READ setupKimiLeanFlag, not merely exist. Every other --lean test
// either calls kimiCodeInto directly with an explicit lean argument or checks
// the cobra flag binding, so replacing the target's closure with
// `kimiCodeInto(cfgPath, plumbBin, false)` leaves the whole suite green while
// `plumb setup kimi-code --lean` silently stops writing the allowlist — and
// kimiLeanNote still prints "enabledTools now pins the N lean plumb tools",
// telling the user something that did not happen.
//
// It drives the SHIPPED target end to end (Targets → IntoFn → a real
// config on disk) in both flag states, because only the pair proves the wiring:
// the true case alone would pass a hardcoded `true`, the false case alone a
// hardcoded `false`.
func TestKimiTargetWiresTheLeanFlag(t *testing.T) {
	t.Cleanup(func() { setupKimiLeanFlag = false })
	const bin = "/usr/local/bin/plumb"
	kimi := shippedKimiTarget(t)

	setupKimiLeanFlag = false
	barePath := filepath.Join(t.TempDir(), "mcp.json")
	if _, _, err := kimi.IntoFn(barePath, bin); err != nil {
		t.Fatalf("bare register through the shipped target: %v", err)
	}
	if _, has := readKimiPlumbEntry(t, barePath)["enabledTools"]; has {
		t.Error("the shipped target wrote an allowlist without --lean — its IntoFn ignores setupKimiLeanFlag")
	}

	setupKimiLeanFlag = true
	leanPath := filepath.Join(t.TempDir(), "mcp.json")
	added, _, err := kimi.IntoFn(leanPath, bin)
	if err != nil {
		t.Fatalf("lean register through the shipped target: %v", err)
	}
	if !added {
		t.Error("expected added=true for a fresh --lean registration")
	}
	assertLeanAllowlist(t, leanPath)
}

// shippedKimiTarget returns the kimi-code entry as `plumb setup` actually ships
// it, so a test drives the real wiring rather than a locally-built lookalike.
func shippedKimiTarget(t *testing.T) Target {
	t.Helper()
	for _, tgt := range Targets() {
		if tgt.Use == "kimi-code" {
			return tgt
		}
	}
	t.Fatal("no kimi-code entry in Targets()")
	return Target{}
}
