package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/textfmt"
	"github.com/plumbkit/plumb/internal/xcodebsp"
)

// checkLSPs reports install status for all configured language servers. Enabled
// languages with a missing binary are failures. Disabled languages are
// informational regardless of install status.
// For the Java language server, a separate Java runtime check is always included.
// Live daemon sessions are not part of this list; checkActiveLSPProcesses
// reports them in their own "LSP Live" section.
func checkLSPs(ws string) []checkResult {
	cfg, err := config.Load()
	if err != nil {
		return []checkResult{{
			name:   "config",
			ok:     false,
			detail: err.Error(),
			fix:    "fix global config at " + contractConfigPath(config.GlobalConfigPath()),
		}}
	}
	if ws != "" {
		if merged, err := config.LoadProject(cfg, ws); err == nil {
			cfg = merged
		}
	}

	// Stable order: go first, then alphabetical.
	order := []string{"go"}
	for lang := range cfg.LSP {
		if lang != "go" {
			order = append(order, lang)
		}
	}

	var results []checkResult
	for _, lang := range order {
		lspCfg, ok := cfg.LSP[lang]
		if !ok || lspCfg.Command == "" {
			continue
		}
		results = append(results, checkLSPBinary(lang, lspCfg))
		switch lang {
		case "java":
			results = append(results, checkJavaRuntime())
		case "swift":
			results = append(results, checkSwiftToolchain())
		}
	}
	if ws != "" {
		results = append(results, checkXcodeBuildServer(ws, cfg.Xcode)...)
	}
	return results
}

func checkXcodeBuildServer(ws string, configured ...config.XcodeConfig) []checkResult {
	i := xcodebsp.Inspect(ws)
	if !i.IsBareXcode() {
		return nil
	}
	if i.BuildServerErr != nil {
		return []checkResult{{
			name: "Xcode build server", ok: false,
			detail: contractConfigPath(i.BuildServerPath) + " — " + i.BuildServerErr.Error(),
			fix:    "regenerate it with: " + i.GenerateCommand(),
		}}
	}
	if status, ok := liveXcodeStatus(ws); ok {
		if result := checkXcodeLifecycle(status, ws); result != nil {
			return result
		}
	}
	if i.BuildServerOK {
		return []checkResult{{
			name: "Xcode build server", ok: true, warn: true,
			detail: contractConfigPath(i.BuildServerPath) + "  (configured; semantic readiness not yet proven)",
			fix:    "build the selected scheme once in Xcode if semantic results are incomplete; Plumb never runs that build automatically",
		}}
	}
	var xcodeCfg config.XcodeConfig
	if len(configured) > 0 {
		xcodeCfg = configured[0]
	}
	// Doctor is a one-shot CLI with no loaded session config to stay consistent
	// with, so it asks the re-reading form. Same predicate as the daemon's gate: a
	// coarse grant alone no longer suffices when the project itself supplies
	// [xcode], because that content must be the content approved.
	if xcodeCfg.AutoBuildServer && !config.ProjectExecTrusted(ws) {
		return []checkResult{{
			name: "Xcode build server", ok: true, warn: true,
			detail: "automatic build-server setup is enabled but this workspace's current configuration is not trusted",
			fix:    "review the workspace configuration, then run plumb trust in " + contractConfigPath(ws),
		}}
	}
	if i.Ambiguous() {
		return []checkResult{{
			name: "Xcode build server", ok: true, warn: true,
			detail: "buildServer.json absent and multiple Xcode project/workspace markers were found",
			fix:    "choose a marker and run xcode-build-server config with -project or -workspace",
		}}
	}
	if _, err := exec.LookPath("xcode-build-server"); err != nil {
		return []checkResult{{
			name: "Xcode build server", ok: true, warn: true,
			detail: "buildServer.json absent; xcode-build-server not installed (optional)",
			fix:    "install xcode-build-server, then run: " + i.GenerateCommand(),
		}}
	}
	return []checkResult{{
		name: "Xcode build server", ok: true, warn: true,
		detail: "buildServer.json absent; SourceKit-LSP semantic results may be incomplete",
		fix:    "run: " + i.GenerateCommand(),
	}}
}

func liveXcodeStatus(ws string) (xcodebsp.Status, bool) {
	resp, err := dialDaemonCtrlFull("xcode-status " + ws)
	if err != nil || strings.TrimSpace(resp) == "" {
		return xcodebsp.Status{}, false
	}
	var status xcodebsp.Status
	if err := json.Unmarshal([]byte(resp), &status); err != nil || status.State == "" {
		return xcodebsp.Status{}, false
	}
	return status, true
}

func checkXcodeLifecycle(status xcodebsp.Status, ws string) []checkResult {
	detail := status.Detail
	if detail == "" {
		detail = string(status.State)
	}
	result := checkResult{name: "Xcode build server", ok: true, detail: detail}
	switch status.State {
	case xcodebsp.StateSemanticProven:
		return []checkResult{result}
	case xcodebsp.StateFailed:
		result.ok = false
		result.fix = "inspect the daemon log, correct the Xcode marker or scheme, and retry"
	case xcodebsp.StateUntrusted:
		result.warn = true
		result.fix = "review the workspace configuration, then run plumb trust in " + contractConfigPath(ws)
	case xcodebsp.StateDisabled:
		result.warn = true
		result.fix = "enable [xcode] auto_build_server in a trusted workspace, or configure xcode-build-server manually"
	case xcodebsp.StateAmbiguous:
		result.warn = true
		result.fix = "choose the intended Xcode marker and set [xcode] scheme when more than one scheme exists"
	case xcodebsp.StateConfigured, xcodebsp.StateConfiguredNeedsBuildData, xcodebsp.StateWarming:
		result.warn = true
		result.fix = "build the selected scheme once in Xcode if semantic results are incomplete; Plumb never runs that build automatically"
	case xcodebsp.StateConfiguring, xcodebsp.StateRestarting:
		result.warn = true
		result.fix = "retry after the background Xcode setup completes"
	default:
		return nil
	}
	return []checkResult{result}
}

// checkActiveLSPProcesses queries the running daemon for its live language
// servers and reports each one's process state, PID, and resident memory — so
// `plumb doctor` shows the resource footprint of heavyweight servers (jdtls) and
// confirms idle ones have hibernated. Returns nil when the daemon is down (the
// Daemon section already reports that) or when no servers are pooled.
func checkActiveLSPProcesses() []checkResult {
	resp, err := dialLSPStatus()
	if err != nil {
		return nil
	}
	resp = strings.TrimRight(resp, "\n")
	if resp == "" {
		return nil
	}
	return parseActiveLSP(resp)
}

// parseActiveLSP turns an lsp-status (7 fields) or lsp-status-v2 (11 fields)
// reply (7 or more fields) into one check row per live server.
func parseActiveLSP(resp string) []checkResult {
	var results []checkResult
	for line := range strings.SplitSeq(resp, "\n") {
		f := strings.Split(line, "\t")
		if len(f) < 7 { // v2 appends fields (PLAN-534)
			continue
		}
		results = append(results, checkResult{
			name:   f[0] + " (live)",
			ok:     true,
			detail: formatActiveLSPDetail(f[1], f[2], f[3], f[4], strings.TrimPrefix(f[6], "diag=")),
		})
	}
	return results
}

// formatActiveLSPDetail renders the detail line for one live server from its
// raw lsp-status fields (root, state, pid, rss_bytes, diag mode). The
// diagnostics mode is shown only when it is a non-default resolved value, so the
// common push case stays quiet.
func formatActiveLSPDetail(root, state, pid, rss, diag string) string {
	detail := root + "  " + state
	if pid != "" {
		detail += "  pid " + pid
	}
	if rss != "" {
		if n, err := strconv.ParseUint(rss, 10, 64); err == nil {
			detail += "  " + textfmt.HumanBytesCompact(n)
		}
	}
	if diag != "" && diag != "push" {
		detail += "  diagnostics: " + diag
	}
	return detail
}

func checkLSPBinary(lang string, lspCfg config.LSPConfig) checkResult {
	// Languages are enabled by default and activate automatically when installed.
	// Enabled is true unless the user explicitly set it false, so !Enabled here
	// reliably means "excluded by config".
	if !lspCfg.Enabled {
		return checkResult{
			name:   lang,
			ok:     true,
			detail: lspCfg.Command + " — disabled in config (enabled = false)",
		}
	}
	path, lookErr := exec.LookPath(lsp.ResolveCommand(lspCfg.Command))
	if lookErr != nil {
		// Not installed is not a problem: an absent server is simply dormant.
		return checkResult{
			name:   lang,
			ok:     true,
			detail: lspCfg.Command + " not installed — optional; install it to activate automatically",
		}
	}

	out, _ := commandOutputTimeout(path, "--version")
	version := strings.TrimSpace(string(out))
	detail := contractConfigPath(path)
	if version != "" {
		detail += "  " + version
	} else {
		detail += "  (version unknown)"
	}
	detail += "  (active)"
	return checkResult{name: lang, ok: true, detail: detail}
}

// checkSwiftToolchain checks that the Swift compiler is on PATH. sourcekit-lsp
// ships with the Swift toolchain (Xcode or a standalone swift.org build), so a
// missing `swift` binary means sourcekit-lsp is also unavailable.
func checkSwiftToolchain() checkResult {
	path, err := exec.LookPath("swift")
	if err != nil {
		return checkResult{
			name:   "swift toolchain",
			ok:     false,
			detail: "swift compiler not found on PATH",
			fix:    "install Xcode or the Swift toolchain from https://swift.org/download",
		}
	}
	out, err := commandOutputTimeout(path, "--version")
	if err != nil || len(out) == 0 {
		return checkResult{
			name:   "swift toolchain",
			ok:     true,
			detail: contractConfigPath(path) + "  (version unknown)",
		}
	}
	firstLine, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return checkResult{
		name:   "swift toolchain",
		ok:     true,
		detail: contractConfigPath(path) + "\n" + firstLine,
	}
}

// checkJavaRuntime checks that a Java 21+ runtime is on PATH.
// This is always shown in the Language Servers section when java is configured,
// regardless of whether jdtls itself is installed, because a missing or outdated
// JVM is the most common reason jdtls fails to start.
func checkJavaRuntime() checkResult {
	path, err := exec.LookPath("java")
	if err != nil {
		return checkResult{
			name:   "java runtime",
			ok:     false,
			detail: "java not found on PATH",
			fix:    "install Java 21+ (SDKMAN: sdk install java 21-tem, or your OS package manager)",
		}
	}
	out, err := commandOutputTimeout(path, "--version")
	if err != nil || len(out) == 0 {
		return checkResult{
			name:   "java runtime",
			ok:     true,
			detail: contractConfigPath(path) + "  (version unknown)",
		}
	}
	firstLine, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	major := parseJavaMajorVersion(firstLine)
	detail := contractConfigPath(path) + "\n" + firstLine
	if major > 0 && major < 21 {
		return checkResult{
			name:   "java runtime",
			ok:     false,
			detail: fmt.Sprintf("%s  (Java %d — 21+ required by jdtls)", contractConfigPath(path), major),
			fix:    "upgrade to Java 21+",
		}
	}
	return checkResult{name: "java runtime", ok: true, detail: detail}
}

// parseJavaMajorVersion extracts the major version integer from a java --version
// first line, e.g. "openjdk 21.0.3 ..." → 21, "java 17.0.1 ..." → 17.
func parseJavaMajorVersion(versionLine string) int {
	for f := range strings.FieldsSeq(versionLine) {
		f = strings.Trim(f, "\"")
		// Old-style "1.8.0_292" — major is the component after "1."
		if strings.HasPrefix(f, "1.") && strings.Count(f, ".") >= 2 {
			if n, err := strconv.Atoi(strings.SplitN(f[2:], ".", 2)[0]); err == nil {
				return n
			}
		}
		// Modern: "21.0.3", "17.0.1" — major is the first component
		if n, err := strconv.Atoi(strings.SplitN(f, ".", 2)[0]); err == nil && n >= 8 {
			return n
		}
	}
	return 0
}

func commandOutputTimeout(name string, arg ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, name, arg...).Output()
}
