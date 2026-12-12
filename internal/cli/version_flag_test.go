package cli

import (
	"bytes"
	"strings"
	"testing"
)

// runRoot drives the ROOT command the way a shell does and returns what it
// wrote. The root is a process global whose flags keep their values between
// Execute calls, so the cleanup puts every flag it touched back: a leaked
// --version would make an unrelated later test print a version line instead of
// running its command.
func runRoot(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var buf bytes.Buffer
	rootCmd.SetOut(&buf)
	rootCmd.SetErr(&buf)
	rootCmd.SetArgs(args)
	t.Cleanup(func() {
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
		rootCmd.SetArgs(nil)
		if f := rootCmd.Flags().Lookup("version"); f != nil {
			_ = f.Value.Set("false")
			f.Changed = false
		}
	})
	err := rootCmd.Execute()
	return buf.String(), err
}

// TestRootVersionFlag pins `plumb --version` and `plumb -v` to the output of
// `plumb version`. The flag used to fail with "unknown flag", which is the first
// thing a script, a package manager's smoke test or a person at a prompt tries.
// Comparing against the subcommand rather than a literal keeps the two from
// drifting apart, and the non-empty check keeps an empty-equals-empty pass out.
func TestRootVersionFlag(t *testing.T) {
	want, err := runRoot(t, "version")
	if err != nil {
		t.Fatalf("plumb version: %v", err)
	}
	if !strings.HasPrefix(want, "plumb ") {
		t.Fatalf("plumb version printed %q, want a line starting %q", want, "plumb ")
	}

	for _, flag := range []string{"--version", "-v"} {
		t.Run(flag, func(t *testing.T) {
			got, err := runRoot(t, flag)
			if err != nil {
				t.Fatalf("plumb %s: %v", flag, err)
			}
			if got != want {
				t.Errorf("plumb %s printed %q, want the output of `plumb version`: %q", flag, got, want)
			}
		})
	}
}

// TestRootVersionFlag_BannerGoesToTheCommandsWriter pins where the banner lands.
// It and the version line both belong to the command's writer: written to
// os.Stdout while the line went to the command's own writer, the banner and the
// line could end up in different places (a captured buffer, a redirected
// command), which is also why the test above could not see it. A buffer is not a
// pipe, so the banner is expected there; the line arriving last is the control
// that the writer under test is the one that was read.
func TestRootVersionFlag_BannerGoesToTheCommandsWriter(t *testing.T) {
	line, err := runRoot(t, "version")
	if err != nil {
		t.Fatalf("plumb version: %v", err)
	}

	saved := logoPrinted
	t.Cleanup(func() { logoPrinted = saved })
	for _, flag := range []string{"--version", "-v"} {
		t.Run(flag, func(t *testing.T) {
			logoPrinted = false // the banner prints once per process
			got, err := runRoot(t, flag)
			if err != nil {
				t.Fatalf("plumb %s: %v", flag, err)
			}
			if !strings.HasSuffix(got, line) {
				t.Fatalf("plumb %s printed %q, want it to end with the version line %q", flag, got, line)
			}
			if banner := strings.TrimSuffix(got, line); strings.TrimSpace(banner) == "" {
				t.Errorf("plumb %s wrote no banner to the command's writer: it went to os.Stdout", flag)
			}
		})
	}
}
