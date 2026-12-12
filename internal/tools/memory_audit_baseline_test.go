package tools

// Tests of what a memory's own date can and cannot prove: a date in the future,
// a file modification time, the injected clock, and --since. Each has a control
// that goes the other way, so a test that passes because the subject is absent
// does not pass here.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/memory"
)

var (
	// auditNow is the clock the tests in this file run under: after every fixture
	// commit, so a memory dated in 2026 is in the past and one in 2099 in the future.
	auditNow  = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	longAhead = time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
)

// atNow is a request with the clock pinned to auditNow.
func (f *auditFixture) atNow() MemoryAuditRequest {
	req := f.request()
	req.Now = func() time.Time { return auditNow }
	return req
}

// setMtime sets the modification time of a memory file.
func (f *auditFixture) setMtime(name string, at time.Time) {
	f.t.Helper()
	if err := os.Chtimes(filepath.Join(f.memoryDir(), name+".md"), at, at); err != nil {
		f.t.Fatal(err)
	}
}

// datedMemory is a memory with the given header dates (either may be empty).
func (f *auditFixture) datedMemory(name, modified, created, body string) {
	f.t.Helper()
	var hdr strings.Builder
	hdr.WriteString("---\nname: " + name + "\nmetadata:\n  type: project\n")
	if modified != "" {
		hdr.WriteString("  modified: " + modified + "\n")
	}
	if created != "" {
		hdr.WriteString("  created_at: " + created + "\n")
	}
	hdr.WriteString("---\n\n" + body + "\n")
	f.rawMemory(name, hdr.String())
}

func TestMemoryAudit_FutureHeaderDateIsPassedOver(t *testing.T) {
	f := changedRepo(t) // src/app.go changed on 2026-03-01 and 2026-03-05
	body := "`src/app.go` holds the app."
	f.datedMemory("future-modified", "2099-01-01T00:00:00Z", "2026-02-01T00:00:00Z", body)
	f.datedMemory("past-modified", "2026-04-01T00:00:00Z", "2026-02-01T00:00:00Z", body)
	rep := f.auditWith(f.atNow())

	e := entryOf(t, rep, "future-modified")
	if e.Verdict != memory.VerdictSuspect {
		t.Fatalf("a modified date in 2099 must be passed over for created_at (which predates the changes): %s (%s), baseline %q from %q", e.Verdict, e.Reason, e.Baseline, e.BaselineSource)
	}
	if e.Baseline != "2026-02-01T00:00:00Z" || !strings.HasPrefix(e.BaselineSource, memory.BaselineCreated) || !strings.Contains(e.BaselineSource, memory.BaselineModified+" in the future, ignored") {
		t.Errorf("the baseline must be created_at, and say modified was ignored: %q from %q", e.Baseline, e.BaselineSource)
	}
	// Control, the other direction: a modified date in the past is used as it is,
	// and after the changes it makes the memory ok.
	if c := entryOf(t, rep, "past-modified"); c.Verdict != memory.VerdictOK || c.Baseline != "2026-04-01T00:00:00Z" {
		t.Errorf("control: a past modified date must stand, got %s (%s) from %q", c.Verdict, c.Reason, c.Baseline)
	}
}

func TestMemoryAudit_FutureDatesFallThroughToTheFirstCommit(t *testing.T) {
	f := changedRepo(t)
	f.datedMemory("tracked", "2099-01-01T00:00:00Z", "2099-02-01T00:00:00Z", "`src/app.go` holds the app.")
	f.setMtime("tracked", longAhead)
	f.commitMemories("2026-04-10T12:00:00Z", "add the memory")
	rep := f.auditWith(f.atNow())

	e := entryOf(t, rep, "tracked")
	if !strings.HasPrefix(e.BaselineSource, memory.BaselineGit) || e.Baseline != "2026-04-10T12:00:00Z" {
		t.Fatalf("with both header dates and the mtime in the future the first commit is the baseline: %q from %q", e.Baseline, e.BaselineSource)
	}
	if e.Verdict != memory.VerdictOK {
		t.Errorf("added after every change, it is ok: %s (%s)", e.Verdict, e.Reason)
	}
}

func TestMemoryAudit_EveryDateInTheFutureIsUndetermined(t *testing.T) {
	f := changedRepo(t)
	body := "`src/app.go` holds the app."
	f.datedMemory("all-future", "2099-01-01T00:00:00Z", "", body)
	f.setMtime("all-future", longAhead) // untracked, so there is no first commit either
	f.datedMemory("future-and-gone", "2099-01-01T00:00:00Z", "", "`src/deleted.go` and `src/app.go`")
	f.setMtime("future-and-gone", longAhead)
	f.datedMemory("dated", "2026-04-01T00:00:00Z", "", body)
	rep := f.auditWith(f.atNow())

	e := entryOf(t, rep, "all-future")
	if e.Verdict != memory.VerdictUndetermined || !strings.Contains(e.Reason, "no usable date") {
		t.Fatalf("a memory whose every date is in the future must be undetermined with the cause: %s (%s)", e.Verdict, e.Reason)
	}
	if e.Baseline != "" || !strings.HasPrefix(e.BaselineSource, memory.BaselineNone) || !strings.Contains(e.BaselineSource, "in the future") {
		t.Errorf("no baseline to show, and the source says why: %q from %q", e.Baseline, e.BaselineSource)
	}
	if a := anchorOf(t, e, memory.AnchorFile, "src/app.go"); a.State != memory.StateUndetermined || a.Commits != 0 {
		t.Errorf("an anchor cannot be compared with a date the memory lacks: %+v", a)
	}
	// What does not depend on the date still stands.
	if g := entryOf(t, rep, "future-and-gone"); g.Verdict != memory.VerdictUnresolved {
		t.Errorf("a deleted path is unresolved whatever the memory's date: %s (%s)", g.Verdict, g.Reason)
	}
	if !limitMentions(rep, "2 memories have no usable date") {
		t.Errorf("the limits must count the memories with no usable date: %v", rep.Limits)
	}
	// Control: the same body with a date in the past is judged, and is ok.
	if c := entryOf(t, rep, "dated"); c.Verdict != memory.VerdictOK {
		t.Errorf("control: a dated memory is ok, got %s (%s)", c.Verdict, c.Reason)
	}
}

// A memory with no usable date is compared with no history, so it must not move
// the start of the history pass. Read as the zero time it would pull the pass
// back to year 0, which git does not read as a date: the pass would come back
// empty and every dated memory after it would find its changed anchor unchanged
// and read ok.
func TestMemoryAudit_AMemoryWithNoDateDoesNotMoveTheHistoryWindow(t *testing.T) {
	f := changedRepo(t)
	// "a-" sorts, and so is prepared, before "z-".
	f.datedMemory("a-no-date", "2099-01-01T00:00:00Z", "", "`src/app.go` holds the app.")
	f.setMtime("a-no-date", longAhead)
	f.datedMemory("z-dated", "2026-02-01T00:00:00Z", "", "`src/app.go` holds the app.")

	var counter countingRunner
	rep, err := runMemoryAudit(context.Background(), f.atNow(), counter.run)
	if err != nil {
		t.Fatal(err)
	}

	const want = "--since=2026-01-31T23:59:59Z" // a second before the one dated memory's baseline
	passes := 0
	for _, call := range counter.calls {
		if strings.HasPrefix(call, "log ") && strings.Contains(call, "--name-only") && !strings.Contains(call, "--diff-filter=A") {
			passes++
			if !strings.Contains(call, want) {
				t.Errorf("the history pass must start at the earliest usable baseline (%s): %s", want, call)
			}
		}
	}
	if passes != 1 {
		t.Errorf("want one history pass, saw %d: %v", passes, counter.calls)
	}
	if e := entryOf(t, rep, "z-dated"); e.Verdict != memory.VerdictSuspect {
		t.Errorf("the dated memory's changed anchor must still be seen: %s (%s)", e.Verdict, e.Reason)
	}
	if a := anchorOf(t, entryOf(t, rep, "z-dated"), memory.AnchorFile, "src/app.go"); a.Commits != 2 {
		t.Errorf("both later commits must be counted, got %d", a.Commits)
	}
	// Control: the undated memory beside it is undetermined, as ever.
	if e := entryOf(t, rep, "a-no-date"); e.Verdict != memory.VerdictUndetermined {
		t.Errorf("control: a memory with no usable date is undetermined: %s (%s)", e.Verdict, e.Reason)
	}

	// Control, the other direction: with only undated memories nothing asks for
	// history, so none is read.
	g := changedRepo(t)
	g.datedMemory("only-undated", "2099-01-01T00:00:00Z", "", "`src/app.go` holds the app.")
	g.setMtime("only-undated", longAhead)
	var quiet countingRunner
	if _, err := runMemoryAudit(context.Background(), g.atNow(), quiet.run); err != nil {
		t.Fatal(err)
	}
	// The first-commit lookup is also a `log --name-only`; the history pass is the other.
	if n := quiet.count("log", "--name-only") - quiet.count("log", "--diff-filter=A"); n != 0 {
		t.Errorf("no memory has a date to compare from, so no history pass: %v", quiet.calls)
	}
}

func TestMemoryAudit_TheInjectedClockDecidesWhatIsTheFuture(t *testing.T) {
	f := changedRepo(t)
	f.datedMemory("april", "2026-04-01T00:00:00Z", "", "`src/app.go` holds the app.")
	f.setMtime("april", longAhead)

	// With the clock before April, an April date is in the future: nothing to go on.
	early := f.request()
	early.Now = func() time.Time { return time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC) }
	if e := entryOf(t, f.auditWith(early), "april"); e.Verdict != memory.VerdictUndetermined || !strings.Contains(e.Reason, "no usable date") {
		t.Errorf("a date after the injected clock is in the future: %s (%s)", e.Verdict, e.Reason)
	}
	// Control: with the clock after April the same memory is dated and ok.
	if e := entryOf(t, f.auditWith(f.atNow()), "april"); e.Verdict != memory.VerdictOK {
		t.Errorf("control: with the clock after the date, the memory is judged: %s (%s)", e.Verdict, e.Reason)
	}
	// The boundary: a date exactly at the clock is usable, one second after is not.
	at := f.request()
	at.Now = func() time.Time { return time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC) }
	if e := entryOf(t, f.auditWith(at), "april"); e.Verdict != memory.VerdictOK {
		t.Errorf("a date exactly now is usable: %s (%s)", e.Verdict, e.Reason)
	}
	justBefore := f.request()
	justBefore.Now = func() time.Time { return time.Date(2026, 3, 31, 23, 59, 59, 0, time.UTC) }
	if e := entryOf(t, f.auditWith(justBefore), "april"); e.Verdict != memory.VerdictUndetermined {
		t.Errorf("a date one second after now is not usable: %s (%s)", e.Verdict, e.Reason)
	}
}

func TestMemoryAudit_SinceInTheFutureIsRefused(t *testing.T) {
	f := changedRepo(t)
	f.datedMemory("m", "2026-02-01T00:00:00Z", "", "`src/app.go` holds the app.")

	for _, since := range []time.Time{auditNow.Add(time.Second), longAhead} {
		req := f.atNow()
		req.Since = since
		_, err := RunMemoryAudit(t.Context(), req)
		if err == nil || !strings.Contains(err.Error(), "--since") || !strings.Contains(err.Error(), "in the future") {
			t.Errorf("--since %v is after now and must be refused with a clear error, got %v", since, err)
		}
	}
	// Control: --since exactly now, and one in the past, run.
	for _, since := range []time.Time{auditNow, auditNow.Add(-time.Hour)} {
		req := f.atNow()
		req.Since = since
		if _, err := RunMemoryAudit(t.Context(), req); err != nil {
			t.Errorf("--since %v is not in the future and must run: %v", since, err)
		}
	}
}

func TestMemoryAudit_FileModificationTimeNeverMakesAMemoryOK(t *testing.T) {
	f := changedRepo(t)
	body := "`src/app.go` holds the app."
	f.rawMemory("mtime-new", "---\nname: mtime-new\n---\n"+body+"\n")
	f.setMtime("mtime-new", time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)) // after the changes
	f.rawMemory("mtime-old", "---\nname: mtime-old\n---\n"+body+"\n")
	f.setMtime("mtime-old", time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)) // before them
	f.datedMemory("header-new", "2026-04-01T00:00:00Z", "", body)
	rep := f.auditWith(f.atNow())

	e := entryOf(t, rep, "mtime-new")
	if e.Verdict != memory.VerdictUndetermined || !strings.Contains(e.Reason, "modification time is unreliable") {
		t.Errorf("an mtime baseline after every change must still not be ok: %s (%s)", e.Verdict, e.Reason)
	}
	if e.BaselineSource != memory.BaselineMtime {
		t.Errorf("the baseline is labelled as the mtime: %q", e.BaselineSource)
	}
	// Suspect stays suspect: a change after even an unreliable date is still a change.
	if o := entryOf(t, rep, "mtime-old"); o.Verdict != memory.VerdictSuspect {
		t.Errorf("an mtime baseline before the changes must still be suspect: %s (%s)", o.Verdict, o.Reason)
	}
	// Control: the same body dated in its header is ok.
	if c := entryOf(t, rep, "header-new"); c.Verdict != memory.VerdictOK {
		t.Errorf("control: a memory with its own date is ok: %s (%s)", c.Verdict, c.Reason)
	}
	if !limitMentions(rep, "2 memories have no date of their own") || !limitMentions(rep, "their baseline is the file modification time") {
		t.Errorf("the limits must count the mtime baselines in the plural: %v", rep.Limits)
	}
}

func TestMemoryAudit_OneMtimeBaselineIsSingular(t *testing.T) {
	f := changedRepo(t)
	f.rawMemory("lonely", "---\nname: lonely\n---\n`src/app.go`\n")
	f.setMtime("lonely", time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)) // before auditNow, or it would be in the future
	rep := f.auditWith(f.atNow())
	if !limitMentions(rep, "1 memory has no date of its own: its baseline is the file modification time") {
		t.Errorf("one memory reads \"has ... its own\": %v", rep.Limits)
	}
	for _, l := range rep.Limits {
		if strings.Contains(l, "memory have") || strings.Contains(l, "memories has") {
			t.Errorf("number disagrees with the verb: %q", l)
		}
	}
}

func TestMemoryAudit_AnUnreadableMemoryIsSkippedAndListed(t *testing.T) {
	f := changedRepo(t)
	f.datedMemory("good", "2026-04-01T00:00:00Z", "", "`src/app.go` holds the app.")
	if err := os.Symlink(filepath.Join(f.root, "no-such-target.md"), filepath.Join(f.memoryDir(), "dangling.md")); err != nil {
		t.Skipf("cannot make a symlink here: %v", err)
	}
	rep := f.auditWith(f.atNow()) // fails the test on an error: one bad file is not a failed audit

	if e := entryOf(t, rep, "good"); e.Verdict != memory.VerdictOK {
		t.Errorf("the readable memory is still audited: %s (%s)", e.Verdict, e.Reason)
	}
	for _, e := range rep.Entries {
		if e.Name == "dangling" {
			t.Errorf("an unreadable file has no verdict: %+v", e)
		}
	}
	if !limitMentions(rep, "workspace/dangling.md (no such file or directory)") || !limitMentions(rep, "1 memory file could not be read and was left out") {
		t.Errorf("the unreadable file must be named in the limits with its cause: %v", rep.Limits)
	}
	if rep.Sources[0].Memories != 1 || rep.Sources[0].Unreadable != 1 {
		t.Errorf("source counts = %+v, want one memory and one unreadable", rep.Sources[0])
	}
	// Control: without the bad file nothing is reported as unreadable.
	if err := os.Remove(filepath.Join(f.memoryDir(), "dangling.md")); err != nil {
		t.Fatal(err)
	}
	clean := f.auditWith(f.atNow())
	if limitMentions(clean, "could not be read") || clean.Sources[0].Unreadable != 0 {
		t.Errorf("control: no unreadable file, no notice: %v %+v", clean.Limits, clean.Sources[0])
	}
}

func TestMemoryAudit_APermissionDeniedMemoryIsSkippedAndListed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file whatever its mode")
	}
	f := changedRepo(t)
	f.datedMemory("good", "2026-04-01T00:00:00Z", "", "`src/app.go` holds the app.")
	f.datedMemory("locked", "2026-04-01T00:00:00Z", "", "`src/app.go` holds the app.")
	locked := filepath.Join(f.memoryDir(), "locked.md")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o644) })
	rep := f.auditWith(f.atNow())
	if !limitMentions(rep, "workspace/locked.md (permission denied)") {
		t.Errorf("a permission failure is listed with its cause: %v", rep.Limits)
	}
	if e := entryOf(t, rep, "good"); e.Verdict != memory.VerdictOK {
		t.Errorf("the readable memory is still audited: %s (%s)", e.Verdict, e.Reason)
	}
}

func TestMemoryAudit_SuspectsComeBusiestFirst(t *testing.T) {
	f := changedRepo(t) // app.go: two commits after February
	f.write("src/other.go", "package src\n\nfunc Other() { _ = 1 }\n")
	f.commit("2026-03-10T12:00:00Z", "change other") // other.go: one
	f.datedMemory("a-light", "2026-02-01T00:00:00Z", "", "`src/other.go` is small.")
	f.datedMemory("m-both", "2026-02-01T00:00:00Z", "", "`src/other.go` and `src/app.go`.")
	f.datedMemory("z-heavy", "2026-02-01T00:00:00Z", "", "`src/app.go` holds the app.")
	rep := f.auditWith(f.atNow())

	var suspects []string
	for _, e := range rep.Entries {
		if e.Verdict == memory.VerdictSuspect {
			suspects = append(suspects, e.Name)
		}
	}
	// z-heavy and m-both have a busiest anchor of 2; a-light of 1. Within the tie, by name.
	if got := strings.Join(suspects, ","); got != "m-both,z-heavy,a-light" {
		t.Errorf("suspects = %s; want busiest anchor first, then by name (m-both,z-heavy,a-light)", got)
	}
}
