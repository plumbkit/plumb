package tools

// workspace_sessions_identity.go — who is ASKING, on a connection multiplexing
// several logical agents.
//
// Split from workspace_sessions.go by responsibility: that file answers "who
// else is here and what have they touched", this one answers the prior question
// it depends on — which workspace the caller is in, and which row is the
// caller's own.

import (
	"context"

	"github.com/plumbkit/plumb/internal/session"

	"github.com/plumbkit/plumb/internal/collab"
	"github.com/plumbkit/plumb/internal/topology"
)

// WithAgentIdentity wires the per-CALL answer to "which workspace am I in, and
// which row is me?", for a connection multiplexing several logical agents.
//
// Both questions were answered for the connection: the roster listed the
// connection's pin and marked "(you)" by the connection's session ID. That was
// merely incomplete until an agent could hold a row of its own (issue #472);
// now it is wrong, because the agent reads the roster of its own workspace,
// finds its own row and cannot tell it from a peer — so it treats its own
// writes as a peer's and re-reads files nobody else touched.
//
// The same row is the caller's mail identity: the collab and mailbox blocks list
// the caller's own notes, sent and received, under it and under the name
// WithAgentName gives, which is also what the delivery paths claim under. They
// have to agree, or the listing reports an empty mailbox while a note is being
// handed over, or prints another agent's (#556).
//
// The row it answers is FINAL once this is wired, an empty one included. The
// connection's own caller is answered with the connection's row explicitly, and an
// agent that has none and is not the connection's (an unattributable call on a
// shared connection) answers "" and is shown as nobody: no "you" line, no "(you)"
// mark, and none of the notes or threads of the agent the connection belongs to.
// Falling back to the connection's row for it is how it came to be listed as that
// agent.
//
// The workspace it answers is final too. A caller that holds no workspace (a
// refused declaration, or a conversation that has not chosen one) answers "" and
// is refused, naming session_start. Falling back to the connection's workspace
// listed it the sessions, recent writes and mail of whichever project the
// connection is pinned to, which on a shared serve is another conversation's.
//
// Nil-safe: unwired ⇒ both fall back to the connection accessors, which is what
// every existing caller and every single-agent connection gets.
func (t *WorkspaceSessions) WithAgentIdentity(fn func(ctx context.Context) (workspace, selfID string)) *WorkspaceSessions {
	t.agentIdentityFn = fn
	return t
}

// WithAgentName wires the per-CALL session name resolver for multi-agent
// connections.
func (t *WorkspaceSessions) WithAgentName(fn func(ctx context.Context) string) *WorkspaceSessions {
	t.agentNameFn = fn
	return t
}

// WithCollabStoreFor wires a per-workspace collab store resolver for
// multi-agent connections. Once wired its answer is final: a workspace with no
// collab.db of its own lists no collab block rather than the connection's.
func (t *WorkspaceSessions) WithCollabStoreFor(fn func(workspace string) *collab.Store) *WorkspaceSessions {
	t.collabStoreFor = fn
	return t
}

// resolveCaller returns the workspace to list and the row to mark as the
// caller's: the per-call agent answer when it is wired, both halves final, and
// the connection's otherwise. The row is "" for a caller that is nobody, the
// workspace "" for one that holds none.
func (t *WorkspaceSessions) resolveCaller(ctx context.Context) (workspace, selfID string) {
	if t.agentIdentityFn != nil {
		return t.agentIdentityFn(ctx)
	}
	if t.workspace != nil {
		workspace = t.workspace()
	}
	return workspace, t.selfID()
}

// resolveCallerName returns the session name to use for the caller. The per-call
// agent answer is final when it is wired, an empty one included: a caller with no
// address of its own must not be listed the mail addressed to the connection's,
// which belongs to another agent (#556).
func (t *WorkspaceSessions) resolveCallerName(ctx context.Context) string {
	if t.agentNameFn != nil {
		return t.agentNameFn(ctx)
	}
	if t.selfName != nil {
		return t.selfName()
	}
	return ""
}

// WithInheritedSessionsFor wires the per-CALL predecessor identities the caller
// provably continues, preferred over WithInheritedSessions. They belong to one
// agent on a shared connection, so the listing must ask per call: this block
// PRINTS the sender and body of every pending note it finds. Nil-safe. Returns
// the receiver for chaining.
func (t *WorkspaceSessions) WithInheritedSessionsFor(fn func(ctx context.Context) []string) *WorkspaceSessions {
	t.inheritedFor = fn
	return t
}

// wsCaller is who the listing is for: the roster row marked "you", which is also
// the identity the caller's mail is addressed, authored and claimed under, the
// predecessor identities it continues, and the [collab] switches of the
// workspace it is in.
type wsCaller struct {
	id        string
	name      string
	inherited []string
	sw        wsSwitches
	topo      *topology.Store // the caller's index, for write annotation; nil when it has none
}

// wsSwitches is the [collab] policy that decides what the listing shows. It is
// the policy of the workspace being LISTED, which is the caller's: project A's
// mailbox or cross-project consent must not decide what is shown about project
// B, nor its peer_awareness whether B's writes are annotated.
type wsSwitches struct {
	intents, mailbox, crossProject, peerAware bool
}

// resolveWSCaller resolves the workspace to list and the caller, once per call.
func (t *WorkspaceSessions) resolveWSCaller(ctx context.Context) (workspace string, c wsCaller) {
	workspace, c.id = t.resolveCaller(ctx)
	c.name = t.resolveCallerName(ctx)
	if t.inheritedFor != nil {
		c.inherited = t.inheritedFor(ctx)
	}
	c.sw = t.resolveSwitches(ctx)
	c.topo = activeTopology(ctx, t.topo)
	return workspace, c
}

// WithCollabPolicyFor wires the per-call [collab] policy of the caller's
// workspace, preferred over the connection snapshots WithCollab,
// WithCollabObservability and WithPeerAwareness carry. Nil-safe.
func (t *WorkspaceSessions) WithCollabPolicyFor(fn func(ctx context.Context) CollabPolicy) *WorkspaceSessions {
	t.collabPolicyFor = fn
	return t
}

// resolveSwitches answers the caller's [collab] switches: per call when
// WithCollabPolicyFor is wired, else from the connection snapshots. Absent
// wiring is OFF, so a caller that forgets to wire one discloses nothing.
func (t *WorkspaceSessions) resolveSwitches(ctx context.Context) wsSwitches {
	if t.collabPolicyFor != nil {
		p := t.collabPolicyFor(ctx)
		return wsSwitches{intents: p.Intents, mailbox: p.Mailbox, crossProject: p.CrossProject, peerAware: p.PeerAwareness}
	}
	var sw wsSwitches
	if t.collabPolicy != nil {
		sw.intents, sw.mailbox = t.collabPolicy()
	}
	sw.crossProject = t.collabCrossProject != nil && t.collabCrossProject()
	sw.peerAware = t.peerAware != nil && t.peerAware()
	return sw
}

// WithBoundary wires the per-call read boundary guard: the workspace listed is
// the caller's, so the caller's boundary must admit it. A ctx-less guard judged
// it against the connection's roots, which are another project's for an agent
// pinned elsewhere. Returns the receiver for chaining.
func (t *WorkspaceSessions) WithBoundary(fn BoundaryGuard) *WorkspaceSessions {
	t.boundaryFor = fn
	return t
}

// checkBoundary applies the per-call guard when wired.
func (t *WorkspaceSessions) checkBoundary(ctx context.Context, workspace string) error {
	if t.boundaryFor != nil {
		return t.boundaryFor(ctx, workspace)
	}
	return nil
}

// WithNamespace wires the connection's namespace, which scopes the
// roster and the recent-writes feed. Unwired, the namespace is read off the
// caller's own session row.
func (t *WorkspaceSessions) WithNamespace(fn func() string) *WorkspaceSessions {
	t.namespaceFn = fn
	return t
}

// callerNamespace is the namespace the caller sees: its connection's, or —
// unwired — the one on its own session row.
func (t *WorkspaceSessions) callerNamespace(all []session.Info, callerID string) string {
	if t.namespaceFn != nil {
		return t.namespaceFn()
	}
	if callerID == "" && t.selfSessID != nil {
		callerID = t.selfSessID()
	}
	return session.NamespaceOf(all, callerID)
}
