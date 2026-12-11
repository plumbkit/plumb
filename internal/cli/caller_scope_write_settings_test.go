package cli

// caller_scope_write_settings_test.go — the registration guard for the write
// settings ([edits] strict, block_dirty_writes, the diagnostics windows, the
// diff and its relay, [history] enabled).
//
// Those settings used to reach the write tools as closures over the
// connection's view (func() bool { return s.editsConfig().BlockDirtyWrites }),
// which TestCallerScopedToolWiring cannot see into. So the rule here is positive
// and checked by identity: every WriteDeps a registered tool holds resolves its
// settings through s.writeSettingsFor and nothing else, and the symbol and
// memory tools' own toggles are s.showWriteDiffFor and s.historyEnabledFor. A
// closure, however it is written, is a different func and fails.

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/tools"
)

// ctxlessWriteSettings are the WriteDeps fields that resolve a write setting
// without the caller's ctx. Registration must leave every one unset:
// SettingsFor is the only wiring the daemon uses.
var ctxlessWriteSettings = []string{
	"Strict", "PostWriteDiagWindowFn", "CrossFileDiagFn", "CrossFileSettleFn",
	"ConcurrentWriteSkewFn", "ShowWriteDiffFn", "RelayDiffFn", "BlockDirtyFn", "HistoryEnabledFn",
}

// miswiredWriteSettings lists every "<tool>.<field>" whose write-setting wiring
// is not the caller-scoped resolver.
func miswiredWriteSettings(s *connSession, registered map[string]any) []string {
	want := map[string]uintptr{
		"SettingsFor":      reflect.ValueOf(s.writeSettingsFor).Pointer(),
		"LandingGuardsFor": reflect.ValueOf(s.landingGuardsFor).Pointer(),
		"showDiff":         reflect.ValueOf(s.showWriteDiffFor).Pointer(),
		"histOn":           reflect.ValueOf(s.historyEnabledFor).Pointer(),
	}
	found := map[string]bool{}
	for name, tool := range registered {
		w := fieldWalker{seen: map[uintptr]bool{}, visit: func(owner reflect.Type, f reflect.StructField, v reflect.Value) {
			if v.Kind() != reflect.Func {
				return
			}
			if owner == reflect.TypeOf(tools.WriteDeps{}) {
				for _, bad := range ctxlessWriteSettings {
					if f.Name == bad && !v.IsNil() {
						found[name+"."+f.Name] = true
					}
				}
			}
			if ptr, ok := want[f.Name]; ok && !v.IsNil() && v.Pointer() != ptr {
				found[name+"."+f.Name] = true
			}
		}, zeroDeps: func(v reflect.Value) {
			// A WriteDeps that carries anything at all must carry SettingsFor and
			// LandingGuardsFor.
			for _, f := range []string{"SettingsFor", "LandingGuardsFor"} {
				if !v.IsZero() && v.FieldByName(f).IsNil() {
					found[name+"."+f+"(unset)"] = true
				}
			}
		}}
		w.walk(reflect.ValueOf(tool), 0)
	}
	out := make([]string, 0, len(found))
	for k := range found {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// fieldWalker visits every struct field reachable from a registered tool,
// descending as wiringWalker does (tools, memory and mcp values only).
type fieldWalker struct {
	seen     map[uintptr]bool
	visit    func(owner reflect.Type, f reflect.StructField, v reflect.Value)
	zeroDeps func(v reflect.Value)
}

func (w *fieldWalker) walk(v reflect.Value, depth int) {
	if !v.IsValid() || depth > 8 {
		return
	}
	switch v.Kind() {
	case reflect.Interface:
		if !v.IsNil() {
			w.walk(v.Elem(), depth+1)
		}
	case reflect.Pointer:
		if v.IsNil() || w.seen[v.Pointer()] || !walkable(v.Type().Elem()) {
			return
		}
		w.seen[v.Pointer()] = true
		w.walk(v.Elem(), depth+1)
	case reflect.Struct:
		if !walkable(v.Type()) {
			return
		}
		if v.Type() == reflect.TypeOf(tools.WriteDeps{}) {
			w.zeroDeps(v)
		}
		for i := range v.NumField() {
			w.visit(v.Type(), v.Type().Field(i), v.Field(i))
			w.walk(v.Field(i), depth+1)
		}
	case reflect.Slice, reflect.Array:
		for i := range min(v.Len(), 64) {
			w.walk(v.Index(i), depth+1)
		}
	case reflect.Map:
		n := 0
		for it := v.MapRange(); it.Next() && n < 64; n++ {
			w.walk(it.Key(), depth+1)
			w.walk(it.Value(), depth+1)
		}
	}
}

func registeredToolValues(t *testing.T, names []string, lookup func(string) (any, bool)) map[string]any {
	t.Helper()
	out := map[string]any{}
	for _, n := range names {
		v, _ := lookup(n)
		out[n] = v
	}
	return out
}

// TestWriteSettingsAreCallerScoped fails when a registered write tool resolves
// strict, the dirty guard, the diagnostics windows, the diff, its relay or
// history from anything but the caller-scoped resolvers.
func TestWriteSettingsAreCallerScoped(t *testing.T) {
	s, srv := buildTestConnSession(t)
	all := registeredToolValues(t, srv.ToolNames(), func(n string) (any, bool) { return srv.Lookup(n) })
	if bad := miswiredWriteSettings(s, all); len(bad) > 0 {
		t.Errorf("write settings resolved from the connection's project, not the caller's: %v. Wire "+
			"WriteDeps.SettingsFor = s.writeSettingsFor (and s.showWriteDiffFor / s.historyEnabledFor), never a "+
			"ctx-less Fn or a closure over the connection's view", bad)
	}
	// The walk must actually reach the wiring it judges.
	var reached int
	for _, name := range []string{"edit_file", "write_file", "replace_symbol_body", "write_memory"} {
		if _, ok := all[name]; ok {
			reached++
		}
	}
	if reached < 4 {
		t.Fatalf("registerAllTools did not register the write tools this guard inspects (%d of 4)", reached)
	}
}

// TestWriteSettingsAreCallerScoped_DetectsConnectionSettings is the guard's
// control: write tools wired the way they were before — the dirty guard and the
// diff toggle as closures over the connection's view, strict as the
// connection's accessor — and a SettingsFor that is a closure, must all fail.
func TestWriteSettingsAreCallerScoped_DetectsConnectionSettings(t *testing.T) {
	s, srv := buildTestConnSession(t)
	old := s.buildWriteDeps()
	old.SettingsFor = nil
	old.LandingGuardsFor = nil
	old.Strict = s.isStrict
	old.BlockDirtyFn = func() bool { return s.view().edits.BlockDirtyWrites }
	srv.Register(tools.NewWriteFile(old))

	closure := s.buildWriteDeps()
	closure.SettingsFor = func(context.Context) tools.WriteSettings {
		v := s.view()
		return writeSettingsFrom(v.edits, v.history)
	}
	closure.LandingGuardsFor = func(context.Context, string) (bool, bool) { return s.view().edits.Strict, false }
	srv.Register(tools.NewEditFile(closure))
	srv.Register(tools.NewReplaceSymbolBody(s.sessionProxy, 0).
		WithShowWriteDiff(func(context.Context) bool { return s.view().edits.ShowWriteDiff }).WithWriteDeps(s.buildWriteDeps()))

	all := registeredToolValues(t, srv.ToolNames(), func(n string) (any, bool) { return srv.Lookup(n) })
	got := fmt.Sprint(miswiredWriteSettings(s, all))
	for _, want := range []string{
		"write_file.Strict", "write_file.BlockDirtyFn", "write_file.SettingsFor(unset)", "write_file.LandingGuardsFor(unset)",
		"edit_file.SettingsFor", "edit_file.LandingGuardsFor", "replace_symbol_body.showDiff",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the guard did not report %s for a deliberately connection-wired write tool; it reported %s", want, got)
		}
	}
}
