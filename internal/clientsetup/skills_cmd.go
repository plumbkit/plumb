package clientsetup

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"

	"github.com/plumbkit/plumb/internal/render"
	"github.com/plumbkit/plumb/internal/termout"
	"github.com/plumbkit/plumb/internal/textfmt"
	"github.com/plumbkit/plumb/internal/tui"
)

// `plumb skills` is the whole skill surface, now that registration is
// config-only: a read-only status table on the bare command, and `sync` as the
// one writer. Keeping the writer off `plumb setup` means a config repair
// (`plumb setup --repair`) can never surprise a user by touching their skills
// directory, and a stale skill set has exactly one documented fix.

var skillsCmd = &cobra.Command{
	Use:   "skills",
	Short: "Show the status of plumb's embedded skills per client",
	Long: `Show, for every client with a verified skills directory (claude-code,
codex, junie, kimi-code, omp, qwen, zcode), whether each embedded skill is installed, missing, or stale
relative to the copy compiled into this binary. Read-only.

` + "`plumb skills sync [client]`" + ` installs or refreshes the skills: every
registered skill-capable client, or just the named one. A client whose config
does not register plumb is skipped — sync never writes skill files for a client
that does not use plumb. To replace an edited skill with the shipped copy, run
plumb skills sync --force <client>; it saves the edited file as a .bak first.`,
	Args: cobra.NoArgs,
	RunE: runSkillsStatus,
}

var skillsSyncCmd = &cobra.Command{
	Use:   "sync [client]",
	Short: "Install or refresh plumb's skills for registered clients",
	Long: `Install or refresh plumb's embedded skills in every skill-capable client
that registers plumb, or only in the named client. A skill plumb shipped
before is replaced in place — no backup — because its content hash is on
record (` + "`.plumb/skills-manifest.json`" + ` in the skills directory); a skill the
user has edited is left untouched, with the proposed content written to a
"<name>.plumb-new" file alongside it for review. Directory-level ".bak"
backups from a prior run whose content is provably plumb's own (a recorded
shipped hash) are cleaned up automatically; any others are left for manual
review. Naming a client that does not register plumb is an error — run ` +
		"`plumb setup <client>`" + ` first.

` + "`--force`" + ` replaces an edited skill with the shipped copy instead of
proposing it: the edited SKILL.md is first saved beside it as
SKILL.md.<timestamp>.bak, the skill's ".plumb-new" file is removed, and the row
reports "replaced" with the backup's path. A skill that needs no replacing is
handled as usual.

` + "`--check`" + ` reports every action sync would take — including which
backups would be cleaned up — without writing anything; with ` + "`--force`" + `
it previews the replacements.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		dryRun, _ := cmd.Flags().GetBool("check")
		forceConflicts, _ := cmd.Flags().GetBool("force")
		return runSkillsSync(dryRun, args, forceConflicts)
	},
}

func init() {
	skillsSyncCmd.Flags().Bool("check", false, "List drift without writing")
	skillsSyncCmd.Flags().Bool("force", false, "Replace edited skills with the shipped copy, saving the edited file as a .bak first")
	skillsCmd.AddCommand(skillsSyncCmd)
}

// tableWidth is the width a grouped table should fit: the terminal's, or 0 —
// natural column widths, no wrapping — when f is not a terminal, so piped and
// redirected output keeps one row per line for grep and awk.
func tableWidth(f *os.File) int {
	width, _, err := term.GetSize(f.Fd())
	if err != nil || width <= 0 {
		return 0
	}
	return width
}

// runSkillsStatus renders the per-client, per-skill freshness table. A
// skill-capable client that does not register plumb is shown as "unregistered"
// rather than as a pile of missing skills, so the user understands why sync
// would skip it — with the skip reason and its fix on their own rows under
// the skills directory, not one long parenthesised tail on the directory
// cell (the widest cell in the table, which stretched every dotted rule).
func runSkillsStatus(_ *cobra.Command, _ []string) error {
	tui.RebuildStyles()
	t := render.NewGroupedTable(tui.SepStyle, tui.HintStyle, "Client", "Skill", "Status", "Skills dir").MaxWidth(tableWidth(os.Stdout))
	for _, c := range SkillCapableClients() {
		t.NextGroup()
		dir, err := c.SkillsDirFn()
		if err != nil {
			t.Row(c.Name, "—", termout.StatusStyle("error").Render("error"), err.Error())
			continue
		}
		if !RegisteredIn(c) {
			t.Row(c.Name, "—", termout.StatusStyle("unregistered").Render("unregistered"), render.ContractPath(dir))
			t.Row("", "", "", "sync skips it, run:")
			t.Row("", "", "", "`plumb setup "+c.Use+"`")
			continue
		}
		for i, s := range Skills() {
			name, shown := c.Name, render.ContractPath(dir)
			if i > 0 {
				name, shown = "", ""
			}
			state := skillStateAt(dir, s.Name, s.Content, s.References)
			t.Row(name, s.Name, termout.StatusStyle(state).Render(state), shown)
		}
	}
	termout.Println(t.Render())
	return nil
}

// runSkillsSync installs or refreshes skills: the named client when an argument
// is given, otherwise every registered skill-capable client. The report is the
// same grouped table `plumb skills` shows — one group per client, so every
// skill row reads under the client it belongs to — with the action taken in
// the status cell, a ● Summary section collecting one ┊-guttered line per
// client, and a muted skip note per unregistered client in the sweep.
// Per-skill errors are rows with an error status, not fatal (see
// syncClientGroup) — a sync that partially failed still leaves every other
// skill correct.
func runSkillsSync(dryRun bool, args []string, forceOverride ...bool) error {
	forceConflicts := len(forceOverride) > 0 && forceOverride[0]
	tui.RebuildStyles()
	capable := SkillCapableClients()
	var targets []Target
	var skips []string
	if len(args) == 1 {
		target, ok := findSkillCapable(capable, args[0])
		if !ok {
			return fmt.Errorf("unknown client %q — skill-capable clients: %s", args[0], skillCapableNames(capable))
		}
		if !RegisteredIn(target) {
			return fmt.Errorf("plumb is not registered in %s — run `plumb setup %s` first, then re-run `plumb skills sync %s`",
				target.Name, target.Use, target.Use)
		}
		targets = []Target{target}
	} else {
		for _, c := range capable {
			if !RegisteredIn(c) {
				skips = append(skips, fmt.Sprintf("Skipping %s — plumb is not registered (`plumb setup %s`).", c.Name, c.Use))
				continue
			}
			targets = append(targets, c)
		}
	}

	if dryRun {
		termout.Println(tui.HintStyle.Render("● Check only — no changes will be written"))
		termout.Println()
	}

	t := render.NewGroupedTable(tui.SepStyle, tui.HintStyle, "Client", "Skill", "Status", "Skills dir").MaxWidth(tableWidth(os.Stdout))
	var summaries []string
	for _, target := range targets {
		syncClientGroup(t, &summaries, target, dryRun, forceConflicts)
	}
	termout.Println(t.Render())
	if len(summaries) > 0 {
		termout.Println()
		termout.Println(tui.HintStyle.Render("● Summary"))
		termout.Println()
		for _, s := range summaries {
			termout.Printf("  %s %s\n", tui.SepStyle.Render("┊"), s)
		}
	}
	if len(skips) > 0 {
		termout.Println()
	}
	for _, s := range skips {
		termout.Println(tui.MutedStyle.Render(s))
	}
	return nil
}

// syncClientGroup installs one client's skills and appends their grouped-table
// rows plus the client's summary line. The status cell carries the action
// taken — "current" for an unchanged skill, the summary line's vocabulary —
// and a failed install shows "error" with the reason in place of the dir:
// errors stay visible without failing the sync. A conflict (skill the user
// edited) shows the ".plumb-new" review file in place of the dir, so the
// table itself says where to look — no separate report needed. Backup
// cleanup is appended to the client's summary line rather than given its own
// row: it is not a per-skill outcome, and a table row with no matching skill
// name would look like a bug.
func syncClientGroup(t *render.GroupedTable, summaries *[]string, target Target, dryRun bool, forceOverride ...bool) {
	forceConflicts := len(forceOverride) > 0 && forceOverride[0]
	dir, results, cleanup := installSkillsFor(target, dryRun, forceConflicts)
	var tally skillSyncTally
	t.NextGroup()
	for i, r := range results {
		name, shown := target.Name, render.ContractPath(dir)
		if i > 0 {
			name, shown = "", ""
		}
		status := r.action
		switch {
		case r.err != nil:
			status = "error"
			shown = r.err.Error()
			tally.failed++
		case r.action == "unchanged":
			status = "current"
			tally.current++
		case r.action == "installed":
			if dryRun {
				status = "missing"
			}
			tally.installed++
		case strings.HasPrefix(r.action, skillActionReplaced):
			status, shown = replacedRow(r.action, dryRun)
			tally.replaced++
		case strings.HasPrefix(r.action, skillActionConflict):
			status = skillActionConflict
			word := "proposal updated"
			if strings.HasSuffix(r.action, conflictUnchangedSuffix) {
				word = "proposal unchanged"
			}
			shown = render.ContractPath(filepath.Join(dir, r.name+".plumb-new")) + "\n (differs from the shipped version — user-edited or predates the manifest — " + word + ", review and merge)\n Run plumb skills sync --force " + target.Use + " to replace it (edited file saved as .bak)."
			tally.conflict++
		default:
			if dryRun {
				status = "stale"
			}
			tally.updated++
		}
		t.Row(name, r.name, termout.StatusStyle(status).Render(status), shown)
	}
	*summaries = append(*summaries, skillSyncSummaryLine(target.Name, tally, cleanup, dryRun))
}

// replacedRow is the status and detail cells for a forced replacement: where
// the backup went, or under --check that one would be saved.
func replacedRow(action string, dryRun bool) (status, shown string) {
	if dryRun {
		return "would replace", "edited SKILL.md would be saved as a .bak first"
	}
	return skillActionReplaced, "backup: " + render.ContractPath(replacedBackup(action))
}

// findSkillCapable resolves a sync argument against the capable set by command
// name (the spelling the user knows from `plumb setup <client>`).
func findSkillCapable(capable []Target, name string) (Target, bool) {
	for _, c := range capable {
		if c.Use == name {
			return c, true
		}
	}
	return Target{}, false
}

func skillCapableNames(capable []Target) string {
	names := make([]string, 0, len(capable))
	for _, c := range capable {
		names = append(names, c.Use)
	}
	return strings.Join(names, ", ")
}

// skillSyncTally is one client's sync outcome, aggregated for the summary
// line runSkillsSync prints per client.
type skillSyncTally struct {
	installed, updated, replaced, current, failed, conflict int
}

// skillSyncSummaryLine renders one client's sync outcome as a single line,
// plus the cleanup pass's outcome when it did anything. It is printed
// UNCONDITIONALLY: a writer command that succeeds silently is
// indistinguishable from a broken one, so "no output" may only ever mean the
// command did not run — never that it no-opped.
func skillSyncSummaryLine(client string, t skillSyncTally, cleanup skillCleanupReport, dryRun bool) string {
	total := t.installed + t.updated + t.replaced + t.current + t.failed + t.conflict
	line := client + ": nothing to sync"
	switch {
	case total == 0:
		// line already set.
	case t.installed == 0 && t.updated == 0 && t.replaced == 0 && t.failed == 0 && t.conflict == 0:
		line = fmt.Sprintf("%s: %d %s current", client, t.current, textfmt.Plural(t.current, "skill", "skills"))
	default:
		parts := skillSyncParts(t, dryRun)
		line = fmt.Sprintf("%s: %d %s — %s", client, total, textfmt.Plural(total, "skill", "skills"), strings.Join(parts, ", "))
	}
	return line + skillCleanupSuffix(cleanup)
}

func skillSyncParts(t skillSyncTally, dryRun bool) []string {
	if dryRun {
		return skillSyncPartsDryRun(t)
	}
	return skillSyncPartsReal(t)
}

func skillSyncPartsDryRun(t skillSyncTally) []string {
	parts := make([]string, 0, 6)
	if t.installed > 0 {
		parts = append(parts, fmt.Sprintf("would install %d", t.installed))
	}
	if t.updated > 0 {
		parts = append(parts, fmt.Sprintf("would update %d", t.updated))
	}
	if t.replaced > 0 {
		parts = append(parts, fmt.Sprintf("would replace %d", t.replaced))
	}
	if t.current > 0 {
		parts = append(parts, fmt.Sprintf("%d current", t.current))
	}
	if t.conflict > 0 {
		parts = append(parts, fmt.Sprintf("%d needs review", t.conflict))
	}
	if t.failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", t.failed))
	}
	return parts
}

func skillSyncPartsReal(t skillSyncTally) []string {
	items := []struct {
		n    int
		word string
	}{
		{t.installed, "installed"},
		{t.updated, "updated"},
		{t.replaced, "replaced"},
		{t.current, "current"},
		{t.conflict, "needs review"},
		{t.failed, "failed"},
	}
	parts := make([]string, 0, 6)
	for _, p := range items {
		if p.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", p.n, p.word))
		}
	}
	return parts
}

// skillCleanupSuffix renders the backup-cleanup outcome as a trailing clause
// on the summary line, empty when there was nothing to report — so a run
// with no ".bak" litter reads exactly as it did before this pass existed.
func skillCleanupSuffix(cleanup skillCleanupReport) string {
	switch {
	case cleanup.err != nil:
		return fmt.Sprintf("; backup cleanup failed: %s", cleanup.err)
	case len(cleanup.removed) == 0 && len(cleanup.kept) == 0:
		return ""
	}
	var parts []string
	if n := len(cleanup.removed); n > 0 {
		parts = append(parts, fmt.Sprintf("%d shipped-hash %s removed", n, textfmt.Plural(n, "backup", "backups")))
	}
	if n := len(cleanup.kept); n > 0 {
		parts = append(parts, fmt.Sprintf("%d %s left for review (%s)", n, textfmt.Plural(n, "backup", "backups"), strings.Join(cleanup.kept, ", ")))
	}
	return "; " + strings.Join(parts, ", ")
}

// The three states a skill file can be in relative to the embedded copy. The
// strings double as the status table's cell text; a stale state may carry a
// provenance suffix (see skillStateAt), so code that classifies rather than
// prints must match the prefix, not the whole string.
const (
	skillStateInstalled = "installed"
	skillStateMissing   = "missing"
	skillStateStale     = "stale"
)

// skillStateAt classifies <dir>/<name>/SKILL.md against the embedded content.
// An unreadable file reports missing: sync's response to either is a write,
// which is where a genuine read error surfaces properly. The comparison
// strips plumb's provenance marker first, so a version bump alone (content
// identical) still reads "installed" — the marker is metadata, not content.
// A differing skill reports its provenance when there is any: "installed by
// <version>" when the marker records a strictly older plumb than the running
// binary, "unknown version / hand-edited" when there is no marker, and plain
// "stale" when the marker matches or exceeds the running version or cannot
// be parsed (see VersionOlder) — a marker at the running version means the
// content drifted after installation, which the version cannot explain.
//
// A skill's reference notes count towards its state: a current SKILL.md whose
// references/ note is missing or drifted reports stale, not installed. The
// alternative — grading on SKILL.md alone — would tell a user everything is
// current while the very file SKILL.md sends them to is absent, which is the
// failure the references embed exists to fix.
func skillStateAt(dir, name, content string, refs []embeddedFile) string {
	data, err := os.ReadFile(filepath.Join(dir, name, "SKILL.md"))
	switch {
	case err != nil:
		return skillStateMissing
	case stripSkillMarker(string(data)) == content && referencesCurrent(dir, name, refs):
		return skillStateInstalled
	default:
		marker, ok := skillMarkerVersion(string(data))
		switch {
		case !ok:
			return skillStateStale + " (unknown version / hand-edited)"
		case VersionOlder(marker, host.Version()):
			return fmt.Sprintf("%s (installed by %s)", skillStateStale, marker)
		default:
			return skillStateStale
		}
	}
}

// referencesCurrent reports whether every embedded reference note for skill
// name is present at <dir>/<name>/references/ with identical content. Reference
// notes carry no provenance marker, so the comparison is exact.
func referencesCurrent(dir, name string, refs []embeddedFile) bool {
	for _, ref := range refs {
		data, err := os.ReadFile(filepath.Join(dir, name, "references", ref.Name))
		if err != nil || string(data) != ref.Content {
			return false
		}
	}
	return true
}

// printSkillsDriftHint is the post-registration pointer printed by the named
// `plumb setup <client>` commands: when a skill-capable client's skills are
// missing or stale it names the fix, and when they are current it says nothing.
// Detection only — registering a client never writes skill files.
func printSkillsDriftHint(t Target) {
	if _, drifted := SkillsDrift(t); drifted {
		termout.Printf("\nSkills missing/outdated — run `plumb skills sync %s`.\n", t.Use)
	}
}

// SkillsDrift reports whether any of t's installed skills differ from the
// embedded source (missing or stale), along with the directory inspected. A
// client with no skill channel, or a skills directory that cannot be resolved,
// reports no drift — there is nothing `plumb skills sync` could do about it
// either.
func SkillsDrift(t Target) (dir string, drifted bool) {
	if t.SkillsDirFn == nil {
		return "", false
	}
	dir, err := t.SkillsDirFn()
	if err != nil {
		return "", false
	}
	for _, s := range Skills() {
		if skillStateAt(dir, s.Name, s.Content, s.References) != skillStateInstalled {
			return dir, true
		}
	}
	return dir, false
}

// SkillDriftCounts tallies the non-current skills in dir, for the doctor
// grade's message (SkillsDrift only answers whether there is anything to
// say). The stale states carry provenance suffixes, hence the prefix match.
func SkillDriftCounts(dir string) (missing, stale int) {
	for _, s := range Skills() {
		switch state := skillStateAt(dir, s.Name, s.Content, s.References); {
		case state == skillStateMissing:
			missing++
		case strings.HasPrefix(state, skillStateStale):
			stale++
		}
	}
	return missing, stale
}

// SkillStaleDetails lists one entry per stale skill in dir — the skill name
// plus its provenance suffix, e.g. "plumb-git (installed by 0.15.1)" — so the
// doctor detail carries the same source-version information as the status
// table. A plain "stale" state (marker at/above the running version) yields
// the bare name.
func SkillStaleDetails(dir string) []string {
	var out []string
	for _, s := range Skills() {
		state := skillStateAt(dir, s.Name, s.Content, s.References)
		if strings.HasPrefix(state, skillStateStale) {
			out = append(out, s.Name+strings.TrimPrefix(state, skillStateStale))
		}
	}
	return out
}

// RegisteredIn reports whether t's canonical user-scoped config registers
// plumb. The gate is user scope deliberately: skills are user-scoped files, so
// a project-scope registration (Claude Code's .mcp.json) must not count — sync
// would otherwise write into ~/.claude/skills on the strength of a project file
// the next machine will never see. An absent config is simply "not registered";
// InstalledFn (Kimi Code's data-dir detection) does not apply because there is
// no file to extract a registration from.
func RegisteredIn(t Target) bool {
	cfgPath, err := t.PathFn()
	if err != nil {
		return false
	}
	if _, err := os.Stat(cfgPath); err != nil {
		return false
	}
	return clientHasPlumb(t, cfgPath)
}
