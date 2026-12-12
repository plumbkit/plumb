package jsonrpc

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"
)

// The server numbers its requests to the client in its own ID space, which
// overlaps the client's: a pending call and a server request can carry the same
// ID, and only the method tells them apart. gopls does exactly this once the
// client advertises window.workDoneProgress, because window/workDoneProgress/create
// takes its first ID and client/registerCapability falls on 2, the ID of the
// client's own second call. The request must reach the handler and be answered,
// and the call must go on waiting for its real response.
func TestConn_ServerRequestMayShareAPendingCallsID(t *testing.T) {
	pr, pw := io.Pipe()
	cr, cw := io.Pipe()
	conn := NewConn(pr, cw)
	defer conn.Close()

	handled := make(chan string, 1)
	conn.SetRequestHandler(func(_ context.Context, method string, _ json.RawMessage) (any, error) {
		handled <- method
		return nil, nil
	})
	fromClient := make(chan wireMessage, 4)
	go func() {
		r := bufio.NewReader(cr)
		for {
			msg, err := readMessage(r)
			if err != nil {
				return
			}
			fromClient <- msg
		}
	}()
	next := func(what string) wireMessage {
		t.Helper()
		select {
		case m := <-fromClient:
			return m
		case <-time.After(2 * time.Second):
			t.Fatalf("timeout waiting for %s", what)
			return wireMessage{}
		}
	}

	type outcome struct {
		got string
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		var got string
		err := conn.Call(context.Background(), "textDocument/documentSymbol", nil, &got)
		done <- outcome{got, err}
	}()
	call := next("the client's call")

	req := wireMessage{JSONRPC: "2.0", ID: call.ID, Method: "client/registerCapability", Params: json.RawMessage(`{}`)}
	if _, err := pw.Write([]byte(frame(req))); err != nil {
		t.Fatal(err)
	}
	select {
	case method := <-handled:
		if method != "client/registerCapability" {
			t.Fatalf("handler saw %q, want the server's request", method)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the server's request never reached the handler: it was taken for the response to the pending call")
	}
	resp := next("the answer to the server's request")
	if resp.Method != "" || string(resp.ID) != string(call.ID) || resp.Error != nil {
		t.Fatalf("answer to the server's request = %+v, want a success response with ID %s", resp, call.ID)
	}
	select {
	case o := <-done:
		t.Fatalf("the call returned (%q, %v) on the server's request, before its own response", o.got, o.err)
	case <-time.After(200 * time.Millisecond):
	}

	answer := wireMessage{JSONRPC: "2.0", ID: call.ID, Result: json.RawMessage(`"the real answer"`)}
	if _, err := pw.Write([]byte(frame(answer))); err != nil {
		t.Fatal(err)
	}
	select {
	case o := <-done:
		if o.err != nil || o.got != "the real answer" {
			t.Fatalf("call = (%q, %v), want the response that carried no method", o.got, o.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the call never received its own response")
	}
}
