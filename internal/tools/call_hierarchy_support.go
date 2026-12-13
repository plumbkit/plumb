package tools

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/textfmt"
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
// can answer a request it never declared (typescript-language-server did, to a
// client that advertised no call hierarchy capability: it declares the provider
// statically only to one that does), so "undeclared" is worded as exactly that and
// never as "does not offer". There is no client/registerCapability to read
// instead: it sends none for call hierarchy, which plumb's handshake declares
// non-dynamic.
type callHierarchySupport int

const (
	// callHierarchyUnknown makes no claim: the server has not reported its
	// capabilities, is still warming (an early empty answer is not evidence of
	// anything), or failed the request instead of answering it.
	callHierarchyUnknown callHierarchySupport = iota
	// callHierarchyDeclared: the server declared callHierarchyProvider, so an
	// empty answer means it found no callable symbol at the position, or had not
	// finished indexing: rust-analyzer, kotlin-lsp and jdtls can answer empty while
	// they load. plumb sees that only when the server reports work-done progress
	// (callHierarchyClaim.indexing).
	callHierarchyDeclared
	// callHierarchyUndeclared: the server declared no callHierarchyProvider. That
	// is a fact about its handshake, not proof it cannot answer.
	callHierarchyUndeclared
)

// callHierarchyClaim is everything a banner may say about why no item resolved:
// the handshake's verdict and, for a server that declared call hierarchy, the work
// it reports doing. Passing both together is what keeps the empty answer and the
// reconstructed banner from describing one server two ways.
type callHierarchyClaim struct {
	support callHierarchySupport
	// indexing is the server's own title for the work it reports, rendered for a
	// banner (see renderProgressTitles), or "" when it reports none. Set only for a
	// declaring server that answered: progress says nothing about one that declared
	// no call hierarchy, and a server that failed or has not reported its
	// capabilities is not claimed to be anything.
	indexing string
}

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

// support classifies what the server owning uri declared about call hierarchy,
// and what it reports doing. prepareErr is the error the prepare request
// returned, nil when it answered: a request that failed says nothing about
// whether the position holds a callable symbol, so a declared server that errored
// is unknown, not "found nothing".
func (t *CallHierarchy) support(ctx context.Context, uri string, prepareErr error) callHierarchyClaim {
	caps := t.CapabilitiesFor(ctx, uri)
	if caps == nil {
		return callHierarchyClaim{support: callHierarchyUnknown}
	}
	if warming, _ := lspWarmup(t.warmup, uri); warming {
		return callHierarchyClaim{support: callHierarchyUnknown}
	}
	if !caps.CallHierarchyEnabled() {
		return callHierarchyClaim{support: callHierarchyUndeclared}
	}
	if prepareErr != nil {
		return callHierarchyClaim{support: callHierarchyUnknown}
	}
	return callHierarchyClaim{support: callHierarchyDeclared, indexing: renderProgressTitles(lspProgress(t.progress, uri))}
}

// Wording the declared states share, so the banner and the empty answer say the
// same thing and a change to one cannot leave the other behind.
const (
	// undeclaredClaim says what the handshake showed and what that does not prove.
	// The one server measured to answer call hierarchy without declaring it is named,
	// so the caveat is evidence and not a hedge. Neither claim holds a parenthesis:
	// the banner wraps its cause in one, and a bracket inside a bracket reads as two
	// asides.
	undeclaredClaim = "this language server declared no call hierarchy, which is not proof it lacks it: a server can answer a request it never declared, as typescript-language-server did before plumb's handshake advertised the client capability"
	// indexingCaveat qualifies "found no callable symbol" for a declaring server
	// that reports no progress: it may still be indexing, and plumb sees that only
	// when a server says so. Not the same claim as indexing: it admits what plumb
	// cannot rule out, where indexing says what the server reported.
	indexingCaveat = "or has not finished indexing: plumb sees that only when the server reports progress, and this one reports none now, so re-run if the project has just opened"
)

// declaredFinding is what a server that declared call hierarchy and resolved no
// item is said to have found, at where ("at this position", "there"). It follows
// what the server reported: still indexing, in its own words, or nothing, in which
// case the answer says only that plumb cannot rule indexing out.
func (c callHierarchyClaim) declaredFinding(where string) string {
	if c.indexing != "" {
		return "is still indexing, reporting " + c.indexing + ", so finding no callable symbol " + where + " is not evidence there is none: re-run once it finishes"
	}
	return "found no callable symbol " + where + ", " + indexingCaveat
}

// reconstructedCause is the clause of the reconstructed banner that says why the
// language server's own hierarchy was not used. It claims only what the support
// state backs: "declared no call hierarchy" needs a handshake that says so, and
// "no callable symbol" needs a declared server that answered.
func (c callHierarchyClaim) reconstructedCause() string {
	switch c.support {
	case callHierarchyUndeclared:
		return undeclaredClaim
	case callHierarchyDeclared:
		return "the language server declares call hierarchy but " + c.declaredFinding("at this position")
	default:
		return "no call hierarchy item came back from the language server"
	}
}

// emptyResult is the answer when no call hierarchy item resolved and the
// reconstruction found nothing either. It keeps the long-standing leading
// sentence and adds the cause only where the support state backs one.
func (c callHierarchyClaim) emptyResult() string {
	const lead = "No call hierarchy item found at the given position"
	switch c.support {
	case callHierarchyUndeclared:
		return lead + ": " + undeclaredClaim + "."
	case callHierarchyDeclared:
		return lead + ": the language server declares call hierarchy but " + c.declaredFinding("there") + "."
	default:
		return lead + "."
	}
}

// The titles of a server's progress are the server's text, printed into the
// answer. How many are named and how long each may run keeps one chatty server
// from drowning the banner.
const (
	maxProgressTitles     = 3
	maxProgressTitleRunes = 48
)

// renderProgressTitles names the work a server reports for a banner: each title
// quoted, the first few listed and the rest counted, or "" for none. A title is
// scrubbed for the terminal, cut to a length, and has its parentheses turned to
// brackets: the reconstructed banner holds its cause in one parenthesis, and one
// inside it reads as two asides. The quoting is Go's, so a quote or a backslash in
// a title is escaped and cannot end the quotation early to pass the rest off as
// plumb's own words.
func renderProgressTitles(titles []string) string {
	if len(titles) == 0 {
		return ""
	}
	shown, rest := titles, 0
	if len(titles) > maxProgressTitles {
		shown, rest = titles[:maxProgressTitles], len(titles)-maxProgressTitles
	}
	quoted := make([]string, len(shown))
	for i, title := range shown {
		quoted[i] = strconv.Quote(safeProgressTitle(title))
	}
	out := strings.Join(quoted, ", ")
	if rest > 0 {
		out += fmt.Sprintf(" and %d more", rest)
	}
	return out
}

// safeProgressTitle is a title scrubbed, bracketed and cut, and not yet quoted:
// quoting after the cut keeps the cut from landing inside an escape.
func safeProgressTitle(title string) string {
	return textfmt.Ellipsis(strings.Map(func(r rune) rune {
		switch r {
		case '(':
			return '['
		case ')':
			return ']'
		}
		return r
	}, textfmt.TerminalSafeLine(title)), maxProgressTitleRunes)
}
