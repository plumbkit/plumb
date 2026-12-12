package protocol

import "encoding/json"

// ─── Client capabilities this file's features need ───────────────────────────

// CallHierarchyClientCapabilities declares the client supports call hierarchy.
// typescript-language-server declares callHierarchyProvider in its initialize
// result only to a client that advertises this. DynamicRegistration is
// deliberately false: plumb answers no client/registerCapability for call
// hierarchy, so a server must declare it statically. It is encoded even when
// false, so the choice is visible on the wire.
type CallHierarchyClientCapabilities struct {
	DynamicRegistration bool `json:"dynamicRegistration"`
}

// WindowClientCapabilities describes client capabilities of the window/*
// namespace. WorkDoneProgress declares that the client accepts
// window/workDoneProgress/create and the $/progress notifications that follow
// it. rust-analyzer reports its indexing as work-done progress and sends none to
// a client that does not declare this.
type WindowClientCapabilities struct {
	WorkDoneProgress bool `json:"workDoneProgress,omitempty"`
}

// ─── Work-done progress ──────────────────────────────────────────────────────

// ProgressParams is the payload of a $/progress notification. Token is the raw
// `integer | string` the server chose; Value is a WorkDoneProgressValue when the
// token belongs to work-done progress, and anything else (a partial result)
// when it does not. plumb issues no progress tokens of its own, so every
// $/progress it receives belongs to a token the server announced.
type ProgressParams struct {
	Token json.RawMessage `json:"token"`
	Value json.RawMessage `json:"value"`
}

// WorkDoneProgress kinds.
const (
	WorkDoneProgressBegin  = "begin"
	WorkDoneProgressReport = "report"
	WorkDoneProgressEnd    = "end"
)

// WorkDoneProgressValue is the union of WorkDoneProgressBegin, -Report and -End:
// Kind says which, and Title is set only by a begin. Percentage is a pointer
// because 0 is a real percentage and absence is not.
type WorkDoneProgressValue struct {
	Kind       string  `json:"kind"`
	Title      string  `json:"title,omitempty"`
	Message    string  `json:"message,omitempty"`
	Percentage *uint32 `json:"percentage,omitempty"`
}
