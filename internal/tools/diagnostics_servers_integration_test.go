//go:build integration

package tools_test

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/adapters/swift"
	ts "github.com/plumbkit/plumb/internal/lsp/adapters/typescript"
	"github.com/plumbkit/plumb/internal/lsp/jsonrpc"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/tools"
)

// startSourceKitAdapter spawns sourcekit-lsp over ws, with background indexing off:
// with it on the server spawns a swift-build in a process group of its own, which
// killing the server leaves behind. Skips when sourcekit-lsp is not installed.
func startSourceKitAdapter(t *testing.T, ws string) lsp.Client {
	t.Helper()
	bin, err := exec.LookPath("sourcekit-lsp")
	if err != nil {
		t.Skip("sourcekit-lsp not found on PATH")
	}
	conn := spawnServer(t, exec.Command(bin))
	ad := swift.New(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	params := swift.DefaultInitParams(protocol.FileURI(ws))
	params.InitializationOptions = map[string]any{"backgroundIndexing": false}
	if _, err := ad.Initialize(ctx, params); err != nil {
		t.Fatal("initialize:", err)
	}
	if err := ad.Initialized(ctx); err != nil {
		t.Fatal("initialized:", err)
	}
	return ad
}

// startTypeScriptAdapter spawns typescript-language-server over ws, pointed at the
// tsserver.js named by PLUMB_TSSERVER, or else at the global typescript install (the
// workspace carries none). Skips when either is missing: typescript 7 ships no
// tsserver.js, so the install must be typescript 5 or 6.
func startTypeScriptAdapter(t *testing.T, ws string) lsp.Client {
	t.Helper()
	bin, err := exec.LookPath("typescript-language-server")
	if err != nil {
		t.Skip("typescript-language-server not found on PATH")
	}
	lib := os.Getenv("PLUMB_TSSERVER")
	if lib == "" {
		root, err := exec.Command("npm", "root", "-g").Output()
		if err != nil {
			t.Skip("npm root -g failed: no typescript install to point the server at")
		}
		lib = filepath.Join(strings.TrimSpace(string(root)), "typescript", "lib", "tsserver.js")
	}
	if _, err := os.Stat(lib); err != nil {
		t.Skip("tsserver.js not found at " + lib + ": npm i -g typescript@5, or set PLUMB_TSSERVER")
	}
	conn := spawnServer(t, exec.Command(bin, "--stdio"))
	ad := ts.New(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	params := ts.DefaultInitParams(protocol.FileURI(ws))
	params.InitializationOptions = map[string]any{"tsserver": map[string]any{"path": lib}}
	if _, err := ad.Initialize(ctx, params); err != nil {
		t.Fatal("initialize:", err)
	}
	if err := ad.Initialized(ctx); err != nil {
		t.Fatal("initialized:", err)
	}
	return ad
}

// spawnServer starts cmd and returns the JSON-RPC connection to it, both cleaned up
// with the test.
func spawnServer(t *testing.T, cmd *exec.Cmd) *jsonrpc.Conn {
	t.Helper()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal("stdin pipe:", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal("stdout pipe:", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start %s: %v", cmd.Path, err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	conn := jsonrpc.NewConn(stdout, stdin)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// startZLSClient starts zls behind the zig adapter, as an lsp.Client.
func startZLSClient(t *testing.T, ws string) lsp.Client {
	t.Helper()
	return startZLSAdapter(t, ws)
}

// realServer is one of the language servers that publish no document versions: what
// separates a close's answer from an analysis of the reopened document is only the
// order they arrive in, or nothing at all.
type realServer struct {
	name      string
	start     func(t *testing.T, ws string) lsp.Client
	clean     [2]string // file name, source
	broken    [2]string
	extra     map[string]string // project files the server wants beside them, by name
	symbol    string            // a name declared in both files, which find_references is asked about
	refLine   int               // a position inside that name
	refColumn int
}

var realServers = []realServer{
	{
		name:  "zls",
		start: startZLSClient,
		clean: [2]string{"clean.zig", "pub fn foo() void {}\npub fn bar() void {\n    foo();\n}\n"},
		// A syntax error is zls's own: no zig toolchain is needed to find it.
		broken:  [2]string{"broken.zig", "pub fn foo() void {\n    const x = ;\n}\n"},
		symbol:  "foo",
		refLine: 0, refColumn: 8,
	},
	{
		name:    "sourcekit-lsp",
		start:   startSourceKitAdapter,
		clean:   [2]string{"clean.swift", "func foo() {}\nfunc bar() {\n    foo()\n}\n"},
		broken:  [2]string{"broken.swift", "func foo() {\n    let x: Int = \"s\"\n}\n"},
		symbol:  "foo",
		refLine: 0, refColumn: 5,
	},
	{
		name:    "typescript-language-server",
		start:   startTypeScriptAdapter,
		clean:   [2]string{"clean.ts", "export function foo(): number { return 1 }\nexport function bar(): number { return foo() }\n"},
		broken:  [2]string{"broken.ts", "export function foo(): number { return \"s\" }\n"},
		extra:   map[string]string{"tsconfig.json": "{\"compilerOptions\": {\"strict\": true}, \"include\": [\"*.ts\"]}\n"},
		symbol:  "foo",
		refLine: 0, refColumn: 18,
	},
}

// TestIntegration_Diagnostics_ParallelWithFindReferences_RealServers runs
// find_references and diagnostics at one file together, against a fresh server each
// time, for a clean file and one with an error in it. These servers publish no
// document versions and answer a close with an empty publishDiagnostics (or, for
// sourcekit-lsp, with nothing), so the close's answer and the analysis are told apart
// by nothing but their order. Calls on one file share one open of it and only the
// last to finish sends the close: a diagnostics call whose cache had been told of a
// close that was never sent waited out its whole timeout for a publish that was not
// coming, and one on a server that never answers a close had its analysis taken for
// that answer. Every call must be answered, correctly, and promptly.
func TestIntegration_Diagnostics_ParallelWithFindReferences_RealServers(t *testing.T) {
	const (
		fresh   = 4 // servers, each started cold
		rounds  = 6 // rounds of overlapping calls on each
		workers = 4
	)
	for _, srv := range realServers {
		t.Run(srv.name, func(t *testing.T) {
			var (
				mu      sync.Mutex
				answers int
				wrong   []string
				slowest time.Duration
			)
			for run := range fresh {
				ws := t.TempDir()
				files := []struct {
					path      string
					wantError bool
				}{{filepath.Join(ws, srv.clean[0]), false}, {filepath.Join(ws, srv.broken[0]), true}}
				written := map[string]string{srv.clean[0]: srv.clean[1], srv.broken[0]: srv.broken[1]}
				maps.Copy(written, srv.extra)
				for name, src := range written {
					if err := os.WriteFile(filepath.Join(ws, name), []byte(src), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				ad := srv.start(t, ws)
				inv := newTestInvalidator(t).WithSettling(200*time.Millisecond, 2*time.Second)
				ad.Subscribe(inv.Handle)
				refs := tools.NewFindReferences(ad, nil, time.Minute, 30*time.Second)
				diag := tools.NewDiagnosticsWithOpener(inv, ad)

				// A server answers nothing until it has loaded the project: ask, by name, until it
				// knows foo. By name is the harder way: the file's symbols are asked for before the
				// call has opened the file, which typescript-language-server answers with none
				// unless the adapter holds the document for the request.
				warmed, out := false, ""
				for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline) && !warmed; {
					ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					out, _ = refs.Execute(ctx, navArgs(t, map[string]any{"uri": files[0].path, "symbol_name": srv.symbol}))
					cancel()
					if warmed = strings.Contains(out, "reference"); !warmed {
						time.Sleep(500 * time.Millisecond)
					}
				}
				if !warmed {
					t.Fatalf("fresh %d: warm-up find_references never found foo: last answer %q", run+1, out)
				}

				for round := range rounds {
					var wg sync.WaitGroup
					for w := range workers {
						f := files[(round+w)%len(files)]
						wg.Add(1)
						go func() {
							defer wg.Done()
							ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
							defer cancel()
							if w%2 == 0 {
								// Alternate rounds ask by name and by position: by name the call
								// reads the file's symbols first, which is a window of its own.
								args := map[string]any{"uri": f.path, "line": srv.refLine, "character": srv.refColumn}
								if round%2 == 1 {
									args = map[string]any{"uri": f.path, "symbol_name": srv.symbol}
								}
								_, _ = refs.Execute(ctx, navArgs(t, args))
								return
							}
							start := time.Now()
							out, err := diag.Execute(ctx, navArgs(t, map[string]any{"uri": f.path}))
							took := time.Since(start)
							mu.Lock()
							defer mu.Unlock()
							answers++
							slowest = max(slowest, took)
							if err != nil || strings.Contains(out, "timed out") || took > 5*time.Second || strings.Contains(out, "No issues") == f.wantError {
								wrong = append(wrong, fmt.Sprintf("fresh %d round %d %s: %q err=%v took %v", run+1, round+1, filepath.Base(f.path), out, err, took))
							}
						}()
					}
					wg.Wait()
				}
			}
			t.Logf("%s: %d fresh servers x %d rounds: %d diagnostics answers, %d wrong or timed out, slowest answer %v",
				srv.name, fresh, rounds, answers, len(wrong), slowest.Round(time.Millisecond))
			if answers == 0 {
				t.Fatal("no diagnostics answers were collected: the run measured nothing")
			}
			if len(wrong) > 0 {
				// All of them: a log that shows only the first few cannot say whether the rest
				// were the same failure, and a wrong verdict is not a slow one.
				t.Fatalf("%d of %d diagnostics answers were wrong or timed out:\n%s", len(wrong), answers, strings.Join(wrong, "\n"))
			}
		})
	}
}
