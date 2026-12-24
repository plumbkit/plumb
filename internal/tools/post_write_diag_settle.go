package tools

// post_write_diag_settle.go — the other files a write affects, on a connection whose
// server answers a pull for the edited file and pushes everything else (gopls).
//
// The pull's answer comes well before the server has checked the files that depend on
// the edited one: 46 ms against 413 ms for a low-level package of plumb's own source. A
// fixed grace after the pull would therefore end too early on a large workspace and
// report a clean pass over files the write has just broken. What says that the server
// is done is its publish for the edited file itself: gopls always publishes for a file
// it was told has changed, in one batch with the files that depend on it.

import (
	"context"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// pushState says what is known of the pushes that follow a write.
type pushState int

const (
	pushesNone    pushState = iota // not awaited: the server does not push all it finds
	pushesSettled                  // the server has published for this write
	pushesLate                     // it had not when the wait ended
)

// settlePushes waits until the server has published for this write, whose pull carried
// stamp: for the edited file, and then until it is quiet. It gives up when ctx's
// deadline has passed, though not before the cross-file settle window has: ctx is the
// pull's, and a pull that used most of its time must not leave the other files none. A
// settle window of zero, which turns the wait off, takes what has arrived. It returns the
// publish for the edited file as well.
func (d WriteDeps) settlePushes(ctx context.Context, editedURI string, stamp uint64) ([]protocol.Diagnostic, pushState) {
	src, okSrc := d.Diag.(pushedSinceSource)
	waiter, okWait := d.Diag.(anyDiagnosticsWaiter)
	if !okSrc || !okWait {
		return nil, pushesNone
	}
	settle := d.crossFileSettleWindow(ctx)
	end := time.Now().Add(settle)
	if at, ok := ctx.Deadline(); ok && settle > 0 && at.After(end) {
		end = at
	}
	base := context.WithoutCancel(ctx)
	published, ok := awaitPublish(base, src, waiter, editedURI, stamp, end)
	if !ok {
		return nil, pushesLate
	}
	for end = time.Now().Add(max(settle, pushQuiet)); time.Now().Before(end); {
		if waitQuiet(base, waiter) {
			break
		}
	}
	return published, pushesSettled
}
