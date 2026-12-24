package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/testkit"
)

// The [daemon] section of `plumb config show`: the row exists for the same
// reason it exists in the TUI — "which mode is my daemon in?" is the first
// question an operator asks when the socket is somewhere unexpected — and the
// row is only useful if it can name the layer that decided.

// Every [daemon] field must have a row, and the row must name the variable that
// overrides it. Setting git's write timeout as well is the control for the one
// short name two sections share.
func TestDaemonConfigRows_CoverTheRegistryAndNameTheirEnvVars(t *testing.T) {
	want := map[string]string{
		"account_authority": "PLUMB_ACCOUNT_AUTHORITY",
		"tool_exec_timeout": "PLUMB_TOOL_EXEC_TIMEOUT",
		"write_timeout":     "PLUMB_WRITE_TIMEOUT",
	}
	for _, env := range want {
		t.Setenv(env, "1s")
	}
	t.Setenv("PLUMB_GIT_WRITE_TIMEOUT", "2s")

	sources := map[string]string{}
	for _, row := range daemonConfigRows(config.Defaults(), config.Defaults(), config.Defaults()) {
		sources[row[0]] = row[2]
	}
	for _, f := range config.Registry() {
		name, ok := strings.CutPrefix(f.Key, "daemon.")
		if !ok {
			continue
		}
		if src, shown := sources[name]; !shown || !strings.HasPrefix(src, "env ("+want[name]+"=") {
			t.Errorf("%s: shown=%v source=%q, want a row whose source names %q", f.Key, shown, src, want[name])
		}
	}
}

// showConfig runs `plumb config show` for an empty workspace.
func showConfig(t *testing.T) string {
	t.Helper()
	workspace := t.TempDir()
	if err := os.Mkdir(filepath.Join(workspace, ".plumb"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	oldWorkspace, oldAdapters := configShowWorkspace, configShowAdapters
	configShowWorkspace, configShowAdapters = workspace, false
	defer func() { configShowWorkspace, configShowAdapters = oldWorkspace, oldAdapters }()
	return stripANSI(testkit.CaptureStdout(t, func() {
		if err := runConfigShow(nil, nil); err != nil {
			t.Fatalf("runConfigShow: %v", err)
		}
	}))
}

// `config show` merges this shell's environment, which a launched daemon does not
// have. An env-sourced value must therefore say whose environment it came from.
func TestConfigShow_SaysEnvValuesAreThisCommands(t *testing.T) {
	const notice = "set in this command's environment"
	for _, env := range fieldEnvVars {
		t.Setenv(env, "")
	}
	if out := showConfig(t); strings.Contains(out, notice) {
		t.Errorf("no variable is set, but the notice is printed:\n%s", out)
	}

	// The account authority is the one variable a launch hands down.
	t.Setenv("PLUMB_ACCOUNT_AUTHORITY", "1")
	if out := showConfig(t); strings.Contains(out, notice) {
		t.Errorf("PLUMB_ACCOUNT_AUTHORITY reaches a launched daemon, but the notice is printed:\n%s", out)
	}

	t.Setenv("PLUMB_WRITE_TIMEOUT", "45s")
	t.Setenv("PLUMB_STRICT_EDITS", "1")
	out := showConfig(t)
	if want := "PLUMB_STRICT_EDITS, PLUMB_WRITE_TIMEOUT: " + notice; !strings.Contains(out, want) {
		t.Errorf("config show does not say %q:\n%s", want, out)
	}
}

// Fields whose variable was missing from the lookup, or borrowed another
// section's, attributed the value to the wrong layer.
func TestSourceFor_NamesTheRightVariable(t *testing.T) {
	t.Setenv("PLUMB_COMPILE_GATE", "0")
	t.Setenv("PLUMB_POST_WRITE_CROSS_FILE", "0")
	t.Setenv("PLUMB_POST_WRITE_CROSS_FILE_SETTLE_MS", "5")
	t.Setenv("PLUMB_LSP_QUERY_TIMEOUT", "77s")
	for field, want := range map[string]string{
		"compile_gate":                    "env (PLUMB_COMPILE_GATE=0)",
		"post_write_cross_file":           "env (PLUMB_POST_WRITE_CROSS_FILE=0)",
		"post_write_cross_file_settle_ms": "env (PLUMB_POST_WRITE_CROSS_FILE_SETTLE_MS=5)",
	} {
		if got := sourceFor(field, 1, 1, 1); got != want {
			t.Errorf("sourceFor(%q) = %q, want %q", field, got, want)
		}
	}
	// Only lsp_query reads the variable; [semantics] has a timeout of its own.
	if n := strings.Count(showConfig(t), "env (PLUMB_LSP_QUERY_TIMEOUT=77s)"); n != 1 {
		t.Errorf("PLUMB_LSP_QUERY_TIMEOUT is named as the source of %d rows, want lsp_query.timeout alone", n)
	}
}

func TestDaemonConfigRow_EnvVarWins(t *testing.T) {
	t.Setenv("PLUMB_ACCOUNT_AUTHORITY", "false")

	// The row is built from the merged view; a project cannot move this value, so
	// base and merged agree and the ENV layer is the one that has to show.
	global := config.Defaults()
	merged := config.Defaults()
	merged.Daemon.AccountAuthority = false

	got := sourceFor("account_authority",
		config.Defaults().Daemon.AccountAuthority, global.Daemon.AccountAuthority, merged.Daemon.AccountAuthority)
	if !strings.Contains(got, "PLUMB_ACCOUNT_AUTHORITY") {
		t.Fatalf("account_authority's source column is %q; it must name PLUMB_ACCOUNT_AUTHORITY when that "+
			"variable is what won", got)
	}
}

// The reload table is the user-facing half of RestartSensitiveEqual: a setting
// the daemon cannot apply live must be listed as needing a restart, or the user
// changes it, sees no effect, and concludes the setting is broken.
func TestReloadBehaviourListsTheAccountAuthority(t *testing.T) {
	// The table is printed rather than returned, so this pins the property it is
	// built from: the tier the registry declares, which is what the table's
	// restart row is supposed to mirror.
	f, ok := config.Lookup("daemon.account_authority")
	if !ok {
		t.Fatal("daemon.account_authority is not in the field registry, so the reload table cannot classify it")
	}
	if f.ReloadTier != config.ReloadRestart {
		t.Errorf("daemon.account_authority is tier %v, want restart: it decides where the daemon's sockets and state live", f.ReloadTier)
	}
}
