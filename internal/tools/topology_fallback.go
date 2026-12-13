package tools

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/topology"
)

// TopologyFn returns the topology store of the CALLER's workspace — the logical
// agent in ctx — or nil when topology is disabled there, that workspace has no
// open index, or the caller holds no workspace. Every topology reader takes ctx
// because one connection can carry conversations pinned to different projects:
// an accessor that could not ask who is calling answered every one of them
// from the connection's index, serving project A's symbols, paths and
// signatures to an agent working in project B.
type TopologyFn = func(ctx context.Context) *topology.Store

// topologyStoreFn is the package-internal name the fallbacks were written
// against; it is TopologyFn.
type topologyStoreFn = TopologyFn

// topologyFallbackNote prefixes every fallback response so the caller knows the
// answer came from the (possibly stale, heuristic) topology index rather than a
// live language server.
const topologyFallbackNote = "[topology fallback — LSP unavailable; results are approximate and may be stale. source=topology, mode=indexed-approximate]"

// LSPWarmupFn reports whether the language server that would serve uri — or the
// connection primary when uri is empty — is still warming, and for how long.
// Wired to the routing proxy's resolution-only WarmupStatus, so calling it never
// starts a server. Implementations must be safe for concurrent use — tools call
// it from concurrent Executes. Every call site is nil-safe: a nil fn means the
// warm-up state is unknown, so the genuinely-unavailable wording is used.
type LSPWarmupFn = func(uri string) (warming bool, elapsed time.Duration)

// lspWarmup resolves fn for uri, treating a nil fn as not warming.
func lspWarmup(fn LSPWarmupFn, uri string) (bool, time.Duration) {
	if fn == nil {
		return false, 0
	}
	return fn(uri)
}

// LSPProgressFn reports the titles of the work-done progress the language server
// that would serve uri is reporting right now, oldest first, or nil when it
// reports none. It is how a tool tells a declaring server's empty answer given
// while the server indexes from one given after it finished: a server reports
// progress only to a client that advertises window.workDoneProgress, which
// plumb's handshake does. Wired to the routing proxy's resolution-only
// WorkProgress, so calling it never starts a server. Implementations must be safe
// for concurrent use. A nil fn means no progress is known.
type LSPProgressFn = func(uri string) []string

// lspProgress resolves fn for uri, treating a nil fn as reporting nothing.
func lspProgress(fn LSPProgressFn, uri string) []string {
	if fn == nil {
		return nil
	}
	return fn(uri)
}

// LSPCheckFn reports whether the language server that would serve uri has a
// background build check in flight (rust-analyzer's flycheck). Such a check is
// not indexing, so it is absent from LSPProgressFn's titles, but it publishes its
// diagnostics after the empty report that precedes it: an empty snapshot taken
// while it runs is not the server's last word. Wired to the routing proxy's
// resolution-only CheckInFlight, so calling it never starts a server.
// Implementations must be safe for concurrent use. A nil fn means no check is
// known, which is the old behaviour.
type LSPCheckFn = func(uri string) bool

// lspCheck resolves fn for uri, treating a nil fn as reporting no check.
func lspCheck(fn LSPCheckFn, uri string) bool {
	if fn == nil {
		return false
	}
	return fn(uri)
}

// warmupElapsedSuffix renders the elapsed-time parenthetical for a warming note
// — " (~4s elapsed)" — rounded to whole seconds, or "" when the rounded elapsed
// time is zero (nothing useful to report).
func warmupElapsedSuffix(elapsed time.Duration) string {
	rounded := elapsed.Round(time.Second)
	if rounded <= 0 {
		return ""
	}
	return fmt.Sprintf(" (~%s elapsed)", rounded)
}

// roundedDuration renders a budget at a precision a human reads rather than the
// raw monotonic figure: whole seconds from a second up, milliseconds below it.
// Without it a caller that supplied its own deadline is told the server "did
// not answer within 999.997166ms".
func roundedDuration(d time.Duration) time.Duration {
	if d >= time.Second {
		return d.Round(time.Second)
	}
	return d.Round(time.Millisecond)
}

// staleIndexSuffix appends the stale-index notice to a fallback banner when the
// index's most recent cycle failed, or returns "" when it succeeded.
//
// It reuses indexHealthNote rather than restating the wording, so the six
// topology_* query tools and these fallbacks can never drift apart about what a
// failing index means. health is passed in rather than read here so the rule is
// testable without a store.
func staleIndexSuffix(health topology.Health, now time.Time) string {
	if note := indexHealthNote(health, now); note != "" {
		return " " + note
	}
	return ""
}

// staleIndexSuffixFor is staleIndexSuffix for a store accessor: a nil or absent
// store says nothing about index health, so the banner stays as it was.
func staleIndexSuffixFor(store *topology.Store, now time.Time) string {
	if store == nil {
		return ""
	}
	return staleIndexSuffix(store.Health(), now)
}

// topologyFallbackNoteFor picks the fallback banner for a symbol-query tool
// that has no attempt budget to report — the server answered, just not with
// anything usable. See topologyFallbackNoteWhen for the timed-out variant.
func topologyFallbackNoteFor(store *topology.Store, fn LSPWarmupFn, uri string) string {
	return topologyFallbackNoteWhen(fallbackLSPUnavailable, store, fn, uri, 0)
}

// topologyFallbackNoteWhen picks the fallback banner for a symbol-query tool
// from WHY the language server did not answer: the warming variant when the
// server that would own uri is still completing its handshake (so the agent
// retries instead of concluding the LSP is broken), then the timed-out variant
// when the server is up and merely missed its attempt budget, else
// topologyFallbackNote — byte-identical to the historical text — for the
// genuinely-unavailable case.
//
// The timed-out variant is the trade-off owed to the agent WHERE IT READS
// IT: the attempt is now bounded well inside the tool's budget so the index has
// time to answer, which means a server slower than that budget — one that would
// previously have answered — now yields an approximate index result. Calling
// that "LSP unavailable" argues for exactly the wrong conclusion (the server is
// broken, stop using semantic tools) instead of the right one (retry shortly).
func topologyFallbackNoteWhen(reason symbolFallbackReason, store *topology.Store, fn LSPWarmupFn, uri string, waited time.Duration) string {
	warming, elapsed := lspWarmup(fn, uri)
	stale := staleIndexSuffixFor(store, time.Now())
	switch {
	case warming:
		return fmt.Sprintf("[topology fallback — LSP still warming%s; results are approximate and may be stale; "+
			"semantic tools will answer once it is ready — retry shortly. source=topology, mode=indexed-approximate]%s",
			warmupElapsedSuffix(elapsed), stale)
	case reason == fallbackLSPTimedOut && waited > 0:
		return fmt.Sprintf("[topology fallback — LSP did not answer within %s; results are approximate and may be "+
			"stale. source=topology, mode=indexed-approximate]%s", roundedDuration(waited), stale)
	default:
		return topologyFallbackNote + stale
	}
}

// activeTopology resolves the caller's store from a nil-safe accessor.
func activeTopology(ctx context.Context, fn topologyStoreFn) *topology.Store {
	if fn == nil {
		return nil
	}
	return fn(ctx)
}

// topologyNoIndexMessage is the single response every topology_* tool returns
// when the accessor yields no index for the caller's root. It names every cause
// plumb can produce — topology disabled for the project, the daemon already
// holding its limit of open indexes, or an index that could not be opened —
// rather than asserting one: the tool sees only the nil store, and a caller
// pinned to a project with none open and the pool at its limit gets nil for a
// different reason than a project with [topology] enabled = false. It stays
// deliberately distinct from a successful query that matched nothing, so an
// agent is never told topology is off while it is indexed and working.
func topologyNoIndexMessage() string {
	return "no topology index is available for this session, so there is nothing to report\n" +
		"Either [topology] enabled = false for this project (set it true in .plumb/config.toml or ~/.config/plumb/config.toml), " +
		"or the daemon already holds its limit of open indexes and this project had none open (retry after another workspace's session goes idle), " +
		"or the index could not be opened (see `plumb doctor`)."
}

// filterTopologyByName returns nodes whose name contains query (case-insensitive),
// mirroring the substring matching of workspace_symbols' in-file LSP path.
func filterTopologyByName(nodes []topology.Node, query string) []topology.Node {
	q := strings.ToLower(query)
	out := make([]topology.Node, 0, len(nodes))
	for _, n := range nodes {
		if strings.Contains(strings.ToLower(n.Name), q) {
			out = append(out, n)
		}
	}
	return out
}

// formatTopologyMatches renders a name-lookup fallback result prefixed with
// note (topologyFallbackNote or its warming variant).
func formatTopologyMatches(note, header string, nodes []topology.Node) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s\n%s:\n\n", note, header)
	if len(nodes) == 0 {
		sb.WriteString("(no matching symbols in the index)\n")
		return sb.String()
	}
	for _, n := range nodes {
		fmt.Fprintf(&sb, "- %s (%s) at %s:%d\n", n.Name, string(n.Kind), n.Path, n.StartLine)
	}
	return sb.String()
}

// topologyFillNote prefixes a result that SUPPLEMENTS an available-but-empty LSP
// answer with index hits — distinct from topologyFallbackNote, which is for when
// the language server errored or timed out. The server is up here; a lazy server
// (zls and the other on-demand indexers) simply had not analysed the matching
// files yet, so the Map fills the gap rather than reporting a false "not found".
const topologyFillNote = "[topology fill — the language server returned no matches; supplementing from the index. source=topology, mode=indexed-approximate]"

// formatTopologyFill renders index hits that supplement an empty LSP result.
//
// A fill's hits ARE the answer (the server is up, it simply had not analysed the
// file yet), so a failing index makes them exactly as untrustworthy as a fallback's:
// the stale-index clause goes inside the banner for the same reason.
func formatTopologyFill(store *topology.Store, header string, nodes []topology.Node) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s%s\n%s:\n\n", topologyFillNote, staleIndexSuffixFor(store, time.Now()), header)
	for _, n := range nodes {
		fmt.Fprintf(&sb, "- %s (%s) at %s:%d\n", n.Name, string(n.Kind), n.Path, n.StartLine)
	}
	return sb.String()
}

// topologyDefinitionNote prefixes the get_definition fallback. It is deliberately
// explicit that the location is the symbol's DECLARATION line found by name, not
// the precise cursor target a language server would jump to: the index has no
// position-level go-to-definition, only declaration sites.
const topologyDefinitionNote = "[topology fallback — language server unavailable; located by symbol name, declaration line not cursor offset. source=topology, mode=indexed-approximate]"

// topologyDefinitionNoteFor picks the get_definition fallback banner: the
// warming variant when the server that would own uri is still completing its
// handshake, else topologyDefinitionNote — byte-identical to the historical
// text — for the genuinely-unavailable case.
func topologyDefinitionNoteFor(store *topology.Store, fn LSPWarmupFn, uri string) string {
	warming, elapsed := lspWarmup(fn, uri)
	stale := staleIndexSuffixFor(store, time.Now())
	if !warming {
		return topologyDefinitionNote + stale
	}
	return fmt.Sprintf("[topology fallback — language server still warming%s; located by symbol name, "+
		"declaration line not cursor offset; semantic tools will answer once it is ready — retry shortly. "+
		"source=topology, mode=indexed-approximate]%s",
		warmupElapsedSuffix(elapsed), stale)
}

// topologyDefinitionFallback resolves name to its declaration site(s) in the
// index and formats them prefixed with note (topologyDefinitionNote or its
// warming variant), or returns ("", false) when topology is unavailable or
// the name is unknown. get_definition uses it when the language server is
// unavailable (still warming, or erroring): approximate — the declaration line,
// not the exact definition the LSP would resolve — but it keeps navigation
// working while the server warms. A dotted name (ReceiverType.MethodName) retries
// on its final segment, mirroring the LSP name resolver.
func topologyDefinitionFallback(ctx context.Context, fn topologyStoreFn, note, name string) (string, bool) {
	store := activeTopology(ctx, fn)
	if store == nil {
		return "", false
	}
	nodes, err := store.ResolveNodes(ctx, name, topology.NodeHint{})
	if err != nil || len(nodes) == 0 {
		if base := symbolBaseSegment(name); base != name {
			nodes, err = store.ResolveNodes(ctx, base, topology.NodeHint{})
		}
	}
	if err != nil || len(nodes) == 0 {
		return "", false
	}
	return formatTopologyDefinition(note, name, nodes), true
}

// formatTopologyDefinition renders a name-resolved definition fallback.
func formatTopologyDefinition(note, name string, nodes []topology.Node) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s\nDeclaration of %q:\n\n", note, name)
	for _, n := range nodes {
		fmt.Fprintf(&sb, "- %s (%s) at %s:%d\n", n.Name, string(n.Kind), n.Path, n.StartLine)
	}
	return sb.String()
}

// symbolBaseSegment returns the final dot-separated segment of name (the method
// name in ReceiverType.MethodName), or name itself when undotted.
func symbolBaseSegment(name string) string {
	if i := strings.LastIndexByte(name, '.'); i >= 0 && i < len(name)-1 {
		return name[i+1:]
	}
	return name
}
