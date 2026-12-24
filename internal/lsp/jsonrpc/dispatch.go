package jsonrpc

import (
	"context"
	"log/slog"
)

// dispatch routes one message the read loop decoded: a response to the pending
// call it answers, a server request to the handler, or a server notification to
// the delivery queue.
func (c *Conn) dispatch(msg wireMessage) {
	// A message has an ID when it is either a response to one of our calls or a
	// server-initiated request. The spec allows string or integer IDs; we store
	// the raw JSON as the map key so both forms round-trip without conversion.
	if len(msg.ID) > 0 && string(msg.ID) != "null" {
		// A message with a method is a request, whatever its ID: the server numbers
		// its requests in its own ID space, which overlaps ours (gopls's second
		// request to the client is ID 2, as is the client's second call). Matching
		// on the ID first would hand that request to the pending call as its
		// answer and leave the request unanswered. Handle it in a goroutine so the
		// read loop can keep draining the wire.
		if msg.Method != "" {
			if c.answersPendingCall(msg) {
				return
			}
			go c.handleServerRequest(msg)
			return
		}
		c.deliverResponse(msg)
		return
	}
	// Server-initiated notification.
	if msg.Method == "" {
		return
	}
	// Queue for in-order, single-goroutine delivery. Spawning a goroutine per
	// notification raced: an out-of-order publishDiagnostics for a URI could leave
	// the stale set winning, and a flood spawned unbounded goroutines.
	select {
	case c.notifyQ <- notifyItem{method: msg.Method, params: msg.Params}:
	case <-c.done:
	}
}

// answersPendingCall handles a message that carries a method together with a
// result or an error. A request carries neither and a response carries no method,
// so it is malformed, and the only reading that does not strand a caller is that
// it is the response to the call its ID names: a server that stamps its method onto
// a reply would otherwise leave that call waiting until its deadline. It reports
// whether such a call took it. A message with a method and no result or error is a
// real request, and never comes here, so a request that shares a pending call's ID
// is still not mistaken for its answer. One that names no pending call is left to
// the caller, which treats it as the request its method says it is.
func (c *Conn) answersPendingCall(msg wireMessage) bool {
	if len(msg.Result) == 0 && msg.Error == nil {
		return false
	}
	slog.Warn("jsonrpc: message has both a method and a result or error; reading it as a response if a call is waiting",
		"method", msg.Method, "id", string(msg.ID))
	return c.deliverResponse(msg)
}

// deliverResponse hands msg to the pending call its ID names and reports whether
// there was one. A response nobody waits for any more (the call timed out or was
// cancelled) is dropped.
func (c *Conn) deliverResponse(msg wireMessage) bool {
	v, ok := c.pending.Load(string(msg.ID))
	if !ok {
		return false
	}
	p := v.(*pending)
	select {
	case p.ch <- msg:
	case <-p.ctx.Done():
	case <-c.done:
	}
	return true
}

// NotificationsDelivered waits until the handler is done with every notification received
// so far. A response goes straight to its caller, while notifications queue for one
// goroutine, so a caller that has its answer can still be ahead of notifications the
// server sent before it.
func (c *Conn) NotificationsDelivered(ctx context.Context) error {
	reached := make(chan struct{})
	select {
	case c.notifyQ <- notifyItem{reached: reached}:
	case <-c.done:
		return errClosed
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-reached:
		return nil
	case <-c.done:
		return errClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}
