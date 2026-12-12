package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/stats"
)

// ConfigStatus is a snapshot of the live config store, surfaced by daemon_info.
type ConfigStatus struct {
	Generation    uint64    // monotonic; increments on every config reload
	LastReloaded  time.Time // time of the most recent reload
	RestartNeeded bool      // a restart-bound setting changed since daemon start
}

// LSPStatus is a snapshot of the session's primary language-server state,
// surfaced by daemon_info as a three-state row: ready, warming, or none
// attached; or unknown, when the call cannot be attributed to a project at all.
type LSPStatus struct {
	Language string        // attached LSP language; "" or "none" means no server is attached
	Warming  bool          // the server is attached but its handshake has not completed
	Elapsed  time.Duration // how long the warm-up has been running; 0 when unknown
	// DiagnosticsMode is the resolved negotiation mode (push / pull / hybrid /
	// pull-requested-but-unavailable), or "" when unresolved. Surfaced on the
	// ready row only when it is a non-default value (anything but push), so a
	// default push setup stays quiet.
	DiagnosticsMode string
	// Routed lists the non-primary languages whose servers have actually served
	// this session. It is a SEPARATE fact from Language, not a fallback for it: a
	// workspace with no detectable primary language serves files purely through
	// per-file routing, and reporting only the (absent) primary told agents no
	// language server was attached while one was answering their queries. Empty
	// for the common single-language session.
	Routed []string
	// Unattributed marks a call that carries no agent identity on a connection
	// several conversations share. It has no project, so no server state is its
	// own to report: the row says so rather than "none attached", which would tell
	// it that no server is running for it.
	Unattributed bool
}

// ProtocolStatus is a snapshot of the initialize-time MCP protocol
// negotiation for this connection, surfaced by daemon_info. Zero while the
// initialize exchange has not completed.
type ProtocolStatus struct {
	Offered      string   // protocol revision the client offered at initialize
	Answered     string   // protocol revision plumb answered (the negotiated one)
	Capabilities []string // flattened client capability keys, e.g. "roots.listChanged"
}

// daemonInfo returns session and daemon metadata to the calling agent.
type daemonInfo struct {
	sessID        func() string
	name          func() string
	daemonVersion string
	startedAt     time.Time
	configStatus  func() ConfigStatus                                // optional; nil when no store is wired
	purpose       func() string                                      // optional; nil when no purpose accessor is wired
	lspStatus     func(context.Context) LSPStatus                    // optional; nil when no LSP accessor is wired
	toolProfile   func() (profile string, hidden int, reason string) // optional; nil when no tool-profile accessor is wired
	pinProvenance func(context.Context) PinProvenance                // optional; nil when no provenance accessor is wired
	protocol      func() ProtocolStatus                              // optional; nil when no protocol accessor is wired
	sourceRev     sourceRevision                                     // zero value means "not stamped"; renders as unknown
	proxyVersion  func() string                                      // optional; nil when no serve proxy declared one
	daemonCensus  func() string                                      // optional; nil when no daemon-census accessor is wired
	lspPool       func() string                                      // optional; nil when no pool-budget accessor is wired
	binaryOnDisk  func() string                                      // optional; nil when no executable probe is wired (daemon_info_binary.go)
}

// sourceRevision is the build-time provenance of the running daemon binary: the
// commit it was built from, and whether that tree was clean. The daemon resolves
// it (ldflags stamps first, embedded VCS settings second) and hands the result
// down as primitives, since internal/tools sits below internal/cli.
//
// dirtyKnown is separate from dirty on purpose: an unstamped build must never be
// reported as clean.
type sourceRevision struct {
	revision   string
	dirty      bool
	dirtyKnown bool
}

// String renders the source-revision row's value. The revision is shown in full
// (this is a bug-report field, not a status line), with the dirty state appended
// only when the build actually knows it.
func (s sourceRevision) String() string {
	if s.revision == "" {
		return "unknown (binary built without a revision stamp)"
	}
	switch {
	case s.dirtyKnown && s.dirty:
		return s.revision + " (dirty)"
	case s.dirtyKnown:
		return s.revision
	default:
		return s.revision + " (dirty state unknown)"
	}
}

// WithSourceRevision records the source commit this binary was built from and
// whether that tree was dirty (dirtyKnown false when the build could not tell).
// An empty revision leaves the row reporting "unknown". Returns the receiver for
// chaining.
func (t *daemonInfo) WithSourceRevision(revision string, dirty, dirtyKnown bool) *daemonInfo {
	t.sourceRev = sourceRevision{revision: revision, dirty: dirty, dirtyKnown: dirtyKnown}
	return t
}

// proxyVersionOrEmpty reads the wired accessor, or "" when none is wired. Nil
// and empty deliberately collapse: both mean nobody declared a proxy version,
// and neither may be reported as agreement with the daemon.
func (t *daemonInfo) proxyVersionOrEmpty() string {
	if t.proxyVersion == nil {
		return ""
	}
	return t.proxyVersion()
}

// WithProxyVersion wires an accessor returning the version of the `plumb serve`
// proxy this session arrived through, which the proxy declares at initialize.
// Nil or empty means nobody said, and the row says so rather than going quiet.
// Returns the receiver for chaining.
func (t *daemonInfo) WithProxyVersion(fn func() string) *daemonInfo {
	t.proxyVersion = fn
	return t
}

// proxyVersionRow renders the proxy row, and it is the reason this tool has one
// at all: "which version am I running?" has TWO answers and daemon_info used to
// give only the daemon's. A proxy keeps the binary it launched with across
// daemon restarts, so a change in the proxy half can be merged, released,
// installed, and running in the daemon while this session still executes the old
// code. Three sessions on one machine concluded a proxy-side fix was live when it
// was not; one of them had cut the release and verified the tap.
//
// The mismatch clause is the whole value, so it is stated as an instruction
// rather than a fact: knowing the numbers differ is useless without knowing that
// restarting the DAEMON will not change it.
//
// Version strings alone cannot answer it: a local build made on a
// release tag stamps "v0.30.1" and any other "0.30.1", so the same release read
// as DIFFERS while two different off-tag builds read as matching. A proxy now
// declares its source revision as semver build metadata ("0.30.1+71e086a6c4f1",
// ".dirty" appended for a modified tree, ".dirty-unknown" when the build could
// not tell), and revisions decide whenever both sides have one, compared at
// either abbreviation and in either case. Without them the v-normalised versions are compared, and a
// match says the build itself is unverified.
func proxyVersionRow(proxy, daemonVersion string, daemon sourceRevision) string {
	if proxy == "" {
		return "unknown — no serve proxy declared one (a direct client, or a proxy older than this field)"
	}
	differs := proxyDiffersClause(proxy, daemonVersion)
	b := parseProxyBuild(proxy)
	if b.rev != "" && isRevision(strings.ToLower(daemon.revision)) {
		if !sameRevision(b.rev, daemon.revision) {
			return fmt.Sprintf("%s built from %s%s (this daemon: %s)", b.version, b.rev, differs, daemon.revision)
		}
		switch {
		case b.dirty || daemon.dirtyKnown && daemon.dirty:
			return b.version + " built from " + b.rev + " (same commit as this daemon, but a build from a modified tree, so uncommitted edits may still differ)"
		case b.dirtyUnknown || !daemon.dirtyKnown:
			return b.version + " built from " + b.rev + " (same commit as this daemon; whether either tree was modified is unknown, so uncommitted edits may still differ)"
		}
		return b.version + " built from " + b.rev + " (matches this daemon's build)"
	}
	if ProxyBuildDiffers(proxy, daemonVersion, "") {
		return proxy + differs
	}
	return proxy + " (same version as this daemon; build unverified, as one side carries no source revision)"
}

// proxyDiffersClause is the row's closing sentence for a proxy that differs from
// its daemon. A proxy on an older release line, not merely an older patch, is also
// told how to finish the upgrade (ProxyBehindAdvice): the release notes require
// every client to restart across a minor release, and an old serve lacks what the
// daemon's fixes depend on.
func proxyDiffersClause(proxy, daemonVersion string) string {
	const base = " — DIFFERS from this daemon. A proxy-side change is not live in this " +
		"session until `plumb serve` restarts, which a daemon restart does not do"
	if order, ok := CompareReleaseLines(parseProxyBuild(proxy).version, daemonVersion); ok && order < 0 {
		return base + "; " + ProxyBehindAdvice + "."
	}
	return base + "."
}

// WithLSPStatusFor wires an accessor returning the live language-server state
// of the CALLER: on a connection shared by several conversations, the server of
// the project the call in ctx is pinned to, not the connection's primary. There
// is deliberately no ctx-less form: one wired to the connection's accessors told
// every caller the connection's language, warm-up state, diagnostics mode and
// routed languages, whatever project it was pinned to. Nil-safe: when unset,
// daemon_info omits the lsp row. Returns the receiver for chaining.
func (t *daemonInfo) WithLSPStatusFor(fn func(ctx context.Context) LSPStatus) *daemonInfo {
	t.lspStatus = fn
	return t
}

// WithPurpose wires an accessor returning this session's human-readable purpose
// tag ("" when unset). Nil-safe: when unset or returning empty, daemon_info omits
// the purpose line. Returns the receiver for chaining.
func (t *daemonInfo) WithPurpose(fn func() string) *daemonInfo {
	t.purpose = fn
	return t
}

// WithConfigStatus wires a provider for live config-store state (generation,
// last reload, restart-needed). Nil-safe: when unset, daemon_info omits those
// lines. Returns the receiver for chaining.
func (t *daemonInfo) WithConfigStatus(fn func() ConfigStatus) *daemonInfo {
	t.configStatus = fn
	return t
}

// WithToolProfile wires an accessor returning the connection's resolved tool
// profile ("lean"/"full"/"all"), the number of tools hidden from tools/list under
// it, and the stable kebab-case resolution reason (see resolveToolProfile).
// Nil-safe: when unset, daemon_info omits the tool profile line entirely.
// Returns the receiver for chaining.
func (t *daemonInfo) WithToolProfile(fn func() (profile string, hidden int, reason string)) *daemonInfo {
	t.toolProfile = fn
	return t
}

// WithPinProvenance wires an accessor returning this connection's current
// workspace-pin provenance. Nil-safe: when unset, or when the returned value
// is the zero PinProvenance, daemon_info omits the provenance line. Returns
// the receiver for chaining.
func (t *daemonInfo) WithPinProvenance(fn func() PinProvenance) *daemonInfo {
	if fn == nil {
		t.pinProvenance = nil
		return t
	}
	t.pinProvenance = func(context.Context) PinProvenance { return fn() }
	return t
}

// WithPinProvenanceFor is WithPinProvenance for an accessor that resolves the
// pin of the CALLER: on a connection shared by several logical agents the pin
// that resolved this call is the agent's own shard, not the connection's, and
// reporting the connection's one told an agent that had re-pinned itself that
// its pin was set by someone else, at another time, from elsewhere (#529).
// Nil-safe, like WithPinProvenance. Returns the receiver for chaining.
func (t *daemonInfo) WithPinProvenanceFor(fn func(ctx context.Context) PinProvenance) *daemonInfo {
	t.pinProvenance = fn
	return t
}

// WithProtocol wires an accessor returning this connection's initialize-time
// protocol negotiation snapshot. Nil-safe: when unset, or when the returned
// value has no answered revision, daemon_info omits the protocol lines.
// Returns the receiver for chaining.
func (t *daemonInfo) WithProtocol(fn func() ProtocolStatus) *daemonInfo {
	t.protocol = fn
	return t
}

// WithDaemonCensus wires an accessor returning how many plumb daemons are
// running for this account, and whether that is the one it should have — the
// line that turns "one daemon per user" from a rule nobody checks into a fact
// every client sees. Nil or empty means nobody could count, and the
// row then says so rather than going quiet. Returns the receiver for chaining.
func (t *daemonInfo) WithDaemonCensus(fn func() string) *daemonInfo {
	t.daemonCensus = fn
	return t
}

// WithLSPPool wires the daemon-wide language-server pool's one-line budget
// summary (active and hibernated servers against the advisory target, any
// language over its max_workspaces). Per-entry detail is
// `plumb debug lsp`.
func (t *daemonInfo) WithLSPPool(fn func() string) *daemonInfo {
	t.lspPool = fn
	return t
}

// NewDaemonInfo creates a tool that exposes session and daemon metadata.
// sessID and sessName identify the current MCP connection; daemonVersion and
// startedAt describe the daemon process itself.
func NewDaemonInfo(sessID, sessName, daemonVersion string, startedAt time.Time) *daemonInfo {
	return NewDaemonInfoFunc(func() string { return sessID }, func() string { return sessName }, daemonVersion, startedAt)
}

// NewDaemonInfoFunc creates a daemon_info tool whose session name can change
// during the session.
func NewDaemonInfoFunc(sessID func() string, name func() string, daemonVersion string, startedAt time.Time) *daemonInfo {
	return &daemonInfo{
		sessID:        sessID,
		name:          name,
		daemonVersion: daemonVersion,
		// Round(0) strips any monotonic clock reading so the uptime diff
		// uses wall-clock semantics and spans system suspend (the daemon
		// already strips it at capture; this keeps the tool correct for
		// any other caller).
		startedAt: startedAt.Round(0),
	}
}

func (t *daemonInfo) Name() string { return "daemon_info" }

func (t *daemonInfo) Description() string {
	return "Metadata about this session and the daemon: session name and ID, daemon version and build commit, the serve proxy's own version (a separate binary that a daemon restart does not update, so check it before assuming a proxy-side fix is live), Go runtime, OS, uptime, how many plumb daemons are running for this user (the account is meant to have exactly one, and the row names the remedy when it has more), the negotiated MCP protocol revision, config-store state (generation, last reload, restart needed), workspace-pin provenance, and this session's call count and slowest calls."
}

func (t *daemonInfo) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)
}

// formatUptime renders a daemon uptime as "Nh Nm", "Nm Ns", or "Ns"
// depending on magnitude. A negative duration is clamped to zero: uptime is now
// wall-clock (the monotonic reading is stripped so it spans suspend), which
// means a backwards clock step — an NTP correction — can put startedAt in the
// future, and "-3m -20s" is worse than "0s".
func formatUptime(up time.Duration) string {
	if up < 0 {
		up = 0
	}
	h := int(up.Hours())
	m := int(up.Minutes()) % 60
	s := int(up.Seconds()) % 60
	switch {
	case h > 0:
		return fmt.Sprintf("%dh %dm", h, m)
	case m > 0:
		return fmt.Sprintf("%dm %ds", m, s)
	default:
		return fmt.Sprintf("%ds", s)
	}
}

func (t *daemonInfo) Execute(ctx context.Context, _ json.RawMessage) (string, error) {
	// The go runtime and os/arch rows are the two facts the retired `version`
	// tool reported that daemon_info lacked; they are unconditional so a bug
	// report can be filed from this one call. The source commit joins that set
	// for the same reason — a version string alone cannot say which commit the
	// running daemon was built from — and is likewise unconditional, so an
	// unstamped build says "unknown" out loud instead of omitting the row.
	out := fmt.Sprintf(
		"session name:   %s\nsession id:     %s\ndaemon version: %s\nproxy version:  %s\nsource commit:  %s\ngo runtime:     %s\nos/arch:        %s/%s\nstarted at:     %s\nuptime:         %s",
		t.name(),
		t.sessID(),
		t.daemonVersion,
		proxyVersionRow(t.proxyVersionOrEmpty(), t.daemonVersion, t.sourceRev),
		t.sourceRev,
		runtime.Version(),
		runtime.GOOS,
		runtime.GOARCH,
		t.startedAt.Format(time.RFC3339),
		formatUptime(time.Since(t.startedAt)),
	)
	if t.daemonCensus != nil {
		if row := t.daemonCensus(); row != "" {
			out += "\ndaemons for this user: " + row
		}
	}
	if t.pinProvenance != nil {
		if prov := t.pinProvenance(ctx).String(); prov != "" {
			out += "\n" + prov
		}
	}
	if t.purpose != nil {
		if p := t.purpose(); p != "" {
			out += "\npurpose:        " + p
		}
	}
	if t.protocol != nil {
		if ps := t.protocol(); ps.Answered != "" {
			row := ps.Answered
			if ps.Offered != "" && ps.Offered != ps.Answered {
				row += " (client offered " + ps.Offered + ")"
			}
			out += "\nprotocol:       " + row
			if len(ps.Capabilities) > 0 {
				out += "\nclient caps:    " + strings.Join(ps.Capabilities, ", ")
			}
		}
	}
	out += t.binaryOnDiskRow()
	out += t.serverRows(ctx)
	out += formatSessionLatency(t.sessID())
	return out, nil
}

// serverRows renders the optional language-server, config and tool-profile
// rows, each present only when its accessor is wired.
func (t *daemonInfo) serverRows(ctx context.Context) string {
	var out string
	if t.lspStatus != nil {
		out += "\nlsp:            " + formatLSPStatusRow(t.lspStatus(ctx))
	}
	if t.lspPool != nil {
		if row := t.lspPool(); row != "" {
			out += "\nlsp pool:       " + row
		}
	}
	if t.configStatus != nil {
		out += t.configStatusRows()
	}
	if t.toolProfile != nil {
		out += t.profileRow()
	}
	return out
}

// configStatusRows renders the live config-store rows, which is a block of its
// own so Execute stays inside the repository's complexity budget.
func (t *daemonInfo) configStatusRows() string {
	cs := t.configStatus()
	restart := "no"
	if cs.RestartNeeded {
		restart = "yes — restart the daemon for the pending change to take effect"
	}
	return fmt.Sprintf(
		// "config" in the label: this row is the config store's alone, and
		// read bare it was taken for "the daemon runs the installed code"
		// — that is the binary row's question.
		"\nconfig generation: %d\nconfig reloaded:   %s\nconfig restart needed: %s",
		cs.Generation,
		cs.LastReloaded.Format(time.RFC3339),
		restart,
	)
}

// profileRow renders the tool-profile row, including how many tools the
// profile leaves out of tools/list.
func (t *daemonInfo) profileRow() string {
	profile, hidden, reason := t.toolProfile()
	out := fmt.Sprintf("\nTool profile: %s (reason: %s)", profile, reason)
	if hidden > 0 {
		out += fmt.Sprintf(", %d tools hidden", hidden)
	}
	return out
}

// formatLSPStatusRow renders the language-server row: the primary's three-state
// status (ready, warming with elapsed time when known, or none attached) plus
// the set of languages routing has actually served this session. On the ready
// row a non-default diagnostics mode (anything but push) is appended, so a
// default push setup stays quiet.
func formatLSPStatusRow(s LSPStatus) string {
	return primaryLSPRow(s) + routedSuffix(s.Routed)
}

// primaryLSPRow renders the primary language server's own state. "none attached"
// is qualified as "(primary)" when something IS routed, so the row never reads as
// "no language server is serving you" while one is.
func primaryLSPRow(s LSPStatus) string {
	if s.Unattributed {
		return "unknown (this call carries no agent identity)"
	}
	if s.Language == "" || s.Language == "none" {
		if len(s.Routed) > 0 {
			return "none attached (primary)"
		}
		return "none attached"
	}
	if !s.Warming {
		if s.DiagnosticsMode != "" && s.DiagnosticsMode != "push" {
			return fmt.Sprintf("ready (%s, diagnostics: %s)", s.Language, s.DiagnosticsMode)
		}
		return fmt.Sprintf("ready (%s)", s.Language)
	}
	if d := roundLSPElapsed(s.Elapsed); d > 0 {
		return fmt.Sprintf("warming (%s, ~%s elapsed)", s.Language, d)
	}
	return fmt.Sprintf("warming (%s)", s.Language)
}

// routedSuffix names the languages serving this session through per-file routing,
// appended to whatever the primary row says. Empty (the common case) leaves every
// row byte-identical to the pre-routed-facet output.
func routedSuffix(routed []string) string {
	if len(routed) == 0 {
		return ""
	}
	return "; routed: " + strings.Join(routed, ", ")
}

// roundLSPElapsed rounds a warm-up duration for display: 100 ms precision under
// a second, whole seconds beyond. Local because the cli package's equivalent
// helper is unexported.
func roundLSPElapsed(d time.Duration) time.Duration {
	if d < time.Second {
		return d.Round(100 * time.Millisecond)
	}
	return d.Round(time.Second)
}

// sessionLatencyTimeout caps how long daemon_info will wait for its optional
// stats lookup. Beyond this, daemon_info returns core daemon metadata plus the
// timeout sentinel rather than blocking the MCP response.
const sessionLatencyTimeout = 250 * time.Millisecond

const sessionLatencyTimeoutMsg = "\nstats:          unavailable (stats DB query timed out)"

// formatSessionLatency renders this session's call count and slowest calls from
// the global stats DB, scoped by session id (the session_id column equals the
// value daemon_info holds, so the filter is exact). Returns "" when stats are
// unavailable or this session has no recorded calls yet (e.g. daemon_info is the
// first call of the session).
func formatSessionLatency(sessID string) string {
	return runWithTimeout(
		func() string { return formatSessionLatencySync(sessID) },
		sessionLatencyTimeout, sessionLatencyTimeoutMsg,
	)
}

// runWithTimeout invokes fn on a goroutine and returns either its result or
// timeoutMsg if fn does not return within timeout. The send channel is buffered
// so the producer never leaks on the timeout path.
func runWithTimeout(fn func() string, timeout time.Duration, timeoutMsg string) string {
	done := make(chan string, 1)
	go func() { done <- fn() }()
	select {
	case out := <-done:
		return out
	case <-time.After(timeout):
		return timeoutMsg
	}
}

func formatSessionLatencySync(sessID string) string {
	if sessID == "" {
		return ""
	}
	db, err := stats.SharedReadOnly()
	if err != nil || db == nil {
		return ""
	}
	filter := stats.Filter{SessionID: sessID}
	summary, err := db.Summary(filter)
	if err != nil || len(summary) == 0 {
		return ""
	}
	var calls int64
	for _, s := range summary {
		calls += s.Calls
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "\n\nthis session:   %d tool call(s)", calls)
	if slow, err := db.Slowest(5, filter); err == nil && len(slow) > 0 {
		sb.WriteString("\nslowest calls:")
		now := time.Now()
		for _, c := range slow {
			fmt.Fprintf(&sb, "\n  %-18s %5dms  (%s ago)", c.Tool, c.DurationMs, humaniseAge(now.Sub(c.CalledAt)))
		}
	}
	return sb.String()
}

// humaniseAge renders a duration as a compact age string (e.g. "5s", "3m", "2h").
func humaniseAge(d time.Duration) string {
	switch {
	case d >= time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	case d >= time.Minute:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
}
