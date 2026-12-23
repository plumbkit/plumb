package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/plumbkit/plumb/internal/clientcaps"
	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/memory"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/textfmt"
	"github.com/plumbkit/plumb/internal/tools"
)

// hintAllowedTools is the small set of path-bearing tools whose responses are
// enriched with a relevant-memory hint. read_file dominates call volume, so the
// per-connection cache keeps the lookup cheap.
var hintAllowedTools = map[string]bool{
	"read_file": true, "edit_file": true, "write_file": true,
	"read_symbol": true, "file_outline": true,
}

const hintCacheTTL = 10 * time.Second

// memoryHintCache caches the workspace's memory list (frontmatter only) so the
// hot read_file path does not re-read every memory's frontmatter on each call.
// It refreshes when the memories directory's mtime changes or the TTL elapses.
//
// Concurrency: safe for concurrent use.
type memoryHintCache struct {
	mu      sync.Mutex
	ws      string
	mems    []memory.Memory
	builtAt time.Time
	sig     int64
}

func (c *memoryHintCache) memories(ws string) []memory.Memory {
	c.mu.Lock()
	defer c.mu.Unlock()
	sig := memoriesDirSig(ws)
	if c.ws == ws && c.sig == sig && time.Since(c.builtAt) < hintCacheTTL {
		return c.mems
	}
	mems, _ := memory.List(ws) // reads frontmatter only, never bodies
	c.ws, c.mems, c.builtAt, c.sig = ws, mems, time.Now(), sig
	return c.mems
}

func memoriesDirSig(ws string) int64 {
	st, err := os.Stat(memory.Dir(ws))
	if err != nil {
		return 0
	}
	return st.ModTime().UnixNano()
}

// mailboxSilentTools are the tools that must never carry a piggybacked message
// block, because each already surfaces the same messages itself and appending
// the bodies underneath would show them twice in one response: check_messages
// claims and renders, session_start renders its own "## Messages" section, and
// workspace_sessions lists the unread ones.
//
// The two claiming tools are also the only ones that DO deliver. The block
// appended everywhere else previews without claiming, so this list is no longer
// protecting a watermark from being spent twice — only a response from saying
// the same thing twice.
//
// leave_note is deliberately NOT here, despite being the other half of the
// mailbox. It surfaces nothing — it holds no Inbox, claims no row and calls no
// RenderMessages — so it cannot double-deliver, and while it was silent a reply
// waiting for the sender was skipped on exactly the call an exchange most often
// makes next: sending on to the next peer. In a fan-out that repeats
// indefinitely, and the reply is never rendered at all.
//
// Enriching it is only safe because the delivery predicate excludes the author:
// see notAuthoredBy in internal/collab/mailbox.go. Without that, a session that
// wrote a to:"next" note claimed it back on its very next tool call — and
// appending messages to leave_note would have made that call the send itself,
// handing an agent its own message inside the receipt for it.
var mailboxSilentTools = map[string]bool{
	"check_messages": true, "session_start": true, "workspace_sessions": true,
}

// enrichToolOutput appends plumb's advisory blocks to a successful tool result.
//
// Two tiers, deliberately gated differently. Messages addressed to this session
// are appended to EVERY tool's output: a message is about the agent, not about
// the file it happens to be touching, so an agent working only through git or
// run_task must still receive it. The path-derived hints stay restricted to the
// small set of path-bearing tools, where a target file exists to match against.
//
// Cheap and non-blocking, as required of an EnrichToolOutput hook: the message
// check short-circuits on an in-process generation counter and touches the
// database only when a peer has actually written something (see conn_chat.go).
//
// A tool whose result is budgeted (tools.AppendRoom: context_for_task promises that
// max_bytes bounds the whole response) gets at most that much appended in all; every
// other tool is untouched. The room is spent in order, hints and notice first, and
// the message block gets what is left (see messageHintWithin).
func (s *connSession) enrichToolOutput(ctx context.Context, name string, args json.RawMessage, text string) string {
	// First, before anything is appended: a result over the client's own limit
	// would be saved to a file the agent can only open outside plumb.
	text = tools.ChangeSetNote(func() tools.ChangeSetCaller { return s.changeSetCaller(ctx) }, name) + s.fitClientResultLimit(name, text)
	room := unboundedRoom
	if r, bounded := tools.AppendRoom(name); bounded {
		room = r
	}
	// The ordering below was load-bearing while this path claimed: claiming marked
	// a row delivered for good, runHookSafely discards this entire string if
	// anything here panics, and a panic after the claim therefore destroyed a
	// message. Running the read-only hints first, with no defer (a deferred call
	// runs DURING unwinding, which is the same bug), kept that window shut.
	//
	// The preview claims nothing, so the worst a panic here now costs is one
	// repeated preview — the note is still in the store and check_messages still
	// delivers it. The order is kept anyway: it costs nothing, and it is the shape
	// to restore if anything on this path ever mutates again.
	//
	// Extracting the hints is what lets the message block sit after their early
	// returns, so it still rides on EVERY tool call rather than only the
	// path-bearing ones the hints are restricted to.
	text += fitRoom(s.pathHints(ctx, name, args), &room)
	// Errors an earlier unconfirmed write left behind. Only where the
	// result is unbounded: the sweep settles what it names, so a trailer clamped
	// to a bounded result's reserve would lose it; those entries wait for the
	// next call instead.
	if room < 0 && s.sessionInv != nil {
		var shown func(string) bool
		if name == "diagnostics" { // it has just shown the agent those files' state
			shown = tools.DiagnosticsCallShows(ctx, args, s.workspaceFor, s.pinContested)
		}
		text += tools.LateDiagnosticsNote(ctx, s.owedDiagFor(ctx), s.sessionInv, shown)
	}
	// A collaboration-policy change reaches the agent on its next
	// result — including session_start, which the mailbox block below skips.
	// Read-and-clear is safe here: it sits between the read-only hints (a panic
	// there never reaches it) and message delivery (whose panic path discards
	// the whole string, notice included — advisory, so loss there is accepted).
	// The notice is about the CONNECTION's project, so only a caller working there
	// reads (and so clears) it.
	if s.callerOnConnectionRoot(ctx) {
		if notice := s.collabPolicyNotice(); notice != "" {
			text += fitRoom("\n\n"+notice, &room)
		}
	}
	if !mailboxSilentTools[name] {
		text += s.messageHintWithin(ctx, room)
	}
	return text
}

// fitClientResultLimit cuts text to the connected client's result limit, if
// one is known (clientcaps.MaxResultTokens), and logs each cut so the rate can
// be measured from the daemon log.
func (s *connSession) fitClientResultLimit(name, text string) string {
	caps := clientcaps.Lookup(s.view().clientName)
	if caps.MaxResultTokens <= 0 {
		return text
	}
	fitted, cut := tools.FitResultBudget(name, text, caps.Name, caps.MaxResultTokens)
	if cut {
		slog.Info("tool result cut to the client's result limit", "tool", name, "client", caps.Name, "bytes", len(text), "kept", len(fitted))
	}
	return fitted
}

// fitRoom clamps block to the room left (unboundedRoom for no limit) and spends it.
func fitRoom(block string, room *int) string {
	switch {
	case *room < 0:
		return block
	case *room == 0:
		return ""
	}
	block = textfmt.ClampBytes(block, *room)
	*room -= len(block)
	return block
}

// Deliberately NOT gated on the size of the result, though it looks like it
// should be. A size guard skipping the block on oversized results was tried here
// and reverted. Three reasons, in order of how badly the guard failed on them
// — and note that the burial risk they weigh against is now mostly moot, since a
// block buried in a 200 KiB read costs an early look, not the message: it stays
// claimable, and check_messages still has it.
//
// 1. The correlation runs the WRONG WAY for the message that matters most. This
//    append is the fast path for "stop what you are doing" — it reaches a peer on
//    its next tool call, with no round trip and nothing for the peer to remember
//    to do. But a large result means the agent is deep in heavy work, which is
//    exactly when someone wants to interrupt it. A size guard therefore suppresses
//    delivery precisely for the class of message that cannot wait.
//
// 2. No client is REQUIRED to call check_messages, and nothing makes it do so on
//    any schedule. Appending to whatever the agent was already doing is what makes
//    the mailbox arrive at all; every deferral leans on a fallback that may never
//    come.
//
// 3. It trades a mechanism with a good operational record against a burial risk
//    nobody has observed.
//
// If burial is ever seen in practice, fix it where it happens — make the block
// harder to skim past, or exclude the single pathological payload — never by
// making it conditional.
//
// The general form of that rule is what the preview settles for good: a client
// deciding not to show this block is not plumb's to detect, so plumb stopped
// betting a message on it rather than trying to guess when the bet is safe.

// pathHints returns the three path-derived advisory blocks, or "" when this tool
// carries no usable path. Each is self-gated on its own config: the
// relevant-memory hint ([memory] inject_hints), the phase-1 peer-activity hint
// ([collab] peer_awareness, an observed fact), and the phase-2 peer-intent hint
// ([collab] intents, an unverified claim). All are read-only and byte-budgeted.
//
// Only for a caller working in the CONNECTION's project. The three read that
// project's memories, peer writes and collab.db under its [memory] and [collab]
// snapshots; for an agent pinned elsewhere they matched its relative path
// against another project's memories and intents and appended them to its
// result. Such a caller gets no path hints rather than another project's.
func (s *connSession) pathHints(ctx context.Context, name string, args json.RawMessage) string {
	if !hintAllowedTools[name] {
		return ""
	}
	ws := s.view().acquiredRoot
	if ws == "" || !s.callerOnConnectionRoot(ctx) {
		return ""
	}
	return s.memoryHint(ctx, name, args, ws) + s.peerHint(args, ws) + s.intentHint(ctx, args, ws)
}

// memoryHint returns the relevant-memory "[Hint: …]" block for the tool's target
// path, or "" when memory-hint injection is off, no path applies, or nothing
// matches. Extracted from enrichToolOutput so the peer-activity hint can be
// gated independently of [memory] inject_hints. Candidates are relevance-
// filtered by tool and target class before matching (hintEligibleMemories),
// and generated survivors are labelled at render time (labelGeneratedHints).
func (s *connSession) memoryHint(ctx context.Context, name string, args json.RawMessage, ws string) string {
	mcfg := s.memoryConfig()
	if !mcfg.InjectHints {
		return ""
	}
	rel := hintRelPath(ws, args)
	if rel == "" {
		return ""
	}
	var syms map[string]bool
	if name == "edit_file" || name == "write_file" {
		syms = s.editedFileSymbols(ctx, ws, rel)
	}
	class := hintClassFor(rel)
	mems := hintEligibleMemories(s.hintCache.memories(ws), name, class)
	names := s.unseenHints(matchingMemoryNames(mems, rel, syms), hintMaxHints(mcfg))
	if len(names) == 0 {
		return ""
	}
	return hintBlock(labelGeneratedHints(names, mems), hintEffectiveBudget(mcfg.HintBudgetBytes, class))
}

// hintClass buckets a hint target file by the kind of content it holds, so the
// hint filter can be stricter where auto-generated memories are usually noise.
type hintClass int

const (
	hintClassSource hintClass = iota // code and everything unclassified: full budget, read-skip only
	hintClassProse                   // .md/.txt/.rst: episodic skipped for any tool, half budget
	hintClassConfig                  // .json/.toml/.yaml/.yml/.lock: user-authored memories only
)

// hintClassFor classifies the workspace-relative target path by extension.
// Prose and config/data files attract path-glob matches from episodic session
// summaries (a prior session that wrote the file seeded its paths: globs) that
// carry no task relevance, so they get stricter filtering and — for prose — a
// smaller byte budget.
func hintClassFor(rel string) hintClass {
	switch strings.ToLower(filepath.Ext(rel)) {
	case ".md", ".txt", ".rst":
		return hintClassProse
	case ".json", ".toml", ".yaml", ".yml", ".lock":
		return hintClassConfig
	default:
		return hintClassSource
	}
}

// hintEligibleMemories filters mems down to those worth hinting for this tool
// and target class. Episodic session summaries are skipped on read_file (pure
// reads gain nothing from a past session's activity log) but kept for the
// mutation tools, where prior-session context can matter when editing; on a
// prose target they are skipped for every tool, and on a config/data target
// only user-authored memories survive.
func hintEligibleMemories(mems []memory.Memory, tool string, class hintClass) []memory.Memory {
	var out []memory.Memory
	for _, m := range mems {
		if hintEligible(m, tool, class) {
			out = append(out, m)
		}
	}
	return out
}

func hintEligible(m memory.Memory, tool string, class hintClass) bool {
	switch class {
	case hintClassConfig:
		return m.UserAuthored()
	case hintClassProse:
		return !m.Episodic()
	default:
		return tool != "read_file" || !m.Episodic()
	}
}

// hintEffectiveBudget returns the per-call byte budget for the hint block. The
// configured [memory] hint_budget_bytes is untouched — a prose target simply
// earns half of it, since hints beside prose reads are the noisiest case.
// budget <= 0 means unbounded and stays unbounded.
func hintEffectiveBudget(budget int, class hintClass) int {
	if class != hintClassProse || budget <= 0 {
		return budget
	}
	if half := budget / 2; half > 0 {
		return half
	}
	return budget
}

// labelGeneratedHints prefixes each generated (non-user-authored) memory name
// with "(generated) " so agents can deprioritise it at a glance. Labelling
// happens at render time only — suppression tracking and matching stay on the
// raw names — and the label counts against the byte budget like any other text.
func labelGeneratedHints(names []string, mems []memory.Memory) []string {
	gen := make(map[string]bool, len(mems))
	for _, m := range mems {
		if !m.UserAuthored() {
			gen[m.Name] = true
		}
	}
	out := make([]string, len(names))
	for i, n := range names {
		if gen[n] {
			out[i] = "(generated) " + n
		} else {
			out[i] = n
		}
	}
	return out
}

// unseenHints filters names down to those not yet hinted this session, caps
// the result at limit, and records only the survivors as seen. Suppression runs
// BEFORE the cap so an already-hinted memory frees its slot for the next
// unseen match instead of permanently blocking everything ranked below it.
// Clearing happens on re-pin (clearHintSeen), so a new project starts fresh.
func (s *connSession) unseenHints(names []string, limit int) []string {
	s.hintSeenMu.Lock()
	defer s.hintSeenMu.Unlock()
	if s.hintSeen == nil {
		s.hintSeen = make(map[string]bool)
	}
	var out []string
	for _, n := range names {
		if s.hintSeen[n] {
			continue
		}
		s.hintSeen[n] = true
		out = append(out, n)
		if len(out) == limit {
			break
		}
	}
	return out
}

// clearHintSeen resets the once-per-session hint suppression; called on
// re-pin so memories of the new project hint normally. The message-generation
// cache is reset alongside it: the new project has a different collab.db, and
// the previous project's counters say nothing about what is waiting there.
func (s *connSession) clearHintSeen() {
	s.hintSeenMu.Lock()
	s.hintSeen = nil
	s.hintSeenMu.Unlock()
	if s.chatWatch != nil {
		s.chatWatch.reset()
	}
}

// editedFileSymbols returns the symbol names the topology index records in
// the edited file. Only consulted for mutation tools — read_file dominates
// call volume and stays path-glob-only; one indexed query per edit is cheap.
func (s *connSession) editedFileSymbols(ctx context.Context, ws, rel string) map[string]bool {
	store := s.topologyStoreFor(ctx)
	if store == nil {
		return nil
	}
	nodes, err := store.SymbolsInFile(ctx, filepath.Join(ws, rel))
	if err != nil || len(nodes) == 0 {
		return nil
	}
	set := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		set[n.Name] = true
	}
	return set
}

// matchingMemoryNames returns every memory name whose paths globs match rel,
// or whose provenance source_symbols intersect syms (nil syms skips the
// symbol pass), user-authored first. The hint cap is applied by unseenHints
// AFTER suppression filtering — capping here would let seen memories
// permanently block unseen ones ranked below them. User-authored memories
// always come before generated ones — every idle session can mint an
// episodic-* memory attached to the same hot files, and those must never
// crowd a hand-written note out of the capped hint block.
func matchingMemoryNames(mems []memory.Memory, rel string, syms map[string]bool) []string {
	var user, generated []string
	for _, m := range mems {
		if !m.MatchesPath(rel) && !referencesAnySymbol(m, syms) {
			continue
		}
		if m.UserAuthored() {
			user = append(user, m.Name)
		} else {
			generated = append(generated, m.Name)
		}
	}
	return append(user, generated...)
}

// referencesAnySymbol reports whether any of m's provenance source_symbols is
// in syms — comparing both the stored form and its base segment, because
// symbol-query args (the provenance source) may use the dotted
// ReceiverType.MethodName form while topology node names are bare.
func referencesAnySymbol(m memory.Memory, syms map[string]bool) bool {
	for _, sym := range m.SourceSymbols {
		if syms[sym] || syms[memory.SymbolBase(sym)] {
			return true
		}
	}
	return false
}

// hintRelPath extracts the tool's target file path (file_path / path / uri) and
// returns it relative to ws, or "" when there is no in-workspace path argument.
func hintRelPath(ws string, args json.RawMessage) string {
	var m map[string]any
	if json.Unmarshal(args, &m) != nil {
		return ""
	}
	var raw string
	for _, key := range []string{"file_path", "path", "uri"} {
		if v, ok := m[key].(string); ok && v != "" {
			raw = v
			break
		}
	}
	if raw == "" {
		return ""
	}
	abs := paths.URIToPath(raw)
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(ws, abs)
	}
	// Via WorkspaceRel, not filepath.Rel: ws is the canonical root while abs is
	// whatever spelling the agent named, and a lexical compare of those two drops
	// every hint in a project reachable two ways (issue #263).
	rel, ok := paths.WorkspaceRel(ws, abs)
	if !ok {
		return ""
	}
	return rel
}

func hintMaxHints(m config.MemoryConfig) int {
	if m.MaxHints > 0 {
		return m.MaxHints
	}
	return 3
}

func hintBlock(names []string, budget int) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = "'" + n + "'"
	}
	noun := "memory"
	if len(names) > 1 {
		noun = "memories"
	}
	block := fmt.Sprintf("\n\n[Hint: relevant %s attached to this path: %s — call read_memory to view.]",
		noun, strings.Join(quoted, ", "))
	return textfmt.ClampBytes(block, budget)
}
