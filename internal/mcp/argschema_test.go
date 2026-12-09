package mcp

import (
	"bytes"
	"encoding/json"
	"reflect"
	"sort"
	"testing"
)

// parsedSchema is a minimal view of the bits publishSchema touches.
type parsedSchema struct {
	Type                 string          `json:"type"`
	Properties           json.RawMessage `json:"properties"`
	Required             []string        `json:"required"`
	AdditionalProperties json.RawMessage `json:"additionalProperties"`
	Items                json.RawMessage `json:"items"`
}

func parseSchema(t *testing.T, raw json.RawMessage) parsedSchema {
	t.Helper()
	var p parsedSchema
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("unmarshal published schema: %v\n%s", err, raw)
	}
	return p
}

func TestPublishSchema_DropsAliasTargetFromRequired(t *testing.T) {
	// pattern is an alias target (regex/query -> pattern), path is not required.
	in := json.RawMessage(`{"type":"object","properties":{"pattern":{"type":"string"},"path":{"type":"string"}},"required":["pattern"],"additionalProperties":false}`)
	got := parseSchema(t, publishSchema(in))

	if len(got.Required) != 0 {
		t.Errorf("required = %v, want empty (pattern is an alias target)", got.Required)
	}
	if !bytes.Equal(bytes.TrimSpace(got.AdditionalProperties), []byte("true")) {
		t.Errorf("additionalProperties = %s, want true", got.AdditionalProperties)
	}
}

func TestPublishSchema_KeepsNonAliasRequired(t *testing.T) {
	// session_id is NOT an alias target, name IS — only name should be dropped.
	in := json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"},"session_id":{"type":"string"}},"required":["name","session_id"],"additionalProperties":false}`)
	got := parseSchema(t, publishSchema(in))

	if want := []string{"session_id"}; !reflect.DeepEqual(got.Required, want) {
		t.Errorf("required = %v, want %v", got.Required, want)
	}
}

func TestPublishSchema_RecursesIntoArrayItems(t *testing.T) {
	// operations is an array-OF-OBJECTS, so it is dropped from the published
	// top-level required (the daemon can rebuild it from misplaced top-level keys —
	// the wrap recovery). Its nested required is still relaxed: file_path is an
	// alias target (dropped), while the inner `payload` is an array of SCALARS (no
	// object items), so it is not wrappable and stays required.
	in := json.RawMessage(`{"type":"object","properties":{"operations":{"type":"array","items":{"type":"object","properties":{"file_path":{"type":"string"},"payload":{"type":"array"}},"required":["file_path","payload"],"additionalProperties":false}}},"required":["operations"]}`)
	got := parseSchema(t, publishSchema(in))

	if len(got.Required) != 0 {
		t.Errorf("top required = %v, want empty (operations is an array-of-objects, dropped for the wrap recovery)", got.Required)
	}

	var props map[string]json.RawMessage
	if err := json.Unmarshal(got.Properties, &props); err != nil {
		t.Fatalf("unmarshal properties: %v", err)
	}
	opsItems := parseSchema(t, props["operations"])
	items := parseSchema(t, opsItems.Items)
	if want := []string{"payload"}; !reflect.DeepEqual(items.Required, want) {
		t.Errorf("items required = %v, want %v (file_path is an alias target)", items.Required, want)
	}
	if !bytes.Equal(bytes.TrimSpace(items.AdditionalProperties), []byte("true")) {
		t.Errorf("items additionalProperties = %s, want true", items.AdditionalProperties)
	}
}

func TestPublishSchema_FailOpen(t *testing.T) {
	for _, raw := range []string{
		`{"type":"string"}`,       // not an object schema
		`{"type":"object"}`,       // no required, no additionalProperties:false... still relaxed
		`not json at all`,         // unparseable
		`["array","top","level"]`, // not an object
	} {
		out := publishSchema(json.RawMessage(raw))
		// A schema with nothing to relax (string / unparseable / non-object) must be
		// returned byte-for-byte. {"type":"object"} alone gains additionalProperties:true.
		if raw == `{"type":"object"}` {
			got := parseSchema(t, out)
			if !bytes.Equal(bytes.TrimSpace(got.AdditionalProperties), []byte("true")) {
				t.Errorf("bare object: additionalProperties = %s, want true", got.AdditionalProperties)
			}
			continue
		}
		if !bytes.Equal(out, []byte(raw)) {
			t.Errorf("fail-open: input %q mutated to %q", raw, out)
		}
	}
}

func TestPublishSchema_PreservesPropertyOrder(t *testing.T) {
	// zebra/apple/mango is non-alphabetical; the parameter order the model reads
	// must survive even when a nested property is relaxed.
	in := json.RawMessage(`{"type":"object","properties":{"zebra":{"type":"string"},"apple":{"type":"array","items":{"type":"object","properties":{"file_path":{"type":"string"}},"required":["file_path"]}},"mango":{"type":"string"}},"required":["zebra"]}`)
	got := parseSchema(t, publishSchema(in))

	order, _, err := objectProps(got.Properties)
	if err != nil {
		t.Fatalf("objectProps: %v", err)
	}
	if want := []string{"zebra", "apple", "mango"}; !reflect.DeepEqual(order, want) {
		t.Errorf("property order = %v, want %v", order, want)
	}
}

func TestAliasTargetSet_CoversCanonicals(t *testing.T) {
	targets := aliasTargetSet()
	for _, want := range []string{"pattern", "file_path", "path", "name"} {
		if _, ok := targets[want]; !ok {
			t.Errorf("aliasTargetSet missing %q", want)
		}
	}
}

// TestAliasTargetSet_ExactMembership pins the WHOLE set, because membership has
// a side effect that is easy to add by accident: publishSchema drops every alias
// target from the schema's `required` list, so adding one table row silently
// stops advertising a parameter as required to clients (the daemon still
// enforces it internally — see resolveArgs — but a host that pre-validates loses
// the hint). Adding an alias is fine; doing it knowingly is the point. If this
// fails, update the list and confirm you are happy for the named canonicals to
// be published as optional.
//
// It also enforces, by exact membership, the rule an alias target must satisfy:
// SOME shipped tool has to declare it. `root` did not, and the cost is the whole
// reason this list is exact. list_files folded into find_files, which calls the
// parameter `path`, so nothing declared `root` any more — yet it still trailed
// the path/uri/dir/directory/folder rows as a candidate. eligible() requires the
// canonical to be a real parameter of the called tool, so those five could never
// fire. Dead rows, and not free ones: a tool later declaring `root` as required
// would have been published as optional on the strength of candidates that had
// not resolved since the fold. They are gone; re-adding one turns this red.
//
// `tool` and `note` joined deliberately (tool_name and feedback on
// tool_feedback: 11 and 15 rejected calls in 60 days). `tool` is REQUIRED on
// tool_feedback, so a pre-validating host no longer sees it as required there;
// the daemon still enforces it. `tool` is optional on write_history, `note` on
// tool_feedback.
//
// `root` remains an alias SOURCE ("root": {plain("path")}) — a direct
// find_files({root: …}) is a call agents make, and it must still reach `path`.
// Sources are unconstrained by this list; only targets appear here.
func TestAliasTargetSet_ExactMembership(t *testing.T) {
	want := []string{
		"case_sensitive", "content", "depth", "dry_run", "edits", "end_line",
		"extension", "file_path", "from", "glob", "include_hidden", "kinds",
		"limit", "max_depth", "max_matches", "max_results", "message", "name",
		"new_string", "note", "old_string", "path", "paths", "pattern", "query",
		"recent_limit", "replacement", "repo", "slot", "sort_by",
		"start_line", "subcommand", "symbol_name", "to", "tool", "uri", "uris",
		"use_regex", "workspace",
	}
	got := make([]string, 0, len(aliasTargetSet()))
	for name := range aliasTargetSet() {
		got = append(got, name)
	}
	sort.Strings(got)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("alias target set changed — these canonicals are published as NOT required:\ngot:  %v\nwant: %v", got, want)
	}
}
