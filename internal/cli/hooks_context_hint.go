package cli

// hooks_context_hint.go — the hook-process half of advisory context hints
// (PLAN-462 Slice B): lifting explicit selectors out of a prompt, and asking the
// daemon for a hint over the control socket.
//
// The prompt itself never leaves this process. Only the tokens a prompt names
// explicitly — a backticked selector, or a path-shaped token — are sent, at
// most maxContextHintSelectors of them, and the daemon re-checks every one
// against the caller's root. Every failure here is silence: no daemon, an older
// daemon, a slow one, a refusal. A hook never strands a turn and never adds a
// byte the agent did not need.

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/tools"
)

// contextHintHookBudget is the hook's whole wait, the daemon's own budget plus
// the round trip, well inside the 5 s hook timeout.
const contextHintHookBudget = contextHintBudget + 200*time.Millisecond

// promptSelectors lifts at most maxContextHintSelectors explicit selectors out
// of a prompt (tools.PromptSelectors, which context_for_task's prose discovery
// also reads a task with). A bare word is never a selector: "fix the cart
// total" names nothing.
func promptSelectors(prompt string) []string {
	return tools.PromptSelectors(prompt, maxContextHintSelectors)
}

// harnessBlocks are the tags a client wraps around text it, not a person,
// put into a user turn: a background task's completion notice, and a reminder
// the client appended. Both reach UserPromptSubmit as if they were a prompt.
var harnessBlocks = []string{"task-notification", "system-reminder"}

// turnKindNonHuman marks a UserPromptSubmit whose text is only harness blocks:
// nobody asked anything, so there is nothing to hint for.
const turnKindNonHuman = "non-human"

// promptTurn lifts selectors from what a person wrote in prompt, and names the
// turn non-human when nobody wrote anything. A background task's result quotes
// code names in backticks, and hinting from it puts the subagent's vocabulary
// in front of the parent as if the user had asked about it.
func promptTurn(prompt string) (selectors []string, kind string) {
	human := stripHarnessBlocks(prompt)
	if strings.TrimSpace(human) == "" && strings.TrimSpace(prompt) != "" {
		return nil, turnKindNonHuman
	}
	return promptSelectors(human), ""
}

// stripHarnessBlocks removes every harness block from s. Only a structural
// wrapper counts: its opener starts a line and its closer follows. A person
// who writes the tag inline ("why does <task-notification> show up?") or
// leaves it open is quoting it, and keeps their text.
func stripHarnessBlocks(s string) string {
	for _, tag := range harnessBlocks {
		open, end := "<"+tag+">", "</"+tag+">"
		from := 0
		for {
			i := strings.Index(s[from:], open)
			if i < 0 {
				break
			}
			i += from
			j := strings.Index(s[i:], end)
			if j < 0 {
				break
			}
			if !atLineStart(s, i) {
				from = i + len(open)
				continue
			}
			s = s[:i] + s[i+j+len(end):]
			from = i
		}
	}
	return s
}

// atLineStart reports whether only spaces and tabs precede s[i] on its line.
func atLineStart(s string, i int) bool {
	line := s[:i]
	if k := strings.LastIndexByte(line, '\n'); k >= 0 {
		line = line[k+1:]
	}
	return strings.TrimLeft(line, " \t") == ""
}

// claudeContextHintOutput is what Claude Code's hook prints for a context-hint
// event.
func claudeContextHintOutput(input claudeHookInput, ask func(contextHintRequest) string) string {
	return claudeShapedContextHintOutput(input, "claude-code", ask)
}

// claudeShapedContextHintOutput is the hint render for every client whose hook
// contract is Claude Code's (Claude Code itself, Qwen Code): the hint as plain
// text where the client adds stdout to the context (SessionStart,
// UserPromptSubmit), as additionalContext where it reads JSON (SubagentStart),
// and "" for every failure. host attributes the hint in the uptake ledger.
// Outside a plumb workspace it asks nothing: the hooks are user-scoped and fire
// for every session on the machine.
func claudeShapedContextHintOutput(input claudeHookInput, host string, ask func(contextHintRequest) string) string {
	root, inside := plumbWorkspaceRoot(input.CWD)
	if !inside || ask == nil {
		return ""
	}
	req := contextHintRequest{
		Host: host, Event: input.Event, Source: input.Source,
		SessionID: input.SessionID, AgentID: input.AgentID, Workspace: root,
		NamespaceToken: hookNamespaceToken(),
	}
	if input.Event == "UserPromptSubmit" {
		req.Selectors, req.TurnKind = promptTurn(input.Prompt)
	}
	text := ask(req)
	if text == "" || input.Event != "SubagentStart" {
		return text
	}
	out, err := json.Marshal(map[string]any{"hookSpecificOutput": map[string]any{
		"hookEventName":     "SubagentStart",
		"additionalContext": text,
	}})
	if err != nil {
		return ""
	}
	return string(out) + "\n"
}

// codexHookOutput is codexHookResult plus context hints. A SessionStart hint
// joins the linkage sentence in the one additionalContext Codex reads; a
// UserPromptSubmit or SubagentStart hint is that event's whole output, and no
// hint is no output. Every failure is silence.
func codexHookOutput(input codexHookInput, probe func(string, string) (mailReport, bool), notify func(string), ask func(contextHintRequest) string) map[string]any {
	switch input.Event {
	case "SessionStart":
		out := codexHookResult(input, probe, notify)
		if out == nil {
			return nil
		}
		if hint := codexContextHintText(input, ask); hint != "" {
			spec, _ := out["hookSpecificOutput"].(map[string]any)
			if linkage, ok := spec["additionalContext"].(string); ok {
				spec["additionalContext"] = linkage + "\n\n" + strings.TrimRight(hint, "\n")
			}
		}
		return out
	case "UserPromptSubmit", "SubagentStart":
		hint := codexContextHintText(input, ask)
		if hint == "" {
			return nil
		}
		return map[string]any{"hookSpecificOutput": map[string]any{
			"hookEventName":     input.Event,
			"additionalContext": strings.TrimRight(hint, "\n"),
		}}
	}
	return codexHookResult(input, probe, notify)
}

// codexContextHintText asks for a Codex event's hint. Codex supplies a real
// turn_id, so the per-turn allowance is keyed on Codex's own turn. Outside a
// plumb workspace it asks nothing, as for Claude Code.
func codexContextHintText(input codexHookInput, ask func(contextHintRequest) string) string {
	root, inside := plumbWorkspaceRoot(input.CWD)
	if !inside || ask == nil {
		return ""
	}
	req := contextHintRequest{
		Host: "codex", Event: input.Event, Source: input.Source,
		SessionID: input.SessionID, AgentID: input.AgentID, TurnID: input.TurnID, Workspace: root,
		NamespaceToken: hookNamespaceToken(),
	}
	if input.Event == "UserPromptSubmit" {
		req.Selectors, req.TurnKind = promptTurn(input.Prompt)
	}
	return ask(req)
}

// contextHintEvents are the hook events that exist only for context hints, and
// so are what `plumb hooks uninstall --only context` removes. SessionStart is
// not among them: its handler also links the session.
var contextHintEvents = []string{"UserPromptSubmit", "SubagentStart"}

// uninstallScope narrows an uninstall to some events; nil events is everything.
// owner, when set, replaces the target's ownership test: `--only lane` removes
// the lane guard and never the identity stamp sharing its event.
type uninstallScope struct {
	name   string
	events []string
	owner  ownershipTest
}

func hooksUninstallScope(only string) (uninstallScope, error) {
	switch only {
	case "":
		return uninstallScope{}, nil
	case "context":
		return uninstallScope{name: only, events: contextHintEvents}, nil
	case "lane":
		return uninstallScope{name: only, events: []string{laneHookEvent}, owner: laneHookOwned}, nil
	}
	return uninstallScope{}, fmt.Errorf("unknown --only %q: supported: context, lane", only)
}

// ownership narrows an ownership test to the scope's events.
func (u uninstallScope) ownership(ours ownershipTest) ownershipTest {
	if u.owner != nil {
		ours = u.owner
	}
	if u.events == nil {
		return ours
	}
	return func(event string, h map[string]any) bool {
		return slices.Contains(u.events, event) && ours(event, h)
	}
}

// states keeps the status rows the scope covers, so the report lists only what
// this uninstall touched.
func (u uninstallScope) states(all []hookState) []hookState {
	if u.events == nil {
		return all
	}
	var out []hookState
	for _, s := range all {
		if u.owner != nil && s.entry.owner == nil {
			continue // --only lane lists the lane row, not the identity stamp beside it
		}
		if slices.Contains(u.events, s.entry.event) {
			out = append(out, s)
		}
	}
	return out
}

// hookHintsConfigured reads [context] hints for the hook process; a var so tests
// can stand in for the user's config.
var hookHintsConfigured = configHintsOn

// askContextHint asks the daemon for a hint and returns its text, or "" for
// every outcome but emitted and for every failure.
func askContextHint(req contextHintRequest) string {
	// Off costs a user nothing: neither a socket round trip nor a ledger row.
	// The hook's own environment is the one a user's shell export reaches, so an
	// explicit on travels with the request for a daemon whose environment
	// predates it.
	set, on := hintEnvSwitch(os.Getenv)
	switch {
	case set && !on, !set && !hookHintsConfigured():
		return ""
	case set:
		req.On = true
	}
	if strings.TrimSpace(req.SessionID) == "" {
		return ""
	}
	payload, err := json.Marshal(req)
	if err != nil || len(payload) > maxContextHintRequest {
		return ""
	}
	line, _, err := askDaemonCtrl(ctrlContextHintCommand+string(payload), time.Now().Add(contextHintHookBudget))
	if err != nil {
		return ""
	}
	body, ok := strings.CutPrefix(strings.TrimSpace(line), "ok ")
	var reply contextHintReply
	if !ok || json.Unmarshal([]byte(body), &reply) != nil || reply.Outcome != "emitted" {
		return ""
	}
	if len(reply.Text) > contextHintPerTurn {
		return "" // a daemon that broke its own cap is not trusted with the turn
	}
	return reply.Text
}

// claudeContextHookEntries are Claude Code's advisory context-hint handlers:
// selectors and locations only, at most 1 KiB a turn, silent on any failure.
// `plumb hooks install` writes them unless given --no-context, and refreshes them
// when already present.
func claudeContextHookEntries(plumbBin string) []hookEntry {
	command := plumbHookCommand(plumbBin, claudeHookVerb)
	return []hookEntry{
		{event: "UserPromptSubmit", label: "context hint", handler: map[string]any{
			"type":    "command",
			"command": command,
			"timeout": float64(5),
		}},
		{event: "SubagentStart", label: "subagent context hint", handler: map[string]any{
			"type":    "command",
			"command": command,
			"timeout": float64(5),
		}},
	}
}

// codexContextHookEntries are Codex's context-hint handlers, on the same terms as
// Claude Code's. They carry no statusMessage: Codex would show it on
// every prompt, and a hint that is usually silent must not announce itself.
// Codex asks the user to trust each new handler (/hooks) before it runs.
func codexContextHookEntries(plumbBin string) []hookEntry {
	command := plumbHookCommand(plumbBin, codexHookVerb)
	return []hookEntry{
		{event: "UserPromptSubmit", label: "context hint", handler: map[string]any{
			"type":    "command",
			"command": command,
			"timeout": float64(5),
		}},
		{event: "SubagentStart", label: "subagent context hint", handler: map[string]any{
			"type":    "command",
			"command": command,
			"timeout": float64(5),
		}},
	}
}

// qwenContextHookEntries are Qwen Code's context-hint handlers, on the same
// terms as Claude Code's.
func qwenContextHookEntries(plumbBin string) []hookEntry {
	command := plumbHookCommand(plumbBin, qwenHookVerb)
	return []hookEntry{
		{event: "UserPromptSubmit", label: "context hint", handler: map[string]any{
			"type":    "command",
			"command": command,
			"timeout": float64(5),
		}},
		{event: "SubagentStart", label: "subagent context hint", handler: map[string]any{
			"type":    "command",
			"command": command,
			"timeout": float64(5),
		}},
	}
}
