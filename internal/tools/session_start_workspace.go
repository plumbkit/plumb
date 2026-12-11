package tools

// session_start_workspace.go — how session_start resolves the workspace for a
// call: the attached root is authoritative; an unattached connection attaches
// through the re-pin callback so the pin lands at the layer the caller's
// (possibly declared) identity selects; an already-attached connection re-pins
// only on an explicit argument or language override. Split from
// session_start.go, which holds the tool wiring and the orientation packet.

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/plumbkit/plumb/internal/mcp"
)

// PinScope names which pin a session_start re-pin moved: the calling agent's own
// per-agent pin, or the connection's pin, which every agent on the connection
// that has not chosen a root of its own follows.
type PinScope string

const (
	// PinScopeAgent is the caller's own per-agent pin on a shared connection.
	PinScopeAgent PinScope = mcp.PinScopeAgent
	// PinScopeConnection is the connection's pin: an anonymous caller's, a
	// single-agent connection's, or the one scope: "connection" moves.
	PinScopeConnection PinScope = mcp.PinScopeConnection
)

// RepinReport is what the re-pin callback reports back. Which pin moves is
// decided in the daemon, from facts the tool cannot see (whether the
// connection is shared, whether the caller is identified, whether it holds a
// pin of its own), so the daemon reports it rather than the tool guessing from
// the call's arguments — a guess was wrong for an anonymous caller on a shared
// connection (issue #517).
type RepinReport struct {
	// Root is the requested folder's resolved root.
	Root string
	// Scope is the pin the re-pin moved (or, on a no-op, would have moved).
	Scope PinScope
	// From is that pin's root before the call. Equal to Root when nothing moved.
	From string
	// Followers counts the OTHER agents whose pins followed the connection's
	// when it moved. Always 0 for PinScopeAgent.
	Followers int
	// Effective is the root the caller's next unqualified (relative-path) call
	// resolves against. It differs from Root when an agent with a pin of its own
	// moves the connection's pin: the agent itself stays where it was. Empty
	// means the caller resolves against NOTHING (an agent whose workspace
	// declaration is still refused), and the announcement says so rather than
	// naming a root its relative paths will not reach.
	Effective string
}

// headerRoot is the root the packet orients on: the caller's own, or the
// resolved root when the caller has none to name.
func (r RepinReport) headerRoot() string {
	if r.Effective != "" {
		return r.Effective
	}
	return r.Root
}

// WithUnpinned wires the refusal for a caller that has no workspace and must name
// one: on a shared connection, another conversation's agent, which plumb will not
// resolve in the project the connection is pinned to. Nil-safe: unwired, or
// returning nil, falls through to the client's roots. Returns the receiver.
func (t *SessionStart) WithUnpinned(fn func(ctx context.Context) error) *SessionStart {
	t.unpinnedFn = fn
	return t
}

// resolveSessionWorkspace resolves the workspace for this call: the root the
// CALLER resolves against, which is what the packet's header names. repinLine
// is the rendered re-pin announcement when an explicit `workspace` argument
// moved a pin to a different project, and "" otherwise.
func (t *SessionStart) resolveSessionWorkspace(ctx context.Context, raw json.RawMessage) (ws string, repinLine string, err error) {
	var a struct {
		Workspace string `json:"workspace"`
		Language  string `json:"language"`
		Force     bool   `json:"force"`
		Scope     string `json:"scope"`
	}
	_ = json.Unmarshal(raw, &a)
	// scope: "connection" asks for the CONNECTION's pin rather than this agent's
	// own shard. It is the attributable route for a topology where every agent
	// shares one MCP connection — DSH opens exactly one and multiplexes every
	// agent over it, so if agents cannot move the connection's pin, nothing can.
	// The daemon refuses it for a caller that has not identified itself, because
	// the move resets peers' workspace, read tracking and undo state.
	connScope := a.Scope == "connection"
	// The daemon's attached root is authoritative. An attached connection is
	// re-pinned or answered from its root below; an UNATTACHED one that declares
	// an identity was deliberately not pre-pinned by onBeforeTool,
	// so the attach below is the one that routes it to the right layer.
	if t.ws != nil {
		if current := t.ws(ctx); current != "" {
			return t.resolveAttached(ctx, current, a.Workspace, a.Language, a.Force, connScope)
		}
	}
	// Not attached yet: honour an explicit arg through the re-pin callback, then
	// ask the client for roots. There is no daemon-cwd fallback — the daemon's
	// working directory is never a reliable per-session signal (it is shared
	// across all connections), and guessing it produced confidently-wrong
	// "workspaces".
	if a.Workspace != "" {
		return t.resolveUnattachedWorkspace(ctx, a.Workspace, a.Language, a.Force, connScope)
	}
	// A caller that must name its workspace is told so, rather than oriented on
	// the client's roots, which are not where its calls resolve.
	if t.unpinnedFn != nil {
		if err := t.unpinnedFn(ctx); err != nil {
			return "", "", err
		}
	}
	if t.roots != nil {
		if ws := t.roots(ctx); ws != "" {
			return ws, "", nil
		}
	}
	return "", "", noWorkspaceError()
}

// resolveUnattachedWorkspace attaches a workspace argument on a connection
// that has no attached root yet. It routes through the re-pin callback
// whenever that is wired — onBeforeTool DEFERS the pre-Execute pin
// for calls that declare an identity, so this is the path that attaches them,
// after withDeclaredAgent has put the declared identity on the ctx and
// repinWorkspaceFrom can route it to the right layer (the agent's shard when
// sharedWith counts this caller as a second agent, the connection itself when
// the caller is the only one known). The old code routed through the callback
// only for a language override and otherwise returned the raw argument,
// relying entirely on the pre-pin — precisely the wrong-layer stamp the
// deferral removes. The resolved root (not the raw argument) coming back keeps
// the displayed workspace consistent with the TUI, memory, and topology, as
// the language branch already did.
//
// "Unattached" is the CALLER's view: an agent whose workspace declaration is
// still refused resolves to nothing while the connection itself is pinned, so
// a re-pin from here can move an existing pin — even the connection's, with
// its followers. The announcement is therefore rendered here too; on a truly
// unattached connection there is no previous root and it renders nothing.
func (t *SessionStart) resolveUnattachedWorkspace(ctx context.Context, workspace, language string, force, connScope bool) (string, string, error) {
	if t.repin == nil {
		return workspace, "", nil
	}
	rep, err := t.repin(ctx, workspace, language, force, connScope)
	if err != nil {
		if language != "" {
			return "", "", fmt.Errorf("session_start: pinning %s as %s: %w", workspace, language, err)
		}
		return "", "", fmt.Errorf("session_start: pinning %s: %w", workspace, err)
	}
	return rep.headerRoot(), repinAnnouncement(rep), nil
}

// resolveAttached handles session_start on an already-attached connection: an
// explicit workspace arg routes through the re-pin, a language-only arg forces
// the primary on the current root, and a bare call returns the current root.
//
// A same-dir workspace arg still goes through the re-pin: naming the CURRENT
// workspace explicitly is what promotes a roots-held pin to sticky and clears
// a Health mark left by a refused steal attempt (issue #182) —
// short-circuiting on sameDir here made both unreachable for the exact-path
// call. repinExplicit suppresses the "re-pinned" banner when no root actually
// moved. sameDir (os.SameFile) recognises alias spellings of the current root
// — a symlink, a macOS firmlink (/var vs /private/var), a trailing slash —
// while the daemon's sticky guard compares literal resolved roots, so the
// re-pin is handed the pinned spelling, not the alias: the caller is naming
// their OWN workspace, and the alias must not read as a peer steal.
func (t *SessionStart) resolveAttached(ctx context.Context, current, workspace, language string, force, connScope bool) (string, string, error) {
	switch {
	case workspace != "":
		requested := workspace
		if sameDir(workspace, current) {
			if t.repin == nil {
				// Legacy wiring without a re-pin callback: naming the current
				// workspace is a no-op, not a conflict.
				return current, "", nil
			}
			requested = current
		}
		return t.repinExplicit(ctx, current, requested, language, force, connScope)
	case language != "":
		return t.forceLanguage(ctx, current, language)
	default:
		return current, "", nil
	}
}

// repinExplicit switches an already-pinned connection to a different workspace
// when the caller passes an explicit `workspace` argument. A deliberate
// session_start argument is an unambiguous intent to work elsewhere, so plumb
// honours it (tearing down and re-attaching the new root) instead of refusing —
// otherwise a connection reused across conversations stays welded to the first
// project it touched, with no in-session escape. It also runs when the argument
// names the CURRENT workspace: the daemon-side same-root path is what promotes
// a roots-held pin to sticky and clears a refusal's Health mark (issue #182),
// and the "re-pinned" banner is suppressed below since no root moved. When no
// re-pin callback is wired (older wiring / tests), it falls back to the
// historical refusal.
// force overrides the sticky-pin guard (issue #182): without it the daemon
// refuses the re-pin when the current pin was itself set by an explicit
// session_start, so a peer agent on a multiplexed connection cannot silently
// steal another agent's workspace.
func (t *SessionStart) repinExplicit(ctx context.Context, current, requested, language string, force, connScope bool) (string, string, error) {
	if t.repin == nil {
		if t.pinConflict != nil {
			t.pinConflict(requested)
		}
		return "", "", fmt.Errorf(
			"session_start: workspace is already pinned to %s — cannot re-pin to %s in the same connection. To switch projects, start a new MCP connection",
			current, requested,
		)
	}
	rep, err := t.repin(ctx, requested, language, force, connScope)
	if err != nil {
		return "", "", fmt.Errorf("session_start: re-pinning to %s: %w", requested, err)
	}
	return rep.headerRoot(), repinAnnouncement(rep), nil
}

// forceLanguage re-pins the connection's CURRENT workspace to a forced primary
// language (the session_start `language` arg without a project switch). With no
// re-pin callback wired it ignores the override rather than failing — the
// orientation packet must still return.
func (t *SessionStart) forceLanguage(ctx context.Context, current, language string) (string, string, error) {
	if t.repin == nil {
		return current, "", nil
	}
	if _, err := t.repin(ctx, current, language, false, false); err != nil {
		return "", "", fmt.Errorf("session_start: pinning language %s: %w", language, err)
	}
	return current, "", nil
}

// repinAnnouncement renders the re-pin block, or "" when no pin moved: the
// pin had no previous root, or the requested path resolved to the root it
// already held (a subdir of the current project, a language-only pin).
//
// It names the pin the DAEMON reports moving, never one guessed from the
// arguments (issue #517), and says how many other agents moved with a
// connection pin — a caller that moved its peers must be told so. The second
// line is what the caller's own next relative path resolves against, which is
// not the new connection root when an agent with a pin of its own moved the
// connection's. Every variant opens with "Re-pinned", so an absence check on
// that bare prefix still covers all of them.
func repinAnnouncement(rep RepinReport) string {
	if rep.From == "" || sameDir(rep.From, rep.Root) {
		return ""
	}
	var line string
	switch rep.Scope {
	case PinScopeAgent:
		line = fmt.Sprintf("Re-pinned your pin: %s → %s", rep.From, rep.Root)
	default:
		line = fmt.Sprintf("Re-pinned this connection's pin: %s → %s (%s)", rep.From, rep.Root, followersPhrase(rep.Followers))
	}
	return fmt.Sprintf("%s\nNext relative-path call resolves against: %s\n\n", line, nextCallTarget(rep))
}

// nextCallTarget names what the caller's next relative path resolves against.
func nextCallTarget(rep RepinReport) string {
	switch {
	case rep.Effective == "":
		return "nothing — your workspace declaration is still unresolved, so pass absolute paths"
	case !sameDir(rep.Effective, rep.Root):
		return rep.Effective + " (your own pin, not the connection's)"
	default:
		return rep.Effective
	}
}

// followersPhrase renders how many other agents follow a connection pin.
func followersPhrase(n int) string {
	switch n {
	case 0:
		return "no other agent follows it"
	case 1:
		return "1 other agent follows it"
	default:
		return fmt.Sprintf("%d other agents follow it", n)
	}
}
