package tools

import (
	"context"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// CapabilitiesFn reports the capabilities of the language server that answers
// uri, or nil when that server has not completed its handshake. A client that
// fronts several servers (the daemon's routing proxy) needs it, because
// lsp.Client.Capabilities answers for the connection's primary server, which is
// the wrong one for a file another language owns.
type CapabilitiesFn = func(ctx context.Context, uri string) *protocol.ServerCapabilities

// callHierarchySupport is what the language server's own initialize result says
// about call hierarchy. It is declared evidence, not observed behaviour: a server
// can answer a request it never declared (typescript-language-server does while
// plumb's handshake leaves callHierarchy undeclared), so "undeclared" is worded
// as exactly that.
type callHierarchySupport int

const (
	// callHierarchyUnknown makes no claim: the server has not reported its
	// capabilities, is still warming (an early empty answer is not evidence of
	// anything), or failed the request instead of answering it.
	callHierarchyUnknown callHierarchySupport = iota
	// callHierarchyDeclared: the server declared callHierarchyProvider, so an
	// empty answer means it found no callable symbol at the position.
	callHierarchyDeclared
	// callHierarchyUndeclared: the server declared no callHierarchyProvider.
	callHierarchyUndeclared
)

// WithCapabilities wires the per-URI capability lookup so the reconstructed and
// empty answers say what the server that owns the file declared, not what the
// connection's primary server did. Without it the tool asks its own client,
// which is right whenever one client fronts one server. Nil-safe.
func (t *CallHierarchy) WithCapabilities(fn CapabilitiesFn) *CallHierarchy {
	t.caps = fn
	return t
}

// CapabilitiesFor reports the capabilities call_hierarchy reads for uri: the
// per-file lookup when one is wired, else its own client's. It is exported so a
// registration test can probe the registered tool itself, as ReadDeps lets it do
// for the read trackers, and a dropped WithCapabilities cannot pass unseen.
func (t *CallHierarchy) CapabilitiesFor(ctx context.Context, uri string) *protocol.ServerCapabilities {
	if t.caps != nil {
		return t.caps(ctx, uri)
	}
	if t.client == nil {
		return nil
	}
	return t.client.Capabilities()
}

// support classifies what the server owning uri declared about call hierarchy.
// prepareErr is the error the prepare request returned, nil when it answered:
// a request that failed says nothing about whether the position holds a callable
// symbol, so a declared server that errored is unknown, not "found nothing".
func (t *CallHierarchy) support(ctx context.Context, uri string, prepareErr error) callHierarchySupport {
	caps := t.CapabilitiesFor(ctx, uri)
	if caps == nil {
		return callHierarchyUnknown
	}
	if warming, _ := lspWarmup(t.warmup, uri); warming {
		return callHierarchyUnknown
	}
	if !caps.CallHierarchyEnabled() {
		return callHierarchyUndeclared
	}
	if prepareErr != nil {
		return callHierarchyUnknown
	}
	return callHierarchyDeclared
}

// reconstructedCause is the clause of the reconstructed banner that says why the
// language server's own hierarchy was not used. It claims only what the support
// state backs: "does not offer" needs a declaration that says so, and "no callable
// symbol" needs a declared server that answered.
func (s callHierarchySupport) reconstructedCause() string {
	switch s {
	case callHierarchyUndeclared:
		return "this language server does not offer call hierarchy (declared absent)"
	case callHierarchyDeclared:
		return "the language server declares call hierarchy but found no callable symbol at this position"
	default:
		return "no call hierarchy item came back from the language server"
	}
}

// emptyResult is the answer when no call hierarchy item resolved and the
// reconstruction found nothing either. It keeps the long-standing leading
// sentence and adds the cause only where the support state backs one.
func (s callHierarchySupport) emptyResult() string {
	const lead = "No call hierarchy item found at the given position"
	switch s {
	case callHierarchyUndeclared:
		return lead + ": this language server does not offer call hierarchy (declared absent)."
	case callHierarchyDeclared:
		return lead + ": the language server declares call hierarchy but found no callable symbol there."
	default:
		return lead + "."
	}
}
