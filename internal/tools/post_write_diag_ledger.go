package tools

// post_write_diag_ledger.go — PLAN-590: errors an unverified write introduced
// must not be absorbed into the next write's baseline.
//
// When a write's post-write wait expires, the agent is told "pending". The
// language server's publish for that write can land a moment later, before the
// agent's next write to the same file. That next write snapshots its pre-write
// baseline from the live cache, which now holds the earlier write's errors, so
// it classifies them as pre-existing and reports only a count. The agent is
// never told, by name, that its earlier edit broke something.
//
// The ledger closes that gap. Per agent and file, it remembers the diagnostics
// as they stood before the first write whose result was not confirmed. A later
// write whose result IS confirmed names every error that appeared since then
// and is still present: those are what the unverified writes left behind. The
// confirmed write's own delta is untouched, so fail_on_new_errors never rolls
// a write back for an error an earlier write introduced.

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/textfmt"
)

// maxLedgerFiles bounds a ledger. An agent with this many files awaiting
// confirmation at once is unusual; past it, the file waiting longest is
// forgotten, which degrades to the pre-ledger behaviour for that file only.
const maxLedgerFiles = 256

// maxOwedLines caps the named errors in one owed block; the rest are counted.
const maxOwedLines = 5

// DiagLedger records, per file, the diagnostics last known before an agent's
// unconfirmed writes to it. Safe for concurrent use; a nil *DiagLedger records
// nothing and reports nothing.
type DiagLedger struct {
	mu    sync.Mutex
	files map[string]*ledgerFile
	seq   uint64 // insertion order, for eviction
}

// ledgerFile is one file awaiting confirmation.
type ledgerFile struct {
	verified []protocol.Diagnostic // the diagnostics before the first unconfirmed write
	writes   int                   // unconfirmed writes since
	stamp    fileStamp             // the file as the last unconfirmed write left it
	wroteAt  time.Time             // when the last unconfirmed write's wait gave up
	seq      uint64
	// baselined: the server had published for the file before the first
	// unconfirmed write, so verified is the state it had, not a blank.
	baselined bool
}

// fileStamp identifies a file's content cheaply: its modification time and
// size. The zero stamp means the file could not be statted.
type fileStamp struct {
	modNano int64
	size    int64
}

// stampOf stats the file behind uri.
func stampOf(uri string) fileStamp {
	fi, err := os.Stat(paths.URIToPath(uri))
	if err != nil {
		return fileStamp{}
	}
	return fileStamp{modNano: fi.ModTime().UnixNano(), size: fi.Size()}
}

// NewDiagLedger returns an empty ledger.
func NewDiagLedger() *DiagLedger {
	return &DiagLedger{files: map[string]*ledgerFile{}}
}

// pending returns the diagnostics before the first unconfirmed write to uri and
// how many unconfirmed writes followed, or ok=false when uri has none. now is
// the file's stamp as this write finds it: when it differs from the stamp the
// last unconfirmed write left, something else changed the file in between (a
// peer, the user, a checkout, a write that ran no diagnostics pass), so an
// error present now cannot be pinned on the agent's write. The entry is then
// dropped, falling back to the pre-ledger behaviour rather than a false claim.
func (l *DiagLedger) pending(uri string, now fileStamp) (verified []protocol.Diagnostic, writes int, ok bool) {
	if l == nil {
		return nil, 0, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	f, ok := l.files[uri]
	if !ok {
		return nil, 0, false
	}
	if f.stamp == (fileStamp{}) || f.stamp != now {
		delete(l.files, uri)
		return nil, 0, false
	}
	return f.verified, f.writes, true
}

// recordUnconfirmed counts one more unconfirmed write to uri, which left the
// file at stamp. pre is the write's own pre-write state, kept only when uri had
// no unconfirmed write yet: the baseline never advances on a later write's
// snapshot.
func (l *DiagLedger) recordUnconfirmed(uri string, pre []protocol.Diagnostic, stamp fileStamp, baselined bool) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seq++
	now := time.Now()
	if f, ok := l.files[uri]; ok {
		f.writes++
		f.stamp = stamp
		f.wroteAt = now
		return
	}
	if len(l.files) >= maxLedgerFiles {
		l.evictOldestLocked()
	}
	l.files[uri] = &ledgerFile{verified: pre, writes: 1, stamp: stamp, wroteAt: now, seq: l.seq, baselined: baselined}
}

// Reset forgets every file, as the read and write trackers do when the agent's
// workspace moves: an entry from another workspace describes nothing here.
func (l *DiagLedger) Reset() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	clear(l.files)
}

// confirm forgets uri: a confirmed pass has reported its state to the agent.
func (l *DiagLedger) confirm(uri string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.files, uri)
}

func (l *DiagLedger) evictOldestLocked() {
	oldest, oldestSeq := "", uint64(0)
	for uri, f := range l.files {
		if oldest == "" || f.seq < oldestSeq {
			oldest, oldestSeq = uri, f.seq
		}
	}
	delete(l.files, oldest)
}

// owedLedger resolves the ledger for the logical agent in ctx, falling back to
// the connection's own.
func (d WriteDeps) owedLedger(ctx context.Context) *DiagLedger {
	if d.OwedFor != nil {
		if l := d.OwedFor(ctx); l != nil {
			return l
		}
	}
	return d.Owed
}

// settleLedger records the outcome of one post-write pass: a confirmed pass
// clears uri, anything else counts as one more unconfirmed write.
func (d WriteDeps) settleLedger(ctx context.Context, uri string, baseline *diagBaseline, fresh bool) {
	l := d.owedLedger(ctx)
	if l == nil || baseline == nil {
		return
	}
	if fresh {
		l.confirm(uri)
		return
	}
	// The wait saw no fresh publish, so a publish time now predates the write:
	// with none (and nothing cached), the server had said nothing about the file.
	baselined := len(baseline.editedPre) > 0 || everPublished(ctx, d.Diag, uri)
	l.recordUnconfirmed(uri, baseline.editedPre, stampOf(uri), baselined)
}

// owedErrors returns the errors in post that earlier unconfirmed writes left
// behind: present now, absent from the state before those writes, and carried
// over from this write's own baseline (so this write's delta counts them as
// pre-existing, not new: an error this write's delta already names is never
// named twice). Matching is by identity (message and code), as in matchPre, so
// it survives the line shifts the intervening writes caused; the post
// diagnostics are returned so lines describe the current content.
func owedErrors(baseline *diagBaseline, post []protocol.Diagnostic, touchedLo, touchedHi int, touchedOK bool) []protocol.Diagnostic {
	if baseline == nil || baseline.owedWrites == 0 {
		return nil
	}
	_, carried := matchCarriedOver(baseline.editedPre, post, touchedLo, touchedHi, touchedOK)
	appeared := map[diagIdentity]int{}
	for _, d := range baseline.editedPre {
		if d.Severity == protocol.SevError {
			appeared[identityOf(d)]++
		}
	}
	for _, d := range baseline.verifiedPre {
		if d.Severity == protocol.SevError && appeared[identityOf(d)] > 0 {
			appeared[identityOf(d)]--
		}
	}
	var owed []protocol.Diagnostic
	for i, d := range post {
		if !carried[i] || d.Severity != protocol.SevError {
			continue
		}
		if id := identityOf(d); appeared[id] > 0 {
			appeared[id]--
			owed = append(owed, d)
		}
	}
	return owed
}

// standingNote renders the tail every confirmed pass ends with: the errors
// earlier unconfirmed writes left behind, by name, then the count of the
// remaining pre-existing errors. preExisting is the full standing count; the
// owed errors are a subset of it, so they are not counted twice.
func standingNote(baseline *diagBaseline, owed []protocol.Diagnostic, preExisting int) string {
	return formatOwedErrors(owed, baseline) + formatStandingPreExistingNote(max(preExisting-len(owed), 0))
}

// formatOwedErrors names the owed errors, capped at maxOwedLines.
func formatOwedErrors(owed []protocol.Diagnostic, baseline *diagBaseline) string {
	if len(owed) == 0 || baseline == nil {
		return ""
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "\n%d %s from your %s to this file, whose diagnostics were still pending, %s still present:",
		len(owed), textfmt.Plural(len(owed), "error", "errors"),
		earlierWrites(baseline.owedWrites), textfmt.Plural(len(owed), "is", "are"))
	for i, d := range owed {
		if i == maxOwedLines {
			fmt.Fprintf(&sb, "\n  …(+%d more — call diagnostics())", len(owed)-maxOwedLines)
			break
		}
		fmt.Fprintf(&sb, "\n  L%d: %s", d.Range.Start.Line+1, d.Message)
	}
	return sb.String()
}

func earlierWrites(n int) string {
	if n == 1 {
		return "previous write"
	}
	return fmt.Sprintf("%d previous writes", n)
}
