package cli

// conn_subsystems.go — per-session topology + quality subsystems, the Java
// post-write notification, and tool-call stats recording.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/plumbkit/plumb/internal/callphase"
	"github.com/plumbkit/plumb/internal/clientcaps"
	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/memory"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/quality"
	"github.com/plumbkit/plumb/internal/quality/golangcilint"
	"github.com/plumbkit/plumb/internal/quality/ruff"
	"github.com/plumbkit/plumb/internal/session"
	"github.com/plumbkit/plumb/internal/stats"
	"github.com/plumbkit/plumb/internal/toolerror"
	"github.com/plumbkit/plumb/internal/topology"
)

// startTopologyIndexer acquires the topology store for the workspace when
// topology is enabled, writing it into the snapshot being built. Call only from
// within a mutate fn (it reads and writes v). No-op if already started.
func (s *connSession) startTopologyIndexer(v *sessionView, workspace string) {
	if v.topologyStore != nil {
		return
	}
	if s.topologyPool == nil {
		return
	}
	cfg := s.topologyConfigFor(workspace)
	if !cfg.Enabled {
		return
	}
	v.topologyStore = s.topologyPool.Acquire(workspace, cfg)
}

// topologyConfigFor returns the merged per-project [topology] config for
// workspace. LoadProject merges the project config
// (<workspace>/.plumb/config.toml) onto the global base, so per-project tuning
// (resync interval, batch, excludes, size caps) and an explicit enable/disable
// both win over the global default. Falls back to the global config when the
// project config cannot be read.
func (s *connSession) topologyConfigFor(workspace string) config.TopologyConfig {
	return projectTopologyConfig(s.store.Current(), workspace)
}

// projectTopologyConfig is topologyConfigFor against a given global base, for the
// daemon's pool, which re-tunes a root whether or not a session is attached to it.
func projectTopologyConfig(base config.Config, workspace string) config.TopologyConfig {
	cfg, err := config.LoadProject(base, workspace)
	if err != nil {
		return base.Topology
	}
	return cfg.Topology
}

// topologyEnabledFor reports whether topology indexing is enabled for workspace,
// honouring a per-project [topology] override (an opt-out wins over a global
// default-on, an opt-in over a global default-off).
func (s *connSession) topologyEnabledFor(workspace string) bool {
	return s.topologyConfigFor(workspace).Enabled
}

// topologyStoreLive returns the session's topology store, or nil when topology
// is disabled or the workspace has not yet attached. It reads the snapshot so it
// reflects a store attached after tool registration: registerAllTools — which
// builds the write-tool deps and the topology accessor — runs before the client
// handshake attaches the workspace.
func (s *connSession) topologyStoreLive() *topology.Store {
	st := s.view().topologyStore
	if st != nil && st.Closed() {
		// The pool drained or re-opened it: re-acquire rather than
		// hand out a closed database.
		s.reconcileTopologyStore(s.workspace())
		st = s.view().topologyStore
	}
	return st
}

// topologyStoreForRoot is the root-keyed topology accessor (Invariant 3, B6). On a
// shared connection each logical agent may be pinned to a root of its own, so the
// connection's store (topologyStoreLive) describes the CONNECTION's root and is
// the wrong answer for an agent pinned elsewhere. This answers for the canonical
// root it is given: the daemon pool's open store for that root, else the
// connection's own store when that is the root it holds, else nil. It never opens
// a store; a root with no open index is reported as having none and the reader
// degrades.
func (s *connSession) topologyStoreForRoot(root string) *topology.Store {
	if root == "" {
		return nil
	}
	if s.topologyPool != nil {
		if st := s.topologyPool.forRoot(root); st != nil {
			return st
		}
	}
	if st := s.view().topologyStore; st != nil && !st.Closed() && paths.Canonical(st.Root()) == root {
		return st
	}
	return nil
}

// reconcileTopologyStore puts the session's topology store back in step with its
// project's settings after a reload. A changed [topology] block re-opens the
// pooled store under the new settings. On a global reload the daemon-level
// subscriber (notified first — see config.Store's registration-order guarantee)
// has already run topoPool.Reconcile, which may have closed or re-opened the
// store for this root, leaving s.topologyStore on a closed handle; and a live
// enable/disable changes whether a store should exist at all. Re-acquiring (or
// clearing) here keeps the session's topology tools on a live store, so the
// change takes effect on the current session, not only the next one. The
// project-config read happens before the mutation lane is entered, so the lane
// re-checks that the session is still on workspace: a re-pin that settled in
// between has opened its own project's index. A project that turned topology off
// has its pooled index closed too, outside the lane (closing waits for the
// indexer): clearing the handle alone would leave it watching and indexing.
func (s *connSession) reconcileTopologyStore(workspace string) {
	if s.topologyPool == nil {
		return
	}
	cfg := s.topologyConfigFor(workspace)
	ran := s.mutateIf(func(v *sessionView) bool { return v.acquiredRoot == workspace }, func(v *sessionView) {
		if !cfg.Enabled {
			v.topologyStore = nil
			return
		}
		v.topologyStore = s.topologyPool.Acquire(workspace, cfg)
	})
	if ran && !cfg.Enabled {
		s.topologyPool.closeRoot(workspace)
	}
}

// memoryIndexLive returns the FTS index for the connection's current workspace,
// or nil when memory indexing is disabled, no workspace is attached, or the
// index cannot be opened. The pool opens the index lazily on first call.
func (s *connSession) memoryIndexLive() *memory.Index {
	if s.memoryPool == nil {
		return nil
	}
	ws := s.view().acquiredRoot
	if ws == "" || !s.memoryConfig().Enabled {
		return nil
	}
	return s.memoryPool.Acquire(ws)
}

// startQualityRunner creates and starts the quality runner when the [quality]
// block is enabled, writing it into the snapshot being built. Call only from
// within a mutate fn (it reads and writes v). No-op if already started.
func (s *connSession) startQualityRunner(v *sessionView, workspace string) {
	if v.qualityRunner != nil {
		return
	}
	q := s.store.Current().Quality
	if !q.Enabled {
		return
	}
	timeout := time.Duration(q.TimeoutMs) * time.Millisecond
	logSkippedAnalysersOnce(q)
	r := quality.NewRunner(quality.RunnerConfig{
		Workspace:          workspace,
		Analysers:          buildAnalysers(q.Analysers, q.Bin),
		Mode:               q.Mode,
		Timeout:            timeout,
		MaxFindingsPerFile: q.MaxFindingsPerFile,
	})
	r.Start()
	v.qualityRunner = r
	s.statsStore.RecordSubsystemUse(stats.SubsystemQuality)
}

// buildAnalysers constructs the Analyser list from the configured names, in
// configured order. An entry with no adapter is skipped here and reported by
// logSkippedAnalysersOnce, so "skipped" is never silent.
//
// This switch is the only place that may import the adapter packages, which is
// why the registry cannot own it. TestBuildAnalysersCoversRegistry pins the two
// together: a registry row marked Implemented with no case here — or a case with
// no row — is a name that resolves in the Settings pane and not in the runner,
// which is precisely the class of bug this whole change exists to remove.
func buildAnalysers(names []string, bin map[string]string) []quality.Analyser {
	out := make([]quality.Analyser, 0, len(names))
	for _, n := range names {
		switch n {
		case "golangci-lint":
			out = append(out, golangcilint.New(bin[n]))
		case "ruff":
			out = append(out, ruff.New(bin[n]))
		}
	}
	return out
}

// skippedAnalysersOnce bounds the skipped-entry report to one line per daemon
// lifetime. startQualityRunner runs on every attach, so an unconditional log
// would repeat the same list for every workspace a session opens — and a warning
// that repeats is a warning that gets filtered out.
var skippedAnalysersOnce sync.Once

// logSkippedAnalysersOnce names every configured analyser plumb will not run,
// and why.
//
// Before this, an unrecognised entry vanished inside buildAnalysers' switch with
// no error, no log and no mark anywhere: a user who configured "ruff", or pasted
// the absolute path of their ruff, got a silently empty feature and nothing to
// diagnose it with. `plumb doctor` reports the same classification for someone
// who thinks to look; this is for someone who does not.
func logSkippedAnalysersOnce(q config.QualityConfig) {
	skippedAnalysersOnce.Do(func() {
		for _, st := range quality.ClassifyEntries(q.Analysers, q.Bin) {
			if st.Status == quality.EntryOK {
				continue
			}
			slog.Info("quality: skipping configured analyser",
				"entry", st.Entry, "reason", st.Reason)
		}
	})
}

// javaPostWriteNotify sends DidOpen + DidClose to jdtls after a write so that
// it publishes fresh diagnostics. No-op for non-Java workspaces.
func (s *connSession) javaPostWriteNotify(ctx context.Context, path string) error {
	lang := s.view().acquiredLanguage
	if lang != "java" {
		return nil
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("java post-write notify: read %s: %w", path, err)
	}
	uri := protocol.FileURI(path)
	if err := s.sessionProxy.DidOpen(ctx, protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:        uri,
			LanguageID: "java",
			Version:    1,
			Text:       string(content),
		},
	}); err != nil {
		return fmt.Errorf("java post-write notify: DidOpen: %w", err)
	}
	return s.sessionProxy.DidClose(ctx, protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri},
	})
}

// baselineBytesFrom extracts the whole-file byte count read_file/read_symbol
// stamp into their plumb-read header (baseline=<bytes>), so the scorer can credit
// the efficiency of a ranged or symbol read. Only the header (first line) carries
// it; returns 0 when absent.
func baselineBytesFrom(output string) int {
	const key = "baseline="
	line := output
	if before, _, ok := strings.Cut(output, "\n"); ok {
		line = before
	}
	_, after, ok := strings.Cut(line, key)
	if !ok {
		return 0
	}
	rest := after
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	n, err := strconv.Atoi(rest[:end])
	if err != nil {
		return 0
	}
	return n
}

// batchSizeFor reports how many items a batching tool processed, read from the
// raw args, so the scorer can credit the per-call overhead avoided. Non-batching
// tools and unparseable args report 1.
func batchSizeFor(tool string, args json.RawMessage) int {
	switch tool {
	case "read_multiple_files":
		var a struct {
			Paths []json.RawMessage `json:"paths"`
		}
		if err := json.Unmarshal(args, &a); err == nil {
			return len(a.Paths)
		}
	case "transaction_apply":
		var a struct {
			Operations []json.RawMessage `json:"operations"`
		}
		if err := json.Unmarshal(args, &a); err == nil {
			return len(a.Operations)
		}
	}
	return 1
}

// withFailure stamps the failure-classification columns onto a stats row from
// the classification the MCP dispatch boundary already derived for this call.
//
// It never classifies anything itself. The point of taking the value rather
// than re-deriving it is that the row and the client's `_meta` envelope come
// from ONE toolerror.Error: a second Classify here would be free to drift from
// the first, and the two would then disagree about the same failure. A nil
// failure — a successful call, or a failure plumb cannot classify — leaves the
// columns blank, which is the same "no structured claim" the client reads from
// the envelope's absence.
func withFailure(c stats.Call, failure *toolerror.Error) stats.Call {
	if failure == nil {
		return c
	}
	c.ErrorKind = failure.Kind
	c.RemediationClass = failure.Remediation.Class
	c.ErrorRetryable = failure.Retryable()
	return c
}

const collaborationStatsOutputOmitted = "[collaboration content omitted from stats]"

// statsToolData strips collaboration bodies before they reach telemetry.
//
// Those bodies already have purpose-built storage in collab: a byte budget, a
// TTL, and expiry-driven pruning. The stats database has none of that — it is
// never pruned — so a second raw copy there would outlive every guarantee the
// first copy was given, and would do so silently. Message CONTENT is the one
// thing telemetry has no use for: raw byte counts stay on the Call, and the
// routing metadata PRESENT IN THE ARGUMENTS (to, paths, waits, and a quoted
// conversation_id) is preserved.
//
// One honest limit on that, because an earlier version of this comment claimed
// more than it delivered: a note that OPENS a thread does not carry a
// conversation_id in its arguments — the id is minted during the call and
// appears only in the reply, which is dropped. So the first message of every
// thread is unattributable to its thread in telemetry, while every reply into
// one is not. Recovering it would mean parsing our own receipt text for an id,
// which is a worse dependency than the gap it closes; if this matters later, the
// fix is a structured channel from the tool to the recorder, not a regex.
//
// leave_note/share_intent/share_findings are stripped on the way IN. The two
// mailbox readers carry no body in their arguments, but their output delivers
// one, so for them only the output is dropped. Everything else is untouched —
// notably git, whose output_text workspace_sessions reads back for commit
// attribution.
func statsToolData(toolName string, args json.RawMessage, output string) (string, string) {
	var sensitiveFields []string
	switch toolName {
	case "leave_note", "share_intent":
		sensitiveFields = []string{"body"}
	case "share_findings":
		sensitiveFields = []string{"summary", "description"}
	case "check_messages", "session_start":
		// No body in the arguments; the delivered body is in the output.
	default:
		return string(args), output
	}

	safeOutput := ""
	if output != "" {
		safeOutput = collaborationStatsOutputOmitted
	}
	// Unparseable args are dropped rather than stored: this runs on the recording
	// path for a tool known to carry a body, and a blob that did not parse is the
	// case where we can least prove what is in it.
	fields := make(map[string]json.RawMessage)
	if err := json.Unmarshal(args, &fields); err != nil {
		return "{}", safeOutput
	}
	for _, field := range sensitiveFields {
		delete(fields, field)
	}
	safeArgs, err := json.Marshal(fields)
	if err != nil {
		return "{}", safeOutput
	}
	return string(safeArgs), safeOutput
}

// onAfterTool records a completed tool call in the stats store and refreshes
// the session's last-seen timestamp so idle detection stays accurate. Savings are
// scored here, at write time: this is the single point where the tool name,
// client identity, raw sizes and body-free collaboration telemetry all co-exist.
// logicalAgent is the id the call carried ("" when it carried none). It is
// recorded only while the connection is SHARED, so the row names the agent
// rather than merely the connection exactly when that distinction
// exists — on a single-agent connection the session name already names the
// writer, and stamping every row with the conversation id would add a column
// of noise that says nothing. A row therefore means what it says forever:
// blank = "one agent held this connection", set = "one of several".
func (s *connSession) onAfterTool(toolName string, args json.RawMessage, output, errMsg string, dur time.Duration, isError bool, failure *toolerror.Error, logicalAgent string, callID string, phases map[string]int64) {
	session.Touch(s.sessionID())
	s.touchAgentRoster(logicalAgent)
	s.touchNamespace()
	v := s.view()
	root := v.acquiredRoot
	sessionName := v.sessName
	clientName := v.clientName
	clientVersion := v.clientVersion
	// On a shared connection the call ran against the CALLER's shard root, which
	// is not the connection's pin once an agent pins elsewhere. Recording the
	// connection's instead filed the row under a project the call never touched
	// — and, worse, left the project it did touch with no record of it, so
	// workspace_sessions' recent_writes (keyed on workspace) could not show a
	// commit the repository-keyed ref guard still attributed by name.
	if w := s.recordedRootFor(logicalAgent); w != "" {
		root = w
	}
	// A path argument is more specific still: it names the project this
	// particular call reached into, whichever workspace the caller sits in. A
	// relative one is anchored at the root just chosen, as the tool anchored it.
	if w := workspaceFromArgs(s.pool, args, root); w != "" {
		root = w
	}
	if root == "" {
		return
	}
	// Score savings under the counterfactual model. Failed calls score 0 even
	// when the tool includes a bounded failure report.
	saved := clientcaps.Score(toolName, clientName, len(output), baselineBytesFrom(output), batchSizeFor(toolName, args), !isError)
	// Scored above from the real output, so redaction costs no savings accuracy.
	inputJSON, outputText := statsToolData(toolName, args, output)
	s.statsStore.Record(root, withFailure(stats.Call{
		Namespace:           v.namespace,
		SessionID:           s.sessionID(),
		SessionName:         sessionName,
		Tool:                toolName,
		CalledAt:            time.Now(),
		DurationMs:          dur.Milliseconds(),
		Phases:              phases,
		InputBytes:          len(args),
		OutputBytes:         len(output),
		Success:             !isError,
		ErrorMsg:            errMsg,
		InputJSON:           inputJSON,
		OutputText:          outputText,
		ClientName:          clientName,
		ClientVersion:       clientVersion,
		TokensSaved:         saved.Total(),
		CapabilityTokens:    saved.Capability,
		EfficiencyTokens:    saved.Efficiency,
		SavingsModelVersion: clientcaps.ModelVersion,
		Purpose:             v.purpose,
		LogicalAgent:        s.attributedAgent(logicalAgent),
		CallID:              callID,
	}, failure))
}

// afterToolFromCtx is the OnAfterTool hook: it lifts the call's logical-agent
// identity off the ctx and records it with the call.
//
// A named method rather than an inline closure so a test can drive the REAL
// function — an inline closure is reachable only through a full registerAllTools
// wiring, which is how the one line that makes per-agent attribution work went
// unpinned while the suite stayed green.
//
// The ctx carries the per-call channel (_meta, or the argument a client runtime
// stamps). session_start's own session_id reaches the shards through a ctx
// derived INSIDE its Execute, which this hook never sees, so a session_start
// row is attributed only when the call itself also carried an identity.
func (s *connSession) afterToolFromCtx(ctx context.Context, toolName string, args json.RawMessage, output, errMsg string, dur time.Duration, isError bool, failure *toolerror.Error) {
	s.declareSessionStartCaller(ctx, toolName, isError)
	s.onAfterTool(toolName, args, output, errMsg, dur, isError, failure, mcp.LogicalAgentFromCtx(ctx), mcp.CallIDFromCtx(ctx),
		callphase.From(ctx).Millis())
}

// attributedAgent is the logical-agent id worth recording for this call: the
// id itself while several agents share the connection, and "" otherwise. The
// shared test is the in-memory identity set, so this costs the per-call
// recording path no I/O — an external-id lookup here would be a session-file
// read on every tool call.
//
// The id is a client-supplied string that reaches a peer-facing feed, so it is
// sanitised and capped before it is stored rather than only before it is
// rendered: a control character would forge a row, and an uncapped id is one
// unbounded write per call.
func (s *connSession) attributedAgent(logicalAgent string) string {
	if logicalAgent == "" || !s.logicalAgents.SharedWith("") {
		return ""
	}
	return stats.SanitiseAgentID(logicalAgent)
}
