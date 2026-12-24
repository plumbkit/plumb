package cli

import (
	"errors"
	"fmt"
	"slices"

	"github.com/spf13/cobra"

	"github.com/plumbkit/plumb/internal/clientsetup"
	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/render"
	"github.com/plumbkit/plumb/internal/termout"
	"github.com/plumbkit/plumb/internal/tui"
)

// The reporting half of `plumb hooks`: one grouped table shared by the status
// command and both writers, so a hook reads the same way whether you are
// looking at it, installing it, or taking it away. It follows `plumb skills`'s
// layout — a block per client, the client's config path on the block's first
// row, and the per-item outcome in the status cell.

// runHooksStatus renders the read-only per-client, per-hook table. A client
// that does not register plumb is shown as "unregistered" with the fix on its
// own rows, rather than as a pile of missing hooks whose reason the reader has
// to guess.
func runHooksStatus(cmd *cobra.Command) error {
	plumbBin, err := installedPlumbBinary()
	if err != nil {
		return fmt.Errorf("resolving plumb binary path: %w", err)
	}

	report := newHookReport()
	for _, t := range hooksTargets() {
		path, _, states, err := hookPlan(t, plumbBin, false)
		if err != nil {
			report.clientError(t, err)
			continue
		}
		if !clientsetup.RegisteredIn(t.setup) {
			report.unregistered(t, path)
			continue
		}
		report.group(t, path, states, statusAction)
		if note := identityHookSkewNote(t, states, probeDaemonIdentity); note != "" {
			report.note(note)
		}
		if note := contextHintStatusNote(t, states, configHintsOn); note != "" {
			report.note(note)
		}
	}
	report.render(nil, cmd)
	return nil
}

// configHintsOn reads [context] hints from the global config; an unreadable
// config reads as off, so a hint never rides a config plumb could not read.
func configHintsOn() bool {
	cfg, err := config.Load()
	return err == nil && cfg.Context.Hints
}

// contextHintStatusNote says where a client's context hints stand: not
// installed, installed but off, or on. It is one line, not table rows, because
// handlers a user left out with --no-context are not a missing hook.
func contextHintStatusNote(t hooksTarget, states []hookState, configOn func() bool) string {
	if t.contextEntries == nil {
		return ""
	}
	installed := slices.ContainsFunc(states, func(s hookState) bool {
		return slices.Contains(contextHintEvents, s.entry.event) && s.state != hookStateMissing
	})
	switch {
	case !installed:
		return fmt.Sprintf("%s — context hints: not installed. `plumb hooks install %s` adds them.", t.name, t.use)
	case contextHintsEnabled(configOn):
		return t.name + " — context hints: on."
	default:
		return t.name + " — context hints: installed, off. Turn on with [context] hints = true or PLUMB_CONTEXT_HINTS=on."
	}
}

// identityHookSkewNote explains an identity hook that is stamping nothing, or
// stamping a key some client strips: absent while plumb's other hooks are
// present, installed against a daemon that predates the argument channel, or
// against one that does not list plumb_agent. Without it the table reports a
// bare "missing" or a confident "installed" while every subagent write is
// refused, and the reader has no way to connect the two.
func identityHookSkewNote(t hooksTarget, states []hookState, probe func() (identityProbeRecord, error)) string {
	if t.use != claudeCodeHooksTarget.use {
		return ""
	}
	installed, others := false, false
	for _, s := range states {
		if s.state == hookStateMissing {
			continue
		}
		if s.entry.event == "PreToolUse" {
			installed = true
			continue
		}
		others = true
	}
	if !installed {
		// Plumb is set up on this client, but identity specifically is off.
		// Hooks are installed once and never re-validated, so an install that
		// predates the third hook stays here indefinitely. A bare "missing" row
		// reads like one absent convenience among three; it is the state where
		// identity is not degraded but entirely gone. "present" rather than
		// "installed" because others counts a stale entry too — in the
		// two-binary case the rows read stale/stale/missing, and a note saying
		// "installed" would contradict the table above it. The daemon is
		// healthy here so no case below fires, and the fact lives in the config
		// rather than the daemon — hence no probe.
		if others {
			return "Claude Code — the identity hook is missing while plumb's other hooks are present: nothing stamps a per-agent identity, so agents sharing one connection share one session and their writes are refused. Run `plumb hooks install claude-code`."
		}
		return ""
	}
	if probe == nil {
		return ""
	}
	rec, err := probe()
	version := rec.DaemonVersion
	switch {
	case errors.Is(err, errDaemonNotRunning):
		return "Claude Code — the identity hook is installed but no daemon is running; stamping starts by itself once one is (the next plumb serve starts it)."
	case errors.Is(err, errDaemonVersionUnknown):
		return fmt.Sprintf("Claude Code — the identity hook stamps nothing right now: the running daemon predates the identity channel (needs %s or later). Run `plumb restart`.", identityChannelMinVersion)
	case err != nil:
		// Neither of the above was OBSERVED. Say what happened and stop
		// there: a permission error on the socket and a wedged listener both
		// land here, and naming either remedy would send the reader to fix
		// something that is not broken.
		return fmt.Sprintf("Claude Code — the identity hook is installed, but plumb could not ask the daemon whether it accepts the identity channel: %v. Stamping is off until it can.", err)
	case !daemonVersionAcceptsStamp(version):
		return fmt.Sprintf("Claude Code — the identity hook stamps nothing right now: the running daemon is %s, and the identity channel needs %s or later. Run `plumb restart`.", version, identityChannelMinVersion)
	case !rec.DeclaredKey && !rec.uncertain:
		// The daemon answered identity-keys (or refused it as unknown, which
		// every 0.19.1–0.20.3 daemon does) without plumb_agent, so the hook
		// falls back to the reverse-DNS key. Claude Code forwards it, but
		// Claude desktop's connector forwards only declared arguments and drops
		// it, so desktop sessions share one identity. An uncertain answer — the
		// identity-keys dial failed on I/O — observed no such thing, so it says
		// nothing rather than guess.
		return fmt.Sprintf("Claude Code — the running daemon (%s) does not list %s among the identity keys it accepts, so the identity hook stamps a key Claude desktop's connector will strip. Upgrade plumb if needed and run `plumb restart`.", version, mcp.ArgLogicalAgentDeclaredKey)
	}
	return ""
}

// hookAction maps a hook's state before an operation to the word that goes in
// the status cell, plus the detail that replaces the config path on that row.
type hookAction func(hookState) (status, detail string)

// statusAction reports the state as it is.
func statusAction(s hookState) (string, string) { return s.state, s.detail }

// installAction says what the install did, read from the state BEFORE the
// write — "installed", "updated" and "current" describe an action, where
// restating the end state three times would not.
func installAction(s hookState) (string, string) {
	switch s.state {
	case hookStateMissing:
		return "installed", ""
	case hookStateStale:
		return "updated", s.detail
	default:
		return "current", ""
	}
}

// uninstallAction says what the removal did.
func uninstallAction(s hookState) (string, string) {
	if s.state == hookStateMissing {
		return "not installed", ""
	}
	return "uninstalled", s.detail
}

// hookReport accumulates the grouped table and the notes printed under it.
type hookReport struct {
	table *render.GroupedTable
	notes []string
	rows  int
}

func newHookReport() *hookReport {
	tui.RebuildStyles()
	return &hookReport{
		table: render.NewGroupedTable(tui.SepStyle, tui.HintStyle, "Client", "Hook", "Status", "Config"),
	}
}

// group appends one client's block: a row per hook, the client name and config
// path carried only on the first row so the block reads as one unit.
func (r *hookReport) group(t hooksTarget, path string, states []hookState, action hookAction) {
	r.table.NextGroup()
	for i, s := range states {
		name, shown := t.name, render.ContractPath(path)
		if i > 0 {
			name, shown = "", ""
		}
		status, detail := action(s)
		if detail != "" {
			shown = detail
		}
		r.table.Row(name, s.entry.label, termout.StatusStyle(status).Render(status), shown)
		r.rows++
	}
}

// unregistered is the block for a client plumb is not registered in: the reason
// hooks are skipped, and the command that fixes it.
func (r *hookReport) unregistered(t hooksTarget, path string) {
	r.table.NextGroup()
	r.table.Row(t.name, "—", termout.StatusStyle("unregistered").Render("unregistered"), render.ContractPath(path))
	r.table.Row("", "", "", "hooks need plumb registered, run:")
	r.table.Row("", "", "", "`plumb setup "+t.setup.Use+"`")
	r.rows++
}

// clientError keeps a failure visible without failing the whole run: one
// client's unreadable config must not hide the others' state.
func (r *hookReport) clientError(t hooksTarget, err error) {
	r.table.NextGroup()
	r.table.Row(t.name, "—", termout.StatusStyle("error").Render("error"), err.Error())
	r.rows++
}

func (r *hookReport) note(lines ...string) {
	r.notes = append(r.notes, lines...)
}

// render prints the table, then any notes, then the clients skipped in a sweep.
// verbsOf, when set, adds that command's subcommands under the table — bare `plumb hooks` is
// read-only, so the two commands that change anything are worth naming where
// the reader is already looking, rather than only in --help.
func (r *hookReport) render(skips []string, verbsOf *cobra.Command) {
	if r.rows == 0 {
		termout.Println("No hook-capable clients to report on.")
		return
	}
	termout.Println(r.table.Render())
	if verbsOf != nil {
		printHookVerbs(verbsOf)
	}
	if len(r.notes) > 0 {
		termout.Println()
		termout.Println(tui.HintStyle.Render("● Notes"))
		termout.Println()
		for _, n := range dedupeStrings(r.notes) {
			termout.Printf("  %s %s\n", tui.SepStyle.Render("┊"), tui.MutedStyle.Render(n))
		}
	}
	if len(skips) > 0 {
		termout.Println()
		for _, s := range skips {
			termout.Println(tui.MutedStyle.Render(s))
		}
	}
}

// printHookVerbs lists the two writers under the read-only table, in the same
// shape `--help` uses — heading, bold name, muted description — with the text
// taken from the cobra commands themselves so the two can never drift apart.
// Bare `plumb hooks` changes nothing, so the commands that do are worth naming
// where the reader is already looking.
func printHookVerbs(cmd *cobra.Command) {
	if cmd == nil {
		return
	}
	// The command comes from cobra rather than the package vars: naming those
	// here would close an initialisation cycle (the command's RunE reaches this
	// function), and walking the real command tree also means a verb added later
	// appears without anyone remembering to list it twice.
	verbs := make([]*cobra.Command, 0, len(cmd.Commands()))
	width := 0
	for _, c := range cmd.Commands() {
		if c.Hidden || !c.IsAvailableCommand() {
			continue
		}
		verbs = append(verbs, c)
		if n := len(c.Name()); n > width {
			width = n
		}
	}
	if len(verbs) == 0 {
		return
	}
	termout.Println()
	termout.Println(tui.ItemStyle.Render("Available Commands:"))
	for _, c := range verbs {
		name := fmt.Sprintf("  %-*s", width+2, c.Name())
		termout.Printf("%s%s\n", tui.HintStyle.Bold(true).Render(name), tui.MutedStyle.Render(c.Short))
	}
	termout.Println()
	termout.Printf("%s\n", tui.MutedStyle.Render(fmt.Sprintf("Use \"%s [command] --help\" for more information about a command.", cmd.CommandPath())))
}

// dedupeStrings keeps the first occurrence of each line. Two clients installed
// in one sweep can carry the same note, and printing it twice would read as a
// bug rather than as emphasis.
func dedupeStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}
