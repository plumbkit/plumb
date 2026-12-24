package cli

import (
	"log/slog"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/lsppool"
)

// globalConfigReconciler is the daemon's reaction to a global config change:
// reconfigure the shared pools that reload live — topology, and the language
// servers whose [lsp.<lang>] config changed — and warn when what changed still
// needs a whole-daemon restart (cache, log format, account authority).
func globalConfigReconciler(store *config.Store, topo *topologyPool, pool *lsppool.Pool) func(config.Config) {
	return func(c config.Config) {
		topo.Reconcile(c)
		pool.ApplyGlobalLSP(c)
		if store.RestartNeeded() {
			slog.Warn("daemon: config change requires a restart to take effect (log format, cache, or account authority)")
		}
	}
}

// trustReconciler is the daemon's reaction to a change in the trust store.
// Whatever a revocation takes away goes first: the language servers of every root
// the pool serves, then the policy of every session. Indexes come last, those no
// session has as its workspace after the rest, because re-opening one waits for
// its indexer to stop and must not hold a revocation up.
func trustReconciler(store *config.Store, topo *topologyPool, pool *lsppool.Pool, registry *connRegistry) func() {
	return func() {
		pool.ReapplyTrust()
		registry.reloadAll()
		topo.retuneAll(store.Current)
	}
}

// forcedReload is `plumb config reload`: re-read the global config, then re-check
// everything a project's settings reach even when it did not change — the store
// tells no pool then — so it stands in for a trust watcher that could not run.
// A global config that does not load does not stop the second half.
func forcedReload(store *config.Store, reapply func()) func() error {
	return func() error {
		err := store.Reload()
		reapply()
		return err
	}
}
