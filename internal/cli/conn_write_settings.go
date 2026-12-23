package cli

import (
	"context"
	"path/filepath"
	"sync"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/mcp"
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
	e, h := s.projectWriteConfig(ctx, base, ws)
	return writeSettingsFrom(e, h)
}

// landingGuardsFor is the strict mode and dirty guard of the project a write to
// path lands in: the closest directory at or above it with a .plumb/config.toml
// (config.ProjectOf). The write tools hold a write to the STRICTER of these and
// the caller's own (both keys only tighten), so a nested project, or another
// root, that sets strict = true is strict for every writer. A path in no
// configured project lands under the global settings, which no project can be
// laxer than, so it adds nothing.
func (s *connSession) landingGuardsFor(ctx context.Context, path string) (strict, blockDirty bool) {
	root := config.ProjectOf(filepath.Dir(path))
	if root == "" || s.store == nil {
		return false, false
	}
	if v := s.view(); onConfigRoot(&v, root) {
		return v.edits.Strict, v.edits.BlockDirtyWrites
	}
	e, _ := s.projectWriteConfig(ctx, s.store.Current(), root)
	return e.Strict, e.BlockDirtyWrites
}

// projectWriteConfig is root's [edits] and [history], or the global ones when its
// config is unreadable. It is loaded once per tool call: a write reads its
// settings many times, and each load parses the TOML, reads the trust store
// and, for an invalid config, logs a warning.
func (s *connSession) projectWriteConfig(ctx context.Context, base config.Config, root string) (config.EditsConfig, config.HistoryConfig) {
	key := mcp.CallIDFromCtx(ctx)
	if key != "" {
		key += "\x00" + root
		if c, ok := writeConfigMemo.get(key); ok {
			return c.edits, c.history
		}
	}
	cfg, _, err := loadProjectForWrite(base, root)
	if err != nil {
		s.log().Warn("daemon: agent project config invalid for a write; using global", "workspace", root, "err", err)
		cfg = base
	}
	if key != "" {
		writeConfigMemo.put(key, memoWriteConfig{edits: cfg.Edits, history: cfg.History})
	}
	return cfg.Edits, cfg.History
}

// memoWriteConfig is one project's write configuration, as one call resolved it.
type memoWriteConfig struct {
	edits   config.EditsConfig
	history config.HistoryConfig
}

// writeConfigMemoCap bounds the memo. Keys are a ULID call ID and a root, so an
// entry is never reused across calls; the cap only needs to cover the calls in
// flight at once.
const writeConfigMemoCap = 256

// writeConfigMemo holds the write configurations resolved by recent calls,
// evicting the oldest past writeConfigMemoCap.
var writeConfigMemo = &callMemo{m: map[string]memoWriteConfig{}}

type callMemo struct {
	mu    sync.Mutex
	order []string
	m     map[string]memoWriteConfig
}

func (c *callMemo) get(key string) (memoWriteConfig, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[key]
	return v, ok
}

func (c *callMemo) put(key string, v memoWriteConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.m[key]; ok {
		return
	}
	if len(c.order) >= writeConfigMemoCap {
		delete(c.m, c.order[0])
		c.order = c.order[1:]
	}
	c.order = append(c.order, key)
	c.m[key] = v
}

// loadProjectForWrite loads a project's config for its write settings. A
// variable so a test can count the loads.
var loadProjectForWrite = config.LoadProjectWithPolicy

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
		CompileGate:         e.CompileGate,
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
