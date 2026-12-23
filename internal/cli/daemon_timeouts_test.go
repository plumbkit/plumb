package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/mcp"
)

// internal/config cannot take its defaults from the transport layer, so the two
// copies are held together here.
func TestDaemonTimeoutDefaults_MatchTheServer(t *testing.T) {
	d := config.Defaults().Daemon
	if d.ToolExecTimeout.Duration != mcp.DefaultToolExecTimeout {
		t.Errorf("daemon.tool_exec_timeout defaults to %v, the server to %v", d.ToolExecTimeout, mcp.DefaultToolExecTimeout)
	}
	if d.WriteTimeout.Duration != mcp.DefaultWriteTimeout {
		t.Errorf("daemon.write_timeout defaults to %v, the server to %v", d.WriteTimeout, mcp.DefaultWriteTimeout)
	}
}

// serveConfigured runs a real session over a pipe against a daemon whose global
// config is cfg, and returns the client's end. done closes when it ends.
func serveConfigured(t *testing.T, cfg config.Config) (client net.Conn, done chan struct{}) {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	serverConn, clientConn := net.Pipe()
	done = make(chan struct{})
	go func() {
		defer close(done)
		handleConn(context.Background(), serverConn, detectTestPool(), nil, nil, nil, config.NewStore(cfg), nil, nil, nil,
			daemonBoot{startedAt: time.Now()}, newSharedBudgets(), newConnRegistry(), nil)
	}()
	t.Cleanup(func() {
		_ = clientConn.Close()
		<-done
	})
	_ = clientConn.SetDeadline(time.Now().Add(20 * time.Second))
	return clientConn, done
}

const initializeFrame = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"timeouts-test","version":"1"}}}` + "\n"

// The configured limit has to reach a live session, and the error it produces has
// to name the key that raised it: a launched daemon cannot see the variable.
func TestHandleConn_AppliesTheConfiguredToolExecTimeout(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".plumb"), 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "big.txt")
	if err := os.WriteFile(file, []byte(strings.Repeat("0123456789abcde\n", 1<<18)), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.Daemon.ToolExecTimeout = config.Duration{Duration: time.Nanosecond}
	client, _ := serveConfigured(t, cfg)

	r := bufio.NewReader(client)
	call := func(id int, frame string) string {
		t.Helper()
		if _, err := client.Write([]byte(frame)); err != nil {
			t.Fatal(err)
		}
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
	call(1, initializeFrame)
	if _, err := client.Write([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	call(2, fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"session_start","arguments":{"workspace":%q}}}`+"\n", root))
	// A nanosecond expires long before a 4 MiB file is read, but a loaded machine
	// may finish both before the dispatcher looks, so a few attempts are allowed.
	// Under the 10 s default none of them could time out.
	var reply string
	for id := 3; id < 13; id++ {
		reply = call(id, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"read_file","arguments":{"file_path":%q}}}`+"\n", id, file))
		if strings.Contains(reply, "execution deadline") {
			if !strings.Contains(reply, "[daemon] tool_exec_timeout") {
				t.Errorf("the deadline error does not name the config key that raises it:\n%s", reply)
			}
			return
		}
	}
	t.Fatalf("no read_file call hit the configured 1ns limit; last reply:\n%.600s", reply)
}

// A client that stops reading must lose its connection at the configured limit.
// The default is 30 s, so ending within the 15 s below proves the setting arrived,
// and the session that outlives the same silence with no limit proves that the
// limit is what ended it.
func TestHandleConn_AppliesTheConfiguredWriteTimeout(t *testing.T) {
	silentClient := func(t *testing.T, limit time.Duration) (done chan struct{}) {
		t.Helper()
		cfg := config.Defaults()
		cfg.Daemon.WriteTimeout = config.Duration{Duration: limit}
		client, done := serveConfigured(t, cfg)
		if _, err := client.Write([]byte(initializeFrame)); err != nil {
			t.Fatal(err)
		}
		return done
	}
	t.Run("20ms ends the session", func(t *testing.T) {
		select {
		case <-silentClient(t, 20*time.Millisecond):
		case <-time.After(15 * time.Second):
			t.Fatal("the session outlived its configured 20ms write limit with a client that never reads")
		}
	})
	t.Run("0 leaves it open", func(t *testing.T) {
		select {
		case <-silentClient(t, 0):
			t.Fatal("the session ended although the write limit is off")
		case <-time.After(300 * time.Millisecond):
		}
	})
}
