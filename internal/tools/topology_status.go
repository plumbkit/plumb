package tools

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/plumbkit/plumb/internal/topology"
)

var topologyStatusSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "workspace": {
      "type": "string",
      "description": "Absolute path to the workspace root. Defaults to the session workspace. The report is always of your own session's index, labelled with its real root."
    }
  },
  "additionalProperties": false
}`)

// TopologyStatus reports the health and statistics of the topology index.
//
// Concurrency: Execute is safe for concurrent use.
type TopologyStatus struct {
	storeFn   TopologyFn
	workspace WorkspaceFn
	guard     BoundaryGuard
}

// NewTopologyStatus returns a new TopologyStatus tool.
// storeFn returns the current topology.Store for the session, or nil if disabled.
// workspaceFn returns the caller's workspace, the one its store describes.
func NewTopologyStatus(storeFn TopologyFn, workspaceFn WorkspaceFn) *TopologyStatus {
	return &TopologyStatus{storeFn: storeFn, workspace: workspaceFn}
}

func (t *TopologyStatus) WithBoundary(guard BoundaryGuard) *TopologyStatus {
	t.guard = guard
	return t
}

func (*TopologyStatus) Name() string                 { return "topology_status" }
func (*TopologyStatus) InputSchema() json.RawMessage { return topologyStatusSchema }
func (*TopologyStatus) Description() string {
	return "Report the health and statistics of the topology index for this workspace: " +
		"indexer state, indexed/skipped file counts (with the recorded reason for each " +
		"skipped file, most recent first), total nodes and edges, database size, " +
		"last sync time, indexed languages, and the most recent indexing error if any. " +
		"Returns a clear message when topology indexing is disabled."
}

type topologyStatusArgs struct {
	Workspace string `json:"workspace"`
}

func (t *TopologyStatus) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	a, err := parseTopologyStatusArgs(raw)
	if err != nil {
		return "", err
	}
	ws := a.Workspace
	if ws == "" && t.workspace != nil {
		ws = t.workspace(ctx)
	}
	if err := t.guard.check(ctx, ws); err != nil {
		return "", fmt.Errorf("topology_status: %w", err)
	}
	store := t.storeFn(ctx)
	return formatTopologyStatus(store, ws), nil
}

// requestedElsewhereNote says the figures are not those of the workspace the
// caller named. The index a call reads is the caller's own, whatever workspace
// the argument spells, so the report is labelled with the index's real root and
// this note is the only place the requested name appears.
func requestedElsewhereNote(requested, root string) string {
	if requested == "" || canonicalRoot(requested) == canonicalRoot(root) {
		return ""
	}
	return fmt.Sprintf("note: %s is not the workspace this session indexes; the figures below are for %s.\n", requested, root)
}

func parseTopologyStatusArgs(raw json.RawMessage) (topologyStatusArgs, error) {
	var a topologyStatusArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return a, fmt.Errorf("topology_status: invalid arguments: %w", err)
	}
	return a, nil
}

// formatTopologyStatus renders store's status, labelled with the root the store
// really indexes. requested is the workspace the caller asked about, which is
// not that label when it names another one.
func formatTopologyStatus(store *topology.Store, requested string) string {
	if store == nil {
		return "topology indexing is disabled for this session\n" +
			"Set [topology] enabled = true in .plumb/config.toml or ~/.config/plumb/config.toml to enable."
	}
	s := store.Status()
	out := requestedElsewhereNote(requested, store.Root()) + topology.FormatStatus(s, store.Root())
	out += "\nNote: topology tuning (resync_interval, batch, excludes, max_file_size) is pool-global — " +
		"per-project overrides for these fields are not yet honoured; only enable/disable is per-project."
	return out
}
