package cli

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/session"
	"github.com/plumbkit/plumb/internal/sessionstate"
	"github.com/plumbkit/plumb/internal/tools"
)

// connHandle is the per-connection state the registry tracks: the cancel func
// (idle reaper / shutdown), and the session's workspace + project-config reload
// hook (the reload-project control command).
type connHandle struct {
	cancel    context.CancelFunc
	workspace func() string
	// namespace returns the namespace this connection belongs to ("" for the
	// default), so a released namespace's connections can be cancelled.
	namespace func() string
	// proxySessionID returns the stable proxy session ID this connection was
	// identified by ("" for a non-serve client), so the session-state TTL sweep
	// can spare rows belonging to a session that is still connected.
	proxySessionID func() string
	// reloadProject re-applies the project config's policy to the session;
	// reloadIndex then brings its topology index into step. Apart, so that one
	// session's index never delays another's policy (reloadWhere).
	reloadProject func()
	reloadIndex   func()
	mailboxInbox  func(string) (tools.Inbox, bool)
	// hintRoot resolves an advisory context hint's caller to its root
	// (hookHintRoot): ok is false when this connection does not know it.
	hintRoot func(string) (root string, inherited, ok bool)
	// sensitive is this connection's sensitive-path decision (changeSensitive),
	// asked by the hint collector about paths under this connection's workspace.
	sensitive tools.SensitivePathFn
	// summarise generates this session's episodic summary; invoked by the idle
	// reaper once per idle spell. nil when episodic summaries are unavailable. It
	// reports whether the pass settled: false is a pass that could not read
	// something it needed, which the reaper tries again (summariseSpell).
	summarise func() bool
	// heldRoots lists the roots this connection holds: its workspace and each
	// logical agent's, so the store drain keeps their databases.
	heldRoots func() []string
}

// connRegistry tracks live MCP connections so the idle reaper can cancel them
// and the control socket can target a per-workspace config reload.
// Concurrency: all methods are safe for concurrent use.
type connRegistry struct {
	mu    sync.Mutex
	conns map[string]connHandle // sessID → handle
	// summarisedAt records the last-seen time a session was summarised at, so the
	// reaper summarises at most once per idle spell (re-arming after new activity),
	// and summaryTries how many passes of the spell in hand did not settle.
	summarisedAt map[string]time.Time
	summaryTries map[string]spellTries
	// clears holds the /clear announcements the control socket received, for the
	// connection that receives the new conversation's first call to consume
	// (conn_clear_markers.go). Daemon-wide because the announcement cannot know which
	// connection that will be.
	clears *clearMarkers
	// stopMailSeen bounds both recipient gates and unchanged Stop notices.
	// No database query or recipient policy resolution runs under mu.
	stopMailSeen map[string]*stopMailboxState
	// namespaces is the daemon's namespace registry; nil for a
	// registry built outside the daemon, where every namespace token is refused.
	namespaces *namespaceRegistry
}

func newConnRegistry() *connRegistry {
	return &connRegistry{
		conns:        make(map[string]connHandle),
		summarisedAt: make(map[string]time.Time),
		summaryTries: make(map[string]spellTries),
		clears:       newClearMarkers(),
	}
}

// conversationClears is the registry's /clear marker table; nil, which holds
// nothing, for a connection built without a registry.
func (r *connRegistry) conversationClears() *clearMarkers {
	if r == nil {
		return nil
	}
	return r.clears
}

// cancelNamespace cancels every live connection of namespace id and reports how
// many there were — a released namespace's drain is over.
func (r *connRegistry) cancelNamespace(id string) int {
	if r == nil || id == "" {
		return 0
	}
	r.mu.Lock()
	var cancels []context.CancelFunc
	for _, h := range r.conns {
		if h.namespace != nil && h.namespace() == id && h.cancel != nil {
			cancels = append(cancels, h.cancel)
		}
	}
	r.mu.Unlock()
	for _, c := range cancels {
		c()
	}
	return len(cancels)
}

// heldRoots is the canonical set of roots some live connection holds — its own
// workspace or a logical agent's. The handles are snapshotted under
// r.mu and asked outside it.
func (r *connRegistry) heldRoots() map[string]bool {
	r.mu.Lock()
	fns := make([]func() []string, 0, len(r.conns))
	for _, h := range r.conns {
		if h.heldRoots != nil {
			fns = append(fns, h.heldRoots)
		}
	}
	r.mu.Unlock()
	out := make(map[string]bool)
	for _, fn := range fns {
		for _, root := range fn() {
			if root != "" {
				out[paths.Canonical(root)] = true
			}
		}
	}
	return out
}

// liveProxyIDs returns the non-empty proxy session IDs of every live
// connection. Handed to pruneSessionState so the TTL sweep never reclaims the
// pin or name of a conversation that is still running (they are written once at
// initialize, so age alone does not mean abandoned).
func (r *connRegistry) liveProxyIDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.conns))
	for _, h := range r.conns {
		if h.proxySessionID == nil {
			continue
		}
		if id := h.proxySessionID(); id != "" {
			out = append(out, id)
		}
	}
	return out
}

func (r *connRegistry) add(sessID string, h connHandle) {
	r.mu.Lock()
	r.conns[sessID] = h
	r.mu.Unlock()
}

// rekey moves a connection's handle from oldID to newID, preserving the
// summarisedAt timestamp. Called when a connection adopts the stable session ID
// the serve proxy replayed: the registry is keyed by session ID so
// summariseIdle/evictIdle — which look up handles by session.List()'s file ID —
// must follow the re-key. oldID == newID or an absent oldID is a no-op.
func (r *connRegistry) rekey(oldID, newID string) {
	if oldID == newID {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	h, ok := r.conns[oldID]
	if !ok {
		return
	}
	delete(r.conns, oldID)
	r.conns[newID] = h
	if ts, ok := r.summarisedAt[oldID]; ok {
		delete(r.summarisedAt, oldID)
		r.summarisedAt[newID] = ts
	}
	if t, ok := r.summaryTries[oldID]; ok {
		delete(r.summaryTries, oldID)
		r.summaryTries[newID] = t
	}
}

// reloadProject re-applies the project config to every live session pinned to
// workspace ws — and only those — so a per-workspace config change takes effect
// immediately for that project and never touches a session in another. The
// reload hooks are collected under the lock and invoked outside it, since
// applyProjectConfig may take per-session locks of its own.
//
// Both sides are canonicalised (symlinks resolved, not merely Clean'd): the
// project-config watcher keys on paths.Canonical, and the pinned root is
// canonical by construction (pool.Detect/SynthesiseRoot, issue #263), so an
// aliased spelling from the control socket or a watcher must still match.
func (r *connRegistry) reloadProject(ws string) {
	target := paths.Canonical(ws)
	r.reloadWhere(func(root string) bool { return paths.Canonical(root) == target })
}

// reloadAll re-applies the project config to every live session: what a change
// to the trust store calls for. One grant reaches further than the directory it
// was given in — the repository's linked worktrees, and a workspace inside it
// that inherits its [git] tiers — so which sessions it moves is only known by
// each of them resolving its own config again. The language servers and indexes
// of roots no session has as its workspace are trustReconciler's half.
func (r *connRegistry) reloadAll() {
	r.reloadWhere(func(string) bool { return true })
}

// reloadWhere reloads every session whose workspace matches: the policy of all of
// them first, then their indexes. Re-opening an index waits for its indexer to
// stop, and a revoked permission must not stay in force meanwhile.
func (r *connRegistry) reloadWhere(match func(workspace string) bool) {
	r.mu.Lock()
	var hits, indexes []func()
	for _, h := range r.conns {
		if h.workspace == nil || h.reloadProject == nil {
			continue
		}
		if match(h.workspace()) {
			hits = append(hits, h.reloadProject)
			if h.reloadIndex != nil {
				indexes = append(indexes, h.reloadIndex)
			}
		}
	}
	r.mu.Unlock()
	for _, fn := range append(hits, indexes...) {
		fn()
	}
}

func (r *connRegistry) remove(sessID string) {
	r.mu.Lock()
	delete(r.conns, sessID)
	delete(r.summarisedAt, sessID)
	delete(r.summaryTries, sessID)
	r.mu.Unlock()
}

// summaryAttempts is how many passes the reaper gives one idle spell's summary
// before it stops waiting for something it cannot read to become readable.
const summaryAttempts = 3

// summariseIdle generates an episodic summary for each session idle longer than
// threshold, at most once per idle spell (re-arming when the session is active
// again), or again at the next sweep while a pass did not settle (summariseSpell).
// Summaries run in their own goroutines so a slow one never stalls the reaper. A
// zero/negative threshold is a no-op.
func (r *connRegistry) summariseIdle(threshold time.Duration) {
	if threshold <= 0 {
		return
	}
	infos, err := session.List()
	if err != nil || len(infos) == 0 {
		return
	}
	r.mu.Lock()
	var run []func()
	for _, info := range infos {
		lastSeen := info.LastSeenAt
		if lastSeen.IsZero() {
			lastSeen = info.StartedAt
		}
		if time.Since(lastSeen) < threshold {
			continue
		}
		h, ok := r.conns[info.ID]
		if !ok || h.summarise == nil || !lastSeen.After(r.summarisedAt[info.ID]) {
			continue
		}
		r.summarisedAt[info.ID] = lastSeen
		run = append(run, func() { r.summariseSpell(info.ID, lastSeen, h.summarise) })
	}
	r.mu.Unlock()
	for _, fn := range run {
		go fn()
	}
}

// spellTries is how many passes of the idle spell that began at lastSeen did not
// settle. A spell is told from the next by when it began, since a pass that did not
// settle takes its mark back (summariseSpell) and so leaves nothing else to say
// that the session was active in between.
type spellTries struct {
	lastSeen time.Time
	n        int
}

// summariseSpell runs fn, the summary of the idle spell of session id that began
// at lastSeen, and reports whether the spell is over: the pass settled, this was
// the summaryAttempts-th that did not, or the session was removed while it ran. The
// sweep marks a spell summarised before its pass runs, so that two sweeps never run
// it at once; a pass that did not settle takes the mark back, so the next sweep runs
// it again, and that is the only reason one does, since a spell that is not marked
// is only one that has been active since.
//
// The attempts are counted per spell, so a session that was active again starts its
// next spell with none spent, and a removed session leaves no count behind: remove
// has already dropped it, and writing one now would keep it for as long as the
// daemon runs.
func (r *connRegistry) summariseSpell(id string, lastSeen time.Time, fn func() bool) (over bool) {
	settled := fn()
	r.mu.Lock()
	defer r.mu.Unlock()
	tries := r.summaryTries[id]
	if !tries.lastSeen.Equal(lastSeen) {
		tries = spellTries{lastSeen: lastSeen}
	}
	if _, live := r.conns[id]; !live || settled || tries.n+1 >= summaryAttempts {
		delete(r.summaryTries, id)
		return true
	}
	tries.n++
	r.summaryTries[id] = tries
	if r.summarisedAt[id].Equal(lastSeen) {
		delete(r.summarisedAt, id)
	}
	return false
}

// evictIdle cancels connections whose sessions have been idle longer than ttl.
// A zero or negative ttl is a no-op (eviction disabled). It also summarises an
// idle session that has not yet been summarised this spell BEFORE cancelling it,
// so a session whose eviction TTL is shorter than the episodic-summary threshold
// still gets a "Last session" summary: when this sweep starts the pass, the cancel
// follows it, and waits for the next sweep while a pass did not settle, since there
// is no pass after an eviction (summariseSpell says when to stop waiting). A spell
// the idle sweep has already started is not waited for: its pass is running, or it
// has settled or given up, and the session is cancelled at once. A session that
// goes away by itself while its pass runs still tears down under it, so what the
// pass needs must outlive teardown: the atomic view, the daemon-global stats
// writer, the linkage in the session file (Unregister ends the file and keeps it
// for a grace period) and the roster identities recorded for the proxy session. A
// live roster row is only preferred while it is still there; teardown retires
// them, and agentAuthor falls back to the recorded identity.
func (r *connRegistry) evictIdle(ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	infos, err := session.List()
	if err != nil || len(infos) == 0 {
		return
	}
	r.mu.Lock()
	var summaries, cancels []func()
	for _, info := range infos {
		lastSeen := info.LastSeenAt
		if lastSeen.IsZero() {
			lastSeen = info.StartedAt
		}
		if time.Since(lastSeen) < ttl {
			continue
		}
		h, ok := r.conns[info.ID]
		if !ok {
			continue
		}
		evict := func() {
			if h.cancel != nil {
				slog.Info("daemon: evicting idle session", "session", info.Name, "last_seen", lastSeen)
				h.cancel()
			}
		}
		if h.summarise == nil || !lastSeen.After(r.summarisedAt[info.ID]) {
			cancels = append(cancels, evict)
			continue
		}
		r.summarisedAt[info.ID] = lastSeen
		summaries = append(summaries, func() {
			if r.summariseSpell(info.ID, lastSeen, h.summarise) {
				evict()
			}
		})
	}
	r.mu.Unlock()
	for _, fn := range summaries {
		go fn()
	}
	for _, fn := range cancels {
		fn()
	}
}

// pruneCollab deletes expired intents/notes across every open collab store on
// the reaper tick. Reads filter expired rows regardless, so this is a space
// reclaim, not a correctness requirement. Best-effort and nil-safe.
func pruneCollab(ctx context.Context, collabPool *collabPool) {
	if collabPool == nil {
		return
	}
	now := time.Now()
	for _, s := range collabPool.openStores() {
		if _, err := s.Prune(ctx, now); err != nil {
			slog.Debug("collab: prune failed", "workspace", s.Workspace(), "err", err)
		}
	}
}

// reaperInterval is how often the idle-session reaper runs.
const reaperInterval = 5 * time.Minute

func runIdleReaper(ctx context.Context, store *config.Store, registry *connRegistry, sessState *sessionstate.Store, collabPool *collabPool, ticks <-chan time.Time) {
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-ticks:
			if !ok {
				return
			}
			cur := store.Current()
			pruneSessionState(sessState, cur.Session.PersistStateTTLMinutes, registry.liveProxyIDs()...)
			pruneCollab(ctx, collabPool)
			// Always run summariseIdle (no global gate): the per-session closure
			// re-checks the project [memory] config, so a per-project episodic
			// opt-in is honoured even when the global default is off. The threshold
			// is global-resolved (Memory.IdleSummaryMinutes, falling back to
			// Session.IdleThresholdMinutes).
			thr := cur.Memory.IdleSummaryMinutes
			if thr == 0 {
				thr = cur.Session.IdleThresholdMinutes
			}
			registry.summariseIdle(time.Duration(thr) * time.Minute)
			registry.evictIdle(time.Duration(cur.Session.EvictionTTLMinutes) * time.Minute)
		}
	}
}
