package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestFindReplace_CapDoesNotFailTheFilesAlreadyClaimed: find_replace cancels its
// workers' context once max_files writes have been claimed, to stop claiming more.
// The files already claimed still write, and each asks git whether it is dirty
// first. Run under the cancelled context, that `git status` was killed, the guard
// failed closed for a check that never ran, and a call that had done its job came
// back as a refusal. The workers in a plain directory never see this, because
// outside a repository a failed check is not refused; it needs a work tree, a cap
// below the file count, and the files committed and clean, so the guard really
// asks git.
//
// Run with -count, since which in-flight file meets the cancellation is a race: a
// pass here is the claimed files all being let through, every time.
func TestFindReplace_CapDoesNotFailTheFilesAlreadyClaimed(t *testing.T) {
	const total, maxN = 60, 3
	repo := initGitRepo(t)
	names := make([]string, total)
	for i := range names {
		names[i] = fmt.Sprintf("f%03d.txt", i)
	}
	writeCommitted(t, repo, "xx\n", names...)

	dryRun := false
	args, err := json.Marshal(map[string]any{
		"path": repo, "pattern": "xx", "replacement": "yy", "dry_run": dryRun, "max_files": maxN,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewFindReplace().Execute(context.Background(), args); err != nil {
		t.Fatalf("find_replace refused files it had already claimed under max_files=%d: %v", maxN, err)
	}

	written := 0
	for _, n := range names {
		data, err := os.ReadFile(filepath.Join(repo, n))
		if err != nil {
			t.Fatal(err)
		}
		switch string(data) {
		case "yy\n":
			written++
		case "xx\n":
		default:
			t.Errorf("%s holds %q", n, data)
		}
	}
	if written != maxN {
		t.Errorf("wrote %d files, want exactly %d", written, maxN)
	}
}
