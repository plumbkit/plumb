package tools

// stale_attrib.go — naming who changed a file, on the refusal path only.
//
// A stale-read refusal (and edit_file's applied-with-warning) used to say that
// the file changed since the caller read it, and never who changed it. This file
// adds the cause: a peer (named, aged), the caller itself (its token predates its
// own write), a writer outside plumb, or unknown. The verdict comes from the sha
// chain in history.db (stale_chain.go), not from a time window.
//
// Three rules keep it safe:
//
//   - It runs only when a staleness signal has already fired. A clean write never
//     reaches here, so the write path pays nothing (TestStaleAttribution_CleanWriteNeverLooksUp).
//   - It fails soft. The lookup is bounded by staleLookupBudget, runs off the
//     caller's goroutine, and any failure, panic or timeout is "unknown", which
//     the message words as unknown and never as "outside plumb".
//   - It never changes the refusal. The kind and class (KindUnreadOrStale,
//     ClassReRead) and every existing sentence stay as they were; the cause is one
//     added line, `  cause: <kind> ...`, a stable form `plumb stats collisions`
//     reads back out of stats.db's error_msg. A peer verdict may be followed by
//     the functions the peer changed (stale_symbols.go).

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/history"
	"github.com/plumbkit/plumb/internal/textfmt"
)

// WritersSinceFn looks up the recorded plumb writes to path, newest first, for
// the stale-read classifier. The daemon wires it from history.db.
//
// It returns rows from the newest back to and including the first whose
// BeforeSHA equals sinceSHA (the version the caller last held), so the slice is
// the whole chain from that version to now. sinceSHA "" asks for the newest row
// alone. ok is false whenever the history cannot vouch for the answer: not
// readable, writes still queued, a write dropped, the lookback exhausted before
// the version was reached. A false ok is never read as "no writer".
//
// The function may block on I/O: the caller bounds it by staleLookupBudget and
// abandons it past that. It runs only on a refusal path.
type WritersSinceFn func(ctx context.Context, path, sinceSHA string) (writers []Writer, ok bool)

// CoverageFn reports how far history can vouch for the project path lies in, and
// false when that cannot be read: when history began recording there, when its
// writer last dropped a write it could not keep, and the newest row a prune removed.
//
// A write that was never recorded, dropped or pruned leaves no row, so a chain with
// no row accounting for the change proves nothing about it: the missing write may be
// plumb's own. The classifier asks only before it would call a change "outside
// plumb", and only a loss at or after the moment the caller held its version can
// matter. Like WritersSinceFn it runs on a refusal path only, under staleLookupBudget.
type CoverageFn func(ctx context.Context, path string) (cov history.Coverage, ok bool)

// historyClockSlack is how far a time kept in history.db may be understated and
// still compare safely: it keeps whole milliseconds, so a persisted drop, start or
// prune is the floor of the moment it happened.
const historyClockSlack = time.Millisecond

// staleLookupBudget bounds one history lookup. A refusal is rare and the lookup
// is a read-only query against a local file, so this is generous; past it the
// refusal goes out with "unknown" rather than wait.
const staleLookupBudget = 400 * time.Millisecond

// staleEvidence is what a guard knows when it refuses.
type staleEvidence struct {
	// tokenMtime and tokenSHA are the version guards the caller passed
	// (expected_mtime, expected_sha); zero and "" when the guard that fired took
	// none (strict mode, the automatic write_file guard, the edit_file warning).
	tokenMtime time.Time
	tokenSHA   string
	// curSHA is the current content's sha when the guard already hashed it; ""
	// makes the attributor hash the file.
	curSHA string
	// preview is the refused call's edit, when the tool has one to offer.
	preview editPreview
}

// staleAttrib renders the cause line for a refusal; nil renders nothing, which
// is what a caller with no write dependencies (a unit test of one guard) gets.
type staleAttrib func(path string, ev staleEvidence) string

// cause is the nil-safe call: the line, without a newline, or "".
func (a staleAttrib) cause(path string, ev staleEvidence) string {
	if a == nil {
		return ""
	}
	return a(path, ev)
}

// causeTail is the cause line for a refusal or warning whose text does not end in
// a newline: "\n  cause: ...", or "" when no attributor is wired.
func causeTail(att staleAttrib, path string, ev staleEvidence) string {
	if line := att.cause(path, ev); line != "" {
		return "\n" + line
	}
	return ""
}

// staleAttrib binds one call's context and trackers to the attribution logic.
func (d WriteDeps) staleAttrib(ctx context.Context) staleAttrib {
	return func(path string, ev staleEvidence) string {
		v := d.classifyStale(ctx, path, ev)
		return causeLine(v, time.Now()) + d.peerSymbols(ctx, path, v, ev.preview)
	}
}

// staleStart is the version a refusal measures the change from.
type staleStart struct {
	sha string
	// older reports that the token's mtime predates the version the session last
	// recorded: the caller holds a token older than its own later read or write.
	older bool
	// held is a time by which the caller is known to have held the version: when the
	// session recorded the read, else the file's mtime then. An mtime is only a
	// cautious bound when it is in the past; a future one (clock skew, a touched file)
	// would place a later drop before the read, so it counts as unknown. Zero when the
	// session recorded no read of this very version.
	held time.Time
}

// heldSince is the earliest moment the entry shows its session held the version,
// or the zero time when the only evidence is an mtime ahead of the clock.
func (e readEntry) heldSince() time.Time {
	if !e.at.IsZero() {
		return e.at
	}
	if e.mtime.After(time.Now()) {
		return time.Time{}
	}
	return e.mtime
}

// resolveStart names the version the caller last held, from what it passed and
// what its session recorded. An explicit sha is the strongest evidence. An mtime
// token resolves through the read tracker when it is not newer than the tracker's
// state: the tracker's version is then the caller's latest, and the chain from it
// names everything that changed since. A token newer than anything recorded came
// from somewhere this session cannot see, so it names no version.
func resolveStart(reads *ReadTracker, path string, ev staleEvidence) staleStart {
	e, recorded := reads.recorded(path)
	if ev.tokenSHA != "" {
		s := staleStart{sha: strings.ToLower(ev.tokenSHA)}
		if strings.EqualFold(e.sha, ev.tokenSHA) { // an unread path has sha "", which names no token
			s.held = e.heldSince()
		}
		return s
	}
	if !recorded || e.sha == "" {
		return staleStart{}
	}
	sha := strings.ToLower(e.sha)
	switch {
	case ev.tokenMtime.IsZero():
		return staleStart{sha: sha, held: e.heldSince()}
	case e.mtime.Before(ev.tokenMtime):
		return staleStart{}
	}
	return staleStart{sha: sha, older: e.mtime.After(ev.tokenMtime), held: e.heldSince()}
}

// classifyStale is the one decision behind every cause line.
func (d WriteDeps) classifyStale(ctx context.Context, path string, ev staleEvidence) staleVerdict {
	cur := ev.curSHA
	if cur == "" {
		cur, _ = fileSHA256(path)
	}
	start := resolveStart(d.reads(ctx), path, ev)
	if start.sha != "" && start.sha == cur {
		return d.unchangedVerdict(ctx, path, start, cur)
	}
	switch {
	case start.sha == "":
		return unknownVerdict("your read version is not recorded")
	case !d.historyOn(ctx):
		return unknownVerdict("history off")
	}
	rows, ok := d.lookupWriters(ctx, path, start.sha)
	return d.vouchedOutside(ctx, path, classifyChain(rows, ok, start.sha, cur), start.held)
}

// vouchedOutside keeps an "outside plumb" verdict only when history was recording
// the whole time since the caller held its version and has lost nothing since. A
// chain that ends short of the current content looks the same whether an editor
// changed the file or a plumb write left no row: history had not begun (or was off
// for a while) when it was made, the writer dropped it, or a prune removed it. So the
// project's coverage decides (historyGap), and a coverage that cannot be read is
// unknown too. Any other verdict stands as it is: a chain that reaches the caller's
// version is positive evidence, and so is an unknown.
func (d WriteDeps) vouchedOutside(ctx context.Context, path string, v staleVerdict, held time.Time) staleVerdict {
	if v.cause != causeOutside {
		return v
	}
	cov, ok := d.lookupCoverage(ctx, path)
	if !ok {
		return unknownVerdict("history unavailable")
	}
	if reason := historyGap(cov, held); reason != "" {
		return unknownVerdict(reason)
	}
	return v
}

// historyGap names the first way history may be missing a plumb write made after
// the caller held its version at held, or "" when it cannot be. A loss with a known
// time (a prune, a drop) is named before the start, because it is the one thing that
// is certain to have happened. An unknown held (the zero Time) can rule out neither a
// loss nor a late start, and is said so rather than called one of them.
func historyGap(cov history.Coverage, held time.Time) string {
	switch {
	case cov.Started.IsZero():
		return "history unavailable" // no start recorded: nothing says history was recording at all
	case lossMayHideWrite(cov.PrunedThrough, held):
		return "history pruned"
	case lossMayHideWrite(cov.LastDrop, held):
		return "history dropped a write"
	case held.IsZero():
		return "your read time is not recorded"
	case held.Before(cov.Started.Add(historyClockSlack)):
		return "history begins after your read"
	}
	return ""
}

// lossMayHideWrite reports whether a loss at lost (a drop or a prune) may have taken
// a write made after the caller held its version at held. A loss that happened
// before the caller held it took a write the version already contains. An unknown
// held is the zero Time, which no real loss precedes, so it can never rule one out.
func lossMayHideWrite(lost, held time.Time) bool {
	if lost.IsZero() {
		return false
	}
	return !lost.Add(historyClockSlack).Before(held)
}

// unchangedVerdict handles a refusal whose content equals the version the caller
// held. The guards compare content, so an unchanged file is refused only when the
// caller's token is older than the session's own later read or write: self, named
// after the write that made the version when history can say so. A refusal over
// unchanged content with no such token is a state the guards do not produce; it is
// answered as unknown rather than blamed on a writer.
func (d WriteDeps) unchangedVerdict(ctx context.Context, path string, start staleStart, cur string) staleVerdict {
	if !start.older {
		return unknownVerdict("the content is the version you read")
	}
	v := staleVerdict{cause: causeSelf}
	if !d.historyOn(ctx) {
		return v
	}
	if rows, ok := d.lookupWriters(ctx, path, ""); ok && len(rows) > 0 && rows[0].AfterSHA == cur && rows[0].Self {
		v.newest, v.hasNewest, v.ownWrites = rows[0], true, 1
	}
	return v
}

// lookupWriters runs WritersSinceFn under the lookup budget; an unwired hook, a
// failure, a panic and a timeout are all (nil, false).
func (d WriteDeps) lookupWriters(ctx context.Context, path, since string) ([]Writer, bool) {
	if d.WritersSinceFn == nil {
		return nil, false
	}
	return boundedLookup(ctx, func(ctx context.Context) ([]Writer, bool) {
		return d.WritersSinceFn(ctx, path, since)
	})
}

// lookupCoverage runs CoverageFn the same way. An unwired hook cannot vouch.
func (d WriteDeps) lookupCoverage(ctx context.Context, path string) (history.Coverage, bool) {
	if d.CoverageFn == nil {
		return history.Coverage{}, false
	}
	return boundedLookup(ctx, func(ctx context.Context) (history.Coverage, bool) {
		return d.CoverageFn(ctx, path)
	})
}

// boundedLookup runs fn under staleLookupBudget off the caller's goroutine. It is
// the only place a history hook is called, so the budget and the panic guard are
// decided once. A timeout or a panic is the zero value and false.
func boundedLookup[T any](ctx context.Context, fn func(context.Context) (T, bool)) (T, bool) {
	ctx, cancel := context.WithTimeout(ctx, staleLookupBudget)
	defer cancel()
	type answer struct {
		v  T
		ok bool
	}
	done := make(chan answer, 1) // buffered: an abandoned lookup must not leak its goroutine
	go func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Warn("tools: stale-read attribution lookup panicked; answering unknown", "panic", r)
				done <- answer{}
			}
		}()
		v, ok := fn(ctx)
		done <- answer{v, ok}
	}()
	select {
	case a := <-done:
		return a.v, a.ok
	case <-ctx.Done():
		var zero T
		return zero, false
	}
}

// causeLine renders a verdict as the stable `  cause: ...` line, no newline.
// The kind word after "cause: " is one of peer, self, outside plumb or unknown;
// `plumb stats collisions` reads it back, so these words are a contract. (It still
// reads "touched", which refusals recorded before the guards compared content
// carry: a rewrite of the same bytes is no longer refused, so none is written now.)
func causeLine(v staleVerdict, now time.Time) string {
	return "  cause: " + causeText(v, now)
}

func causeText(v staleVerdict, now time.Time) string {
	switch v.cause {
	case causePeer:
		return fmt.Sprintf("peer — %s changed it %s%s", peerName(v.newest), writerAge(v.newest, now), peerExtra(v))
	case causeSelf:
		if v.hasNewest {
			return fmt.Sprintf("self — your own write %s changed it; your token predates it", writerAge(v.newest, now))
		}
		return "self — the file has not changed since your own later read or write; your token predates it"
	case causeOutside:
		return "outside plumb — no recorded write accounts for the change since your read " +
			"(an editor, formatter, git or a native tool changed it)"
	}
	return "unknown (" + v.reason + ")"
}

// peerExtra says how much more than the named write is in the chain.
func peerExtra(v staleVerdict) string {
	n := v.peerWrites - 1
	if n <= 0 {
		return ""
	}
	return fmt.Sprintf(", and %d more peer %s", n, textfmt.Plural(n, "write", "writes"))
}

// peerName is the writer's name, marked when it is another agent on the caller's
// own connection: that session name is the caller's, and bare it would read as the
// caller having changed the file itself.
func peerName(w Writer) string {
	if w.SameConnection {
		return writerName(w) + " (same connection)"
	}
	return writerName(w)
}

// maxWriterName caps a peer's display name in a message. The name is the peer's
// own claim, so it is scrubbed and bounded before a model reads it.
const maxWriterName = 40

func writerName(w Writer) string {
	name := textfmt.TerminalSafeLine(strings.TrimSpace(w.Name))
	if name == "" {
		name = textfmt.TerminalSafeLine(w.SessionID)
		if len(name) > 8 {
			name = name[:8]
		}
	}
	if name == "" {
		return "another agent"
	}
	return textfmt.Ellipsis(name, maxWriterName)
}

// writerAge is "<age> ago (history #<seq>)" — the row a reader can open.
func writerAge(w Writer, now time.Time) string {
	return fmt.Sprintf("%s ago (history #%d)", ageText(now.Sub(time.UnixMilli(w.AtUnix))), w.Seq)
}

// ageText is a coarse human age. A negative age (a clock that stepped back) is
// shown as zero rather than as a negative duration.
func ageText(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d s", max(0, int(d.Seconds())))
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(d.Minutes()))
	}
	return fmt.Sprintf("%d h", int(d.Hours()))
}
