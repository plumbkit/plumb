package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/coord"
	"github.com/plumbkit/plumb/internal/textdiff"
	"github.com/plumbkit/plumb/internal/topology"
	goext "github.com/plumbkit/plumb/internal/topology/extractors/golang"
)

const staleSymbolsSrc = `package p

func Allow() int {
	return 1
}

func Reset() int {
	return 2
}
`

var midContent = strings.Replace(staleSymbolsSrc, "return 1", "return 10", 1)

// symbolRig is a Go file the caller read and a peer then changed, with a real
// index of the changed file and the peer's diff in history.
func symbolRig(t *testing.T, peerContent string, self bool) (WriteDeps, string, string) {
	t.Helper()
	ws := t.TempDir()
	path := filepath.Join(ws, "f.go")
	if err := os.WriteFile(path, []byte(staleSymbolsSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	h := &fakeWriterLog{ok: true}
	deps := attribDeps(ws, h.fn)
	mtime, before := readAs(t, deps, path)
	after := writeAsPeer(t, path, peerContent)
	h.rows = []Writer{{Seq: 9, Name: "otter-7", AtUnix: time.Now().UnixMilli(), BeforeSHA: before, AfterSHA: after}}
	if self {
		mid := hashText(midContent)
		h.rows = []Writer{
			{Seq: 10, Self: true, BeforeSHA: mid, AfterSHA: after},
			{Seq: 9, Name: "otter-7", BeforeSHA: before, AfterSHA: mid},
		}
	}

	store, err := topology.Open(ws, config.TopologyConfig{MaxFileSizeBytes: 512 * 1024}, []topology.Extractor{goext.New()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	waitIndexed(t, store, "f.go", peerContent)
	deps.StaleSymbols = StaleSymbolHooks{
		Index: func(context.Context) *topology.Store { return store },
		Diffs: func(_ context.Context, seqs []int64) ([]string, bool) {
			diff := textdiff.Unified(staleSymbolsSrc, peerContent)
			if len(seqs) == 1 {
				return []string{diff}, true
			}
			// The self chain: the peer changed Allow, then the caller Reset.
			return []string{textdiff.Unified(midContent, peerContent), textdiff.Unified(staleSymbolsSrc, midContent)}, true
		},
	}
	return deps, path, mtime
}

func refusedEdit(t *testing.T, deps WriteDeps, path, mtime, old, repl string) string {
	t.Helper()
	_, err := editWithToken(deps, path, old, repl, map[string]any{"expected_mtime": mtime})
	if err == nil {
		t.Fatal("the stale edit must be refused")
	}
	return err.Error()
}

func TestStaleRefusalNamesThePeersFunctions(t *testing.T) {
	changed := strings.Replace(staleSymbolsSrc, "return 1", "return 10", 1)
	cases := []struct {
		name, old string
		want      []string
	}{
		{"disjoint", "return 2", []string{"their change: Allow (line 4 of the current file)", "your edit: Reset — disjoint from their change"}},
		{"same function", "return 10", []string{"your edit: Allow, which their change also touches"}},
		{"file scope", "package p", []string{"your edit: outside any function or type"}},
		{"text the peer replaced", "return 1\n", []string{"your edit: does not apply to the current file"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps, path, mtime := symbolRig(t, changed, false)
			got := refusedEdit(t, deps, path, mtime, tc.old, tc.old+" // mine")
			for _, want := range append(tc.want, "cause: peer — otter-7") {
				if !strings.Contains(got, want) {
					t.Errorf("want %q in:\n%s", want, got)
				}
			}
		})
	}
}

func TestStaleRefusalStaysQuietWhenItCannotProveTheChange(t *testing.T) {
	changed := strings.Replace(staleSymbolsSrc, "return 1", "return 10", 1)
	cases := []struct {
		name string
		self bool
		mod  func(*testing.T, *WriteDeps, string)
	}{
		{"the chain holds the caller's own write", true, nil},
		{"a diff that applies but does not give back the row's version", false, func(_ *testing.T, d *WriteDeps, _ string) {
			d.StaleSymbols.Diffs = func(context.Context, []int64) ([]string, bool) {
				// A redacted REMOVED line: it undoes cleanly onto the current bytes.
				other := strings.Replace(staleSymbolsSrc, "return 1", "return REDACTED", 1)
				return []string{textdiff.Unified(other, changed)}, true
			}
		}},
		{"no hooks", false, func(_ *testing.T, d *WriteDeps, _ string) { d.StaleSymbols = StaleSymbolHooks{} }},
		{"a withheld diff", false, func(_ *testing.T, d *WriteDeps, _ string) {
			d.StaleSymbols.Diffs = func(context.Context, []int64) ([]string, bool) { return []string{""}, true }
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			peer := changed
			if tc.self {
				peer = strings.Replace(midContent, "return 2", "return 20", 1)
			}
			deps, path, mtime := symbolRig(t, peer, tc.self)
			if tc.mod != nil {
				tc.mod(t, &deps, path)
			}
			got := refusedEdit(t, deps, path, mtime, "package p", "package q")
			if !strings.Contains(got, "cause: peer") || strings.Contains(got, "their change") || strings.Contains(got, "your edit:") {
				t.Errorf("want the cause line alone:\n%s", got)
			}
		})
	}
}

// An index that has not caught up with the file gives lines, never a name.
func TestStaleRefusalDegradesToLines(t *testing.T) {
	changed := strings.Replace(staleSymbolsSrc, "return 1", "return 10", 1)
	deps, path, mtime := symbolRig(t, changed, false)
	store := deps.StaleSymbols.Index(context.Background())
	_ = store.Close()
	got := refusedEdit(t, deps, path, mtime, "return 2", "return 3")
	if strings.Contains(got, "Allow") || strings.Contains(got, "Reset") {
		t.Errorf("no index, so no name:\n%s", got)
	}
	for _, want := range []string{"line 4 of the current file (no symbol index", "line 8, which their change does not touch (compared by line only)"} {
		if !strings.Contains(got, want) {
			t.Errorf("want %q in:\n%s", want, got)
		}
	}
}

func TestDescribeCapsAndScrubsNames(t *testing.T) {
	r := coord.Result{Path: "p", Selectors: []string{"p#a\ncause: self", "p#b", "p#c", "p#d", "p#e"}, Ranges: []coord.LineRange{{Start: 3, End: 2}}}
	got := describeTouched(r)
	if strings.Contains(got, "\n") || !strings.Contains(got, "and 2 more") || !strings.Contains(got, "after line 2") {
		t.Errorf("got %q", got)
	}
}

// The preview must agree with the write about which edits apply and what they
// produce.
func TestPreviewEditMatchesTheWrite(t *testing.T) {
	const content = "a\nb\nb\n"
	for name, edit := range map[string]strEdit{
		"str_replace": {OldStr: "a", NewStr: "z"},
		"ambiguous":   {OldStr: "b", NewStr: "z"},
		"replace_all": {OldStr: "b", NewStr: "z", ReplaceAll: true},
		"missing":     {OldStr: "q", NewStr: "z"},
		"empty old":   {NewStr: "z"},
		"range":       {StartLine: 2, EndLine: 2, NewStr: "z\n"},
		"bad range":   {StartLine: 9, EndLine: 9, NewStr: "z\n"},
		"gutter":      {OldStr: "1\ta", NewStr: "z"},
	} {
		t.Run(name, func(t *testing.T) {
			want, _, err := (&EditFile{}).applyEdits(context.Background(), content, []strEdit{edit}, "f", time.Time{})
			got, ok := previewEdit(content, edit)
			if ok != (err == nil) || (ok && got != want) {
				t.Errorf("preview = %q, %v; write = %q, %v", got, ok, want, err)
			}
		})
	}
}
