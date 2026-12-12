//go:build unix

package tools

// A memory directory is a place a user, a sync tool or a repository fills, so a
// file named `*.md` in it may be a named pipe or a device. Reading one blocks
// forever or never ends; the audit must skip it as unreadable and go on.

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/memory"
)

func TestMemoryAudit_ANonRegularMemoryFileIsSkippedNotRead(t *testing.T) {
	f := changedRepo(t)
	f.datedMemory("good", "2026-04-01T00:00:00Z", "", "`src/app.go` holds the app.")
	pipe := filepath.Join(f.memoryDir(), "pipe.md")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Skipf("cannot make a named pipe here: %v", err)
	}
	want := map[string]string{"workspace/pipe.md (not a regular file)": ""}
	if _, err := os.Stat("/dev/zero"); err == nil {
		if err := os.Symlink("/dev/zero", filepath.Join(f.memoryDir(), "zero.md")); err != nil {
			t.Fatal(err)
		}
		want["workspace/zero.md (not a regular file)"] = ""
	}

	type result struct {
		rep memory.AuditReport
		err error
	}
	done := make(chan result, 1)
	go func() {
		rep, err := RunMemoryAudit(context.Background(), f.atNow())
		done <- result{rep, err}
	}()
	var rep memory.AuditReport
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("RunMemoryAudit: %v", r.err)
		}
		rep = r.rep
	case <-time.After(20 * time.Second):
		// Free the reader stuck opening the pipe so the test binary can exit.
		if w, err := os.OpenFile(pipe, os.O_RDWR, 0); err == nil {
			_ = w.Close()
		}
		t.Fatal("the audit is still reading after 20s: a named pipe called pipe.md must be skipped, not opened")
	}

	for fragment := range want {
		if !limitMentions(rep, fragment) {
			t.Errorf("a file that is not a regular file is named in the limits with its cause (%q): %v", fragment, rep.Limits)
		}
	}
	if rep.Sources[0].Unreadable != len(want) {
		t.Errorf("source counts = %+v, want %d unreadable", rep.Sources[0], len(want))
	}
	for _, e := range rep.Entries {
		if e.Name == "pipe" || e.Name == "zero" {
			t.Errorf("a non-regular file has no verdict: %+v", e)
		}
	}
	// Control: the regular memory beside them is audited as ever.
	if e := entryOf(t, rep, "good"); e.Verdict != memory.VerdictOK {
		t.Errorf("the readable memory is still audited: %s (%s)", e.Verdict, e.Reason)
	}
}
