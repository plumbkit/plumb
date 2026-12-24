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

	// MethodPlumbFilesChanged says that the adapter has told its server that files
	// changed on disk, and that the server will publish diagnostics for each of them
	// whether or not they differ. A complete pull report
	// (DocumentDiagnosticReport.Complete) obtained before it may no longer hold.
	// Only an adapter that marks its reports complete sends it.
	MethodPlumbFilesChanged = "$/plumb/filesChanged"

	// MethodPlumbDocumentTouched says that the adapter is making its server look at a
	// document afresh, and that the server has taken in the file changes it was told of
	// before (DocumentTouchedParams says which). Nothing it publishes from here on is
	// about the files as they were before those, and it will publish for the document,
	// as it does for a changed file.
	MethodPlumbDocumentTouched = "$/plumb/documentTouched"

	// MethodPlumbBarrier names no method of any server. A server that handles messages
	// in order answers a request for it, with "method not found", as soon as it has
	// handled everything sent before.
	MethodPlumbBarrier = "$/plumb/barrier"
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
