// Package protocol defines LSP 3.17 types and method name constants.
package protocol

// plumb's own notifications. They are not part of the protocol and never cross the
// wire: an adapter hands them to its subscribers, alongside the server's own
// notifications and in the order things happen, when it sends textDocument/didOpen
// or textDocument/didClose, and the Params are DocumentEventParams. The "$/" prefix
// is the protocol's convention for a notification that is implementation-defined.
//
// A subscriber that wants to know which documents the server has open, such as the
// diagnostics cache (it must tell a server's answer to a close from an analysis),
// learns it here from what the adapter actually sent. A tool that announced its own
// opens and closes could not: callers share one open (see base.OpenTracker), so the
// tool's close is not always a didClose.
const (
	MethodPlumbDocumentOpened = "$/plumb/documentOpened"
	MethodPlumbDocumentClosed = "$/plumb/documentClosed"
)

// Method name constants for the LSP methods Plumb uses.
const (
	MethodInitialize                 = "initialize"
	MethodInitialized                = "initialized"
	MethodShutdown                   = "shutdown"
	MethodExit                       = "exit"
	MethodDidOpen                    = "textDocument/didOpen"
	MethodDidChange                  = "textDocument/didChange"
	MethodDidClose                   = "textDocument/didClose"
	MethodDidChangeWatchedFiles      = "workspace/didChangeWatchedFiles"
	MethodRegisterCapability         = "client/registerCapability"
	MethodUnregisterCapability       = "client/unregisterCapability"
	MethodDocumentSymbols            = "textDocument/documentSymbol"
	MethodWorkspaceSymbols           = "workspace/symbol"
	MethodDefinition                 = "textDocument/definition"
	MethodReferences                 = "textDocument/references"
	MethodHover                      = "textDocument/hover"
	MethodPrepareRename              = "textDocument/prepareRename"
	MethodRename                     = "textDocument/rename"
	MethodPublishDiagnostics         = "textDocument/publishDiagnostics"
	MethodDiagnostic                 = "textDocument/diagnostic"
	MethodWorkspaceDiagnostic        = "workspace/diagnostic"
	MethodWorkspaceDiagnosticRefresh = "workspace/diagnostic/refresh"
	MethodWorkDoneProgressCreate     = "window/workDoneProgress/create"
	MethodProgress                   = "$/progress"

	// Call hierarchy
	MethodPrepareCallHierarchy  = "textDocument/prepareCallHierarchy"
	MethodCallHierarchyIncoming = "callHierarchy/incomingCalls"
	MethodCallHierarchyOutgoing = "callHierarchy/outgoingCalls"

	// Type hierarchy
	MethodPrepareTypeHierarchy = "textDocument/prepareTypeHierarchy"
	MethodTypeHierarchySuper   = "typeHierarchy/supertypes"
	MethodTypeHierarchySub     = "typeHierarchy/subtypes"
)
