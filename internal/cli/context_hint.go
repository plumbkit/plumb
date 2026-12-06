package cli

// context_hint.go — the daemon half of plumb's advisory context hints (PLAN-462
// Slice B): the `context-hint` control command a lifecycle hook asks, and the
// service that answers it.
//
// A hint is a few lines of selectors, locations and provenance that a hook can
// put in front of an agent at the moment it is most likely to need them — after
// it names a file in its prompt, after a compaction, when a subagent starts. It
// is never source, documentation, memory or mail text, and asking for one never
// records a read: this service is built with no read tracker in reach, and
// neither is the collector it asks (tools.ContextHinter). The only thing it
// persists is the bounded observation ledger (internal/contexthints), which is
// also where the per-turn and per-agent byte allowances live, so that neither a
// compaction, an eviction nor a daemon restart can mint a fresh one.
//
// Every failure is silent to the agent and visible in the ledger: off, no live
// identity, no collector, nothing to say, over budget, or an error all answer
// with no text.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/plumbkit/plumb/internal/contexthints"
	"github.com/plumbkit/plumb/internal/tools"
)

const (
	ctrlContextHintCommand = "context-hint "
	// contextHintBudget is the whole daemon-side answer, inside the hook's own
	// 5 s timeout: a cold index or a slow collector costs the agent nothing.
	contextHintBudget = 300 * time.Millisecond
	// The gate-file allowances (PLAN-462 §Phase 3b).
	contextHintPerTurn  = 1024
	contextHintPerAgent = 8192
	// maxContextHintSelectors caps what one prompt may nominate. The adapter caps
	// first; the daemon caps again, because the control socket is the boundary.
	maxContextHintSelectors = 8
	maxContextHintRequest   = 8 << 10
	maxContextHintStates    = 1024
	maxHintField            = 200
)

// contextHintRequest is what a host adapter sends. Selectors are explicit
// tokens the adapter lifted from the prompt — the prompt itself never leaves
// the hook process.
type contextHintRequest struct {
	Host        string `json:"host"`
	HostVersion string `json:"host_version,omitempty"`
	Event       string `json:"event"`
	Source      string `json:"source,omitempty"`
	SessionID   string `json:"session_id"`
	// NamespaceToken is the hook's PLUMB_NAMESPACE; namespace is the id the
	// daemon resolved it to (hooks_namespace.go).
	NamespaceToken string `json:"namespace_token,omitempty"`
	namespace      string
	AgentID        string   `json:"agent_id,omitempty"`
	TurnID         string   `json:"turn_id,omitempty"`
	Selectors      []string `json:"selectors,omitempty"`
	// TurnKind is turnKindNonHuman for a UserPromptSubmit that carried only
	// harness text (a task notification, a system reminder); "" otherwise. The
	// daemon records such a turn and hints nothing for it.
	TurnKind string `json:"turn_kind,omitempty"`
	// Workspace is the plumb workspace root the hook's working directory sits in
	// (the .plumb marker walk the hook already gates on). It is consulted only for
	// an identity no live connection knows yet, and only if the daemon already
	// serves that root (connRegistry.hintRootFor).
	Workspace string `json:"workspace,omitempty"`
	// Off and On carry PLUMB_CONTEXT_HINTS from the hook's environment, which a
	// user's shell export reaches and the daemon's may not. Either outranks the
	// daemon's own setting; Off outranks On.
	Off bool `json:"off,omitempty"`
	On  bool `json:"on,omitempty"`
}

// contextHintReply is the answer: an outcome, and the text to show, which is
// empty for every outcome but emitted.
type contextHintReply struct {
	Outcome contexthints.Outcome `json:"outcome"`
	Text    string               `json:"text,omitempty"`
}

// subagentRule is what a starting subagent is told when its parent has no
// validated seeds to pass on: how to get context, not what the context is.
const subagentRule = "Plumb: for context on files or symbols you already know, call context_for_task with them; use read_symbol for one body. Hints name code, never quote it.\n"

const hintHeader = "Plumb context hint (selectors only; pull bodies with context_for_task or read_symbol):\n"

// hintRoot is where a hint's caller works. Inherited marks a subagent that has
// made no call yet: the root is the one its first call will be seeded with.
// FromCWD marks a caller no connection knows yet (a session before its first
// plumb call): the root is the served workspace its hook runs in.
type hintRoot struct {
	Path      string
	Inherited bool
	FromCWD   bool
}

// inheritedRootNote labels a hint whose root a subagent has not used yet.
const inheritedRootNote = "root: inherited (child has made no call yet)\n"

// cwdRootNote labels a hint whose root came from the session's working
// directory, because the session has made no plumb call yet.
const cwdRootNote = "root: this session's working directory (no plumb call yet)\n"

// contextHintService answers context-hint. Every dependency is injected; there
// is deliberately no field through which it could reach a read tracker.
type contextHintService struct {
	hinter  tools.ContextHinter
	ledger  *contexthints.Store
	resolve func(external, workspace, namespace string) (hintRoot, bool)
	enabled func() bool
	holdout func() int // [context] holdout_percent, read live; nil holds nothing out
	now     func() time.Time
	limits  contexthints.Limits

	mu     sync.Mutex
	states map[string]*hintAgentState // agent key → state; at most maxContextHintStates, least recently used evicted
}

// hintAgentState is what the service remembers about one logical agent: its
// turn window and the seeds behind its last emitted hint. Losing it to eviction
// costs a resumed agent its seed memory and restarts its window count; it can
// never widen an allowance, which the ledger keys by window name.
type hintAgentState struct {
	seq      int    // the agent's current turn window, 0 before the first
	lastTurn string // the host turn id that opened seq, when the host has one
	seeds    []tools.ContextSeed
	used     time.Time
}

func newContextHintService(hinter tools.ContextHinter, ledger *contexthints.Store,
	resolve func(external, workspace, namespace string) (hintRoot, bool), enabled func() bool,
) *contextHintService {
	return &contextHintService{
		hinter: hinter, ledger: ledger, resolve: resolve, enabled: enabled, now: time.Now,
		limits: contexthints.Limits{PerTurn: contextHintPerTurn, PerAgent: contextHintPerAgent},
		states: map[string]*hintAgentState{},
	}
}

func hintAgentKey(namespace, sessionID, agentID string) string {
	return namespace + "\x00" + sessionID + "\x00" + agentID // per namespace: two may reuse an id
}

// hintExternal is the identity the daemon knows the caller by: the
// conversation, or `<conversation>/<agent>` for a subagent, as the Claude Code
// identity hook stamps it.
func hintExternal(sessionID, agentID string) string {
	if agentID == "" {
		return sessionID
	}
	return sessionID + "/" + agentID
}

// window returns the turn window this request is charged to, as one numbered
// sequence per agent whatever the host. A new window opens on a host turn id the
// agent has not seen (Codex), or on a UserPromptSubmit from a host with no turn
// ids (Claude Code). A request with no turn id — SessionStart, SubagentStart —
// counts toward the agent's current window, or window 1 before any turn, so a
// start and the first prompt share one allowance on every host. Stop is not
// used: it is skipped when a turn is interrupted.
func (c *contextHintService) window(req contextHintRequest) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.stateLocked(hintAgentKey(req.namespace, req.SessionID, req.AgentID))
	switch {
	case req.TurnID != "" && req.TurnID != st.lastTurn:
		st.seq++
		st.lastTurn = req.TurnID
	case req.TurnID == "" && req.Event == "UserPromptSubmit":
		st.seq++
	}
	return fmt.Sprintf("w:%d", max(st.seq, 1))
}

// stateLocked returns key's state, creating it and evicting the least recently
// used agent when the map is full. c.mu must be held.
func (c *contextHintService) stateLocked(key string) *hintAgentState {
	now := c.now()
	if st, ok := c.states[key]; ok {
		st.used = now
		return st
	}
	if len(c.states) >= maxContextHintStates {
		oldest := ""
		for k, st := range c.states {
			if oldest == "" || st.used.Before(c.states[oldest].used) {
				oldest = k
			}
		}
		delete(c.states, oldest)
	}
	st := &hintAgentState{used: now}
	c.states[key] = st
	return st
}

func (c *contextHintService) remember(key string, seeds []tools.ContextSeed) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stateLocked(key).seeds = seeds
}

func (c *contextHintService) recall(key string) []tools.ContextSeed {
	c.mu.Lock()
	defer c.mu.Unlock()
	st, ok := c.states[key]
	if !ok {
		return nil
	}
	st.used = c.now()
	return st.seeds
}

// serve answers one request and records it. It never returns an error: every
// failure is an outcome with no text.
func (c *contextHintService) serve(ctx context.Context, req contextHintRequest) contextHintReply {
	start := c.now()
	turn := c.window(req)
	d := c.decide(ctx, req, turn)
	outcome, detail, text, seeds := d.outcome, d.detail, d.text, d.seeds
	_ = c.ledger.Record(contexthints.Observation{
		At: start, Workspace: c.ledgerRoot(req), SessionID: req.SessionID, AgentID: req.AgentID,
		Host: req.Host, HostVersion: req.HostVersion, Event: req.Event, Source: req.Source,
		Seeds: seedStrings(seeds), Emitted: emittedIf(outcome, d.emitted), EmittedBytes: len(text), Duration: c.now().Sub(start),
		Outcome: outcome, Detail: detail,
	})
	return contextHintReply{Outcome: outcome, Text: text}
}

func (c *contextHintService) ledgerRoot(req contextHintRequest) string {
	if req.SessionID == "" || c.resolve == nil {
		return ""
	}
	root, _ := c.resolve(hintExternal(req.SessionID, req.AgentID), req.Workspace, req.namespace)
	return root.Path
}

// hintDecision is what one request came to. text is set only for a hint that is
// still to be charged (outcome unset) or was (outcome emitted); every other
// outcome is constructed without it, which is what keeps a refused or failed
// hint from reaching the agent — there is no later step that strips it.
type hintDecision struct {
	outcome contexthints.Outcome
	detail  string
	text    string
	seeds   []tools.ContextSeed
	emitted []string // the selectors the rendered text names
}

// emittedIf returns the named selectors only for a composed hint: one emitted,
// or withheld in its place (the holdout arm's would-be selectors are its
// baseline). A refused or failed one named nothing.
func emittedIf(o contexthints.Outcome, sels []string) []string {
	if !o.Composed() {
		return nil
	}
	return sels
}

func noopHint(detail string) hintDecision {
	return hintDecision{outcome: contexthints.OutcomeNoop, detail: detail}
}

func (c *contextHintService) decide(ctx context.Context, req contextHintRequest, turn string) hintDecision {
	root, refused := c.admit(req)
	if refused != "" {
		return noopHint(refused)
	}
	if req.Event == "UserPromptSubmit" && req.TurnKind == turnKindNonHuman {
		return noopHint("non-human-turn")
	}
	seeds, ruleOnly, detail := c.seedsFor(req, root.Path)
	d := c.compose(ctx, req, root, seeds, ruleOnly, detail)
	if root.FromCWD && d.detail == "" {
		d.detail = "cwd-root"
	}
	if d.text == "" {
		return d
	}
	return c.withhold(req, c.charge(req, turn, d))
}

// admit resolves the caller's root, or names why there is none to hint for.
func (c *contextHintService) admit(req contextHintRequest) (root hintRoot, refused string) {
	switch {
	case req.Off, !req.On && (c.enabled == nil || !c.enabled()):
		return hintRoot{}, "off"
	case req.SessionID == "":
		return hintRoot{}, "no-session"
	case c.resolve == nil:
		return hintRoot{}, "no-root"
	}
	root, ok := c.resolve(hintExternal(req.SessionID, req.AgentID), req.Workspace, req.namespace)
	if !ok || root.Path == "" {
		return hintRoot{}, "no-root"
	}
	return root, ""
}

// compose asks the collector and renders what it says. A subagent start that
// yields no line still gets the tool-choice rule.
func (c *contextHintService) compose(ctx context.Context, req contextHintRequest, root hintRoot,
	seeds []tools.ContextSeed, ruleOnly bool, detail string,
) hintDecision {
	switch {
	case len(seeds) == 0 && ruleOnly:
		return hintDecision{text: subagentRule, seeds: seeds}
	case len(seeds) == 0:
		return noopHint(detail)
	case c.hinter == nil:
		return noopHint("no-collector")
	}
	res, err := c.hinter.Hint(ctx, tools.HintRequest{
		Workspace: root.Path, Agent: hintExternal(req.SessionID, req.AgentID), Seeds: seeds,
		MaxBytes: c.limits.PerTurn, Deadline: c.now().Add(contextHintBudget),
	})
	if err != nil {
		return hintDecision{outcome: contexthints.OutcomeError, detail: "collector", seeds: seeds}
	}
	note := ""
	switch {
	case root.Inherited:
		note = inheritedRootNote
	case root.FromCWD:
		note = cwdRootNote
	}
	if text, shown := renderContextHint(res, c.limits.PerTurn, note); text != "" {
		return hintDecision{text: text, seeds: seeds, emitted: lineSelectors(res.Lines[:shown])}
	}
	if ruleOnly {
		return hintDecision{text: subagentRule, seeds: seeds}
	}
	return hintDecision{outcome: contexthints.OutcomeNoop, detail: "no-lines", seeds: seeds}
}

// charge spends the hint's bytes from the caller's allowances, and emits it only
// when both can take it.
func (c *contextHintService) charge(req contextHintRequest, turn string, d hintDecision) hintDecision {
	granted, err := c.ledger.Spend(namespacedID(req.namespace, req.SessionID), req.AgentID, turn, len(d.text), c.limits, c.now())
	switch {
	case err != nil:
		return hintDecision{outcome: contexthints.OutcomeError, detail: "ledger", seeds: d.seeds}
	case !granted:
		return hintDecision{outcome: contexthints.OutcomeThrottled, detail: "budget", seeds: d.seeds}
	}
	if len(d.seeds) > 0 {
		c.remember(hintAgentKey(req.namespace, req.SessionID, req.AgentID), d.seeds)
	}
	d.outcome = contexthints.OutcomeEmitted
	return d
}

// seedsFor picks the seeds an event may hint from. ruleOnly marks a subagent
// start, which gets the tool-choice rule even with nothing to name.
func (c *contextHintService) seedsFor(req contextHintRequest, root string) (seeds []tools.ContextSeed, ruleOnly bool, detail string) {
	switch req.Event {
	case "UserPromptSubmit":
		seeds = promptSeeds(root, req.Selectors)
		return seeds, false, "no-seeds"
	case "SessionStart":
		switch req.Source {
		case "resume", "compact":
			return revalidateSeeds(root, c.recall(hintAgentKey(req.namespace, req.SessionID, req.AgentID))), false, "no-seeds"
		}
		return nil, false, "startup"
	case "SubagentStart":
		// The parent's validated seeds, re-checked against the CHILD's own root:
		// a parent's path outside it is dropped, never inherited.
		return revalidateSeeds(root, c.recall(hintAgentKey(req.namespace, req.SessionID, ""))), true, ""
	}
	return nil, false, "event"
}

var hintSymbolRe = regexp.MustCompile(`^[A-Za-z_(*][A-Za-z0-9_.()*/\[\]]*$`)

// promptSeeds turns the selectors a prompt nominated into seeds the workspace
// can stand behind: a path that names an existing regular file inside root, or
// a symbol selector. Anything else — a path that escapes root, another root's
// absolute path, a missing file, prose — is dropped, not guessed at.
func promptSeeds(root string, selectors []string) []tools.ContextSeed {
	var out []tools.ContextSeed
	seen := map[tools.ContextSeed]bool{}
	for i, s := range selectors {
		if i == maxContextHintSelectors {
			break
		}
		s = strings.TrimSpace(s)
		if s == "" || len(s) > maxHintField || strings.ContainsFunc(s, unicode.IsSpace) {
			continue
		}
		seed, ok := pathSeed(root, s)
		if !ok && hintSymbolRe.MatchString(s) && !strings.Contains(s, "/") {
			seed, ok = tools.ContextSeed{Symbol: s}, true
		}
		if ok && !seen[seed] {
			seen[seed] = true
			out = append(out, seed)
		}
	}
	return out
}

// pathSeed resolves s as a workspace file: relative to root, or absolute inside
// it. The result is root-relative and names an existing regular file.
func pathSeed(root, s string) (tools.ContextSeed, bool) {
	p := filepath.FromSlash(s)
	if !filepath.IsAbs(p) {
		p = filepath.Join(root, p)
	}
	rel, err := filepath.Rel(root, filepath.Clean(p))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return tools.ContextSeed{}, false
	}
	info, err := os.Lstat(filepath.Join(root, rel))
	if err != nil || !info.Mode().IsRegular() {
		return tools.ContextSeed{}, false
	}
	return tools.ContextSeed{Path: filepath.ToSlash(rel)}, true
}

// revalidateSeeds keeps the seeds that still stand in root: paths that still
// name a regular file inside it, and symbol selectors (which the collector
// resolves against root itself).
func revalidateSeeds(root string, seeds []tools.ContextSeed) []tools.ContextSeed {
	var out []tools.ContextSeed
	for _, s := range seeds {
		if s.Path != "" {
			ps, ok := pathSeed(root, s.Path)
			if !ok {
				continue
			}
			s.Path = ps.Path
		}
		out = append(out, s)
	}
	return out
}

func seedStrings(seeds []tools.ContextSeed) []string {
	out := make([]string, 0, len(seeds))
	for _, s := range seeds {
		switch {
		case s.Path != "" && s.Symbol != "":
			out = append(out, s.Path+"::"+s.Symbol)
		case s.Path != "":
			out = append(out, s.Path)
		default:
			out = append(out, s.Symbol)
		}
	}
	return out
}

// hintField makes one value safe for a single hint line: no control
// characters, so a value can never start a line of its own, and bounded.
func hintField(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	if len(s) > maxHintField {
		// Cutting at a byte count can split a rune; drop the partial one.
		s = strings.ToValidUTF8(s[:maxHintField], "")
	}
	return s
}

// lineSelectors is what each hint line names: its selector, or its path when it
// has none.
func lineSelectors(lines []tools.HintLine) []string {
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		if s := hintField(l.Selector); s != "" {
			out = append(out, s)
		} else if p := hintField(l.Path); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// renderContextHint renders a hint within maxBytes, keeping only whole lines,
// and reports how many of res.Lines it showed (always a prefix). note, when
// set, is a fixed label line under the header. A hint with no line that fits
// renders as "": a bare header names nothing.
func renderContextHint(res tools.HintResult, maxBytes int, note string) (string, int) {
	var b strings.Builder
	b.WriteString(hintHeader)
	b.WriteString(note)
	// An index that is not fresh qualifies every line, so its caveat is written
	// before them and is never what the budget drops.
	if f := hintField(res.Freshness); f != "" && f != "fresh" {
		fmt.Fprintf(&b, "index %s: locations may be out of date\n", f)
	}
	shown := 0
	for _, l := range res.Lines {
		line := "- " + hintField(l.Selector)
		if l.Path != "" {
			line += " — " + hintField(l.Path)
			if l.Line > 0 {
				line += fmt.Sprintf(":%d", l.Line)
			}
		}
		var tags []string
		for _, t := range []string{hintField(l.Kind), hintField(l.Provenance)} {
			if t != "" {
				tags = append(tags, t)
			}
		}
		if len(tags) > 0 {
			line += " (" + strings.Join(tags, ", ") + ")"
		}
		line += "\n"
		// Leave room for the omission line that may follow.
		if b.Len()+len(line)+len("(+0000 more)\n") > maxBytes {
			break
		}
		b.WriteString(line)
		shown++
	}
	if shown == 0 {
		return "", 0
	}
	if more := len(res.Lines) - shown + res.Omitted; more > 0 {
		fmt.Fprintf(&b, "(+%d more)\n", more)
	}
	writeHintGaps(&b, res.Gaps, maxBytes)
	return b.String(), shown
}

// writeHintGaps appends what the hint could not cover. Gaps follow the lines
// while they fit, and the rest are counted, so a short hint never reads as a
// whole one.
func writeHintGaps(b *strings.Builder, gaps []string, maxBytes int) {
	const tail = "(+00 gaps)\n"
	unsaid := 0
	for _, g := range gaps {
		line := "gap: " + hintField(g) + "\n"
		if unsaid > 0 || b.Len()+len(line)+len(tail) > maxBytes {
			unsaid++
			continue
		}
		b.WriteString(line)
	}
	if unsaid > 0 && b.Len()+len(tail) <= maxBytes {
		fmt.Fprintf(b, "(+%d gaps)\n", unsaid)
	}
}

// handleContextHintCommand answers `context-hint <json>` on the control
// socket. The reply carries an outcome and, only when emitted, the hint text;
// never paths of databases, error details or candidates.
func handleContextHintCommand(out io.Writer, line string, h ctrlHandlers) bool {
	payload, matched := strings.CutPrefix(line, ctrlContextHintCommand)
	if !matched {
		return false
	}
	var req contextHintRequest
	if len(payload) > maxContextHintRequest || json.Unmarshal([]byte(payload), &req) != nil || h.contextHint == nil {
		fmt.Fprintln(out, "error: context hint unavailable")
		return true
	}
	ns, ok := hookRequestNamespace(h, req.NamespaceToken)
	if !ok {
		fmt.Fprintln(out, "error: context hint unavailable")
		return true
	}
	req.namespace = ns
	ctx, cancel := context.WithTimeout(context.Background(), contextHintBudget)
	defer cancel()
	reply := h.contextHint(ctx, req)
	fmt.Fprint(out, "ok ")
	_ = json.NewEncoder(out).Encode(reply)
	return true
}
