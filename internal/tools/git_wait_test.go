package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// waitRepo is a repository with a staged file and a pre-commit hook that sleeps for
// hookSleep seconds, and a tool whose foreground deadline is detach. The deadline is
// read through the returned pointer on every call, so a test can change it between
// calls the way a policy reload would.
func waitRepo(t *testing.T, hookSleep int, detach time.Duration) (dir, root string, tool *Git, deadline *atomic.Int64) {
	t.Helper()
	requireGit(t)
	dir = initTestRepo(t)
	writePreCommitHook(t, dir, "hook done", hookSleep, 0)
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	deadline = new(atomic.Int64)
	deadline.Store(int64(detach))
	tool = NewGit(WriteDeps{}, func() GitPolicy {
		return GitPolicy{AllowWrites: true, WriteTimeout: 30 * time.Second, DetachAfter: time.Duration(deadline.Load())}
	}).WithSession(func() string { return "sess-a" }, func() string { return "alpha" })
	if _, err := callGit(t, tool, map[string]any{"subcommand": "add", "files": []string{"f.txt"}, "repo": dir}); err != nil {
		t.Fatalf("git add: %v", err)
	}
	var err error
	if root, err = findGitRoot(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = waitGitBackground(ctx, root)
		gitBackgroundOps.Delete(root)
	})
	return dir, root, tool, deadline
}

// A commit that detaches has to say how to wait for it: this is the sentence an agent
// reads at the moment it would otherwise retry, or poll with reads that do not wait.
func TestGit_DetachMessageSaysHowToWaitAndFetchTheOutcome(t *testing.T) {
	dir, _, tool, _ := waitRepo(t, 3, 500*time.Millisecond)
	out, err := callGit(t, tool, map[string]any{"subcommand": "commit", "message": "slow", "repo": dir})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"TO WAIT for it: call git again with wait:true and a read",
		`subcommand "status"`,
		"landed as <sha>",
		"pass wait:true on the commit itself",
		"[git] write_timeout",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the detach message should contain %q, got:\n%s", want, out)
		}
	}
}

// wait:true on a read joins the detached write: it waits (a bounded time per call),
// and the call that sees it finish leads with where it landed.
func TestGit_ReadWithWaitJoinsTheDetachedCommit(t *testing.T) {
	dir, _, tool, deadline := waitRepo(t, 4, 500*time.Millisecond)
	head0 := gitRevParse(t, dir, "HEAD")
	if out, err := callGit(t, tool, map[string]any{"subcommand": "commit", "message": "joined", "repo": dir}); err != nil || !strings.Contains(out, "STILL RUNNING") {
		t.Fatalf("setup: the commit should detach: %v\n%s", err, out)
	}
	deadline.Store(int64(time.Second)) // each join waits up to a second

	var calls int
	var landed string
	for ; calls < 12 && landed == ""; calls++ {
		start := time.Now()
		out, err := callGit(t, tool, map[string]any{"subcommand": "status", "args": []string{"--short"}, "wait": true, "repo": dir})
		if err != nil {
			t.Fatalf("a read with wait:true must not fail while a write runs: %v", err)
		}
		if took := time.Since(start); took > 4*time.Second {
			t.Fatalf("one join took %s; each is bounded by the foreground deadline (1s)", took)
		}
		switch {
		case strings.Contains(out, "landed as "):
			landed = out
		case !strings.Contains(out, "still running in the background"):
			t.Fatalf("a join that ended early must say the write is still running, got:\n%s", out)
		}
	}
	if landed == "" {
		t.Fatal("repeating wait:true never reported the commit's outcome")
	}
	if calls < 2 {
		t.Errorf("a 4s hook cannot finish inside one 1s join; got the outcome on call %d", calls)
	}
	if gitRevParse(t, dir, "HEAD") == head0 || !strings.Contains(landed, "joined") {
		t.Errorf("the outcome should name the commit that landed:\n%s", landed)
	}
}

// A write left running belongs to a session, and a peer that finds it needs to know
// whose before deciding whether to wait for it or to ask: every message that
// describes the op, whether a read's note or a write's refusal, names that session.
func TestGit_BackgroundNoteNamesTheSessionThatStartedIt(t *testing.T) {
	dir, _, tool, _ := waitRepo(t, 4, 500*time.Millisecond)
	if out, err := callGit(t, tool, map[string]any{"subcommand": "commit", "message": "slow", "repo": dir}); err != nil || !strings.Contains(out, "STILL RUNNING") {
		t.Fatalf("setup: the commit should detach: %v\n%s", err, out)
	}
	peer := NewGit(WriteDeps{}, func() GitPolicy {
		return GitPolicy{AllowWrites: true, WriteTimeout: 30 * time.Second, DetachAfter: 500 * time.Millisecond}
	}).WithSession(func() string { return "sess-b" }, func() string { return "beta" })

	out, err := callGit(t, peer, map[string]any{"subcommand": "status", "args": []string{"--short"}, "repo": dir})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "still running in the background") || !strings.Contains(out, "by session alpha") {
		t.Errorf("a peer's read should be told whose write is running:\n%s", out)
	}

	_, err = callGit(t, peer, map[string]any{"subcommand": "commit", "message": "mine", "repo": dir})
	if err == nil || !strings.Contains(err.Error(), "by session alpha") {
		t.Errorf("a peer's write is refused while it runs, and the refusal should name whose it is: %v", err)
	}
}

// The control: without wait a read answers at once and only notes the write.
func TestGit_ReadWithoutWaitDoesNotWait(t *testing.T) {
	dir, _, tool, deadline := waitRepo(t, 4, 500*time.Millisecond)
	if out, err := callGit(t, tool, map[string]any{"subcommand": "commit", "message": "slow", "repo": dir}); err != nil || !strings.Contains(out, "STILL RUNNING") {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	deadline.Store(int64(20 * time.Second))
	start := time.Now()
	out, err := callGit(t, tool, map[string]any{"subcommand": "status", "args": []string{"--short"}, "repo": dir})
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("a read without wait took %s; it must answer at once", took)
	}
	if !strings.Contains(out, "git status with wait:true waits for it") {
		t.Errorf("the note should say how to wait, got:\n%s", out)
	}
}

// A join gives way to a cancelled call at once; it never holds the client past it.
func TestGit_JoinEndsWhenTheCallIsCancelled(t *testing.T) {
	dir, _, tool, deadline := waitRepo(t, 5, 500*time.Millisecond)
	if out, err := callGit(t, tool, map[string]any{"subcommand": "commit", "message": "slow", "repo": dir}); err != nil || !strings.Contains(out, "STILL RUNNING") {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	deadline.Store(int64(30 * time.Second)) // far longer than the hook: only cancel can end the wait early
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	raw, err := json.Marshal(map[string]any{"subcommand": "status", "wait": true, "repo": dir})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, _ = tool.Execute(ctx, raw)
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("the join kept waiting %s after its call was cancelled", took)
	}
}

// A call that is waiting on purpose says so, so a client that counts progress as
// activity does not drop it: both for a commit waited out and for a read joining one.
func TestGit_WaitingCallsReportProgress(t *testing.T) {
	prev := gitHeartbeat
	gitHeartbeat = 80 * time.Millisecond
	t.Cleanup(func() { gitHeartbeat = prev })
	dir, _, tool, _ := waitRepo(t, 1, 30*time.Second)
	send, frames := servedTool(t, tool)

	raw, err := json.Marshal(map[string]any{"subcommand": "commit", "message": "waited", "wait": true, "repo": dir})
	if err != nil {
		t.Fatal(err)
	}
	send(toolCallFrame("git", 1, raw, map[string]any{"progressToken": "w"}))
	resp, progress := awaitResponse(t, frames, 1, 30*time.Second)
	if !strings.Contains(resp, "waited") {
		t.Fatalf("the waited-out commit should return its result:\n%s", resp)
	}
	if len(progress) < 2 {
		t.Fatalf("a commit waited out for ~1s with an 80ms heartbeat should report progress, got %v", progress)
	}
	last := 0.0
	for _, p := range progress {
		v, _ := p["progress"].(float64)
		if msg, _ := p["message"].(string); !strings.Contains(msg, "git commit running") || v <= last {
			t.Errorf("progress %v after %v with message %q: want strictly increasing, naming the commit", v, last, msg)
		}
		last = v
	}

	// Without a progress token nothing is sent.
	if err := os.WriteFile(filepath.Join(dir, "g.txt"), []byte("y\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := callGit(t, tool, map[string]any{"subcommand": "add", "files": []string{"g.txt"}, "repo": dir}); err != nil {
		t.Fatal(err)
	}
	raw, err = json.Marshal(map[string]any{"subcommand": "commit", "message": "quiet", "wait": true, "repo": dir})
	if err != nil {
		t.Fatal(err)
	}
	send(toolCallFrame("git", 2, raw, nil))
	if _, progress = awaitResponse(t, frames, 2, 30*time.Second); len(progress) != 0 {
		t.Errorf("a call without a progress token must get none: %v", progress)
	}
}
