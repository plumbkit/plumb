package tools

// Tests of which files of a memory directory the audit reads, and how it says so
// when it leaves one out: a file over the size cap, a long list of them, and the
// wording of the limits that count the memories it could not date.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/memory"
)

// memoryOfSize is a valid memory whose file is exactly size bytes.
func memoryOfSize(size int) string {
	head := "---\nname: sized\nmetadata:\n  type: project\n  modified: 2026-04-01T00:00:00Z\n---\n\n`src/app.go` holds the app.\n"
	return head + strings.Repeat("x", size-len(head)-1) + "\n"
}

func TestMemoryAudit_AMemoryOverTheSizeCapIsLeftOutAndListed(t *testing.T) {
	f := changedRepo(t)
	f.rawMemory("huge", memoryOfSize(maxAuditMemoryBytes+1))
	f.rawMemory("at-cap", memoryOfSize(maxAuditMemoryBytes))
	rep := f.auditWith(f.atNow())

	for _, e := range rep.Entries {
		if e.Name == "huge" {
			t.Errorf("a memory over the cap is not read, so it has no verdict: %+v", e)
		}
	}
	if !limitMentions(rep, "workspace/huge.md (larger than 1048576 bytes)") || !limitMentions(rep, "1 memory file could not be read and was left out") {
		t.Errorf("the file over the cap must be named in the limits with its cause: %v", rep.Limits)
	}
	if rep.Sources[0].Unreadable != 1 {
		t.Errorf("one unreadable memory, got %+v", rep.Sources[0])
	}
	// Control, the other direction: a file exactly at the cap is read and judged.
	if e := entryOf(t, rep, "at-cap"); e.Verdict != memory.VerdictOK {
		t.Errorf("a memory exactly at the cap is read in full: %s (%s)", e.Verdict, e.Reason)
	}
	if limitMentions(rep, "at-cap") {
		t.Errorf("control: a memory at the cap must not be listed as unreadable: %v", rep.Limits)
	}
}

func TestMemoryAudit_TheUnreadableListIsBoundedAndSaysSo(t *testing.T) {
	list := func(t *testing.T, n int) memory.AuditReport {
		t.Helper()
		f := changedRepo(t)
		f.datedMemory("good", "2026-04-01T00:00:00Z", "", "`src/app.go` holds the app.")
		for i := range n {
			link := filepath.Join(f.memoryDir(), fmt.Sprintf("dangling-%02d.md", i))
			if err := os.Symlink(filepath.Join(f.root, "no-such-target"), link); err != nil {
				t.Skipf("cannot make a symlink here: %v", err)
			}
		}
		return f.auditWith(f.atNow())
	}

	rep := list(t, maxAuditListed+3)
	line := ""
	for _, l := range rep.Limits {
		if strings.Contains(l, "could not be read") {
			line = l
		}
	}
	if !strings.Contains(line, "dangling-00.md") || !strings.Contains(line, fmt.Sprintf("dangling-%02d.md", maxAuditListed-1)) ||
		strings.Contains(line, fmt.Sprintf("dangling-%02d.md", maxAuditListed)) || !strings.Contains(line, "and 3 more") {
		t.Errorf("the line must name the first %d files and count the other 3: %q", maxAuditListed, line)
	}
	if !strings.Contains(line, fmt.Sprintf("%d memory files could not be read", maxAuditListed+3)) {
		t.Errorf("the count in the line is the whole count: %q", line)
	}
	if rep.Sources[0].Unreadable != maxAuditListed+3 {
		t.Errorf("the source's count is exact, not cut: %+v", rep.Sources[0])
	}

	// Control, the other direction: a list that fits is whole and says nothing of more.
	for _, l := range list(t, maxAuditListed).Limits {
		if strings.Contains(l, "could not be read") && (strings.Contains(l, "more") || !strings.Contains(l, fmt.Sprintf("dangling-%02d.md", maxAuditListed-1))) {
			t.Errorf("a list within the bound is named in full: %q", l)
		}
	}
}

func TestMemoryAudit_NoUsableDateLimitAgreesInNumber(t *testing.T) {
	one := changedRepo(t)
	one.datedMemory("a", "2099-01-01T00:00:00Z", "", "`src/app.go` holds the app.")
	one.setMtime("a", longAhead)
	if !limitMentions(one.auditWith(one.atNow()), "1 memory has no usable date (every date it carries is in the future): it cannot be compared with history and is undetermined") {
		t.Errorf("one memory reads in the singular: %v", one.auditWith(one.atNow()).Limits)
	}

	two := changedRepo(t)
	for _, n := range []string{"a", "b"} {
		two.datedMemory(n, "2099-01-01T00:00:00Z", "", "`src/app.go` holds the app.")
		two.setMtime(n, longAhead)
	}
	if !limitMentions(two.auditWith(two.atNow()), "2 memories have no usable date (every date they carry is in the future): they cannot be compared with history and are undetermined") {
		t.Errorf("two memories read in the plural: %v", two.auditWith(two.atNow()).Limits)
	}
}

func TestMemoryAudit_TheReasonForNoUsableDateIsNotRepeated(t *testing.T) {
	f := changedRepo(t)
	f.datedMemory("future", "2099-01-01T00:00:00Z", "", "`src/app.go` holds the app.")
	f.setMtime("future", longAhead)
	e := entryOf(t, f.auditWith(f.atNow()), "future")
	if n := strings.Count(e.Reason, "no usable date"); n != 1 {
		t.Errorf("the reason says \"no usable date\" %d times, want once: %q", n, e.Reason)
	}
	if !strings.Contains(e.Reason, "(metadata.modified, file mtime (unreliable) in the future)") {
		t.Errorf("the reason must still give the cause: %q", e.Reason)
	}
}
