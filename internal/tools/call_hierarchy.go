package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/topology"
)

var callHierarchySchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "uri": {
      "type": "string",
      "description": "File: absolute path, file:// URI, or workspace-relative."
    },
    "line": {
      "type": "integer",
      "description": "Zero-based line; only without symbol_name."
    },
    "character": {
      "type": "integer",
      "description": "Zero-based column; only without symbol_name."
    },
    "symbol_name": {
      "type": "string",
      "description": "Preferred over line/character: a plain name or Type.Method."
    },
    "direction": {
      "type": "string",
      "enum": ["incoming", "outgoing", "both"],
      "description": "callers (incoming), callees (outgoing), or both (default)."
    }
  },
  "required": ["uri"],
  "additionalProperties": false
}`)

// CallHierarchy implements the call_hierarchy MCP tool.
type CallHierarchy struct {
	client    lsp.Client
	timeout   time.Duration
	topo      topologyStoreFn // optional; topology call-graph fallback when no call hierarchy item resolves
	warmup    LSPWarmupFn     // optional; distinguishes a still-warming server from a genuine failure
	ws        WorkspaceFn     // may be nil; anchors a workspace-relative uri to the pinned root
	contested ContestedFn     // may be nil; refuses a relative uri once the pin is contested
	caps      CapabilitiesFn  // may be nil; the capabilities of the server that owns a uri (see WithCapabilities)
	progress  LSPProgressFn   // may be nil; the work-done progress the server that owns a uri reports (see WithLSPProgress)
}

// NewCallHierarchy creates a CallHierarchy tool.
func NewCallHierarchy(client lsp.Client, timeout time.Duration) *CallHierarchy {
	return &CallHierarchy{client: client, timeout: timeout}
}

// WithTopologyFallback wires the topology store so the tool can answer from the
// indexed call graph when the language server resolves no call hierarchy item:
// zls does not implement textDocument/prepareCallHierarchy at all, and any other
// server can find nothing at a given position. Nil-safe.
func (t *CallHierarchy) WithTopologyFallback(fn topologyStoreFn) *CallHierarchy {
	t.topo = fn
	return t
}

// WithLSPWarmup wires the warm-up probe so a cold-LSP failure says the server
// is still warming (and names what answers now) instead of reading as a hard
// failure. Nil-safe.
func (t *CallHierarchy) WithLSPWarmup(fn LSPWarmupFn) *CallHierarchy {
	t.warmup = fn
	return t
}

// WithLSPProgress wires the work-done progress probe so an empty answer from a
// server that declared call hierarchy says it is still indexing, naming the work
// the server reported, rather than only that it may be. Nil-safe: without it the
// answer keeps the caveat that plumb cannot tell.
func (t *CallHierarchy) WithLSPProgress(fn LSPProgressFn) *CallHierarchy {
	t.progress = fn
	return t
}

// WithWorkspace anchors a relative uri to the pinned workspace root. Nil-safe.
func (t *CallHierarchy) WithWorkspace(ws WorkspaceFn) *CallHierarchy {
	t.ws = ws
	return t
}

// WithContested wires the contested-pin reporter so a RELATIVE uri is refused
// once the pin is contested (issue #182). Nil-safe.
func (t *CallHierarchy) WithContested(fn ContestedFn) *CallHierarchy {
	t.contested = fn
	return t
}

func (t *CallHierarchy) Name() string                 { return "call_hierarchy" }
func (t *CallHierarchy) InputSchema() json.RawMessage { return callHierarchySchema }
func (t *CallHierarchy) Description() string {
	return "Callers (incoming) and callees (outgoing) of a symbol. Prefer uri + symbol_name; a raw position is the fallback and snaps to the enclosing symbol. Without LSP call-hierarchy support (e.g. zls) it falls back to the topology call graph, marked source=topology."
}

type callHierarchyArgs struct {
	URI        string  `json:"uri"`
	Line       *uint32 `json:"line"`
	Character  *uint32 `json:"character"`
	SymbolName string  `json:"symbol_name"`
	Direction  string  `json:"direction,omitempty"`
}

// callHierarchyQuery is a request resolved to a concrete cursor position — from
// a raw line/character, a resolved symbol_name, or a snap — so the internal
// render/topology/snap helpers never re-derive a position.
type callHierarchyQuery struct {
	uri       string
	line      uint32
	character uint32
	direction string
	// symbolName is set only when plumb resolved line/character from a
	// symbol_name argument, so a server rejection is explained as a stale symbol
	// tree rather than as bad coordinates the caller never passed.
	symbolName string
}

func parseCallHierarchyArgs(raw json.RawMessage) (callHierarchyArgs, error) {
	var a callHierarchyArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return a, fmt.Errorf("call_hierarchy: invalid arguments: %w", err)
	}
	if a.URI == "" {
		return a, errors.New("call_hierarchy: uri must not be empty")
	}
	if a.Direction == "" {
		a.Direction = "both"
	}
	return a, nil
}

// Execute deliberately does NOT route through executeLSPQuery, the skeleton the
// other three position-taking query tools share. That skeleton shadows ctx with
// the LSP deadline and hands the shadowed context onward, which is exactly the
// slow-LSP fallback defect: call_hierarchy is the one of the four wired with a topology
// fallback, so its fallback ran on an already-expired context (topology's
// safeExtract refuses to start a parse on one) with no headroom left to run in,
// and the tool surfaced the very timeout the fallback exists to replace.
//
// ctx below is the tool's own budget — unchanged, the same withLSPDeadline bound
// it always had — and lspCtx bounds only the server attempt.
func (t *CallHierarchy) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	a, err := parseCallHierarchyArgs(args)
	if err != nil {
		return "", err
	}
	uri, rerr := toFileURIAnchored(ctx, a.URI, t.ws, t.contested)
	if rerr != nil {
		return "", fmt.Errorf("call_hierarchy: %w", rerr)
	}
	ctx, lspCtx, cancel, waited := fallbackDeadlines(ctx, t.timeout)
	defer cancel()
	if a.SymbolName != "" {
		return t.executeByName(ctx, lspCtx, waited, uri, a.SymbolName, a.Direction)
	}
	if a.Line == nil || a.Character == nil {
		return "", errors.New("call_hierarchy: either symbol_name or both line and character are required")
	}
	q := callHierarchyQuery{uri: uri, line: *a.Line, character: *a.Character, direction: a.Direction}
	return t.executeByPosition(ctx, lspCtx, waited, q, true)
}

// executeByName resolves the symbol by name against the file's document symbols
// and queries at its SelectionRange.Start — the off-by-one-proof path shared
// with find_references and get_definition. Multiple matches are rendered in
// turn.
func (t *CallHierarchy) executeByName(ctx, lspCtx context.Context, waited time.Duration, uri, name, direction string) (string, error) {
	syms, err := t.client.DocumentSymbols(lspCtx, protocol.DocumentSymbolParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri},
	})
	if err != nil {
		if werr := coldLSPWarmingErr("call_hierarchy", t.warmup, uri); werr != nil {
			return "", werr
		}
		return "", lspTimeoutErr("call_hierarchy", waited, fmt.Errorf("resolving symbol %q: %w", name, err))
	}
	matches := resolveSymbolsByName(syms, name)
	if len(matches) == 0 {
		return fmt.Sprintf("No symbol named %q in %s.%s", name, uri, didYouMean(suggestSymbols(syms, name))), nil
	}
	if len(matches) == 1 {
		return t.executeByPosition(ctx, lspCtx, waited, queryForSymbol(uri, matches[0], direction, name), false)
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Call hierarchy for %q (%d symbol matches):\n", name, len(matches))
	for _, sym := range matches {
		fmt.Fprintf(&sb, "\n## %s (%s) line %d\n\n", sym.Name, symbolKindName(sym.Kind), sym.SelectionRange.Start.Line+1)
		result, err := t.executeByPosition(ctx, lspCtx, waited, queryForSymbol(uri, sym, direction, name), false)
		if err != nil {
			fmt.Fprintf(&sb, "(error: %v)\n", err)
			continue
		}
		sb.WriteString(result)
	}
	return sb.String(), nil
}

// queryForSymbol builds a query at a resolved symbol's identifier position. name
// is the symbol_name the caller passed, recorded so a failure is reported as a
// name resolution rather than as a coordinate the caller chose.
func queryForSymbol(uri string, sym protocol.DocumentSymbol, direction, name string) callHierarchyQuery {
	return callHierarchyQuery{
		uri:        uri,
		line:       sym.SelectionRange.Start.Line,
		character:  sym.SelectionRange.Start.Character,
		direction:  direction,
		symbolName: name,
	}
}

// executeByPosition takes both contexts: lspCtx bounds the server attempt, ctx
// is the tool's live budget and is what the topology fallback parses on. Once
// the server HAS resolved an item the fallback is out of the picture, so
// renderLSP gets ctx — the follow-up incoming/outgoing calls keep exactly the
// budget they had before the fallback deadline was added, and the warm path is unchanged.
func (t *CallHierarchy) executeByPosition(ctx, lspCtx context.Context, waited time.Duration, q callHierarchyQuery, allowSnap bool) (string, error) {
	items, err := t.client.PrepareCallHierarchy(lspCtx, protocol.PrepareCallHierarchyParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: q.uri},
		Position:     protocol.Position{Line: q.line, Character: q.character},
	})
	if err != nil || len(items) == 0 {
		// The server resolved no call-hierarchy item: it may not implement
		// prepareCallHierarchy at all, or it may have found nothing at this position.
		// Its own declaration says which (see support), and the answer claims no more
		// than that. Try the topology call graph before snapping or surfacing the
		// original error / empty result.
		//
		// The declaration is read only where a banner prints it. Reading it can start
		// the owning server and wait out its start grace (CapabilitiesFor on the
		// routing proxy), and most paths through here print nothing: a failed request,
		// a position that missed, a symbol the graph cannot resolve, a type. Those
		// must not pay for, or provoke, a respawn.
		sup := func() callHierarchyClaim { return t.support(ctx, q.uri, err) }
		if out, ok := t.topologyCallHierarchy(ctx, lspCtx, q, sup); ok {
			return out, nil
		}
		if err != nil {
			if allowSnap && isPositionMissErr(err) {
				return t.snapAndRetry(ctx, lspCtx, waited, q)
			}
			return "", queryErr("call_hierarchy", q.symbolName, err)
		}
		return sup().emptyResult() + coldLSPEmptyNote(t.warmup, q.uri), nil
	}
	return t.renderLSP(ctx, q, items[0])
}

// snapAndRetry recovers from a raw position that missed an identifier: it
// resolves the enclosing document symbol and re-queries once at its
// SelectionRange.Start (topology fallback already tried and unavailable). When
// nothing encloses the line it returns an actionable error naming nearby
// symbols. The retry passes allowSnap=false so a snap can never recurse.
func (t *CallHierarchy) snapAndRetry(ctx, lspCtx context.Context, waited time.Duration, q callHierarchyQuery) (string, error) {
	snapped, syms, ok := snapPosition(lspCtx, t.client, q.uri, q.line)
	if !ok {
		return "", positionMissErr("call_hierarchy", q.uri, q.line, syms)
	}
	snappedQ := q
	snappedQ.line = snapped.Line
	snappedQ.character = snapped.Character
	out, err := t.executeByPosition(ctx, lspCtx, waited, snappedQ, false)
	if err != nil {
		return "", err
	}
	return snapNotice(q.uri, q.line, q.character, snapped.Line) + out, nil
}

// callRef is one rendered call-hierarchy entry (a caller or a callee), shared by
// the LSP and topology paths so both dedup and format identically. line is
// 1-based for display.
type callRef struct {
	name string
	kind string
	uri  string
	line int
}

// renderLSP formats the authoritative language-server call hierarchy.
func (t *CallHierarchy) renderLSP(ctx context.Context, q callHierarchyQuery, item protocol.CallHierarchyItem) (string, error) {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Call hierarchy for %s (%s) at %s:%d\n\n",
		item.Name, symbolKindName(item.Kind), item.URI, item.Range.Start.Line+1)

	if q.direction == "incoming" || q.direction == "both" {
		incoming, err := t.client.IncomingCalls(ctx, protocol.CallHierarchyIncomingCallsParams{Item: item})
		if err != nil {
			return "", lspTimeoutErr("call_hierarchy", t.timeout, fmt.Errorf("incoming: %w", err))
		}
		writeCallHierarchySection(&sb, "Callers (incoming)", incomingTargets(incoming))
	}
	if q.direction == "outgoing" || q.direction == "both" {
		outgoing, err := t.client.OutgoingCalls(ctx, protocol.CallHierarchyOutgoingCallsParams{Item: item})
		if err != nil {
			return "", lspTimeoutErr("call_hierarchy", t.timeout, fmt.Errorf("outgoing: %w", err))
		}
		writeCallHierarchySection(&sb, "Callees (outgoing)", outgoingTargets(outgoing))
	}
	return strings.TrimRight(sb.String(), "\n") + "\n", nil
}

func incomingTargets(in []protocol.CallHierarchyIncomingCall) []callRef {
	refs := make([]callRef, 0, len(in))
	for _, c := range in {
		refs = append(refs, callRef{
			name: c.From.Name, kind: symbolKindName(c.From.Kind),
			uri: c.From.URI, line: int(c.From.Range.Start.Line) + 1,
		})
	}
	return refs
}

func outgoingTargets(out []protocol.CallHierarchyOutgoingCall) []callRef {
	refs := make([]callRef, 0, len(out))
	for _, c := range out {
		refs = append(refs, callRef{
			name: c.To.Name, kind: symbolKindName(c.To.Kind),
			uri: c.To.URI, line: int(c.To.Range.Start.Line) + 1,
		})
	}
	return refs
}

// writeCallHierarchySection renders one direction's entries under a heading,
// deduplicating by (name, uri, line). A language server may report the same
// callee once per call site (sourcekit-lsp does for a repeatedly-used property
// getter); the dedup collapses those to one line.
func writeCallHierarchySection(sb *strings.Builder, heading string, refs []callRef) {
	fmt.Fprintf(sb, "## %s\n\n", heading)
	if len(refs) == 0 {
		sb.WriteString("  (none)\n\n")
		return
	}
	seen := make(map[string]bool, len(refs))
	for _, r := range refs {
		key := fmt.Sprintf("%s\x00%s\x00%d", r.name, r.uri, r.line)
		if seen[key] {
			continue
		}
		seen[key] = true
		fmt.Fprintf(sb, "- %s (%s) at %s:%d\n", r.name, r.kind, r.uri, r.line)
	}
	sb.WriteString("\n")
}

// topologyCallHierarchy reconstructs a call hierarchy when the language server
// resolved no item (zls has no prepareCallHierarchy; any server can find nothing
// at a position). Callers come from the language server's own find_references,
// mapped to the enclosing symbol at each call site — this catches callers the
// topology call graph misses (e.g. calls inside Zig `test "…" {}` blocks).
// Callees come from the topology call graph, since references cannot answer
// "what does this call". sup yields what the server declared about call
// hierarchy, and the banner says no more than that; it is called only once the
// reconstruction is certain to print one (see executeByPosition). ok is false when
// neither source can resolve the symbol, so the caller keeps the original LSP
// behaviour.
func (t *CallHierarchy) topologyCallHierarchy(ctx, lspCtx context.Context, q callHierarchyQuery, sup func() callHierarchyClaim) (string, bool) {
	store := activeTopology(ctx, t.topo)
	if store == nil {
		return "", false
	}
	centre, ok := topologyCentre(ctx, store, q.uri, q.line)
	if !ok {
		return "", false
	}
	if centre.Kind == topology.KindType || centre.Kind == topology.KindClass {
		// A type has no call hierarchy in any language server, so the server's
		// empty answer here is about the symbol, not the server. Reconstructing
		// "callers" of a type would list its uses under the wrong heading.
		return fmt.Sprintf("%s (%s) at %s:%d is a type, not a function or method, so it has no call hierarchy. "+
			"For the types it implements, embeds or is implemented by, use type_hierarchy; "+
			"for every place it is used, use find_references; "+
			"for the callers of one of its methods, run call_hierarchy on that method.\n",
			centre.Name, string(centre.Kind), centre.Path, centre.StartLine), true
	}
	includeDerived := store.DerivedCallsAdmittedFor(ctx, centre.ID)
	var sb strings.Builder
	// The stale-index clause matters MOST here: this answer is a relationship list,
	// and "no callers" from a failing index is the absence answer that misleads most
	// (a reviewer picked this site first for exactly that reason).
	fmt.Fprintf(&sb, "Call hierarchy for %s (%s) at %s:%d "+
		"(reconstructed — %s; "+
		"callers via LSP references, callees via topology; approximate)%s\n\n",
		centre.Name, string(centre.Kind), centre.Path, centre.StartLine,
		sup().reconstructedCause(), staleIndexSuffixFor(store, time.Now()))
	if q.direction == "incoming" || q.direction == "both" {
		// lspCallers takes the ATTEMPT context, not the live one: a server that
		// never answers has already spent lspCtx, so this returns nil at once
		// and the topology call graph answers. On ctx it would block for the
		// rest of the budget and leave nothing for the graph query below.
		callers := t.lspCallers(lspCtx, q)
		if callers == nil {
			callers = topologyCallRefs(ctx, store, centre, topology.DirectionInward, includeDerived)
		}
		writeCallHierarchySection(&sb, "Callers (incoming)", callers)
	}
	if q.direction == "outgoing" || q.direction == "both" {
		writeCallHierarchySection(&sb, "Callees (outgoing)",
			topologyCallRefs(ctx, store, centre, topology.DirectionOutward, includeDerived))
	}
	return strings.TrimRight(sb.String(), "\n") + "\n", true
}

// lspCallers reconstructs the callers of the symbol at the query position from
// the language server's find_references: each reference (excluding the
// declaration) is mapped to the enclosing symbol in its file, so the result is
// named callers rather than bare call sites. Returns nil when the server has no
// references for the position (the caller then falls back to topology).
func (t *CallHierarchy) lspCallers(ctx context.Context, q callHierarchyQuery) []callRef {
	locs, err := t.client.References(ctx, protocol.ReferenceParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: q.uri},
		Position:     protocol.Position{Line: q.line, Character: q.character},
		Context:      protocol.ReferenceContext{IncludeDeclaration: false},
	})
	if err != nil || len(locs) == 0 {
		return nil
	}
	symsByURI := make(map[string][]protocol.DocumentSymbol)
	refs := make([]callRef, 0, len(locs))
	for _, l := range locs {
		syms, ok := symsByURI[l.URI]
		if !ok {
			syms, _ = t.client.DocumentSymbols(ctx, protocol.DocumentSymbolParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: l.URI},
			})
			symsByURI[l.URI] = syms
		}
		if enc := deepestEnclosingDocSymbol(syms, l.Range.Start.Line); enc != nil {
			refs = append(refs, callRef{
				name: enc.Name, kind: symbolKindName(enc.Kind),
				uri: l.URI, line: int(enc.SelectionRange.Start.Line) + 1,
			})
			continue
		}
		refs = append(refs, callRef{
			name: "(call site)", kind: "reference",
			uri: l.URI, line: int(l.Range.Start.Line) + 1,
		})
	}
	return refs
}

// topologyCentre maps a file position to the smallest enclosing indexed symbol,
// re-parsing the current file to find the name then resolving it (with edges) in
// the persisted graph.
func topologyCentre(ctx context.Context, store *topology.Store, uri string, line uint32) (topology.Node, bool) {
	nodes, err := store.ExtractFile(ctx, uri)
	if err != nil || len(nodes) == 0 {
		return topology.Node{}, false
	}
	enc := enclosingNode(nodes, line)
	if enc.Name == "" {
		return topology.Node{}, false
	}
	cands, err := store.ResolveNodes(ctx, enc.Name,
		topology.NodeHint{PathSubstr: filepath.Base(paths.URIToPath(uri))})
	if err != nil || len(cands) == 0 {
		return topology.Node{}, false
	}
	centre := cands[0]
	for _, c := range cands {
		if c.StartLine == enc.StartLine {
			centre = c
			break
		}
	}
	return centre, true
}

// enclosingNode returns the smallest node whose 1-based line range contains the
// 0-based line, or a zero Node when none do.
func enclosingNode(nodes []topology.Node, line uint32) topology.Node {
	target := int(line) + 1
	var best topology.Node
	bestSpan := math.MaxInt
	for _, n := range nodes {
		if n.StartLine <= target && target <= n.EndLine {
			if span := n.EndLine - n.StartLine; span < bestSpan {
				bestSpan = span
				best = n
			}
		}
	}
	return best
}

// topologyCallRefs follows "calls" edges one hop from centre in dir (inward =
// callers, outward = callees) and returns the neighbour nodes as call entries.
func topologyCallRefs(ctx context.Context, store *topology.Store, centre topology.Node, dir topology.Direction, includeDerived bool) []callRef {
	nb, err := store.ExploreFrom(ctx, centre, topology.ExploreOpts{
		Depth:               1,
		MaxNodes:            200,
		MaxBytes:            50000,
		IncludeSource:       "none",
		EdgeKinds:           []string{string(topology.EdgeCalls)},
		Direction:           dir,
		IncludeDerivedCalls: includeDerived,
	})
	if err != nil || nb == nil {
		return nil
	}
	refs := make([]callRef, 0, len(nb.Nodes))
	for _, n := range nb.Nodes {
		refs = append(refs, callRef{name: n.Name, kind: string(n.Kind), uri: n.Path, line: n.StartLine})
	}
	return refs
}
