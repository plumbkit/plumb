package tools

// diagnostics_pushed.go — what a server that answers pulls publishes besides (gopls).
//
// gopls pulls a file's package without its tests and publishes with them, so a name
// declared in the file and again in a _test.go file is an error only the publish
// reports. An answer is therefore the pull's report together with the publish about the
// same state of the files.

import (
	"context"
	"slices"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// pushQuiet is how long the server must publish nothing before the batch that carried
// the edited file is taken to be in. gopls publishes a batch in one go, in no particular
// order.
const pushQuiet = 15 * time.Millisecond

// pushedSinceSource is a diagnostics cache that can tell whether what the server has
// published for a document is about the state of the files a pull was asked about, or a
// later one (cache.Invalidator.PushedSince).
type pushedSinceSource interface {
	PushedSince(uri string, stamp uint64) ([]protocol.Diagnostic, bool)
}

// pushesWhilePulling reports whether client's server for uri answers pulls and pushes all
// it finds as well, so that what a pull leaves open the pushes settle.
func pushesWhilePulling(client any, uri string) bool {
	p, ok := client.(interface{ PushesWhilePulling(uri string) bool })
	return ok && p.PushesWhilePulling(uri)
}

// pushedBesides returns what the server has pushed for uri about the state r was asked
// about, or a later one, that r does not have. What r was given while waiting stands in
// when the server has been made to look at uri again since and has not published yet.
func pushedBesides(uri string, r pullRecordResult, src any) []protocol.Diagnostic {
	cur, ok := src.(pushedSinceSource)
	if !ok {
		return nil
	}
	pushed, ok := cur.PushedSince(uri, r.stamp)
	if !ok {
		pushed = r.published
	}
	return slices.DeleteFunc(slices.Clone(pushed), func(p protocol.Diagnostic) bool {
		return slices.ContainsFunc(r.complete, func(d protocol.Diagnostic) bool {
			return d.Message == p.Message && d.Range == p.Range
		})
	})
}

// lastPublished returns what the server last published, for uri's workspace and the
// caller's, also where a pull answered since stands in for it
// (cache.Invalidator.Published).
func lastPublished(ctx context.Context, src any, uri string) map[string][]protocol.Diagnostic {
	switch s := src.(type) {
	case interface {
		PublishedFor(ctx context.Context, uri string) map[string][]protocol.Diagnostic
	}:
		return s.PublishedFor(ctx, uri)
	case interface {
		Published() map[string][]protocol.Diagnostic
	}:
		return s.Published()
	}
	return nil
}

// withPublished is ds with what published has of messages ds lacks. The same error can
// be on another line in each, and must not count twice.
func withPublished(ds, published []protocol.Diagnostic) []protocol.Diagnostic {
	out := ds
	for _, p := range published {
		if !slices.ContainsFunc(ds, func(d protocol.Diagnostic) bool { return d.Message == p.Message }) {
			out = append(out, p)
		}
	}
	return out
}

// awaitPublish waits until the server has published for uri about the files as they were
// when stamp was issued, or as they were later, and returns that publish, or false when it
// gave up: at end, or when ctx has ended.
func awaitPublish(ctx context.Context, src pushedSinceSource, waiter anyDiagnosticsWaiter, uri string, stamp uint64, end time.Time) ([]protocol.Diagnostic, bool) {
	for {
		if pushed, ok := src.PushedSince(uri, stamp); ok {
			return pushed, true
		}
		if ctx.Err() != nil || !time.Now().Before(end) {
			return nil, false
		}
		// Woken by any publish, and at least every pushQuiet: one that lands between
		// the check above and the wait below wakes nobody.
		_ = waitQuiet(ctx, waiter)
	}
}

// waitQuiet waits for the next publish for any file, at most pushQuiet, and reports
// whether none came.
func waitQuiet(ctx context.Context, waiter anyDiagnosticsWaiter) bool {
	qctx, cancel := context.WithTimeout(ctx, pushQuiet)
	defer cancel()
	return waiter.WaitForAnyDiagnostics(qctx) != nil
}
