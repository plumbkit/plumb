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

// GuardsHeld is how many documents the Invalidator remembers a close for, and how
// many it remembers an ambiguous empty publish for: what the TTL sweep bounds.
func (inv *Invalidator) GuardsHeld() (closes, ambiguous int) {
	inv.diagsMu.Lock()
	defer inv.diagsMu.Unlock()
	return len(inv.closes), len(inv.ambiguousSince)
}
