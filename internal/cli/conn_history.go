package cli

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/history"
	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/tools"
	"github.com/plumbkit/plumb/internal/tools/txlog"
)

// recordHistory is WriteDeps.HistoryFn: it stamps the connection's identity,
// the call id and the attributed workspace onto c, classifies it inline
// (history.Prepare — sensitive content never enters the queue) and enqueues.
// Workspace attribution reuses onAfterTool's resolution so a call's history
// rows and its stats row are filed under the same project.
func (s *connSession) recordHistory(ctx context.Context, c history.Change) {
	if s == nil || s.historyStore == nil {
		return
	}
	agent := mcp.LogicalAgentFromCtx(ctx)
	v := s.view()
	root := s.historyRootFor(ctx, c.Path)
	hc := s.historyConfigFor(root)
	if !hc.Enabled {
		return
	}
	callID := mcp.CallIDFromCtx(ctx)
	if callID == "" {
		callID = "nocall-" + mcp.NewCallID()
	}
	it := history.Item{
		Change:       c,
		CallID:       callID,
		SessionID:    s.sessionID(),
		SessionName:  v.sessName,
		LogicalAgent: s.attributedAgent(agent),
		ClientName:   v.clientName,
		Workspace:    root,
	}
	s.historyStore.Enqueue(history.Prepare(it, history.Policy{
		SensitiveGlobs:  hc.SensitiveGlobs,
		MaxContentBytes: hc.MaxContentBytes,
		// The same verdict the response gate takes, so the two cannot disagree.
		Sensitive: s.changeSensitive(ctx, c.Path, c.From),
	}))
}

// writersLookback bounds how many recorded writes to one path a stale-read
// attribution reads. A file written more often than this since the caller's
// version is reported as unverifiable rather than guessed at.
const writersLookback = 128

// writersSince is WriteDeps.WritersSinceFn: the recorded writes to path, newest
// first, from the version sinceSHA names to now, read from history.db for a
// stale-read refusal (internal/tools/stale_attrib.go).
//
// It runs only on a refusal path, opens history.db read-only for that one lookup
// and closes it, and never touches the writer: a refusal is rare, so there is no
// handle to keep, and a reader cannot block the daemon's own writes. Every doubt
// is (nil, false), because the classifier turns a false ok into "unknown" and
// never into "outside plumb":
//
//   - the store is not open or history is off for the project the path is in;
//   - a queued write could not be flushed in time, so its row may not have landed;
//   - the caller has no identity to tell its own writes from a peer's;
//   - a row is ambiguous between the caller and its connection (writersFromEntries);
//   - the lookback ran out before the version was reached.
func (s *connSession) writersSince(ctx context.Context, path, sinceSHA string) ([]tools.Writer, bool) {
	if s == nil || s.historyStore == nil {
		return nil, false
	}
	sid, agent := s.sessionID(), s.attributedAgent(mcp.LogicalAgentFromCtx(ctx))
	if sid == "" && agent == "" {
		return nil, false
	}
	root := s.historyRootFor(ctx, path)
	if !s.historyConfigFor(root).Enabled || !s.flushHistory(ctx) {
		return nil, false
	}
	r, err := history.OpenReadOnly()
	if err != nil || r == nil {
		return nil, false
	}
	defer r.Close()
	// All workspaces, not just this one's: the chain belongs to the physical file,
	// and two agents pinned at different roots (a monorepo and a project inside it)
	// file their rows for the same path under different roots. Reading one root's
	// rows would cut the chain at the other's write and call it "outside plumb".
	entries, err := r.List(history.Filter{All: true, File: path, Limit: writersLookback})
	if err != nil {
		return nil, false
	}
	return writersFromEntries(entries, sinceSHA, sid, agent, writersLookback)
}

// historyDiffs is StaleSymbolHooks.Diffs: the recorded diff of each row, read
// for a refusal that writersSince has just flushed the queue for.
func (s *connSession) historyDiffs(_ context.Context, seqs []int64) ([]string, bool) {
	r, err := history.OpenReadOnly()
	if err != nil || r == nil {
		return nil, false
	}
	defer r.Close()
	out := make([]string, len(seqs))
	for i, seq := range seqs {
		if _, out[i], err = r.Get(seq); err != nil {
			return nil, false
		}
	}
	return out, true
}

// historyCoverage is WriteDeps.CoverageFn: how far history.db can vouch for the
// project path lies in. LastDrop is the later of this process's own record of a
// dropped write and the one history.db holds (a drop in an earlier run, or a batch
// the writer lost); Started and PrunedThrough are the project's marks. It reports
// false when the store or the file cannot be read, because a caller that cannot see
// the losses cannot say there were none.
func (s *connSession) historyCoverage(ctx context.Context, path string) (history.Coverage, bool) {
	if s == nil {
		return history.Coverage{}, false
	}
	store := s.historyStore.store() // nil-safe: no store is no answer
	if store == nil {
		return history.Coverage{}, false
	}
	r, err := history.OpenReadOnly()
	if err != nil || r == nil {
		return history.Coverage{}, false
	}
	defer r.Close()
	cov, err := r.CoverageOf(s.historyRootFor(ctx, path))
	if err != nil {
		return history.Coverage{}, false
	}
	if mem := store.LastDrop(); mem.After(cov.LastDrop) {
		cov.LastDrop = mem
	}
	return cov, true
}

// writersFlushBudget bounds the wait for the history writer to commit what is
// queued before a stale-read lookup reads history.db.
const writersFlushBudget = 250 * time.Millisecond

// flushHistory makes every write already enqueued visible to a reader, and
// reports whether it did. The caller holds the refused path's lock and every
// write to it records history before releasing that lock, so once the queue is
// flushed no write to the path can be missing from history.db. With nothing
// queued (the usual case) it costs one atomic read; otherwise one bounded
// Store.Sync, which waits only for this caller and never holds up Enqueue.
func (s *connSession) flushHistory(ctx context.Context) bool {
	store := s.historyStore.store()
	if store == nil {
		return false
	}
	if store.Pending() == 0 {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, writersFlushBudget)
	defer cancel()
	return store.Sync(ctx) == nil
}

// writersFromEntries turns history rows (newest first) into the classifier's
// writers, cutting after the row whose before side is sinceSHA (or after the
// newest row when sinceSHA is ""). limit is the lookback the rows were fetched
// under: a full page that never reached sinceSHA cannot vouch for what lies
// beyond it.
//
// A row is the caller's own when it carries the caller's logical agent id, on any
// connection; an unidentified caller owns the unidentified rows of its own
// connection. An unidentified row on the caller's connection while the caller IS
// identified is ambiguous: it may be the caller's, from before the connection
// became shared, or another agent's. The answer then is unknown, never a guess in
// either direction.
func writersFromEntries(entries []history.Entry, sinceSHA, sessionID, agent string, limit int) ([]tools.Writer, bool) {
	out := make([]tools.Writer, 0, len(entries))
	for _, e := range entries {
		if agent != "" && e.LogicalAgent == "" && e.SessionID == sessionID {
			return nil, false
		}
		w := writerOf(e, sessionID, agent)
		out = append(out, w)
		if sinceSHA == "" || w.BeforeSHA == sinceSHA {
			return out, true
		}
	}
	return out, len(entries) < limit
}

// writerOf is one history row as the caller sees it.
func writerOf(e history.Entry, sessionID, agent string) tools.Writer {
	self := isOwnRow(e, sessionID, agent)
	return tools.Writer{
		Seq:            e.Seq,
		AtUnix:         e.At.UnixMilli(),
		Name:           e.SessionName,
		SessionID:      e.SessionID,
		Tool:           e.Tool,
		BeforeSHA:      hex.EncodeToString(e.BeforeSHA),
		AfterSHA:       hex.EncodeToString(e.AfterSHA),
		Self:           self,
		SameConnection: !self && sessionID != "" && e.SessionID == sessionID,
		GapBefore:      e.GapBefore,
		GapDropped:     e.GapDropped,
		Replaces:       e.From != "",
	}
}

// isOwnRow reports a row written by the caller's own logical agent.
func isOwnRow(e history.Entry, sessionID, agent string) bool {
	if agent != "" {
		return e.LogicalAgent == agent
	}
	return e.LogicalAgent == "" && e.SessionID == sessionID
}

// historyOnFor reports whether recordHistory would record a write to path, so
// a write site outside WriteDeps can skip reading its sides when it would not.
func (s *connSession) historyOnFor(ctx context.Context, path string) bool {
	return s != nil && s.historyStore != nil && s.historyConfigFor(s.historyRootFor(ctx, path)).Enabled
}

// historyRootFor is the project a write to path is attributed to: the calling
// agent's root, then the project the path itself lies in (onAfterTool's
// resolution, so history and stats file a call under the same project), else
// the path's directory.
//
// Inside a context_for_task call the project detection is remembered per
// directory for that call (tools.CallMemo): the pack asks about every file it
// reaches, and detection globs for markers on disk each time. Outside one, as
// for every write, it runs on each ask.
func (s *connSession) historyRootFor(ctx context.Context, path string) string {
	root := s.view().acquiredRoot
	if w := s.recordedRootFor(mcp.LogicalAgentFromCtx(ctx)); w != "" {
		root = w
	}
	// No pool (a session not yet attached to the daemon's, as tests build them)
	// has no project to resolve the path against; the agent's root stands.
	if s.pool != nil {
		if dir := detectStartDir(pathArg(path), root); dir != "" {
			w := tools.CallMemoFrom(ctx).Once(dir, func() string { return detectedRoot(s.pool, dir) })
			if w != "" {
				root = w
			}
		}
	}
	if root == "" {
		root = filepath.Dir(path)
	}
	return root
}

// changeSensitive is the ONE decision about whether a change's content may be
// seen. It is WriteDeps.SensitivePathFn (the tool result, the copy that leaves
// the machine) and recordHistory's Policy.Sensitive (history.db), so the two
// agree by construction.
//
// A change with a source spans two projects when a copy or rename crosses them,
// so it is sensitive when EITHER project's globs say so: the destination
// project's globs about either path (what IsSensitiveChange asks), or the
// source project's globs about the source. Asking each path only of its own
// project, or both only of the destination's, leaks in one direction or the
// other when a glob is declared in only one of them.
func (s *connSession) changeSensitive(ctx context.Context, path, from string) bool {
	root := s.historyRootFor(ctx, path)
	if history.IsSensitiveChange(s.historyConfigFor(root).SensitiveGlobs, root, path, from) {
		return true
	}
	if from == "" {
		return false
	}
	srcRoot := s.historyRootFor(ctx, from)
	return srcRoot != root &&
		history.IsSensitiveChange(s.historyConfigFor(srcRoot).SensitiveGlobs, srcRoot, from, "")
}

// pathArg shapes a path as the tool-argument JSON workspaceFromArgs reads.
func pathArg(p string) json.RawMessage {
	b, _ := json.Marshal(map[string]string{"file_path": p})
	return b
}

// txlogRecoverySink records txlog crash-recovery restores as reverts
// (reason crash_recovery). A manifest from before call_id linking gets a
// synthetic recovery-<ulid> call id; its reverts_seq stays NULL.
func (s *connSession) txlogRecoverySink(_ string) txlog.RestoreSink {
	return func(r txlog.Restored) {
		callID := r.CallID
		if callID == "" {
			callID = "recovery-" + mcp.NewCallID()
		}
		var after history.Side
		if !r.Removed {
			after = history.SideFromBytes(r.After)
		}
		ctx := mcp.WithCallID(context.Background(), callID)
		s.recordHistory(ctx, history.Change{
			At:             time.Now(),
			Op:             history.OpRevert,
			Kind:           history.KindFile,
			Tool:           "txlog_recovery",
			Path:           r.Path,
			Before:         r.Before,
			After:          after,
			RevertsOwnCall: r.CallID != "",
			Reason:         "crash_recovery",
		})
	}
}

// historyConfigFor is the [history] config of the project a write LANDED in, and
// notes whether it is recording in history.db's marks (historyStore.noteRecording):
// every caller has just learnt it, and a project first seen here is marked as
// beginning now, so a read made before it is never taken to be covered.
//
// The connection's view describes only the project it was loaded for, so a write
// into another root — an agent pinned elsewhere on a shared connection, or an
// absolute path into a sibling project — would otherwise be classified by the
// wrong project's sensitive_globs (#522 is the same split for run_task). The
// common case, a write into the loaded project, reads the view untouched; any
// other root is loaded from disk, and an unreadable project config falls back to
// the GLOBAL config, never to the connection's project.
func (s *connSession) historyConfigFor(root string) config.HistoryConfig {
	cfg := s.projectHistoryConfig(root)
	s.historyStore.noteRecording(root, cfg.Enabled)
	return cfg
}

// projectHistoryConfig resolves historyConfigFor's answer.
func (s *connSession) projectHistoryConfig(root string) config.HistoryConfig {
	v := s.view()
	if root == "" || onConfigRoot(&v, root) {
		return v.history
	}
	if s.store == nil {
		return v.history
	}
	cfg, _, err := config.LoadProjectWithPolicy(s.store.Current(), root)
	if err != nil {
		s.log().Warn("daemon: project config invalid for a history write; using global", "workspace", root, "err", err)
		return s.store.Current().History
	}
	return cfg.History
}
