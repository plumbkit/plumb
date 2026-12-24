package protocol

import (
	"bytes"
	"encoding/json"
	"math"
	"os"

	"github.com/plumbkit/plumb/internal/paths"
)

// ─── Primitives ──────────────────────────────────────────────────────────────

// Position is a zero-based line and character offset.
type Position struct {
	Line      uint32 `json:"line"`
	Character uint32 `json:"character"`
}

// Range is a start/end position pair.
type Range struct {
	Start Position `json:"start"`
	End   Position `json:"end"`
}

// Location is a URI + Range.
type Location struct {
	URI   string `json:"uri"`
	Range Range  `json:"range"`
}

// ─── Text document ───────────────────────────────────────────────────────────

// TextDocumentIdentifier names a text document by URI.
type TextDocumentIdentifier struct {
	URI string `json:"uri"`
}

// VersionedTextDocumentIdentifier includes a version number.
type VersionedTextDocumentIdentifier struct {
	URI     string `json:"uri"`
	Version int32  `json:"version"`
}

// TextDocumentItem is used when opening a document.
type TextDocumentItem struct {
	URI        string `json:"uri"`
	LanguageID string `json:"languageId"`
	Version    int32  `json:"version"`
	Text       string `json:"text"`
}

// TextDocumentContentChangeEvent describes a change to an open document.
// When Range is nil the entire document is replaced by Text.
type TextDocumentContentChangeEvent struct {
	Range *Range `json:"range,omitempty"`
	Text  string `json:"text"`
}

// TextDocumentPositionParams addresses a position in a document.
type TextDocumentPositionParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	Position     Position               `json:"position"`
}

// ─── Symbols ─────────────────────────────────────────────────────────────────

// SymbolKind enumerates LSP symbol kinds.
type SymbolKind int

const (
	SKFile          SymbolKind = 1
	SKModule        SymbolKind = 2
	SKNamespace     SymbolKind = 3
	SKPackage       SymbolKind = 4
	SKClass         SymbolKind = 5
	SKMethod        SymbolKind = 6
	SKProperty      SymbolKind = 7
	SKField         SymbolKind = 8
	SKConstructor   SymbolKind = 9
	SKEnum          SymbolKind = 10
	SKInterface     SymbolKind = 11
	SKFunction      SymbolKind = 12
	SKVariable      SymbolKind = 13
	SKConstant      SymbolKind = 14
	SKString        SymbolKind = 15
	SKNumber        SymbolKind = 16
	SKBoolean       SymbolKind = 17
	SKArray         SymbolKind = 18
	SKObject        SymbolKind = 19
	SKKey           SymbolKind = 20
	SKNull          SymbolKind = 21
	SKEnumMember    SymbolKind = 22
	SKStruct        SymbolKind = 23
	SKEvent         SymbolKind = 24
	SKOperator      SymbolKind = 25
	SKTypeParameter SymbolKind = 26
)

// DocumentSymbol is a symbol in a text document (hierarchical).
type DocumentSymbol struct {
	Name           string           `json:"name"`
	Detail         string           `json:"detail,omitempty"`
	Kind           SymbolKind       `json:"kind"`
	Range          Range            `json:"range"`
	SelectionRange Range            `json:"selectionRange"`
	Children       []DocumentSymbol `json:"children,omitempty"`
}

// SymbolInformation is a flat symbol for workspace symbol results.
type SymbolInformation struct {
	Name          string     `json:"name"`
	Kind          SymbolKind `json:"kind"`
	Location      Location   `json:"location"`
	ContainerName string     `json:"containerName,omitempty"`
}

// ─── Hover ───────────────────────────────────────────────────────────────────

// MarkupContent holds text in either plaintext or markdown.
type MarkupContent struct {
	Kind  string `json:"kind"` // "plaintext" | "markdown"
	Value string `json:"value"`
}

// Hover is the response to a hover request.
type Hover struct {
	Contents MarkupContent `json:"contents"`
	Range    *Range        `json:"range,omitempty"`
}

// ─── Edits ───────────────────────────────────────────────────────────────────

// TextEdit replaces a range in a document.
type TextEdit struct {
	Range   Range  `json:"range"`
	NewText string `json:"newText"`
}

// TextDocumentEdit is a set of edits for a specific document version.
type TextDocumentEdit struct {
	TextDocument VersionedTextDocumentIdentifier `json:"textDocument"`
	Edits        []TextEdit                      `json:"edits"`
}

// WorkspaceEdit is the result of a rename or code action.
type WorkspaceEdit struct {
	Changes         map[string][]TextEdit `json:"changes,omitempty"`
	DocumentChanges []TextDocumentEdit    `json:"documentChanges,omitempty"`
}

// PrepareRenameResult is the response to a prepareRename request.
type PrepareRenameResult struct {
	Range       Range  `json:"range"`
	Placeholder string `json:"placeholder"`
}

// ─── Diagnostics ─────────────────────────────────────────────────────────────

// DiagnosticSeverity enumerates diagnostic severity levels.
type DiagnosticSeverity int

const (
	SevError       DiagnosticSeverity = 1
	SevWarning     DiagnosticSeverity = 2
	SevInformation DiagnosticSeverity = 3
	SevHint        DiagnosticSeverity = 4
)

// Diagnostic reports a problem in a document.
type Diagnostic struct {
	Range    Range              `json:"range"`
	Severity DiagnosticSeverity `json:"severity,omitempty"`
	Code     any                `json:"code,omitempty"`
	Source   string             `json:"source,omitempty"`
	Message  string             `json:"message"`
}

// PublishDiagnosticsParams is the payload for textDocument/publishDiagnostics.
type PublishDiagnosticsParams struct {
	URI         string       `json:"uri"`
	Diagnostics []Diagnostic `json:"diagnostics"`

	// Version is the document version the diagnostics were computed for. Some
	// servers (pyright, gopls, rust-analyzer) set it on the analysis of an open
	// document and leave it off what they say of a document that is not open,
	// including their answer to a didClose, which is how the two are told apart.
	// Others (zls, html, typescript-language-server, sourcekit-lsp) never set it.
	Version *int32 `json:"version,omitempty"`
}

// DocumentEventParams is the payload of MethodPlumbDocumentOpened and
// MethodPlumbDocumentClosed: the document the event is about.
type DocumentEventParams struct {
	URI string `json:"uri"`
}

// DocumentTouchedParams is the payload of MethodPlumbDocumentTouched. NotTakenIn is how
// many of the MethodPlumbFilesChanged announced so far the server may not have taken in
// yet: the latest ones, sent while the document was being touched.
type DocumentTouchedParams struct {
	URI        string `json:"uri"`
	NotTakenIn uint32 `json:"notTakenIn,omitempty"`
}

// FilesChangedParams is the payload of MethodPlumbFilesChanged: the files an adapter
// has just told its server have changed on disk.
type FilesChangedParams struct {
	URIs []string `json:"uris"`
}

// ─── Pull diagnostics (textDocument/diagnostic) ──────────────────────────────
//
// The LSP 3.17 pull model lets the client request diagnostics on demand
// (textDocument/diagnostic) instead of receiving pushed
// textDocument/publishDiagnostics. In plumb it is a first-class NEGOTIATED
// mode, opted into per connection via the [lsp.<lang>] diagnostics knob — never
// a server-imposed requirement. No currently-validated server requires it:
// gopls answers pull only when its experimental pullDiagnostics option is set
// (and keeps pushing — hybrid), typescript-language-server ≥ 5.3 answers
// textDocument/diagnostic with -32601, and both zls and
// typescript-language-server push once the publishDiagnostics client capability
// is advertised. These are the wire types for the pull path.

// DocumentDiagnosticParams is the request payload for textDocument/diagnostic.
// Identifier and PreviousResultID are optional and used by servers that support
// result-id based caching; plumb leaves them empty for a full, uncached pull.
type DocumentDiagnosticParams struct {
	TextDocument     TextDocumentIdentifier `json:"textDocument"`
	Identifier       string                 `json:"identifier,omitempty"`
	PreviousResultID string                 `json:"previousResultId,omitempty"`
}

// Report kinds for a DocumentDiagnosticReport.
const (
	DiagnosticReportFull      = "full"
	DiagnosticReportUnchanged = "unchanged"
)

// DocumentDiagnosticReport is the result of textDocument/diagnostic. It models
// the union of the "full" and "unchanged" report variants: a full report
// carries Items, while an unchanged report carries only ResultID and signals
// that the previously-reported diagnostics still hold. RelatedDocuments carries
// diagnostics for other files the server analysed as a side effect (e.g. a
// changed import surfacing errors elsewhere).
type DocumentDiagnosticReport struct {
	Kind             string                              `json:"kind"`
	ResultID         string                              `json:"resultId,omitempty"`
	Items            []Diagnostic                        `json:"items,omitempty"`
	RelatedDocuments map[string]DocumentDiagnosticReport `json:"relatedDocuments,omitempty"`

	// Complete is plumb's own mark, never on the wire: an adapter sets it when
	// its server checks a document for a pull as thoroughly as for a push, and
	// pushes for every document it is told has changed. The report then stands in
	// for whatever was pushed before the latest change; a push that comes after
	// that change adds to it. Left false, the two are always kept side by side:
	// some servers (rust-analyzer) push findings a pull does not carry.
	Complete bool `json:"-"`
}

// DiagnosticOptions is the server-capability detail for pull diagnostics.
type DiagnosticOptions struct {
	Identifier            string `json:"identifier,omitempty"`
	InterFileDependencies bool   `json:"interFileDependencies,omitempty"`
	WorkspaceDiagnostics  bool   `json:"workspaceDiagnostics,omitempty"`
}

// ─── Pull diagnostics (workspace/diagnostic) ─────────────────────────────────
//
// workspace/diagnostic lets the client pull diagnostics for the whole
// workspace in one request/response cycle instead of per document. Only
// servers that advertise DiagnosticOptions.WorkspaceDiagnostics support it
// (see ServerCapabilities.DiagnosticOptions). Not yet issued by any caller —
// these are the wire types Task 3+ builds on.

// PreviousResultID pairs a URI with the resultId the client previously
// received for it in a workspace/diagnostic response, letting the server
// reply "unchanged" for that URI instead of recomputing its diagnostics.
type PreviousResultID struct {
	URI   string `json:"uri"`
	Value string `json:"value"`
}

// WorkspaceDiagnosticParams is the request payload for workspace/diagnostic.
// PartialResultToken is left untyped (the spec's ProgressToken is
// `integer | string`); workDoneToken is intentionally not implemented —
// plumb never issues progress tokens on outgoing requests.
type WorkspaceDiagnosticParams struct {
	Identifier         string             `json:"identifier,omitempty"`
	PreviousResultIDs  []PreviousResultID `json:"previousResultIds"`
	PartialResultToken any                `json:"partialResultToken,omitempty"`
}

// WorkspaceDocumentDiagnosticReport is one entry in a WorkspaceDiagnosticReport.
// It models the union of the spec's WorkspaceFullDocumentDiagnosticReport and
// WorkspaceUnchangedDocumentDiagnosticReport: a full report carries Items and
// an optional ResultID; an unchanged report carries a REQUIRED ResultID and
// no items. Both variants always carry the document's URI and its version
// (nil when the document is not open, per the spec's `integer | null`).
type WorkspaceDocumentDiagnosticReport struct {
	Kind     string       `json:"kind"`
	ResultID string       `json:"resultId,omitempty"`
	Items    []Diagnostic `json:"items,omitempty"`
	URI      string       `json:"uri"`
	Version  *int32       `json:"version"`
}

// WorkspaceDiagnosticReport is the result of workspace/diagnostic: a batch of
// per-document reports, each carrying its own uri/version alongside the
// familiar full/unchanged report shape.
type WorkspaceDiagnosticReport struct {
	Items []WorkspaceDocumentDiagnosticReport `json:"items"`
}

// ─── Capabilities ────────────────────────────────────────────────────────────

// BoolOrOptions represents an LSP capability field that may be a boolean true
// or a more detailed options object.  We parse it as "enabled" (true when either
// true or a non-null object) and preserve the raw JSON for callers that need
// the options detail.
type BoolOrOptions struct {
	Enabled bool
	Raw     json.RawMessage
}

func (b *BoolOrOptions) UnmarshalJSON(data []byte) error {
	if string(data) == "true" {
		b.Enabled = true
		return nil
	}
	if string(data) == "false" || string(data) == "null" {
		return nil
	}
	b.Enabled = true
	b.Raw = data
	return nil
}

func (b BoolOrOptions) MarshalJSON() ([]byte, error) {
	if !b.Enabled {
		return []byte("false"), nil
	}
	if len(b.Raw) > 0 {
		return b.Raw, nil
	}
	return []byte("true"), nil
}

// declared reports whether the server declared a capability: true for a bare
// true or an options object, false for false, null or a field the server left
// out. It is nil-safe, so an absent provider reads as "not declared" rather than
// panicking at every call site. A function rather than a method because
// BoolOrOptions already mixes pointer and value receivers for JSON, and a third
// method would trip recvcheck.
func declared(b *BoolOrOptions) bool {
	return b != nil && b.Enabled
}

// TextDocumentSyncKind describes how documents are synced.
type TextDocumentSyncKind int

const (
	SyncNone        TextDocumentSyncKind = 0
	SyncFull        TextDocumentSyncKind = 1
	SyncIncremental TextDocumentSyncKind = 2
)

// TextDocumentSyncOptions describes document sync capabilities.
type TextDocumentSyncOptions struct {
	OpenClose bool                 `json:"openClose,omitempty"`
	Change    TextDocumentSyncKind `json:"change"`
}

// UnmarshalJSON accepts either the object form or a bare TextDocumentSyncKind
// number. The LSP spec types ServerCapabilities.textDocumentSync as
// `TextDocumentSyncOptions | TextDocumentSyncKind`; some servers (pyright)
// return the bare number, which the default object decode rejects.
func (o *TextDocumentSyncOptions) UnmarshalJSON(data []byte) error {
	if trimmed := bytes.TrimSpace(data); len(trimmed) > 0 && trimmed[0] != '{' {
		var kind TextDocumentSyncKind
		if err := json.Unmarshal(trimmed, &kind); err != nil {
			return err
		}
		o.Change = kind
		return nil
	}
	type alias TextDocumentSyncOptions
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*o = TextDocumentSyncOptions(a)
	return nil
}

// RenameOptions describes rename capabilities.
type RenameOptions struct {
	PrepareProvider bool `json:"prepareProvider,omitempty"`
}

// ServerCapabilities lists what an LSP server supports.
//
// It records what the server DECLARED in its initialize result, nothing more: a
// field that is absent means the server did not declare it, which is not proof
// the server refuses the request. typescript-language-server answered call
// hierarchy while declaring none to a client that advertised no
// textDocument.callHierarchy capability: it declares the provider only to one
// that does (statically, in its initialize result; it sends no
// client/registerCapability for it either way, so there is nothing dynamic to
// read), which is why plumb's handshake now advertises it.
type ServerCapabilities struct {
	TextDocumentSync           *TextDocumentSyncOptions `json:"textDocumentSync,omitempty"`
	HoverProvider              *BoolOrOptions           `json:"hoverProvider,omitempty"`
	DefinitionProvider         *BoolOrOptions           `json:"definitionProvider,omitempty"`
	ReferencesProvider         *BoolOrOptions           `json:"referencesProvider,omitempty"`
	DocumentSymbolProvider     *BoolOrOptions           `json:"documentSymbolProvider,omitempty"`
	WorkspaceSymbolProvider    *BoolOrOptions           `json:"workspaceSymbolProvider,omitempty"`
	RenameProvider             json.RawMessage          `json:"renameProvider,omitempty"`
	DiagnosticProvider         *BoolOrOptions           `json:"diagnosticProvider,omitempty"`
	CallHierarchyProvider      *BoolOrOptions           `json:"callHierarchyProvider,omitempty"`
	TypeHierarchyProvider      *BoolOrOptions           `json:"typeHierarchyProvider,omitempty"`
	ImplementationProvider     *BoolOrOptions           `json:"implementationProvider,omitempty"`
	TypeDefinitionProvider     *BoolOrOptions           `json:"typeDefinitionProvider,omitempty"`
	DocumentFormattingProvider *BoolOrOptions           `json:"documentFormattingProvider,omitempty"`
	CodeActionProvider         *BoolOrOptions           `json:"codeActionProvider,omitempty"`
}

// CallHierarchyEnabled reports whether the server declared callHierarchyProvider.
// A nil receiver reports false: callers that must tell "capabilities not yet
// received" from "declared absent" check for nil themselves first.
func (c *ServerCapabilities) CallHierarchyEnabled() bool {
	return c != nil && declared(c.CallHierarchyProvider)
}

// PullDiagnosticsEnabled reports whether the server advertises pull diagnostics
// (textDocument/diagnostic). When false, the server is expected to push
// diagnostics via textDocument/publishDiagnostics instead.
func (c *ServerCapabilities) PullDiagnosticsEnabled() bool {
	return c.DiagnosticProvider != nil && c.DiagnosticProvider.Enabled
}

// DiagnosticOptions reports the server's pull-diagnostics options detail
// (identifier, interFileDependencies, workspaceDiagnostics) alongside whether
// pull diagnostics are enabled at all, so callers stop reducing the
// diagnosticProvider capability to a bool the way PullDiagnosticsEnabled
// does. The bool-form provider (`"diagnosticProvider":true`) yields a nil
// options with enabled=true; the options-object form yields the populated
// struct; an absent or `false` provider yields nil, false.
func (c *ServerCapabilities) DiagnosticOptions() (*DiagnosticOptions, bool) {
	if c.DiagnosticProvider == nil || !c.DiagnosticProvider.Enabled {
		return nil, false
	}
	if len(c.DiagnosticProvider.Raw) == 0 {
		return nil, true
	}
	var opts DiagnosticOptions
	if err := json.Unmarshal(c.DiagnosticProvider.Raw, &opts); err != nil {
		return nil, true
	}
	return &opts, true
}

// RenameEnabled reports whether the server supports rename.
func (c *ServerCapabilities) RenameEnabled() bool {
	if len(c.RenameProvider) == 0 {
		return false
	}
	var b BoolOrOptions
	_ = json.Unmarshal(c.RenameProvider, &b)
	return b.Enabled
}

// PrepareRenameEnabled reports whether the server supports prepareRename.
func (c *ServerCapabilities) PrepareRenameEnabled() bool {
	if len(c.RenameProvider) == 0 {
		return false
	}
	var opts RenameOptions
	if err := json.Unmarshal(c.RenameProvider, &opts); err != nil {
		return false
	}
	return opts.PrepareProvider
}

// ─── Client capabilities ──────────────────────────────────────────────────────

// ClientCapabilitiesFor returns the capabilities Plumb advertises, negotiated
// for the connection's resolved diagnostics mode. pull=false returns the
// push-first default (exactly today's capabilities); pull=true additionally
// advertises the LSP 3.17 textDocument/diagnostic client capability (with
// related-document support) so a pull-capable server advertises
// diagnosticProvider and the pull model is negotiated. Pull is ADDITIVE — every
// push capability is preserved, so pushed publishDiagnostics keeps flowing in
// every mode.
//
// workspace.didChangeWatchedFiles.dynamicRegistration is true in both forms:
// this tells the server it may use client/registerCapability to register the
// file globs it wants to watch (gopls registers patterns like **/*.go, **/go.mod
// once this is declared). The adapter's request handler responds OK to these
// registrations — we don't track them, but accepting is essential so gopls
// actually consumes our workspace/didChangeWatchedFiles notifications.
//
// Two more change what a server tells plumb, both for every language server:
// textDocument.callHierarchy (static, dynamicRegistration false: typescript-language-server
// declares callHierarchyProvider only to a client that advertises it, and plumb
// answers no registration for it) and window.workDoneProgress (rust-analyzer
// sends no progress without it, and a server that has it sends
// window/workDoneProgress/create, which lsp.HandleServerRequest answers).
func ClientCapabilitiesFor(pull bool) ClientCapabilities {
	caps := ClientCapabilities{
		TextDocument: TextDocumentClientCapabilities{
			Synchronization:    &TextDocumentSyncClientCapabilities{DynamicRegistration: false},
			DocumentSymbol:     &DocumentSymbolClientCapabilities{HierarchicalDocumentSymbolSupport: true},
			PublishDiagnostics: &PublishDiagnosticsClientCapabilities{RelatedInformation: true},
			CallHierarchy:      &CallHierarchyClientCapabilities{DynamicRegistration: false},
		},
		Workspace: WorkspaceClientCapabilities{
			Symbol:                &WorkspaceSymbolClientCapabilities{},
			DidChangeWatchedFiles: &DidChangeWatchedFilesClientCapabilities{DynamicRegistration: true},
		},
		Window: &WindowClientCapabilities{WorkDoneProgress: true},
	}
	if pull {
		caps.TextDocument.Diagnostic = &DiagnosticClientCapabilities{RelatedDocumentSupport: true}
	}
	return caps
}

// DefaultClientCapabilities returns the safe push-first capabilities Plumb
// advertises unless the pool has negotiated pull mode for the connection. It is
// the parameterless wrapper the adapters' DefaultInitParams call; it delegates
// to ClientCapabilitiesFor(false).
//
// The pull-diagnostics (textDocument/diagnostic) client capability is
// deliberately NOT advertised here: advertising it unconditionally could make a
// dual-mode server switch to pull-only and stop pushing, so the default stays
// push. Pull is opted into per-connection via ClientCapabilitiesFor only when
// the resolved [lsp.<lang>] diagnostics mode is "pull".
func DefaultClientCapabilities() ClientCapabilities {
	return ClientCapabilitiesFor(false)
}

// ClientCapabilities describes what the client supports.
type ClientCapabilities struct {
	TextDocument TextDocumentClientCapabilities `json:"textDocument"`
	Workspace    WorkspaceClientCapabilities    `json:"workspace"`
	Window       *WindowClientCapabilities      `json:"window,omitempty"`
}

// TextDocumentClientCapabilities describes client text-document capabilities.
type TextDocumentClientCapabilities struct {
	Synchronization    *TextDocumentSyncClientCapabilities   `json:"synchronization,omitempty"`
	DocumentSymbol     *DocumentSymbolClientCapabilities     `json:"documentSymbol,omitempty"`
	PublishDiagnostics *PublishDiagnosticsClientCapabilities `json:"publishDiagnostics,omitempty"`
	Diagnostic         *DiagnosticClientCapabilities         `json:"diagnostic,omitempty"`
	CallHierarchy      *CallHierarchyClientCapabilities      `json:"callHierarchy,omitempty"`
}

// PublishDiagnosticsClientCapabilities declares the client accepts pushed
// textDocument/publishDiagnostics notifications. typescript-language-server
// stays silent (publishes nothing) unless the client advertises this.
type PublishDiagnosticsClientCapabilities struct {
	RelatedInformation bool `json:"relatedInformation,omitempty"`
	VersionSupport     bool `json:"versionSupport,omitempty"`
}

// DiagnosticClientCapabilities declares the client supports the pull-diagnostics
// model (textDocument/diagnostic). plumb advertises it only when a connection's
// resolved diagnostics mode is "pull"; a server that implements pull (e.g. gopls
// with its pullDiagnostics option) then advertises diagnosticProvider in reply.
// typescript-language-server ≥ 5.3 and zls do NOT — they answer -32601 (or, for
// zls 0.16, an empty report) and keep pushing publishDiagnostics.
type DiagnosticClientCapabilities struct {
	DynamicRegistration    bool `json:"dynamicRegistration,omitempty"`
	RelatedDocumentSupport bool `json:"relatedDocumentSupport,omitempty"`
}

// TextDocumentSyncClientCapabilities describes sync client capabilities.
type TextDocumentSyncClientCapabilities struct {
	DynamicRegistration bool `json:"dynamicRegistration,omitempty"`
}

// DocumentSymbolClientCapabilities describes document symbol client capabilities.
type DocumentSymbolClientCapabilities struct {
	HierarchicalDocumentSymbolSupport bool `json:"hierarchicalDocumentSymbolSupport,omitempty"`
}

// WorkspaceClientCapabilities describes workspace-level client capabilities.
type WorkspaceClientCapabilities struct {
	Symbol                *WorkspaceSymbolClientCapabilities       `json:"symbol,omitempty"`
	DidChangeWatchedFiles *DidChangeWatchedFilesClientCapabilities `json:"didChangeWatchedFiles,omitempty"`
	Diagnostics           *DiagnosticWorkspaceClientCapabilities   `json:"diagnostics,omitempty"`
}

// WorkspaceSymbolClientCapabilities describes workspace symbol client capabilities.
type WorkspaceSymbolClientCapabilities struct{}

// DiagnosticWorkspaceClientCapabilities declares whether the client
// implements workspace/diagnostic/refresh — the server-initiated request
// asking the client to re-pull workspace diagnostics (e.g. after a
// dependency changed). The refresh request itself IS handled today: the
// pool's wrapServerRequest (internal/cli/pool_diagnostics.go) answers it for
// every adapter by clearing the pooled entry's pull state so the next query
// re-pulls rather than reusing a stale previousResultId. RefreshSupport still
// stays unset on DefaultClientCapabilities regardless — plumb deliberately
// does not advertise the capability, so a spec-compliant server has no
// licence to send the request unprompted; the handler above is defensive,
// covering a server that sends it anyway.
type DiagnosticWorkspaceClientCapabilities struct {
	RefreshSupport bool `json:"refreshSupport,omitempty"`
}

// DidChangeWatchedFilesClientCapabilities lets the client declare it can
// receive (and the server can dynamically register) watched-file events.
// Required for gopls to register file watchers via client/registerCapability.
type DidChangeWatchedFilesClientCapabilities struct {
	DynamicRegistration bool `json:"dynamicRegistration,omitempty"`
	// RelativePatternSupport: omitted — gopls falls back to absolute globs.
}

// ─── Initialize ───────────────────────────────────────────────────────────────

// ClientInfo identifies the MCP client (plumb) to the language server.
type ClientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// InitializeParams is sent with the initialize request.
type InitializeParams struct {
	ProcessID             *int32             `json:"processId"`
	ClientInfo            *ClientInfo        `json:"clientInfo,omitempty"`
	RootURI               string             `json:"rootUri"`
	Capabilities          ClientCapabilities `json:"capabilities"`
	InitializationOptions any                `json:"initializationOptions,omitempty"`
}

// ServerInfo identifies the language server.
type ServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// InitializeResult is the response from the server.
type InitializeResult struct {
	Capabilities ServerCapabilities `json:"capabilities"`
	ServerInfo   *ServerInfo        `json:"serverInfo,omitempty"`
}

// ProcessID returns the current process ID as an *int32 for InitializeParams.
// Returns nil when the PID exceeds int32 range (null is valid per LSP spec).
func ProcessID() *int32 {
	pid := os.Getpid()
	if pid > math.MaxInt32 {
		return nil
	}
	p := int32(pid) //nolint:gosec // G115: pid <= math.MaxInt32 is asserted by the guard above
	return &p
}

// FileURI converts an absolute path to a file:// URI. It delegates to the
// shared, Windows-safe paths.PathToURI — retained as the protocol-package name
// its existing callers use.
func FileURI(path string) string {
	return paths.PathToURI(path)
}

// ─── Request / notification params ───────────────────────────────────────────

// DidOpenTextDocumentParams is the payload for textDocument/didOpen.
type DidOpenTextDocumentParams struct {
	TextDocument TextDocumentItem `json:"textDocument"`
}

// DidChangeTextDocumentParams is the payload for textDocument/didChange.
type DidChangeTextDocumentParams struct {
	TextDocument   VersionedTextDocumentIdentifier  `json:"textDocument"`
	ContentChanges []TextDocumentContentChangeEvent `json:"contentChanges"`
}

// DidCloseTextDocumentParams is the payload for textDocument/didClose.
type DidCloseTextDocumentParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
}

// FileChangeType enumerates the kinds of filesystem events reported via
// workspace/didChangeWatchedFiles. Values match the LSP spec.
type FileChangeType int

const (
	FileCreated FileChangeType = 1
	FileChanged FileChangeType = 2
	FileDeleted FileChangeType = 3
)

// FileEvent describes one filesystem change.
type FileEvent struct {
	URI  string         `json:"uri"`
	Type FileChangeType `json:"type"`
}

// DidChangeWatchedFilesParams is the payload for workspace/didChangeWatchedFiles.
// This is the LSP-correct primitive for telling the server about external
// (non-client-owned) file changes — use it whenever a tool writes to disk
// behind the server's back. Prefer this over the didOpen/didChange/didClose
// dance, which is for editor-managed buffers and forces the server to treat
// the client as the source of truth.
type DidChangeWatchedFilesParams struct {
	Changes []FileEvent `json:"changes"`
}

// DocumentSymbolParams is the payload for textDocument/documentSymbol.
type DocumentSymbolParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
}

// WorkspaceSymbolParams is the payload for workspace/symbol.
type WorkspaceSymbolParams struct {
	Query string `json:"query"`
}

// DefinitionParams is the payload for textDocument/definition.
type DefinitionParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	Position     Position               `json:"position"`
}

// ReferenceContext controls whether the declaration is included in results.
type ReferenceContext struct {
	IncludeDeclaration bool `json:"includeDeclaration"`
}

// ReferenceParams is the payload for textDocument/references.
type ReferenceParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	Position     Position               `json:"position"`
	Context      ReferenceContext       `json:"context"`
}

// HoverParams is the payload for textDocument/hover.
type HoverParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	Position     Position               `json:"position"`
}

// PrepareRenameParams is the payload for textDocument/prepareRename.
type PrepareRenameParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	Position     Position               `json:"position"`
}

// RenameParams is the payload for textDocument/rename.
type RenameParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	Position     Position               `json:"position"`
	NewName      string                 `json:"newName"`
}

// ── Call hierarchy ────────────────────────────────────────────────────────────

// CallHierarchyItem represents a call-hierarchy node (function/method).
type CallHierarchyItem struct {
	Name           string     `json:"name"`
	Kind           SymbolKind `json:"kind"`
	URI            string     `json:"uri"`
	Range          Range      `json:"range"`
	SelectionRange Range      `json:"selectionRange"`
	Detail         string     `json:"detail,omitempty"`
	// Data is opaque server state the LSP spec requires the client to preserve
	// between prepareCallHierarchy and the incoming/outgoing requests. Dropping
	// it makes servers like sourcekit-lsp return no calls, so it must round-trip
	// verbatim.
	Data json.RawMessage `json:"data,omitempty"`
}

// PrepareCallHierarchyParams is the payload for textDocument/prepareCallHierarchy.
type PrepareCallHierarchyParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	Position     Position               `json:"position"`
}

// CallHierarchyIncomingCallsParams is the payload for callHierarchy/incomingCalls.
type CallHierarchyIncomingCallsParams struct {
	Item CallHierarchyItem `json:"item"`
}

// CallHierarchyIncomingCall is one caller in the incoming-call graph.
type CallHierarchyIncomingCall struct {
	From       CallHierarchyItem `json:"from"`
	FromRanges []Range           `json:"fromRanges"`
}

// CallHierarchyOutgoingCallsParams is the payload for callHierarchy/outgoingCalls.
type CallHierarchyOutgoingCallsParams struct {
	Item CallHierarchyItem `json:"item"`
}

// CallHierarchyOutgoingCall is one callee in the outgoing-call graph.
type CallHierarchyOutgoingCall struct {
	To         CallHierarchyItem `json:"to"`
	FromRanges []Range           `json:"fromRanges"`
}

// ── Type hierarchy ────────────────────────────────────────────────────────────

// TypeHierarchyItem represents a type-hierarchy node (class/interface/struct).
type TypeHierarchyItem struct {
	Name           string     `json:"name"`
	Kind           SymbolKind `json:"kind"`
	URI            string     `json:"uri"`
	Range          Range      `json:"range"`
	SelectionRange Range      `json:"selectionRange"`
	Detail         string     `json:"detail,omitempty"`
	// Data is opaque server state the LSP spec requires the client to preserve
	// between prepareTypeHierarchy and the supertypes/subtypes requests. Dropping
	// it makes servers like sourcekit-lsp return no types, so it must round-trip
	// verbatim.
	Data json.RawMessage `json:"data,omitempty"`
}

// PrepareTypeHierarchyParams is the payload for textDocument/prepareTypeHierarchy.
type PrepareTypeHierarchyParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	Position     Position               `json:"position"`
}

// TypeHierarchySupertypesParams is the payload for typeHierarchy/supertypes.
type TypeHierarchySupertypesParams struct {
	Item TypeHierarchyItem `json:"item"`
}

// TypeHierarchySubtypesParams is the payload for typeHierarchy/subtypes.
type TypeHierarchySubtypesParams struct {
	Item TypeHierarchyItem `json:"item"`
}
