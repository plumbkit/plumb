package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/tools"
)

// The four navigation tools PLAN-581 takes out of tools/list. Spelled out here
// rather than read from tools.DefaultHiddenTools, so emptying that set fails
// this test instead of silently passing it.
var planHidden = []string{"get_definition", "explain_symbol", "call_hierarchy", "type_hierarchy"}

// TestToolVisible_DefaultHiddenUnderEveryProfileButAll: the four are left out
// whatever the profile resolves to — lean, full, or auto for a client that
// sees only tools/list — and "all", from config or a per-client override,
// brings them back.
func TestToolVisible_DefaultHiddenUnderEveryProfileButAll(t *testing.T) {
	hiding := map[string]*connSession{
		"lean":             newProfileSession(t, config.ToolsConfig{Profile: "lean"}, "claude-code"),
		"full":             newProfileSession(t, config.ToolsConfig{Profile: "full"}, "claude-code"),
		"auto/claude-code": newProfileSession(t, config.ToolsConfig{}, "claude-code"),
		"auto/unknown":     newProfileSession(t, config.ToolsConfig{}, "some-new-client"),
	}
	for label, s := range hiding {
		for _, name := range planHidden {
			if s.toolVisible(name) {
				t.Errorf("%s: %s is advertised; it should be hidden by default", label, name)
			}
		}
		if !s.toolVisible("find_references") || !s.toolVisible("read_symbol") {
			t.Errorf("%s: the tools that replace them must stay advertised", label)
		}
	}

	showing := map[string]*connSession{
		"all":        newProfileSession(t, config.ToolsConfig{Profile: "all"}, "claude-code"),
		"client:all": newProfileSession(t, config.ToolsConfig{Profile: "lean", ClientProfiles: map[string]string{"claude-code": "all"}}, "claude-code/2.1"),
	}
	for label, s := range showing {
		for _, name := range planHidden {
			if !s.toolVisible(name) {
				t.Errorf("%s: %s is hidden; profile all must advertise it", label, name)
			}
		}
		if !s.toolVisible("copy_file") {
			t.Errorf("%s: profile all must advertise every tool", label)
		}
	}
}

// TestHiddenToolCount_CountsWhatTheProfileLeavesOut keeps session_start's
// "N tools not listed" honest: full counts the default-hidden tools, all
// counts none, lean counts them as well as the commodity tools.
func TestHiddenToolCount_CountsWhatTheProfileLeavesOut(t *testing.T) {
	srv := mcp.New(mcp.ServerInfo{Name: "test", Version: "0"})
	for _, name := range append([]string{"read_file", "copy_file", "find_references"}, planHidden...) {
		srv.Register(namedTool(name))
	}
	for profile, want := range map[string]int{"all": 0, "full": 4, "lean": 5} {
		if got := hiddenToolCount(srv, profile); got != want {
			t.Errorf("hiddenToolCount(%q) = %d, want %d", profile, got, want)
		}
	}
}

// TestHiddenTools_AbsentFromListButCallableByName drives the wire: under the
// default profile tools/list omits the four, and a tools/call by name still
// reaches each one.
func TestHiddenTools_AbsentFromListButCallableByName(t *testing.T) {
	s := newProfileSession(t, config.ToolsConfig{}, "claude-code")
	srv := mcp.New(mcp.ServerInfo{Name: "test", Version: "0"})
	srv.Register(namedTool("find_references"))
	for _, name := range planHidden {
		srv.Register(namedTool(name))
	}
	srv.ToolFilter = s.toolVisible

	reqs := make([]string, 0, 1+len(planHidden))
	reqs = append(reqs, `{"jsonrpc":"2.0","id":0,"method":"tools/list","params":{}}`)
	for i, name := range planHidden {
		reqs = append(reqs, `{"jsonrpc":"2.0","id":`+strconv.Itoa(i+1)+`,"method":"tools/call","params":{"name":"`+name+`","arguments":{}}}`)
	}
	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(strings.Join(reqs, "\n")+"\n"), &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	byID := map[float64]map[string]any{}
	dec := json.NewDecoder(&out)
	for dec.More() {
		var m map[string]any
		if err := dec.Decode(&m); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if id, ok := m["id"].(float64); ok {
			byID[id] = m
		}
	}

	listed := map[string]bool{}
	for _, tl := range byID[0]["result"].(map[string]any)["tools"].([]any) {
		listed[tl.(map[string]any)["name"].(string)] = true
	}
	if !listed["find_references"] {
		t.Fatal("tools/list lost find_references; the filter is hiding too much")
	}
	for i, name := range planHidden {
		if listed[name] {
			t.Errorf("tools/list advertises %s", name)
		}
		res, _ := byID[float64(i+1)]["result"].(map[string]any)
		text := ""
		if content, ok := res["content"].([]any); ok && len(content) > 0 {
			text, _ = content[0].(map[string]any)["text"].(string)
		}
		if text != "ran "+name {
			t.Errorf("tools/call %s did not run it: %v", name, byID[float64(i+1)])
		}
	}
}

// namedTool is a stub that reports which tool ran.
type namedTool string

func (n namedTool) Name() string                 { return string(n) }
func (n namedTool) Description() string          { return "stub " + string(n) }
func (n namedTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (n namedTool) Execute(context.Context, json.RawMessage) (string, error) {
	return "ran " + string(n), nil
}

// The visibility rule reads tools.IsDefaultHidden; this keeps the test's own
// list and the production set the same, both ways.
func TestPlanHiddenMatchesDefaultHiddenTools(t *testing.T) {
	if len(tools.DefaultHiddenTools) != len(planHidden) {
		t.Fatalf("DefaultHiddenTools has %d tools, the test lists %d", len(tools.DefaultHiddenTools), len(planHidden))
	}
	for _, name := range planHidden {
		if !tools.IsDefaultHidden(name) {
			t.Errorf("%s is not in DefaultHiddenTools", name)
		}
	}
}

// TestRegisteredToolProfile_ReportsWhatFullLeavesOut goes through the real
// registerAllTools wiring: daemon_info and session_start each get their own
// WithToolProfile accessor, and each must hand over the count
// profileAdvertises leaves out, under full as well as lean, and none under all.
func TestRegisteredToolProfile_ReportsWhatFullLeavesOut(t *testing.T) {
	s, srv := buildTestConnSession(t)
	wsArgs, err := json.Marshal(map[string]string{"workspace": t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	args := map[string]json.RawMessage{"daemon_info": json.RawMessage(`{}`), "session_start": wsArgs}
	cases := []struct{ tool, profile, want, never string }{
		{"daemon_info", "full", "Tool profile: full (reason: explicit-config), 4 tools hidden", ""},
		{"daemon_info", "all", "Tool profile: all (reason: explicit-config)", "tools hidden"},
		{"session_start", "full", "Tool profile: full — 4 rarely used tools not listed", ""},
		{"session_start", "all", "Tool profile: all (reason: explicit-config)", "not listed"},
	}
	for _, tc := range cases {
		tool, ok := srv.Lookup(tc.tool)
		if !ok {
			t.Fatalf("%s is not registered", tc.tool)
		}
		s.mutate(func(v *sessionView) {
			v.tools = config.ToolsConfig{Profile: tc.profile}
			v.clientName = "claude-code"
		})
		out, err := tool.Execute(context.Background(), args[tc.tool])
		if err != nil {
			t.Fatalf("%s under %s: %v", tc.tool, tc.profile, err)
		}
		if !strings.Contains(out, tc.want) {
			t.Errorf("%s under %s does not say %q:\n%s", tc.tool, tc.profile, tc.want, out)
		}
		if tc.never != "" && strings.Contains(out, tc.never) {
			t.Errorf("%s under %s says %q:\n%s", tc.tool, tc.profile, tc.never, out)
		}
	}
}
