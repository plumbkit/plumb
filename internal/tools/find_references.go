package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/cache"
	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/textfmt"
)

var findReferencesSchema = json.RawMessage(`{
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
      "description": "Preferred over line/character: a plain name or Type.Method, resolved against the file's symbols."
    },
    "include_declaration": {
      "type": "boolean",
      "description": "Include the symbol's own declaration (default true)."
    }
  },
  "required": ["uri"],
  "additionalProperties": false
}`)

// FindReferences returns all usages of a symbol across the workspace.
// Each result includes the source line text so callers do not need to
// open each referenced file separately.
// Accepts either a file position (line+character) or a symbol_name.
//
// Concurrency: Execute is safe for concurrent use.
type FindReferences struct {
	client    lsp.Client
	cache     *cache.Cache
	ttl       time.Duration
	timeout   time.Duration
	warmup    LSPWarmupFn      // optional; rewrites a cold-LSP failure into a still-warming advisory
	ws        WorkspaceFn      // may be nil; anchors a workspace-relative uri to the pinned root
	contested ContestedFn      // may be nil; refuses a relative uri once the pin is contested
	docs      DocumentObserver // may be nil; told of each document opened and closed
	xcode     XcodeHintFn
	proof     XcodeProofFn
}

// WithLSPWarmup wires the warm-up probe so a failure against a still-warming
// server says so (and names what answers now) instead of showing the 0-based
// coordinate hint, which would mislead there. Nil-safe.
func (t *FindReferences) WithLSPWarmup(fn LSPWarmupFn) *FindReferences {
	t.warmup = fn
	return t
}

// WithXcodeHint wires guidance for empty SourceKit-LSP results in bare Xcode projects.
func (t *FindReferences) WithXcodeHint(fn XcodeHintFn) *FindReferences {
	t.xcode = fn
	return t
}

// WithXcodeProof records non-empty SourceKit-LSP reference results.
func (t *FindReferences) WithXcodeProof(fn XcodeProofFn) *FindReferences {
	t.proof = fn
	return t
}

func NewFindReferences(client lsp.Client, c *cache.Cache, ttl, timeout time.Duration) *FindReferences {
	return &FindReferences{client: client, cache: c, ttl: ttl, timeout: timeout}
}

// WithWorkspace anchors a relative uri to the pinned workspace root. Nil-safe.
func (t *FindReferences) WithWorkspace(ws WorkspaceFn) *FindReferences {
	t.ws = ws
	return t
}

// WithContested wires the contested-pin reporter so a RELATIVE uri is refused
// once the pin is contested (issue #182). Nil-safe.
func (t *FindReferences) WithContested(fn ContestedFn) *FindReferences {
	t.contested = fn
	return t
}

// WithDocumentObserver wires the diagnostics cache to be told of the document
// this tool opens and closes, so a server that clears a document when it is
// closed (pyright) is not read as having found the file clean. Nil-safe.
func (t *FindReferences) WithDocumentObserver(docs DocumentObserver) *FindReferences {
	t.docs = docs
	return t
}

// Documents returns the observer wired by WithDocumentObserver, nil when none is.
// A registration test reads it: leaving the wiring out changes nothing a tool
// call shows until a server clears a closed document and a file reads as clean.
func (t *FindReferences) Documents() DocumentObserver { return t.docs }

func (t *FindReferences) Name() string                 { return "find_references" }
func (t *FindReferences) InputSchema() json.RawMessage { return findReferencesSchema }
func (t *FindReferences) Description() string {
	return "Every reference to a symbol across the workspace: path, line and source line per site. Prefer uri + symbol_name; a raw position is the fallback and snaps to the enclosing symbol."
}

type findReferencesArgs struct {
	URI                string  `json:"uri"`
	Line               *uint32 `json:"line"`
	Character          *uint32 `json:"character"`
	SymbolName         string  `json:"symbol_name"`
	IncludeDeclaration *bool   `json:"include_declaration"`
}

func (t *FindReferences) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var a findReferencesArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("find_references: invalid arguments: %w", err)
	}
	if a.URI == "" {
		return "", badArgument(errors.New("find_references: uri is required"))
	}
	var rerr error
	a.URI, rerr = toFileURIAnchored(ctx, a.URI, t.ws, t.contested)
	if rerr != nil {
		return "", fmt.Errorf("find_references: %w", rerr)
	}

	includeDecl := true
	if a.IncludeDeclaration != nil {
		includeDecl = *a.IncludeDeclaration
	}

	ctx, cancel := withLSPDeadline(ctx, t.timeout)
	defer cancel()

	if a.SymbolName != "" {
		return t.executeByName(ctx, a.URI, a.SymbolName, includeDecl)
	}

	if a.Line == nil || a.Character == nil {
		return "", errors.New("find_references: either symbol_name or both line and character are required")
	}
	return t.executeByPosition(ctx, a.URI, *a.Line, *a.Character, includeDecl)
}

func (t *FindReferences) executeByName(ctx context.Context, uri, name string, includeDecl bool) (string, error) {
	key := uri + ":docSymbols"
	var syms []protocol.DocumentSymbol
	if t.cache != nil {
		if v, ok := t.cache.Get(key); ok {
			syms = v.([]protocol.DocumentSymbol)
		}
	}
	if syms == nil {
		var err error
		syms, err = t.client.DocumentSymbols(ctx, protocol.DocumentSymbolParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri},
		})
		if err != nil {
			if werr := coldLSPWarmingErr("find_references", t.warmup, uri); werr != nil {
				return "", werr
			}
			return "", lspTimeoutErr("find_references", t.timeout, fmt.Errorf("resolving symbol %q: %w", name, err))
		}
		if t.cache != nil {
			t.cache.Set(key, syms, t.ttl)
		}
	}

	matches := resolveSymbolsByName(syms, name)
	if len(matches) == 0 {
		return appendXcodeHint(ctx, fmt.Sprintf("No symbol named %q in %s.%s", name, uri, didYouMean(suggestSymbols(syms, name))), uri, t.xcode), nil
	}

	closeDoc := t.openFileForRefs(ctx, uri)
	defer closeDoc()

	if len(matches) == 1 {
		sym := matches[0]
		return t.queryReferences(ctx, uri, sym.SelectionRange.Start.Line, sym.SelectionRange.Start.Character, includeDecl, false, name)
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "References for %q (%d symbol matches):\n", name, len(matches))
	for _, sym := range matches {
		fmt.Fprintf(&sb, "\n## %s (%s) line %d\n\n", sym.Name, symbolKindName(sym.Kind), sym.SelectionRange.Start.Line+1)
		result, err := t.queryReferences(ctx, uri, sym.SelectionRange.Start.Line, sym.SelectionRange.Start.Character, includeDecl, false, name)
		if err != nil {
			fmt.Fprintf(&sb, "(error: %v)\n", err)
			continue
		}
		sb.WriteString(result)
	}
	return sb.String(), nil
}

func (t *FindReferences) executeByPosition(ctx context.Context, uri string, line, character uint32, includeDecl bool) (string, error) {
	closeDoc := t.openFileForRefs(ctx, uri)
	defer closeDoc()
	return t.queryReferences(ctx, uri, line, character, includeDecl, true, "")
}

// queryReferences queries the server at line/character. symbolName is non-empty
// only when plumb resolved that position from a symbol_name argument, which
// selects the failure hint (see queryErr).
func (t *FindReferences) queryReferences(ctx context.Context, uri string, line, character uint32, includeDecl, allowSnap bool, symbolName string) (string, error) {
	locs, err := retryOnServerNotReady(ctx, func() ([]protocol.Location, error) {
		return t.client.References(ctx, protocol.ReferenceParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri},
			Position:     protocol.Position{Line: line, Character: character},
			Context:      protocol.ReferenceContext{IncludeDeclaration: includeDecl},
		})
	})
	if err != nil {
		// A still-warming server rewrites the failure into a retry advisory —
		// neither the snap retry nor the 0-based coordinate hint helps there.
		if werr := coldLSPWarmingErr("find_references", t.warmup, uri); werr != nil {
			return "", werr
		}
		if allowSnap && isPositionMissErr(err) {
			return t.snapReferences(ctx, uri, line, character, includeDecl)
		}
		return "", queryErr("find_references", symbolName, err)
	}
	if len(locs) == 0 {
		// A warming server answers empty before it has indexed, and "no
		// references" is the one result an agent acts on destructively.
		out := appendXcodeHint(ctx, fmt.Sprintf("No references found for symbol at %s:%d:%d.", uri, line+1, character+1), uri, t.xcode)
		return out + coldLSPEmptyNote(t.warmup, uri), nil
	}
	recordXcodeProof(ctx, t.proof, true)

	byFile := make(map[string][]protocol.Location)
	for _, loc := range locs {
		byFile[loc.URI] = append(byFile[loc.URI], loc)
	}

	lineTexts := make(map[string]map[uint32]string)
	for fileURI, fileLocs := range byFile {
		path := paths.URIToPath(fileURI)
		needed := make(map[uint32]bool)
		for _, l := range fileLocs {
			needed[l.Range.Start.Line] = true
		}
		lineTexts[fileURI] = readFileLines(path, needed)
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "%d reference(s) to symbol at %s:%d:%d\n\n",
		len(locs), uri, line+1, character+1)
	for _, loc := range locs {
		l := loc.Range.Start.Line
		col := loc.Range.Start.Character
		path := paths.URIToPath(loc.URI)
		lineText := ""
		if m, ok := lineTexts[loc.URI]; ok {
			lineText = "\t" + strings.TrimLeft(m[l], " \t")
		}
		fmt.Fprintf(&sb, "%s:%d:%d%s\n", path, l+1, col+1, lineText)
	}
	return sb.String(), nil
}

// snapReferences recovers from a raw position that missed an identifier by
// resolving the enclosing document symbol and re-querying references once at its
// SelectionRange.Start. When nothing encloses the line it returns an actionable
// error naming nearby symbols. The retry passes allowSnap=false so a snap can
// never recurse.
func (t *FindReferences) snapReferences(ctx context.Context, uri string, line, character uint32, includeDecl bool) (string, error) {
	snapped, syms, ok := snapPosition(ctx, t.client, uri, line)
	if !ok {
		return "", positionMissErr("find_references", uri, line, syms)
	}
	out, err := t.queryReferences(ctx, uri, snapped.Line, snapped.Character, includeDecl, false, "")
	if err != nil {
		return "", err
	}
	return snapNotice(uri, line, character, snapped.Line) + out, nil
}

// openFileForRefs reads a file and sends textDocument/didOpen so the language
// server builds its in-memory view before we query references, and returns the
// function that closes the document again; the caller defers it so the document
// lives exactly as long as the call (see closeDocument for why).
//
// Best-effort: any I/O or LSP error is ignored — the subsequent references call
// will just see whatever the server already had cached. A document that was not
// opened is not closed either, so the returned function is then a no-op.
func (t *FindReferences) openFileForRefs(ctx context.Context, uri string) (closeDoc func()) {
	path := paths.URIToPath(uri)
	data, err := os.ReadFile(path)
	if err != nil {
		return func() {}
	}
	if err := openDocument(ctx, t.client, t.docs, protocol.TextDocumentItem{
		URI:        uri,
		LanguageID: languageIDFromPath(path),
		Version:    1,
		Text:       string(data),
	}); err != nil {
		return func() {}
	}
	return func() { closeDocument(ctx, t.client, t.docs, uri) }
}

// languageIDFromPath returns the LSP language identifier for a file based on
// its extension. Falls back to "plaintext" for unrecognised extensions.
func languageIDFromPath(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".go":
		return "go"
	case ".py", ".pyi":
		return "python"
	case ".java":
		return "java"
	case ".ts":
		return "typescript"
	case ".tsx":
		return "typescriptreact"
	case ".js", ".mjs", ".cjs":
		return "javascript"
	case ".jsx":
		return "javascriptreact"
	default:
		return "plaintext"
	}
}

// readFileLines opens path and returns the text of the requested lines (zero-based).
// Lines not found in the file are silently omitted from the result.
func readFileLines(path string, lines map[uint32]bool) map[uint32]string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	result := make(map[uint32]string, len(lines))
	scanner := bufio.NewScanner(f)
	var lineNum uint32
	for scanner.Scan() {
		if lines[lineNum] {
			text := scanner.Text()
			result[lineNum] = textfmt.ClampBytes(text, 120)
		}
		lineNum++
	}
	// Best-effort per the doc comment above: a scan error just means fewer
	// lines were recovered, which the caller already treats as "not found".
	_ = scanner.Err()
	return result
}
