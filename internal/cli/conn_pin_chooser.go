package cli

// conn_pin_chooser.go — WHO set the connection's pin, and therefore which
// conversation the connection's pin belongs to.
//
// A connection-level pin is handed only to the conversation that set it. The
// audit that found the gap: a desktop chat (no identity) pinned the connection to
// project A, and the first hook-stamped conversation to arrive was, to the daemon,
// the only identity there was, so it ran on the connection's state and its
// relative write landed in A. Being the only identity seen says nothing about
// whose pin it is.
//
// The chooser is a routing fact, so it is persisted with the pin
// (pinned_workspace.chosen_by, schema v13) at the moment it changes, and
// sessionView.pinChooser only caches the row. Its values:
//
//   - a conversation (linkage): its explicit session_start set the pin, or it
//     adopted a pin nobody chose (below);
//   - sessionstate.PinChooserAnonymous: an explicit session_start with no
//     identity set it;
//   - "": nobody chose it (the client's roots, a restore of a row with no
//     chooser, an auto-attach).
//
// ADOPTION. On a client that is not known to multiplex conversations over one
// serve, a pin nobody chose (the client's own roots) belongs to the one
// conversation using the connection: that is the Claude Code CLI, whose roots ARE
// its conversation's project. While every identity seen answers to one
// conversation, that conversation adopts it, and the adoption is persisted, so it
// does not hang on who calls first after a restart. A client known to multiplex
// (multiplexesConversations: Claude desktop) never adopts: its roots belong to
// no one conversation, so every conversation on it names its own workspace.

import (
	"context"

	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/sessionstate"
)

// pinChooserFor is who a connection-level pin made by this call is chosen by: the
// caller's conversation for a live explicit session_start (the agent that
// authorised a scope: "connection" move, whose identity the move strips), the
// anonymous chooser for one with no identity, and nobody for anything else.
func pinChooserFor(ctx context.Context, origin sessionstate.PinSource, trigger pinTrigger) string {
	if trigger != pinTriggerLive || origin != sessionstate.PinSourceSessionStart {
		return ""
	}
	if id := connScopeAgent(ctx); id != "" {
		return linkageIDOf(id)
	}
	if id := mcp.LogicalAgentFromCtx(ctx); id != "" {
		return linkageIDOf(id)
	}
	return sessionstate.PinChooserAnonymous
}

// chosenByAConversation reports whether chooser names a conversation.
func chosenByAConversation(chooser string) bool {
	return chooser != "" && chooser != sessionstate.PinChooserAnonymous
}

// setPinChooserLocked records chooser for the pin v holds: the row first, then
// the cache. A write that fails leaves the cache saying what the row says, so a
// restart cannot route by a chooser the live connection never recorded. Caller
// is inside the mutation lane, after the pin itself was persisted.
func (s *connSession) setPinChooserLocked(v *sessionView, chooser string) {
	if s.sessionState == nil || !v.session.PersistState || v.proxySessionID == "" || v.acquiredRoot == "" {
		v.pinChooser = chooser
		return
	}
	if err := s.sessionState.SetPinChooser(v.proxySessionID, v.acquiredRoot, chooser); err != nil {
		s.log().Warn("daemon: persisting who set the connection pin failed; keeping what the row says", "err", err)
		s.loadPinChooserLocked(v)
		return
	}
	v.pinChooser = chooser
}

// loadPinChooserLocked refreshes the cache from the row for the pin v holds: the
// chooser recorded for that root, or nobody. Caller is inside the mutation lane.
func (s *connSession) loadPinChooserLocked(v *sessionView) {
	v.pinChooser = ""
	if s.sessionState == nil || !v.session.PersistState || v.proxySessionID == "" || v.acquiredRoot == "" {
		return
	}
	chooser, err := s.sessionState.LoadPinChooser(v.proxySessionID, v.acquiredRoot)
	if err != nil {
		s.log().Debug("daemon: loading who set the connection pin failed", "err", err)
		return
	}
	v.pinChooser = chooser
}

// notePinChooserOnAttachLocked sets the chooser for a pin a first attach just
// landed: the caller's, for a live explicit session_start, or else whatever the
// row says for that root (a restored pin keeps who chose it; a new one has
// nobody). Caller is inside the mutation lane, after the pin was persisted.
func (s *connSession) notePinChooserOnAttachLocked(ctx context.Context, v *sessionView, origin sessionstate.PinSource, trigger pinTrigger) {
	if chooser := pinChooserFor(ctx, origin, trigger); chooser != "" {
		s.setPinChooserLocked(v, chooser)
		return
	}
	s.loadPinChooserLocked(v)
}

// adoptsUnchosenPin reports whether a pin nobody chose belongs to linkage's
// conversation: the client is not known to multiplex conversations, and every
// identity seen, linkage's included, answers to that one conversation. After a
// restart seen holds every identity the rows recorded (restoreRoutingState), so
// the first caller cannot adopt a pin another conversation was working on. See
// the file comment.
func (s *connSession) adoptsUnchosenPin(linkage string) bool {
	if linkage == "" || s.multiplexesConversations() {
		return false
	}
	return s.logicalAgents.oneConversation(linkage)
}

// adoptUnchosenPin records the adoption the file comment describes, once there
// is a pin and a sole conversation to adopt it. Called after an identity is
// committed and after a pin lands that nobody chose. Not with any lock held.
func (s *connSession) adoptUnchosenPin() {
	if v := s.view(); v.acquiredRoot == "" || v.pinChooser != "" {
		return // the common case, decided without the mutation lane
	}
	linkage, ok := s.logicalAgents.soleConversation()
	if !ok || !s.adoptsUnchosenPin(linkage) {
		return
	}
	s.mutate(func(v *sessionView) {
		if v.acquiredRoot == "" || v.pinChooser != "" {
			return
		}
		s.setPinChooserLocked(v, linkage)
	})
}

// handOverPinChooser passes the connection's pin from conversation from to
// conversation to when the whole connection is handed over (a /clear, or an
// unstamped session_start relinking it): the pin was from's, and the connection
// now answers to to. A pin from did not choose stays whoever's it was; an
// anonymous one stays no one's. Persisted with the pin. Not with any lock held.
func (s *connSession) handOverPinChooser(from, to string) {
	if !chosenByAConversation(from) || from == to || s.view().pinChooser != from {
		return
	}
	s.mutate(func(v *sessionView) {
		if v.pinChooser == from {
			s.setPinChooserLocked(v, to)
		}
	})
}

// oneConversation reports whether every identity seen answers to linkage.
func (l *logicalAgentState) oneConversation(linkage string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.oneConversationLocked(linkage)
}

// soleConversation is the conversation every identity seen answers to, when
// there is at least one identity and they all answer to the same one.
func (l *logicalAgentState) soleConversation() (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	linkage := ""
	for id := range l.seen {
		if linkageIDOf(id) != linkage && linkage != "" {
			return "", false
		}
		linkage = linkageIDOf(id)
	}
	return linkage, linkage != ""
}
