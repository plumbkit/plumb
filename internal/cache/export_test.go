package cache

import "time"

// SetClock replaces the clock the close guard ages its entries by, so a test can
// move past closeReplyWindow without waiting for it.
func (inv *Invalidator) SetClock(now func() time.Time) {
	inv.diagsMu.Lock()
	defer inv.diagsMu.Unlock()
	inv.now = now
}

// CloseReplyWindow is the window SetClock lets a test step over.
const CloseReplyWindow = closeReplyWindow

// CloseGuardTTL is how long SetClock lets a test step past to see an entry swept.
const CloseGuardTTL = closeGuardTTL

// SettleQuiet is the production default for how long a server must be quiet about a
// document before an empty report for it is believed.
const SettleQuiet = settleQuiet

// QuietWait is how much longer an empty report for uri must be held back before it is
// believed, at the Invalidator's clock: what WaitDiagnostics would still wait.
func (inv *Invalidator) QuietWait(uri string) time.Duration {
	inv.diagsMu.Lock()
	defer inv.diagsMu.Unlock()
	return inv.quietWaitLocked(uri, nil)
}

// PushesHeld is how many documents the Invalidator remembers a publish time for.
func (inv *Invalidator) PushesHeld() int {
	inv.diagsMu.Lock()
	defer inv.diagsMu.Unlock()
	return len(inv.lastPush)
}

// GuardsHeld is how many documents the Invalidator remembers a close for, and how
// many it remembers an ambiguous empty publish for: what the TTL sweep bounds.
func (inv *Invalidator) GuardsHeld() (closes, ambiguous int) {
	inv.diagsMu.Lock()
	defer inv.diagsMu.Unlock()
	return len(inv.closes), len(inv.ambiguousSince)
}

// PublishesDue is how many documents the Invalidator awaits a publish for.
func (inv *Invalidator) PublishesDue() int {
	inv.diagsMu.Lock()
	defer inv.diagsMu.Unlock()
	return len(inv.publishesDue)
}
