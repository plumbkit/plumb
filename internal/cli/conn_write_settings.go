package cli

import (
	"context"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/tools"
)

// writeSettingsFor resolves the [edits] and [history] write settings for the
// caller in ctx: strict mode, the dirty guard, the post-write diagnostics
// windows, the response diff and its relay line, and history recording.
//
// They are the CALLER's project's. The connection's view describes only the
// project it was loaded for, so on a shared connection an agent pinned to B and
// writing in B was held to project A's strict and block_dirty_writes: B could
// set strict = true and still have its files edited unread. A caller on the
// connection's own project reads the view untouched, exactly as before; any
// other project is loaded from disk, and an unreadable project config resolves
// to the GLOBAL config, never to the connection's project (as projectViewFor).
//
// A caller holding no workspace on an attached connection (a refused
// declaration) gets the global config too: the connection's project is another
// conversation's, and the global settings are the ones no project chose.
func (s *connSession) writeSettingsFor(ctx context.Context) tools.WriteSettings {
	v := s.view()
	ws := s.workspaceFor(ctx)
	// configRoot, not the connection's workspace: during a re-pin acquiredRoot
	// moves before applyProjectConfig swaps the config in, and for that window a
	// write in the new root would run under the old project's [edits].
	if (ws == "" && v.acquiredRoot == "") || (ws != "" && onConfigRoot(&v, ws)) || s.store == nil {
		return writeSettingsFrom(v.edits, v.history)
	}
	base := s.store.Current()
	if ws == "" {
		return writeSettingsFrom(base.Edits, base.History)
	}
	cfg, _, err := config.LoadProjectWithPolicy(base, ws)
	if err != nil {
		s.log().Warn("daemon: agent project config invalid for a write; using global", "workspace", ws, "err", err)
		return writeSettingsFrom(base.Edits, base.History)
	}
	return writeSettingsFrom(cfg.Edits, cfg.History)
}

// writeSettingsFrom maps a resolved [edits] and [history] onto the settings the
// write tools read, with the same conversions the connection always applied.
func writeSettingsFrom(e config.EditsConfig, h config.HistoryConfig) tools.WriteSettings {
	return tools.WriteSettings{
		Strict:              e.Strict,
		BlockDirty:          e.BlockDirtyWrites,
		PostWriteDiagWindow: postWriteDiagWindow(e),
		CrossFileDiag:       e.PostWriteCrossFile,
		CrossFileSettle:     crossFileSettle(e),
		ConcurrentWriteSkew: concurrentWriteSkew(e),
		ShowWriteDiff:       e.ShowWriteDiff,
		RelayDiff:           e.RelayWriteDiff,
		HistoryEnabled:      h.Enabled,
	}
}

// showWriteDiffFor is the caller's [edits] show_write_diff, for the symbol
// tools that take the toggle on its own.
func (s *connSession) showWriteDiffFor(ctx context.Context) bool {
	return s.writeSettingsFor(ctx).ShowWriteDiff
}

// historyEnabledFor is the caller's [history] enabled, for the memory tools
// that record history on their own.
func (s *connSession) historyEnabledFor(ctx context.Context) bool {
	return s.writeSettingsFor(ctx).HistoryEnabled
}
