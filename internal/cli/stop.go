package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/spf13/cobra"

	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/session"
	"github.com/plumbkit/plumb/internal/termout"
	"github.com/plumbkit/plumb/internal/tui"
)

var stopFlagForce bool

var stopCmd = &cobra.Command{
	Use:   "stop",
	Short: "Stop the background daemon",
	RunE:  runStop,
}

func init() {
	stopCmd.Flags().BoolVar(&stopFlagForce, "force", false, "stop without asking for confirmation")
}

// daemonActionPrompt parameterises the active-sessions confirmation so `stop`
// and `restart` share the same gate with action-appropriate wording.
type daemonActionPrompt struct {
	verb        string // lower-case action name, e.g. "stop" / "restart"
	consequence string // the muted explanation line shown above the Yes/No prompt
}

var stopActionPrompt = daemonActionPrompt{
	verb:        "stop",
	consequence: "Stopping the daemon will terminate all active sessions.",
}

var restartActionPrompt = daemonActionPrompt{
	verb:        "restart",
	consequence: "Restarting the daemon briefly drops active sessions; resilient clients reconnect automatically.",
}

func runStop(_ *cobra.Command, _ []string) error {
	termout.PrintLogo()
	pids := findAllDaemonPIDs()
	if len(pids) == 0 {
		termout.Println("Daemon is not running.")
		return nil
	}
	prompted := false
	if !stopFlagForce {
		ok, shown, err := confirmDaemonActionWithActiveSessions(stopActionPrompt)
		if err != nil {
			return err
		}
		if !ok {
			termout.Println("\nStop cancelled.")
			return nil
		}
		prompted = shown
	}
	if len(pids) > 1 {
		termout.Printf("Found %d daemon process(es) — stopping all.\n", len(pids))
	}
	var lastErr error
	for i, pid := range pids {
		if err := stopByPID(pid, prompted && i == 0); err != nil {
			lastErr = err
		}
	}
	return lastErr
}

func confirmDaemonActionWithActiveSessions(p daemonActionPrompt) (bool, bool, error) {
	active, err := session.List()
	if err != nil {
		return false, false, fmt.Errorf("listing active sessions: %w", err)
	}
	if len(active) == 0 {
		return true, false, nil
	}

	if err := renderSessions(active, 0); err != nil {
		return false, false, err
	}
	termout.Println()
	ok, err := runActionConfirmationSelector(len(active), p)
	return ok, true, err
}

func runActionConfirmationSelector(sessionCount int, p daemonActionPrompt) (bool, error) {
	ok, err := runYesNoSelector(func(cursor int) string {
		return renderStopConfirmationPrompt(p.consequence, sessionCount, cursor)
	})
	if errors.Is(err, ErrNoTerminal) {
		return false, nonInteractiveDaemonActionError(p, sessionCount)
	}
	return ok, err
}

// nonInteractiveDaemonActionError is the refusal when there is no terminal to
// ask on. It names the command, the consequence, and the flag that proceeds —
// the previous behaviour was a raw bubbletea TTY error that named none of them,
// so a script or an agent could not tell what had failed or what to do about it.
func nonInteractiveDaemonActionError(p daemonActionPrompt, sessionCount int) error {
	sessions := ""
	if sessionCount > 0 {
		sessions = fmt.Sprintf(" %d active session(s) would be interrupted:", sessionCount)
	}
	return fmt.Errorf("refusing to %s the daemon without confirmation: stdin is not a terminal.%s %s "+
		"Re-run with --force to %s without asking", p.verb, sessions, p.consequence, p.verb)
}

func renderStopConfirmationPrompt(consequence string, sessionCount, cursor int) string {
	tui.RebuildStyles()
	infoBadge := lipgloss.NewStyle().
		Foreground(tui.ActiveTheme.SelectionBackground).
		Background(tui.ActiveTheme.Accent).
		Bold(true).
		Render(" i ")
	sessionLabel := pluralSessionCount(sessionCount)
	muted := tui.MutedStyle
	selected := tui.SelectedStyle
	options := []string{"Yes", "No"}
	optionLines := make([]string, 0, len(options))
	for i, option := range options {
		marker := "  "
		style := tui.HintStyle
		if i == cursor {
			marker = "❯ "
			style = selected
		}
		optionLines = append(optionLines, tui.SepStyle.Render("    ┊ ")+style.Render(marker+option))
	}
	return fmt.Sprintf(
		"%s %s\n%s\n%s\n%s\n%s\n",
		infoBadge,
		tui.ItemStyle.Render(fmt.Sprintf("You have %s.", sessionLabel)),
		muted.Render("    "+consequence),
		tui.ItemStyle.Render("    Confirm?"),
		optionLines[0],
		optionLines[1],
	)
}

func pluralSessionCount(n int) string {
	if n == 1 {
		return "1 active session"
	}
	return fmt.Sprintf("%d active sessions", n)
}

// findAllDaemonPIDs locates every running daemon PID using three strategies,
// deduplicating across all sources so each process is stopped exactly once:
//  1. PID file written by the current binary.
//  2. lsof on the daemon socket (covers binary-path changes).
//  3. pgrep on the command-line pattern (covers socket-path changes, older
//     binaries, and any other fallback case).
func findAllDaemonPIDs() []int {
	seen := make(map[int]bool)
	var pids []int

	add := func(pid int) {
		if pid > 0 && !seen[pid] && processAlive(pid) {
			seen[pid] = true
			pids = append(pids, pid)
		}
	}

	// 1. PID file — read once, reuse for the stale-file cleanup below.
	filePID := readDaemonPID()
	if filePID > 0 {
		add(filePID)
	}
	// Clean up stale PID file if the recorded process is gone.
	if filePID > 0 && !seen[filePID] {
		removeStalePIDFile(daemonPIDPath(), filePID)
	}

	// 2. lsof on the socket.
	add(findPIDViaSocket(daemonSocketPath()))

	// 3. pgrep fallback — returns all matches.
	for _, pid := range findAllDaemonByArgs() {
		add(pid)
	}

	return pids
}

// findAllDaemonByArgs uses pgrep to find "plumb daemon" processes whose socket
// or PID path may have changed, and then keeps ONLY those belonging to this
// environment's runtime directory.
//
// The scoping is the whole point. pgrep matches every plumb daemon on the
// machine, and this process's XDG/HOME environment decides which one is "ours" —
// so an unscoped sweep makes `plumb stop` in an isolated tree (a test harness, a
// second checkout, a container mount) reach out and SIGTERM the developer's live
// daemon. That is not hypothetical: it is what an integration harness did,
// restarting an operator's daemon three times mid-session while it served eleven
// other connections. A stop command must not have a blast radius wider than the
// environment it was invoked in.
//
// Ownership is decided by the runtime DIRECTORY rather than the socket file:
// strategy 2 already catches a daemon holding the exact socket, so the only work
// left for this strategy is a daemon whose socket NAME changed inside our own
// tree. Anything holding no file under our runtime dir is somebody else's.
//
// It fails CLOSED. A daemon we cannot prove is ours is left alone — the cost is a
// stray daemon surviving a stop, which the operator can see and kill; the cost of
// failing open is killing a daemon that was never ours.
//
// One consequence of that, stated so it is not discovered as a surprise: the
// ownership probe shells out to lsof, so on a host WITHOUT lsof this strategy
// finds nothing at all and is effectively inert. Strategies 1 and 2 (the pid
// file and the socket) are unaffected and cover the ordinary case; what is lost
// is only the fallback for a daemon whose socket name changed inside our own
// tree.
func findAllDaemonByArgs() []int {
	out, err := exec.Command("pgrep", "-f", "plumb daemon").Output()
	if err != nil {
		return nil
	}
	self := os.Getpid()
	dirs := ownedRuntimeDirs()
	var pids []int
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		pid, err := strconv.Atoi(strings.TrimSpace(line))
		if err != nil || pid <= 0 || pid == self || !isPlumbDaemonProcess(pid) {
			continue
		}
		if !processUsesRuntimeDir(pid, dirs) {
			continue
		}
		pids = append(pids, pid)
	}
	return pids
}

// ownedRuntimeDirs lists the runtime directories a daemon of OURS may be living
// in: the current one, and the LEGACY cache-dir location.
//
// The legacy directory is not an edge case, it is a documented state the rest of
// the CLI already handles: `plumb doctor` detects a daemon there and prints "run
// `plumb stop`, then reconnect", and `plumb serve` warns about it after an
// upgrade or when launched somewhere $XDG_RUNTIME_DIR is unset (cron, systemd,
// docker exec, ssh). Scoping the sweep to the current directory alone would make
// `plumb stop` answer "Daemon is not running." while one is demonstrably alive —
// and `plumb restart` would then spawn a duplicate beside it. Fixing an
// over-broad sweep must not create an under-broad one.
//
// Every legacy location counts, not only the cache-directory one: in canonical
// mode the environment-derived runtime directory ($XDG_RUNTIME_DIR/plumb) is a
// legacy location too, and a daemon an older binary started there is ours to
// stop. legacyLocations is the one list
// of both — the same one restart and the launch fence use.
func ownedRuntimeDirs() []string {
	locs := legacyLocations()
	legacy := make([]string, 0, len(locs))
	for _, loc := range locs {
		legacy = append(legacy, loc.Dir)
	}
	return ownedDirsFrom(filepath.Dir(daemonSocketPath()), legacy...)
}

// ownedDirsFrom is ownedRuntimeDirs's rule, separated from the environment that
// feeds it so the rule itself is testable.
//
// Without this split the test is platform-conditional: on a machine where the
// current and legacy locations happen to coincide it asserts nothing, and
// deleting the legacy arm outright goes unnoticed — which is exactly what a
// mutation run showed.
func ownedDirsFrom(current string, legacy ...string) []string {
	dirs := []string{current}
	for _, dir := range legacy {
		if dir != "" && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

// processUsesRuntimeDir reports whether pid holds any open file under dir — the
// test for "this daemon belongs to the environment we resolved".
//
// A daemon always holds its own listening socket, which lives in that directory,
// so a true answer is reliable. An lsof that errors or returns nothing yields
// false, which is the fail-closed direction: see findAllDaemonByArgs.
func processUsesRuntimeDir(pid int, dirs []string) bool {
	// -w suppresses warnings, which lsof is prone to emitting (unreadable mount
	// points, and so on) and which would otherwise make it exit non-zero and
	// discard the output we asked for through .Output().
	out, err := exec.Command("lsof", "-w", "-p", strconv.Itoa(pid), "-Fn").Output() //nolint:gosec // G204: pid is a strconv-formatted int from pgrep, not user input
	if err != nil {
		return false
	}
	for _, dir := range dirs {
		if openFilesUnderDir(string(out), dir) {
			return true
		}
	}
	return false
}

// openFilesUnderDir reports whether lsof -Fn output names any file under dir.
// Split from processUsesRuntimeDir so the ownership RULE is testable without a
// live process: the rule is what decides whether a stop reaches outside its own
// tree, and it is not something to leave to an integration test.
func openFilesUnderDir(lsofOutput, dir string) bool {
	if dir == "" || dir == "." || dir == string(filepath.Separator) {
		// A degenerate runtime dir would match half the filesystem. Refuse to
		// claim ownership on that basis.
		return false
	}
	// The trailing separator is load-bearing: without it "/a/plumb-run" would
	// claim a daemon whose files live in the sibling "/a/plumb-run-other".
	//
	// Both sides are canonicalised because lsof reports the physically resolved
	// path (/private/var/… on macOS) while the configured directory is usually
	// the lexical one (/var/…). Comparing them raw only ever produces a false
	// NEGATIVE — the fail-closed direction, so it is a missed stop rather than a
	// wrong kill — but a stop that silently does nothing is its own bug.
	prefix := strings.TrimSuffix(paths.Canonical(dir), string(filepath.Separator)) + string(filepath.Separator)
	for line := range strings.SplitSeq(lsofOutput, "\n") {
		name, ok := strings.CutPrefix(strings.TrimSpace(line), "n")
		if !ok {
			continue
		}
		if strings.HasPrefix(name, prefix) || strings.HasPrefix(paths.Canonical(name), prefix) {
			return true
		}
	}
	return false
}

// isPlumbDaemonProcess verifies a pgrep candidate really is a `plumb daemon`
// process — its executable basename is "plumb" and its first argument is
// "daemon" — so `plumb stop` never signals an unrelated process whose argv
// merely contains the substring "plumb daemon" (e.g. `vim plumb daemon.go`).
//
// The argv comes from processArgv, which reads /proc on Linux. That matters
// because a FALSE answer here is not neutral: it licenses nothing, so an
// identity check that cannot run silently turns a migration into a no-op. `ps`
// is absent from minimal images (debian:bookworm-slim), which is how `plumb
// restart` stopped being able to replace a legacy daemon there.
func isPlumbDaemonProcess(pid int) bool {
	argv, ok := processArgv(pid)
	return ok && processIsPlumbDaemon(argv)
}

// processIsPlumbDaemon is the rule as a pure predicate over an argv, so every
// platform can pin it without starting a daemon — a real `plumb daemon` cannot
// be started outside a container, and the cases that matter are
// the false positives.
//
// `daemon` must be argv[1], and that is not an approximation (which
// asked whether `plumb --log-level debug daemon` should match): plumb's root
// command has no persistent flags — `plumb --log-level debug version` exits
// "unknown flag" — and its one local flag, --version/-v, is rejected by every
// subcommand, so no running daemon can have anything before its subcommand.
// Scanning past leading words would only add false positives, and on darwin,
// where `ps` flattens argv on whitespace, `plumb --msg "hello daemon"` would
// then read as a daemon and be signalled. The census
// (internal/daemons.isPlumbDaemonArgv) applies the same rule.
func processIsPlumbDaemon(argv []string) bool {
	if len(argv) < 2 {
		return false
	}
	return filepath.Base(argv[0]) == "plumb" && argv[1] == "daemon"
}

// processAlive returns true if a process with the given PID exists.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return proc.Signal(syscall.Signal(0)) == nil
}

// readDaemonPID reads the PID file written by the current daemon. Returns 0
// if the file does not exist or cannot be parsed.
func readDaemonPID() int {
	return readPIDFileAt(daemonPIDPath())
}

// readPIDFileAt reads a pid file at an explicit path. It is read-only, and exists
// so a caller naming a LEGACY runtime location can read its pid file without
// going through daemonPIDPath — which resolves this process's own directory and,
// deliberately, creates it. `plumb restart` names the daemons it stops by
// identity, and every legacy location is one of those identities.
func readPIDFileAt(path string) int {
	data, err := os.ReadFile(path) //nolint:gosec // G304: a runtime directory plumb itself resolved
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	return pid
}

// findPIDViaSocket uses lsof to find the PID of the process that owns
// socketPath. Works on macOS and Linux without root privileges.
func findPIDViaSocket(socketPath string) int {
	out, err := exec.Command("lsof", "-t", socketPath).Output()
	if err != nil {
		return 0
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		if pid, err := strconv.Atoi(strings.TrimSpace(line)); err == nil && pid > 0 {
			return pid
		}
	}
	return 0
}

// removeStalePIDFile unlinks a pid file only while it is still the file that
// named stalePID. `plumb stop` used to unlink the path outright, and
// between reading a dead daemon's pid and removing the file a new daemon may
// have published its own: removing that is the defect class that was closed for
// the daemon's four runtime files, one path over. So the file is marked by
// identity BEFORE it is read, must still name the stale pid, and is removed
// through the same identity check (fileMarker.removeIfOurs): a file that changed
// in between is left alone.
func removeStalePIDFile(path string, stalePID int) {
	marker := markRuntimeFile(path)
	afterPIDFileMarked()
	if readPIDFileAt(path) != stalePID {
		return
	}
	marker.removeIfOurs("pid file")
}

// afterPIDFileMarked runs between removeStalePIDFile's mark and its read. It does
// nothing; it is a variable so the suite can replace the file in exactly that
// window and pin the order (mark first, then read, then remove by identity).
var afterPIDFileMarked = func() {}

// daemonStopWait must stay longer than shutdownHardDeadline so the daemon's
// own watchdog wins the race before the CLI warns about a slow graceful stop.
const daemonStopWait = shutdownHardDeadline + time.Second

// stopByPID sends SIGTERM to pid and waits up to daemonStopWait for it to exit.
func stopByPID(pid int, leadingBlank bool) error {
	proc, err := os.FindProcess(pid)
	if err != nil || proc.Signal(syscall.Signal(0)) != nil {
		termout.Println("Daemon is not running (stale reference cleaned up).")
		removeStalePIDFile(daemonPIDPath(), pid)
		return nil
	}

	if err := proc.Signal(syscall.SIGTERM); err != nil {
		return fmt.Errorf("sending SIGTERM to daemon (PID %d): %w", pid, err)
	}

	if leadingBlank {
		termout.Println()
	}
	termout.Printf("Stopping daemon (PID %d) ...", pid)
	deadline := time.Now().Add(daemonStopWait)
	for time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		if proc.Signal(syscall.Signal(0)) != nil {
			termout.Println(" stopped.")
			return nil
		}
		termout.Print(".")
	}
	termout.Println()
	termout.Printf("Warning: daemon (PID %d) did not stop within %s; it may still be running.\n", pid, daemonStopWait)
	return nil
}

// forceKillIfAlive escalates to SIGKILL when a daemon ignored the SIGTERM that
// stopByPID already sent. `plumb restart`'s contract is a *fresh* daemon, so one
// that will not stop must be killed outright — otherwise respawnDaemon would just
// dial the still-running stuck daemon and falsely report a restart. `plumb stop`
// deliberately does NOT escalate; it is the graceful path.
func forceKillIfAlive(pid int) {
	if !processAlive(pid) {
		return
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return
	}
	termout.Printf("Daemon (PID %d) ignored SIGTERM — sending SIGKILL.\n", pid)
	_ = proc.Signal(syscall.SIGKILL)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !processAlive(pid) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}
