package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/toolerror"
)

// recordingTarget stands in for a navigation tool: it records the arguments it
// was handed and answers with its own name.
type recordingTarget struct {
	name string
	got  json.RawMessage
}

func (r *recordingTarget) Name() string { return r.name }
func (r *recordingTarget) Execute(_ context.Context, raw json.RawMessage) (string, error) {
	r.got = raw
	return "answered by " + r.name, nil
}

func newTestLSPQuery() (*LSPQuery, map[string]*recordingTarget) {
	targets := map[string]*recordingTarget{
		"definition": {name: "get_definition"},
		"hover":      {name: "explain_symbol"},
		"calls":      {name: "call_hierarchy"},
		"types":      {name: "type_hierarchy"},
	}
	return NewLSPQuery(targets["definition"], targets["hover"], targets["calls"], targets["types"]), targets
}

// Each op reaches its own tool, with op removed and every other argument
// handed over unchanged — the router must not rename, drop or default anything.
func TestLSPQuery_RoutesEachOpWithArgumentsUnchanged(t *testing.T) {
	cases := []struct {
		op, args string
		want     map[string]any
	}{
		{"definition", `{"op":"definition","uri":"a.go","symbol_name":"Foo"}`, map[string]any{"uri": "a.go", "symbol_name": "Foo"}},
		{"hover", `{"op":"hover","uri":"a.go","line":3,"character":7}`, map[string]any{"uri": "a.go", "line": float64(3), "character": float64(7)}},
		{"calls", `{"op":"calls","uri":"a.go","symbol_name":"Foo","direction":"incoming"}`, map[string]any{"uri": "a.go", "symbol_name": "Foo", "direction": "incoming"}},
		{"types", `{"op":"types","uri":"a.go","symbol_name":"T","direction":"subtypes"}`, map[string]any{"uri": "a.go", "symbol_name": "T", "direction": "subtypes"}},
		// An empty or null direction is what the tools themselves treat as not
		// given: it is dropped, not refused, and not forwarded.
		{"definition", `{"op":"definition","uri":"a.go","symbol_name":"Foo","direction":""}`, map[string]any{"uri": "a.go", "symbol_name": "Foo"}},
		{"calls", `{"op":"calls","uri":"a.go","symbol_name":"Foo","direction":null}`, map[string]any{"uri": "a.go", "symbol_name": "Foo"}},
	}
	for _, tc := range cases {
		t.Run(tc.op, func(t *testing.T) {
			q, targets := newTestLSPQuery()
			out, err := q.Execute(context.Background(), json.RawMessage(tc.args))
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			target := targets[tc.op]
			if out != "answered by "+target.name {
				t.Fatalf("answer = %q, want the %s tool's", out, target.name)
			}
			for op, other := range targets {
				if op != tc.op && other.got != nil {
					t.Errorf("op %q also reached %s", tc.op, other.name)
				}
			}
			var got map[string]any
			if err := json.Unmarshal(target.got, &got); err != nil {
				t.Fatalf("forwarded arguments are not an object: %s", target.got)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("forwarded %v, want %v", got, tc.want)
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Errorf("forwarded %s = %v, want %v", k, got[k], v)
				}
			}
		})
	}
}

// Refusals happen before any tool runs, are classified as argument errors, and
// name what would have been accepted.
func TestLSPQuery_RefusesWhatTheTargetWouldNotAccept(t *testing.T) {
	cases := []struct {
		name, args, want string
	}{
		{"unknown op", `{"op":"references","uri":"a.go"}`, "not one of definition, hover, calls, types"},
		{"missing op", `{"uri":"a.go"}`, `op ""`},
		{"type direction on calls", `{"op":"calls","uri":"a.go","direction":"supertypes"}`, "use incoming, outgoing, both"},
		{"call direction on types", `{"op":"types","uri":"a.go","direction":"incoming"}`, "use supertypes, subtypes, both"},
		{"direction on definition", `{"op":"definition","uri":"a.go","direction":"both"}`, `op "definition" takes no direction`},
		{"non-string op", `{"op":3,"uri":"a.go"}`, "op must be a string"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q, targets := newTestLSPQuery()
			_, err := q.Execute(context.Background(), json.RawMessage(tc.args))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
			var te *toolerror.Error
			if !errors.As(err, &te) || te.Kind != toolerror.KindInvalidArguments {
				t.Errorf("err kind = %v, want invalid_arguments", err)
			}
			for _, target := range targets {
				if target.got != nil {
					t.Errorf("%s ran although the call was refused", target.name)
				}
			}
		})
	}
}

// An op whose tool was not wired fails that call honestly rather than
// panicking on a nil target.
func TestLSPQuery_UnwiredTargetIsAnErrorNotAPanic(t *testing.T) {
	q := NewLSPQuery(nil, nil, nil, nil)
	_, err := q.Execute(context.Background(), json.RawMessage(`{"op":"hover","uri":"a.go"}`))
	if err == nil || !strings.Contains(err.Error(), "no tool registered") {
		t.Fatalf("err = %v, want a no-tool-registered error", err)
	}
}

// The router exists to be cheaper than the four schemas it stands in for; pin
// that so a later description cannot quietly erase the saving.
func TestLSPQuery_SchemaIsSmallerThanTheToolsItRoutesTo(t *testing.T) {
	size := func(tool interface {
		Name() string
		Description() string
		InputSchema() json.RawMessage
	},
	) int {
		var compact bytes.Buffer
		if err := json.Compact(&compact, tool.InputSchema()); err != nil {
			t.Fatalf("%s schema: %v", tool.Name(), err)
		}
		return len(tool.Name()) + len(tool.Description()) + compact.Len()
	}
	routed := size(NewGetDefinition(nil, nil, 0, 0)) + size(NewExplainSymbol(nil, nil, 0, 0)) +
		size(NewCallHierarchy(nil, 0)) + size(NewTypeHierarchy(nil, 0))
	own := size(NewLSPQuery(nil, nil, nil, nil))
	t.Logf("lsp_query: %d bytes; the four it routes to: %d", own, routed)
	if own*2 > routed {
		t.Fatalf("lsp_query costs %d bytes against %d for the four tools it routes to; keep it under half", own, routed)
	}
}
