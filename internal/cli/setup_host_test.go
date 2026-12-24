package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/testkit"
)

// TestSetupHost_UninstallTakesTheHooksOut: `plumb setup <client> --uninstall`
// removes the lifecycle hooks too, which live on this side of the Host.
func TestSetupHost_UninstallTakesTheHooksOut(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	settings := filepath.Join(home, ".qwen", "settings.json")
	run := func(args ...string) string {
		t.Helper()
		return testkit.CaptureStdout(t, func() {
			if _, err := runRoot(t, args...); err != nil {
				t.Fatalf("plumb %s: %v", strings.Join(args, " "), err)
			}
		})
	}
	hooked := func() bool {
		data, err := os.ReadFile(settings)
		return err == nil && strings.Contains(string(data), "hooks run-qwen")
	}

	run("setup", "qwen")
	run("hooks", "install", "qwen")
	if !hooked() {
		data, _ := os.ReadFile(settings)
		t.Fatalf("control: no plumb hook in %s:\n%s", settings, data)
	}

	setup, _, err := rootCmd.Find([]string{"setup", "qwen"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = setup.Flags().Set("uninstall", "false") })
	if out := run("setup", "qwen", "--uninstall"); !strings.Contains(out, "hooks removed") {
		t.Errorf("the uninstall does not report the hooks it removed:\n%s", out)
	}
	if hooked() {
		t.Error("plumb's hooks survive an uninstall of the client")
	}
}
