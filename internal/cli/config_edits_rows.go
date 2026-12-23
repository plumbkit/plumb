package cli

import (
	"strconv"

	"github.com/plumbkit/plumb/internal/config"
)

// editsConfigRows is the [edits] section of `plumb config show`: one row per key, with
// its effective value and where that came from.
func editsConfigRows(defaultsCfg, globalCfg, projectCfg config.Config) [][]string {
	return [][]string{
		{"strict", strconv.FormatBool(projectCfg.Edits.Strict), sourceFor("strict", defaultsCfg.Edits.Strict, globalCfg.Edits.Strict, projectCfg.Edits.Strict)},
		{"block_dirty_writes", strconv.FormatBool(projectCfg.Edits.BlockDirtyWrites), sourceFor("block_dirty_writes", defaultsCfg.Edits.BlockDirtyWrites, globalCfg.Edits.BlockDirtyWrites, projectCfg.Edits.BlockDirtyWrites)},
		{"rate_limit_per_minute", strconv.Itoa(projectCfg.Edits.RateLimitPerMinute), sourceFor("rate_limit_per_minute", defaultsCfg.Edits.RateLimitPerMinute, globalCfg.Edits.RateLimitPerMinute, projectCfg.Edits.RateLimitPerMinute)},
		{"post_write_diagnostics_ms", strconv.Itoa(projectCfg.Edits.PostWriteDiagnosticsMs), sourceFor("post_write_diagnostics_ms", defaultsCfg.Edits.PostWriteDiagnosticsMs, globalCfg.Edits.PostWriteDiagnosticsMs, projectCfg.Edits.PostWriteDiagnosticsMs)},
		{"post_write_cross_file", strconv.FormatBool(projectCfg.Edits.PostWriteCrossFile), sourceFor("post_write_cross_file", defaultsCfg.Edits.PostWriteCrossFile, globalCfg.Edits.PostWriteCrossFile, projectCfg.Edits.PostWriteCrossFile)},
		{"compile_gate", strconv.FormatBool(projectCfg.Edits.CompileGate), sourceFor("compile_gate", defaultsCfg.Edits.CompileGate, globalCfg.Edits.CompileGate, projectCfg.Edits.CompileGate)},
		{"post_write_cross_file_settle_ms", strconv.Itoa(projectCfg.Edits.PostWriteCrossFileSettleMs), sourceFor("post_write_cross_file_settle_ms", defaultsCfg.Edits.PostWriteCrossFileSettleMs, globalCfg.Edits.PostWriteCrossFileSettleMs, projectCfg.Edits.PostWriteCrossFileSettleMs)},
	}
}
