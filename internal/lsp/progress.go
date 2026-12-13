package lsp

import (
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// maxTrackedProgress bounds how many unfinished work-done tokens one server can
// make one map of the tracker hold (indexing work, and background checks, each
// maps to its own): so at most twice this many unfinished tokens survive. A
// server that begins work and never ends it would otherwise grow a map without
// limit; past this the oldest is forgotten, which can only make plumb say less
// about what the server is doing, never more.
const maxTrackedProgress = 32

// progressStaleAfter is how long a token may go without a begin or a report
// before it no longer counts as work in progress. A server that reports at all
// reports every few seconds while it works, so two minutes of silence means the
// work is over, abandoned or wedged, and a banner that went on saying "still
// indexing" for it would send the reader back to retry for nothing. Silence is
// not an end: a later report revives the token, and only an end, Reset or the
// maxTrackedProgress bound forgets it.
const progressStaleAfter = 2 * time.Minute

// untitledProgress names a begin that carried no title, which the spec requires.
const untitledProgress = "untitled progress"

// backgroundCheckPrefix is how rust-analyzer's progress token for its `cargo check`
// begins, as the token's raw JSON (a string, so quoted). That run follows every
// save and says nothing about whether the server can answer a query, so counting
// it would have a banner call a ready server "still indexing" for as long as the
// build ran. It is tracked separately instead (see CheckActive): the check's
// diagnostics land after the empty publish that precedes it, so a diagnostics
// answer must know a check is in flight even though no banner should. The
// server's own indexing and loading work is under other tokens
// (rustAnalyzer/cachePriming, rustAnalyzer/Fetching, and so on).
const backgroundCheckPrefix = `"rust-analyzer/flycheck/`

// WorkItem is one piece of work-done progress a language server has begun and not
// yet ended.
type WorkItem struct {
	// Title is what the server called the work when it began it ("Indexing",
	// "Roots Scanned", "Loading packages"): its own words, not plumb's.
	Title string
	// Message and Percentage are the latest report's, when it carried them.
	Message    string
	Percentage *uint32

	seq  uint64    // arrival order, so Active reads oldest first and eviction knows who is oldest
	seen time.Time // when the server last began or reported it, for progressStaleAfter
}

// ProgressTracker records the work-done progress ($/progress) one language server
// reports, so a tool can tell that a declaring server's empty answer may be
// because the server is still indexing. A server reports progress only to a client
// that advertises window.workDoneProgress, which plumb's handshake now does.
//
// It is state about one server process: Reset it when the process is replaced, or
// a token the old process never ended would read as work in progress for ever.
// Handle is installed with lsp.Client.Subscribe before Initialize, so the begin a
// server sends right after `initialized` is not missed.
//
// Concurrency: safe for concurrent use. Handle runs on the connection's single
// notification goroutine; Active, Titles and Reset are called from tool
// goroutines. The zero value is ready to use.
type ProgressTracker struct {
	mu     sync.Mutex
	seq    uint64
	active map[string]WorkItem // keyed by the token's raw JSON, so 1 and "1" are two tokens
	// checks holds the background build checks in flight (backgroundCheckPrefix),
	// which are progress but not indexing: see CheckActive.
	checks map[string]WorkItem

	// now is the clock, nil for time.Now. A test sets it before the tracker is
	// shared, to move time without sleeping.
	now func() time.Time
}

// clock reads the tracker's clock.
func (p *ProgressTracker) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// Handle is a notification handler (the shape lsp.Client.Subscribe takes). It
// acts only on $/progress carrying work-done progress and ignores everything
// else, so subscribing it beside the diagnostics handlers is harmless. A build
// check that is not indexing (backgroundCheckPrefix) is kept out of Active and
// Titles and recorded for CheckActive instead.
//
// A report or end for a token that never began is ignored: with no begin there is
// no title, and plumb claims nothing it cannot name. A begin for a token already
// active restarts it. Notifications reach Handle in wire order, so an end that
// arrives before its begin is a server bug, and the begin that follows it is
// tracked as active. What bounds a token that never ends is progressStaleAfter
// (it stops counting), then maxTrackedProgress (it is forgotten), and Reset when
// the server process is replaced.
func (p *ProgressTracker) Handle(method string, params json.RawMessage) {
	if method != protocol.MethodProgress {
		return
	}
	var pp protocol.ProgressParams
	if json.Unmarshal(params, &pp) != nil || len(pp.Token) == 0 {
		return
	}
	var v protocol.WorkDoneProgressValue
	if json.Unmarshal(pp.Value, &v) != nil {
		return // a partial result, which plumb never asks for, is an array or object of another shape
	}
	key := string(pp.Token)
	check := strings.HasPrefix(key, backgroundCheckPrefix)

	now := p.clock()
	p.mu.Lock()
	defer p.mu.Unlock()
	items := p.active
	if check {
		items = p.checks
	}
	switch v.Kind {
	case protocol.WorkDoneProgressBegin:
		if check {
			p.checks = p.beginLocked(p.checks, key, v, now)
		} else {
			p.active = p.beginLocked(p.active, key, v, now)
		}
	case protocol.WorkDoneProgressReport:
		if item, ok := items[key]; ok {
			item.Message, item.Percentage, item.seen = v.Message, v.Percentage, now
			items[key] = item
		}
	case protocol.WorkDoneProgressEnd:
		delete(items, key)
	}
}

// beginLocked records a begin in items, evicting the oldest unfinished token
// when that map is full, and returns the map (creating it when nil). Caller
// holds p.mu.
func (p *ProgressTracker) beginLocked(items map[string]WorkItem, key string, v protocol.WorkDoneProgressValue, now time.Time) map[string]WorkItem {
	if items == nil {
		items = make(map[string]WorkItem)
	}
	if _, restart := items[key]; !restart && len(items) >= maxTrackedProgress {
		oldest, found := "", false
		var oldestSeq uint64
		for k, item := range items {
			if !found || item.seq < oldestSeq {
				oldest, oldestSeq, found = k, item.seq, true
			}
		}
		delete(items, oldest)
	}
	title := v.Title
	if title == "" {
		title = untitledProgress
	}
	p.seq++
	items[key] = WorkItem{Title: title, Message: v.Message, Percentage: v.Percentage, seq: p.seq, seen: now}
	return items
}

// Active returns the work the server has begun and not ended and has reported on
// within progressStaleAfter, oldest first. The slice is the caller's.
func (p *ProgressTracker) Active() []WorkItem {
	now := p.clock()
	p.mu.Lock()
	out := make([]WorkItem, 0, len(p.active))
	for _, item := range p.active {
		if now.Sub(item.seen) < progressStaleAfter {
			out = append(out, item)
		}
	}
	p.mu.Unlock()
	slices.SortFunc(out, func(a, b WorkItem) int {
		switch {
		case a.seq < b.seq:
			return -1
		case a.seq > b.seq:
			return 1
		}
		return 0
	})
	return out
}

// Titles returns the distinct titles of the work in progress, oldest first, or
// nil when the server is reporting none. It is what a banner names as evidence.
func (p *ProgressTracker) Titles() []string {
	var titles []string
	for _, item := range p.Active() {
		if !slices.Contains(titles, item.Title) {
			titles = append(titles, item.Title)
		}
	}
	return titles
}

// CheckActive reports whether the server has begun a background build check
// (rust-analyzer's flycheck) and has not ended it, and has reported on it within
// progressStaleAfter. A check is progress but not indexing, so it is absent from
// Active and Titles; diagnostics uses it another way, because the empty report
// rust-analyzer publishes before a check is not its last word about a file, and
// an empty snapshot is therefore not a clean answer while this is true.
func (p *ProgressTracker) CheckActive() bool {
	now := p.clock()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, item := range p.checks {
		if now.Sub(item.seen) < progressStaleAfter {
			return true
		}
	}
	return false
}

// Reset forgets every token. Call it when the server process behind the tracker
// is replaced: the new process has begun nothing, and the old one will never end
// what it began.
func (p *ProgressTracker) Reset() {
	p.mu.Lock()
	clear(p.active)
	clear(p.checks)
	p.mu.Unlock()
}
