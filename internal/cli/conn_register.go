package cli

// conn_register.go — write-tool deps assembly, MCP tool registration, and the
// MCP lifecycle-hook wiring.

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/plumbkit/plumb/internal/clientcaps"
	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/langsupport"
	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/memory"
	"github.com/plumbkit/plumb/internal/tools"
	"github.com/plumbkit/plumb/internal/xcodebsp"
)

// hasStructuralEngine reports whether path is owned by a language with a
// structural extractor (Go AST or tree-sitter, including Markdown/config), so a
// file_outline call would return a useful map. Wired into read_file to gate its
// large-read nudge. Stateless and connection-independent — a package function,
// not a method.
func hasStructuralEngine(path string) bool {
	l, ok := langsupport.ByPath(path)
	return ok && l.Structural != langsupport.EngineNone
}

// buildWriteDeps assembles the WriteDeps struct used by all write tools.
func (s *connSession) buildWriteDeps() tools.WriteDeps {
	// Resolve the quality runner lazily on each write, for the same reason as
	// topologyNotify below: buildWriteDeps runs during tool registration, before
	// the client handshake attaches the workspace and creates the runner, so an
	// eager capture here is always nil — permanently disabling the post-write
	// quality findings the [quality] feature appends to write responses.
	//
	// Both stay the CONNECTION's (one runner and one index per connection) and so
	// act only on a path inside the connection's root: a write by an agent pinned
	// to another project is not analysed under this project's [quality] config,
	// nor queued into this project's index.
	qualityReport := func(ctx context.Context, path string) string {
		r := s.view().qualityRunner
		if r == nil || !s.inConnectionRoot(path) {
			return ""
		}
		return r.Report(ctx, path)
	}
	// Resolve the topology store lazily on each write: buildWriteDeps runs during
	// tool registration, before the client handshake attaches the workspace, so
	// capturing s.topologyStore eagerly here would always capture nil and silently
	// disable write-triggered re-indexing. Reading it per-write picks up the store
	// once the session attaches.
	topologyNotify := func(path string) {
		if store := s.topologyStoreLive(); store != nil && s.inConnectionRoot(path) {
			store.Enqueue(path)
		}
	}
	// NOTE: the [edits] fsync knob is deliberately NOT installed here. It gates
	// free functions (safeWrite and friends) shared by every session, so it is
	// daemon-global: installing it per connection would make the last connection
	// to attach set the durability contract for every other session on every
	// other workspace. runDaemon installs it once from the global config store.
	//
	// Caller scope: the workspace, boundary, trackers, undo and rate limit below
	// are per caller. The [edits] knobs (strict, block_dirty_writes, the diff
	// relay and the diagnostics windows) and [history] enabled are still the
	// CONNECTION's project's, so an agent pinned elsewhere writes under them.
	// They decide how a write is checked and reported, not which project it
	// reaches; resolving them per caller needs ctx on these accessors, which
	// WriteDeps does not yet pass.
	return tools.WriteDeps{
		Client:                s.sessionProxy,
		Cache:                 s.sessionCache,
		Diag:                  s.sessionInv,
		Limiter:               s.writeLimiter,
		LimiterFor:            s.rateLimiterFor,
		Strict:                s.isStrict,
		Reads:                 s.readTracker,
		ReadsFor:              s.readTrackerFor,
		Writes:                s.writeTracker,
		WritesFor:             s.writeTrackerFor,
		Undo:                  s.undoStore,
		UndoFor:               s.undoStoreFor,
		Owed:                  s.owedDiag,
		OwedFor:               s.owedDiagFor,
		PostWriteDiagWindowFn: func() time.Duration { return postWriteDiagWindow(s.editsConfig()) },
		DiagWait:              tools.NewDiagWaitEstimator(),
		CrossFileDiagFn:       func() bool { return s.editsConfig().PostWriteCrossFile },
		CrossFileSettleFn:     func() time.Duration { return crossFileSettle(s.editsConfig()) },
		ConcurrentWriteSkewFn: func() time.Duration { return concurrentWriteSkew(s.editsConfig()) },
		WorkspaceFn:           s.workspaceFor,
		// The rule a per-call run_task env change must pass, wired here because
		// the taxonomy (a name that steers execution) is config's and
		// internal/tools does not import config. A session that did not wire it
		// refuses the overrides rather than applying them unchecked.
		TaskEnvRefusal:  config.ValidateTaskEnvOverrides,
		Boundary:        s.writeBoundaryGuardFor,
		Contested:       s.pinContested,
		ShowWriteDiffFn: func() bool { return s.editsConfig().ShowWriteDiff },
		RelayDiffFn:     func() bool { return s.editsConfig().RelayWriteDiff },
		// The response diff takes the store's own sensitive-file decision
		// (changeSensitive, which recordHistory also uses), so content withheld
		// from history.db is withheld from the transcript too (which leaves the
		// machine; history.db does not).
		SensitivePathFn:   s.changeSensitive,
		BlockDirtyFn:      func() bool { return s.editsConfig().BlockDirtyWrites },
		PostWriteNotifyFn: s.javaPostWriteNotify,
		QualityReport:     qualityReport,
		TopologyNotify:    topologyNotify,
		HistoryFn:         s.recordHistory,
		HistoryEnabledFn:  func() bool { return s.historyConfig().Enabled },
		WritersSinceFn:    s.writersSince,
		LastDropFn:        s.historyLastDrop,
	}
}

// onPinConflict is session_start's WithPinConflict hook: it fires only from
// tools.SessionStart.repinExplicit's no-repin-callback branch
// (internal/tools/session_start.go:565), which is the fallback used when no
// re-pin callback is wired at all — registerAllTools below always wires one
// (WithRepin(s.repinWorkspace)), so in production this fires only for a
// caller using an older/bare tools.SessionStart wiring. That branch's own
// returned error already names the correct remedy for this specific caller
// ("To switch projects, start a new MCP connection" — there is no force flag
// to retry with here, unlike the sticky-pin guard in conn_repin.go), so the
// HealthMessage recorded for the dashboard (issue #358) repeats it verbatim
// rather than leaving the operator with no next step.
func (s *connSession) onPinConflict(requested string) {
	ws := s.workspace()
	s.markBoundaryViolation(fmt.Sprintf("session_start workspace switch refused: connection is pinned to %s; requested %s. To switch projects, start a new MCP connection.", ws, requested))
}

// registerAllTools registers every MCP tool with srv.
func (s *connSession) registerAllTools(srv *mcp.Server, daemonStartedAt time.Time) {
	lspTimeout := s.store.Current().LSPQuery.Timeout.Duration
	topoFn := s.topologyStoreFor
	// Read tools (reads/searches) admit any allowed root including read-only
	// dependency roots; write/semantic-write tools demand read-write access.
	readBoundaryFor := s.readBoundaryGuardFor
	writeBoundary := s.writeBoundaryGuardFor
	// The LSP routing proxies guard cross-workspace queries, which are reads.
	s.sessionProxy.setBoundaryGuard(readBoundaryFor)
	s.sessionProxy.setWorkspaceFn(s.workspaceFor)
	// The diagnostics inv proxy is guarded per call (see invProxyBoundaryGuard):
	// an attributed pull record is checked against the CALLING agent's policy, so
	// a server-supplied URI under a peer's shard root is refused rather than
	// recorded into that peer's cache, and its ctx-less cached-read surface falls
	// back to the pinned-policy union so a declared agent's own root is not
	// re-refused just because the connection's default pin names another project.
	s.sessionInv.setBoundaryGuard(s.invProxyBoundaryGuard)
	s.sessionInv.setWorkspaceFn(s.workspaceFor)
	// The warm-up probe lets the topology-fallback notes distinguish a server
	// that is still completing its handshake from one that is genuinely absent.
	warmupFn := s.sessionProxy.WarmupStatus
	// The Xcode build-server state is the CONNECTION's project's (its primary
	// language, its build server): a caller pinned elsewhere is neither told
	// about it nor able to mark it proven with its own project's answers.
	xcodeHintFn := func(ctx context.Context, _ string) string {
		if !s.callerOnConnectionRoot(ctx) || s.acquiredLanguageName() != "swift" || s.workspace() == "" {
			return ""
		}
		if s.pool != nil {
			if status := s.pool.xcodeStatus(s.workspace()); status.State != "" {
				return status.Hint()
			}
		}
		return xcodebsp.Inspect(s.workspace()).Hint()
	}
	xcodeProofFn := func(ctx context.Context) {
		if s.callerOnConnectionRoot(ctx) && s.pool != nil && s.acquiredLanguageName() == "swift" && s.workspace() != "" {
			s.pool.markXcodeSemanticProven(s.workspace())
		}
	}
	srv.Register(tools.NewWorkspaceSymbols(s.sessionProxy, s.sessionCache, s.ttl, lspTimeout, s.workspaceFor).WithTopologyFallback(topoFn).WithLSPWarmup(warmupFn).WithXcodeHint(xcodeHintFn).WithXcodeProof(xcodeProofFn).WithContested(s.pinContested))
	srv.Register(tools.NewGetDefinition(s.sessionProxy, s.sessionCache, s.ttl, lspTimeout).WithTopologyFallback(topoFn).WithLSPWarmup(warmupFn).WithWorkspace(s.workspaceFor).WithXcodeHint(xcodeHintFn).WithXcodeProof(xcodeProofFn).WithContested(s.pinContested))
	srv.Register(tools.NewExplainSymbol(s.sessionProxy, s.sessionCache, s.ttl, lspTimeout).WithLSPWarmup(warmupFn).WithWorkspace(s.workspaceFor).WithContested(s.pinContested))
	srv.Register(tools.NewFileOutline(s.sessionProxy, s.sessionCache, s.ttl, lspTimeout).WithTopologyFallback(topoFn).WithBoundary(readBoundaryFor).WithWorkspace(s.workspaceFor).WithContested(s.pinContested))
	srv.Register(tools.NewFindReferences(s.sessionProxy, s.sessionCache, s.ttl, lspTimeout).WithLSPWarmup(warmupFn).WithWorkspace(s.workspaceFor).WithXcodeHint(xcodeHintFn).WithXcodeProof(xcodeProofFn).WithContested(s.pinContested))
	srv.Register(tools.NewCallHierarchy(s.sessionProxy, lspTimeout).WithTopologyFallback(topoFn).WithLSPWarmup(warmupFn).WithCapabilities(s.sessionProxy.CapabilitiesFor).WithWorkspace(s.workspaceFor).WithContested(s.pinContested))
	srv.Register(tools.NewTypeHierarchy(s.sessionProxy, lspTimeout).WithLSPWarmup(warmupFn).WithWorkspace(s.workspaceFor).WithContested(s.pinContested))
	// lsp_query routes to the four instances registered above, looked up rather
	// than rebuilt, so a routed call and a call by name share their wiring.
	srv.Register(tools.NewLSPQuery(lspQueryTarget(srv, "get_definition"), lspQueryTarget(srv, "explain_symbol"), lspQueryTarget(srv, "call_hierarchy"), lspQueryTarget(srv, "type_hierarchy")))
	srv.Register(tools.NewDiagnosticsWithOpener(s.sessionInv, s.sessionProxy).WithBoundary(readBoundaryFor).WithLSPWarmup(warmupFn).WithWorkspace(s.workspaceFor).WithContested(s.pinContested))
	srv.Register(tools.NewReadFile(s.readTracker).WithReadsFor(s.readTrackerFor).WithBoundary(readBoundaryFor).WithClient(s.clientNameStr).WithOutsideLabel(s.outsideWorkspaceLabel).WithWrites(s.writeTracker).WithWritesFor(s.writeTrackerFor).WithOutlineHint(hasStructuralEngine).WithWorkspace(s.workspaceFor).WithContested(s.pinContested))
	srv.Register(tools.NewReadSymbol(s.sessionProxy, s.sessionCache, s.ttl, lspTimeout, s.readTracker).WithReadsFor(s.readTrackerFor).WithTopologyFallback(topoFn).WithLSPWarmup(warmupFn).WithBoundary(readBoundaryFor).WithClient(s.clientNameStr).WithOutsideLabel(s.outsideWorkspaceLabel).WithWorkspace(s.workspaceFor).WithContested(s.pinContested))
	srv.Register(tools.NewReadMultipleFiles(s.readTracker).WithReadsFor(s.readTrackerFor).WithBoundary(readBoundaryFor).WithClient(s.clientNameStr).WithOutsideLabel(s.outsideWorkspaceLabel).WithWrites(s.writeTracker).WithWritesFor(s.writeTrackerFor).WithOutlineHint(hasStructuralEngine).WithWorkspace(s.workspaceFor).WithContested(s.pinContested))
	srv.Register(tools.NewFileStatus(s.writeTracker).WithWritesFor(s.writeTrackerFor).WithBoundary(readBoundaryFor).WithWorkspace(s.workspaceFor).WithContested(s.pinContested))
	wd := s.buildWriteDeps()
	srv.Register(tools.NewWriteFile(wd))
	srv.Register(tools.NewEditFile(wd))
	srv.Register(tools.NewDeleteFile(wd))
	srv.Register(tools.NewRenameFile(wd))
	srv.Register(tools.NewCopyFile(wd))
	srv.Register(tools.NewTransactionApply(wd))
	srv.Register(tools.NewUndoEdit(wd))
	srv.Register(tools.NewSearchInFiles(s.workspaceFor, s.sessionProxy, s.sessionCache, s.ttl).WithBoundary(readBoundaryFor).WithContested(s.pinContested))
	srv.Register(tools.NewFindFiles(s.workspaceFor).WithBoundary(readBoundaryFor).WithContested(s.pinContested))
	// No connection policy: the git policy, the project [git] request a refusal
	// explains, and the peer intents it warns about are the CALLER's project's.
	srv.Register(tools.NewGit(wd, nil).WithSession(s.sessionID, s.sessionName).
		WithSessionNameFor(s.sessionNameFor).
		WithCallerScope(s.gitCallerScope()))
	srv.Register(tools.NewGitInit(wd))
	srv.Register(tools.NewTasks(wd, s.taskResolver))
	srv.Register(tools.NewMutationTest(wd, s.taskResolver).WithSession(s.sessionNameFor, s.sessionIDFor))
	srv.Register(tools.NewRunCommand(s.commandResolver))
	srv.Register(tools.NewAgentConfig(s.agentConfigDeps()))
	srv.Register(tools.NewFileDiff().WithBoundary(readBoundaryFor).WithWorkspace(s.workspaceFor).WithContested(s.pinContested))
	// write_history re-asks changeSensitive at read time (the same decision the
	// write responses and the recorder use), and narrows session:"self" to the
	// caller's agent exactly as the recorder attributed it.
	srv.Register(tools.NewWriteHistory().WithWorkspace(s.workspaceFor).WithBoundary(readBoundaryFor).WithContested(s.pinContested).
		WithSelfSession(s.sessionID).
		WithSelfAgent(func(ctx context.Context) string { return s.attributedAgent(mcp.LogicalAgentFromCtx(ctx)) }).
		WithSensitive(s.changeSensitive))
	srv.Register(tools.NewFindReplace(wd))
	prov := Provenance()
	srv.Register(tools.NewDaemonInfoFunc(s.sessionID, s.sessionName, Version, daemonStartedAt).
		WithSourceRevision(prov.Revision, prov.Dirty, prov.DirtyKnown).
		WithProxyVersion(s.proxyVersion).
		WithConfigStatus(func() tools.ConfigStatus {
			return tools.ConfigStatus{
				Generation:    s.store.Generation(),
				LastReloaded:  s.store.LastReloaded(),
				RestartNeeded: s.store.RestartNeeded(),
			}
		}).
		WithPurpose(s.sessionPurpose).
		WithLSPStatus(func() tools.LSPStatus {
			warming, elapsed := s.lspWarming()
			return tools.LSPStatus{
				Language:        s.acquiredLanguageName(),
				Warming:         warming,
				Elapsed:         elapsed,
				DiagnosticsMode: s.lspDiagMode(),
				Routed:          s.routedLanguageNames(),
			}
		}).
		WithToolProfile(func() (string, int, string) {
			p, reason := s.resolveToolProfile()
			return p, hiddenToolCount(srv, p), reason
		}).
		WithPinProvenanceFor(s.pinProvenanceFor).
		WithDaemonCensus(s.censusRow).
		WithBinaryOnDisk(s.binaryOnDiskRow).
		WithLSPPool(s.lspPoolSummary).
		WithProtocol(s.protocolStatus))
	srv.Register(tools.NewRenameSession(s.renameSession))
	srv.Register(tools.NewToolFeedback())
	// No connection workspace, boundary, store or [collab] snapshot: the listing is
	// of the CALLER's workspace (rosterIdentity, final even when empty), checked
	// against the caller's boundary, under the caller's project's [collab] policy.
	srv.Register(tools.NewWorkspaceSessions(nil, s.sessionID).WithNamespace(s.namespaceID).WithBoundary(readBoundaryFor).
		WithAgentIdentity(s.rosterIdentity).
		WithCollabPolicyFor(s.collabPolicyFor).
		WithAgentName(s.addressableNameFor).
		WithCollabStoreFor(s.collabStoreIfExistsForWorkspace).
		// Every identity the caller's mail may be bound to, the connection's
		// included for an owner listed under a row of its own.
		WithInheritedSessionsFor(s.mailboxIdentitiesFor).
		WithTopology(topoFn).
		// addressableName, NOT sessionName: an unregistered session keeps a display
		// name for the TUI and logs, but that name was drawn with no uniqueness check
		// and may shadow a live peer. Listing its mail would print that peer's sender
		// and body to the shadow. (WithAgentName answers per call; this is its
		// unwired fallback.)
		WithCollab(nil, nil, s.addressableName).
		// The cross-project consent is THIS workspace's, not the sender's, and comes
		// from WithCollabPolicyFor: the project being told another one is talking to
		// it is the one that has to have opted in.
		WithCollabObservability(s.collabGlobalIfExists, nil))
	collabDeps := s.collabDeps()
	srv.Register(tools.NewShareIntent(collabDeps))
	srv.Register(tools.NewLeaveNote(collabDeps))
	srv.Register(tools.NewCheckMessages(collabDeps))
	srv.Register(tools.NewShareFindings(s.shareFindingsDeps()))
	// No connection git policy, project request or [collab] snapshot: those are
	// bound per call to the caller's project (WithCallerScope, below).
	srv.Register(tools.NewSessionStart(s.workspaceFor, s.sessionInv, s.rootFromClient, s.refuseHomeRoots, s.clientNameStr, nil).WithNamespace(s.namespaceID).
		WithTopology(topoFn).
		WithToolProfile(func() (string, int, string) {
			p, reason := s.resolveToolProfile()
			return p, hiddenToolCount(srv, p), reason
		}).
		WithEpisodic(s.latestEpisodic).
		WithUnpinned(s.sessionStartUnpinnedErr).
		WithCallerIdentity(s.sessionNameFor, s.sessionIDFor).
		WithSurcharge(func() (int, int, int) {
			r := clientcaps.ProfileSurcharge(srv.ToolSchemaBytes(), srv.ToolFilter)
			return r.TotalBytes, r.Tokens, r.ToolCount
		}).
		WithMailboxFor(func(ctx context.Context) (bool, tools.Inbox) {
			inbox := s.inboxFor(ctx)
			return inbox.Policy.Mailbox, inbox
		}).
		WithLSPLanguage(s.acquiredLanguageName).
		WithLSPSkipNote(s.lspHomeSkipNote).
		WithPinProvenance(s.pinProvenance).
		WithLSPLanguages(s.acquiredLanguageLabels).
		WithLSPRouted(s.routedLanguageNames).
		WithLSPServer(s.lspServerIn).
		WithLSPWarmup(s.lspWarmingIn).
		WithLSPDiagMode(s.lspDiagModeIn).
		WithLSPGoWorkOff(s.lspGoWorkOffIn).
		WithXcodeHint(xcodeHintFn).
		WithTasks(s.taskState).
		WithRepin(s.repinWorkspace).
		WithDeclaredAgent(s.declaredAgentCtx).
		WithPinConflict(s.onPinConflict).
		WithPurpose(s.setPurpose).
		WithLinkageState(func() tools.LinkageState {
			return tools.LinkageState{ExternalID: s.externalID(), Recovery: string(s.recovery())}
		}).
		WithStampChannel(s.stampChannelState).
		WithLinkage(s.linkExternalID).
		// Git policy, index, [collab] switches and the connection-only LSP and
		// pin facts answer for the CALLER's project (bound per call).
		WithCallerScope(s.sessionStartCallerScope()))
	showDiffFn := func() bool { return s.editsConfig().ShowWriteDiff }
	srv.Register(tools.NewRenameSymbol(s.sessionProxy, lspTimeout).WithLSPWarmup(warmupFn).WithBoundary(writeBoundary).WithWorkspace(s.workspaceFor).WithCache(s.sessionCache).WithStructuralFallback(wd).WithShowWriteDiff(showDiffFn).WithWriteDeps(wd).WithContested(s.pinContested))
	srv.Register(tools.NewInsertBeforeSymbol(s.sessionProxy, lspTimeout).WithTopologyFallback(topoFn).WithLSPWarmup(warmupFn).WithWorkspace(s.workspaceFor).WithCache(s.sessionCache).WithShowWriteDiff(showDiffFn).WithWriteDeps(wd).WithContested(s.pinContested))
	srv.Register(tools.NewInsertAfterSymbol(s.sessionProxy, lspTimeout).WithTopologyFallback(topoFn).WithLSPWarmup(warmupFn).WithWorkspace(s.workspaceFor).WithCache(s.sessionCache).WithShowWriteDiff(showDiffFn).WithWriteDeps(wd).WithContested(s.pinContested))
	srv.Register(tools.NewReplaceSymbolBody(s.sessionProxy, lspTimeout).WithTopologyFallback(topoFn).WithLSPWarmup(warmupFn).WithWorkspace(s.workspaceFor).WithCache(s.sessionCache).WithShowWriteDiff(showDiffFn).WithWriteDeps(wd).WithContested(s.pinContested))
	srv.Register(tools.NewSafeDeleteSymbol(s.sessionProxy, lspTimeout).WithLSPWarmup(warmupFn).WithWorkspace(s.workspaceFor).WithCache(s.sessionCache).WithShowWriteDiff(showDiffFn).WithWriteDeps(wd).WithContested(s.pinContested))
	srv.Register(tools.NewMoveSymbol(s.sessionProxy, lspTimeout).WithTopologyFallback(topoFn).WithLSPWarmup(warmupFn).WithWorkspace(s.workspaceFor).WithCache(s.sessionCache).WithShowWriteDiff(showDiffFn).WithWriteDeps(wd).WithContested(s.pinContested))
	// memoryIndexLive is the connection's index; every reader root-checks it
	// (resolveMemoryIndex) and uses it only when it is the caller's workspace's.
	srv.Register(tools.NewListMemories(s.workspaceFor).WithBoundary(readBoundaryFor))
	srv.Register(tools.NewReadMemory(s.workspaceFor).WithIndex(s.memoryIndexLive).WithBoundary(readBoundaryFor).WithTopology(topoFn))
	srv.Register(tools.NewWriteMemory(s.workspaceFor).WithIndex(s.memoryIndexLive).WithBoundary(readBoundaryFor).WithHistory(s.recordHistory, func() bool { return s.historyConfig().Enabled }).WithWriteDeps(wd))
	srv.Register(tools.NewDeleteMemory(s.workspaceFor).WithIndex(s.memoryIndexLive).WithBoundary(readBoundaryFor).WithHistory(s.recordHistory, func() bool { return s.historyConfig().Enabled }).WithWriteDeps(wd))
	srv.Register(tools.NewSearchMemories(s.workspaceFor).WithIndex(s.memoryIndexLive).WithBoundary(readBoundaryFor))
	srv.Register(tools.NewRelevantMemories(s.workspaceFor).WithBoundary(readBoundaryFor))
	// Resources and prompts arrive with no per-call identity: requestWorkspaceFor
	// answers "" for an unattributed request on a shared connection.
	srv.Resources = memory.NewResourceProvider(s.requestWorkspaceFor)
	srv.RegisterPrompt(mcp.NewOrientPrompt(s.requestWorkspaceFor))
	srv.RegisterPrompt(mcp.NewWhatsBrokenPrompt(s.requestWorkspaceFor))
	srv.RegisterPrompt(mcp.NewRecentChangesPrompt(s.requestWorkspaceFor))
	srv.RegisterPrompt(mcp.NewSelftestPrompt(s.requestWorkspaceFor))
	srv.Register(tools.NewTopologyStatus(topoFn, s.workspaceFor).WithBoundary(readBoundaryFor))
	srv.Register(tools.NewTopologySearch(topoFn).WithSemantics(s.semanticRerank))
	srv.Register(tools.NewTopologyExplore(topoFn).WithMemories(s.workspaceFor))
	srv.Register(tools.NewTopologyImpact(topoFn).WithCrossFileCallers(tools.NewLSPCrossFileCallers(s.sessionProxy, s.sessionCache, s.ttl, lspTimeout, s.workspaceFor)))
	srv.Register(tools.NewTopologyAffected(topoFn).WithMemories(s.workspaceFor).WithTestScope(s.testScope))
	srv.Register(tools.NewTopologyRoutes(topoFn))
	srv.Register(tools.NewStructuralQuery(topoFn, s.workspaceFor))
	srv.Register(tools.NewWorkspaceSearch(s.workspaceFor, topoFn).WithMemoryIndex(s.memoryIndexLive))
	srv.Register(tools.NewMinimalDiffReview(topoFn).WithWorkspace(s.workspaceFor).WithBoundary(readBoundaryFor).WithContested(s.pinContested))
	// context_for_task is pinned and lean (see tools.PinnedTools / tools.LeanTools):
	// it is the one-call start for a task. The collector carries no read tracker,
	// so gathering a pack never records a read; the tool records, per agent, only
	// the bodies it actually delivered. A body it
	// reaches by expansion, rather than being named, is withheld under the same
	// decision write responses and history take (changeSensitive). Its index is
	// keyed by the calling agent's root (topologyStoreForRoot), not by the
	// connection's: a pack for an agent pinned elsewhere never reads this
	// connection's index. The top symbol seeds are also put to the language server
	// (call hierarchy, under its own sub-deadline), through the same routing proxy and
	// warm-up probe call_hierarchy uses; a server that is absent or slow only costs the
	// pack that line of enrichment.
	srv.Register(tools.NewContextForTask(tools.NewContextCollector(s.topologyStoreForRoot).WithWorkspace(s.workspaceFor).WithBoundary(readBoundaryFor).WithContested(s.pinContested).WithSensitive(s.changeSensitive).WithTestScope(s.testScope).WithLSP(s.sessionProxy, warmupFn)).
		WithReads(s.readTracker).WithReadsFor(s.readTrackerFor))
}

// registerHooks wires up the MCP lifecycle callbacks to connSession methods.
func (s *connSession) registerHooks(srv *mcp.Server) {
	srv.OnClientInfo = func(_ context.Context, name, version string) {
		s.onClientInfo(name, version)
	}
	srv.OnProtocolNegotiated = func(_ context.Context, offered, answered string, caps json.RawMessage) {
		s.onProtocolNegotiated(offered, answered, caps)
	}
	srv.OnAllowDirs = func(_ context.Context, dirs []string) {
		s.onAllowDirs(dirs)
	}
	srv.OnNamespace = func(_ context.Context, token, proxySessionID string) error {
		return s.onNamespace(token, proxySessionID)
	}
	srv.OnResumeCredentialConsumer = func(context.Context) {
		s.mutate(func(v *sessionView) { v.credentialConsumer = true })
	}
	srv.OnProxySession = func(_ context.Context, id string) {
		s.onProxySession(id)
		// After identity has settled, so only a proven outcome is issued a credential.
		s.mintResumeCredential()
	}
	srv.OnProxyVersion = func(_ context.Context, version string) {
		s.onProxyVersion(version)
	}
	srv.OnWorkspaceHint = func(_ context.Context, dir string) {
		s.onWorkspaceHint(dir)
	}
	srv.OnMultiplexed = func(_ context.Context, v string) { s.onMultiplexedHint(v) }
	srv.OnPinnedWorkspace = func(_ context.Context, dir string) {
		s.onPinnedWorkspace(dir)
	}
	srv.OnSessionID = func(_ context.Context, id string) {
		s.onSessionID(id)
	}
	srv.InitializeMeta = func(_ context.Context) map[string]any {
		// Runs after the param hooks above, so restoreIdentity has already
		// decided who this connection is — the identity stated here is the
		// settled one, not a guess made before recovery ran.
		s.stampNamespace()
		meta := map[string]any{
			mcp.MetaSessionIdentityKey: s.identityMeta(),
			mcp.MetaDaemonInstanceKey:  daemonInstanceID(s.daemonStartedAt),
		}
		// Disclosed once, here, for a connection that was proven at initialize and
		// whose proxy announced it strips the key (nothing is minted otherwise).
		if secret := s.takePendingCredential(); secret != "" {
			meta[mcp.MetaResumeCredentialKey] = secret
		}
		return meta
	}
	srv.OnAfterTool = s.afterToolFromCtx
	srv.OnInit = func(initCtx context.Context, request mcp.RequestFn, notify mcp.NotifyFn) {
		defer s.markInitSettled()
		// Capture the notifier and seed the last-advertised profile so a later
		// profile-changing reload is detected against the seed (no spurious fire).
		s.mutate(func(v *sessionView) {
			v.notify = notify
			p, _ := s.resolveToolProfile()
			v.lastToolProfile = p
		})
		s.setClientRequest(request)
		s.attachOnInit(initCtx, request)
		s.applyProjectConfig(s.workspace())
		s.startConfigWatcher()
	}
	srv.OnRootsChanged = func(initCtx context.Context, request mcp.RequestFn) {
		s.handleRootsListChanged(initCtx, request)
	}
	srv.DeclareIdentityArg = s.clientStripsUndeclaredArgs
	srv.OnBeforeTool = func(toolCtx context.Context, name string, args json.RawMessage, logicalAgent string) {
		// Before the identity is recorded: a /clear handover is for a conversation's
		// FIRST call on this connection.
		s.handOverOnClear(logicalAgent)
		s.recordLogicalAgentCall(logicalAgent)
		s.onBeforeTool(toolCtx, name, args)
	}
	srv.OnToolRefusal = s.refuseSharedStateChange
	srv.EnrichToolOutput = s.enrichToolOutput
	// Echo the canonical pinned root back on a session_start(workspace=…) result,
	// so the serve proxy commits the resolved spelling as its replay pin.
	srv.ToolResultMeta = s.toolResultMeta
	// Filters tools/list to the resolved profile (lean hides commodity tools;
	// they stay callable by name). Resolved per list call, so it sees the client
	// identity set synchronously during initialize.
	srv.ToolFilter = s.toolVisible
	// Pin tools.PinnedTools into the client's context (Claude Code MCP tool
	// search) so the explicit, curated pin set — including the documented
	// discovery entry point workspace_search — is never deferred behind a
	// ToolSearch round-trip. Deliberately independent of the lean/bootstrap/
	// mailbox sets, which answer a different question (tools/list visibility);
	// see tools.PinnedTools for the set and the rationale.
	srv.AlwaysLoad = tools.IsPinned
}
