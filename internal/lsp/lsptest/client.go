package lsptest

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// Client is a language server's client that answers without a server. It
// records which URIs Definition was called with, so a test can tell which of
// several servers a call reached.
type Client struct {
	mu          sync.Mutex
	ID          string
	Definitions []string                     // captured URIs from Definition calls
	Symbols     []protocol.SymbolInformation // returned from WorkspaceSymbols
	Caps        *protocol.ServerCapabilities // returned from Capabilities
}

func (s *Client) Initialize(context.Context, protocol.InitializeParams) (*protocol.InitializeResult, error) {
	return &protocol.InitializeResult{}, nil
}
func (s *Client) Initialized(context.Context) error { return nil }
func (s *Client) Shutdown(context.Context) error    { return nil }
func (s *Client) Exit(context.Context) error        { return nil }
func (s *Client) DidOpen(context.Context, protocol.DidOpenTextDocumentParams) error {
	return nil
}

func (s *Client) DidChange(context.Context, protocol.DidChangeTextDocumentParams) error {
	return nil
}

func (s *Client) DidClose(context.Context, protocol.DidCloseTextDocumentParams) error {
	return nil
}

func (s *Client) DidChangeWatchedFiles(context.Context, protocol.DidChangeWatchedFilesParams) error {
	return nil
}

func (s *Client) DocumentSymbols(context.Context, protocol.DocumentSymbolParams) ([]protocol.DocumentSymbol, error) {
	return nil, nil
}

func (s *Client) WorkspaceSymbols(context.Context, protocol.WorkspaceSymbolParams) ([]protocol.SymbolInformation, error) {
	return s.Symbols, nil
}

func (s *Client) Definition(_ context.Context, p protocol.DefinitionParams) ([]protocol.Location, error) {
	s.mu.Lock()
	s.Definitions = append(s.Definitions, p.TextDocument.URI)
	s.mu.Unlock()
	return nil, nil
}

func (s *Client) References(context.Context, protocol.ReferenceParams) ([]protocol.Location, error) {
	return nil, nil
}

func (s *Client) Hover(context.Context, protocol.HoverParams) (*protocol.Hover, error) {
	return nil, nil
}

func (s *Client) PrepareRename(context.Context, protocol.PrepareRenameParams) (*protocol.PrepareRenameResult, error) {
	return nil, nil
}

func (s *Client) Rename(context.Context, protocol.RenameParams) (*protocol.WorkspaceEdit, error) {
	return nil, nil
}

func (s *Client) PrepareCallHierarchy(context.Context, protocol.PrepareCallHierarchyParams) ([]protocol.CallHierarchyItem, error) {
	return nil, nil
}

func (s *Client) IncomingCalls(context.Context, protocol.CallHierarchyIncomingCallsParams) ([]protocol.CallHierarchyIncomingCall, error) {
	return nil, nil
}

func (s *Client) OutgoingCalls(context.Context, protocol.CallHierarchyOutgoingCallsParams) ([]protocol.CallHierarchyOutgoingCall, error) {
	return nil, nil
}

func (s *Client) PrepareTypeHierarchy(context.Context, protocol.PrepareTypeHierarchyParams) ([]protocol.TypeHierarchyItem, error) {
	return nil, nil
}

func (s *Client) Supertypes(context.Context, protocol.TypeHierarchySupertypesParams) ([]protocol.TypeHierarchyItem, error) {
	return nil, nil
}

func (s *Client) Subtypes(context.Context, protocol.TypeHierarchySubtypesParams) ([]protocol.TypeHierarchyItem, error) {
	return nil, nil
}

func (s *Client) Capabilities() *protocol.ServerCapabilities { return s.Caps }

func (s *Client) Subscribe(func(string, json.RawMessage)) func() { return func() {} }

var _ lsp.Client = (*Client)(nil)
