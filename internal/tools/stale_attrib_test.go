package tools

// stale_attrib_test.go — the guards' side of stale-read attribution, driven by a
// fake history so each test chooses what the recorded chain says. The end-to-end
// tests (two real sessions, a real history.db, native writes) live in
// internal/cli/conn_stale_attribution_test.go.

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/history"
	"github.com/plumbkit/plumb/internal/toolerror"
)

// fakeWriterLog is a WritersSinceFn that serves a fixed set of rows under the real
// contract (cut after the first row whose before side is sinceSHA; "" means the
// newest row) and counts how it is asked.
type fakeWriterLog struct {
	rows  []Writer // newest first
	ok    bool
	calls atomic.Int32
	mu    sync.Mutex
	since []string
}

func (f *fakeWriterLog) fn(_ context.Context, _ string, since string) ([]Writer, bool) {
	f.calls.Add(1)
	f.mu.Lock()
	f.since = append(f.since, since)
	f.mu.Unlock()
	var out []Writer
	for _, r := range f.rows {
		out = append(out, r)
		if since == "" || r.BeforeSHA == since {
			break
		}
	}
	return out, f.ok
}

func (f *fakeWriterLog) lastSince() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.since) == 0 {
		return "<never asked>"
	}
	return f.since[len(f.since)-1]
}

// longRecording is a CoverageFn for a history that began a day before any read in
// these tests, and has never dropped or pruned a write.
func longRecording(context.Context, string) (history.Coverage, bool) {
	return history.Coverage{Started: time.Now().Add(-24 * time.Hour)}, true
}

// attribDeps is a session's write dependencies with history "on" (a recorder that
// discards), the given hook, and a history that has recorded for a day and lost
// nothing.
func attribDeps(ws string, hook WritersSinceFn) WriteDeps {
	return WriteDeps{
		Reads:          NewReadTracker(),
		Writes:         NewWriteTracker(),
		Limiter:        NewRateLimiter(10000, time.Minute),
		WorkspaceFn:    func(context.Context) string { return ws },
		HistoryFn:      func(context.Context, history.Change) {},
		WritersSinceFn: hook,
		CoverageFn:     longRecording,
	}
}

func readAs(t *testing.T, deps WriteDeps, path string) (mtime, sha string) {
	t.Helper()
	if _, err := NewReadFile(deps.Reads).Execute(context.Background(), mustJSON(map[string]any{"file_path": path})); err != nil {
		t.Fatalf("read: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	sha, err = fileSHA256(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.ModTime().Format(time.RFC3339Nano), sha
}

// writeAsPeer changes path the way a peer's write would: new bytes, a later mtime.
func writeAsPeer(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	nudgeMtimeForward(t, path)
	sha, err := fileSHA256(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha
}

func newAttribFile(t *testing.T, content string) (ws, path string) {
	t.Helper()
	ws = t.TempDir()
	path = filepath.Join(ws, "shared.txt")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	// Backdate the file so the test's own edit always moves its mtime. On a
	// coarse-grained filesystem (overlayfs in the verify container) an edit can land
	// in the same tick as the read, and an unchanged mtime and sha rightly let the
	// "stale" token through.
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
	return ws, path
}

func editWithToken(deps WriteDeps, path, old, repl string, token map[string]any) (string, error) {
	return editFileAs(deps, path, old, repl, token)
}

// A clean write must never reach the history: the lookup belongs to the refusal
// path only. The control is the same file after a peer change, which must reach
// it, so a counter that was simply never wired could not pass.
func TestStaleAttribution_CleanWriteNeverLooksUp(t *testing.T) {
	ws, path := newAttribFile(t, "alpha\nbeta\n")
	h := &fakeWriterLog{ok: true}
	deps := attribDeps(ws, h.fn)
	mtime, _ := readAs(t, deps, path)

	// Guards that pass: an edit and a write, with each kind of token and none.
	if _, err := editWithToken(deps, path, "alpha", "alpha 1", map[string]any{"expected_mtime": mtime}); err != nil {
		t.Fatalf("clean edit with mtime token: %v", err)
	}
	if _, err := editWithToken(deps, path, "alpha 1", "alpha 2", nil); err != nil {
		t.Fatalf("clean unguarded edit: %v", err)
	}
	// edit_file records its own write as the session's latest read, so a token
	// from before it is no longer current: take a fresh one for the sha edit.
	_, sha := readAs(t, deps, path)
	if _, err := editWithToken(deps, path, "alpha 2", "alpha 3", map[string]any{"expected_sha": sha}); err != nil {
		t.Fatalf("clean edit with sha token: %v", err)
	}
	if _, err := NewWriteFile(deps).Execute(context.Background(), mustJSON(map[string]any{
		"file_path": path, "content": "rewritten\n", "overwrite_changed": false,
	})); err != nil {
		t.Fatalf("clean write_file: %v", err)
	}
	if n := h.calls.Load(); n != 0 {
		t.Fatalf("clean writes asked the history %d times; the lookup is for refusals only", n)
	}

	// Control: a change under the caller's token is refused, and that asks.
	_, tok := readAs(t, deps, path)
	writeAsPeer(t, path, "peer wrote this\n")
	_, err := editWithToken(deps, path, "peer wrote this", "x", map[string]any{"expected_sha": tok})
	if err == nil {
		t.Fatal("the stale edit must be refused")
	}
	if h.calls.Load() == 0 {
		t.Fatal("control failed: a refusal never asked the history, so the zero above proves nothing")
	}
}

// resolveStart is where an mtime token becomes a version.
func TestResolveStart(t *testing.T) {
	m1 := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	m2 := m1.Add(time.Minute)
	reads := NewReadTracker()
	reads.Record("/f", m2, "AB12") // upper case on purpose: shas compare lower-cased

	entry, _ := reads.recorded("/f")
	cases := []struct {
		name string
		ev   staleEvidence
		want staleStart // sha and older; held is checked on its own below
		held bool       // the start carries the moment the session recorded that version
	}{
		{"an explicit sha is the version, whatever the tracker holds", staleEvidence{tokenSHA: "FF00", tokenMtime: m1}, staleStart{sha: "ff00"}, false},
		{"an explicit sha the tracker also holds is held since the tracker's read", staleEvidence{tokenSHA: "Ab12"}, staleStart{sha: "ab12"}, true},
		{"no token takes the tracker's latest state", staleEvidence{}, staleStart{sha: "ab12"}, true},
		{"a token equal to the tracker names the tracker's version", staleEvidence{tokenMtime: m2}, staleStart{sha: "ab12"}, true},
		{"a token older than the tracker is flagged older", staleEvidence{tokenMtime: m1}, staleStart{sha: "ab12", older: true}, true},
		{"a token newer than anything recorded names no version", staleEvidence{tokenMtime: m2.Add(time.Second)}, staleStart{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveStart(reads, "/f", tc.ev)
			if got.sha != tc.want.sha || got.older != tc.want.older {
				t.Errorf("resolveStart = %+v, want %+v", got, tc.want)
			}
			if tc.held && (entry.at.IsZero() || !got.held.Equal(entry.at)) {
				t.Errorf("held = %v, want the tracker's record time %v", got.held, entry.at)
			}
			if !tc.held && !got.held.IsZero() {
				t.Errorf("held = %v, want none: the session recorded no read of this version", got.held)
			}
		})
	}
	t.Run("a read restored from the store is held since its file's mtime", func(t *testing.T) {
		// The store keeps no read time, so the file's mtime is the earlier, cautious bound.
		r := NewReadTracker()
		r.Hydrate([]ReadRecord{{Path: "/f", Mtime: m2, SHA: "ab12"}})
		got := resolveStart(r, "/f", staleEvidence{})
		if got.sha != "ab12" || !got.held.Equal(m2) {
			t.Errorf("resolveStart = %+v, want sha ab12 held since %v", got, m2)
		}
	})
	t.Run("a path the session never read names no version", func(t *testing.T) {
		if got := resolveStart(reads, "/other", staleEvidence{tokenMtime: m1}); got != (staleStart{}) {
			t.Errorf("resolveStart = %+v, want none", got)
		}
	})
	t.Run("a read whose hash failed names no version", func(t *testing.T) {
		r := NewReadTracker()
		r.Record("/f", m2, "")
		if got := resolveStart(r, "/f", staleEvidence{}); got != (staleStart{}) {
			t.Errorf("resolveStart = %+v, want none", got)
		}
	})
	t.Run("a read whose hash failed names no version even against an older token", func(t *testing.T) {
		// "older" is only meaningful beside a version; an unhashed read must not
		// leave a flag behind that claims one.
		r := NewReadTracker()
		r.Record("/f", m2, "")
		if got := resolveStart(r, "/f", staleEvidence{tokenMtime: m1}); got != (staleStart{}) {
			t.Errorf("resolveStart = %+v, want none", got)
		}
	})
	t.Run("a nil tracker names no version", func(t *testing.T) {
		if got := resolveStart(nil, "/f", staleEvidence{}); got != (staleStart{}) {
			t.Errorf("resolveStart = %+v, want none", got)
		}
	})
}

// The cause lines for each refusal shape, through the real guards.
func TestStaleAttribution_GuardsCarryTheCause(t *testing.T) {
	t.Run("expected_mtime: peer, with the version the tracker holds as the start", func(t *testing.T) {
		ws, path := newAttribFile(t, "alpha\nbeta\n")
		h := &fakeWriterLog{ok: true}
		deps := attribDeps(ws, h.fn)
		mtime, s1 := readAs(t, deps, path)
		s2 := writeAsPeer(t, path, "alpha (peer)\nbeta\n")
		h.rows = []Writer{{Seq: 41, Name: "otter-7", AtUnix: time.Now().Add(-3 * time.Minute).UnixMilli(), BeforeSHA: s1, AfterSHA: s2}}

		_, err := editWithToken(deps, path, "beta", "gamma", map[string]any{"expected_mtime": mtime})
		for _, want := range []string{"was modified since you read it", "cause: peer", "otter-7", "3 min ago", "history #41", "Re-read the file and try again"} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("refusal lacks %q: %v", want, err)
			}
		}
		if got := h.lastSince(); got != s1 {
			t.Errorf("the lookup started from %q, want the tracker's version %q", got, s1)
		}
		// The refusal's kind and class are exactly what they were.
		assertClassified(t, err, toolerror.KindUnreadOrStale, toolerror.ClassReRead, true)
		// The cause comes before the closing instruction, the old last line.
		if i, j := strings.Index(err.Error(), "cause:"), strings.Index(err.Error(), "Re-read the file"); i > j {
			t.Errorf("the cause must sit before the closing instruction: %v", err)
		}
	})

	t.Run("expected_sha: the token is the start", func(t *testing.T) {
		ws, path := newAttribFile(t, "alpha\nbeta\n")
		h := &fakeWriterLog{ok: true}
		deps := attribDeps(ws, h.fn)
		_, s1 := readAs(t, deps, path)
		s2 := writeAsPeer(t, path, "alpha (peer)\nbeta\n")
		h.rows = []Writer{{Seq: 5, Name: "otter-7", AtUnix: time.Now().UnixMilli(), BeforeSHA: s1, AfterSHA: s2}}

		_, err := editWithToken(deps, path, "beta", "gamma", map[string]any{"expected_sha": s1})
		if err == nil || !strings.Contains(err.Error(), "content has changed since you read it") || !strings.Contains(err.Error(), "cause: peer") {
			t.Fatalf("want a peer cause on the sha refusal: %v", err)
		}
		assertClassified(t, err, toolerror.KindUnreadOrStale, toolerror.ClassReRead, true)
	})

	t.Run("a token the session never recorded is unknown and asks nothing", func(t *testing.T) {
		ws, path := newAttribFile(t, "alpha\nbeta\n")
		h := &fakeWriterLog{ok: true}
		deps := attribDeps(ws, h.fn) // this session never read the file
		stale := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
		_, err := editWithToken(deps, path, "beta", "gamma", map[string]any{"expected_mtime": stale})
		if err == nil || !strings.Contains(err.Error(), "cause: unknown (your read version is not recorded)") {
			t.Fatalf("want unknown for an unrecorded version: %v", err)
		}
		if h.calls.Load() != 0 {
			t.Error("with no start version there is nothing to look up")
		}
	})

	t.Run("write_file's automatic guard names the cause and keeps its class", func(t *testing.T) {
		ws, path := newAttribFile(t, "one\ntwo\n")
		h := &fakeWriterLog{ok: true}
		deps := attribDeps(ws, h.fn)
		_, s1 := readAs(t, deps, path)
		s2 := writeAsPeer(t, path, "one\ntwo (peer)\n")
		h.rows = []Writer{{Seq: 9, Name: "otter-7", AtUnix: time.Now().UnixMilli(), BeforeSHA: s1, AfterSHA: s2}}

		_, err := NewWriteFile(deps).Execute(context.Background(), mustJSON(map[string]any{"file_path": path, "content": "mine\n"}))
		if err == nil || !strings.Contains(err.Error(), "changed on disk since you read it this session") || !strings.Contains(err.Error(), "cause: peer") {
			t.Fatalf("want the overwrite guard with a peer cause: %v", err)
		}
		assertClassified(t, err, toolerror.KindUnreadOrStale, toolerror.ClassPassForce, true)
	})

	t.Run("edit_file's applied-with-warning says who too", func(t *testing.T) {
		ws, path := newAttribFile(t, "one\ntwo\n")
		h := &fakeWriterLog{ok: true}
		deps := attribDeps(ws, h.fn)
		_, s1 := readAs(t, deps, path)
		s2 := writeAsPeer(t, path, "one\ntwo (peer)\nthree\n")
		h.rows = []Writer{{Seq: 12, Name: "otter-7", AtUnix: time.Now().UnixMilli(), BeforeSHA: s1, AfterSHA: s2}}

		out, err := editWithToken(deps, path, "three", "3", nil)
		if err != nil {
			t.Fatalf("an unguarded edit still applies: %v", err)
		}
		if !strings.Contains(out, "# plumb-warn: this file changed on disk since your session last read it") || !strings.Contains(out, "cause: peer") {
			t.Fatalf("the warning must carry the cause: %s", out)
		}
		// Control: nothing changed under the next edit, so no warning and no cause.
		out, err = editWithToken(deps, path, "one", "1", nil)
		if err != nil || strings.Contains(out, "plumb-warn") || strings.Contains(out, "cause:") {
			t.Fatalf("a clean follow-up edit must carry neither: %v / %s", err, out)
		}
	})

	t.Run("transaction_apply's version guards name the cause", func(t *testing.T) {
		ws, path := newAttribFile(t, "alpha\nbeta\n")
		h := &fakeWriterLog{ok: true}
		deps := attribDeps(ws, h.fn)
		_, s1 := readAs(t, deps, path)
		s2 := writeAsPeer(t, path, "alpha (peer)\nbeta\n")
		h.rows = []Writer{{Seq: 3, Name: "otter-7", AtUnix: time.Now().UnixMilli(), BeforeSHA: s1, AfterSHA: s2}}

		_, err := NewTransactionApply(deps).Execute(context.Background(), mustJSON(map[string]any{
			"operations": []map[string]any{{
				"file_path": path, "expected_sha": s1,
				"edits": []map[string]string{{"old_string": "beta", "new_string": "gamma"}},
			}},
		}))
		if err == nil || !strings.Contains(err.Error(), "content has changed since you read it") || !strings.Contains(err.Error(), "cause: peer") {
			t.Fatalf("want a peer cause on the transaction refusal: %v", err)
		}
		assertClassified(t, err, toolerror.KindUnreadOrStale, toolerror.ClassReRead, true)
	})
}

// A token older than the caller's own later read or write is "self", and the
// content is unchanged, so no chain is walked. A bare timestamp move over the bytes
// the caller read is not refused at all (see identical_rewrite_guard_test.go).
func TestStaleAttribution_UnchangedContent(t *testing.T) {
	ws, path := newAttribFile(t, "alpha\nbeta\n")
	h := &fakeWriterLog{ok: true}
	deps := attribDeps(ws, h.fn)
	m1, s1 := readAs(t, deps, path)

	// The caller's own edit moves the session's state past the token m1.
	if _, err := editWithToken(deps, path, "alpha", "alpha 2", nil); err != nil {
		t.Fatal(err)
	}
	s2, err := fileSHA256(path)
	if err != nil {
		t.Fatal(err)
	}
	h.rows = []Writer{{Seq: 17, Name: "me", Self: true, AtUnix: time.Now().Add(-2 * time.Minute).UnixMilli(), BeforeSHA: s1, AfterSHA: s2}}

	_, err = editWithToken(deps, path, "beta", "gamma", map[string]any{"expected_mtime": m1})
	if err == nil {
		t.Fatal("the old token must be refused")
	}
	for _, want := range []string{"cause: self", "your own write 2 min ago", "history #17", "your token predates it"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("self refusal lacks %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "cause: peer") || strings.Contains(err.Error(), "cause: outside plumb") {
		t.Errorf("an own write must never read as a peer or an outsider: %v", err)
	}

	// Control: with no record of the write, the same refusal is still self (the
	// tracker proves the file has not moved since the caller's own state) but does
	// not claim a row it cannot show.
	h.rows = nil
	_, err = editWithToken(deps, path, "beta", "gamma", map[string]any{"expected_mtime": m1})
	if err == nil || !strings.Contains(err.Error(), "cause: self") || strings.Contains(err.Error(), "history #") {
		t.Fatalf("without a row the self cause must not cite one: %v", err)
	}

	// Touched: the token is the tracker's own state, the content is byte-identical,
	// only the mtime moved. That used to be refused with "cause: touched"; the bytes
	// are the ones the caller read, so nothing was changed under it and the edit goes
	// through, with no history lookup.
	readAs(t, deps, path)
	info, _ := os.Stat(path)
	mNow := info.ModTime().Format(time.RFC3339Nano)
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
	callsBefore := h.calls.Load()
	if _, err = editWithToken(deps, path, "beta", "gamma", map[string]any{"expected_mtime": mNow}); err != nil {
		t.Fatalf("a timestamp-only change over the bytes read must not be refused: %v", err)
	}
	if h.calls.Load() != callsBefore {
		t.Error("an accepted edit needs no history lookup")
	}
}

// History off is "unknown (history off)", never "outside plumb"; turning it on
// classifies the same sequence.
func TestStaleAttribution_HistoryOffIsUnknownNotOutside(t *testing.T) {
	run := func(historyOn bool) error {
		ws, path := newAttribFile(t, "alpha\nbeta\n")
		h := &fakeWriterLog{ok: true}
		deps := attribDeps(ws, h.fn)
		deps.HistoryEnabledFn = func() bool { return historyOn }
		mtime, s1 := readAs(t, deps, path)
		s2 := writeAsPeer(t, path, "alpha (peer)\nbeta\n")
		h.rows = []Writer{{Seq: 1, Name: "otter-7", AtUnix: time.Now().UnixMilli(), BeforeSHA: s1, AfterSHA: s2}}
		_, err := editWithToken(deps, path, "beta", "gamma", map[string]any{"expected_mtime": mtime})
		return err
	}
	off := run(false)
	if off == nil || !strings.Contains(off.Error(), "cause: unknown (history off)") || strings.Contains(off.Error(), "outside plumb") {
		t.Fatalf("history off must be unknown, not outside plumb: %v", off)
	}
	on := run(true)
	if on == nil || !strings.Contains(on.Error(), "cause: peer") {
		t.Fatalf("control: with history on the same sequence is classified: %v", on)
	}
}

// The lookup fails soft: every way it can go wrong is "unknown", never a panic,
// a hang, or a claim of an outside writer.
func TestStaleAttribution_LookupFailsSoft(t *testing.T) {
	refuse := func(t *testing.T, hook WritersSinceFn) (string, time.Duration) {
		t.Helper()
		ws, path := newAttribFile(t, "alpha\nbeta\n")
		deps := attribDeps(ws, hook)
		mtime, _ := readAs(t, deps, path)
		writeAsPeer(t, path, "alpha (peer)\nbeta\n")
		start := time.Now()
		_, err := editWithToken(deps, path, "beta", "gamma", map[string]any{"expected_mtime": mtime})
		if err == nil {
			t.Fatal("the stale edit must be refused")
		}
		return err.Error(), time.Since(start)
	}
	const unavailable = "cause: unknown (history unavailable)"

	t.Run("not ok", func(t *testing.T) {
		got, _ := refuse(t, func(context.Context, string, string) ([]Writer, bool) { return nil, false })
		if !strings.Contains(got, unavailable) || strings.Contains(got, "outside plumb") {
			t.Errorf("a history that cannot vouch is unknown: %s", got)
		}
	})
	t.Run("not wired", func(t *testing.T) {
		logs := captureSlog(t)
		got, _ := refuse(t, nil)
		if !strings.Contains(got, unavailable) {
			t.Errorf("no hook is unknown: %s", got)
		}
		// Unwired is an ordinary state (a unit test, a tool run without a
		// connection), answered up front; it must not be left to the panic guard.
		if strings.Contains(logs.String(), "panicked") {
			t.Errorf("an unwired hook was answered by the panic guard: %s", logs.String())
		}
	})
	t.Run("panics", func(t *testing.T) {
		logs := captureSlog(t)
		got, _ := refuse(t, func(context.Context, string, string) ([]Writer, bool) { panic("history exploded") })
		if !strings.Contains(got, unavailable) {
			t.Errorf("a panicking hook is unknown: %s", got)
		}
		// Positive control for the check above: a real panic is logged.
		if !strings.Contains(logs.String(), "panicked") {
			t.Errorf("a panic in the hook must be logged: %q", logs.String())
		}
	})
	t.Run("hangs", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		got, took := refuse(t, func(ctx context.Context, _, _ string) ([]Writer, bool) {
			select {
			case <-release:
			case <-time.After(time.Minute): // ignores ctx, as a stuck database read would
			}
			return nil, true
		})
		if !strings.Contains(got, unavailable) {
			t.Errorf("a hung hook is unknown: %s", got)
		}
		if took > staleLookupBudget+2*time.Second {
			t.Errorf("the refusal waited %v for a hung lookup; the budget is %v", took, staleLookupBudget)
		}
		if took < staleLookupBudget {
			t.Errorf("the refusal returned in %v, before the budget %v: the hang was not what ended it", took, staleLookupBudget)
		}
	})
	t.Run("control: an answering hook is not unknown", func(t *testing.T) {
		got, _ := refuse(t, func(context.Context, string, string) ([]Writer, bool) { return nil, true })
		if strings.Contains(got, "unknown") || !strings.Contains(got, "cause: outside plumb") {
			t.Errorf("a complete, empty history over a changed file is outside plumb: %s", got)
		}
	})
}

// Strict mode's second refusal names the cause; its first (never read) does not,
// because the caller holds no version to be stale against.
func TestStaleAttribution_StrictNeverReadIsNotAttributed(t *testing.T) {
	ws, path := newAttribFile(t, "alpha\nbeta\n")
	h := &fakeWriterLog{ok: true}
	deps := attribDeps(ws, h.fn)
	deps.Strict = func() bool { return true }
	// A peer wrote this file, and the caller never read it.
	peerSHA := writeAsPeer(t, path, "alpha (peer)\nbeta\n")
	h.rows = []Writer{{Seq: 1, Name: "otter-7", AtUnix: time.Now().UnixMilli(), BeforeSHA: "00", AfterSHA: peerSHA}}

	_, err := editWithToken(deps, path, "beta", "gamma", nil)
	if err == nil || !strings.Contains(err.Error(), "has not been read in this daemon session") {
		t.Fatalf("want the never-read refusal: %v", err)
	}
	for _, banned := range []string{"peer", "otter-7", "cause:"} {
		if strings.Contains(err.Error(), banned) {
			t.Errorf("a never-read refusal must not mention %q: %v", banned, err)
		}
	}
	if h.calls.Load() != 0 {
		t.Error("a never-read refusal has no version to look up from")
	}
	assertClassified(t, err, toolerror.KindUnreadOrStale, toolerror.ClassReRead, true)

	// Control: the same file, read, then changed by the peer, is attributed.
	_, s1 := readAs(t, deps, path)
	s2 := writeAsPeer(t, path, "alpha (peer 2)\nbeta\n")
	h.rows = []Writer{{Seq: 2, Name: "otter-7", AtUnix: time.Now().UnixMilli(), BeforeSHA: s1, AfterSHA: s2}}
	_, err = editWithToken(deps, path, "beta", "gamma", nil)
	if err == nil || !strings.Contains(err.Error(), "strict mode") || !strings.Contains(err.Error(), "cause: peer") || !strings.Contains(err.Error(), "otter-7") {
		t.Fatalf("control: a strict refusal after a peer write must name the peer: %v", err)
	}
}

// The old_string-not-found refusal on a file that moved is a stale refusal too.
func TestStaleAttribution_NotFoundOnAMovedFile(t *testing.T) {
	ws, path := newAttribFile(t, "alpha\nbeta\n")
	h := &fakeWriterLog{ok: true}
	deps := attribDeps(ws, h.fn)
	_, s1 := readAs(t, deps, path)
	s2 := writeAsPeer(t, path, "alpha\nbeta renamed\n")
	h.rows = []Writer{{Seq: 6, Name: "otter-7", AtUnix: time.Now().UnixMilli(), BeforeSHA: s1, AfterSHA: s2}}

	_, err := editWithToken(deps, path, "beta\n", "gamma\n", nil)
	if err == nil || !strings.Contains(err.Error(), "old_string not found") || !strings.Contains(err.Error(), "modified since you read it") {
		t.Fatalf("want the not-found refusal on a moved file: %v", err)
	}
	if !strings.Contains(err.Error(), "cause: peer") {
		t.Errorf("a stale not-found refusal must name its cause: %v", err)
	}
	assertClassified(t, err, toolerror.KindUnreadOrStale, toolerror.ClassReRead, true)
}

// When the content equals the caller's version the cause is the caller's own
// later state, and the history only adds a row to cite. Both facts it needs must
// hold: history is on, and the newest row is the caller's own write of exactly
// this content.
func TestStaleAttribution_UnchangedContentCitesOnlyItsOwnWrite(t *testing.T) {
	setup := func(t *testing.T) (deps WriteDeps, h *fakeWriterLog, path, oldMtime, curSHA string) {
		t.Helper()
		ws, path := newAttribFile(t, "alpha\nbeta\n")
		h = &fakeWriterLog{ok: true}
		deps = attribDeps(ws, h.fn)
		oldMtime, _ = readAs(t, deps, path)
		if _, err := editWithToken(deps, path, "alpha", "alpha 2", nil); err != nil { // moves the tracker past the token
			t.Fatal(err)
		}
		cur, err := fileSHA256(path)
		if err != nil {
			t.Fatal(err)
		}
		return deps, h, path, oldMtime, cur
	}
	refuse := func(deps WriteDeps, path, mtime string) string {
		t.Helper()
		_, err := editWithToken(deps, path, "beta", "gamma", map[string]any{"expected_mtime": mtime})
		if err == nil {
			t.Fatal("the old token must be refused")
		}
		return err.Error()
	}
	now := time.Now().UnixMilli()

	t.Run("history off: self, no row, nothing asked", func(t *testing.T) {
		deps, h, path, m1, cur := setup(t)
		h.rows = []Writer{{Seq: 3, Name: "me", Self: true, AtUnix: now, AfterSHA: cur}}
		deps.HistoryEnabledFn = func() bool { return false }
		got := refuse(deps, path, m1)
		if !strings.Contains(got, "cause: self") || strings.Contains(got, "history #") || h.calls.Load() != 0 {
			t.Errorf("history off must not be consulted (calls %d): %s", h.calls.Load(), got)
		}
	})
	t.Run("a peer's row producing this content is not cited as the caller's write", func(t *testing.T) {
		deps, h, path, m1, cur := setup(t)
		h.rows = []Writer{{Seq: 3, Name: "otter-7", Self: false, AtUnix: now, AfterSHA: cur}}
		got := refuse(deps, path, m1)
		if !strings.Contains(got, "cause: self") || strings.Contains(got, "history #") || strings.Contains(got, "otter-7") {
			t.Errorf("the caller's own state is the cause; a peer's row must not be cited: %s", got)
		}
	})
	t.Run("a row for other content is not cited either", func(t *testing.T) {
		deps, h, path, m1, _ := setup(t)
		h.rows = []Writer{{Seq: 3, Name: "me", Self: true, AtUnix: now, AfterSHA: "not-this-content"}}
		if got := refuse(deps, path, m1); strings.Contains(got, "history #") {
			t.Errorf("a row that did not produce this content was cited: %s", got)
		}
	})
	t.Run("control: the caller's own row producing this content is cited", func(t *testing.T) {
		deps, h, path, m1, cur := setup(t)
		h.rows = []Writer{{Seq: 3, Name: "me", Self: true, AtUnix: now, AfterSHA: cur}}
		if got := refuse(deps, path, m1); !strings.Contains(got, "cause: self") || !strings.Contains(got, "history #3") {
			t.Errorf("control: want the own row cited: %s", got)
		}
	})
}

// The guards compare content, so they never refuse an unchanged file for a token that
// is not older than the session's own state. Were one to, the attribution says it does
// not know, rather than naming a writer (or a "touched" cause that no longer exists).
func TestStaleAttribution_UnchangedContentWithNoOlderTokenIsUnknown(t *testing.T) {
	ws, path := newAttribFile(t, "alpha\nbeta\n")
	deps := attribDeps(ws, (&fakeWriterLog{ok: true}).fn)
	readAs(t, deps, path) // the session's record now equals the file, and no token says otherwise

	got := causeText(deps.classifyStale(context.Background(), path, staleEvidence{}), time.Now())
	if !strings.HasPrefix(got, "unknown (") || !strings.Contains(got, "the version you read") {
		t.Errorf("unchanged content with no older token should be unknown, got %q", got)
	}
}

// captureSlog routes the default logger into a buffer for the test's duration.
// The tests that use it are serial, so the swap cannot catch a parallel test's
// output.
func captureSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}
