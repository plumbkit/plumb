package mcp

import (
	"encoding/json"
	"strings"
	"testing"
)

// editLikeSchema mirrors edit_file: a file_path, an edits[] array of objects, and
// top-level expected_mtime / confirm parameters.
const editLikeSchema = `{
  "type":"object",
  "properties":{
    "file_path":{"type":"string"},
    "edits":{"type":"array","items":{"type":"object",
      "properties":{"old_string":{"type":"string"},"new_string":{"type":"string"}},
      "required":["new_string"],"additionalProperties":false}},
    "expected_mtime":{"type":"string"},
    "confirm":{"type":"boolean"}
  },
  "required":["file_path","edits"],
  "additionalProperties":false
}`

func resolveOK(t *testing.T, schema, args string) (map[string]any, []string) {
	t.Helper()
	sh := mustShape(t, schema)
	out, warnings, err := resolveArgs(sh, json.RawMessage(args), "edit_like")
	if err != nil {
		t.Fatalf("resolveArgs(%s) unexpected error: %v", args, err)
	}
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	return obj, warnings
}

// TestRelocate_WrapTopLevelEdit wraps scattered top-level edit keys into the
// absent edits[] array.
func TestRelocate_WrapTopLevelEdit(t *testing.T) {
	obj, warnings := resolveOK(t, editLikeSchema, `{"file_path":"/x","old_string":"a","new_string":"b"}`)

	edits, ok := obj["edits"].([]any)
	if !ok || len(edits) != 1 {
		t.Fatalf("expected one synthesised edit, got %#v", obj["edits"])
	}
	e := edits[0].(map[string]any)
	if e["old_string"] != "a" || e["new_string"] != "b" {
		t.Errorf("wrapped edit lost fields: %#v", e)
	}
	if _, stillTop := obj["old_string"]; stillTop {
		t.Error("old_string should have moved off the top level")
	}
	if !hasWarning(warnings, "wrapped") {
		t.Errorf("expected a wrap warning, got %v", warnings)
	}
}

// TestRelocate_HoistFromElement lifts a top-level parameter mistakenly placed
// inside an edits[] item back to the top level.
func TestRelocate_HoistFromElement(t *testing.T) {
	obj, warnings := resolveOK(t, editLikeSchema,
		`{"file_path":"/x","edits":[{"new_string":"b","expected_mtime":"2026-01-01T00:00:00Z"}]}`)

	if obj["expected_mtime"] != "2026-01-01T00:00:00Z" {
		t.Errorf("expected_mtime not hoisted to top level: %#v", obj["expected_mtime"])
	}
	e := obj["edits"].([]any)[0].(map[string]any)
	if _, stillNested := e["expected_mtime"]; stillNested {
		t.Error("expected_mtime should have moved out of the edit item")
	}
	if !hasWarning(warnings, "moved") {
		t.Errorf("expected a hoist warning, got %v", warnings)
	}
}

// TestRelocate_UnknownStaysRejected proves relocation moves only DECLARED
// parameters: a key that exists at no level is still rejected, never invented
// into the array or hoisted. (Relocation is exact-name, so it needs no safety
// gate — it can only place a key where the schema already declares it.)
func TestRelocate_UnknownStaysRejected(t *testing.T) {
	sh := mustShape(t, editLikeSchema)
	_, _, err := resolveArgs(sh, json.RawMessage(
		`{"file_path":"/x","edits":[{"new_string":"b","bogus":1}]}`), "edit_like")
	if err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("a key declared at no level must stay rejected, got: %v", err)
	}
}

// TestRelocate_NoWrapWhenArrayPresent: a stray top-level edit key is a genuine
// error when the array is already supplied — no guessing.
func TestRelocate_NoWrapWhenArrayPresent(t *testing.T) {
	sh := mustShape(t, editLikeSchema)
	_, _, err := resolveArgs(sh, json.RawMessage(
		`{"file_path":"/x","edits":[{"new_string":"b"}],"old_string":"stray"}`), "edit_like")
	if err == nil || !strings.Contains(err.Error(), "old_string") {
		t.Fatalf("a stray top-level key with edits present must be rejected, got: %v", err)
	}
}

// TestRelocate_NoArrayNoWrap: a tool without an array-of-objects parameter never
// triggers the wrap; an unknown key is still rejected.
func TestRelocate_NoArrayNoWrap(t *testing.T) {
	sh := mustShape(t, `{"type":"object","properties":{"a":{"type":"string"}},"required":["a"],"additionalProperties":false}`)
	_, _, err := resolveArgs(sh, json.RawMessage(`{"a":"x","b":"y"}`), "no_array")
	if err == nil || !strings.Contains(err.Error(), "unknown parameter \"b\"") {
		t.Fatalf("unknown key should still be rejected without an array to wrap into, got: %v", err)
	}
}

// TestRelocate_PublishedSchemaEnablesWrap locks in the cross-file contract: the
// PUBLISHED schema must drop the edits array from required, or a host rejects a
// to-be-wrapped call (no edits) before the daemon can rebuild it.
func TestRelocate_PublishedSchemaEnablesWrap(t *testing.T) {
	var got struct {
		Required []string `json:"required"`
	}
	if err := json.Unmarshal(publishSchema(json.RawMessage(editLikeSchema)), &got); err != nil {
		t.Fatalf("unmarshal published schema: %v", err)
	}
	for _, r := range got.Required {
		if r == "edits" {
			t.Fatalf("published required still includes the wrappable array %q: %v", "edits", got.Required)
		}
	}
}

// editLikeTolerantSchema is editLikeSchema with additionalProperties:true at both
// levels — a stray key validates as-is there, so relocation must NOT fire.
const editLikeTolerantSchema = `{
  "type":"object",
  "properties":{
    "file_path":{"type":"string"},
    "expected_mtime":{"type":"string"},
    "edits":{"type":"array","items":{"type":"object",
      "properties":{"old_string":{"type":"string"},"new_string":{"type":"string"}},
      "required":["new_string"],"additionalProperties":true}}
  },
  "required":["file_path"],
  "additionalProperties":true
}`

// TestRelocate_NotWhenLevelToleratesExtras locks in the invariant: relocation
// fires only where a stray key would be hard-rejected. Under additionalProperties:
// true the call validates as-is, so neither wrap nor hoist may touch it.
func TestRelocate_NotWhenLevelToleratesExtras(t *testing.T) {
	// Top-level tolerates extras → no wrap.
	obj, _ := resolveOK(t, editLikeTolerantSchema, `{"file_path":"/x","old_string":"a","new_string":"b"}`)
	if _, wrapped := obj["edits"]; wrapped {
		t.Errorf("must not wrap under additionalProperties:true: %#v", obj)
	}
	if obj["old_string"] != "a" {
		t.Errorf("stray key should be left in place, got %#v", obj["old_string"])
	}

	// Element tolerates extras → no hoist (expected_mtime stays nested).
	obj2, _ := resolveOK(t, editLikeTolerantSchema,
		`{"file_path":"/x","edits":[{"new_string":"b","expected_mtime":"T"}]}`)
	if _, hoisted := obj2["expected_mtime"]; hoisted {
		t.Errorf("must not hoist out of an additionalProperties:true element: %#v", obj2)
	}
}

func hasWarning(warnings []string, sub string) bool {
	for _, w := range warnings {
		if strings.Contains(w, sub) {
			return true
		}
	}
	return false
}

// editLikeDirtySchema is editLikeSchema plus the top-level dirty_ok edit_file
// declares: a guard-lifting flag that, unlike expected_mtime, must never travel.
const editLikeDirtySchema = `{
  "type":"object",
  "properties":{
    "file_path":{"type":"string"},
    "edits":{"type":"array","items":{"type":"object",
      "properties":{"old_string":{"type":"string"},"new_string":{"type":"string"}},
      "required":["new_string"],"additionalProperties":false}},
    "dirty_ok":{"type":"boolean"},
    "confirm":{"type":"boolean"},
    "expected_mtime":{"type":"string"}
  },
  "required":["file_path","edits"],
  "additionalProperties":false
}`

// A guard-lifting flag written inside an edits[] item was moved to the top level,
// where it overrode the guard for the whole call: consent granted by the relocation,
// not by the caller. It is refused now, and the refusal says where the flag goes.
func TestRelocate_GuardLiftingFlagIsNeverHoisted(t *testing.T) {
	sh := mustShape(t, editLikeDirtySchema)
	for _, flag := range []string{"dirty_ok", "confirm"} {
		t.Run(flag, func(t *testing.T) {
			_, _, err := resolveArgs(sh, json.RawMessage(
				`{"file_path":"/x","edits":[{"new_string":"b","`+flag+`":true}]}`), "edit_like")
			if err == nil {
				t.Fatalf("%s inside an edits[] item must be refused, not moved up", flag)
			}
			for _, want := range []string{`edits[].` + flag, "top level", "whole call"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal should mention %q, got: %v", want, err)
				}
			}
		})
	}
}

// "Pass it once at the top level" is a promise that the top level takes the flag. A
// tool that declares no such parameter is told it takes none, rather than sent to add
// a flag that would be refused again.
func TestRelocate_GuardLiftingFlagTheToolDoesNotDeclareIsNotAccepted(t *testing.T) {
	sh := mustShape(t, editLikeSchema) // declares confirm at the top level, but no dirty_ok
	_, _, err := resolveArgs(sh, json.RawMessage(
		`{"file_path":"/x","edits":[{"new_string":"b","dirty_ok":true}]}`), "edit_like")
	if err == nil {
		t.Fatal("an undeclared flag inside an edits[] item must be refused")
	}
	for _, want := range []string{`edits[].dirty_ok`, "does not accept", "dirty_ok"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal should say %q, got: %v", want, err)
		}
	}
	for _, banned := range []string{"top level, beside", "pass it once"} {
		if strings.Contains(err.Error(), banned) {
			t.Errorf("the tool has no top-level dirty_ok, yet the refusal sends the caller to it (%q): %v", banned, err)
		}
	}
}

// The flag message is for the guard-lifting flags and no other key: an ordinary
// unknown parameter inside an item is refused as unknown and sent nowhere.
func TestRelocate_FlagMessageIsOnlyForGuardLiftingFlags(t *testing.T) {
	sh := mustShape(t, editLikeDirtySchema)
	_, _, err := resolveArgs(sh, json.RawMessage(`{"file_path":"/x","edits":[{"new_string":"b","bogus":true}]}`), "edit_like")
	if err == nil {
		t.Fatal("an unknown key inside an item must be refused")
	}
	if !strings.Contains(err.Error(), `unknown parameter "edits[].bogus"`) {
		t.Errorf("the refusal should name the key as unknown, got: %v", err)
	}
	for _, banned := range []string{"does not accept", "pass it once"} {
		if strings.Contains(err.Error(), banned) {
			t.Errorf("the guard-lifting flag message must not answer an ordinary key (%q): %v", banned, err)
		}
	}
}

// The flag belongs at the top level of the call whatever the nesting of the array it
// was found in, so the check is the top level's declaration and not the array's own
// enclosing object's: here dirty_ok is declared at the top and not inside opts, and
// the advice is still to put it at the top.
func TestRelocate_GuardLiftingFlagInANestedArrayGoesToTheTopLevel(t *testing.T) {
	const nested = `{
  "type":"object",
  "properties":{
    "dirty_ok":{"type":"boolean"},
    "opts":{"type":"object","properties":{
      "edits":{"type":"array","items":{"type":"object",
        "properties":{"new_string":{"type":"string"}},"additionalProperties":false}}},
      "additionalProperties":false}
  },
  "additionalProperties":false
}`
	sh := mustShape(t, nested)
	_, _, err := resolveArgs(sh, json.RawMessage(`{"opts":{"edits":[{"new_string":"b","dirty_ok":true}]}}`), "nested")
	if err == nil {
		t.Fatal("a flag inside a nested array item must be refused")
	}
	if !strings.Contains(err.Error(), "pass it once at the top level") || strings.Contains(err.Error(), "does not accept") {
		t.Errorf("the top level declares dirty_ok, so the advice is to pass it there: %v", err)
	}
	if strings.Contains(err.Error(), "beside the") {
		t.Errorf("the array is not a top-level parameter, so it cannot be named as the neighbour: %v", err)
	}
}

// The same flag at the top level is untouched, and a different misplaced parameter
// (expected_mtime ADDS a guard) is still hoisted: the exclusion is about guards
// switched off, not about relocation.
func TestRelocate_GuardLiftingExclusionIsNarrow(t *testing.T) {
	obj, _ := resolveOK(t, editLikeDirtySchema, `{"file_path":"/x","edits":[{"new_string":"b"}],"dirty_ok":true}`)
	if obj["dirty_ok"] != true {
		t.Errorf("a top-level dirty_ok must pass through, got %#v", obj["dirty_ok"])
	}
	obj, warnings := resolveOK(t, editLikeDirtySchema,
		`{"file_path":"/x","edits":[{"new_string":"b","expected_mtime":"2026-01-01T00:00:00Z"}]}`)
	if obj["expected_mtime"] == nil || !hasWarning(warnings, "moved") {
		t.Errorf("expected_mtime must still be hoisted, got %#v %v", obj["expected_mtime"], warnings)
	}
}
