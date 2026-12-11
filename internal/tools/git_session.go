package tools

// git_session.go — whose session a git call acts for. On a connection that
// carries several agents the connection's session is the owner's, so the
// cross-session ref guard, the peer-intent warning and the background-op
// report key are the CALLING agent's identity, resolved per call.

import "context"

// WithSessionFor wires the per-call session identity: the calling agent's own
// session ID and name. Their answers are final, an empty one included, so an
// agent with no identity of its own is never keyed as another agent. Returns
// the receiver for chaining.
func (t *Git) WithSessionFor(id, name func(ctx context.Context) string) *Git {
	t.sessIDForFn = id
	t.sessNameForFn = name
	return t
}

// sessionIDAt is the calling agent's session ID: the per-call resolver's answer
// when wired, else the connection's (WithSession), else "".
func (t *Git) sessionIDAt(ctx context.Context) string {
	switch {
	case t.sessIDForFn != nil:
		return t.sessIDForFn(ctx)
	case t.sessID != nil:
		return t.sessID()
	}
	return ""
}

// sessionNameAt is the calling agent's session name, on the same rule.
func (t *Git) sessionNameAt(ctx context.Context) string {
	switch {
	case t.sessNameForFn != nil:
		return t.sessNameForFn(ctx)
	case t.sessNameFn != nil:
		return t.sessNameFn()
	}
	return ""
}
