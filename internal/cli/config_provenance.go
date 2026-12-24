package cli

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/termout"
)

// config_provenance.go names the layer behind each value `plumb config show`
// prints. Split out of config.go, which is at the 600-line cap.

// daemonConfigRows builds the [daemon] provenance rows. A project cannot set the
// section, so sourceFor only ever reports the environment, the global file or the
// default.
func daemonConfigRows(defaultsCfg, globalCfg, projectCfg config.Config) [][]string {
	def, global, final := defaultsCfg.Daemon, globalCfg.Daemon, projectCfg.Daemon
	return [][]string{
		{"account_authority", strconv.FormatBool(final.AccountAuthority), sourceFor("account_authority", def.AccountAuthority, global.AccountAuthority, final.AccountAuthority)},
		{"tool_exec_timeout", final.ToolExecTimeout.String(), sourceFor("tool_exec_timeout", def.ToolExecTimeout, global.ToolExecTimeout, final.ToolExecTimeout)},
		{"write_timeout", final.WriteTimeout.String(), sourceFor("daemon.write_timeout", def.WriteTimeout, global.WriteTimeout, final.WriteTimeout)},
	}
}

// printEnvNotice says whose environment the env-sourced values came from. This
// command merges its own, and a daemon plumb launched is given an environment
// built from the service profile, which cannot record a PLUMB_* setting — so the
// table can show a value the daemon does not have. PLUMB_ACCOUNT_AUTHORITY is
// left out: a launch hands that one down.
func printEnvNotice() {
	var set []string
	for field, env := range fieldEnvVars {
		if field != "account_authority" && os.Getenv(env) != "" {
			set = append(set, env)
		}
	}
	if len(set) == 0 {
		return
	}
	slices.Sort(set)
	termout.Println(configShowWarnStyle().Render("! " + strings.Join(set, ", ") + ": set in this command's environment. " +
		"A daemon launched by plumb serve or plumb restart does not receive PLUMB_* settings " +
		"(unless [daemon] account_authority is off); set the key in the global config.toml to change it there."))
}

// sourceFor returns a short label naming the layer that supplied the
// current value. Comparison is order-sensitive: env > project > global > default.
func sourceFor(field string, def, global, final any) string {
	if v := envForField(field); v != "" {
		return fmt.Sprintf("env (%s=%s)", envVarForField(field), v)
	}
	switch {
	case fmt.Sprintf("%v", final) != fmt.Sprintf("%v", global):
		return "project config"
	case fmt.Sprintf("%v", global) != fmt.Sprintf("%v", def):
		return "global config"
	default:
		return "default"
	}
}

func envForField(field string) string {
	return os.Getenv(envVarForField(field))
}

// fieldEnvVars maps a config field's short name to the environment variable that
// overrides it. A table rather than a switch: the switch crossed gocyclo's limit
// as [git] fields were added, and a lookup is the shape this always was — the
// "logic" was one return per case.
//
// Short names, because that is what sourceFor is handed. Two sections can share
// one, so a field whose short name another section also uses is looked up by its
// dotted key: [semantics] has a timeout that no variable overrides, and
// write_timeout alone is git's.
var fieldEnvVars = map[string]string{
	"strict":                          "PLUMB_STRICT_EDITS",
	"rate_limit_per_minute":           "PLUMB_WRITE_RATE_LIMIT",
	"log_level":                       "PLUMB_LOG_LEVEL",
	"log_file":                        "PLUMB_LOG_FILE",
	"refuse_home_roots":               "PLUMB_REFUSE_HOME_ROOTS",
	"log_format":                      "PLUMB_LOG_FORMAT",
	"account_authority":               "PLUMB_ACCOUNT_AUTHORITY",
	"post_write_diagnostics_ms":       "PLUMB_POST_WRITE_DIAG_MS",
	"block_dirty_writes":              "PLUMB_BLOCK_DIRTY_WRITES",
	"compile_gate":                    "PLUMB_COMPILE_GATE",
	"auto_attach":                     "PLUMB_AUTO_ATTACH",
	"auto_attach_persist":             "PLUMB_AUTO_ATTACH_PERSIST",
	"allow_writes":                    "PLUMB_GIT_ALLOW_WRITES",
	"allow_destructive":               "PLUMB_GIT_ALLOW_DESTRUCTIVE",
	"allow_push":                      "PLUMB_GIT_ALLOW_PUSH",
	"commit_trailer":                  "PLUMB_GIT_COMMIT_TRAILER",
	"write_timeout":                   "PLUMB_GIT_WRITE_TIMEOUT",
	"detach_after":                    "PLUMB_GIT_DETACH_AFTER",
	"lsp_query.timeout":               "PLUMB_LSP_QUERY_TIMEOUT",
	"tool_exec_timeout":               "PLUMB_TOOL_EXEC_TIMEOUT",
	"daemon.write_timeout":            "PLUMB_WRITE_TIMEOUT",
	"post_write_cross_file":           "PLUMB_POST_WRITE_CROSS_FILE",
	"post_write_cross_file_settle_ms": "PLUMB_POST_WRITE_CROSS_FILE_SETTLE_MS",
}

func envVarForField(field string) string {
	return fieldEnvVars[field]
}
