package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/plumbkit/plumb/internal/clientsetup"
)

// This file is `plumb hooks`'s client registry — the lifecycle-hook counterpart
// of internal/clientsetup/clients.go's clientsetup.Target. A client differs only in where its hook
// config lives, which handlers plumb wants installed there, and how a handler
// plumb wrote is recognised again afterwards; the merge, the removal and the
// status classification are shared, so supporting another client is a registry
// row rather than a new code path.
//
// Both supported clients happen to share one container shape:
//
//	{"hooks": {"<Event>": [ {"hooks": [ <handler>, … ]} ]}}
//
// Claude Code's settings.json carries much else besides and Codex's hooks.json
// is a file of its own, but the sub-tree plumb touches is identical — and every
// writer here edits ONLY the handlers it owns inside it. A user's own hooks, on
// the same events, in the same file, survive an install, a refresh and an
// uninstall untouched. That is the property that made this a design task rather
// than a file write, and it is what every test in hooks_clients_test.go pins.

const (
	hookStateInstalled = "installed"
	hookStateMissing   = "missing"
	hookStateStale     = "stale"
)

// The hidden verbs the installed hooks run. They double as the ownership
// marker: see plumbHookCommand.
const (
	claudeHookVerb = "hooks run-claude"
	codexHookVerb  = "hooks run-codex"
	qwenHookVerb   = "hooks run-qwen"
)

// ownershipTest decides whether one handler on one event is plumb's. The event
// is part of the question, not context: a hook plumb has never installed on
// that event cannot be plumb's, however its command reads — and this predicate
// is what an uninstall deletes by.
type ownershipTest func(event string, handler map[string]any) bool

// hookEntry is one handler plumb wants installed for a client: the event in
// that client's own vocabulary, a short label for the status table, the
// rendered handler object, and the matcher its group carries ("" for a bare
// group, which is what every event but PreToolUse gets).
type hookEntry struct {
	event   string
	label   string
	matcher string
	handler map[string]any
	// owner, when set, replaces the target's ownership test for this entry. The
	// lane guard needs it: it shares PreToolUse with the identity stamp, and
	// upsertHook treats a second plumb handler on an event as a duplicate to
	// delete, so each must recognise only its own handler (hooks_lane_install.go).
	owner ownershipTest
}

// newHookGroup renders the group plumb writes for an entry: bare when the
// entry has no matcher — byte-identical to what earlier plumbs wrote, so a
// re-run over an old install stays a no-op — and {"matcher", "hooks"} otherwise.
func newHookGroup(e hookEntry) map[string]any {
	group := map[string]any{"hooks": []any{e.handler}}
	if e.matcher != "" {
		group["matcher"] = e.matcher
	}
	return group
}

// hooksTarget describes one `plumb hooks <verb> [client]` row.
//
// setup names the MCP registration these hooks depend on: hooks install only
// where plumb is registered, because session linkage is context with no
// receiver and a mailbox probe could only point the agent at a tool surface its
// client cannot reach. ours is the ownership test — the one thing an uninstall
// must get exactly right.
type hooksTarget struct {
	use     string
	name    string
	setup   clientsetup.Target
	pathFn  func() (string, error)
	entries func(plumbBin string) []hookEntry
	// contextEntries are the context-hint handlers: written by `install` unless
	// --no-context, kept fresh while present. nil when the client has none.
	contextEntries func(plumbBin string) []hookEntry
	// laneEntries are the opt-in lane guard (`install --lane`), kept fresh
	// while present. nil when the client has none.
	laneEntries func(plumbBin string) []hookEntry
	ours        ownershipTest
	// source, when set, replaces the shared JSON container below: the client
	// loads its hooks as one plumb-owned source file, generated whole from the
	// events installed (omp's extension module, hooks_omp.go). ours is unused
	// then — the file's own marker decides ownership.
	source func(plumbBin string, events []string) string
	notes  []string
}

// statesAt classifies entries against the client's hook config on disk.
func (t hooksTarget) statesAt(path string, entries []hookEntry, plumbBin string) ([]hookState, error) {
	if t.source != nil {
		return sourceHookStates(t, path, entries, plumbBin)
	}
	return hookStatesAt(path, entries, t.ours)
}

// installAt writes entries into the client's hook config, reporting a change.
func (t hooksTarget) installAt(path string, entries []hookEntry, plumbBin string) (bool, error) {
	if t.source != nil {
		return installHookSource(t, path, entries, plumbBin)
	}
	return installHooksAt(path, entries, t.ours)
}

// removeAt takes plumb's handlers within scope out of the client's hook config
// and reports how many went.
func (t hooksTarget) removeAt(path string, scope uninstallScope, plumbBin string) (int, error) {
	if t.source != nil {
		return removeHookSource(t, path, scope.events, plumbBin)
	}
	return removeHooksAt(path, scope.ownership(t.allOwned()))
}

// hooksTargets is the display order for every command that walks clients. It is
// a function rather than a package var so it cannot depend on the
// initialisation order of the clientsetup.Target vars it embeds.
func hooksTargets() []hooksTarget {
	return []hooksTarget{claudeCodeHooksTarget, codexHooksTarget, qwenHooksTarget, ompHooksTarget}
}

var claudeCodeHooksTarget = hooksTarget{
	use:            "claude-code",
	name:           "Claude Code",
	setup:          clientsetup.ClaudeCode,
	pathFn:         claudeSettingsPath,
	entries:        claudeHookEntries,
	contextEntries: claudeContextHookEntries,
	laneEntries:    claudeLaneHookEntries,
	ours:           claudeHookOwned,
	notes: []string{
		"Claude Code — settings.json hot-reloads, so sessions already running pick these up without a restart.",
		"Claude Code — the Stop hook stays silent, and costs nothing, unless `plumb mail` reports unread peer messages.",
		"Claude Code — the PreToolUse hook stamps a per-agent identity onto every plumb call, so subagents sharing this connection get their own workspace pin and trackers; set PLUMB_IDENTITY_HOOK=off to disable it.",
	},
}

var codexHooksTarget = hooksTarget{
	use:            "codex",
	name:           "Codex",
	setup:          clientsetup.Codex,
	pathFn:         codexHooksPath,
	entries:        codexHookEntries,
	contextEntries: codexContextHookEntries,
	ours:           codexHookOwned,
	notes: []string{
		"Codex — run /hooks in Codex to review and trust the plumb command hooks (four; two with --no-context).",
		"Codex — the Stop hook checks only as a turn ends; Codex cannot wake an already-idle session.",
	},
}

// findHooksTarget resolves a command-line client name against the registry.
func findHooksTarget(name string) (hooksTarget, bool) {
	for _, t := range hooksTargets() {
		if strings.EqualFold(t.use, name) || strings.EqualFold(t.name, name) {
			return t, true
		}
	}
	return hooksTarget{}, false
}

func hooksClientNames() string {
	names := make([]string, 0, len(hooksTargets()))
	for _, t := range hooksTargets() {
		names = append(names, t.use)
	}
	return strings.Join(names, ", ")
}

// claudeSettingsPath returns the user-scoped Claude Code settings file. Hooks
// live in ~/.claude/settings.json, while the MCP registration lives in
// ~/.claude.json (claudeCodeConfigPath): two files, two purposes, and an
// installer that confused them would write hooks the client never reads.
func claudeSettingsPath() (string, error) {
	return clientsetup.HomeConfigPath(".claude", "settings.json")
}

// codexHooksPath follows CodexConfigPath's CODEX_HOME precedence, but hooks
// have their own JSON file so one representation per config layer remains
// possible.
func codexHooksPath() (string, error) {
	if home := os.Getenv("CODEX_HOME"); home != "" {
		return filepath.Join(home, "hooks.json"), nil
	}
	return clientsetup.HomeConfigPath(".codex", "hooks.json")
}

// plumbHookCommand renders the command a hook handler runs.
//
// The command string is also the ownership marker, deliberately: it is stable
// across binary paths and upgrades (the verb never moves), it needs no key of
// plumb's own invention inside a schema plumb does not own, and it cannot be
// confused with a user's hook that happens to carry a familiar label. The
// binary is quoted because these command lines are handed to a shell.
func plumbHookCommand(plumbBin, verb string) string {
	return strconv.Quote(plumbBin) + " " + verb
}

// legacyClaudeHookScripts are the two hand-written shell scripts plumb's own
// documentation told users to create before this command existed
// (skills/plumb-chat/references/idle-agent-wake-hook.md). Their settings.json
// entries count as plumb's, so an install REPLACES them in place — leaving one
// pair of hooks rather than two that both fire — and an uninstall clears them.
// Only the settings entry is touched: the .sh files on disk are the user's and
// are never removed.
//
// The match is deliberately narrow, in two ways, because this predicate also
// decides what an UNINSTALL deletes. It is basename EQUALITY on the command's
// own executable, not a substring of the whole command line: a user's
// `wrap-plumb-mail-wake.sh`, or a command that merely mentions the script in an
// argument, is not plumb's. And it applies only on the events the recipe ever
// used, so a hook the user hung on PreToolUse is out of scope whatever it is
// called. Removing a hook plumb never installed is the one failure this whole
// command must not have.
var legacyClaudeHookScripts = []string{"plumb-session-link.sh", "plumb-mail-wake.sh"}

// legacyClaudeHookEvents are the events the documented recipe installed on.
var legacyClaudeHookEvents = []string{"SessionStart", "Stop"}

func claudeHookOwned(event string, h map[string]any) bool {
	cmd, _ := h["command"].(string)
	if runsPlumbVerb(cmd, claudeHookVerb) {
		return true
	}
	if !slices.Contains(legacyClaudeHookEvents, event) {
		return false
	}
	return slices.Contains(legacyClaudeHookScripts, filepath.Base(commandExecutable(cmd)))
}

// codexHookOwned matches the command first and the statusMessage second: the
// first Codex installer marked its entries by status line, so hooks it wrote
// are still recognised — and therefore refreshed and removable — by this one.
func codexHookOwned(event string, h map[string]any) bool {
	if cmd, _ := h["command"].(string); runsPlumbVerb(cmd, codexHookVerb) {
		return true
	}
	// The status line is a marker only on the events plumb installs on — the same
	// scoping the Claude predicate needs, and for the same reason: a user's own
	// handler that happens to carry this label, on an event plumb has never
	// touched, is not plumb's to delete.
	if !slices.Contains(codexHookEvents, event) {
		return false
	}
	switch h["statusMessage"] {
	case codexSessionHookStatus, codexMailboxHookStatus:
		return true
	}
	return false
}

// codexHookEvents are the events plumb installs Codex hooks on.
var codexHookEvents = []string{"SessionStart", "Stop"}

// plumbShapedGroup reports whether a hook group is one plumb wrote: a bare
// {"hooks": […]} and nothing else, or {"matcher", "hooks"} carrying exactly
// the matcher plumb writes on that event. A group carrying anything more — a
// different matcher, a note of the user's own — is theirs even when plumb's
// handler is the only thing inside it, so emptying it must not take the group
// with it.
func plumbShapedGroup(event string, group map[string]any) bool {
	switch len(group) {
	case 1:
		return true
	case 2:
		matcher, _ := group["matcher"].(string)
		return matcher != "" && (matcher == plumbWrittenMatcher(event) ||
			event == laneHookEvent && matcher == laneHookMatcher)
	}
	return false
}

// plumbWrittenMatcher is the matcher plumb's own group carries on an event, or
// "" where plumb writes bare groups. Kept as a table rather than derived from
// a target's entries so the removal path needs no binary path to answer it.
func plumbWrittenMatcher(event string) string {
	if event == "PreToolUse" {
		return claudeIdentityMatcher
	}
	return ""
}

// runsPlumbVerb reports whether cmd invokes one of plumb's own hook verbs. The
// verb has to follow the executable rather than appear anywhere in the line, so
// a user's command that merely mentions it — in an argument, a comment, a path —
// is not mistaken for plumb's.
func runsPlumbVerb(cmd, verb string) bool {
	return strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(cmd), commandExecutableToken(cmd))), verb)
}

// commandExecutable returns the executable a hook command line runs, unquoted.
func commandExecutable(cmd string) string {
	token := commandExecutableToken(cmd)
	if unquoted, err := strconv.Unquote(token); err == nil {
		return unquoted
	}
	return token
}

// commandExecutableToken returns the first token of a hook command line, keeping
// a double-quoted path (which plumb writes, since these lines reach a shell)
// intact rather than splitting it on the spaces inside the quotes.
func commandExecutableToken(cmd string) string {
	cmd = strings.TrimSpace(cmd)
	if strings.HasPrefix(cmd, `"`) {
		if end := strings.Index(cmd[1:], `"`); end >= 0 {
			return cmd[:end+2]
		}
		return cmd
	}
	if i := strings.IndexAny(cmd, " \t"); i >= 0 {
		return cmd[:i]
	}
	return cmd
}

// readHookConfig reads a client's hook config. An absent file is an empty
// config (isNew), and an unparseable one is an error: plumb will not overwrite
// JSON it cannot read back.
func readHookConfig(path string) (cfg map[string]any, isNew bool, err error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: path comes from the client registry, not from input
	if os.IsNotExist(err) {
		return map[string]any{}, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("reading %s: %w", path, err)
	}
	cfg = map[string]any{}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &cfg); err != nil {
			return nil, false, fmt.Errorf("parsing %s as JSON: %w — will not overwrite", path, err)
		}
	}
	return cfg, false, nil
}

// hookMap returns cfg's "hooks" object, or a fresh one. A "hooks" key that is
// not an object is an error rather than something to replace: plumb did not
// write it, so plumb does not get to redefine it.
func hookMap(cfg map[string]any) (map[string]any, error) {
	if existing, ok := cfg["hooks"]; ok {
		hooks, ok := existing.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("hooks must be an object, got %T", existing)
		}
		return hooks, nil
	}
	return map[string]any{}, nil
}

// installHooksAt merges entries into path, returning whether anything changed.
// Re-running is a no-op once the file matches, which is what makes this safe to
// call from `plumb setup` flows and from a shell loop alike.
func installHooksAt(path string, entries []hookEntry, ours ownershipTest) (bool, error) {
	cfg, isNew, err := readHookConfig(path)
	if err != nil {
		return false, err
	}
	hooks, err := hookMap(cfg)
	if err != nil {
		return false, fmt.Errorf("reading %s: %w", path, err)
	}

	changed := false
	for _, e := range entries {
		did, err := upsertHook(hooks, e, ours)
		if err != nil {
			return false, fmt.Errorf("%s: %w", path, err)
		}
		changed = changed || did
	}
	if !changed {
		return false, nil
	}

	cfg["hooks"] = hooks
	if isNew {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return false, fmt.Errorf("creating %s: %w", filepath.Dir(path), err)
		}
	} else if err := clientsetup.BackupFile(path); err != nil {
		return false, fmt.Errorf("backing up %s: %w", path, err)
	}
	if err := clientsetup.WriteJSON(path, cfg); err != nil {
		return false, fmt.Errorf("writing %s: %w", path, err)
	}
	return true, nil
}

// upsertHook installs one entry into the hooks map in memory.
//
// An existing plumb handler on that event is REPLACED where it stands: that is
// how a re-run refreshes the binary path after an upgrade, and how a legacy
// script entry migrates to the built-in verb without the user's other handlers
// changing position. An event whose value is not an array of groups is refused
// rather than overwritten — a shape plumb cannot have written is a shape plumb
// must not silently redefine.
func upsertHook(hooks map[string]any, e hookEntry, ours ownershipTest) (bool, error) {
	ours = e.ownedBy(ours)
	existing, ok := hooks[e.event]
	if !ok {
		hooks[e.event] = []any{newHookGroup(e)}
		return true, nil
	}
	groups, ok := existing.([]any)
	if !ok {
		return false, fmt.Errorf("%s must be an array of hook groups, got %T — refusing to change it", e.event, existing)
	}

	changed, seen := false, false
	keptGroups := make([]any, 0, len(groups))
	for _, groupAny := range groups {
		group, isGroup := groupAny.(map[string]any)
		if !isGroup {
			keptGroups = append(keptGroups, groupAny)
			continue
		}
		handlers, hasHandlers := group["hooks"].([]any)
		if !hasHandlers {
			keptGroups = append(keptGroups, groupAny)
			continue
		}
		kept := make([]any, 0, len(handlers))
		took := 0
		for _, handlerAny := range handlers {
			handler, isHandler := handlerAny.(map[string]any)
			if !isHandler || !ours(e.event, handler) {
				kept = append(kept, handlerAny)
				continue
			}
			if seen {
				// A SECOND plumb handler on one event is a duplicate, whatever
				// it currently runs: refreshing it in place would leave two
				// handlers that both fire — on SessionStart, the linkage
				// sentence would enter the agent's context twice — while the
				// status table reported one clean install. Duplicates go.
				changed, took = true, took+1
				continue
			}
			seen = true
			if reflect.DeepEqual(handler, e.handler) {
				kept = append(kept, handlerAny)
				continue
			}
			kept = append(kept, e.handler)
			changed = true
		}
		// Same rule as the removal path: a group goes only when THIS write
		// emptied it and it was plumb's own. A bare empty group the user already
		// had is not residue of ours to tidy away.
		if took > 0 && len(kept) == 0 && plumbShapedGroup(e.event, group) {
			continue
		}
		group["hooks"] = kept
		keptGroups = append(keptGroups, group)
	}
	if !seen {
		keptGroups = append(keptGroups, newHookGroup(e))
		changed = true
	}
	hooks[e.event] = keptGroups
	return changed, nil
}

// removeHooksAt takes plumb's handlers back out of path and reports how many
// went. It removes every handler ours matches on every event — including one
// left behind by an older plumb that installed a hook this version no longer
// writes — so an uninstall cannot leave orphans pointing at a binary that is
// about to stop being registered.
//
// Structure is dropped only where plumb emptied it. A group loses its place
// only if a handler was removed FROM IT and nothing is left; an event key goes
// only if a handler was removed from that event and no group survives; and the
// file itself is removed only when the whole config was plumb's hooks and
// nothing else. A user's empty matcher group — which Claude Code's own /hooks
// editor leaves behind — is structure plumb never wrote, and mistaking it for
// residue is how an uninstall eats a settings file.
func removeHooksAt(path string, ours ownershipTest) (int, error) {
	cfg, isNew, err := readHookConfig(path)
	if err != nil || isNew {
		return 0, err
	}
	hooks, ok := cfg["hooks"].(map[string]any)
	if !ok {
		return 0, nil
	}

	removed := 0
	for event, value := range hooks {
		groups, ok := value.([]any)
		if !ok {
			continue
		}
		keptGroups, n := groupsWithout(event, groups, ours)
		removed += n
		if n > 0 && len(keptGroups) == 0 {
			delete(hooks, event)
			continue
		}
		hooks[event] = keptGroups
	}
	if removed == 0 {
		return 0, nil
	}

	if len(hooks) == 0 {
		delete(cfg, "hooks")
	} else {
		cfg["hooks"] = hooks
	}
	if err := clientsetup.BackupFile(path); err != nil {
		return 0, fmt.Errorf("backing up %s: %w", path, err)
	}
	// A config left holding nothing at all was a file plumb created for its own
	// hooks (Codex's hooks.json is the clear case): removing it restores the
	// pre-plumb shape rather than leaving an empty object behind — the same call
	// `plumb setup --uninstall` makes about a server map it emptied. The backup
	// above means the removal is still recoverable. Reachable only when every
	// event and group in the file was plumb's, since the guards above keep
	// everything else in place.
	if len(cfg) == 0 {
		if err := os.Remove(path); err != nil {
			return 0, fmt.Errorf("removing %s: %w", path, err)
		}
		return removed, nil
	}
	if err := clientsetup.WriteJSON(path, cfg); err != nil {
		return 0, fmt.Errorf("writing %s: %w", path, err)
	}
	return removed, nil
}

// groupsWithout filters one event's hook groups, returning the groups to keep
// and how many handlers went. A group is dropped only when a handler was
// removed from IT and nothing remains — an already-empty group is the user's
// structure, not plumb's residue. Anything this cannot read as a group — a
// shape plumb did not write — is kept exactly as it is.
func groupsWithout(event string, groups []any, ours ownershipTest) ([]any, int) {
	removed := 0
	keptGroups := make([]any, 0, len(groups))
	for _, groupAny := range groups {
		group, isGroup := groupAny.(map[string]any)
		if !isGroup {
			keptGroups = append(keptGroups, groupAny)
			continue
		}
		handlers, hasHandlers := group["hooks"].([]any)
		if !hasHandlers {
			keptGroups = append(keptGroups, groupAny)
			continue
		}
		kept := make([]any, 0, len(handlers))
		took := 0
		for _, handlerAny := range handlers {
			if handler, isHandler := handlerAny.(map[string]any); isHandler && ours(event, handler) {
				removed++
				took++
				continue
			}
			kept = append(kept, handlerAny)
		}
		if took > 0 && len(kept) == 0 && plumbShapedGroup(event, group) {
			continue
		}
		group["hooks"] = kept
		keptGroups = append(keptGroups, group)
	}
	return keptGroups, removed
}
