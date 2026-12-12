package tools

// topology_status_label_test.go — the workspace a topology_status report is
// labelled with is the one its figures describe.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/topology"
)

// The index a call reads is the caller's own, so naming another workspace must
// not relabel that index as the other's: its figures would then read as a
// workspace this session never indexed.
func TestTopologyStatus_LabelsTheIndexWithItsOwnRoot(t *testing.T) {
	ws := canonicalRoot(t.TempDir())
	writeWS(t, ws, "go.mod", "module example.com/mine\n\ngo 1.22\n")
	writeWS(t, ws, "mine.go", "package mine\n\nfunc Mine() {}\n")
	store := openGoTopology(t, ws)
	other := canonicalRoot(t.TempDir())
	link := filepath.Join(canonicalRoot(t.TempDir()), "alias")
	if err := os.Symlink(ws, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	tool := NewTopologyStatus(func(context.Context) *topology.Store { return store }, func(context.Context) string { return ws })
	label := func(root string) string { return "  workspace:     " + root + "\n" }

	for _, tc := range []struct {
		name      string
		args      string
		wantNote  bool
		wantInOut string // the requested workspace, expected only in the note
	}{
		{"default", `{}`, false, ""},
		{"the session's own workspace", `{"workspace":"` + ws + `"}`, false, ""},
		{"the session's own workspace through a symlink", `{"workspace":"` + link + `"}`, false, ""},
		{"another workspace", `{"workspace":"` + other + `"}`, true, other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := tool.Execute(context.Background(), json.RawMessage(tc.args))
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			// Positive control: the report names the real root in every case, so
			// the absences below are not an unlabelled report.
			if !strings.Contains(out, label(store.Root())) {
				t.Errorf("report is not labelled with the index's own root %q:\n%s", store.Root(), out)
			}
			if got := strings.Contains(out, "note: "); got != tc.wantNote {
				t.Errorf("note present = %v, want %v:\n%s", got, tc.wantNote, out)
			}
			if tc.wantNote {
				if strings.Contains(out, label(tc.wantInOut)) {
					t.Errorf("the index was labelled with the requested workspace %q:\n%s", tc.wantInOut, out)
				}
				if !strings.Contains(out, tc.wantInOut) || !strings.Contains(out, "figures below are for "+store.Root()) {
					t.Errorf("the note does not name both workspaces:\n%s", out)
				}
			}
		})
	}
}
