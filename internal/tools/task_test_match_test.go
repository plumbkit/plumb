package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/toolerror"
)

func TestHasGoTestFilter(t *testing.T) {
	for _, tc := range []struct {
		argv   []string
		filter string
		want   bool
	}{
		{[]string{"go", "test", "-run", "TestA"}, "TestA", true},
		{[]string{"go", "test", "-run=TestA"}, "TestA", true},
		{[]string{"go", "test", "-run=TestB"}, "TestA", false},
		{[]string{"go", "test", "--run", "TestA"}, "TestA", true},
		{[]string{"go", "test", "-test.run=TestA"}, "TestA", true},
		{[]string{"runner", "test", "-run", "TestA"}, "TestA", false},
		{[]string{"go", "test", "./..."}, "", false},
	} {
		if got := hasGoTestFilter(tc.argv, tc.filter); got != tc.want {
			t.Errorf("hasGoTestFilter(%q, %q) = %t, want %t", tc.argv, tc.filter, got, tc.want)
		}
	}
}

func TestGoTestNoMatches(t *testing.T) {
	const noMatch = "ok  \texample.invalid/a\t0.001s [no tests to run]\n"
	const noFiles = "?   \texample.invalid/b\t[no test files]\n"
	const passed = "ok  \texample.invalid/c\t(cached)\n"
	for _, tc := range []struct {
		name   string
		output string
		want   bool
	}{
		{"all summaries empty", noMatch + noFiles, true},
		{"matched in another package", passed + noMatch + noFiles, false},
		{"only packages without test files", noFiles, true},
		{"no verdict", "diagnostics: [no tests to run]\n", false},
		{"json", "{\"Action\":\"output\",\"Package\":\"example.invalid/a\",\"Output\":\"ok  \\texample.invalid/a\\t0.001s [no tests to run]\\n\"}\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := goTestNoMatches(tc.output); got != tc.want {
				t.Errorf("goTestNoMatches = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestRunTask_WireTestOutcome(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"go.mod":         "module example.invalid/filterfixture\n\ngo 1.27\n",
		"empty/empty.go": "package empty\n",
		"result_test.go": "package filterfixture\nimport \"testing\"\n" +
			"func TestPass(t *testing.T) {}\n" +
			"func TestFails(t *testing.T) { t.Fatal(\"fixture failure\") }\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		filter string
		target string
		want   string
		kind   toolerror.Kind
	}{
		{"passing filter", "^TestPass$", ".", "→ ok", ""},
		{"zero matches", "^TestNonexistent$", ".", "matched no tests for filter", toolerror.KindTaskNoMatch},
		{"failure", "^TestFails$", ".", "fixture failure", toolerror.KindTaskCommandFailed},
		{"unfiltered package without tests", "", "./empty", "[no test files]", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := NewTasks(WriteDeps{}, func(_ context.Context, req TaskRequest) (TaskCommand, error) {
				argv := []string{"go", "test"}
				if req.Run != "" {
					argv = append(argv, "-run", req.Run)
				}
				argv = append(argv, tc.target)
				return TaskCommand{
					Slot: req.Slot, WorkingDir: root, Provenance: "default",
					Steps: [][]string{argv},
				}, nil
			})
			srv := mcp.New(mcp.ServerInfo{Name: "test", Version: "0"})
			srv.Register(tool)
			var observed bool
			srv.OnAfterTool = func(_ context.Context, _ string, _ json.RawMessage, output, msg string, _ time.Duration, failed bool, failure *toolerror.Error) {
				observed = true
				if failed != (tc.kind != "") || (failure == nil && tc.kind != "" || failure != nil && failure.Kind != tc.kind) {
					t.Errorf("observer: failed=%v failure=%v, want kind %q", failed, failure, tc.kind)
				}
				if !strings.Contains(output, tc.want) {
					t.Errorf("observer lost report: %s", output)
				}
				if strings.Contains(msg, "fixture failure") || failed != (msg != "") {
					t.Errorf("observer error message = %q", msg)
				}
			}
			req := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"run_task","arguments":{"slot":"test","run":` +
				strconv.Quote(tc.filter) + `}}}` + "\n"
			var out bytes.Buffer
			if err := srv.Serve(context.Background(), strings.NewReader(req), &out); err != nil {
				t.Fatal(err)
			}
			var wire struct {
				Result struct {
					IsError bool
					Content []struct{ Text string }
				}
			}
			if err := json.Unmarshal(out.Bytes(), &wire); err != nil {
				t.Fatalf("decode MCP result: %v (%s)", err, &out)
			}
			if !observed || wire.Result.IsError != (tc.kind != "") || len(wire.Result.Content) != 1 ||
				!strings.Contains(wire.Result.Content[0].Text, tc.want) {
				t.Fatalf("wrong MCP result or observer missing: %s", &out)
			}
		})
	}
}

func TestTaskStepFailure_Interrupted(t *testing.T) {
	for _, tc := range []struct {
		result ExecResult
		want   toolerror.Kind
	}{
		{ExecResult{TimedOut: true, ExitCode: -1}, toolerror.KindTaskTimeout},
		{ExecResult{Cancelled: true, ExitCode: -1}, toolerror.KindTaskCancelled},
	} {
		if kind, _ := taskStepFailure(nil, tc.result, ""); kind != tc.want {
			t.Errorf("taskStepFailure(%+v) = %q, want %q", tc.result, kind, tc.want)
		}
	}
}
