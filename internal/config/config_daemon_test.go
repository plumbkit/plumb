package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// daemonTimeouts names the two [daemon] limits once, so every case below runs
// against both.
var daemonTimeouts = []struct {
	key, env string
	def      time.Duration
	get      func(Config) time.Duration
}{
	{"tool_exec_timeout", "PLUMB_TOOL_EXEC_TIMEOUT", 10 * time.Second, func(c Config) time.Duration { return c.Daemon.ToolExecTimeout.Duration }},
	{"write_timeout", "PLUMB_WRITE_TIMEOUT", 30 * time.Second, func(c Config) time.Duration { return c.Daemon.WriteTimeout.Duration }},
}

// writeDaemonConfig gives the test its own global config file holding body.
func writeDaemonConfig(t *testing.T, body string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path := configPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The file is the only route to a daemon plumb launched, whose environment never
// carries these variables, so the file's value must apply with no variable set.
// The variable stays an override for a daemon started by hand, and a value that
// does not parse must fall back to the file's, not to the compiled default.
func TestDaemonTimeouts_FileThenEnvironment(t *testing.T) {
	const fileValue = 45 * time.Second
	for _, limit := range daemonTimeouts {
		inFile := "[daemon]\n" + limit.key + " = \"45s\"\n"
		for _, tt := range []struct {
			name, file, env string
			want            time.Duration
		}{
			{"neither uses the default", "", "", limit.def},
			{"the file applies", inFile, "", fileValue},
			{"zero in the file disables", "[daemon]\n" + limit.key + " = \"0\"\n", "", 0},
			{"the environment wins", inFile, "2s", 2 * time.Second},
			{"the environment is trimmed", inFile, " 1500ms ", 1500 * time.Millisecond},
			{"0 disables", inFile, "0", 0},
			{"off disables", inFile, "off", 0},
			{"OFF disables", inFile, "OFF", 0},
			{"disable disables", inFile, "disable", 0},
			{"disabled disables", inFile, "disabled", 0},
			{"none disables", inFile, "none", 0},
			{"a bad variable keeps the file", inFile, "not-a-duration", fileValue},
			{"a negative variable keeps the file", inFile, "-1s", fileValue},
		} {
			t.Run(limit.key+"/"+tt.name, func(t *testing.T) {
				writeDaemonConfig(t, tt.file)
				t.Setenv(limit.env, tt.env)
				cfg, err := Load()
				if err != nil {
					t.Fatal(err)
				}
				if got := limit.get(cfg); got != tt.want {
					t.Errorf("%s = %v, want %v", limit.key, got, tt.want)
				}
			})
		}
	}
}

func TestDaemonTimeouts_NegativeInTheFileIsRefused(t *testing.T) {
	for _, limit := range daemonTimeouts {
		t.Run(limit.key, func(t *testing.T) {
			writeDaemonConfig(t, "[daemon]\n"+limit.key+" = \"-1s\"\n")
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), "daemon."+limit.key) {
				t.Fatalf("Load() error = %v, want one naming daemon.%s", err, limit.key)
			}
		})
	}
}

// Both limits are read when a connection opens, so a running daemon applies a
// change without a restart. Comparing the whole [daemon] section would report
// one as needed.
func TestDaemonTimeouts_DoNotNeedARestart(t *testing.T) {
	changed := cloneConfig(Defaults())
	changed.Daemon.ToolExecTimeout = Duration{time.Minute}
	changed.Daemon.WriteTimeout = Duration{time.Minute}
	if !RestartSensitiveEqual(Defaults(), changed) {
		t.Error("a [daemon] timeout change is reported as needing a daemon restart")
	}
	for _, limit := range daemonTimeouts {
		f, ok := Lookup("daemon." + limit.key)
		if !ok || f.ReloadTier != ReloadNextSession {
			t.Errorf("daemon.%s: registered %v (tier %v), want next-session", limit.key, ok, f.ReloadTier)
		}
	}
}
