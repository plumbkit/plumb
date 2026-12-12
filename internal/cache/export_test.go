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
