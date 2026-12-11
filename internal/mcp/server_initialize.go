package mcp

// server_initialize.go — the MCP initialize exchange.
//
// Split from server_handlers.go, which owns the tools surface (list, call,
// refusals) and the wire plumbing. Initialize is a distinct responsibility with
// its own contract: it is the one exchange every connection performs exactly
// once, it negotiates the protocol revision, it dispatches the per-connection
// param hooks, and it carries the application's identity
// `_meta` back to the client.

import (
	"context"
	"encoding/json"
)

func (s *Server) handleInitialize(ctx context.Context, req mcpRequest) mcpResponse {
	if err := s.namespaceGate(ctx, req.Params); err != nil {
		msg := err.Error()
		s.namespaceRefusal.Store(&msg)
		return errResp(req.ID, CodeNamespaceRefused, msg)
	}
	s.fireInitParamHooks(ctx, req.Params)
	// The OnProtocolNegotiated hook is NOT fired here: it fires under the
	// per-connection once-guard in dispatchMessage, so a client re-sending
	// initialize cannot double-record the negotiation.
	offered, _ := clientProtocolParams(req.Params)
	answered := negotiateProtocolVersion(offered)

	type serverInfoWire struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	type result struct {
		ProtocolVersion string         `json:"protocolVersion"`
		Capabilities    map[string]any `json:"capabilities"`
		ServerInfo      serverInfoWire `json:"serverInfo"`
		Instructions    string         `json:"instructions,omitempty"`
		Meta            map[string]any `json:"_meta,omitempty"`
	}
	serverCaps := map[string]any{"tools": map[string]any{"listChanged": true}}
	if s.Resources != nil {
		serverCaps["resources"] = map[string]any{}
	}
	s.promptMu.RLock()
	hasPrompts := len(s.prompts) > 0
	s.promptMu.RUnlock()
	if hasPrompts {
		serverCaps["prompts"] = map[string]any{}
	}
	instructions := s.info.Instructions
	switch instructions {
	case "":
		instructions = InstructionsForClient(clientInfoNameFromParams(req.Params))
	case "-":
		instructions = ""
	}
	res := result{
		ProtocolVersion: answered,
		Capabilities:    serverCaps,
		ServerInfo:      serverInfoWire{Name: s.info.Name, Version: s.info.Version},
		Instructions:    instructions,
		Meta:            s.initializeMeta(ctx),
	}
	return okResp(req.ID, res)
}

// namespaceGate runs OnNamespace before every other initialize hook, so a
// refused connection never restores an identity, attaches a workspace or
// reaches OnInit (which fires only after an initialize without an error).
func (s *Server) namespaceGate(ctx context.Context, params json.RawMessage) error {
	if s.OnNamespace == nil {
		return nil
	}
	return s.OnNamespace(ctx, stringFromMeta(params, MetaNamespaceTokenKey), proxySessionFromParams(params))
}

// initializeMeta collects the `_meta` an application contributes to the
// initialize result. Nil when nothing is wired or the callback declines, which
// leaves the response byte-identical to the one that shipped before this hook
// existed — the compatibility property the whole additive design rests on.
//
// It runs AFTER fireInitParamHooks, and that ordering is load-bearing rather
// than incidental: those hooks are what tell the application which proxy
// session this connection is, and the application cannot state an identity it
// has not yet been asked to restore.
//
// The callback returns an opaque map. internal/mcp is transport and deliberately
// knows nothing about sessions, so the shape of what travels under each key is
// the application's business; this only owns the key vocabulary and the
// forward-compatible envelope.
func (s *Server) initializeMeta(ctx context.Context) map[string]any {
	if s.InitializeMeta == nil {
		return nil
	}
	meta := s.InitializeMeta(ctx)
	if len(meta) == 0 {
		return nil
	}
	return meta
}

// fireInitParamHooks dispatches the hooks that consume per-connection metadata
// from the initialize params: the client identity, and the `plumb serve`
// transport keys (allow-dirs, the stable proxy session ID, the workspace
// pre-pin). All fire synchronously, before OnInit, and each is skipped when its
// hook is unset or its value is absent/empty — a client that sends nothing
// changes nothing.
func (s *Server) fireInitParamHooks(ctx context.Context, params json.RawMessage) {
	if params == nil {
		return
	}
	if s.OnClientInfo != nil {
		var p struct {
			ClientInfo struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"clientInfo"`
		}
		if err := json.Unmarshal(params, &p); err == nil && p.ClientInfo.Name != "" {
			s.OnClientInfo(ctx, p.ClientInfo.Name, p.ClientInfo.Version)
		}
	}
	if s.OnAllowDirs != nil {
		if dirs := allowDirsFromParams(params); len(dirs) > 0 {
			s.OnAllowDirs(ctx, dirs)
		}
	}
	// The string-valued keys share one shape, so they share one helper. Written
	// out, each was two branches, and the seventh took this function past the
	// complexity limit — which is the limit doing its job: a list of identical
	// clauses is a list, not control flow.
	// Before OnProxySession: that hook settles identity, and what the connection may
	// be disclosed afterwards depends on this announcement.
	if s.OnResumeCredentialConsumer != nil && resumeCredentialConsumerFromParams(params) {
		s.OnResumeCredentialConsumer(ctx)
	}
	// Also before OnProxySession: its restore must never run before the connection
	// knows it is multiplexed, since a restored pin or linkage is the
	// one-conversation rules' to hand back and not a shared connection's.
	fireStringHook(ctx, s.OnMultiplexed, func() string { return stringFromMeta(params, MetaMultiplexedKey) })
	fireStringHook(ctx, s.OnProxySession, func() string { return proxySessionFromParams(params) })
	fireStringHook(ctx, s.OnProxyVersion, func() string { return proxyVersionFromParams(params) })
	fireStringHook(ctx, s.OnWorkspaceHint, func() string { return workspaceHintFromParams(params) })
	fireStringHook(ctx, s.OnPinnedWorkspace, func() string { return pinnedWorkspaceFromParams(params) })
	fireStringHook(ctx, s.OnSessionID, func() string { return stringFromMeta(params, MetaSessionIDKey) })
}

// fireStringHook calls hook with extract()'s value when both a hook and a
// non-empty value are present.
//
// extract is a thunk rather than a value so an unset hook still costs nothing:
// each of these parses the params afresh, and evaluating them eagerly would put
// a JSON decode per key on every handshake for hooks nobody wired.
func fireStringHook(ctx context.Context, hook func(context.Context, string), extract func() string) {
	if hook == nil {
		return
	}
	if v := extract(); v != "" {
		hook(ctx, v)
	}
}
