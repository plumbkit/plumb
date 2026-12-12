package mcp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/toolerror"
	"github.com/plumbkit/plumb/internal/tools"
)

// These tests pin the parameter spellings agents kept sending to tool_feedback,
// run_command and edit_file (stats.db, 60 days: tool_feedback `feedback` x15,
// `category` x8, `tool_name` on 11 of those `feedback` calls; run_command
// `command` x15, `command_id` x2, `command_name` x2; edit_file's single-edit
// shorthand {old_string, new_string} x41, which every call failed). Each runs
// through the full tools/call dispatch against the REAL schema.

// schemaEchoTool serves another tool's real schema but returns the arguments it
// received, so a test sees exactly what the tool would decode once the alias
// layer has run.
type schemaEchoTool struct {
	name   string
	schema json.RawMessage
}

func (e schemaEchoTool) Name() string                 { return e.name }
func (e schemaEchoTool) Description() string          { return "echoes its arguments" }
func (e schemaEchoTool) InputSchema() json.RawMessage { return e.schema }
func (e schemaEchoTool) Execute(_ context.Context, args json.RawMessage) (string, error) {
	return string(args), nil
}

// echoedArgs splits a tools/call text into its leading alias notice (empty when
// none) and the decoded arguments the echo tool received.
func echoedArgs(t *testing.T, text string) (notice string, args map[string]any) {
	t.Helper()
	body := text
	if strings.HasPrefix(text, "note: ") {
		i := strings.LastIndex(text, "\n\n")
		if i < 0 {
			t.Fatalf("alias notice without a body: %q", text)
		}
		notice, body = text[:i], text[i+2:]
	}
	if err := json.Unmarshal([]byte(body), &args); err != nil {
		t.Fatalf("the call did not reach the tool (%v); got: %s", err, text)
	}
	return notice, args
}

func feedbackServer() *mcp.Server {
	s := mcp.New(mcp.ServerInfo{Name: "test", Version: "0"})
	s.Register(schemaEchoTool{name: "tool_feedback", schema: tools.NewToolFeedback().InputSchema()})
	return s
}

func TestToolsCall_ToolFeedbackAliases(t *testing.T) {
	for _, tc := range []struct {
		name       string
		args       string
		wantNote   string
		wantTool   string
		wantNotice []string
	}{
		{
			name:       "feedback is the note",
			args:       `{"tool":"git","feedback":"it hung"}`,
			wantNote:   "it hung",
			wantTool:   "git",
			wantNotice: []string{`interpreted "feedback" as "note"`},
		},
		{
			// 11 of the 15 `feedback` calls also named the tool tool_name.
			name:       "tool_name is the tool",
			args:       `{"tool_name":"git","feedback":"it hung"}`,
			wantNote:   "it hung",
			wantTool:   "git",
			wantNotice: []string{`interpreted "tool_name" as "tool"`, `interpreted "feedback" as "note"`},
		},
		{
			name:       "category is folded into the note as a prefix",
			args:       `{"tool":"git","category":"limitation","note":"it hung"}`,
			wantNote:   "[limitation] it hung",
			wantTool:   "git",
			wantNotice: []string{`folded "category" into "note"`},
		},
		{
			name:       "category and feedback together",
			args:       `{"tool_name":"git","category":"bug","feedback":"it hung"}`,
			wantNote:   "[bug] it hung",
			wantTool:   "git",
			wantNotice: []string{`interpreted "feedback" as "note"`, `folded "category" into "note"`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := callTool(t, feedbackServer(), "tool_feedback", tc.args)
			if strings.Contains(text, "unknown parameter") || strings.Contains(text, "missing required parameter") {
				t.Fatalf("the argument guard rejected the call: %s", text)
			}
			notice, args := echoedArgs(t, text)
			for _, want := range tc.wantNotice {
				if !strings.Contains(notice, want) {
					t.Errorf("notice missing %q; got: %q", want, notice)
				}
			}
			if args["note"] != tc.wantNote || args["tool"] != tc.wantTool {
				t.Errorf("tool/note = %v / %v, want %q / %q", args["tool"], args["note"], tc.wantTool, tc.wantNote)
			}
			if _, kept := args["category"]; kept {
				t.Errorf("category must be folded away, not forwarded: %v", args)
			}
		})
	}
}

// TestToolsCall_ToolFeedbackCategoryNeedsSomethingToFold pins the cases where
// folding would invent content, so the rejection stands: a category with no note
// to prefix, a blank or empty note, a blank category, and a category that is not
// text.
func TestToolsCall_ToolFeedbackCategoryNeedsSomethingToFold(t *testing.T) {
	for _, args := range []string{
		`{"tool":"git","category":"bug"}`,
		`{"tool":"git","category":"bug","note":"   "}`,
		`{"tool":"git","category":"bug","note":""}`,
		`{"tool":"git","category":"  ","note":"it hung"}`,
		`{"tool":"git","category":7,"note":"it hung"}`,
	} {
		text := callTool(t, feedbackServer(), "tool_feedback", args)
		if !strings.Contains(text, `unknown parameter "category"`) {
			t.Errorf("%s: want the unknown-parameter rejection, got: %s", args, text)
		}
	}
}

func TestToolsCall_RunCommandNameAliases(t *testing.T) {
	// The real tool, to prove the value reaches the resolver as the command name.
	live := mcp.New(mcp.ServerInfo{Name: "test", Version: "0"})
	live.Register(tools.NewRunCommand(func(_ context.Context, name, _ string) (tools.ResolvedCommand, error) {
		return tools.ResolvedCommand{}, fmt.Errorf("resolver saw name=%s", name)
	}))
	// An echo over run_command's real schema, because a tool ERROR carries no alias
	// notice and the resolver above can only fail.
	echo := mcp.New(mcp.ServerInfo{Name: "test", Version: "0"})
	echo.Register(schemaEchoTool{name: "run_command", schema: tools.NewRunCommand(nil).InputSchema()})
	for _, spelling := range []string{"command", "command_name", "command_id"} {
		t.Run(spelling, func(t *testing.T) {
			args := fmt.Sprintf(`{%q:"web-check"}`, spelling)
			text := callTool(t, echo, "run_command", args)
			if strings.Contains(text, "unknown parameter") || strings.Contains(text, "missing required parameter") {
				t.Fatalf("the argument guard rejected the call: %s", text)
			}
			notice, got := echoedArgs(t, text)
			if !strings.Contains(notice, fmt.Sprintf(`interpreted %q as "name"`, spelling)) {
				t.Errorf("missing alias notice; got: %q", notice)
			}
			if got["name"] != "web-check" {
				t.Errorf("name = %v, want web-check", got["name"])
			}
			if out := callTool(t, live, "run_command", args); !strings.Contains(out, "resolver saw name=web-check") {
				t.Errorf("the value did not reach the resolver as name; got: %s", out)
			}
		})
	}
}

// TestToolsCall_EditFileSingleEditShorthand pins the native-Edit shape: top-level
// old_string/new_string (or a start_line/end_line range with new_string) and no
// edits array. new_string is also declared at the top level, for anchor mode, so
// the wrap into edits[] used to move only the element-only keys and leave
// new_string behind, answering `missing required parameter "edits[].new_string"`
// to a call that supplied it. All 41 such calls in 60 days failed that way.
func TestToolsCall_EditFileSingleEditShorthand(t *testing.T) {
	for _, tc := range []struct {
		name, args, wantBody string
	}{
		{"old_string and new_string", `{"file_path":%q,"old_string":"beta","new_string":"BETA"}`, "alpha\nBETA\ngamma\n"},
		{"line range and new_string", `{"file_path":%q,"start_line":2,"end_line":2,"new_string":"BETA\n"}`, "alpha\nBETA\ngamma\n"},
		{"replace_all rides along", `{"file_path":%q,"old_string":"a","new_string":"X","replace_all":true}`, "XlphX\nbetX\ngXmmX\n"},
		{"empty new_string deletes", `{"file_path":%q,"old_string":"beta\n","new_string":""}`, "alpha\ngamma\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := filepath.Join(t.TempDir(), "a.txt")
			if err := os.WriteFile(f, []byte("alpha\nbeta\ngamma\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			text := callTool(t, realToolServer(), "edit_file", fmt.Sprintf(tc.args, f))
			if strings.Contains(text, "missing required parameter") || strings.Contains(text, "unknown parameter") {
				t.Fatalf("the shorthand was rejected: %s", text)
			}
			if !strings.Contains(text, `into "edits"[]`) || !strings.Contains(text, `"new_string"`) {
				t.Errorf("the wrap notice should name new_string among the keys it moved; got: %s", text)
			}
			if body, err := os.ReadFile(f); err != nil || string(body) != tc.wantBody {
				t.Errorf("body = %q (%v), want %q", body, err, tc.wantBody)
			}
		})
	}
}

// TestToolsCall_EditFileTakeShorthand: a conflict edit sent flat, {file_path,
// take}, is wrapped into edits[] like the text-edit shorthand, and new_string is
// no longer required of an item that resolves a hunk.
func TestToolsCall_EditFileTakeShorthand(t *testing.T) {
	f := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(f, []byte("<<<<<<< HEAD\nours\n=======\ntheirs\n>>>>>>> topic\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	text := callTool(t, realToolServer(), "edit_file", fmt.Sprintf(`{"file_path":%q,"conflict":1,"take":"theirs"}`, f))
	if !strings.Contains(text, `into "edits"[]`) {
		t.Errorf("want the wrap notice; got: %s", text)
	}
	if body, err := os.ReadFile(f); err != nil || string(body) != "theirs\n" {
		t.Errorf("body = %q (%v), want the theirs side: %s", body, err, text)
	}
}

// TestToolsCall_EditFileAnchorModeOmittedNewString pins that anchor mode with
// no new_string is a valid DELETE of the span, not an argument error: the
// shorthand fix must not drag a top-level new_string into edits[] when the call
// is an anchor edit.
func TestToolsCall_EditFileAnchorModeOmittedNewString(t *testing.T) {
	f := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(f, []byte("START middle END\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	text := callTool(t, realToolServer(), "edit_file", fmt.Sprintf(`{"file_path":%q,"start_anchor":"START","end_anchor":"END"}`, f))
	if strings.Contains(text, "missing required parameter") {
		t.Fatalf("an anchor edit without new_string was rejected: %s", text)
	}
	if body, err := os.ReadFile(f); err != nil || string(body) != "STARTEND\n" {
		t.Errorf("body = %q (%v), want the span between the anchors deleted", body, err)
	}
}

// TestToolsCall_EditFileAnchorsWithOldStringNameTheConflict: mixing the two
// shapes is an error, and it must say so rather than blame a missing field.
func TestToolsCall_EditFileAnchorsWithOldStringNameTheConflict(t *testing.T) {
	f := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(f, []byte("START middle END\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	text := callTool(t, realToolServer(), "edit_file",
		fmt.Sprintf(`{"file_path":%q,"start_anchor":"START","end_anchor":"END","old_string":"middle","new_string":"x"}`, f))
	if !strings.Contains(text, "either edits or start_anchor/end_anchor, not both") {
		t.Errorf("want the shape-conflict error; got: %s", text)
	}
}

// TestToolsCall_MissingNestedRequiredNamesTheLevel: a genuinely missing
// edits[].new_string says where it belongs, since it is also a top-level
// parameter (anchor mode) and the bare path read as if the top-level one were
// the problem.
func TestToolsCall_MissingNestedRequiredNamesTheLevel(t *testing.T) {
	f := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(f, []byte("alpha\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	text := callTool(t, realToolServer(), "edit_file", fmt.Sprintf(`{"file_path":%q,"edits":[{"old_string":"alpha"}]}`, f))
	for _, want := range []string{`missing required parameter "edits[].new_string"`, `every edits[] item`, `top level`} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q; got: %s", want, text)
		}
	}
}

// TestToolsCall_EditFileAnchorModeArrivesUnchanged pins the standard anchor
// edit {file_path, start_anchor, end_anchor, new_string}. new_string is a
// top-level parameter of anchor mode AND required by an edits[] item, and the
// shorthand wrap carries a required key along when it wraps something, so the
// guard against wrapping an anchor edit is the early return on "nothing
// element-only to move". If that return slides below the required-key loop,
// new_string alone gets wrapped into a fresh edits[] and EVERY anchor edit
// breaks. Pinned twice: the arguments the tool receives, and the file it edits.
func TestToolsCall_EditFileAnchorModeArrivesUnchanged(t *testing.T) {
	echo := mcp.New(mcp.ServerInfo{Name: "test", Version: "0"})
	echo.Register(schemaEchoTool{name: "edit_file", schema: tools.NewEditFile(tools.WriteDeps{}).InputSchema()})
	text := callTool(t, echo, "edit_file", `{"file_path":"a.txt","start_anchor":"START","end_anchor":"END","new_string":"X"}`)
	notice, got := echoedArgs(t, text)
	if notice != "" {
		t.Errorf("an anchor edit needs no rewrite, but was noted: %q", notice)
	}
	if _, wrapped := got["edits"]; wrapped {
		t.Errorf("an anchor edit must not grow an edits array: %v", got)
	}
	for key, want := range map[string]string{"file_path": "a.txt", "start_anchor": "START", "end_anchor": "END", "new_string": "X"} {
		if got[key] != want {
			t.Errorf("%s = %v, want %q at the top level: %v", key, got[key], want, got)
		}
	}

	f := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(f, []byte("START middle END\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := callTool(t, realToolServer(), "edit_file", fmt.Sprintf(`{"file_path":%q,"start_anchor":"START","end_anchor":"END","new_string":" X "}`, f))
	if strings.Contains(out, `into "edits"[]`) || strings.Contains(out, "either edits or start_anchor/end_anchor") {
		t.Fatalf("the anchor edit was wrapped into edits[]: %s", out)
	}
	if body, err := os.ReadFile(f); err != nil || string(body) != "START X END\n" {
		t.Errorf("body = %q (%v), want the span between the anchors replaced", body, err)
	}
}

// feedbackLimitRE reads the size at which tool_feedback refuses a note, as its
// description publishes it.
var feedbackLimitRE = regexp.MustCompile(`over (\d+) is refused`)

// TestToolsCall_ToolFeedbackCategoryRespectsTheNoteLimit pins that folding a
// category cannot push a note that fits on its own over tool_feedback's limit: a
// note one byte too long for the prefix keeps its exact words, loses the label
// with a notice that says so, and is accepted. The limit is read from the real
// tool, so the fold's own copy of it cannot drift unnoticed.
func TestToolsCall_ToolFeedbackCategoryRespectsTheNoteLimit(t *testing.T) {
	m := feedbackLimitRE.FindStringSubmatch(tools.NewToolFeedback().Description())
	if m == nil {
		t.Fatal("tool_feedback's description no longer states its byte limit")
	}
	limit, err := strconv.Atoi(m[1])
	if err != nil {
		t.Fatal(err)
	}
	const prefix = "[bug] "
	live := mcp.New(mcp.ServerInfo{Name: "test", Version: "0"})
	live.Register(tools.NewToolFeedback())

	for _, tc := range []struct {
		name       string
		noteLen    int
		wantFolded bool
	}{
		{"folded text exactly at the limit", limit - len(prefix), true},
		{"folded text one byte over the limit", limit - len(prefix) + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			note := strings.Repeat("n", tc.noteLen)
			args := fmt.Sprintf(`{"tool":"git","category":"bug","note":%q}`, note)

			notice, got := echoedArgs(t, callTool(t, feedbackServer(), "tool_feedback", args))
			wantNote, wantNotice := note, `dropped "category"`
			if tc.wantFolded {
				wantNote, wantNotice = prefix+note, `folded "category"`
			}
			if got["note"] != wantNote || !strings.Contains(notice, wantNotice) {
				t.Errorf("note (%d bytes) = %d bytes, notice %q; want %d bytes and a %s notice",
					tc.noteLen, len(fmt.Sprint(got["note"])), notice, len(wantNote), wantNotice)
			}
			if _, kept := got["category"]; kept {
				t.Errorf("category must not be forwarded: %v", got)
			}

			if out := callTool(t, live, "tool_feedback", args); !strings.Contains(out, "Noted for git") {
				t.Errorf("the real tool refused the call: %s", out)
			}
		})
	}
}

// TestToolsCall_FoldLeavesLabelsThatAreDeclaredOrHaveNowhereToGo pins the two
// schema guards of the fold, on synthetic schemas because the real tool_feedback
// has neither shape: a tool that declares category itself keeps it as a field,
// and a tool that declares no note has nothing to prefix, so the call goes
// through exactly as sent (additionalProperties is open, so nothing rejects it).
func TestToolsCall_FoldLeavesLabelsThatAreDeclaredOrHaveNowhereToGo(t *testing.T) {
	for _, tc := range []struct {
		name, schema string
	}{
		{"tool declares category", `{"type":"object","properties":{"category":{"type":"string"},"note":{"type":"string"}},"additionalProperties":false}`},
		{"tool declares no note", `{"type":"object","properties":{"summary":{"type":"string"}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := mcp.New(mcp.ServerInfo{Name: "test", Version: "0"})
			s.Register(schemaEchoTool{name: "labelled", schema: json.RawMessage(tc.schema)})
			notice, got := echoedArgs(t, callTool(t, s, "labelled", `{"category":"bug","note":"it hung"}`))
			if notice != "" || got["category"] != "bug" || got["note"] != "it hung" {
				t.Errorf("the arguments must arrive untouched; notice %q, args %v", notice, got)
			}
		})
	}
}

// The hooks after a call see the arguments the tool ran with. stats records an
// aliased tool_feedback for `plumb stats --context` from OnAfterTool's args:
// under the raw spelling its feedbackNote read no tool and no note, and the
// call that was accepted was lost there.
func TestToolsCall_HooksSeeTheResolvedArguments(t *testing.T) {
	s := feedbackServer()
	var after, enrich, meta map[string]any
	s.ToolResultMeta = func(_ context.Context, _ string, args json.RawMessage) map[string]any {
		_ = json.Unmarshal(args, &meta)
		return nil
	}
	s.OnAfterTool = func(_ context.Context, _ string, args json.RawMessage, _, _ string, _ time.Duration, _ bool, _ *toolerror.Error) {
		_ = json.Unmarshal(args, &after)
	}
	s.EnrichToolOutput = func(_ context.Context, _ string, args json.RawMessage, text string) string {
		_ = json.Unmarshal(args, &enrich)
		return text
	}
	callTool(t, s, "tool_feedback", `{"tool_name":"git","category":"bug","feedback":"it hung"}`)
	for hook, got := range map[string]map[string]any{"OnAfterTool": after, "EnrichToolOutput": enrich, "ToolResultMeta": meta} {
		if got["tool"] != "git" || got["note"] != "[bug] it hung" {
			t.Errorf("%s saw %v, want tool git and note \"[bug] it hung\"", hook, got)
		}
	}

	// A call the guard refuses never reached the tool: the hooks see what the
	// client sent.
	after = nil
	callTool(t, s, "tool_feedback", `{"tool":"git","category":"bug"}`)
	if after["category"] != "bug" {
		t.Errorf("a refused call's recorded arguments = %v, want the client's", after)
	}
}
