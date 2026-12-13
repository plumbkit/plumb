package lsp_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// progress sends the tracker a $/progress notification the way the connection's
// notification loop does.
func progress(t *testing.T, tr *lsp.ProgressTracker, token, value string) {
	t.Helper()
	params, err := json.Marshal(map[string]json.RawMessage{"token": json.RawMessage(token), "value": json.RawMessage(value)})
	if err != nil {
		t.Fatal(err)
	}
	tr.Handle(protocol.MethodProgress, params)
}

func begin(t *testing.T, tr *lsp.ProgressTracker, token, title string) {
	t.Helper()
	progress(t, tr, token, fmt.Sprintf(`{"kind":"begin","title":%q}`, title))
}

func titles(tr *lsp.ProgressTracker) []string {
	active := tr.Active()
	out := make([]string, 0, len(active))
	for _, it := range active {
		out = append(out, it.Title)
	}
	return out
}

func wantTitles(t *testing.T, tr *lsp.ProgressTracker, want ...string) {
	t.Helper()
	if got := titles(tr); !slices.Equal(got, want) {
		t.Errorf("active work = %q, want %q", got, want)
	}
}

// The three notifications of one piece of work: begin makes it active and names
// it, report updates what it says without renaming it, end clears it.
func TestProgressTracker_BeginReportEnd(t *testing.T) {
	var tr lsp.ProgressTracker
	wantTitles(t, &tr)

	progress(t, &tr, `"rustAnalyzer/Indexing"`, `{"kind":"begin","title":"Indexing","message":"0/340","percentage":0}`)
	wantTitles(t, &tr, "Indexing")

	progress(t, &tr, `"rustAnalyzer/Indexing"`, `{"kind":"report","message":"120/340","percentage":35}`)
	wantTitles(t, &tr, "Indexing")
	it := tr.Active()[0]
	if it.Message != "120/340" || it.Percentage == nil || *it.Percentage != 35 {
		t.Errorf("after a report: message %q percentage %v, want 120/340 and 35", it.Message, it.Percentage)
	}

	progress(t, &tr, `"rustAnalyzer/Indexing"`, `{"kind":"end","message":"done"}`)
	wantTitles(t, &tr)
	if got := tr.Titles(); got != nil {
		t.Errorf("Titles() after the end = %q, want none", got)
	}
}

// 0 is a percentage. A begin that reports it must not read as one that reported none.
func TestProgressTracker_ZeroPercentageIsNotAbsent(t *testing.T) {
	var tr lsp.ProgressTracker
	progress(t, &tr, `1`, `{"kind":"begin","title":"Indexing","percentage":0}`)
	if it := tr.Active()[0]; it.Percentage == nil || *it.Percentage != 0 {
		t.Errorf("percentage = %v, want a present 0", it.Percentage)
	}
	progress(t, &tr, `2`, `{"kind":"begin","title":"Loading"}`)
	if it := tr.Active()[1]; it.Percentage != nil {
		t.Errorf("percentage = %v, want absent", *it.Percentage)
	}
}

// Work that overlaps is tracked token by token, ended independently, and reads
// oldest first. Two tokens with one title name it once.
func TestProgressTracker_OverlappingWork(t *testing.T) {
	var tr lsp.ProgressTracker
	begin(t, &tr, `"a"`, "Roots Scanned")
	begin(t, &tr, `"b"`, "Indexing")
	begin(t, &tr, `"c"`, "Indexing")
	wantTitles(t, &tr, "Roots Scanned", "Indexing", "Indexing")
	if got := tr.Titles(); !slices.Equal(got, []string{"Roots Scanned", "Indexing"}) {
		t.Errorf("Titles() = %q, want each title once, oldest first", got)
	}

	progress(t, &tr, `"a"`, `{"kind":"end"}`)
	wantTitles(t, &tr, "Indexing", "Indexing")
	progress(t, &tr, `"b"`, `{"kind":"end"}`)
	wantTitles(t, &tr, "Indexing") // c is still going: one token ending must not clear the title
	progress(t, &tr, `"c"`, `{"kind":"end"}`)
	wantTitles(t, &tr)
}

// A token is `integer | string`, and 1 is not "1".
func TestProgressTracker_TokensAreTypedAndExact(t *testing.T) {
	var tr lsp.ProgressTracker
	begin(t, &tr, `1`, "integer")
	begin(t, &tr, `"1"`, "string")
	wantTitles(t, &tr, "integer", "string")
	progress(t, &tr, `1`, `{"kind":"end"}`)
	wantTitles(t, &tr, "string")
}

// What a misbehaving or merely unusual server can send, none of which may make
// plumb claim work it was never told of, or lose work it was.
func TestProgressTracker_OutOfOrderAndUnknownTokens(t *testing.T) {
	t.Run("a report for a token that never began names nothing", func(t *testing.T) {
		var tr lsp.ProgressTracker
		progress(t, &tr, `"ghost"`, `{"kind":"report","message":"3/9","percentage":33}`)
		wantTitles(t, &tr)
	})
	t.Run("an end for a token that never began is a no-op", func(t *testing.T) {
		var tr lsp.ProgressTracker
		begin(t, &tr, `"real"`, "Indexing")
		progress(t, &tr, `"ghost"`, `{"kind":"end"}`)
		wantTitles(t, &tr, "Indexing")
	})
	t.Run("a report after the end does not bring the work back", func(t *testing.T) {
		var tr lsp.ProgressTracker
		begin(t, &tr, `"a"`, "Indexing")
		progress(t, &tr, `"a"`, `{"kind":"end"}`)
		progress(t, &tr, `"a"`, `{"kind":"report","message":"late"}`)
		wantTitles(t, &tr)
	})
	t.Run("an end twice is harmless", func(t *testing.T) {
		var tr lsp.ProgressTracker
		begin(t, &tr, `"a"`, "Indexing")
		progress(t, &tr, `"a"`, `{"kind":"end"}`)
		progress(t, &tr, `"a"`, `{"kind":"end"}`)
		wantTitles(t, &tr)
	})
	t.Run("a second begin on a live token restarts it", func(t *testing.T) {
		var tr lsp.ProgressTracker
		begin(t, &tr, `"a"`, "Indexing")
		begin(t, &tr, `"a"`, "Loading packages")
		wantTitles(t, &tr, "Loading packages")
		progress(t, &tr, `"a"`, `{"kind":"end"}`)
		wantTitles(t, &tr)
	})
	t.Run("a begin without a title is still work, under a name plumb gives it", func(t *testing.T) {
		var tr lsp.ProgressTracker
		progress(t, &tr, `"a"`, `{"kind":"begin"}`)
		if got := titles(&tr); len(got) != 1 || got[0] == "" {
			t.Errorf("active work = %q, want one entry with a non-empty title", got)
		}
	})
}

// $/progress also carries partial results, and the tracker is subscribed beside
// handlers for every other notification: none of those may disturb it.
func TestProgressTracker_IgnoresWhatIsNotWorkDoneProgress(t *testing.T) {
	var tr lsp.ProgressTracker
	begin(t, &tr, `"a"`, "Indexing")

	tr.Handle(protocol.MethodPublishDiagnostics, json.RawMessage(`{"uri":"file:///x","diagnostics":[]}`))
	tr.Handle(protocol.MethodProgress, json.RawMessage(`not json`))
	tr.Handle(protocol.MethodProgress, json.RawMessage(`{"value":{"kind":"end"}}`))                    // no token
	tr.Handle(protocol.MethodProgress, json.RawMessage(`{"token":"a"}`))                               // no value
	tr.Handle(protocol.MethodProgress, json.RawMessage(`{"token":"a","value":[{"uri":"file:///x"}]}`)) // a partial result
	tr.Handle(protocol.MethodProgress, json.RawMessage(`{"token":"a","value":{"kind":"unheard-of"}}`))
	tr.Handle(protocol.MethodProgress, nil)
	wantTitles(t, &tr, "Indexing")

	// The control, in the other direction: those same shapes on a tracker with
	// nothing active create nothing.
	var empty lsp.ProgressTracker
	empty.Handle(protocol.MethodProgress, json.RawMessage(`{"token":"a","value":[{"uri":"file:///x"}]}`))
	empty.Handle(protocol.MethodProgress, json.RawMessage(`{"token":"a","value":{"kind":"unheard-of","title":"x"}}`))
	wantTitles(t, &empty)
}

// rust-analyzer reports its `cargo check` as progress after every save. That is
// not indexing and does not stop the server answering, so it is not counted: a
// banner would otherwise call a ready server "still indexing" for as long as the
// build ran. The tokens and titles are the ones rust-analyzer 1.100 sends, and the
// control is its own indexing work, which must still count.
func TestProgressTracker_IgnoresTheBackgroundBuildCheck(t *testing.T) {
	var tr lsp.ProgressTracker
	begin(t, &tr, `"rust-analyzer/flycheck/0"`, "cargo check")
	progress(t, &tr, `"rust-analyzer/flycheck/0"`, `{"kind":"report","message":"demo"}`)
	wantTitles(t, &tr)
	wantCheck(t, &tr, true)

	begin(t, &tr, `"rustAnalyzer/cachePriming"`, "Indexing")
	begin(t, &tr, `"rust-analyzer/flycheck/1"`, "cargo check")
	wantTitles(t, &tr, "Indexing")
	wantCheck(t, &tr, true)

	progress(t, &tr, `"rust-analyzer/flycheck/1"`, `{"kind":"end"}`)
	wantTitles(t, &tr, "Indexing")
	wantCheck(t, &tr, true) // flycheck/0 was begun and never ended

	progress(t, &tr, `"rust-analyzer/flycheck/0"`, `{"kind":"end"}`)
	wantCheck(t, &tr, false)

	// The prefix is the whole token: a server whose own token merely resembles it,
	// or an integer token, is counted as indexing work, not as a check.
	begin(t, &tr, `"flycheck/0"`, "Checking")
	begin(t, &tr, `7`, "Loading")
	wantTitles(t, &tr, "Indexing", "Checking", "Loading")
	wantCheck(t, &tr, false)
}

// wantCheck fails unless the tracker reports the background check state want.
func wantCheck(t *testing.T, tr *lsp.ProgressTracker, want bool) {
	t.Helper()
	if got := tr.CheckActive(); got != want {
		t.Errorf("CheckActive() = %v, want %v", got, want)
	}
}

// A replaced server process never ends what it began.
func TestProgressTracker_ResetForgetsEverything(t *testing.T) {
	var tr lsp.ProgressTracker
	begin(t, &tr, `"a"`, "Indexing")
	begin(t, &tr, `"b"`, "Roots Scanned")
	begin(t, &tr, `"rust-analyzer/flycheck/0"`, "cargo check")
	wantCheck(t, &tr, true)
	tr.Reset()
	wantTitles(t, &tr)
	wantCheck(t, &tr, false)

	begin(t, &tr, `"a"`, "Indexing") // the new process reuses a token name
	wantTitles(t, &tr, "Indexing")
}

// A server that never ends its work cannot grow the tracker without bound, and
// what is dropped is the oldest, so the work most likely still going is kept.
func TestProgressTracker_NeverEndingWorkIsBounded(t *testing.T) {
	var tr lsp.ProgressTracker
	const n = 500
	for i := range n {
		begin(t, &tr, strconv.Itoa(i), fmt.Sprintf("work %d", i))
	}
	got := titles(&tr)
	if len(got) >= n {
		t.Fatalf("tracker holds %d of %d unfinished tokens: no bound", len(got), n)
	}
	if last := fmt.Sprintf("work %d", n-1); got[len(got)-1] != last {
		t.Errorf("the newest work %q was dropped; tracker ends at %q", last, got[len(got)-1])
	}
	if slices.Contains(got, "work 0") {
		t.Error("the oldest work was kept over newer work")
	}
}

// Handle runs on the connection's notification goroutine while tools read from
// theirs; run with -race.
func TestProgressTracker_ConcurrentUse(t *testing.T) {
	var tr lsp.ProgressTracker
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Go(func() {
			for i := range 200 {
				tok := fmt.Sprintf(`"g%d-%d"`, g, i%5)
				begin(t, &tr, tok, "Indexing")
				_ = tr.Titles()
				progress(t, &tr, tok, `{"kind":"end"}`)
			}
		})
	}
	wg.Go(func() {
		for range 200 {
			_ = tr.Active()
			tr.Reset()
		}
	})
	wg.Wait()
}
