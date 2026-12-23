package cli

// conn_project_reload.go — the session half of project-config hot reload:
// keeping the daemon-owned per-workspace watcher set in step with
// this session's pin, the bounded poll fallback, and the agent-facing notice
// for a collaboration-policy change. Split from conn_config.go by
// responsibility: that file owns the apply path; this one owns everything
// that decides WHEN the apply path runs again.

import (
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/paths"
)

// trackProjectWatch keeps the daemon-owned project-config watcher set in step
// with this session's pin: acquire the canonical workspace root, release the
// previous one. No-op when no manager is wired (unit tests) or the workspace
// is already the watched one. applyProjectConfig calls it on every apply, so
// the watcher set survives every path that can move the pin.
func (s *connSession) trackProjectWatch(workspace string) {
	if s.projectWatches == nil || workspace == "" {
		return
	}
	canonical := paths.Canonical(workspace)
	// Fast path: this session already holds canonical's reference.
	if s.view().projectWatchRoot == canonical {
		return
	}
	// A closing session must not re-acquire: a reload dispatch that captured
	// this session's hook just before registry removal can fire after close.
	// A cheap early out only; the authoritative check is mutateLive below.
	if s.ctx != nil && s.ctx.Err() != nil {
		return
	}
	// Acquire BEFORE publishing, and outside the lane: acquire waits for the
	// OS watcher to attach, and no lane may block on filesystem setup. Then
	// publish under mutateLive. If close() took the lane first, drop our own
	// reference; if we got there first, close() reads canonical and releases
	// it. Either way no reference outlives the session (issue #514). The old
	// order — publish, then acquire — let close() release a key whose acquire
	// had not happened yet, and the acquire then leaked.
	s.projectWatches.acquire(canonical)
	var prev string
	live := s.mutateLive(func(v *sessionView) {
		prev = v.projectWatchRoot
		v.projectWatchRoot = canonical
	})
	switch {
	case !live:
		s.projectWatches.release(canonical)
	case prev == canonical:
		s.projectWatches.release(canonical) // a concurrent track already held it
	case prev != "":
		s.projectWatches.release(prev)
	}
}

// releaseProjectWatch drops this session's watcher reference on close.
func (s *connSession) releaseProjectWatch() {
	if s.projectWatches == nil {
		return
	}
	var root string
	s.mutate(func(v *sessionView) {
		root = v.projectWatchRoot
		v.projectWatchRoot = ""
	})
	if root != "" {
		s.projectWatches.release(root)
	}
}

// startConfigWatcher launches the bounded POLL FALLBACK for project-config
// hot reload: the daemon-owned per-workspace fsnotify watcher
// (projectConfigWatchManager) is the correctness mechanism, and this
// 30-second tick only reconciles a workspace whose watcher is absent (no
// manager wired) or has failed — it never silently replaces the watcher. The
// goroutine runs until s.ctx is cancelled (on session disconnect or daemon
// shutdown). Invoked exactly once per session via sync.Once.
func (s *connSession) startConfigWatcher() {
	s.watcherOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-s.ctx.Done():
					return
				case <-ticker.C:
					s.reconcileProjectConfig()
				}
			}
		}()
	})
}

// reconcileProjectConfig is one tick of the fallback poll. A workspace with a
// healthy watcher is skipped outright — the watcher dispatches through
// connRegistry.reloadProject promptly and the poll would be a second, hidden
// mechanism for the same job. When the watcher failed (or none is wired), the
// poll owns the workspace again and says so once, in the log, rather than
// flapping a warning every 30 seconds.
func (s *connSession) reconcileProjectConfig() {
	ws := s.workspace()
	if ws == "" {
		return
	}
	if s.projectWatches != nil && s.projectWatches.healthy(ws) {
		s.mutate(func(v *sessionView) { v.fallbackWarned = false })
		return
	}
	if s.projectWatches != nil {
		warned := false
		s.mutate(func(v *sessionView) {
			warned = v.fallbackWarned
			v.fallbackWarned = true
		})
		if !warned {
			s.log().Warn("daemon: project config watcher unhealthy — 30s poll fallback reconciling this session", "workspace", ws)
		}
	}
	s.checkAndReloadConfig()
}

// reapplyProjectConfig re-resolves the project settings of a session that is
// already open and applies ALL of them: the blocks the session holds
// (applyProjectConfig) and the [topology] block, which lives in the pool's open
// index rather than in the session. Every reload runs both halves — here for a
// change to the global config and the fallback poll, in connRegistry.reloadWhere
// for the project's file and the trust store — so no route can leave the index on
// settings the session has dropped. Attach and re-pin do not: they open their
// index themselves.
func (s *connSession) reapplyProjectConfig() {
	s.reapplyPolicy()
	s.reapplyIndex()
}

// reapplyPolicy is the first half of reapplyProjectConfig. The registry runs it
// for every session it reloads before any session's reapplyIndex (reloadWhere).
// A session that re-pins while its old project is being re-read keeps the policy
// the re-pin gives it; the old project's grants must not land on the new pin.
func (s *connSession) reapplyPolicy() {
	ws := s.workspace()
	s.applyProjectConfigIf(ws, func(v *sessionView) bool { return v.acquiredRoot == ws })
}

// reapplyIndex is the second half.
func (s *connSession) reapplyIndex() {
	if ws := s.workspace(); ws != "" {
		s.reconcileTopologyStore(ws)
	}
}

// collabChangeNotice renders the one-line agent-facing notice for a change in
// the [collab] capability switches between the previously applied block and
// the new one ("" when nothing the agent can act on changed). Only the
// capability switches are named — the tuning knobs (budgets, TTLs, ceilings)
// change behaviour at the margins and would make the notice noise.
func collabChangeNotice(prev, next config.CollabConfig) string {
	switches := []struct {
		name     string
		old, new bool
	}{
		{"mailbox", prev.Mailbox, next.Mailbox},
		{"cross_project", prev.CrossProject, next.CrossProject},
		{"intents", prev.Intents, next.Intents},
		{"knowledge_handoff", prev.KnowledgeHandoff, next.KnowledgeHandoff},
		{"peer_awareness", prev.PeerAwareness, next.PeerAwareness},
	}
	var enabled, revoked []string
	for _, sw := range switches {
		switch {
		case !sw.old && sw.new:
			enabled = append(enabled, sw.name)
		case sw.old && !sw.new:
			revoked = append(revoked, sw.name)
		}
	}
	if len(enabled) == 0 && len(revoked) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("[Policy: collaboration settings changed for this session —")
	if len(enabled) > 0 {
		b.WriteString(" now enabled: ")
		b.WriteString(strings.Join(enabled, ", "))
	}
	if len(revoked) > 0 {
		if len(enabled) > 0 {
			b.WriteString(";")
		}
		b.WriteString(" now revoked: ")
		b.WriteString(strings.Join(revoked, ", "))
	}
	b.WriteString(". Takes effect immediately; see `plumb config show`.]")
	return b.String()
}

// collabPolicyNotice returns and clears the pending collaboration-policy
// notice, so it is surfaced exactly once — on the next tool result or
// session_start after the change (enrichToolOutput).
func (s *connSession) collabPolicyNotice() string {
	var n string
	s.mutate(func(v *sessionView) {
		n = v.collabNotice
		v.collabNotice = ""
	})
	return n
}
