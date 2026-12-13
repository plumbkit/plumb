package cli

import "github.com/plumbkit/plumb/internal/lsp"

// Work-done progress per language server. plumb's handshake advertises
// window.workDoneProgress, so a server that reports its indexing as progress
// (rust-analyzer, gopls, kotlin-lsp, jdtls, sourcekit-lsp) now says so, and the
// entry's tracker holds what it said. A tool asks progressFor before telling a
// caller that an empty answer from a declaring server is "found nothing", because
// the same answer from a server still indexing is not evidence of absence.
//
// The tracker lives on the poolEntry, not on the adapter: base.Adapter exports
// exactly lsp.Client (see its package doc), so it cannot grow a method for this.

// watchProgress points e's tracker at a freshly built adapter. Called from
// poolOnStart before Initialize, like the invalidator's subscription, so the begin
// a server sends the moment it has `initialized` is not missed, and on every wake:
// the tracker is Reset first, because the process that began the old work is gone
// and will never end it.
func watchProgress(e *poolEntry, ad lsp.Client) {
	e.progress.Reset()
	ad.Subscribe(e.progress.Handle)
}

// progressFor returns the titles of the work the language server for (root,
// language) is reporting, oldest first, or nil when it reports none or no such
// entry exists. Resolution-only like warmupFor: it never starts or wakes a server.
func (p *workspacePool) progressFor(root, language string) []string {
	p.mu.Lock()
	e, ok := p.entries[poolKey{root, language}]
	p.mu.Unlock()
	if !ok {
		return nil
	}
	return e.progress.Titles()
}

// checkFor reports whether the language server for (root, language) has a
// background build check in flight (rust-analyzer's flycheck), so diagnostics can
// wait for the findings a check publishes after the empty report that precedes
// it. Resolution-only like progressFor: it never starts or wakes a server.
func (p *workspacePool) checkFor(root, language string) bool {
	p.mu.Lock()
	e, ok := p.entries[poolKey{root, language}]
	p.mu.Unlock()
	if !ok {
		return false
	}
	return e.progress.CheckActive()
}
