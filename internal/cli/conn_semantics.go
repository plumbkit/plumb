package cli

// conn_semantics.go — resolves the session's [semantics] config into the
// per-call SemanticRerankConfig that topology_search consumes.

import (
	"context"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/semantics"
	"github.com/plumbkit/plumb/internal/tools"
)

// semanticRerank builds the live semantic re-rank config for topology_search,
// for the caller in ctx. The re-rank sends the caller's query and its index's
// candidate symbols to an embedding provider, so the [semantics] block that
// decides it is the CALLER's project's: a caller on the connection's root reads
// the lock-free snapshot (so it honours hot-reloaded config), any other root has
// its own project config loaded, and a caller holding no workspace gets none.
// Returns a disabled config (Embedder nil) when semantics is off, no API key
// resolves for a hosted provider, or the embedder cannot be built — in which
// case topology_search falls back to the FTS5 baseline.
func (s *connSession) semanticRerank(ctx context.Context) tools.SemanticRerankConfig {
	cfg, ok := s.semanticsConfigFor(ctx)
	if !ok || !cfg.Enabled {
		return tools.SemanticRerankConfig{}
	}
	r := cfg.Resolve()
	// A hosted provider needs a key; a custom (self-run) endpoint usually doesn't.
	// Skip building the embedder when a hosted provider has no key, so we don't
	// fire a doomed request on every search.
	if r.APIKey == "" && r.Provider != "custom" {
		return tools.SemanticRerankConfig{Enabled: true, Candidates: r.RerankCandidates}
	}
	emb, err := semantics.NewEmbedder(r.Provider, r.BaseURL, r.Model, r.APIKey, r.Timeout)
	if err != nil {
		s.log().Warn("semantics: embedder unavailable; topology_search using FTS5 only", "err", err)
		return tools.SemanticRerankConfig{Enabled: true, Candidates: r.RerankCandidates}
	}
	return tools.SemanticRerankConfig{Enabled: true, Candidates: r.RerankCandidates, Embedder: emb}
}

// semanticsConfigFor is the caller's project's [semantics] block; ok is false
// when the caller holds no workspace or its project config cannot be read (an
// unreadable config opts nobody in to sending code to a provider).
func (s *connSession) semanticsConfigFor(ctx context.Context) (config.SemanticsConfig, bool) {
	ws := s.workspaceFor(ctx)
	v := s.view()
	if ws == "" {
		return config.SemanticsConfig{}, false
	}
	if onConfigRoot(&v, ws) {
		return v.semantics, true
	}
	cfg, err := config.LoadProject(s.store.Current(), ws)
	if err != nil {
		return config.SemanticsConfig{}, false
	}
	return cfg.Semantics, true
}
