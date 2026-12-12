package tools

import (
	"context"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// CapabilitiesFn reports the capabilities of the language server that answers
// uri, or nil when that server has not completed its handshake. A client that
// fronts several servers (the daemon's routing proxy) needs it, because
// lsp.Client.Capabilities answers for the connection's primary server, which is
// the wrong one for a file another language owns. A call is not free: on the
// routing proxy it can start the server that owns uri and wait for its handshake,
// so a tool asks only where it prints the answer.
type CapabilitiesFn = func(ctx context.Context, uri string) *protocol.ServerCapabilities

// callHierarchySupport is what the language server's own initialize result says
// about call hierarchy. It is declared evidence, not observed behaviour: a server
// can answer a request it never declared (typescript-language-server does: it
// declares nothing under plumb's handshake, which advertises no call hierarchy
// client capability, and still answers prepareCallHierarchy), so "undeclared" is
// worded as exactly that and never as "does not offer". There is no
// client/registerCapability to read instead: it sends none for call hierarchy.
type callHierarchySupport int

const (
	// callHierarchyUnknown makes no claim: the server has not reported its
	// capabilities, is still warming (an early empty answer is not evidence of
	// anything), or failed the request instead of answering it.
	callHierarchyUnknown callHierarchySupport = iota
	// callHierarchyDeclared: the server declared callHierarchyProvider, so an
	// empty answer means it found no callable symbol at the position, or had not
	// finished indexing: rust-analyzer, kotlin-lsp and jdtls can answer empty while
	// they load, and plumb does not track their progress.
	callHierarchyDeclared
	// callHierarchyUndeclared: the server declared no callHierarchyProvider. That
	// is a fact about its handshake, not proof it cannot answer.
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

// Wording the two declared states share, so the banner and the empty answer say
// the same thing and a change to one cannot leave the other behind.
const (
	// undeclaredClaim says what the handshake showed and what that does not prove.
	// The one server measured to answer call hierarchy without declaring it is named,
	// so the caveat is evidence and not a hedge. Neither claim holds a parenthesis:
	// the banner wraps its cause in one, and a bracket inside a bracket reads as two
	// asides.
	undeclaredClaim = "this language server declared no call hierarchy, though typescript-language-server answers it without declaring it, so that is not proof this one lacks it"
	// indexingCaveat qualifies "found no callable symbol": a declaring server may
	// answer empty while it indexes, and plumb has no view of that.
	indexingCaveat = "or has not finished indexing, which plumb cannot see: re-run if the project has just opened"
)

// reconstructedCause is the clause of the reconstructed banner that says why the
// language server's own hierarchy was not used. It claims only what the support
// state backs: "declared no call hierarchy" needs a handshake that says so, and
// "no callable symbol" needs a declared server that answered.
func (s callHierarchySupport) reconstructedCause() string {
	switch s {
	case callHierarchyUndeclared:
		return undeclaredClaim
	case callHierarchyDeclared:
		return "the language server declares call hierarchy but found no callable symbol at this position, " + indexingCaveat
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
		return lead + ": " + undeclaredClaim + "."
	case callHierarchyDeclared:
		return lead + ": the language server declares call hierarchy but found no callable symbol there, " + indexingCaveat + "."
	default:
		return lead + "."
	}
}
