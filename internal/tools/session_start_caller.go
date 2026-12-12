package tools

// session_start_caller.go — session_start answers for ONE caller (#556).
//
// A connection can carry several agents, so "who is calling" is a per-call fact
// and every identity-shaped thing session_start reports has to be derived from
// it: the Session line, the peer digest that must not list the caller as its own
// peer, the mailbox the call may claim, and what linking its session_id did.
// Those used to be read from connection-level accessors, so a subagent was told it
// was its parent, consumed its parent's mail, and was told it had "resumed".
//
// Rather than thread a ctx through every renderer (and every test that calls one),
// Execute binds the call's caller onto a private copy of the tool (forCall). The
// renderers keep their signatures and read the bound accessors.

import (
	"context"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/topology"
)

// LinkResult is what linking a session_start call's session_id did, as it applies
// to THAT caller. The connection's own identity belongs to the conversation it is
// linked to, so what resuming means is the owner's alone: a subagent or another
// conversation that happens to be first to call is told none of it.
type LinkResult struct {
	// InheritedName is the name this call resumed under, from a predecessor that
	// ended with the same external id. Owner only.
	InheritedName string
	// NewIdentity: the NAME was resumed but the predecessor's internal session ID
	// was not, so mail and threads bound to that ID do not follow the caller. Only
	// the proxy credential can carry them. Owner only.
	NewIdentity bool
	// Credential is what a resume credential the call presented did for it, "" when it
	// presented none (see ResumeOutcome). Owner only, like everything above.
	Credential ResumeOutcome
}

// WithLinkage wires the caller-aware external-ID linker. fn receives the call's
// PER-CALL ctx (carrying the stamped identity, if any) and the session_id
// argument; it links the session to the conversation and reports what resuming
// it meant for this caller. Nil-safe. Returns the receiver for
// chaining.
//
// It replaces WithExternalID where the connection can tell its callers apart:
// the answer to "was this caller resumed?" differs between the conversation's
// main thread, a subagent of it, and a different conversation entirely.
// WithNamespace wires the connection's namespace, which scopes the
// peer digest. Unwired, it is read off the caller's own session row.
func (t *SessionStart) WithNamespace(fn func() string) *SessionStart {
	t.namespaceFn = fn
	return t
}

func (t *SessionStart) WithLinkage(fn func(ctx context.Context, id string) LinkResult) *SessionStart {
	t.linkFn = fn
	return t
}

// WithCallerIdentity wires per-call resolvers for the caller's own session name
// and session ID, preferred over WithSelfIdentity and WithSelfSession. A caller
// with no identity of its own (an unattributable call on a shared connection)
// resolves to "" for both, and the orientation then says nothing about who it is
// rather than naming somebody else. Nil-safe. Returns the receiver for chaining.
func (t *SessionStart) WithCallerIdentity(name, id func(ctx context.Context) string) *SessionStart {
	t.selfNameFor = name
	t.selfIDFor = id
	return t
}

// WithMailboxFor wires the per-call mailbox snapshot, preferred over WithMailbox:
// the Inbox this call may claim from is the CALLER's — its name, its session ID,
// and only the predecessor IDs it is the owner of. Nil-safe. Returns the receiver
// for chaining.
func (t *SessionStart) WithMailboxFor(fn func(ctx context.Context) (on bool, inbox Inbox)) *SessionStart {
	t.mailboxFor = fn
	return t
}

// forCall returns a private copy of the tool whose self accessors and mailbox are
// bound to the caller in ctx, so every renderer below answers for that caller.
//
// A copy rather than state on the tool: one SessionStart serves every call on
// every connection it is registered for, concurrently. The struct holds only
// function values and plain data, so copying it is cheap and safe; keep it that
// way (a mutex added here would be copied, which go vet reports).
func (t *SessionStart) forCall(ctx context.Context) *SessionStart {
	c := *t
	if t.selfNameFor != nil {
		c.selfName = func() string { return t.selfNameFor(ctx) }
	}
	if t.selfIDFor != nil {
		c.selfSessID = func() string { return t.selfIDFor(ctx) }
	}
	if t.mailboxFor != nil {
		c.mailboxFn = func() (bool, Inbox) { return t.mailboxFor(ctx) }
	}
	c.bindEpisodic(ctx)
	return &c
}

// SessionCallerScope is what session_start reports about the caller's PROJECT,
// as opposed to who the caller is: its git policy, its index, its [collab]
// switches. On a connection that carries conversations pinned to different
// projects, the connection-level accessors describe the connection's project
// alone, so an agent pinned elsewhere was told another project's git policy and
// handed guidance built on another project's index. Every field is optional; an
// unset one leaves the connection-level accessor in place, which is right for a
// connection with one caller.
type SessionCallerScope struct {
	// OnConnectionRoot reports whether the caller in ctx works in the
	// connection's own project. When it does not, the facts only the connection
	// holds — its attached language, monorepo languages, routed servers, the
	// home-directory skip note, its pin provenance and Xcode build-server state —
	// are left out rather than reported as the caller's.
	OnConnectionRoot func(ctx context.Context) bool
	// GitPolicy is the git tool policy in force for the caller's workspace.
	GitPolicy func(ctx context.Context) GitPolicy
	// ProjectGit is the caller's project's capability-granting git request.
	ProjectGit func(ctx context.Context) ProjectGitStatus
	// Collab is the caller's project's peer_awareness and hint budget.
	Collab func(ctx context.Context) (peerAwareness bool, hintBudgetBytes int)
}

// WithCallerScope wires the per-call project resolvers; see SessionCallerScope.
// Returns the receiver for chaining.
func (t *SessionStart) WithCallerScope(s SessionCallerScope) *SessionStart {
	t.callerScope = s
	return t
}

// callerScope is the unexported field name SessionStart carries it under.
type callerScope = SessionCallerScope

// bindCaller binds the project-shaped accessors on this per-call copy to the
// caller in ctx — the ctx after the call's own declaration and re-pin, so a
// session_start that has just moved its pin is told about the project it moved
// to. Run only on the copy forCall returned.
func (t *SessionStart) bindCaller(ctx context.Context) {
	if src, ok := t.diag.(ctxDiagnosticsSource); ok {
		t.diag = callerDiagnostics{diagnosticsSource: t.diag, scoped: src, ctx: ctx}
	}
	if topo := t.topo; topo != nil {
		t.topoNow = func() *topology.Store { return topo(ctx) }
	}
	s := t.callerScope
	if s.GitPolicy != nil {
		t.gitPolicyFn = func() GitPolicy { return s.GitPolicy(ctx) }
	}
	if s.ProjectGit != nil {
		t.projectGitFn = func() ProjectGitStatus { return s.ProjectGit(ctx) }
	}
	if s.Collab != nil {
		t.collabFn = func() (bool, int) { return s.Collab(ctx) }
	}
	if s.OnConnectionRoot != nil && !s.OnConnectionRoot(ctx) {
		t.lspLangFn = nil
		t.lspLangsFn = nil
		t.lspRoutedFn = nil
		t.lspSkipNoteFn = nil
		t.pinProvFn = nil
		t.xcodeHintFn = nil
	}
}

// callerDiagnostics is a routing diagnostics source bound to one call's caller:
// its whole-workspace aggregate is the caller's project's (AllDiagnosticsFor),
// not the connection's attach-time primary, so session_start's count, error
// flag and diagnostics section never list another project's files. A per-URI
// lookup already routes by the URI's own workspace.
type callerDiagnostics struct {
	diagnosticsSource
	scoped ctxDiagnosticsSource
	ctx    context.Context
}

func (c callerDiagnostics) AllDiagnostics() map[string][]protocol.Diagnostic {
	return c.scoped.AllDiagnosticsFor(c.ctx)
}

func (c callerDiagnostics) AllDiagnosticTimes() map[string]time.Time {
	return c.scoped.AllDiagnosticTimesFor(c.ctx)
}
