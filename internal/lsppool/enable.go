package lsppool

import (
	"errors"
	"fmt"
	"maps"
	"os/exec"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/lsp"
)

// Installed reports whether a language server command resolves to an
// executable. It delegates to exec.LookPath, the standard library's
// cross-platform PATH resolver: on Windows it honours PATHEXT (so a bare
// "gopls" matches gopls.exe), and on macOS/Linux it walks PATH. An absolute or
// relative command path is validated directly. An empty command is never
// installed. A deprecated wrapper counts through its launcher or successor
// (lsp.ResolveCommand), so its removal does not uninstall the language.
func Installed(command string) bool {
	if command == "" {
		return false
	}
	_, err := exec.LookPath(lsp.ResolveCommand(command))
	return err == nil
}

// Active reports the effective enablement of a language server: the user's
// intent (LSPConfig.Enabled, which defaults to true) gated on the binary
// actually being present. This is the "automatic mode" — install the server and
// it activates; set enabled = false to exclude a language even when installed;
// an enabled language whose server is absent stays dormant at zero cost rather
// than failing to spawn. Evaluated wherever the set of active languages is
// resolved, so a freshly-installed server is picked up without code changes.
func Active(cfg config.LSPConfig) bool {
	return cfg.Enabled && Installed(cfg.Command)
}

// ActiveStatus is a human-readable explanation of the effective state, for
// `plumb config show` and diagnostics.
func ActiveStatus(cfg config.LSPConfig) string {
	switch {
	case !cfg.Enabled:
		return "no (disabled in config)"
	case !Installed(cfg.Command):
		return "no (" + cfg.Command + " not installed)"
	default:
		return "yes (installed)"
	}
}

// langsSnapshot returns the current effective-language slice under the langs
// read lock. EnableLanguage replaces the slice wholesale (copy-on-write) and
// never mutates a published backing array, so a caller may range the returned
// value after releasing the lock without risk of a torn read. This is the one
// accessor every langs reader (Detect helpers, cfgFor, HasActiveLanguage) goes
// through so a live `enable-lsp` cannot race the hot detection/routing paths.
func (p *Pool) langsSnapshot() []Language {
	p.langsMu.RLock()
	defer p.langsMu.RUnlock()
	return p.langs
}

// EnableLanguage live-enables the language server for name in the running
// daemon, WITHOUT a restart — the restart-tier operation this whole feature
// exists to eliminate. On success the language joins the pool's effective set,
// so the next matching file routes to it and lazily starts its server (the
// multi-LSP on-demand attach); EnableLanguage never eagerly spawns a process.
//
// It returns already=true (nil error) when the language is already active — a
// no-op the caller reports rather than failing. Errors are honest and
// actionable: an unknown language (no [lsp.<name>] block), or an enabled
// language whose server binary is not on PATH (named, so the user knows what to
// install).
//
// Concurrency: p.mu is held for the whole read-modify-write. It guards the only
// other reader of baseConfig (cfgForWorkspace, under startOrReuse's p.mu) and
// serialises concurrent enables. The langs slice is published under langsMu via
// copy-on-write so lock-free hot-path readers are never disturbed. Existing pool
// entries (running servers), pinned workspaces, and read-tracking are untouched:
// this only widens the set of languages a NEW acquire may start.
func (p *Pool) EnableLanguage(name string) (already bool, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, l := range p.langs {
		if l.Name == name {
			return true, nil
		}
	}

	cfg, ok := p.baseConfig.LSP[name]
	if !ok {
		return false, fmt.Errorf("unknown language %q: no [lsp.%s] block in the resolved config", name, name)
	}
	if cfg.Command == "" {
		return false, fmt.Errorf("language %q has no server command configured (set [lsp.%s].command)", name, name)
	}
	if !Installed(cfg.Command) {
		return false, fmt.Errorf("language server %q for %q is not installed — install it (put %q on PATH), then run `plumb enable-lsp %s` again", cfg.Command, name, cfg.Command, name)
	}
	cfg.Enabled = true

	// Copy-on-write the baseConfig LSP map. The daemon's original map may still be
	// shared with config.Store readers (Current()), which the store contract
	// forbids mutating in place; replacing the pool's own map pointer flips
	// enablement for cfgForWorkspace (LoadProject over baseConfig) without touching
	// the store's map. This live change is deliberately pool-local: the config
	// file does not record it, and a later reload keeps it unless that reload
	// edits this language's enabled flag (ApplyGlobalLSP).
	newLSP := make(map[string]config.LSPConfig, len(p.baseConfig.LSP))
	maps.Copy(newLSP, p.baseConfig.LSP)
	newLSP[name] = cfg

	// Copy-on-write the effective language set: build a fresh sorted slice and
	// swap it in under langsMu, so a reader ranging a previously-published slice
	// is unaffected.
	next := make([]Language, len(p.langs), len(p.langs)+1)
	copy(next, p.langs)
	next = append(next, Language{Name: name, Config: cfg})
	sortLangs(next)
	// Both publications under the SAME lock, in one critical section. p.mu no
	// longer covers every reader of baseConfig: the per-project language resolver
	// reads it without p.mu (it runs beneath startOrReuse, which already holds
	// that mutex), so langsMu is what makes the widened map and the widened slice
	// observable together. Publishing the map outside it would let a resolver
	// merge a project config onto the new map while ranging the old slice.
	p.langsMu.Lock()
	p.baseConfig.LSP = newLSP
	p.langs = next
	p.langsMu.Unlock()
	// Every per-project resolution was merged onto the base config this call just
	// replaced, so all of them are stale. Dropped rather than recomputed: the next
	// question about a project reparses its config once and re-caches. The cache
	// lock is taken here and never under p.mu's inverse order — see
	// languageConfigState.
	p.invalidateAllLanguageConfigs()
	if p.liveEnabled == nil {
		p.liveEnabled = make(map[string]bool)
	}
	p.liveEnabled[name] = true
	// Published last, so a connection that observes the new generation is
	// guaranteed to see the widened set when it re-detects. Bumped only on a real
	// widening — the already-enabled no-op above returns before here, so a repeat
	// `enable-lsp go` costs live sessions nothing.
	p.langsGen.Add(1)

	return false, nil
}

// LangsGeneration returns the current effective-language-set generation. A live
// connection compares it against the generation it last resolved its primary
// language at; a difference means `enable-lsp` widened the set and the primary
// may now be resolvable. See connSession.refreshPrimaryIfStale.
func (p *Pool) LangsGeneration() uint64 {
	return p.langsGen.Load()
}

// EnableLanguageCtrl is the control-socket adapter over EnableLanguage: it maps
// the (already, err) result to the single human-readable line the daemon writes
// back to `plumb enable-lsp`. Wired into ctrlHandlers.enableLSP in daemon.go.
func (p *Pool) EnableLanguageCtrl(lang string) (string, error) {
	if lang == "" {
		return "", errors.New("no language given")
	}
	already, err := p.EnableLanguage(lang)
	if err != nil {
		return "", err
	}
	if already {
		return lang + " is already enabled", nil
	}
	return fmt.Sprintf("enabled %s — its server attaches on the next matching file", lang), nil
}
