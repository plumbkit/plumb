//go:build integration

package tools_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// descendantsRSSKiB is the resident memory, in KiB, of every process descended from
// this test: the language servers it started, and the node children they start.
func descendantsRSSKiB(t *testing.T) int {
	t.Helper()
	out, err := exec.Command("ps", "-axo", "pid=,ppid=,rss=").Output()
	if err != nil {
		t.Skipf("ps is unavailable: %v", err)
	}
	type proc struct{ ppid, rss int }
	procs := map[int]proc{}
	for line := range strings.SplitSeq(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 {
			continue
		}
		pid, _ := strconv.Atoi(f[0])
		ppid, _ := strconv.Atoi(f[1])
		rss, _ := strconv.Atoi(f[2])
		procs[pid] = proc{ppid, rss}
	}
	total := 0
	for pid, p := range procs {
		for cur, hops := pid, 0; hops < 16; hops++ {
			parent := procs[cur].ppid
			if parent == os.Getpid() {
				total += p.rss
				break
			}
			if parent <= 1 {
				break
			}
			cur = parent
		}
	}
	return total
}

// TestIntegration_ManyDocumentSymbolCalls_LeaveABoundedNumberOfDocumentsOpen is the leak
// the real servers showed: a query per file over many files left every document open
// (600 calls, 600 opens, 0 closes), and the server's resident memory climbed with
// them. The files are asked about twice over: inside the project, which the server
// analyses whether a file is open or not, and outside it (what a dependency under
// node_modules or site-packages is), where the server holds a file only while it is
// open and a leak shows in its memory. It logs the memory before and after, which is a
// measurement and not an assertion, and asserts what the tracker promises: at most 64
// documents open that nothing holds, however many were asked about.
func TestIntegration_ManyDocumentSymbolCalls_LeaveABoundedNumberOfDocumentsOpen(t *testing.T) {
	const (
		files = 600
		bound = 64
	)
	for _, srv := range []boundCase{
		{
			name: "pyright",
			start: func(t *testing.T, ws string) lsp.Client {
				t.Helper()
				return startPyrightAdapter(t, ws, newTestInvalidator(t))
			},
			file: func(i int) (string, string) {
				return fmt.Sprintf("m%03d.py", i), fmt.Sprintf("def f%d() -> int:\n    return %d\n", i, i)
			},
		},
		{
			name:  "typescript-language-server",
			start: startTypeScriptAdapter,
			file: func(i int) (string, string) {
				return fmt.Sprintf("m%03d.ts", i), fmt.Sprintf("export const x%d: number = %d\n", i, i)
			},
			extra: map[string]string{"tsconfig.json": "{\"compilerOptions\": {\"strict\": true}, \"include\": [\"*.ts\"]}\n"},
		},
	} {
		t.Run(srv.name, func(t *testing.T) {
			for _, outside := range []bool{false, true} {
				t.Run(map[bool]string{false: "inside the project", true: "outside the project"}[outside], func(t *testing.T) {
					runManyDocumentSymbolCalls(t, srv, outside, files, bound)
				})
			}
		})
	}
}

// boundCase is one language server, and the project and documents to ask it about.
type boundCase struct {
	name  string
	start func(t *testing.T, ws string) lsp.Client
	file  func(i int) (name, src string) // the i'th document
	extra map[string]string              // project files the server wants beside them, by name
}

// runManyDocumentSymbolCalls starts a server over a fresh project and asks it for the
// symbols of files documents, one call each, with the documents inside the project
// directory or in another one.
func runManyDocumentSymbolCalls(t *testing.T, c boundCase, outside bool, files, bound int) {
	t.Helper()
	ws := t.TempDir()
	docs := ws
	if outside {
		docs = t.TempDir()
	}
	names := make([]string, files)
	for i := range files {
		fileName, src := c.file(i)
		names[i] = fileName
		if err := os.WriteFile(filepath.Join(docs, fileName), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for fileName, src := range c.extra {
		if err := os.WriteFile(filepath.Join(ws, fileName), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	client := c.start(t, ws)
	var opened, closed atomic.Int64
	client.Subscribe(func(method string, _ json.RawMessage) {
		switch method {
		case protocol.MethodPlumbDocumentOpened:
			opened.Add(1)
		case protocol.MethodPlumbDocumentClosed:
			closed.Add(1)
		}
	})
	query := func(fileName string) int {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		syms, err := client.DocumentSymbols(ctx, protocol.DocumentSymbolParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.FileURI(filepath.Join(docs, fileName))},
		})
		if err != nil {
			t.Fatalf("DocumentSymbols(%s) = %v", fileName, err)
		}
		return len(syms)
	}
	// The server answers nothing until it has loaded the project.
	for deadline := time.Now().Add(60 * time.Second); query(names[0]) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("the server never answered for the first file")
		}
		time.Sleep(300 * time.Millisecond)
	}

	before := descendantsRSSKiB(t)
	for _, fileName := range names {
		if query(fileName) == 0 {
			t.Fatalf("DocumentSymbols(%s) returned no symbols: the document was not held for the request", fileName)
		}
	}
	after := descendantsRSSKiB(t)

	t.Logf("%s (outside the project: %v): %d calls: %d didOpen, %d didClose, %d left open (bound %d); server memory %d MiB before, %d MiB after",
		c.name, outside, files, opened.Load(), closed.Load(), opened.Load()-closed.Load(), bound, before/1024, after/1024)
	if open := opened.Load() - closed.Load(); open > int64(bound) {
		t.Fatalf("%d documents were left open after %d calls, want at most %d", open, files, bound)
	}
}
