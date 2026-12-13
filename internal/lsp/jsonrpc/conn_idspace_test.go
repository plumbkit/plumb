package jsonrpc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"
)

// wireHarness is a Conn on in-memory pipes with the language server's end in the
// test's hands: send puts a message on the wire to the client, and next reads what
// the client wrote.
type wireHarness struct {
	t          *testing.T
	conn       *Conn
	toClient   io.Writer
	fromClient chan wireMessage
}

func newWireHarness(t *testing.T) *wireHarness {
	t.Helper()
	pr, pw := io.Pipe()
	cr, cw := io.Pipe()
	h := &wireHarness{t: t, conn: NewConn(pr, cw), toClient: pw, fromClient: make(chan wireMessage, 4)}
	t.Cleanup(func() { _ = h.conn.Close() })
	go func() {
		r := bufio.NewReader(cr)
		for {
			msg, err := readMessage(r)
			if err != nil {
				return
			}
			h.fromClient <- msg
		}
	}()
	return h
}

func (h *wireHarness) send(msg wireMessage) {
	h.t.Helper()
	if _, err := h.toClient.Write([]byte(frame(msg))); err != nil {
		h.t.Fatal(err)
	}
}

func (h *wireHarness) next(what string) wireMessage {
	h.t.Helper()
	select {
	case m := <-h.fromClient:
		return m
	case <-time.After(2 * time.Second):
		h.t.Fatalf("timeout waiting for %s", what)
		return wireMessage{}
	}
}

// The server numbers its requests to the client in its own ID space, which
// overlaps the client's: a pending call and a server request can carry the same
// ID, and only the method tells them apart. gopls does exactly this once the
// client advertises window.workDoneProgress, because window/workDoneProgress/create
// takes its first ID and client/registerCapability falls on 2, the ID of the
// client's own second call. The request must reach the handler and be answered,
// and the call must go on waiting for its real response.
func TestConn_ServerRequestMayShareAPendingCallsID(t *testing.T) {
	h := newWireHarness(t)
	handled := make(chan string, 1)
	h.conn.SetRequestHandler(func(_ context.Context, method string, _ json.RawMessage) (any, error) {
		handled <- method
		return nil, nil
	})

	type outcome struct {
		got string
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		var got string
		err := h.conn.Call(context.Background(), "textDocument/documentSymbol", nil, &got)
		done <- outcome{got, err}
	}()
	call := h.next("the client's call")

	h.send(wireMessage{JSONRPC: "2.0", ID: call.ID, Method: "client/registerCapability", Params: json.RawMessage(`{}`)})
	select {
	case method := <-handled:
		if method != "client/registerCapability" {
			t.Fatalf("handler saw %q, want the server's request", method)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the server's request never reached the handler: it was taken for the response to the pending call")
	}
	resp := h.next("the answer to the server's request")
	if resp.Method != "" || string(resp.ID) != string(call.ID) || resp.Error != nil {
		t.Fatalf("answer to the server's request = %+v, want a success response with ID %s", resp, call.ID)
	}
	select {
	case o := <-done:
		t.Fatalf("the call returned (%q, %v) on the server's request, before its own response", o.got, o.err)
	case <-time.After(200 * time.Millisecond):
	}

	h.send(wireMessage{JSONRPC: "2.0", ID: call.ID, Result: json.RawMessage(`"the real answer"`)})
	select {
	case o := <-done:
		if o.err != nil || o.got != "the real answer" {
			t.Fatalf("call = (%q, %v), want the response that carried no method", o.got, o.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the call never received its own response")
	}
}

// A message with a method and a result or an error is neither a request (which has
// neither) nor a response (which has no method), so it is malformed. A server that
// stamps its method onto a reply is read as answering the call its ID names: the
// alternative is a call that waits for a response it has already been sent until
// its deadline, however long that is.
func TestConn_MessageWithAMethodAndAResultAnswersThePendingCall(t *testing.T) {
	for _, tt := range []struct {
		name   string
		result json.RawMessage
		err    *wireError // what the server sent; the call must fail with it
		want   string
	}{
		{name: "result", result: json.RawMessage(`"the answer"`), want: "the answer"},
		{name: "null result", result: json.RawMessage(`null`)},
		{name: "error", err: &wireError{Code: -32000, Message: "the server failed"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newWireHarness(t)
			var handled atomic.Int32
			h.conn.SetRequestHandler(func(context.Context, string, json.RawMessage) (any, error) {
				handled.Add(1)
				return nil, nil
			})

			// The call's own deadline is far past the test's patience, so a call that
			// is left waiting fails here and is not mistaken for one that finished.
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			type outcome struct {
				got string
				err error
			}
			done := make(chan outcome, 1)
			go func() {
				var got string
				err := h.conn.Call(ctx, "textDocument/hover", nil, &got)
				done <- outcome{got, err}
			}()
			call := h.next("the client's call")

			h.send(wireMessage{JSONRPC: "2.0", ID: call.ID, Method: "textDocument/hover", Result: tt.result, Error: tt.err})
			select {
			case o := <-done:
				var sent *wireError
				switch {
				case tt.err != nil && (!errors.As(o.err, &sent) || *sent != *tt.err):
					t.Errorf("call error = %v, want the server's %v", o.err, tt.err)
				case tt.err == nil && o.err != nil:
					t.Errorf("call error = %v, want none", o.err)
				case o.got != tt.want:
					t.Errorf("call result = %q, want %q", o.got, tt.want)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("the call went on waiting after the server's reply, which carried a method as well as its result")
			}
			if n := handled.Load(); n != 0 {
				t.Errorf("the request handler ran %d time(s) for a message that answered a call", n)
			}
		})
	}
}

// The control: the same malformed message with an ID no call is waiting on has
// nothing to answer, so it is left as it was before, a request its method names.
// The reading of a stray method as a response is only for a call that is waiting.
func TestConn_MessageWithAMethodAndAResultNamingNoCallIsStillARequest(t *testing.T) {
	h := newWireHarness(t)
	handled := make(chan string, 1)
	h.conn.SetRequestHandler(func(_ context.Context, method string, _ json.RawMessage) (any, error) {
		handled <- method
		return nil, nil
	})

	h.send(wireMessage{JSONRPC: "2.0", ID: json.RawMessage(`99`), Method: "client/registerCapability", Result: json.RawMessage(`true`)})
	select {
	case method := <-handled:
		if method != "client/registerCapability" {
			t.Fatalf("handler saw %q, want the message's method", method)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a message naming no waiting call never reached the handler")
	}
	if resp := h.next("the answer to the request"); string(resp.ID) != "99" || resp.Method != "" {
		t.Fatalf("answer = %+v, want a response with ID 99", resp)
	}
}
