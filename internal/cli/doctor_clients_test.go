package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/plumbkit/plumb/internal/clientsetup"
)

func TestCheckClaudeDesktopExtraProfiles(t *testing.T) {
	dir := t.TempDir()
	binA := filepath.Join(dir, "binA")
	binB := filepath.Join(dir, "binB")
	for _, p := range []string{binA, binB} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o700); err != nil { //nolint:gosec // test fixture
			t.Fatal(err)
		}
	}

	t.Run("no extras found is omitted", func(t *testing.T) {
		claudeDesktopBase(t)
		_, ok := checkClaudeDesktopExtraProfiles(binA)
		if ok {
			t.Error("expected ok=false when no extra profile exists")
		}
	})

	t.Run("missing registered binary is a failure", func(t *testing.T) {
		base := claudeDesktopBase(t)
		p := filepath.Join(base, "Claude-Personal", "claude_desktop_config.json")
		if _, _, err := clientsetup.ClaudeDesktop.IntoFn(p, filepath.Join(dir, "gone")); err != nil {
			t.Fatal(err)
		}
		res, ok := checkClaudeDesktopExtraProfiles(binA)
		if !ok || res.ok {
			t.Errorf("got (ok=%v, present=%v), want a failing result", res.ok, ok)
		}
	})

	t.Run("mismatched binary is a warning", func(t *testing.T) {
		base := claudeDesktopBase(t)
		p := filepath.Join(base, "Claude-Personal", "claude_desktop_config.json")
		if _, _, err := clientsetup.ClaudeDesktop.IntoFn(p, binA); err != nil {
			t.Fatal(err)
		}
		res, ok := checkClaudeDesktopExtraProfiles(binB)
		if !ok || !res.ok || !res.warn {
			t.Errorf("got (ok=%v, warn=%v, present=%v), want ok+warn", res.ok, res.warn, ok)
		}
	})

	t.Run("matching binary is a clean pass", func(t *testing.T) {
		base := claudeDesktopBase(t)
		p := filepath.Join(base, "Claude-Personal", "claude_desktop_config.json")
		if _, _, err := clientsetup.ClaudeDesktop.IntoFn(p, binA); err != nil {
			t.Fatal(err)
		}
		res, ok := checkClaudeDesktopExtraProfiles(binA)
		if !ok || !res.ok || res.warn {
			t.Errorf("got (ok=%v, warn=%v, present=%v), want clean pass", res.ok, res.warn, ok)
		}
	})
}

// TestCheckOneClientDSHInstalledNoConfig pins the doctor side of the dsh
// detection: an absent home patch with the home dir present is "not
// registered" with a setup fix, not "not installed".
func TestCheckOneClientDSHInstalledNoConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cordis.patch.yml") // never created
	c := targetAt(t, "dsh", path, true)
	res := checkOneClient(c, "")
	if res.ok {
		t.Error("expected ok=false for an installed-but-unregistered client")
	}
	if res.detail != "installed, but plumb is not registered (no config yet)" {
		t.Errorf("unexpected detail: %q", res.detail)
	}
	if res.fix != "run `plumb setup dsh`" {
		t.Errorf("unexpected fix: %q", res.fix)
	}

	res = checkOneClient(targetAt(t, "dsh", path, false), "")
	if res.ok || res.detail != "not installed or config not found" {
		t.Errorf("detector-negative client should report not installed: got %+v", res)
	}
}

func TestCheckOneClient_UnverifiedPlatformReadsAsNotInstalled(t *testing.T) {
	c := clientsetup.Target{
		Use:  "kimi-work",
		Name: "Kimi Work",
		PathFn: func() (string, error) {
			return "", fmt.Errorf("%w: set KIMI_WORK_HOME", clientsetup.ErrPlatformUnverified)
		},
	}
	res := checkOneClient(c, "/opt/plumb")
	if res.detail != "not installed or config not found" {
		t.Errorf("detail = %q, want the not-installed wording", res.detail)
	}
	if res.fix == "" {
		t.Error("doctor must still say what would make this client work")
	}
}

func TestClassifyClientBinary(t *testing.T) {
	dir := t.TempDir()
	binA := filepath.Join(dir, "binA")
	binB := filepath.Join(dir, "binB")
	for _, p := range []string{binA, binB} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o700); err != nil { //nolint:gosec // test fixture
			t.Fatal(err)
		}
	}

	codex := func() clientsetup.Target {
		return clientsetup.Target{Use: "codex", ExtractFn: clientsetup.Codex.ExtractFn}
	}
	writeCodex := func(cmd string) string {
		p := filepath.Join(t.TempDir(), "config.toml")
		if _, _, err := clientsetup.Codex.IntoFn(p, cmd); err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("match is a clean pass", func(t *testing.T) {
		res := classifyClientBinary(codex(), writeCodex(binA), binA)
		if !res.ok || res.warn {
			t.Errorf("match: got ok=%v warn=%v, want clean pass", res.ok, res.warn)
		}
	})

	t.Run("mismatch is a warning", func(t *testing.T) {
		res := classifyClientBinary(codex(), writeCodex(binA), binB)
		if !res.ok || !res.warn {
			t.Errorf("mismatch: got ok=%v warn=%v, want ok+warn", res.ok, res.warn)
		}
		if res.fix == "" {
			t.Error("mismatch warning should carry a fix hint")
		}
	})

	t.Run("missing binary is a failure", func(t *testing.T) {
		res := classifyClientBinary(codex(), writeCodex(filepath.Join(dir, "gone")), binA)
		if res.ok {
			t.Error("missing registered binary should fail (ok=false)")
		}
		if res.fix == "" {
			t.Error("missing-binary failure should carry a fix hint")
		}
	})

	t.Run("no extractor falls back to registered pass", func(t *testing.T) {
		res := classifyClientBinary(clientsetup.Target{Use: "x"}, writeCodex(binA), binB)
		if !res.ok || res.warn {
			t.Errorf("no extractor: got ok=%v warn=%v, want clean pass", res.ok, res.warn)
		}
	})
}

// TestCheckOneClientKimiInstalledNoConfig pins the doctor side of the Kimi Code
// detection: an absent mcp.json with the data dir present is "not registered"
// with a setup fix, not "not installed".
func TestCheckOneClientKimiInstalledNoConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json") // never created
	c := targetAt(t, "kimi-code", path, true)
	res := checkOneClient(c, "")
	if res.ok {
		t.Error("expected ok=false for an installed-but-unregistered client")
	}
	if res.detail != "installed, but plumb is not registered (no config yet)" {
		t.Errorf("unexpected detail: %q", res.detail)
	}
	if res.fix != "run `plumb setup kimi-code`" {
		t.Errorf("unexpected fix: %q", res.fix)
	}

	res = checkOneClient(targetAt(t, "kimi-code", path, false), "")
	if res.ok || res.detail != "not installed or config not found" {
		t.Errorf("detector-negative client should report not installed: got %+v", res)
	}
}

// TestCheckOneClientKimiWorkFixNamesKimiWork pins that the desktop target's
// doctor fix points at `plumb setup kimi-work`, not the CLI's subcommand — the
// two registrations are independent, so sending the user to kimi-code would
// leave the app unregistered.
func TestCheckOneClientKimiWorkFixNamesKimiWork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json") // never created
	c := targetAt(t, "kimi-code", path, true)
	c.Use = "kimi-work"
	c.Name = "Kimi Work"
	res := checkOneClient(c, "")
	if res.ok {
		t.Error("expected ok=false for an installed-but-unregistered client")
	}
	if res.fix != "run `plumb setup kimi-work`" {
		t.Errorf("unexpected fix: %q", res.fix)
	}
}

func TestSameBinary(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "plumb")
	if err := os.WriteFile(target, []byte("x"), 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	link := filepath.Join(dir, "plumb-link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	if !sameBinary(target, link) {
		t.Error("a symlink and its target should resolve to the same binary")
	}
	other := filepath.Join(dir, "other")
	if err := os.WriteFile(other, []byte("y"), 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	if sameBinary(target, other) {
		t.Error("distinct binaries should not be reported equal")
	}
}

func TestExpandRegisteredPath(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("no home dir: %v", err)
	}
	t.Setenv("PLUMB_TEST_BIN", "/opt/plumb/plumb")
	cases := map[string]string{
		"/usr/local/bin/plumb": "/usr/local/bin/plumb", // absolute unchanged
		"~/bin/plumb":          filepath.Join(home, "bin", "plumb"),
		"~":                    home,
		"$PLUMB_TEST_BIN":      "/opt/plumb/plumb",
		"${PLUMB_TEST_BIN}":    "/opt/plumb/plumb",
	}
	for in, want := range cases {
		if got := expandRegisteredPath(in); got != want {
			t.Errorf("expandRegisteredPath(%q) = %q, want %q", in, got, want)
		}
	}
}

// claudeDesktopBase gives the test a home of its own and returns the directory
// Claude Desktop keeps its profiles in.
func claudeDesktopBase(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("APPDATA", home)
	return filepath.Dir(filepath.Dir(mustPath(t, clientsetup.ClaudeDesktop.PathFn)))
}

// targetAt is a client's shipped target with its config at path and a fixed
// answer to whether the client is installed.
func targetAt(t *testing.T, use, path string, installed bool) clientsetup.Target {
	t.Helper()
	target := setupTargetNamed(t, use)
	target.PathFn = func() (string, error) { return path, nil }
	target.InstalledFn = func() bool { return installed }
	return target
}

func mustPath(t *testing.T, fn func() (string, error)) string {
	t.Helper()
	p, err := fn()
	if err != nil {
		t.Fatalf("resolving config path: %v", err)
	}
	return p
}
