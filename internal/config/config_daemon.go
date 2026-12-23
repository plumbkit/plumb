package config

import (
	"errors"
	"os"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/account"
)

// config_daemon.go holds the [daemon] section: the account-wide service itself,
// the switch that decides where it lives, and the time limits every connection
// to it gets. Split out of config.go, which is at the 600-line cap, the same way
// [collab] and [git] are.

// DaemonConfig is the [daemon] section: the account-wide service itself.
//
// Concurrency: read-only after Load returns.
type DaemonConfig struct {
	// AccountAuthority resolves plumb's global directories — runtime, data,
	// state, logs, caches — and what a managed launch starts, from the OS
	// ACCOUNT (and, once `plumb service install` has run, from the service
	// profile) instead of from this process's environment. With it on, an
	// upgraded `plumb serve` starts the profile's executable with a clean
	// environment, so no client's HOME, XDG or PATH can retarget the account's
	// one daemon.
	//
	// Default TRUE: from this release every shipped build resolves the account's
	// one daemon, its sockets and its state, and launches the installed binary.
	//
	// FALSE IS AN OPT-OUT, NOT A DISARMING. It returns the runtime, data, state,
	// log and cache directories — and the launch — to the environment-derived
	// resolution they had before this setting existed. It does NOT stop plumb
	// taking the account authority lock, and it does NOT stop a launch refusing
	// to start a daemon beside one that holds it, so an opted-out plumb can never
	// run two daemons: the single-daemon property is not configurable. It
	// does not move the CONFIG file either — the directory that declares this
	// setting must not depend on it, or a config write would land in a file the
	// next start never reads (internal/paths/authority.go's configDir, and
	// docs/configuration.md for the user-facing statement).
	//
	// Env: PLUMB_ACCOUNT_AUTHORITY — any value other than 0/false/no turns it on,
	// and every managed launch passes the value it resolved down to the daemon it
	// starts, so the two cannot disagree about where the daemon lives.
	// Restart-needed: the gate decides where a running daemon's sockets and
	// state live, so it is read once, at config load, and a later change is
	// reported by `plumb config show` and the daemon as needing a restart.
	AccountAuthority bool `toml:"account_authority"`

	// ToolExecTimeout bounds one call of a tool that touches the filesystem with
	// no deadline of its own (read_file), so a stalled mount returns an error
	// instead of hanging until the client gives up. 0 disables the bound.
	//
	// It and WriteTimeout are keys, not only variables, because a daemon that
	// `plumb serve` launched under the account authority receives neither variable.
	// Both are read when a connection opens, so a running daemon applies a change
	// to the next one.
	//
	// Env: PLUMB_TOOL_EXEC_TIMEOUT.
	ToolExecTimeout Duration `toml:"tool_exec_timeout"`

	// WriteTimeout bounds one response write to a client. A blocked socket write
	// would otherwise hold the connection's write mutex for ever and wedge every
	// later reply. 0 disables the bound.
	//
	// Env: PLUMB_WRITE_TIMEOUT.
	WriteTimeout Duration `toml:"write_timeout"`
}

// applyDaemonEnv overlays the [daemon] environment variables onto cfg.
func applyDaemonEnv(cfg *Config) {
	// Parsed by internal/account rather than by envBoolNeg here, because the
	// account package reads the SAME variable for the decisions that run before
	// any config file is opened (which config file to open, and the daemon's
	// runtime lock). One variable, one parser: two readings of one string is how
	// a gate and its configuration come to disagree about whether a value means
	// on.
	if v, ok := account.ParseAuthorityEnv(); ok {
		cfg.Daemon.AccountAuthority = v
	}
	if d, ok := envLimit("PLUMB_TOOL_EXEC_TIMEOUT"); ok {
		cfg.Daemon.ToolExecTimeout = Duration{d}
	}
	if d, ok := envLimit("PLUMB_WRITE_TIMEOUT"); ok {
		cfg.Daemon.WriteTimeout = Duration{d}
	}
}

// envLimit is envDuration for the two limits that also accept a word for "no
// limit". ok is false when key is unset, unparseable or negative.
func envLimit(key string) (d time.Duration, ok bool) {
	s := strings.TrimSpace(os.Getenv(key))
	switch strings.ToLower(s) {
	case "off", "disable", "disabled", "none":
		return 0, true
	}
	d, err := time.ParseDuration(s)
	return d, err == nil && d >= 0
}

func validateDaemon(d DaemonConfig) error {
	if d.ToolExecTimeout.Duration < 0 {
		return errors.New("daemon.tool_exec_timeout must be non-negative (0 disables)")
	}
	if d.WriteTimeout.Duration < 0 {
		return errors.New("daemon.write_timeout must be non-negative (0 disables)")
	}
	return nil
}
