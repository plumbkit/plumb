package cli

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/clientsetup"
	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/history"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/render"
	"github.com/plumbkit/plumb/internal/sqlitex"
	"github.com/plumbkit/plumb/internal/stats"
	"github.com/plumbkit/plumb/internal/textfmt"
)

// checkDaemon verifies the daemon is reachable and its version matches.
//
// It resolves the runtime paths READ-ONLY: doctor is a diagnosis, and a diagnosis
// that creates the directory it is reporting on — daemonSocketPath goes through
// plumbRuntimeDir, whose job is MkdirAll — answers "there is one" with the one it
// just made. It is the same defect the census had, one command over.
func checkDaemon() []checkResult {
	loc := currentLocationReadOnly()
	socketPath := loc.Socket
	conn, err := net.DialTimeout("unix", socketPath, time.Second)
	if err != nil {
		result := checkResult{
			name:   "socket",
			ok:     false,
			detail: "cannot dial " + render.ContractPath(socketPath),
			fix:    "run `plumb serve` or let an MCP client start it automatically",
		}
		// Naming the other directory is the difference between "plumb is
		// broken" and "plumb is looking somewhere else": after an upgrade, or
		// under cron/docker/ssh where $XDG_RUNTIME_DIR is unset, the daemon
		// serving the user is alive one directory over. Every other path this
		// command reads — version file, control socket, pid — comes from the
		// same directory as the socket, so doctor deliberately does NOT dial
		// the other one and report a mix of the two.
		if legacy := legacyDaemonSocketPath(); legacy != "" && socketAlive(legacy) && !ourBridgeAt(legacy) {
			result.detail += " — but a daemon is running at " + render.ContractPath(legacy)
			result.fix = "run `plumb stop`, then reconnect; the daemon restarts under " + render.ContractPath(paths.RuntimeDir())
		}
		return []checkResult{result}
	}
	conn.Close()

	results := []checkResult{{
		name:   "socket",
		ok:     true,
		detail: render.ContractPath(socketPath),
	}}

	data, err := os.ReadFile(loc.Version)
	if err != nil {
		results = append(results, checkResult{
			name:   "version",
			ok:     false,
			detail: "version file missing — daemon may be stale",
			fix:    "run `plumb stop` then reconnect to restart with the current binary",
		})
		return results
	}
	running := string(bytes.TrimSpace(data))
	if running == Version || running == "" {
		results = append(results, checkResult{
			name:   "version",
			ok:     true,
			detail: running,
		})
	} else {
		results = append(results, checkResult{
			name:   "version",
			ok:     false,
			detail: fmt.Sprintf("running %s, binary is %s", running, Version),
			fix:    "run `plumb stop` then reconnect to reload the current binary",
		})
	}
	return results
}

// checkMCPClients checks whether plumb is registered with each known MCP client
// and that the binary each one launches still exists and matches the running
// executable.
func checkMCPClients() []checkResult {
	selfPath, _ := installedPlumbBinary()
	// clientsetup.Targets' order is deliberate for the setup tables (the four
	// originals first); doctor reads better alphabetically, so sort a copy and
	// leave the shared order alone.
	clients := append([]clientsetup.Target(nil), clientsetup.Targets()...)
	sort.Slice(clients, func(i, j int) bool { return clients[i].Name < clients[j].Name })
	results := make([]checkResult, 0, len(clients)+2)
	for _, c := range clients {
		results = append(results, checkOneClient(c, selfPath))
	}
	if r, ok := checkClaudeDesktopExtraProfiles(selfPath); ok {
		results = append(results, r)
	}
	results = append(results, checkLeanAllowlists()...)
	results = append(results, checkKimiToolSelect()...)
	results = append(results, checkSkillFreshness()...)
	return results
}

// checkClaudeDesktopExtraProfiles validates the plumb binary registered in any
// heuristically-discovered sibling Claude Desktop profile (see
// clientsetup.ClaudeDesktopExtraConfigPaths) — the unofficial multi-account convention of
// running Claude Desktop under a second Application Support directory.
// checkOneClient only ever sees the one canonical path Anthropic documents, so a
// stale entry in a sibling profile would otherwise pass unflagged. ok is false
// when no extra profile is found — the result is then omitted rather than shown
// as a spurious pass.
func checkClaudeDesktopExtraProfiles(selfPath string) (checkResult, bool) {
	extras, err := clientsetup.ClaudeDesktopExtraConfigPaths()
	if err != nil || len(extras) == 0 {
		return checkResult{}, false
	}

	var missing, mismatch []string
	present := 0
	for _, p := range extras {
		bin, ok, err := clientsetup.ClaudeDesktopCommandExtractor(p)
		if err != nil || !ok {
			continue
		}
		bin = expandRegisteredPath(bin)
		present++
		switch {
		case !binaryExists(bin):
			missing = append(missing, contractConfigPath(p))
		case selfPath != "" && !sameBinary(bin, selfPath):
			mismatch = append(mismatch, contractConfigPath(p))
		}
	}
	if present == 0 {
		return checkResult{}, false
	}
	return claudeDesktopExtraProfilesResult(present, missing, mismatch), true
}

// claudeDesktopExtraProfilesResult shapes the check from the scan tallies: a
// missing binary is a failure, a mismatch-but-present binary a non-fatal
// warning, all-current a clean pass.
func claudeDesktopExtraProfilesResult(present int, missing, mismatch []string) checkResult {
	const name = "Claude Desktop (extra profiles)"
	const fix = "run `plumb setup claude-desktop` to repoint every detected profile"
	switch {
	case len(missing) > 0:
		return checkResult{name: name, subOf: clientsetup.ClaudeDesktop.Name, ok: false, detail: "registered binary missing in: " + strings.Join(missing, ", "), fix: fix}
	case len(mismatch) > 0:
		return checkResult{name: name, subOf: clientsetup.ClaudeDesktop.Name, ok: true, warn: true, detail: "stale plumb binary in: " + strings.Join(mismatch, ", "), fix: fix}
	default:
		// The heuristic caveat gets its own detail line so the rendered branch
		// reads "N extra profile(s) current" with the caveat tucked beneath it.
		return checkResult{
			name: name, subOf: clientsetup.ClaudeDesktop.Name, ok: true,
			detail: fmt.Sprintf("%d extra profile(s) current\n(heuristic — not an Anthropic-documented path)", present),
		}
	}
}

// binaryExists reports whether a registered launch binary is present on disk.
func binaryExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// checkOneClient resolves one client's config and validates that the plumb server
// it registers points at an existing binary matching the running executable.
func checkOneClient(c clientsetup.Target, selfPath string) checkResult {
	path, err := c.PathFn()
	if err != nil {
		if errors.Is(err, clientsetup.ErrPlatformUnverified) {
			// plumb has no verified layout for this client on this OS. That is
			// indistinguishable from "not installed" here, and grading it as a
			// broken config would leave every Linux run permanently un-green
			// over a client the user may not even want.
			return checkResult{
				name:   c.Name,
				ok:     false,
				detail: "not installed or config not found",
				fix:    fmt.Sprintf("install %s, then set its home in the environment and run `plumb setup %s`", c.Name, c.Use),
			}
		}
		return checkResult{name: c.Name, ok: false, detail: "cannot locate config: " + err.Error()}
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		if c.InstalledFn != nil && c.InstalledFn() {
			// The client is installed but has never materialised its MCP config
			// (Kimi Code's mcp.json, or DeepSeek Harness's home patch — both only
			// appear once an entry is configured), so an absent file is
			// "not registered", not "not installed".
			return checkResult{
				name:   c.Name,
				ok:     false,
				detail: "installed, but plumb is not registered (no config yet)",
				fix:    fmt.Sprintf("run `plumb setup %s`", c.Use),
			}
		}
		return checkResult{
			name:   c.Name,
			ok:     false,
			detail: "not installed or config not found",
			fix:    fmt.Sprintf("install %s, then run `plumb setup %s`", c.Name, c.Use),
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return checkResult{name: c.Name, ok: false, detail: "cannot read config: " + err.Error()}
	}
	if !strings.Contains(string(data), "plumb") {
		return checkResult{
			name:   c.Name,
			ok:     false,
			detail: "config exists but plumb is not registered",
			fix:    fmt.Sprintf("run `plumb setup %s`", c.Use),
		}
	}
	res := classifyClientBinary(c, path, selfPath)
	res.name = c.Name
	return res
}

// classifyClientBinary compares the binary a client launches for plumb against the
// running executable: a missing registered binary is a failure, a mismatch with an
// existing binary a non-fatal warning, an exact match a clean pass. A config the
// extractor cannot parse is a FAILURE — the client cannot load it either, so plumb
// is not running there whatever the file says. When the config parses but holds no
// recognisable plumb entry, it falls back to a plain "registered" pass (the
// caller already found the word "plumb" in the file).
func classifyClientBinary(c clientsetup.Target, cfgPath, selfPath string) checkResult {
	detail := contractConfigPath(cfgPath)
	if c.ExtractFn == nil {
		return checkResult{ok: true, detail: detail}
	}
	regPath, registered, err := c.ExtractFn(cfgPath)
	if err != nil {
		return checkResult{
			ok:     false,
			detail: detail + "\nconfig cannot be parsed: " + err.Error(),
			fix: fmt.Sprintf("fix the syntax in %s — %s cannot load it either, so plumb is not registered there",
				detail, c.Name),
		}
	}
	if !registered {
		return checkResult{ok: true, detail: detail}
	}
	regPath = expandRegisteredPath(regPath)
	if _, err := os.Stat(regPath); err != nil {
		return checkResult{
			ok:     false,
			detail: detail + "\nregistered binary missing: " + render.ContractPath(regPath),
			fix:    repointFix(c, cfgPath),
		}
	}
	if selfPath != "" && !sameBinary(regPath, selfPath) {
		return checkResult{
			ok:     true,
			warn:   true,
			detail: detail + "\nregistered: " + render.ContractPath(regPath) + "\ncurrent:    " + render.ContractPath(selfPath),
			fix:    repointFix(c, cfgPath),
		}
	}
	return checkResult{ok: true, detail: detail}
}

// expandRegisteredPath expands a leading ~ and any $VAR in a registered launch
// path so the doctor doesn't misreport a valid-but-unexpanded path as a missing
// binary. plumb always writes an absolute path (os.Executable), so this only
// matters for a config edited by hand to use ~ or an environment variable.
func expandRegisteredPath(p string) string {
	return paths.ExpandHome(p)
}

// sameBinary reports whether two paths resolve to the same executable, comparing
// after symlink resolution so a symlinked install matches its target. Delegates
// to paths.Canonical — the tree's one "same place?" answer. All three call
// sites stat the path first, so only Canonical's existing-path branch
// (identical to this helper's old EvalSymlinks) is ever reached.
func sameBinary(a, b string) bool {
	return paths.Canonical(a) == paths.Canonical(b)
}

// checkConfigs verifies global and project config files are parseable.
func checkConfigs(ws string) []checkResult {
	var results []checkResult

	globalPath := config.GlobalConfigPath()
	if _, err := os.Stat(globalPath); os.IsNotExist(err) {
		results = append(results, checkResult{
			name:   "global config",
			ok:     true,
			detail: "not present (using compiled defaults)",
		})
	} else if _, err := config.Load(); err != nil {
		results = append(results, checkResult{
			name:   "global config",
			ok:     false,
			detail: err.Error(),
			fix:    "fix TOML syntax in " + contractConfigPath(globalPath),
		})
	} else {
		results = append(results, checkResult{
			name:   "global config",
			ok:     true,
			detail: contractConfigPath(globalPath),
		})
		if data, err := os.ReadFile(globalPath); err == nil {
			if frozen := config.FindFrozenDefaults(data); len(frozen) > 0 {
				results = append(results, checkResult{
					name:   "frozen defaults",
					ok:     true,
					warn:   true,
					detail: fmt.Sprintf("%d key(s) explicitly set to compiled defaults: %s", len(frozen), strings.Join(frozen, ", ")),
					fix:    "delete redundant default lines from " + contractConfigPath(globalPath) + " to inherit future defaults automatically (see docs/configuration.md)",
				})
			}
		}
	}

	if ws == "" {
		return results
	}
	projectPath := config.ProjectConfigPath(ws)
	if _, err := os.Stat(projectPath); os.IsNotExist(err) {
		results = append(results, checkResult{
			name:   "project config",
			ok:     true,
			detail: "not present (inheriting global)",
		})
		return results
	}
	base, _ := config.Load()
	if _, err := config.LoadProject(base, ws); err != nil {
		results = append(results, checkResult{
			name:   "project config",
			ok:     false,
			detail: err.Error(),
			fix:    "fix TOML syntax in " + contractConfigPath(projectPath),
		})
		return results
	}
	results = append(results, checkResult{
		name:   "project config",
		ok:     true,
		detail: contractConfigPath(projectPath),
	})
	if r, ok := checkProjectPolicyTrust(ws); ok {
		results = append(results, r)
	}
	return results
}

// checkProjectPolicyTrust reports whether this workspace's project config asks
// for capability-granting settings ([git], the exec-deciding [lsp.<lang>]
// fields) and whether they are actually in effect.
//
// It exists because the alternative is silence. plumb ignores an untrusted
// project config's [git] and [lsp.*] request, which is the correct default and a
// terrible thing to do quietly: a user who wrote `[lsp.html] root_markers` and
// saw nothing happen has no way to tell a typo from a trust boundary. ok is
// false when the project asks for nothing — the row is then omitted rather than
// shown as a pass with nothing to say.
func checkProjectPolicyTrust(ws string) (checkResult, bool) {
	st, err := config.ProjectPolicyStatusFor(ws)
	if err != nil || st.Spec.IsEmpty() {
		return checkResult{}, false
	}
	return projectPolicyTrustResult(ws, st), true
}

// projectPolicyTrustResult is the pure decision half of checkProjectPolicyTrust.
//
// An untrusted request is a WARNING, not a failure: the settings being ignored is
// the safe state, not a broken one, and doctor's exit code is reserved for things
// that are actually broken. It still gets the attention colour and a fix line,
// because it is the answer to "why did my project config do nothing".
func projectPolicyTrustResult(ws string, st config.ProjectPolicyStatus) checkResult {
	const name = "capability trust"
	keys := strings.Join(st.Spec.Keys(), "\n")
	if st.Trusted {
		return checkResult{
			name:   name,
			ok:     true,
			detail: fmt.Sprintf("trusted — %d key(s) in effect\n%s", len(st.Spec), keys),
		}
	}
	return checkResult{
		name: name,
		ok:   true,
		warn: true,
		detail: fmt.Sprintf("NOT in effect — this project's config sets %d capability-granting key(s) plumb is ignoring:\n%s\n"+
			"the global config's values are in force instead", len(st.Spec), keys),
		fix: "review them with `plumb config show --workspace " + ws + "`, then run `plumb trust " + ws + "` to honour them",
	}
}

// unreadableDBFix is the remedy doctor offers for a database it could not
// read. Only SQLite's own corruption verdict earns the destructive remedy: a
// busy, locked or unopenable file gets a retry instead, since deleting it would
// lose data over a transient fault.
//
// The destructive remedy must get the order right. The daemon holds these files
// open, so deleting them under it leaves it writing to unlinked inodes, with
// nothing recreated until it restarts and any WAL it had not checkpointed lost.
// And `plumb stop` alone is not enough while a client is connected: every
// `plumb serve` proxy reconnects by starting a fresh daemon within seconds.
func unreadableDBFix(err error, subject, dbPath, outcome string) string {
	if !sqlitex.IsCorrupt(err) {
		return "retry `plumb doctor`; if " + contractConfigPath(dbPath) +
			" stays unreadable, check its permissions and the daemon log"
	}
	return subject + " is corrupt — quit every MCP client (a connected `plumb serve` restarts the daemon), " +
		"run `plumb stop` until it says the daemon is not running, then remove " +
		contractConfigPath(dbPath) + " and its -wal/-shm files " + outcome
}

// checkStatsDB verifies the global stats DB is readable.
func checkStatsDB(ws string) []checkResult {
	dbPath := stats.DBPathFor()
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return []checkResult{{
			name:   "stats db",
			ok:     true,
			detail: "not present yet (created on first tool call)",
		}}
	}
	db, err := stats.OpenReadOnly()
	if err != nil {
		fix := unreadableDBFix(err, "the DB", dbPath, "to reset it")
		if errors.Is(err, stats.ErrReadOnlySchemaUpgradeRequired) {
			fix = "start a plumb session: the daemon migrates the stats database to the current schema"
		}
		return []checkResult{{name: "stats db", ok: false, detail: err.Error(), fix: fix}}
	}
	filter := stats.Filter{}
	if ws != "" {
		filter.Workspace = ws
	}
	total := db.TotalCalls(filter)
	db.Close()
	return []checkResult{{
		name:   "stats db",
		ok:     true,
		detail: fmt.Sprintf("%s  (%d calls recorded)", contractConfigPath(dbPath), total),
	}}
}

// checkHistoryDB verifies the global history DB is readable and reports its health.
func checkHistoryDB() []checkResult {
	dbPath := history.DBPath()
	fi, err := os.Stat(dbPath)
	if os.IsNotExist(err) {
		return []checkResult{{
			name:   "history db",
			ok:     true,
			detail: "not created yet (no writes recorded)",
		}}
	}
	r, err := history.OpenReadOnlyAt(dbPath)
	if err != nil {
		fix := unreadableDBFix(err, "the database", dbPath, "to reset it (write history is lost)")
		if errors.Is(err, history.ErrNewerSchema) {
			fix = "upgrade plumb: history.db was written by a newer version, and this one will not write to it"
		}
		return []checkResult{{name: "history db", ok: false, detail: err.Error(), fix: fix}}
	}
	defer r.Close()

	count, _ := r.Count()
	meta, _ := r.Meta()
	return []checkResult{{
		name: "history db",
		ok:   true,
		detail: fmt.Sprintf("%s  (v%d, %d changes, %s)", contractConfigPath(dbPath), r.Version(), count,
			textfmt.HumanBytes(fi.Size())),
	}, historyHealth(meta, time.Now())}
}

// historyHealth summarises the writer's loss counters. A drop or write error in
// the last 24 h is a warning — ok stays true, so it never fails the run.
func historyHealth(meta map[string]string, now time.Time) checkResult {
	count := func(k string) string {
		if v := meta[k]; v != "" {
			return v
		}
		return "0"
	}
	recent := func(k string) (time.Time, bool) {
		ms, err := strconv.ParseInt(meta[k], 10, 64)
		if err != nil {
			return time.Time{}, false
		}
		at := time.UnixMilli(ms)
		return at, now.Sub(at) <= 24*time.Hour
	}
	_, dropRecent := recent("last_drop_at_ms")
	errAt, errRecent := recent("last_error_at_ms")
	if !dropRecent && !errRecent {
		return checkResult{name: "history health", ok: true, detail: "ok"}
	}
	detail := fmt.Sprintf("dropped_rows=%s overflow_rows=%s write_errors=%s",
		count("dropped_rows"), count("overflow_rows"), count("write_errors"))
	if errRecent {
		detail += fmt.Sprintf(" last_error=%q (%s ago)", meta["last_error"], now.Sub(errAt).Round(time.Second))
	}
	return checkResult{
		name: "history health", ok: true, warn: true, detail: detail,
		fix: "history rows were dropped or failed to write recently; check the daemon log for \"history:\" warnings",
	}
}

// checkRastro reports whether the Rastro integration is enabled and, if so,
// whether its executable resolves on PATH. It resolves the effective config and
// delegates the decision to rastroResults, which is pure and therefore testable
// without touching the user's real global config.
func checkRastro(ws string) []checkResult {
	cfg, err := config.Load()
	if err != nil {
		return rastroConfigErr(err)
	}
	// A project config that fails to load is deliberately ignored: the global
	// config is a valid fallback, and checkConfigs reports the project fault.
	if ws != "" {
		if c, err := config.LoadProject(cfg, ws); err == nil {
			cfg = c
		}
	}
	return rastroResults(cfg)
}

// rastroConfigErr reports an unloadable config as a WARNING, not a failure: the
// "Configuration" section already fails the run for an unloadable global config,
// and surfacing the same fault twice would double-count the exit code. Returning
// nil instead would make the whole Integrations section vanish with no
// explanation — the opposite of what doctor is for.
func rastroConfigErr(err error) []checkResult {
	return []checkResult{{
		name:   "rastro",
		ok:     true,
		warn:   true,
		detail: "cannot evaluate: " + err.Error(),
		fix:    "see the Configuration section above",
	}}
}

// rastroResults is the pure decision half of checkRastro.
func rastroResults(cfg config.Config) []checkResult {
	if !cfg.Rastro.Enabled {
		return []checkResult{{
			name:   "rastro",
			ok:     true,
			detail: "disabled in config",
		}}
	}

	bin := cfg.Rastro.Path
	if bin == "" {
		bin = "rastro" // defensive: defaults set this, but a config may blank it
	}

	path, err := exec.LookPath(bin)
	if err != nil {
		return []checkResult{{
			name:   "rastro",
			ok:     false,
			detail: fmt.Sprintf("executable %q not found", bin),
			fix:    "install rastro or update rastro.path in settings",
		}}
	}

	return []checkResult{{
		name:   "rastro",
		ok:     true,
		detail: render.ContractPath(path),
	}}
}
