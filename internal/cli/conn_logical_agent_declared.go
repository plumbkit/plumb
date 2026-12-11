package cli

// conn_logical_agent_declared.go — which conversations have DECLARED
// themselves on a connection through session_start, as distinct from which
// identities have merely been observed on it (issue #513).
//
// The fail-closed ceiling (conn_logical_agent.go) asks both questions. Seen
// decides whether the connection is shared; declared decides whether a
// per-call identity on a shared connection may be served a per-agent shard.
// Split from conn_logical_agent.go by responsibility and to keep it under the
// file-size cap.

import (
	"context"
	"strings"

	"github.com/plumbkit/plumb/internal/mcp"
)

// declare commits id's linkage as declared through session_start. A blank id
// declares nothing.
func (l *logicalAgentState) declare(id string) {
	linkage := linkageIDOf(strings.TrimSpace(id))
	if linkage == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.declareLocked(linkage)
}

// declareLocked commits linkage as declared. Caller holds l.mu.
func (l *logicalAgentState) declareLocked(linkage string) {
	if linkage == "" {
		return
	}
	if l.declared == nil {
		l.declared = make(map[string]struct{})
	}
	l.declared[linkage] = struct{}{}
}

// oneConversationLocked reports whether every identity observed on the
// connection answers to linkage. Caller holds l.mu.
func (l *logicalAgentState) oneConversationLocked(linkage string) bool {
	for id := range l.seen {
		if linkageIDOf(id) != linkage {
			return false
		}
	}
	return true
}

// declareLogicalAgent commits id's linkage as declared through session_start,
// durably under the proxy session and then in memory. Only session_start's
// success path may call it: a refused call must leave no declaration behind.
//
// The row first, and a write that fails declares nothing: a declaration admits
// the conversation's stamped writes, and one held in memory alone would be
// withdrawn by the next daemon restart, refusing writes the live connection had
// admitted. The caller is refused as undeclared until a later session_start
// lands, which names the remedy.
func (s *connSession) declareLogicalAgent(id string) {
	linkage := linkageIDOf(strings.TrimSpace(id))
	if linkage == "" {
		return
	}
	if v := s.view(); s.namePersistEnabled(v) {
		if err := s.sessionState.RecordDeclaredLinkage(v.proxySessionID, linkage); err != nil {
			s.log().Warn("daemon: recording the declared linkage failed; not declaring it", "linkage", logicalAgentLabel(linkage), "err", err)
			return
		}
	}
	s.logicalAgents.declare(linkage)
}

// declareSessionStartCaller declares the per-call identity a SUCCESSFUL
// session_start ran under. linkExternalID already declares the session_id
// argument; this covers a client that stamps every call (a per-call _meta, or
// the hook's argument) and calls session_start without a session_id, which
// sharedIdentityRemedy sanctions. A failed session_start declares nothing — an
// agent whose re-pin was refused never attached.
func (s *connSession) declareSessionStartCaller(ctx context.Context, toolName string, isError bool) {
	if toolName != "session_start" || isError {
		return
	}
	if id := mcp.LogicalAgentFromCtx(ctx); id != "" {
		s.declareLogicalAgent(id)
	}
}
