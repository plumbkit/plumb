package cli

import (
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/plumbkit/plumb/internal/clientsetup"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/session"
	"github.com/plumbkit/plumb/internal/termout"
	"github.com/plumbkit/plumb/internal/textfmt"
)

// `plumb hooks` is the lifecycle-hook counterpart of `plumb setup` and
// `plumb skills`: bare it reports, and the two writers install and remove.
//
//	plumb hooks                    # read-only status, per client, per hook
//	plumb hooks install [client]   # install or refresh
//	plumb hooks uninstall [client] # remove plumb's handlers, and only those
//
// The split mirrors `plumb skills` deliberately. Hooks execute commands with
// the user's credentials, so installation is always an explicit, consented
// step: nothing here runs from `plumb setup`, from project config, or from a
// repository a user cloned. Removal is the one direction that also happens
// elsewhere — `plumb setup <client> --uninstall` calls it, because hooks left
// pointing at a deregistered plumb are dead weight.
//
// The per-client data lives in hooks_clients.go; the writers and the ownership
// rules they depend on live there too.

var hooksCmd = &cobra.Command{
	Use:   "hooks",
	Short: "Show which plumb lifecycle hooks are installed per client",
	Long: `Show, for every client plumb ships lifecycle hooks for (claude-code, codex,
qwen, omp), whether each hook is installed, missing, or stale relative to what
this binary would write. Read-only.

` + "`plumb hooks install [client]`" + ` installs or refreshes them;
` + "`plumb hooks uninstall [client]`" + ` removes them again. A client whose
config does not register plumb is shown as unregistered — hooks are only
installed where plumb is registered, since the linkage they supply and the
mailbox they probe both need plumb's tool surface to be reachable.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error { return runHooksStatus(cmd) },
}

var hooksInstallCmd = &cobra.Command{
	Use:   "install [client]",
	Short: "Install or refresh plumb's lifecycle hooks",
	Long: `Install plumb's opt-in lifecycle hooks in every registered client, or in the
named one. SessionStart states the conversation ID that session_start records
as session_id, and Stop reports unread peer mail. Claude Code and Qwen Code get
a third, PreToolUse, which stamps a per-agent identity onto every plumb call so
subagents multiplexed over one connection keep their own workspace pin and
trackers instead of being refused as unattributable.

Claude Code's Stop hook is a background watcher (async + asyncRewake): it wakes
a session that has already gone idle. Qwen Code runs the same watcher
synchronously — it holds the turn open while it waits, and cannot wake a session
that has already gone idle. Codex and omp have no watcher at all, so their
Stop hook performs one read-only check as a turn ends — that narrows the
end-of-turn race, it is not push delivery. omp loads hooks as an extension
module rather than from config, so plumb writes one file it owns there
(<agent dir>/extensions/plumb.ts); it links the session on the first prompt
instead of at SessionStart, and carries no identity stamp. All of them fail open: a missing mailbox, an
unavailable daemon, an ambiguous session or a daemon that predates the identity
channel all leave the turn and the call exactly as the client sent them, and
none ever carries a message body.

Every client also gets the advisory context-hint handlers (UserPromptSubmit and
SubagentStart, plus a hint on SessionStart): a few selectors and locations,
never source, when a prompt names code, after a resume or compaction, and when
a subagent starts. --no-context leaves them out; it does not remove ones already
installed, which plumb hooks uninstall --only context does.

Existing entries are merged, never replaced wholesale: hooks the user wrote
survive, the file is backed up first, and re-running refreshes plumb's own
entries after the binary moves.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(_ *cobra.Command, args []string) error { return runHooksInstall(args) },
}

var hooksUninstallCmd = &cobra.Command{
	Use:   "uninstall [client]",
	Short: "Remove plumb's lifecycle hooks",
	Long: `Remove plumb's lifecycle hooks from every client that has them, or from the
named one. Only plumb's own handlers go — hooks the user wrote on the same
events survive, the file is backed up first, and a client plumb has no hooks in
is a no-op. Hooks installed by an earlier plumb, including the hand-installed
shell scripts plumb's own recipe documented, are recognised and removed too;
script files on disk are left alone.

--only context removes just the advisory context-hint handlers
(UserPromptSubmit, SubagentStart) and leaves session linkage, mailbox and
identity hooks in place. The SessionStart handler also carries the session
linkage, so it stays; [context] hints = false or PLUMB_CONTEXT_HINTS=off
silences the hint it adds.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(_ *cobra.Command, args []string) error { return runHooksUninstall(args) },
}

// hooksUninstallOnly narrows `plumb hooks uninstall` to one group of handlers.
var hooksUninstallOnly string

// hooksInstallNoContext leaves the advisory context-hint handlers out of an
// install. hooksInstallContext is the retired opt-in, still accepted so a script
// that passes it keeps working.
var hooksInstallNoContext, hooksInstallContext bool

// hooksInstallLane adds the opt-in lane guard (Claude Code only).
var hooksInstallLane bool

func init() {
	hooksUninstallCmd.Flags().StringVar(&hooksUninstallOnly, "only", "",
		"remove only this group of plumb's handlers: context or lane")
	hooksInstallCmd.Flags().BoolVar(&hooksInstallNoContext, "no-context", false,
		"leave out the advisory context-hint handlers (already-installed ones stay; `plumb hooks uninstall --only context` removes them)")
	hooksInstallCmd.Flags().BoolVar(&hooksInstallContext, "context", false, "the context-hint handlers are now installed by default")
	hooksInstallCmd.Flags().BoolVar(&hooksInstallLane, "lane", false,
		"also install the lane guard (Claude Code only): nudge, then refuse, a native call plumb covers (`plumb hooks uninstall --only lane` removes it)")
	_ = hooksInstallCmd.Flags().MarkDeprecated("context", "the context-hint handlers are installed by default; use --no-context to leave them out")
	hooksCmd.AddCommand(hooksInstallCmd, hooksUninstallCmd, hooksRunCodexCmd, hooksRunClaudeCmd, hooksRunQwenCmd, hooksRunOmpCmd)
}

// resolveHooksTargets turns an optional client argument into the set to act on.
// A named client is an error when it is unknown, or — for install — when plumb
// is not registered in it; the sweep skips an unregistered client with a note
// instead, exactly as `plumb skills sync` does.
func resolveHooksTargets(args []string, requireRegistration bool) (targets []hooksTarget, skips []string, err error) {
	if len(args) == 1 {
		t, ok := findHooksTarget(args[0])
		if !ok {
			return nil, nil, fmt.Errorf("unknown hooks client %q — supported: %s", args[0], hooksClientNames())
		}
		if requireRegistration && !clientsetup.RegisteredIn(t.setup) {
			return nil, nil, fmt.Errorf("plumb is not registered in %s — run `plumb setup %s` first, then re-run `plumb hooks install %s`",
				t.name, t.setup.Use, t.use)
		}
		return []hooksTarget{t}, nil, nil
	}
	for _, t := range hooksTargets() {
		if requireRegistration && !clientsetup.RegisteredIn(t.setup) {
			skips = append(skips, fmt.Sprintf("Skipping %s — plumb is not registered (`plumb setup %s`).", t.name, t.setup.Use))
			continue
		}
		targets = append(targets, t)
	}
	return targets, skips, nil
}

// runHooksInstall installs or refreshes hooks, reporting the action taken per
// hook. The action comes from the state BEFORE the write, so "installed",
// "updated" and "current" say what actually happened rather than restating the
// end state three times.
func runHooksInstall(args []string) error {
	termout.PrintLogo()
	targets, skips, err := resolveHooksTargets(args, true)
	if err != nil {
		return err
	}
	plumbBin, err := installedPlumbBinary()
	if err != nil {
		return fmt.Errorf("resolving plumb binary path: %w", err)
	}

	report := newHookReport()
	if _, err := ensureResumeProofKey(); err != nil {
		// Not fatal: the identity hook still stamps, and makes the key on its first
		// run if it can. Without it a replacement serve resumes by name only.
		report.note(fmt.Sprintf("Could not create the resume proof key (%v); a replacement serve will resume by name only.", err))
	}
	for _, t := range targets {
		path, entries, before, err := installPlan(t, plumbBin)
		if err != nil {
			report.clientError(t, err)
			continue
		}
		if _, err := t.installAt(path, entries, plumbBin); err != nil {
			report.clientError(t, err)
			continue
		}
		report.group(t, path, before, installAction)
		// The notes print on the no-op path too. Codex re-hashes and un-trusts a
		// hook whose command changes, so the user re-running install after a Codex
		// upgrade needs the `/hooks` reminder most precisely when plumb writes
		// nothing — the same call `plumb setup` makes about its own per-client note.
		report.note(t.notes...)
		if hooksInstallLane {
			report.note(laneInstallNote(t))
		}
	}
	report.render(skips, nil)
	return nil
}

// installPlan is the plan `plumb hooks install` writes: every handler, the
// context-hint ones included unless --no-context was given.
func installPlan(t hooksTarget, plumbBin string) (path string, entries []hookEntry, before []hookState, err error) {
	return hookPlanWith(t, plumbBin, !hooksInstallNoContext, hooksInstallLane)
}

// runHooksUninstall removes plumb's hooks. It is deliberately ungated on
// registration: removing a registration and then being unable to remove its
// hooks would be the wrong way round.
func runHooksUninstall(args []string) error {
	only, err := hooksUninstallScope(hooksUninstallOnly)
	if err != nil {
		return err
	}
	termout.PrintLogo()
	targets, _, err := resolveHooksTargets(args, false)
	if err != nil {
		return err
	}
	plumbBin, err := installedPlumbBinary()
	if err != nil {
		return fmt.Errorf("resolving plumb binary path: %w", err)
	}

	report := newHookReport()
	for _, t := range targets {
		if only.name == "lane" && t.laneEntries == nil {
			// No lane guard here, and an event-scoped remover (omp's source file)
			// would otherwise take the client's own PreToolUse handler.
			continue
		}
		path, _, before, err := hookPlan(t, plumbBin, false)
		if err != nil {
			report.clientError(t, err)
			continue
		}
		before = only.states(before)
		removed, err := t.removeAt(path, only, plumbBin)
		if err != nil {
			report.clientError(t, err)
			continue
		}
		report.group(t, path, before, uninstallAction)
		if only.name == "context" {
			report.note(fmt.Sprintf("%s: the SessionStart hook stays (it also links the session); "+
				"set [context] hints = false or PLUMB_CONTEXT_HINTS=off to silence its hint.", t.name))
		}
		// Every handler plumb owns goes, including one an older plumb installed
		// on an event this version no longer writes. Saying so keeps the count
		// in the output honest when it exceeds the rows above.
		if extra := removed - installedCount(before); extra > 0 {
			report.note(fmt.Sprintf("%s: %d further plumb hook %s removed (installed by an earlier version).",
				t.name, extra, textfmt.Plural(extra, "entry", "entries")))
		}
	}
	report.render(nil, nil)
	return nil
}

// hookPlan resolves one client's config path, the entries this binary would
// write, and their current state on disk — the common preamble of both writers
// and of the status table.
//
// The opt-in context-hint entries are part of the plan when withContext asks
// for them or when any of them is already installed: present ones are kept
// fresh and reported, absent ones are neither written nor listed as missing.
func hookPlan(t hooksTarget, plumbBin string, withContext bool) (path string, entries []hookEntry, before []hookState, err error) {
	return hookPlanWith(t, plumbBin, withContext, false)
}

// hookPlanWith is hookPlan with the opt-in lane guard: part of the plan when
// withLane asks for it or when it is already installed, by the same rule as the
// context hints.
func hookPlanWith(t hooksTarget, plumbBin string, withContext, withLane bool) (path string, entries []hookEntry, before []hookState, err error) {
	path, err = t.pathFn()
	if err != nil {
		return "", nil, nil, fmt.Errorf("locating %s hooks config: %w", t.name, err)
	}
	entries = t.entries(plumbBin)
	for _, opt := range []struct {
		gen  func(string) []hookEntry
		want bool
	}{{t.contextEntries, withContext}, {t.laneEntries, withLane}} {
		extra, err := optionalHookEntries(t, path, plumbBin, opt.gen, opt.want)
		if err != nil {
			return "", nil, nil, err
		}
		entries = append(entries, extra...)
	}
	before, err = t.statesAt(path, entries, plumbBin)
	if err != nil {
		return "", nil, nil, err
	}
	return path, entries, before, nil
}

// optionalHookEntries returns an opt-in group's entries when it is wanted or
// already installed (present ones are kept fresh and reported; absent ones are
// neither written nor listed as missing), and nothing otherwise.
func optionalHookEntries(t hooksTarget, path, plumbBin string, gen func(string) []hookEntry, want bool) ([]hookEntry, error) {
	if gen == nil {
		return nil, nil
	}
	group := gen(plumbBin)
	if !want {
		states, err := t.statesAt(path, group, plumbBin)
		if err != nil {
			return nil, err
		}
		want = slices.ContainsFunc(states, func(s hookState) bool { return s.state != hookStateMissing })
	}
	if !want {
		return nil, nil
	}
	return group, nil
}

func installedCount(states []hookState) int {
	n := 0
	for _, s := range states {
		if s.state != hookStateMissing {
			n++
		}
	}
	return n
}

// Shared hook runtime — used by both clients' hidden run verbs.

// hookMailReport observes only the daemon's established live recipient. An
// unavailable or older daemon allows completion; offline mail is never a fallback.
func hookMailReport(sessionID, _ string) (mailReport, bool) {
	reply, ok := probeHookMailbox(sessionID, false)
	return reply.Report, ok
}

// hookWakeProbe is hookMailReport plus the one extra fact an adaptive wake
// window needs: how many OTHER live sessions share this session's workspace.
//
// Peer presence is what justifies holding a watcher open past the base window.
// Nobody outside this workspace can write to this mailbox uninvited, so a
// session with no peer has nothing to wait for and keeps the short window and
// its cost; only a workspace where a peer could actually send pays for the long
// one. Like the mail report, the answer is a COUNT: it names no peer and
// discloses nothing about one beyond existence.
//
// Kept separate from hookMailReport because Codex's hook shares that probe and
// has no adaptive window, and because mailReport's field set is a deliberate
// disclosure surface serialised by `plumb mail --json` — widening it here would
// change a published shape for a caller that never asked.
func hookWakeProbe(sessionID, cwd string) (mailReport, int, bool) {
	report, ok := hookMailReport(sessionID, cwd)
	if !ok {
		return report, 0, false
	}
	return report, hookPeerCount(report.Workspace, report.Session), true
}

// hookPeerCount counts the live sessions that can write to this workspace's
// mailbox without consent, other than self: those rooted at exactly this
// workspace, and those in another checkout of the same repository family — a
// worktree or a submodule, which mail this workspace as one project (#635).
// Path nesting alone does not count: a session on a parent or child root that is
// not the same project cannot reach this mailbox uninvited, and counting it would
// extend a watcher for nobody. Every failure reads as zero peers, which costs only
// the extension — the fail-open direction this whole path is built on.
func hookPeerCount(workspace, self string) int {
	if strings.TrimSpace(workspace) == "" {
		return 0
	}
	all, err := session.List()
	if err != nil {
		return 0
	}
	// Peers are counted inside the caller's own namespace only: a
	// session in another namespace cannot write to this mailbox, and counting it
	// would both extend the watcher for nobody and reveal that it exists.
	ns := ""
	for _, s := range all {
		if self != "" && s.Name == self {
			ns = s.Namespace
			break
		}
	}
	all = session.InNamespace(all, ns)
	root := filepath.Clean(workspace)
	n := 0
	for _, s := range all {
		if s.Folder == "" || (self != "" && s.Name == self) {
			continue
		}
		if filepath.Clean(s.Folder) == root || paths.SameProject(root, s.Folder) {
			n++
		}
	}
	return n
}

// sessionLinkageSentence states the conversation id as a fact and names the
// parameter that records it. The phrasing is deliberate: context injected by a
// hook should read as a factual statement rather than an out-of-band
// instruction, which a client may surface to the user instead of acting on.
func sessionLinkageSentence(id, subject string) string {
	quoted := strconv.Quote(id)
	return fmt.Sprintf(
		"Plumb session linkage: this %s has id %s. The plumb session_start tool records it via its "+
			"session_id parameter, which is what lets plumb mail address this session: session_start({session_id: %s}).",
		subject, quoted, quoted)
}
