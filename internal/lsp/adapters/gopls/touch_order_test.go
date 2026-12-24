package gopls_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/plumbkit/plumb/internal/lsp/adapters/gopls"
	"github.com/plumbkit/plumb/internal/lsp/jsonrpc"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// serveBarrier plays gopls on in and out: before it answers a barrier it publishes
// before times, about the files as they were.
func serveBarrier(in io.Reader, out io.Writer, before int) {
	r, w := bufio.NewReader(in), bufio.NewWriter(out)
	send := func(s string) { fmt.Fprintf(w, "Content-Length: %d\r\n\r\n%s", len(s), s) }
	for {
		head, err := r.ReadString('\n')
		if err != nil {
			return
		}
		n, _ := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(head, "Content-Length: ")))
		_, _ = r.ReadString('\n')
		body := make([]byte, n)
		if _, err := io.ReadFull(r, body); err != nil {
			return
		}
		var msg struct {
			ID     json.RawMessage
			Method string
		}
		_ = json.Unmarshal(body, &msg)
		switch msg.Method {
		case mBarrier:
			for range before {
				send(`{"jsonrpc":"2.0","method":"textDocument/publishDiagnostics","params":{"uri":"file:///x.go","diagnostics":[]}}`)
			}
			send(`{"jsonrpc":"2.0","id":` + string(msg.ID) + `,"error":{"code":-32601,"message":"no"}}`)
		case mPull:
			send(`{"jsonrpc":"2.0","id":` + string(msg.ID) + `,"result":{"kind":"full","items":[]}}`)
		}
		_ = w.Flush()
	}
}

// Whatever gopls published before it answered the barrier reaches the subscribers before
// the touch does; behind it, it would be taken for a publish about the files as they are.
func TestDiagnostic_TheTouchComesBehindEarlierPublishes(t *testing.T) {
	const before = 60
	for range 20 {
		serverIn, clientOut := io.Pipe()
		clientIn, serverOut := io.Pipe()
		conn := jsonrpc.NewConn(clientIn, clientOut)
		go serveBarrier(serverIn, serverOut, before)
		ad := gopls.New(conn)
		var published atomic.Int32
		atTouch := int32(-1)
		ad.Subscribe(func(method string, _ json.RawMessage) {
			switch method {
			case protocol.MethodPublishDiagnostics:
				published.Add(1)
			case protocol.MethodPlumbDocumentTouched:
				atTouch = published.Load()
			}
		})
		_, uri := goFile(t, "a.go", "package a\n")
		err := pullCtx(context.Background(), t, ad, uri)
		_ = conn.Close()
		_ = serverIn.Close()
		_ = serverOut.Close()
		if err != nil {
			t.Fatal(err)
		}
		if atTouch != before {
			t.Fatalf("the touch came behind %d of %d publishes", atTouch, before)
		}
	}
}
