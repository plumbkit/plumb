# Isolation model

This page states, in one place, what plumb keeps apart and what it does not. It
is written for someone deciding whether plumb can be used on business code,
where an agent working in one project must not read, write or redirect another.

It complements [`threat-model.md`](threat-model.md), which covers attackers and
abuse cases, and [`architecture.md`](architecture.md), which covers how the
pieces are built. The threat model's first known gap (logical-agent isolation)
was written before 0.40.0; where it and this page differ, this page is newer.
Where this page and the code disagree, the code is right and this page has a
bug.

Every guarantee below names the test that enforces it. Where no test exists, the
line says so. The page describes **0.41**. The guarantees on a shared
`plumb serve` (G7 to G15, and the caller-scoped tools, writes and restarts after
them) were added or completed in 0.40.0, so an earlier release does not
meet them, and an upgrade takes effect only after every client and `plumb serve`
has been restarted (see [Upgrading](#upgrading-to-0400)).

A note on the tests. "Test" names a Go test in this repository; those marked
*(integration)* need `-tags=integration`, which CI runs. Tests named
`TestIsolationAudit_…` are regression tests written from an adversarial audit of
this surface: each failed on the earlier release and passes now. Their names
describe the attack, not the result; each asserts the fixed behaviour.

## The short version

- **One `plumb serve` per conversation** (the Claude Code CLI): plumb's
  isolation between projects is enforced and tested. This is the configuration
  to use for business work, because the connection is the trust boundary and a
  connection with one conversation has one project.
- **One `plumb serve` shared by many conversations** (Claude desktop's
  connector): from 0.40.0 each *identified* conversation is kept apart from
  every other. It has its own project, trackers and mailbox, every tool answers
  from its project, and its writes follow its project's settings. A conversation
  is identified when the identity hook stamps its calls (the Code tab, with
  `plumb hooks install claude-code` run). A conversation that carries **no
  identity** (a desktop chat, or a Code tab without the hook) is held apart from
  identified conversations, but plumb cannot tell one such caller from another:
  **all anonymous chats on one shared serve are one caller.** Do not rely on a
  shared serve to separate two chats, and see [Known gaps](#known-gaps).
- **Everything runs as one operating-system user.** plumb does not defend one
  local user's projects from another process running as the same user. Its
  databases are private to the user by default (see G35), but a process running
  as that user can read them, the daemon socket and the projects themselves.

## The units of isolation

| Unit | What it is | What it owns |
|---|---|---|
| **Daemon** | One background process per user; namespaces (below) are separate worlds inside it. | Every language server, index and database. It is shared by all projects. |
| **Serve process / connection** | One `plumb serve`, started by an MCP client, holding one connection to the daemon. Identified to the daemon by a random 122-bit proxy session ID that the serve generates for itself and sends only in its own handshake. [`configuration.md`](configuration.md#session--idle-detection--eviction) states that plumb writes it to no session file, log line or tool result; no test pins that. It is kept in `session_state.db`. | A workspace pin, a boundary policy, read and write tracking, an undo store, a write rate budget, a session name and a mailbox. |
| **Conversation (logical agent)** | One chat or coding session inside a client. plumb cannot see conversations directly; it learns of one only from an identity carried on the call: the identity hook's stamp, a per-call `_meta` key, or `session_start`'s `session_id`. | On a shared connection (two or more identities seen, or a client recognised or declared as multiplexing), its own copy of everything the connection owns (a "shard"). On a connection with one conversation or none, nothing: the conversation *is* the connection. |
| **Subagent** | An agent spawned by a conversation, stamped `<conversation>/<agent>`. | Its own read/write tracking, undo store and rate budget. It works in its conversation's workspace unless it names another. |
| **Workspace** | A project root: the directory a pin names. | The only tree path-bearing tools may touch, plus roots the user granted explicitly. Per-workspace data lives under `<workspace>/.plumb/`. |
| **Namespace** | A separate daemon-side world for sessions, mail and statistics, made by `plumb namespace create` and joined with `plumb serve --namespace <token>`. | Keeps an end-to-end test run's traffic out of the default world. Any process of the same user can create or present one, so it separates test traffic from real traffic, not users or projects. |

Two facts follow from this table and explain most of what comes after.

1. **The trust boundary is the connection.** An identity carried on a call is a
   string: a client runtime may have put it there, or a model may have typed it.
   plumb treats it as a routing key, not as proof of who is calling.
2. **plumb only knows which project a conversation belongs to if something tells
   it.** The client's reported folder (`roots/list`), a `session_start` naming a
   workspace, or a launch-time hint. When several conversations share one
   connection, the client's reported folder describes at most one of them, so on
   a shared connection a pin the client's folder supplied belongs to no
   conversation (G10).

## The fail-closed principle

When plumb cannot tell which conversation or project a call belongs to, it
refuses the call and says why, naming the call that fixes it. It does not guess,
and it does not fall back to "wherever the connection happens to point".

That is the rule every guarantee below is an instance of. Concretely:

- a path-bearing call with no workspace pinned is refused, not resolved against
  the daemon's working directory (G1);
- a relative workspace in `session_start` is refused, not resolved (G3);
- on a shared connection, a call with no identity resolves against no workspace,
  and a state-changing one is refused (G9, G11);
- a new conversation on a shared connection starts with no workspace, and its
  path-bearing calls are refused until it names one (G9);
- a caller with no workspace is served the global settings, never the
  connection's project's (G22, G26);
- a routing change that could loosen routing is refused when its database row
  cannot be written, rather than applied in memory only, and a restart that
  finds no row for a pin, its chooser or an identity refuses rather than
  guessing (G33).

## What holds, by client type

### One serve per conversation

The Claude Code CLI starts a `plumb serve` for each session and reports the
session's folder ([`configuration.md`](configuration.md#shared-connection-rules-plumb-serve---multiplexed)).
Subagents share their parent's serve. plumb cannot see how a client launches its
servers, so for any other client check how it does it; one that shares a serve
between conversations should pass `--multiplexed` (below).

All of the [guarantees](#guarantees) hold. The serve is pinned from the client's
reported folder or from the first `session_start`; a later `session_start`
naming a different project is refused unless it passes `force: true`, except that the
identity that chose the pin may move it while it is the only identity on the
connection (G5). With
the identity hook installed, each subagent has its own tracking and may pin its
own worktree without moving its parent (G7, G8).

Without the hook, a parent and its subagents are indistinguishable. They share
one pin and one set of trackers. That is safe across projects, because there is
only one project on the connection, but two subagents that both call
`session_start` with different worktrees contend for the one pin (G6 reports
this rather than hiding it).

### One serve shared by many conversations

Claude desktop serves every chat and every Code tab over one connection. plumb
recognises it by its client name (the `local-agent-mode-` prefix) and applies
the shared-connection rules from the first call. A client plumb does not
recognise that does the same must be started with `plumb serve --multiplexed`
(or `PLUMB_MULTIPLEXED=1`); see
[`configuration.md`](configuration.md#shared-connection-rules-plumb-serve---multiplexed).

What holds, for identified conversations (G7 to G15 and everything after them):

- Each conversation has its own pin, boundary, trackers, undo store and
  mailbox. One conversation's `session_start`, including one with
  `scope: "connection"`, never moves another's chosen workspace (G7, G8).
- A new conversation starts with **no** workspace and must name one; until it
  does, its path-bearing calls are refused. Its first `session_start` lands. It
  never inherits a pin it did not choose, including the one a chat chose or the
  client's folder supplied (G9, G10).
- Every tool answers from the calling conversation's project: topology,
  `git` policy, `share_findings`, `workspace_sessions` and the collab tools,
  diagnostics, and `run_command` and `run_task` (G16 to G23). MCP resources and
  prompts carry no identity, so on a shared serve they answer nothing for every
  conversation rather than one project's content for all (G19).
- A write is held to the settings of the caller's project, and to the stricter
  of the caller's and the landing project's guards (G26, G27).
- After a daemon restart each conversation comes back where it was, from the
  database alone (G32).

What an **anonymous** caller gets: a call with no identity resolves against no
workspace. Its path-bearing calls are refused, by relative or absolute path,
without naming any project; so is any state-changing call. It cannot move a pin
an identified conversation chose, and its `session_start` is shown nothing of
any project (G11 to G13).

What does **not** hold: anonymous callers are not separated from each other. A
desktop chat carries no identity, and neither does a Code tab on a machine where
the hook is not installed. plumb cannot tell two such conversations apart, so it
treats every identity-less caller on the serve as one. A pin a chat chose
belongs to that caller; a second chat is served it (see [Known gaps](#known-gaps)).

A conversation working off the connection's own project loses some conveniences
that are tied to that project (path, peer and intent hints, the `[collab]` policy
notice, write-time re-indexing and quality findings). That is the safe
direction; the CHANGELOG records it, and no test pins that they stay off.

### Clients without the identity hook

A client that shares one serve between conversations and has no way to stamp
calls gives plumb nothing to tell them apart by. If plumb recognises the client
as multiplexing, the connection runs under the shared-connection rules and every
conversation is anonymous (above). If it does not (a client it cannot recognise
and that was not started with `--multiplexed`), plumb behaves as it does for one
conversation: one pin, one boundary. The protection is then the sticky pin: a
`session_start` naming a different project is refused for any caller that is not
the pin's own chooser (G5), and after a pin has been
forced back and forth between two projects twice the connection is marked
contested and relative paths are refused (G6). That detects a fight. It does not
prevent the first misdirected call.

`session_start`'s `session_id` identifies that one call. It does not identify
later calls from the same conversation.

## Guarantees

Each is phrased as something a test can falsify.

### The boundary (any connection)

| # | Guarantee | Enforcing test |
|---|---|---|
| G1 | A path-bearing call on a connection with no workspace pinned is refused, and names `session_start`. | `TestCheckBoundary_UnattachedRefuses`, `TestOnBeforeTool_RelativeSeedDoesNotAttach` |
| G2 | A path outside the pinned workspace and the explicitly granted roots is refused, for reads and writes, however it is spelled (symlink, `..`, alias). The "read-only — outside the workspace" label a read carries names a root of the calling agent's own policy, never the connection's. | `TestCheckBoundary_AttachedAllowsInsideRefusesOutside`, `TestPathPolicy_RefusesAbsoluteParentTraversal`, `TestWriteFile_ParentTraversalCannotEscape`, `TestReadFile_RootSymlinkCannotAddressTheFilesystem`, `TestOutsideWorkspaceLabel_NamesTheCallersOwnRoots` |
| G3 | A relative `workspace` in `session_start` is refused, never resolved against the daemon's directory. | `TestRepinWorkspace_RefusesARelativeWorkspace` |
| G4 | The home directory is never pinned from an incidental signal (a path argument, a client root); only an explicit `session_start` naming it pins it. A restored pin naming it needs that session's own `session_start`, for the connection and for each agent. | `TestOnBeforeTool_IncidentalHomeSeedDoesNotAttach`, `TestRepin_RootsDrivenHomeRepinRefused`, `TestRehydratePin_HomePinNeedsSessionStartOrigin`, `TestARestoredAgentRowNamingHomeNeedsItsSessionStart` |
| G5 | A pin set by an explicit `session_start` is sticky against every other caller: a later unforced `session_start` naming another project from a caller that is not the pin's chooser, or a change in the client's reported folders, does not move it. The chooser itself may move it without `force` at the default agent scope while it is the only identity the connection has carried — there is no identified peer to displace. An identity-less caller that was resolving against the pin (a non-multiplexing serve with one identified conversation and one anonymous chat) follows the move: plumb cannot tell that chat apart from the chooser's conversation, so identify it or run one serve per conversation. `scope: "connection"` still needs `force`, and on a connection that has carried a second identity the chooser's own unforced move is refused by its own shard's sticky pin (G7): the connection pin does not move. | `TestStickyPin_SoleAgentMovesItsOwnPinWithoutForce`, `TestStickyPin_SoleAgentDeclarationThroughToolSurface`, `TestPinOwnedBySoleAgent_RequiresOwnershipAndAlone`, `TestStickyPin_CallerThatDidNotChooseTheConnectionPinMovesOnlyItsOwn`, `TestStickyPin_AnonymousCallerStillCannotMoveASoleAgentsPin`, `TestStickyPin_PeerOnASharedConnectionCannotMoveTheConnectionPin`, `TestStickyPin_ChooserOnASharedConnectionCannotMoveTheConnectionPin`, `TestStickyPin_ConnectionScopeStillNeedsForce`, `TestStickyPin_SameRootSessionStartMakesPinSticky`, `TestStickyPin_RefusalMarksSessionHealth` |
| G6 | A pin forced between two projects twice marks the connection contested; relative paths and pathless tools are then refused and the displaced caller is told its workspace was taken. | `TestMultiAgentPin/UndeclaredAgentsForcePingPongIsContested` *(integration)*, `TestContestedFailClosed_RelativeRefusedAbsoluteWorks`, `TestContestedFailClosed_PathlessToolsRefused` |

### Who is calling (shared connections)

| # | Guarantee | Enforcing test |
|---|---|---|
| G7 | An identified agent's `session_start` moves only its own pin. Its chosen pin is not moved by a peer, by a connection move (including another conversation's `scope: "connection"`), or by a restart. | `TestMultiAgentPin/CrossWorkspaceSubagentRefusedWithRemedy` *(integration)*, `TestChosenShardStaysSticky`, `TestConfirmingASeededWorkspaceStopsTheShardFollowing`, `TestRestoredShardStaysStickyAcrossARestart`, `TestDetachedShardIsNotDraggedByAConnectionMove`, `TestConnectionScopeMoveKeepsOtherConversations`, `TestIsolationAudit_ConnectionScopeMoveDragsAnotherConversation` *(integration)* |
| G8 | Each identified agent has its own read tracking, write tracking, undo store and rate budget. | `TestHookStampedIdentity/ParentAndSubagentWriteWithZeroRefusals` *(integration)*, `TestFirstCallerAfterARestartRunsOnItsOwnRestoredShard` |
| G9 | A new conversation starts with no workspace. Its path-bearing calls are refused, naming `session_start`, until it names one, and its first `session_start` lands without `force`. A subagent starts in its conversation's workspace and follows its conversation's first pin. | `TestNewConversationStartsUnpinnedAndItsFirstPinLands`, `TestNewConversationOnSharedServeStartsUnpinned` *(integration)*, `TestSubagentFollowsItsConversationsFirstPin` |
| G10 | A conversation never inherits a pin it did not choose: not one an identity-less caller chose, and, on a client that multiplexes, not one the client's folder supplied. On a client that does not multiplex, the one conversation using it adopts the client's folder, and the adoption is recorded. | `TestAnonymousPinIsNoConversations`, `TestIsolationAudit_FirstStampedConversationInheritsAnAnonymousPin` *(integration)*, `TestMultiplexingClientNeverAdopts`, `TestMultiplexedUnchosenPinIsNoConversations`, `TestRootsPinIsAdoptedAndTheAdoptionPersists` |
| G11 | On a shared connection a call with no identity resolves against no workspace. Its path-bearing calls are refused, by relative or absolute path, naming no project; its state-changing calls are refused; a read is not served another project's file. | `TestAnonymousCallOnSharedConnectionFailsClosed`, `TestAnonymousCallsOnASharedConnectionResolveNowhere`, `TestAnonymousCallerOnASharedConnectionCannotReachThePinByAbsolutePath`, `TestIsolationAudit_AnonymousReadOnASharedConnectionReturnsAnotherProjectsFile` *(integration)*, `TestMultiAgentPin/AnonymousStateChangeStillRefused` *(integration)*, `TestMultiAgentPin/AnonymousWriteIntoPeerProjectRefused` *(integration)* |
| G12 | A caller with no identity cannot move a pin an identified conversation chose, forced or not. | `TestAnonymousMoveOffAChosenPinIsRefused`, `TestIsolationAudit_AnonymousForcedPinMovesAStampedConversation` *(integration)*, `TestAnonymousForcedRepinIsRefusedOnASharedConnection` *(integration)* |
| G13 | A `session_start` with no identity on a shared connection is refused, naming `session_id` or the hook as the remedy, and is shown nothing of any project (not its path, its name or its recent files). A refusal it provokes names no root. | `TestAnonymousSessionStartRefusedOnASharedConnection`, `TestAnonymousRepinRefusalsNameNoProject`, `TestAnonymousSessionStartOnASharedConnectionSeesNoProject` *(integration)*, `TestDesktopChatIsNotOrientedOnAConversationsPin` |
| G14 | On Claude desktop a `/clear` in one conversation hands the connection to no other, and an unstamped `session_start` does not take the connection's name, mail or pin from the conversation that holds them. | `TestDesktopClearHandsNoConversationAnotherOnesPin`, `TestDesktopUnstampedSessionStartKeepsTheLinkage` |
| G15 | The shared-connection rules apply from the first call to a client recognised by name (Claude desktop) or told to by `--multiplexed` / `PLUMB_MULTIPLEXED`. The setting travels in the handshake and is read before the connection's routing is restored. It only tightens. | `TestClientStripsUndeclaredArgs` (the name recognition), `TestServeMultiplexedResolvesFlagAndEnv`, `TestServeMultiplexedRidesTheInitializeFrame`, `TestForcedMultiplexingAppliesTheDesktopRules`, `TestInitialize_MultiplexedPrecedesTheProxySession` |

### Tools answer from the caller's project

A tool that answered from the connection's project served every conversation on
the connection that one project's index, policy or memories. Each tool below
resolves the caller's own. A connection with one conversation behaves as before.

| # | Guarantee | Enforcing test |
|---|---|---|
| G16 | The topology readers (`topology_*`, `structural_query`, `workspace_search`, `minimal_diff_review`, the symbol tools' fallbacks) answer from an index of the caller's root: the one the daemon holds, or one opened on demand for it (a caller's on-demand open is refused once four indexes are open), or none. `context_for_task` answers from the index the daemon holds for the caller's root (or none), and shows the caller only its own project's memories. | `TestIsolationAudit_TopologySearchAnswersFromTheConnectionsProject` *(integration)*, `TestTopologyStoreFor_AnswersForTheCallersRoot`, `TestTopologyStoreFor_NoWorkspaceIsNoStore`, `TestConnSession_TopologyStoreForRootIsKeyedByRootNotByTheConnection`, `TestTopologyStatus_OpensAPinnedAgentsOwnRootOnDemand`, `TestTopologyPool_AcquireForCallerOpensOnDemandAndIsBounded`, `TestContextForTask_RealRegistration_TwoAgentsTwoRootsShareNoIndexAndNoMemory` |
| G17 | `git` takes its policy, its project request and the peer intents it warns about from the caller's project. A project whose config disables git writes is not overridden by another project's. | `TestIsolationAudit_GitPolicyOfTheConnectionsProjectGovernsAnotherProject` *(integration)*, `TestGitPolicyFor_IsTheCallersProjects`, `TestGitPolicyFor_CallerWithNoWorkspaceGetsNoGrants`, `TestGitCallerScope_PeerIntentsAreTheCallers` |
| G18 | `share_findings` writes into the caller's workspace, as the caller, under that project's `knowledge_handoff` setting and retention cap. | `TestIsolationAudit_ShareFindingsWritesIntoTheConnectionsProject` *(integration)*, `TestShareFindings_CallerWithNoWorkspaceIsRefusedBeforeItsPolicy`, `TestShareFindings_IndexIsUsedOnlyForTheCallersWorkspace` |
| G19 | On a connection held by one conversation, MCP resources and prompts serve its project. On a connection shared by several conversations they are answered with nothing for every conversation, because resource and prompt requests carry no identity. | `TestIsolationAudit_ResourcesServeTheConnectionsProjectToEveryConversation` *(integration)*, with the single-conversation control `TestIsolationAudit_ResourcesOnAConnectionOneConversationHolds` *(integration)* |
| G20 | `workspace_sessions`, `share_intent`, `leave_note` and `check_messages` use the caller's workspace and the caller's `[collab]` switches. A caller with no workspace is refused, naming `session_start`, never served the connection's. Two agents on one connection pinned to two projects stay separate: each sees its own project's sessions and intents. | `TestIsolationAudit_WorkspaceSessionsCallerWithNoWorkspaceIsShownTheConnections`, `TestIsolationAudit_CollabToolsCallerWithNoWorkspaceFallsBackToTheConnections`, `TestCollabToolsRefuseACallerWithNoWorkspaceNamingSessionStart`, `TestWorkspaceSessions_SwitchesAndBoundaryAreTheCallers`, `TestCollab_TwoProjectsOnOneConnectionStaySeparate` |
| G21 | `run_task` and `run_command` use the commands, working directory and trust of the calling agent's project, not the connection's. A malformed project config falls back to the global one, never to the connection's project. | `TestRunCommandResolvesTheCallingAgentsRoot`, `TestProjectView_MalformedAgentConfigNeverBorrowsTheConnections` |
| G22 | `session_start` reports the caller's project's diagnostics, not the connection's. A caller with no workspace gets no symbols from `workspace_symbols` (the error names `session_start`) and an empty diagnostics report. No tool reads the connection's diagnostics aggregate, except at the sites a lint test allows by name and reason. | `TestSessionStartDiagnosticsAreTheCallersProject`, `TestRoutingProxy_ACallerWithNoWorkspaceGetsNoSymbols`, `TestRoutingInvProxy_ACallerWithNoWorkspaceGetsNoDiagnostics`, `TestNoToolReadsTheConnectionsDiagnosticsAggregate` |
| G23 | Registration is checked three ways. A reflection test fails when a registered tool, the resource provider or a prompt is wired to a connection-level method or object, unless that accessor is allowed on that surface (a tool, `resources` or `prompt:<name>`) with the reason it cannot leak there: an accessor allowed on `read_file` is not allowed on a tool added later. A second fails when a write setting is wired from the connection's state. A third reads the source of the closures built during registration, and by the methods and functions registration calls outside a closure, and fails when one reads the connection's state, unless that closure is listed with its reason. It catches a call to a connection-level method; a read of a `connSession` field that is connection state (`s.readTracker`); a call to a function handed the connection that answers for it (`connHelper(s)`); the connection handed to a function the package does not declare, or held (`return s`); and a value read from any of those at registration and captured by the closure (`ws0 := s.workspace()`), the connection itself under another name (`alias := s`, then `alias.workspace()` in a closure) or inside another value (`&connHolder{conn: s}`) included. What counts as connection-level is derived from the package's own source: every field of `connSession` is connection state unless `connectionFieldsNotState` excuses it as daemon wiring, so a new field is state until someone says otherwise, and a method or function is connection-level when it reaches that state, directly or through another such function, without consulting a caller it is handed. A context it only asks whether to stop (`ctx.Err()`, `ctx.Done()`) or discards (`_ = ctx`) is not consulting a caller. The hand-kept parts are the allowances, each with its reason and each failing the test once nothing reads it, and `connectionFieldsNotState`; what the guard cannot see is in the known gaps. | `TestCallerScopedToolWiring`, `TestCallerScopedToolWiring_ClosuresReadNoUnexcusedConnectionState`, `TestCallerScopedToolWiring_ClosureScanCatchesAMiswiredClosure`, `TestCallerScopedToolWiring_ClassificationFollowsWhatAFunctionReads`, `TestCallerScopedToolWiring_DerivedSetCoversWhatWasListed`, `TestCallerScopedToolWiring_DetectsAConnectionWiredTool`, `TestCallerScopedToolWiring_SeesIntoMapsAndObjects`, `TestUnexcusedWiring_AnAccessorIsExcusedOnlyWhereItIsListed`, `TestConnectionFieldsNotState_NamesRealFieldsAndKeepsStateAsState`, `TestCallerScopeResolversAreWired`, `TestWriteSettingsAreCallerScoped`, `TestWriteSettingsAreCallerScoped_DetectsConnectionSettings` |
| G24 | Memories are read and written under the calling agent's workspace. | **No test** drives two agents in two projects through `read_memory`, `write_memory`, `search_memories` and `delete_memory`. The memory index is used only when it belongs to the caller's workspace (`resolveMemoryIndex`), and G16 and G18 cover two tools that read and write memories. |
| G25 | Mail bound to a session is delivered by session identity, not by name or by workspace. | `TestAClaimedConversationIdInheritsNoMailOrThreads`; **no test** for two conversations in two projects on one shared connection. |

### Writes

| # | Guarantee | Enforcing test |
|---|---|---|
| G26 | The write settings (`[edits]` `strict`, `block_dirty_writes`, the diagnostics windows, `show_write_diff`, `relay_write_diff`, and `[history] enabled`) are the caller's project's, resolved per call. A caller with no workspace, or whose project config cannot be read, gets the global settings, never the connection's project's. Neither a re-pin in progress nor a first attach (the pin is published a moment before the project's config is applied) runs a write under another project's settings or the global ones: the call reads its project from disk until the apply lands. | `TestWriteSettingsFor_AreTheCallersProjects`, `TestWriteSettingsFor_CallerWithNoWorkspaceGetsTheGlobalSettings`, `TestWriteSettingsFor_ReadsTheViewOnlyForTheRootItsConfigIsFor`, `TestFirstAttachWindow_ACallRacingTheAttachIsHeldToTheProjectsConfig`, `TestWriteSettings_TheCallersSettingsWin`, `TestIsolationAudit_StrictModeOfTheConnectionsProjectGovernsAnotherProject` *(integration)*, `TestIsolationAudit_DirtyGuardOfTheConnectionsProjectGovernsAnotherProject` *(integration)* |
| G27 | A write is held to the stricter of the caller's and the landing project's `strict` and `block_dirty_writes` (the landing project is the nearest directory at or above the file with a `.plumb/config.toml`, found from the directory's symlink-free spelling, so a symlink into a nested strict project is that project's). Both keys only tighten. This covers `edit_file`, the dirty guards, `transaction_apply` (per path) and the symbol tools. | `TestWriteGuardsAreTheStricterOfCallerAndLandingProject`, `TestIsolationAudit_StrictIsTheStricterOfCallerAndLandingProject` *(integration)*, `TestIsolationAudit_DirtyGuardIsTheStricterOfCallerAndLandingProject` *(integration)*, `TestIsolationAudit_TransactionDirtyGuardIsTheLandingProjects` *(integration)*, `TestProjectOfIsTheNearestConfiguredDirectory`, `TestProjectOfStopsBelowHome`, `TestProjectOfFollowsASymlinkIntoANestedProject`, `TestProjectOfStopsBelowHomeReachedThroughASymlink`, `TestLandingGuardsFor_FollowASymlinkIntoANestedProject` |
| G28 | `transaction_apply`'s dirty guard excuses only files the calling agent wrote, not files another agent on the connection wrote and has not committed. | `TestTxDirtyCheck_UsesTheCallersWriteTracker` |
| G29 | The dirty guard sees uncommitted work in a file at any depth below a repository's root, not only at its top level, and matches a file name literally, never as a glob. | `TestPathIsDirtyBelowTheRepositoryRoot`, `TestDirtyBasenamesAreLiteral` |
| G30 | The `git` tool's cross-session ref guard tells agents on one connection apart: a commit by one agent that moved `HEAD` holds another agent's next commit for `confirm`, and an agent's own successive commits are never held. The peer-intent warning, and the intent hint appended to a tool result, likewise tell the caller's own intents from a peer's by the ID `share_intent` files them under (the caller's mailbox ID), so two agents on one connection each see the other's intents and never their own. The hint knows the caller without registering it, and still knows it while its roster row is catching up with a move, so it never shows an agent its own intent then either; an agent with no row has filed nothing, and sees every intent. | `TestIsolationAudit_GitRefGuardTellsAgentsOnOneConnectionApart` *(integration)*, `TestGitSessionIdentityIsTheCallers`, `TestGitPeerIntentWarningNeedsTheCallersIdentity`, `TestGitPeerIntentWarning_ExcludesTheCallersIntentAuthor`, `TestGitPeerIntentWarning_TwoAgentsOnOneConnectionSeeEachOthersAndNotTheirOwn`, `TestIntentHint_TwoAgentsOnOneConnectionSeeEachOthersAndNotTheirOwn`, `TestIntentHint_ARosterRowCatchingUpDoesNotShowAnAgentItsOwnIntent`, `TestFirstPeerIntent_ResolvesTheCallerOnlyWhenAnIntentCoversThePath` |
| G31 | `rename_session` is refused to every agent except the one the connection belongs to, and so is the `purpose` tag a `session_start` sets on the connection's session. The purpose is recorded only when BOTH identities the call has are the connection's own: the one it arrived with (the identity hook's stamp, or none) and the one it declared (that plus the `session_id` it typed). Either alone is not enough: an unstamped first contact that types a subagent's `session_id` passes the first, because the subagent is not recorded until `session_start` links it and an unattributed call on a connection not yet shared is its only agent, and an unstamped call that types the owner's id on a shared connection passes the second, though any agent could have typed it. A call refused either way still works, but its purpose is left off and its packet says it could not be shown to be from the owner (another agent, or no agent identity on a connection several agents share). An unstamped owner on a shared connection is refused, as its unstamped `rename_session` is. | `TestRenameSession_OnlyTheConnectionsOwnerRenamesItsSession`, `TestSessionStartPurpose_OnlyTheConnectionsOwnerTagsItsSession`, `TestSessionStartPurpose_AnUnstampedCallIsJudgedOnWhoItTypedAndWhoItCarried`, `TestSessionStart_PurposeCallbackSeesBothContextsOfTheCall`, `TestSessionStart_DeclinedPurposeIsNotedNotFailed`, `TestIsolationAudit_AnotherAgentCannotRenameTheConnectionsSession` *(integration)* |

### Restarts and new serves

| # | Guarantee | Enforcing test |
|---|---|---|
| G32 | A daemon restart does not change where an agent's calls land or which are refused. Every fact that decides routing (the connection's and each agent's pin, who chose it, the identities committed, declarations made and refused, a contested pin) is written to `session_state.db` when it changes, and a reconnecting connection's routing is rebuilt from those rows alone, with no time window and no guess. Who chose a pin is bound to the root it was recorded for (`chosen_root`), so a chooser an older binary left behind when it moved the pin (a downgrade, a move, an upgrade) is read as unknown, not as the new root's chooser. | `TestRoutingRebuildsFromTheRowsAlone`, `TestRoutingSurvivesARestartFactByFact`, `TestRoutingSurvivesRestartsInARow`, `TestIsolationAudit_RestartDropsALoneRecentConversationOntoAnothersPin` *(integration)*, `TestFirstCallerAfterARestartRunsOnItsOwnRestoredShard`, `TestRoutingState_AChooserCountsOnlyForTheRootItWasRecordedFor`, `TestAChooserAnOlderBinaryLeftBehindDoesNotFollowThePin` |
| G33 | A routing change that could loosen routing (a pin move, a declaration, clearing a refusal, who chose a pin) is refused when its row cannot be written, and is never applied in memory only. A fact that only tightens (an identity, a refused declaration, the contested verdict) is kept in memory and logged. A restart that finds a row missing refuses rather than misroutes for a pin, who chose it, and an identity; a missing contested verdict or refused declaration is forgotten, so the connection returns to the uncontested, new-subagent behaviour. A state database that cannot be opened or read holds identified agents to the workspace each names. On a client that multiplexes, a serve gone longer than `persist_state_ttl_minutes` (24 hours by default) is reclaimed whole, and each of its conversations must name its workspace again. | `TestARepinWhoseRowCannotBeWrittenIsRefused`, `TestAFailedRoutingWriteNeverLeavesMemoryAhead`, `TestRoutingWithoutItsRowRefusesRatherThanMisroutes`, `TestAStateDatabaseThatCannotOpenAppliesTheSharedRules`, `TestAStateDatabaseThatCannotBeReadAppliesTheSharedRules`, `TestAReclaimedServeOnAMultiplexedClientRoutesNoConversationToTheReplay` |
| G34 | A new serve process never restores another serve's pin, mail or name: all three are keyed by the proxy session ID, and a claimed conversation ID alone inherits no mail. | `TestARelaunchedServeInheritsNoRouting`, `TestAClaimedConversationIdInheritsNoMailOrThreads`, `TestAnOverlappingReconnectGrantsNobodyThePredecessorsMail` |

### Data at rest and local access

| # | Guarantee | Enforcing test |
|---|---|---|
| G35 | On Unix, every plumb database (and its `-wal` and `-shm` files) is created readable by its owner alone (`0600`), whatever the umask, and plumb's own data directory is `0700`. An existing install is tightened when a database is next opened. Only files the current user owns are changed, never through a symlink (the file is opened with `O_NOFOLLOW` and changed through its descriptor), and a mode is never widened. In a deliberately group-shared location (a group-writable or setgid directory that is neither world-writable nor sticky) a new database is `0660` and keeps group access, and loses access for other users. A project's own `.plumb/` directory is not changed. On Windows these modes do not apply. | `TestIsolationAudit_DatabaseFilesAreNotReadableByOtherUsers`, `TestOpenTightensAnExistingInstall`, `TestOpenNeverWidensAMode`, `TestOpenDoesNotChmodThroughASymlink`, `TestTightenDoesNotChmodAFileSwappedForASymlink`, `TestOpenKeepsOnlyGroupAccessInAGroupSharedLocation`, `TestMakePrivateInAWorldWritableStickyDirectoryCreatesAPrivateFile`, `TestOpenLeavesAProjectDirectoryAlone` |
| G36 | The daemon binds its socket `0600` inside a runtime directory made `0700`, and on Linux an `XDG_RUNTIME_DIR` that is empty, relative, missing, not a directory or world-readable is not used: plumb falls back to its cache directory. | `TestRuntimeDir_RejectsAnUnusableXDGRuntimeDir` (Linux only; skipped on macOS and Windows). **No test** asserts the mode of the daemon's own socket (`bindOwnUnixSocket` sets it; only the legacy bridge socket's mode is tested, by `TestLegacyBridge_SocketIsPrivate`). |
| G37 | The web dashboard (opt-in) listens on `127.0.0.1` only, refuses a request that does not come from loopback or that lacks its per-start token, and refuses a state-changing request whose `Origin` is foreign. | `TestAuthMiddleware_RejectsNonLoopback`, `TestAuthMiddleware_RejectsMissingToken`, `TestAuthMiddleware_CSRFOnPost`, `TestSameOrigin_AcceptsLoopbackEquivalents`. **No test** asserts the listener's bind address, which the code fixes at `127.0.0.1`. |

## Closed in 0.40.0

Earlier releases did each of these on a shared serve; each is closed and has a
regression test above. A conversation could start in another conversation's
project, inherit a pin it did not choose, or be moved by a peer, an anonymous
caller or a `scope: "connection"` move. A call with no identity could read, and
be oriented on, another conversation's project. A daemon restart could put a
conversation back on another's pin. Topology, `git` policy, `share_findings`,
MCP resources, `workspace_sessions` and the collab tools, diagnostics and the
write settings (`strict`, `block_dirty_writes`) answered from the connection's
project. The dirty guard saw only files at a repository's root; `transaction_apply`
excused another agent's uncommitted write; the git ref guard and
`rename_session` treated every agent as the connection's owner; and database
files were readable by group and other users (`0644`).

## Known gaps

What is still true. The first group are limits of identity: plumb can only
separate conversations that tell it which they are. The second are accident
guards, which protect an agent from clobbering work it did not mean to, and are
not a boundary against a hostile one. No test fails on any of them; where a line
says "no test", nothing exercises the limit.

### Identity and routing

| Gap | What happens | Test |
|---|---|---|
| **A conversation with no identity** | Claude desktop chats carry none, and neither does a Code tab without the hook. plumb cannot tell one such conversation from another, so every identity-less caller on a shared serve is one caller. A pin one of them chose is the pin all of them work in. A second chat in another project either meets a "pinned to a different project" refusal when it asks to move it, or, if it never names its project, works in the first chat's. Identified conversations are not affected (G9 to G13). | **No test** drives two chats in two projects: they are one caller by design. `TestDesktopChatIsNotOrientedOnAConversationsPin` (the control) shows a chat working in the pin a chat chose. |
| **A typed identity is accepted** | A state-changing call with an identity no `session_start` declared is refused, and a read with one resolves against nothing. One that was declared is served as the conversation it names, so a model that types another conversation's ID in the identity argument is served that conversation's workspace, trackers and undo store. Conversation IDs are not secret. Where the identity hook runs it replaces whatever the model typed, so the model cannot do this there. See known gap 1 in [`threat-model.md`](threat-model.md). | `TestDesktopConnector/InventedIdentityIsRefusedNotMisrouted` *(integration)* covers the undeclared case; `TestClaudePreToolUse_TypedIdentityCannotOutrankTheStamp` covers the hook replacing a typed value. **No test** for a typed declared identity where no hook runs: it is a property of the design. |
| **Multiplexing is detected by name or by flag** | plumb recognises Claude desktop by its client name. A client that multiplexes under another name gets the one-conversation rules, without a message, unless its serve was started with `--multiplexed` (or `PLUMB_MULTIPLEXED=1`). The flag is **mandatory** for such a client, and it is not persisted: a serve relaunched without it falls back to recognition by name. | `TestForcedMultiplexingAppliesTheDesktopRules` shows the unrecognised client getting the one-conversation rules until forced. |
| **No readable state database** | If the daemon cannot open or read `session_state.db`, identified agents are held to the workspace each names, but a call with no identity resolves against, and may write to, the serve's replayed pin, because nothing records who chose it. With `persist_state` off, a client that is not recognised as multiplexing needs `--multiplexed`, or the first conversation to call after a restart adopts the replayed pin. See [`configuration.md`](configuration.md#session--idle-detection--eviction). | `TestAStateDatabaseThatCannotOpenAppliesTheSharedRules` covers identified agents. **No test** for the call with no identity. |
| **A restart forgets a pin fight in progress** | The window of recent forced moves that detects a contested pin is not stored, only a verdict already reached. A restart in the middle of a fight starts the count again. | **No test.** |
| **Mixed versions** | A daemon restart does not update a running `plumb serve`: each client's serve keeps the binary it was launched with until its client restarts, and part of this release (the `--multiplexed` setting, and the pin the serve replays) lives in the serve. A new daemon with an old serve keeps the old serve's behaviour, which may not meet the guarantees above. See [Upgrading](#upgrading-to-0400). | **No test** pairs a new daemon with an old serve. `daemon_info` reports the serve's version beside the daemon's, so a stale serve is visible, and it and the reconnect note tell a client whose serve is on an older major.minor line to restart (`TestProxyVersionRow`, `TestReconnectNoteText_VersionLag`). |

### Accident guards

These are limits of the guards that stop an agent overwriting uncommitted or
unread work. They are not failures of the project boundary (G1 to G6), which a
write passes first.

| Gap | What happens | Test |
|---|---|---|
| **The dirty guard reads uncommitted work from git, and nothing else** | Inside a git work tree the guard fails closed: when git is missing, or cannot read the repository (a `.git` file that links to a directory that is gone included, as a pruned linked worktree's does), a write is refused, and the message says the uncommitted-changes check could not run and that `dirty_ok: true` overrides it. It reads git's NUL-separated status, so a name git would otherwise quote (a space, a quote, a backslash, non-ASCII) is recognised. A file outside every work tree, or not yet on disk, has no uncommitted work to ask git about and is not refused. The guard also excuses any file the calling agent itself wrote earlier in the session. It is a guard against accidents, not a boundary. | `TestDirtyGuard_FailsClosedInAWorkTree`, `TestDirtyGuard_AGitLinkGitCannotFollowIsARepository`, `TestDirtyGuard_NoRepositoryIsNotRefused`, `TestDirtyGuard_NothingToLoseIsNotRefused`, `TestDirtyGuard_SeesNamesGitQuotes`, `TestDirtyGuard_RenameRecords`. |
| **The registration guard reads what a function names, not what it does** | The guard in G23 sees which connection state a closure or function touches and whether it consults the caller's context. It cannot tell what a function does with the caller it consults, so these pass: a resolver that takes the context and reads it but still answers from the connection on some branch (or on every one); a connection field handed to a tool as a plain value, not a func (`NewReadFile(s.readTracker)`, the default a caller-scoped resolver such as `WithReadsFor` replaces); the connection reached through a type other than `connSession`, or through a package-level variable; the connection under a local alias inside the body of a method or function (`a := s`, then `a.readTracker`), which the classification does not follow, so that method is not derived as connection-level (an alias made at registration, or a struct holding the connection, is caught when a closure reads it); a method value of a value that holds the connection handed to a tool outside a closure (`WithX(holder.method)`); a closure handed to code outside `registerAllTools` and the methods and functions it calls at registration, or a method called only from inside a closure (registration builds the wiring and the closure calls later); and a field excused as wiring in `connectionFieldsNotState` that is in fact used to answer for the connection's project. `daemon_info`'s language-server row, which once reported the connection's to every caller, is now the caller's own (`lspStatusFor`), and is held by tests that run the registered tool as each caller instead of by reading its registration. The write settings are held by a positive check of identity instead (G23). The backstop for the first is the two-agent behaviour tests of the guarantee each resolver serves. | The guard's own controls: `TestCallerScopedToolWiring_ClosureScanCatchesAMiswiredClosure`, `TestCallerScopedToolWiring_DetectsAConnectionWiredTool`, `TestWriteSettingsAreCallerScoped_DetectsConnectionSettings`; and for the language-server row, `TestDaemonInfo_LSPRowIsTheCallers` and `TestDaemonInfo_LSPRowRoutedLanguagesAreTheConnectionsOwn`. |

## Upgrading to 0.40.0

Restart the serves, not just the daemon. A `plumb serve` does not update when the
daemon does, and part of this release lives in the serve. After upgrading:
`plumb restart --force`, then restart every client that runs `plumb serve`
(quit and reopen Claude desktop; start new Claude Code, Codex and Gemini
sessions). Until a serve restarts it keeps the old behaviour. Install or refresh
the identity hook with `plumb hooks install claude-code`. A daemon restart on its
own is safe: routing comes back from the database (G32).

## Out of plumb's control

- **A client that does not say which folder a conversation uses.** plumb pins
  from what it is told. A shared connector reports one set of folders, or none,
  for all of its conversations.
- **How a client launches `plumb serve`.** plumb cannot see whether a client runs
  one serve per conversation or one for all of them. It recognises Claude
  desktop by name; anything else is told by `--multiplexed`.
- **A client that drops or does not send the identity.** The hook can only stamp
  where the client runs hooks. Desktop chat does not.
- **The model.** plumb constrains what a tool call may touch. It does not stop a
  model from passing `force: true` when a refusal offers it, from typing an
  identity, or from using another tool.
- **The client's other tools.** A client's own file, shell or broad-access MCP
  servers are not subject to plumb's boundary. If the agent can run `cat` or
  `git` natively, plumb's refusal of the same act proves nothing.
- **Other processes of the same user.** Anything running as the user can read
  the projects, the daemon socket and plumb's databases directly.
- **Explicit grants.** `serve --allow-dir`, `extra_roots` and `read_roots` widen
  the boundary on purpose. `--allow-dir` is a grant to the connection, so treat
  it as granted to every conversation on that serve (no test drives it across
  conversations).
- **File-system permissions above plumb's data directory**, which decide who
  else on the machine can reach it.

## Recommended configuration for business use

1. **Run one `plumb serve` per conversation.** Use clients that start a serve per
   session, such as the Claude Code CLI. This is the configuration whose
   isolation needs nothing else to be right.
2. **If you use Claude desktop's shared connector, install the identity hook**
   (`plumb hooks install claude-code`) and work in the Code tab, one session per
   project, so every conversation is identified. Do not use desktop chats for
   projects that must stay separate from each other: they are one caller.
3. **For a client plumb does not recognise that shares one serve between
   conversations, start the serve with `--multiplexed`** (or set
   `PLUMB_MULTIPLEXED=1`). Leave `persist_state` on, which is the default.
4. **Start every session with `session_start` naming the absolute project
   root**, and treat a "pinned to a different project" refusal as a stop sign.
   Open a new session rather than passing `force: true`.
5. **Do not widen the boundary to quieten refusals.** Avoid `--allow-dir`,
   `extra_roots` and a home-directory pin on any serve that is shared.
6. **Keep project policy in the project.** Leave `[collab] cross_project` and
   `knowledge_handoff` off unless the projects concerned may share content.
7. **Leave `plumb web` off** on shared machines, or treat its token as a
   credential for the statistics of every project the daemon serves.
8. **Restart every client and serve after an upgrade** (see
   [Upgrading](#upgrading-to-0400)), and check `daemon_info` if you are unsure
   that a long-running session picked it up.
9. **Separate what must never mix by operating-system user**, not by plumb
   project. That is the only boundary plumb does not have to enforce itself.
