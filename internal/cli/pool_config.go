package cli

import "github.com/plumbkit/plumb/internal/config"

func (p *workspacePool) cfgFor(language string) (config.LSPConfig, bool) {
	return cfgAmong(p.langsSnapshot(), language)
}

// cfgForWorkspace resolves the language-server configuration at the same
// project boundary the connection exposes to every other subsystem. The pool is
// daemon-global, but LSP settings are explicitly project-overridable; starting
// an entry from only the daemon's global snapshot would silently ignore knobs
// such as [lsp.<lang>] diagnostics.
func (p *workspacePool) cfgForWorkspace(root, language string) (config.LSPConfig, bool) {
	return cfgAmong(p.effectiveLanguages(root), language)
}

// entryConfig is e's effective config, whether its language is enabled, and
// whether the project config governing it fails to parse — all from one
// resolution (resolveLanguages).
//
// A config that does not parse normally means "leave the server as it is until
// the file is fixed". Not when the project holds no trust grant: a revocation must
// not wait for a repair, so the entry's own config is returned with the
// trust-gated fields back at their global values (config.UngrantedLSP), as valid.
// A change to those global values reaches such an entry too.
// Takes p.mu briefly; callers must not hold it.
func (p *workspacePool) entryConfig(e *poolEntry) (cfg config.LSPConfig, enabled, invalid bool) {
	langs, invalid := p.resolveLanguages(e.root)
	if invalid {
		p.mu.Lock()
		running := e.lspCfg
		p.mu.Unlock()
		if cfg, ok := config.UngrantedLSP(p.snapshotBaseConfig().LSP, languagePolicyRoot(e.root), e.language, running); ok {
			return cfg, true, false
		}
	}
	cfg, enabled = cfgAmong(langs, e.language)
	return cfg, enabled, invalid
}
