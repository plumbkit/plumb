package jsonrpc

import (
	"bufio"
	"context"
	"io"
	"testing"
	"time"
)

// A message its sender gave up on is still written, and must not go out behind the
// sender's next one: a didClose ahead of its didOpen leaves the document open for good.
func TestConn_MessagesGoOutInTheOrderTheyWereSent(t *testing.T) {
	serverIn, clientOut := io.Pipe()
	clientIn, _ := io.Pipe()
	conn := NewConn(clientIn, clientOut)
	t.Cleanup(func() { _ = conn.Close(); _ = serverIn.Close() })

	const rounds = 200
	got := make(chan string, 2*rounds)
	go func() {
		r := bufio.NewReader(serverIn)
		for range 2 * rounds {
			msg, err := readMessage(r)
			if err != nil {
				return
			}
			got <- msg.Method
		}
	}()
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	for range rounds {
		_ = conn.Notify(ended, "open", nil)
		if err := conn.Notify(context.Background(), "close", nil); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 2 * rounds {
		want := "open"
		if i%2 == 1 {
			want = "close"
		}
		select {
		case m := <-got:
			if m != want {
				t.Fatalf("message %d is %q, want %q", i, m, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("message %d never went out", i)
		}
	}
}
