package tools

// lsp_query.go — one listed tool that reaches the four default-hidden
// navigation tools (PLAN-582).
//
// PLAN-581 left get_definition, explain_symbol, call_hierarchy and
// type_hierarchy out of tools/list under every profile but "all": their four
// schemas cost every session context and were almost never called. A client
// that builds its tool set only from tools/list (Claude Code, Kimi Code) then
// cannot reach them at all — and call_hierarchy is the only cross-file caller
// answer for languages the topology call graph does not resolve. lsp_query puts
// the four behind ONE schema, as JetBrains' router-only tools and Claude Code's
// own LSP tool do: it validates the op and its direction, then hands the
// remaining arguments, unchanged, to the same registered tool a call by name
// would reach. It adds no LSP code of its own, so the two paths cannot answer
// differently.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// LSPQueryTarget is what lsp_query dispatches to: the registered navigation
// tool itself, so a routed call and a call by name run the same code with the
// same per-connection wiring.
type LSPQueryTarget interface {
	Name() string
	Execute(ctx context.Context, raw json.RawMessage) (string, error)
}

// LSPQuery is the lsp_query MCP tool. Concurrency: immutable after
// construction; Execute is safe for concurrent use when its targets are.
type LSPQuery struct {
	definition, hover, calls, types LSPQueryTarget
}

// NewLSPQuery routes definition, hover, calls and types to the given tools —
// get_definition, explain_symbol, call_hierarchy and type_hierarchy.
func NewLSPQuery(definition, hover, calls, types LSPQueryTarget) *LSPQuery {
	return &LSPQuery{definition: definition, hover: hover, calls: calls, types: types}
}

var lspQuerySchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "op": {
      "type": "string",
      "enum": ["definition", "hover", "calls", "types"],
      "description": "definition, hover (docs), calls (callers/callees) or types (super/subtypes)."
    },
    "uri": {
      "type": "string",
      "description": "File: absolute path, file:// URI, or workspace-relative."
    },
    "symbol_name": {
      "type": "string",
      "description": "Preferred over line/character: a plain name or Type.Method."
    },
    "line": {
      "type": "integer",
      "description": "Zero-based; only without symbol_name.",
      "minimum": 0
    },
    "character": {
      "type": "integer",
      "description": "Zero-based; only without symbol_name.",
      "minimum": 0
    },
    "direction": {
      "type": "string",
      "enum": ["incoming", "outgoing", "supertypes", "subtypes", "both"],
      "description": "calls: incoming or outgoing; types: supertypes or subtypes; both by default."
    }
  },
  "required": ["op", "uri"],
  "additionalProperties": false
}`)

func (*LSPQuery) Name() string                 { return "lsp_query" }
func (*LSPQuery) InputSchema() json.RawMessage { return lspQuerySchema }
func (*LSPQuery) Description() string {
	return "Definition, hover docs, callers/callees or super/subtypes of a symbol: get_definition, explain_symbol, call_hierarchy and type_hierarchy behind one schema (each is also callable by name)."
}

// Execute validates op and direction, then forwards every other argument
// unchanged to the tool the op names.
func (t *LSPQuery) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args map[string]json.RawMessage
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", badArgument(fmt.Errorf("lsp_query: invalid arguments: %w", err))
	}
	var op string
	if v, ok := args["op"]; ok {
		if err := json.Unmarshal(v, &op); err != nil {
			return "", badArgument(errors.New("lsp_query: op must be a string"))
		}
	}
	target, directions, known := t.route(op)
	if !known {
		return "", badArgument(fmt.Errorf("lsp_query: op %q is not one of definition, hover, calls, types", op))
	}
	if target == nil {
		return "", fmt.Errorf("lsp_query: op %q has no tool registered on this connection", op)
	}
	if absentLSPQueryDirection(args["direction"]) {
		delete(args, "direction")
	}
	if err := checkLSPQueryDirection(op, args["direction"], directions); err != nil {
		return "", badArgument(err)
	}
	delete(args, "op")
	forwarded, err := json.Marshal(args)
	if err != nil {
		return "", fmt.Errorf("lsp_query: %w", err)
	}
	return target.Execute(ctx, forwarded)
}

// Target returns the tool op dispatches to, or nil for an unknown op or an
// unwired one. It lets the registration test prove a routed call reaches the
// very instance registered under the tool's own name.
func (t *LSPQuery) Target(op string) LSPQueryTarget {
	target, _, _ := t.route(op)
	return target
}

// route names the tool an op dispatches to and the directions that tool
// accepts (nil when it takes none); known is false for an unknown op.
func (t *LSPQuery) route(op string) (target LSPQueryTarget, directions []string, known bool) {
	switch op {
	case "definition":
		return t.definition, nil, true
	case "hover":
		return t.hover, nil, true
	case "calls":
		return t.calls, []string{"incoming", "outgoing", "both"}, true
	case "types":
		return t.types, []string{"supertypes", "subtypes", "both"}, true
	default:
		return nil, nil, false
	}
}

// absentLSPQueryDirection reports a direction the targets treat as not given:
// missing, null or "". Execute drops it, so definition and hover do not refuse
// it and calls and types fall back to both, as they do when called by name.
func absentLSPQueryDirection(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s == "" || s == "null" || s == `""`
}

// checkLSPQueryDirection refuses a direction the op's tool would not accept.
// The schema's enum is the union over all ops, so "supertypes" with op:"calls"
// passes the schema, and the targets do not check it themselves:
// type_hierarchy given "incoming" answers with no sections, which reads as an
// empty result. Refusing here names the valid set instead.
func checkLSPQueryDirection(op string, raw json.RawMessage, valid []string) error {
	if raw == nil {
		return nil
	}
	var dir string
	if err := json.Unmarshal(raw, &dir); err != nil {
		return errors.New("lsp_query: direction must be a string")
	}
	if len(valid) == 0 {
		return fmt.Errorf("lsp_query: op %q takes no direction", op)
	}
	if !slices.Contains(valid, dir) {
		return fmt.Errorf("lsp_query: direction %q does not apply to op %q; use %s", dir, op, strings.Join(valid, ", "))
	}
	return nil
}
