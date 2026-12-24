package cli

// conn_language.go — what this connection's workspace resolves to in language
// terms: the primary language, the monorepo child languages, the servers that
// have actually served it, and the warm-up/diagnostics state behind them.
//
// Split from conn.go, which holds the session state, the copy-on-write mutation
// lane, and the lifecycle. These are all read-only projections of the acquired
// workspace, and they are what session_start's identity block and the LSP
// notices are rendered from.

import (
	"context"
	"time"

	"github.com/plumbkit/plumb/internal/lsppool"
	"github.com/plumbkit/plumb/internal/tools"
)

// acquiredLanguageName returns the LSP language attached to this session, or ""
// when none is (LanguageNone, or not yet attached). session_start uses it to
// distinguish a real "LSP is ready" from a marker-detected project whose
// server is opt-in/off/missing — it must not advertise LSP tools that error.
func (s *connSession) acquiredLanguageName() string {
	lang := s.view().acquiredLanguage
	if lang == "" || lang == lsppool.LanguageNone {
		return ""
	}
	return lang
}

// acquiredLanguageLabels returns the distinct child languages discovered for a
// monorepo root (the elected primary plus its siblings), as [lsp.<lang>] keys,
// or nil for a single-language root. session_start renders these as the
// "Language: Swift, Zig" identity line; the single primary still drives the
// recommended-step guidance via acquiredLanguageName.
func (s *connSession) acquiredLanguageLabels() []string {
	return s.view().discoveredLangs
}

// lspWarming reports whether this session's primary language server is still
// warming (handshake incomplete) and how long it has been. session_start uses it
// to soften "LSP is ready" into a warming advisory so an agent reaches for
// topology/workspace_symbols meanwhile instead of blocking a semantic tool on a cold
// server. Returns (false, 0) when no language is attached or the server is ready.
func (s *connSession) lspWarming() (bool, time.Duration) {
	if s.acquiredLanguageName() == "" {
		return false, 0
	}
	return s.sessionProxy.WarmupStatus("")
}

// routedLanguageNames returns the non-primary languages whose servers have
// actually served this session (empty when none have). daemon_info and
// session_start pair it with acquiredLanguageName so a connection with no
// primary — a LanguageNone root served purely by per-file routing — stops
// reporting that no language server is attached while one answers its queries.
func (s *connSession) routedLanguageNames() []string {
	if s.sessionProxy == nil {
		return nil
	}
	return s.sessionProxy.RoutedLanguages()
}

// lspDiagMode reports the resolved diagnostics mode of this session's primary
// language server (push / pull / hybrid / pull-requested-but-unavailable), or ""
// when no server is attached or the mode is not yet resolved. daemon_info and
// session_start surface it — the mode is authoritative negotiation state, never
// inferred from cache contents.
func (s *connSession) lspDiagMode() string {
	if s.acquiredLanguageName() == "" {
		return ""
	}
	return s.sessionProxy.DiagMode("")
}

// The ...In accessors below are what session_start renders from. Each answers
// for the language server serving ws — the workspace session_start resolved for
// the CALLING agent — rather than for the connection's primary: on a shared
// connection a subagent pinned to a worktree is served by the worktree's server,
// and was told the main checkout's GOWORK, warm-up and diagnostics mode, or the
// reverse (issue #546). ws naming the connection's own root keeps the primary
// path, so a single-agent connection renders exactly as before.

// lspServerIn names the language whose server serves ws and whether it has
// started. The connection's own root reports its attached primary, as before.
// Any other — a subagent's own pin — has a server only once a call has been
// routed there: the per-agent re-pin starts none, so on the subagent's first
// session_start nothing is running to be ready (PR #559 review B2).
func (s *connSession) lspServerIn(ws string) (string, bool) {
	if s.servesConnectionRoot(ws) {
		l := s.acquiredLanguageName()
		return l, l != ""
	}
	return s.sessionProxy.WorkspaceServer(ws)
}

// lspWarmingIn is lspWarming for the server serving ws.
func (s *connSession) lspWarmingIn(ws string) (bool, time.Duration) {
	if s.servesConnectionRoot(ws) {
		return s.lspWarming()
	}
	return s.sessionProxy.WorkspaceWarmup(ws)
}

// lspDiagModeIn is lspDiagMode for the server serving ws.
func (s *connSession) lspDiagModeIn(ws string) string {
	if s.servesConnectionRoot(ws) {
		return s.lspDiagMode()
	}
	return s.sessionProxy.WorkspaceDiagMode(ws)
}

// lspGoWorkOffIn returns the go.work the server serving ws was started with
// GOWORK=off against, or "" when none was switched off. session_start names it,
// so an agent in a worktree knows why the server answers about the worktree and
// not the checkout its go.work lists (#521).
func (s *connSession) lspGoWorkOffIn(ws string) string {
	if s.servesConnectionRoot(ws) {
		if s.acquiredLanguageName() == "" {
			return ""
		}
		return s.sessionProxy.GoWorkOff("")
	}
	return s.sessionProxy.GoWorkOff(ws)
}

// lspStatusFor is daemon_info's lsp row for the CALLER in ctx: the server
// serving the project the caller is pinned to, assembled from the ...In accessors
// above. A caller on the connection's own root gets exactly what the connection's
// accessors held before, so a single-conversation connection is unchanged.
//
// A caller pinned elsewhere is never shown the connection's row. Its own project
// has a server only once a call has been routed there, so before that the row
// reads "none attached" (the server has not started, as session_start also says)
// rather than the connection's "ready". The routed languages are the set that has
// served the CONNECTION and cannot be attributed to a caller, so only a caller on
// the connection's root is told them. A caller holding no workspace is shown no
// server: the empty root would otherwise resolve to the connection's primary. On a
// shared connection that caller cannot be attributed to any conversation, and is
// told so (Unattributed) rather than that nothing is attached, which is a claim
// about a project it does not have.
func (s *connSession) lspStatusFor(ctx context.Context) tools.LSPStatus {
	ws := s.workspaceFor(ctx)
	if ws == "" {
		return tools.LSPStatus{Unattributed: s.anonymousOnSharedConnection(ctx)}
	}
	lang, started := s.lspServerIn(ws)
	if !started {
		return tools.LSPStatus{Routed: s.routedLanguagesFor(ctx)}
	}
	warming, elapsed := s.lspWarmingIn(ws)
	return tools.LSPStatus{
		Language:        lang,
		Warming:         warming,
		Elapsed:         elapsed,
		DiagnosticsMode: s.lspDiagModeIn(ws),
		Routed:          s.routedLanguagesFor(ctx),
	}
}

// routedLanguagesFor is routedLanguageNames for a caller on the connection's own
// root, and nothing for any other: the set is the connection's, not a caller's.
func (s *connSession) routedLanguagesFor(ctx context.Context) []string {
	if !s.callerOnConnectionRoot(ctx) {
		return nil
	}
	return s.routedLanguageNames()
}

// servesConnectionRoot reports whether ws is answered by the connection's
// primary server: it is the connection's own root (or unresolved), or there is
// no routing proxy to ask about any other.
func (s *connSession) servesConnectionRoot(ws string) bool {
	return ws == "" || ws == s.workspace() || s.sessionProxy == nil
}
