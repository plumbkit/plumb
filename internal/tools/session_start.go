package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/session"
	"github.com/plumbkit/plumb/internal/topology"
)

// session_start is split across files by concern: the orientation-packet
// section builders live in session_start_sections.go; the client-specific tool
// guidance in session_start_guidance.go; filesystem / git / language-detection
// helpers in session_start_detect.go. This file holds the Tool surface, the
// optional-dependency wiring (With* methods), and workspace resolution.

var sessionStartSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "workspace": {
      "type": "string",
      "description": "Absolute path to pin when the client reports no folder (e.g. Claude Desktop). Re-pins; see force and scope."
    },
    "session_id": {
      "type": "string",
      "description": "Stable id for THIS agent: the conversation id, or 'conversation/agent' for a subagent. Pass it every time: it attributes the call and keeps your session name across a restart."
    },
    "language": {
      "type": "string",
      "description": "Force the primary language server ([lsp.<lang>] key, e.g. 'swift') when detection fails, such as an Xcode app without Package.swift. It must be installed and enabled."
    },
    "scope": {
      "type": "string",
      "enum": ["agent", "connection"],
      "description": "What a re-pin moves: 'agent' (default, your own shard) or 'connection' (peers that never chose a root follow, and their reads and undo reset; needs an identity, and force when an explicit pin holds it)."
    },
    "force": {
      "type": "boolean",
      "description": "Required to re-pin away from a pin an explicit session_start already holds; refused otherwise."
    },
    "purpose": {
      "type": "string",
      "description": "Short tag shown to operators for this session (letters, digits, hyphens; up to 32)."
    },
    "detail": {
      "type": "string",
      "enum": ["brief", "full"],
      "description": "'brief' (≤1.5 KB: counts, memory names, the edit-lane rule) or 'full'. Defaults to full, or to brief when this session_id was seen in the last 24 h."
    },
    "mail": {
      "type": "string",
      "enum": ["claim", "preview"],
      "description": "Use \"preview\" when a client calls session_start automatically: it shows waiting mail without consuming it."
    }
  },
  "additionalProperties": false
}`)

// contextMDLines bounds how much of .plumb/context.md is inlined into the
// session_start response. 200 lines is generous enough for a project bible
// but keeps the output well under the MCP message size limit.
const contextMDLines = 200

// RootsResolver asks the MCP client for its workspace roots (via roots/list)
// and returns the first one as an absolute path, or "" if unavailable. It is
// the last fallback in session_start's workspace resolution chain:
// daemon-resolved workspace → explicit argument → roots/list.
type RootsResolver func(ctx context.Context) string

// SessionStart is a bootstrap tool — call it first in every session to get
// oriented. Accepts an optional session_id to link the plumb session to the
// caller's own session across reconnects (see WithExternalID). It returns in
// one round-trip:
//   - workspace path, detected language, current git branch
//   - first 200 lines of .plumb/context.md (if it exists)
//   - names and descriptions of all memories
//   - top-5 most-used tools from session history
//   - 5 most recently-modified files (workspace-relative)
//   - 3 most recent git commits (subject only)
//   - the live, resolved git tool policy (writes/destructive/push)
//   - active LSP diagnostics (errors and warnings only)
//
// Workspace resolution chain (each falls back to the next on empty):
//  1. the daemon's already-attached root (authoritative — onBeforeTool attaches
//     it before Execute, including from this call's own `workspace` arg)
//  2. explicit `workspace` argument
//  3. roots/list query to the MCP client (whose resolver falls back to the
//     serve proxy's cwd hint when the client reports no roots)
//
// There is deliberately no daemon-side os.Getwd() fallback: in the shared
// daemon the working directory is not a per-session signal, and guessing it
// reported the wrong project. The per-conversation serve proxy's cwd IS a
// per-session signal, which is why it may enter via the roots resolver above
// — always Detect-validated and never persisted as the sticky pin.
type SessionStart struct {
	namespaceFn    func() string // the connection's namespace; nil reads it off the caller's row
	ws             WorkspaceFn
	diag           diagnosticsSource                                                                                       // may be nil; diagnostics section skipped when nil
	roots          RootsResolver                                                                                           // may be nil; roots/list fallback skipped when nil
	refuseFn       func() bool                                                                                             // may be nil; treated as false (no refusal)
	clientNameFn   func() string                                                                                           // may be nil; returns current MCP client name
	topo           topologyStoreFn                                                                                         // may be nil; returns the live topology store, or nil when disabled
	gitPolicyFn    func() GitPolicy                                                                                        // may be nil; git policy section skipped when nil
	projectGitFn   func() ProjectGitStatus                                                                                 // may be nil; this session's captured view of the capability-granting keys its project config sets
	lspLangFn      func() string                                                                                           // may be nil; the LSP language attached to this session ("" when none)
	lspSkipNoteFn  func() string                                                                                           // may be nil; names why no LSP is attached when the skip is deliberate (e.g. a home-directory workspace root)
	pinProvFn      func() PinProvenance                                                                                    // may be nil; this connection's pin provenance, for the contested-connection note
	lspLangsFn     func() []string                                                                                         // may be nil; the distinct child languages of a monorepo root (>1 ⇒ multi-language identity line)
	lspRoutedFn    func() []string                                                                                         // may be nil; non-primary languages whose servers have actually served this session
	linkFn         func(ctx context.Context, id string) LinkResult                                                         // may be nil; links the session to the declared external ID on behalf of the CALLER and reports what that did (WithLinkage)
	linkageStateFn func() LinkageState                                                                                     // may be nil; the connection's PERSISTED linkage + recovery outcome, for state-true linkage notes
	resumedNewIDFn func() bool                                                                                             // may be nil; this call resumed a predecessor's NAME under a new internal session ID
	stampChannelFn func(ctx context.Context) StampChannelState                                                             // may be nil; whether THIS call carried a per-call logical-agent identity, and whether the gate is already armed
	declaredAgent  func(ctx context.Context, id string) context.Context                                                    // may be nil; derives the per-call ctx carrying the logical-agent identity declared by session_id
	pinConflict    func(requested string)                                                                                  // may be nil; records a same-connection workspace switch attempt
	repin          func(ctx context.Context, workspace, language string, force, connectionScope bool) (RepinReport, error) // may be nil; re-pins to an explicit workspace, optionally forcing a primary language, and reports which pin moved; force overrides the sticky-pin guard
	unpinnedFn     func(ctx context.Context) error                                                                         // may be nil; refuses a caller that must name its workspace (WithUnpinned)
	episodicFor    func(ctx context.Context, ws string) (EpisodicSummary, bool)                                            // may be nil; the last episodic summary for the workspace, attributed to the caller in ctx (WithEpisodic)
	episodicFn     func(ws string) (EpisodicSummary, bool)                                                                 // episodicFor bound to this call's caller (bindEpisodic); nil when unwired
	toolProfile    func() (profile string, hidden int, reason string)                                                      // may be nil; the resolved tool profile, count of tools hidden from tools/list, and the resolution reason
	lspServerFn    func(ws string) (language string, started bool)                                                         // may be nil; the language whose server serves ws, and whether it has started
	lspWarmingFn   func(ws string) (bool, time.Duration)                                                                   // may be nil; reports whether the LSP serving ws is still warming + elapsed
	lspDiagModeFn  func(ws string) string                                                                                  // may be nil; the resolved diagnostics mode of the LSP serving ws ("" when unresolved)
	lspGoWorkFn    func(ws string) string                                                                                  // may be nil; the go.work the LSP serving ws was started with GOWORK=off against ("" when none)
	purposeFn      func(perCall, declared context.Context, purpose string) bool                                            // may be nil; persists a validated session purpose tag for the caller, reporting whether it did
	selfSessID     func() string                                                                                           // this session's ID, excluded from the peer digest and shown as the caller's own
	selfName       func() string                                                                                           // may be nil; this session's own current name, shown as the caller's own
	selfNameFor    func(ctx context.Context) string                                                                        // may be nil; the CALLER's own name, preferred over selfName (WithCallerIdentity)
	selfIDFor      func(ctx context.Context) string                                                                        // may be nil; the CALLER's own session ID, preferred over selfSessID (WithCallerIdentity)
	mailboxFor     func(ctx context.Context) (on bool, inbox Inbox)                                                        // may be nil; the CALLER's mailbox snapshot, preferred over mailboxFn (WithMailboxFor)
	callLink       LinkResult                                                                                              // what linking this call's session_id did; set only on the per-call copy forCall returns
	collabFn       func() (peerAwareness bool, hintBudgetBytes int)                                                        // may be nil; the resolved [collab] snapshot for the peer digest
	mailboxFn      func() (on bool, inbox Inbox)                                                                           // may be nil; the mailbox delivery snapshot
	xcodeHintFn    XcodeHintFn                                                                                             // may be nil; bare-Xcode BSP guidance
	tasksFn        func(context.Context) TaskState                                                                         // may be nil; the resolved run_task/run_command state for this workspace
	surchargeFn    func() (bytes int, tokens int, toolCount int)                                                           // may be nil; the advertised tool-catalogue size (measured bytes + derived token estimate) for the tools THIS connection actually advertises
	callerScope    callerScope                                                                                             // per-call resolvers for the caller's own project (WithCallerScope); bound by bindCaller
	topoNow        func() *topology.Store                                                                                  // the caller's topology store; set only on the per-call copy bindCaller returns
}

// WithProjectPolicy wires the accessor for this session's capability-granting
// project-config request: the keys its .plumb/config.toml sets, the value each
// asked for, and whether that exact request has been trusted. The git-policy
// section uses it to say so when a project [git] block is being overruled.
//
// It takes no workspace argument on purpose. The answer must come from the SAME
// config apply as the policy it annotates, not from a fresh lookup at report
// time — a re-read consults a trust store nothing watches, so `plumb trust`
// silences the notice while the cached policy stays exactly as it was, which is
// the pre-notice bug reached by following the notice's own advice.
//
// Injected rather than read here so internal/tools keeps its config dependency
// at the boundary (as with gitPolicyFn and collabFn) and tests never reach the
// real trust store.
func (t *SessionStart) WithProjectPolicy(fn func() ProjectGitStatus) *SessionStart {
	t.projectGitFn = fn
	return t
}

// WithXcodeHint wires side-effect-free build-server guidance into orientation.
func (t *SessionStart) WithXcodeHint(fn XcodeHintFn) *SessionStart {
	t.xcodeHintFn = fn
	return t
}

// WithSelfSession records this connection's session ID so the peer digest can
// exclude it from the active-session list, and so orientation can tell the
// caller its own ID. Returns the receiver for chaining.
func (t *SessionStart) WithSelfSession(id func() string) *SessionStart {
	t.selfSessID = id
	return t
}

// WithCollab wires the resolved [collab] snapshot accessor (peer_awareness +
// hint_budget_bytes) used to gate and bound the session_start peer digest.
// Nil-safe: unset ⇒ the digest is omitted. Returns the receiver for chaining.
func (t *SessionStart) WithCollab(fn func() (bool, int)) *SessionStart {
	t.collabFn = fn
	return t
}

// WithMailbox wires the mailbox delivery snapshot: whether [collab] mailbox is
// on, and the Inbox to claim from — this session's name (the address), the
// resolved policy, and open-if-exists accessors for the workspace and
// cross-project stores. When on and messages await, session_start claims them
// and renders a "## Messages" block. Claiming marks them delivered, so the same
// message is never handed over twice across session_start, check_messages, and
// the tool-result block. Nil-safe: unwired ⇒ no delivery. Returns the receiver
// for chaining.
func (t *SessionStart) WithMailbox(fn func() (on bool, inbox Inbox)) *SessionStart {
	t.mailboxFn = fn
	return t
}

// WithToolProfile wires an accessor returning the connection's resolved tool
// profile ("lean"/"full"/"all"), the number of tools hidden from tools/list under
// it, and the stable kebab-case reason the profile resolved that way (see
// resolveToolProfile). session_start folds both the profile and the reason
// into a single ProfileNote line — lean gets the note plus hidden count, full
// gets a compact one-liner. Nil-safe: unwired ⇒ "full", 0, "" ⇒ ProfileNote
// emits nothing, preserving legacy behaviour for callers that never wire it.
func (t *SessionStart) WithToolProfile(fn func() (profile string, hidden int, reason string)) *SessionStart {
	t.toolProfile = fn
	return t
}

// resolvedToolProfile returns the profile, hidden count, and resolution reason,
// defaulting to ("full", 0, "") when no accessor is wired.
func (t *SessionStart) resolvedToolProfile() (string, int, string) {
	if t.toolProfile == nil {
		return "full", 0, ""
	}
	return t.toolProfile()
}

// WithSurcharge wires the advertised tool-catalogue estimate for the
// tools this connection actually advertises (see
// clientcaps.ProfileSurcharge / mcp.Server.ToolSchemaBytes) — a client-side
// cost the daemon cannot observe directly, so it is computed fresh from the
// live registry and the resolved profile rather than read back from stats.
// bytes is the exact, MEASURED wire byte total (the primary figure:
// a token count must never be shown without the measured
// figure it was estimated from); tokens is the derived ESTIMATE
// (clientcaps.surchargeCharsPerToken, a measured-but-still-approximate
// chars/token ratio). Nil-safe: unwired ⇒ the surcharge line is omitted from
// the banner.
func (t *SessionStart) WithSurcharge(fn func() (bytes int, tokens int, toolCount int)) *SessionStart {
	t.surchargeFn = fn
	return t
}

// WithTopology wires the topology store accessor so session_start can lead its
// tool guidance with topology (the Map) when the index is active for the
// workspace. Nil-safe: when unset or returning nil, the guidance falls back to
// the LSP-led form. Returns the receiver for chaining.
func (t *SessionStart) WithTopology(fn topologyStoreFn) *SessionStart {
	t.topo = fn
	return t
}

// topologyActive reports whether a topology store is wired and live.
func (t *SessionStart) topologyActive() bool {
	return t.topoStore() != nil
}

// WithLSPLanguage wires an accessor for the LSP language actually attached to
// this session ("" when no language server is attached). It lets session_start
// tell "LSP is ready" apart from a marker-detected project whose server is
// off or absent, instead of assuming a server exists whenever a diagnostics
// source is wired (which it always is). Nil-safe. Returns the receiver.
func (t *SessionStart) WithLSPLanguage(fn func() string) *SessionStart {
	t.lspLangFn = fn
	return t
}

// WithLSPSkipNote wires an accessor naming why no language server is attached
// when that skip is deliberate — today the home-directory workspace root, for
// which language discovery is banned by design. The note renders as its own
// identity-block line, so a successful pin stops coming back with a bare
// "no language" and nothing naming the cause (issue #316). Nil-safe: unset or
// returning "" ⇒ no line. Returns the receiver.
func (t *SessionStart) WithLSPSkipNote(fn func() string) *SessionStart {
	t.lspSkipNoteFn = fn
	return t
}

// WithPinProvenance wires an accessor for this connection's pin provenance, so
// the identity block can warn when the connection's workspace is being contended
// by agents that are not identifying themselves (issue #182).
//
// session_start is where this belongs, not only daemon_info: it is the one
// section every re-orienting agent reads, and the incident that motivated the
// note went undiagnosed precisely because a session re-oriented, saw its
// workspace, and had no way to learn that the workspace had been taken from it
// minutes earlier. Nil-safe: unset or an uncontested pin ⇒ no line. Returns the
// receiver.
func (t *SessionStart) WithPinProvenance(fn func() PinProvenance) *SessionStart {
	t.pinProvFn = fn
	return t
}

// WithLSPLanguages wires an accessor for the distinct child languages attached
// to a monorepo workspace root (e.g. zig + swift discovered under one .plumb/
// root). When it returns more than one, session_start renders them as a combined
// "Language: Swift, Zig" identity line; the single primary (WithLSPLanguage)
// still drives the recommended-step guidance. Nil-safe. Returns the receiver.
func (t *SessionStart) WithLSPLanguages(fn func() []string) *SessionStart {
	t.lspLangsFn = fn
	return t
}

// WithPinConflict wires a callback invoked when the caller asks session_start
// to switch an already-pinned connection to a different workspace. The tool
// still returns an error; the callback is for session health/observability.
func (t *SessionStart) WithPinConflict(fn func(requested string)) *SessionStart {
	t.pinConflict = fn
	return t
}

// WithRepin wires the deliberate workspace-switch callback. When the connection
// is already pinned and the caller passes an explicit `workspace` that differs,
// session_start re-pins the connection to it (via fn) instead of refusing. fn
// reports the resolved root, which pin moved (the caller's own or the
// connection's), that pin's previous root, how many other agents followed it,
// and the root the caller now resolves against (issue #517). Nil-safe: with no
// callback wired, session_start falls back to the historical "start a new
// connection" refusal. Returns the receiver for chaining.
func (t *SessionStart) WithRepin(fn func(ctx context.Context, workspace, language string, force, connectionScope bool) (RepinReport, error)) *SessionStart {
	t.repin = fn
	return t
}

// WithPurpose wires the callback that persists a validated session purpose tag
// (set on the session record and stamped on this session's stats rows). It is
// handed both contexts the call has, and reports whether it recorded the tag: a
// session belongs to one agent, so another agent on the connection is refused it,
// and the call says so instead of failing.
//
// perCall carries the identity the call arrived with (the identity hook's stamp,
// or none); declared is that plus the session_id the call typed, as
// WithDeclaredAgent builds it. Both have to name the connection's own agent. The
// per-call one alone passes a call that typed a subagent's id and carried no
// stamp, because an unattributed call on a connection not yet shared is taken for
// its only agent. The declared one alone passes a call that typed the owner's id
// and carried no stamp, on a connection that is shared, where any agent could
// have typed it. A stamped call's declared context is its stamp, so the two
// agree. Nil-safe: with no callback wired, a supplied purpose is validated but
// not persisted. Returns the receiver for chaining.
func (t *SessionStart) WithPurpose(fn func(perCall, declared context.Context, purpose string) bool) *SessionStart {
	t.purposeFn = fn
	return t
}

// NewSessionStart wires the bootstrap tool. refuseHomeRoots is consulted
// before any directory walks under the resolved workspace — it should return
// the current value of walk.refuse_home_roots so live config changes are
// honoured. Pass nil to disable the guard. clientName returns the MCP client
// name negotiated during connection initialisation; pass nil to omit
// client-specific guidance. gitPolicy returns the live, resolved git tool
// policy so session_start can report up front whether commits run through the
// git tool; pass nil to omit the git policy section.
func NewSessionStart(ws WorkspaceFn, diag diagnosticsSource, roots RootsResolver, refuseHomeRoots func() bool, clientName func() string, gitPolicy func() GitPolicy) *SessionStart {
	return &SessionStart{ws: ws, diag: diag, roots: roots, refuseFn: refuseHomeRoots, clientNameFn: clientName, gitPolicyFn: gitPolicy}
}

func (*SessionStart) Name() string { return "session_start" }

func (*SessionStart) Description() string {
	return "Call first in every session. Returns orientation: workspace, language, git branch, .plumb/context.md, saved memory names, recent files and commits, the git tool policy, and LSP diagnostics. Pass an absolute workspace when the client reports no folder. detail:\"brief\" (≤1.5 KB) suits a subagent. Idempotent."
}

func (*SessionStart) InputSchema() json.RawMessage { return sessionStartSchema }

// Execute answers for the caller in ctx: see forCall for why that is a copy of
// the tool rather than state on it.
func (t *SessionStart) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	return t.forCall(ctx).execute(ctx, raw)
}

// execute is Execute's body, run on the per-call copy forCall returned, so t's
// self accessors and mailbox answer for this call's caller. ctx is the PER-CALL
// ctx: the stamped identity the call arrived with, and nothing the call itself
// declared.
func (t *SessionStart) execute(ctx context.Context, raw json.RawMessage) (string, error) {
	// ATTRIBUTION before the workspace, LINKAGE after it — the split matters.
	//
	// A subagent multiplexed over a shared connection declares itself with
	// `session_id` in the SAME call that names its workspace, so resolving the
	// workspace first left the caller unattributable at the exact moment the
	// sticky-pin guard and the per-agent re-pin ran: the re-pin moved the
	// CONNECTION's pin, dragging every peer agent (issue #182). withDeclaredAgent
	// therefore runs first, putting the declared identity on the ctx the re-pin
	// below inherits, so the re-pin lands on this agent's own shard.
	//
	// resolveLinkage stays BELOW the error returns because its effects are
	// commitments, not observations: it makes the session answerable to this
	// external id, may rename it to inherit an ended session's name, and records
	// the attach-time fallback identity for unattributed calls. A REFUSED call
	// must commit none of that — an agent whose pin was refused never attached.
	// The stamp-channel note must read the identity THIS call carried per call,
	// before the declared session_id is put on the ctx: the hook adds session_id
	// to every session_start, so reading after would report the channel live
	// exactly when it is being dropped (see session_start_stamp.go).
	perCallCtx := ctx
	ctx = t.withDeclaredAgent(ctx, raw)
	ws, repinLine, err := t.resolveSessionWorkspace(ctx, raw)
	if err != nil {
		return "", err
	}
	// After the workspace is resolved: this call's own pin may just have moved,
	// and the policy, index and language it is told about are its project's.
	t.bindCaller(ctx)
	// The purpose belongs to the connection's own session, so it is judged on the
	// identity this call carried AND the one it declared: an unstamped call that
	// typed a subagent's id passes the first and fails the second, because it is
	// not committed to that agent until resolveLinkage below.
	purposeNote, err := t.applyPurpose(perCallCtx, ctx, raw)
	if err != nil {
		return "", err
	}
	repinLine += purposeNote
	// Validate `detail` and `mail` BEFORE resolveLinkage: linking is a commitment
	// (it declares the caller's identity on a shared connection, issue #513), and
	// a call that is about to fail on a malformed argument must commit nothing.
	// The real detail resolution stays below, where the auto-brief signal exists;
	// the mail mode has no such dependency and is final here.
	if _, err := resolveDetail(raw, false); err != nil {
		return "", err
	}
	mail, err := resolveMailMode(raw)
	if err != nil {
		return "", err
	}
	link, linked := t.resolveLinkage(perCallCtx, raw)
	// The identity block reads what linking did for THIS caller (callLink), on the
	// copy this call owns.
	t.callLink = link
	inheritedName := link.InheritedName
	lang, lspKey := t.sessionLanguage(ws)
	// autoBrief mirrors the signal the linker already computes: a non-empty
	// inheritedName means session.FindEnded matched this session_id against a
	// session this daemon saw within the last 24h, and the rename succeeded — i.e.
	// this call is (very likely) a resumed conversation re-orienting itself, not a
	// first bootstrap. First contact (no session_id, or no match) always defaults
	// to full. Only the conversation's owner is ever handed a name, so a subagent
	// that merely reached the connection first still gets the full packet.
	detail, err := resolveDetail(raw, linked && inheritedName != "")
	if err != nil {
		return "", err
	}
	if detail == "brief" {
		return t.executeBrief(ws, lang, inheritedName, repinLine, linked, t.stampChannelNote(perCallCtx), t.mailClaimable(perCallCtx), mail), nil
	}
	hasErrors := t.hasActiveDiagnosticErrors()
	var sb strings.Builder
	t.writeSessionIdentity(&sb, ws, lang, inheritedName, repinLine, linked, t.stampChannelNote(perCallCtx))
	t.writeSessionRecommendedStart(&sb, ws, hasErrors, lang, lspKey)
	if t.xcodeHintFn != nil {
		if hint := t.xcodeHintFn(ctx, ""); hint != "" {
			sb.WriteString("\n## Xcode build server\n")
			sb.WriteString(strings.TrimSpace(hint))
			sb.WriteString("\n")
		}
	}
	writeSessionContext(&sb, ws)
	writeSessionCommits(&sb, ws)
	writeSessionWorkingTree(&sb, ws)
	t.writeSessionGitPolicy(&sb, ws)
	t.writeSessionTasks(ctx, &sb, ws)
	writeSessionSubmodules(&sb, ws)
	recent := t.writeSessionRecentFiles(&sb, ws)
	writeSessionMemories(&sb, ws, recent)
	t.writeSessionEpisodic(&sb, ws)
	t.writeSessionPeers(&sb, ws)
	t.writeSessionCollabPolicy(&sb, ws)
	// The caller's own claim, so the per-call ctx and not the one that carries the
	// session_id the call merely typed: an id nothing stamped is not an identity
	// whose mail this call may take.
	t.writeSessionMessages(&sb, ws, t.mailClaimable(perCallCtx), mail)
	t.writeSessionStats(&sb, ws)
	t.writeSessionGuidance(&sb)
	t.writeSessionDiagnostics(&sb)
	return sb.String(), nil
}

// sessionLanguage resolves the language label and the elected LSP key the
// identity block and the recommended-step guidance are rendered from.
func (t *SessionStart) sessionLanguage(ws string) (lang, lspKey string) {
	lang, lspKey = detectLanguageInfo(ws)
	// A forced/attached primary may have no root marker (e.g. swift pinned on an
	// Xcode app with no Package.swift), so marker detection returns nothing. Prefer
	// the language actually attached to this session for the display and guidance.
	if t.lspLangFn != nil {
		if attached := t.lspLangFn(); attached != "" && attached != lspKey {
			lang, lspKey = labelForLSPKey(attached), attached
		}
	}
	// Multi-language monorepo root: show every detected language in the identity
	// line (e.g. "Swift, Zig"), while lspKey stays the elected primary so the
	// recommended-step guidance and lspAttached() logic are unchanged.
	if t.lspLangsFn != nil {
		if keys := t.lspLangsFn(); len(keys) > 1 {
			lang = joinLanguageLabels(keys)
		}
	}
	return lang, lspKey
}

// purposeNotRecordedNote is what a caller is told when its purpose tag was left
// off: the tag labels the connection's one session, which belongs to the
// conversation the connection is linked to. It says the call could not be shown
// to be from that conversation, not that it is from another agent, because the
// conversation's own call is refused too when it carries no identity on a
// connection several agents share.
const purposeNotRecordedNote = "Purpose not recorded: it tags this connection's own session, which belongs to the " +
	"conversation the connection is linked to, and this call could not be shown to be from it: it is from " +
	"another agent on the connection, or it carries no agent identity on a connection several agents share.\n\n"

// applyPurpose validates an optional `purpose` argument and, when valid and
// non-empty, persists it via the wired callback. An invalid purpose is rejected
// with a clear error rather than silently dropped, so a malformed tag is a loud
// caller-side bug. A missing or empty purpose is a no-op (the session keeps any
// previously-set tag). A purpose the callback declines to record (the caller is
// not the session's own agent) is reported as a note to put in the packet, not
// an error: session_start has other work to do for that caller.
func (t *SessionStart) applyPurpose(perCall, declared context.Context, raw json.RawMessage) (note string, err error) {
	var a struct {
		Purpose string `json:"purpose"`
	}
	if err := json.Unmarshal(raw, &a); err != nil || a.Purpose == "" {
		return "", nil
	}
	purpose, err := session.NormalisePurpose(a.Purpose)
	if err != nil {
		return "", fmt.Errorf("session_start: invalid purpose: %w", err)
	}
	if purpose != "" && t.purposeFn != nil && !t.purposeFn(perCall, declared, purpose) {
		return purposeNotRecordedNote, nil
	}
	return "", nil
}
