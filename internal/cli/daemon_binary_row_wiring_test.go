package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
)

// The snapshot taken in runDaemon reaches each session only through
// handleConn's boot argument. Deleting that one assignment left every unit test
// green while every daemon reported "this platform reports no file identity";
// this drives a real session over a pipe and reads daemon_info's row.
func TestHandleConn_CarriesTheExecutableSnapshotToDaemonInfo(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	exe := filepath.Join(t.TempDir(), "plumb")
	if err := os.WriteFile(exe, []byte("binary"), 0o600); err != nil {
		t.Fatal(err)
	}
	boot := daemonBoot{startedAt: time.Now(), exe: snapshotExecutable(func() (string, error) { return exe, nil }, statFileIdentity)}
	store := config.NewStore(config.Defaults())
	serverConn, clientConn := net.Pipe()
	// Wait for the session to finish before the TempDir cleanup runs: its
	// close unregisters the session under XDG_DATA_HOME, and a cleanup racing
	// that write fails with "directory not empty".
	done := make(chan struct{})
	go func() {
		defer close(done)
		handleConn(context.Background(), serverConn, detectTestPool(), nil, nil, nil, store, nil, nil, nil, boot, newSharedBudgets(), newConnRegistry(), nil)
	}()
	defer func() {
		_ = clientConn.Close()
		<-done
	}()

	_ = clientConn.SetDeadline(time.Now().Add(20 * time.Second))
	r := bufio.NewReader(clientConn)
	send := func(v string) {
		t.Helper()
		if _, err := clientConn.Write([]byte(v + "\n")); err != nil {
			t.Fatal(err)
		}
	}
	await := func(id int) string {
		t.Helper()
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				t.Fatalf("reading response %d: %v", id, err)
			}
			var msg struct {
				ID *int `json:"id"`
			}
			if json.Unmarshal([]byte(line), &msg) == nil && msg.ID != nil && *msg.ID == id {
				return line
			}
		}
	}
	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"wiring-test","version":"1"}}}`)
	await(1)
	send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"daemon_info","arguments":{}}}`)
	reply := await(2)
	if !strings.Contains(reply, "unchanged since this daemon started") || !strings.Contains(reply, exe) {
		t.Errorf("daemon_info's binary row does not reflect the boot snapshot:\n%s", reply)
	}
}
