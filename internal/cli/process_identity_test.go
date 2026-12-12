package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/pflag"
)

// TestProcessIsPlumbDaemon pins the identity rule itself, on every platform, over
// argv SHAPES rather than over processes. That is deliberate: a real
// `plumb daemon` cannot be started outside a container (exactly one
// runs on the owner's host and it is not a test's to start), and the cases that
// matter are the false positives, because a false positive is the one that ends
// in a signal.
func TestProcessIsPlumbDaemon(t *testing.T) {
	cases := []struct {
		name string
		argv []string
		want bool
	}{
		{"the installed daemon", []string{"/opt/homebrew/bin/plumb", "daemon"}, true},
		{"a relative invocation", []string{"plumb", "daemon"}, true},
		{"flags after daemon", []string{"/usr/local/bin/plumb", "daemon", "--log-level", "debug"}, true},
		{"an editor on the source", []string{"/usr/bin/vim", "plumb", "daemon.go"}, false},
		{"a shell running the command", []string{"/bin/sh", "-c", "plumb daemon"}, false},
		{"plumb serving, not daemoning", []string{"/opt/homebrew/bin/plumb", "serve"}, false},
		{"a different binary named like ours", []string{"/usr/bin/daemon", "plumb"}, false},
		{"no arguments at all", []string{"/opt/homebrew/bin/plumb"}, false},
		{"empty argv", nil, false},
		{"an empty argv element", []string{"", "daemon"}, false},
		// plumb's root has no flags, so nothing can precede a daemon's
		// subcommand; a word before `daemon` means it is not one.
		{"a flag before daemon (root has none; it cannot run)", []string{"/opt/homebrew/bin/plumb", "--log-level", "debug", "daemon"}, false},
		{"darwin's flattened argv of a quoted value", []string{"./plumb", "--msg", "\"hello", "daemon", "y\""}, false},
		{"daemon as another subcommand's argument", []string{"plumb", "mail", "send", "daemon"}, false},
		{"daemon as a flag value of serve", []string{"plumb", "serve", "--name", "daemon"}, false},
		{"daemon after the flag terminator", []string{"plumb", "--", "daemon"}, false},
		{"a subcommand merely prefixed daemon", []string{"plumb", "daemonize"}, false},
		{"an editor on the source, flags first", []string{"/usr/bin/vim", "-R", "plumb", "daemon.go"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := processIsPlumbDaemon(tc.argv); got != tc.want {
				t.Fatalf("processIsPlumbDaemon(%q) = %v, want %v", tc.argv, got, tc.want)
			}
		})
	}
}

// TestProcessArgv_RefusesAPidThatCannotBeRead pins the READER's fail-closed
// branch, which is the direction that would be fail-OPEN if it regressed: a
// reader that fabricates an argv, or reports ok for a pid whose argv nobody could
// see, makes the identity check say yes for a process it never looked at. Nothing
// else asks processArgv about a pid that cannot be read, and on Linux this is the
// branch a vanished process, a zombie with an empty cmdline, or a
// hidepid-restricted pid takes.
//
// The pids are chosen to be unreadable everywhere: 1<<30 is past any Linux
// pid_max, and 0 and -1 are not process ids at all (on darwin `ps` rejects them
// too, so the answer is false on both readers).
func TestProcessArgv_RefusesAPidThatCannotBeRead(t *testing.T) {
	for _, pid := range []int{1 << 30, 0, -1} {
		argv, ok := processArgv(pid)
		if ok {
			t.Errorf("processArgv(%d) = %q, true; an unreadable pid must answer false", pid, argv)
		}
	}
}

// TestProcessArgv_ReadsThisProcess is the regression, in the shape a
// host can carry: the argv reader must work with no external command at all.
//
// The defect it pins was not that the identity rule was wrong but that the rule
// could not RUN where `ps` is absent (debian:bookworm-slim and minimal images):
// every pid then answered "not a plumb daemon", so `plumb restart` stopped
// nothing, and the legacy migration silently became a no-op — fail-closed, never
// two daemons, and the old daemon still serving. On Linux this reader is
// /proc-based; on darwin it is `ps`, which every such host has. Either way it must
// answer for a process that certainly exists: this one.
func TestProcessArgv_ReadsThisProcess(t *testing.T) {
	argv, ok := processArgv(os.Getpid())
	if !ok {
		t.Fatal("processArgv could not read this process: every identity check here would answer false, which is the defect this guards")
	}
	if len(argv) == 0 || argv[0] == "" {
		t.Fatalf("processArgv returned %q", argv)
	}
	if filepath.Base(argv[0]) == "" {
		t.Fatalf("argv[0] = %q has no basename", argv[0])
	}
	// The negative control in the same shape: this test binary is alive, is this
	// user's, and is not a daemon — so the reader answering is not the same as the
	// reader saying yes.
	if processIsPlumbDaemon(argv) {
		t.Fatalf("this test binary reads as a plumb daemon: %q", argv)
	}
	if isPlumbDaemonProcess(os.Getpid()) {
		t.Fatalf("isPlumbDaemonProcess(this process) = true for %q", argv)
	}
}

// TestRootCommand_OnlyFlagIsLocalVersion is the premise processIsPlumbDaemon's
// argv[1] rule rests on: no flag can precede a daemon's subcommand and still
// start one. The root's own --version/-v is the one allowed exception, because it
// is local to the root: cobra hands `plumb -v daemon` to the daemon command, which
// rejects the unknown flag, so no daemon runs with anything before its
// subcommand. A persistent root flag, or any other local one, would be inherited
// by (or accepted ahead of) the subcommand, so it must revisit that rule and the
// census's isPlumbDaemonArgv rather than leave `plumb --flag daemon`
// unrecognised.
func TestRootCommand_OnlyFlagIsLocalVersion(t *testing.T) {
	t.Run("no persistent flags", func(t *testing.T) {
		rootCmd.PersistentFlags().VisitAll(func(f *pflag.Flag) {
			t.Errorf("the root command has a persistent --%s flag, which every subcommand inherits: processIsPlumbDaemon requires argv[1] == \"daemon\" because it had none", f.Name)
		})
	})
	t.Run("local flags are only help and version", func(t *testing.T) {
		rootCmd.Flags().VisitAll(func(f *pflag.Flag) {
			if f.Name != "help" && f.Name != "version" {
				t.Errorf("the root command has a --%s flag: processIsPlumbDaemon requires argv[1] == \"daemon\" because it had none", f.Name)
			}
		})
	})
	// The behavioural half of the exemption. ParseFlags is exactly where cobra
	// refuses an unknown flag before any RunE, so this cannot start a daemon.
	for _, flag := range []string{"--version", "-v"} {
		if err := daemonCmd.ParseFlags([]string{flag}); err == nil {
			t.Errorf("`plumb %s daemon` would parse: the daemon must reject the root's local %s flag, or a daemon could run with argv[1] != \"daemon\"", flag, flag)
		}
	}
}
