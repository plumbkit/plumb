package cli

import (
	"log/slog"
	"strings"
)

// conn_identity_arg.go — which clients need the identity stamp key declared in
// every tool schema before it will reach the daemon.

// localAgentModeClientPrefix is the clientInfo.name prefix of Claude desktop's
// connector ("local-agent-mode-<server key in claude_desktop_config.json>").
// One such connection serves every desktop conversation, chat and Code tab
// alike, across projects, so per-call identity is the only thing that tells
// them apart. The connector applies the PreToolUse hook's updatedInput but
// forwards only the argument keys a tool's schema declares; observed
// 2026-09-30: a hook-added session_id arrived, an undeclared probe key and the
// reverse-DNS stamp did not.
const localAgentModeClientPrefix = "local-agent-mode-"

// clientStripsUndeclaredArgs reports whether this connection's client drops
// tool arguments its schema does not declare, so tools/list must advertise
// mcp.ArgLogicalAgentDeclaredKey for the identity stamp to survive.
func (s *connSession) clientStripsUndeclaredArgs() bool {
	return strings.HasPrefix(s.clientNameStr(), localAgentModeClientPrefix)
}

// multiplexesConversations reports whether this connection's client runs
// several conversations over one serve, so the shared-connection rules hold from
// its first call: no /clear handover, no linkage taken by an unstamped call, a
// pin nobody chose is nobody's, and a call with no identity is another
// conversation's. Claude desktop is detected by its client name; any other
// client is covered when its serve forces the rules on (`plumb serve
// --multiplexed`, PLUMB_MULTIPLEXED). The detection is a name prefix, so a renamed
// client would otherwise fall back to the one-conversation rules without a word.
// It only tightens: nothing turns it off. tools/list's declared identity key stays
// on clientStripsUndeclaredArgs, which is a fact about the client, not a policy.
func (s *connSession) multiplexesConversations() bool {
	return s.clientStripsUndeclaredArgs() || s.logicalAgents.multiplexed.Load()
}

// onMultiplexedHint records a serve's forced shared-connection rules, transported
// in the initialize _meta (mcp.MetaMultiplexedKey). Any value but "true" is
// ignored, so a malformed key can never be read as a request to relax.
func (s *connSession) onMultiplexedHint(v string) {
	if v != "true" {
		return
	}
	s.logicalAgents.multiplexed.Store(true)
	slog.Info("daemon: this serve forces the shared-connection rules on", "client", s.clientNameStr())
}

// isHookClient reports a client the Claude Code identity hook stamps: Claude
// Code itself, or Claude desktop's connector (whose Code-tab sessions run it).
func (s *connSession) isHookClient() bool {
	name := s.clientNameStr()
	return strings.HasPrefix(name, "claude-code") || strings.HasPrefix(name, localAgentModeClientPrefix)
}
