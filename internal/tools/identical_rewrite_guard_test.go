package tools

// identical_rewrite_guard_test.go — a rewrite that leaves a file's bytes as they
// were must not read as someone else's edit. mutation_test restores the file it
// mutated by writing the original bytes back, which advances the mtime on purpose
// (a build cache keyed on mtime must see the restore as a change); an agent that
// had read the file before the run was then refused "modified since you read it"
// for a file that had not changed at all.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// readAndRewrite reads path through deps (so the session records its version),
// then rewrites it with rewritten bytes and a later mtime, as a mutate-and-restore
// run would. It returns the mtime token the read header carried.
func readAndRewrite(t *testing.T, deps WriteDeps, path, rewritten string) (readMtime string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	readMtime = info.ModTime().Format(time.RFC3339Nano)
	if _, err := NewReadFile(deps.Reads).Execute(context.Background(), mustJSON(map[string]any{"file_path": path})); err != nil {
		t.Fatalf("read: %v", err)
	}
	if err := os.WriteFile(path, []byte(rewritten), 0o644); err != nil {
		t.Fatal(err)
	}
	nudgeMtimeForward(t, path)
	return readMtime
}

func identicalRewriteFixture(t *testing.T) (WriteDeps, string) {
	t.Helper()
	ws := t.TempDir()
	path := filepath.Join(ws, "f.txt")
	if err := os.WriteFile(path, []byte("alpha\nbeta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
	return newSessionDeps(t, ws), path
}

// edit_file with the expected_mtime from before the rewrite: accepted when the
// bytes are the ones read, refused when they are not. Both directions, so the
// acceptance cannot be a guard that stopped checking.
func TestEditFile_ExpectedMtimeSurvivesAByteIdenticalRewrite(t *testing.T) {
	deps, path := identicalRewriteFixture(t)
	token := readAndRewrite(t, deps, path, "alpha\nbeta\n")

	if _, err := editFileAs(deps, path, "beta", "BETA", map[string]any{"expected_mtime": token}); err != nil {
		t.Fatalf("a byte-identical rewrite is not a change, but the edit was refused: %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != "alpha\nBETA\n" {
		t.Errorf("the edit did not land: %q", got)
	}

	// Control: the same advance of the mtime with DIFFERENT bytes is still refused.
	deps, path = identicalRewriteFixture(t)
	token = readAndRewrite(t, deps, path, "alpha\nbeta (peer)\n")
	_, err := editFileAs(deps, path, "beta (peer)", "BETA", map[string]any{"expected_mtime": token})
	if err == nil || !strings.Contains(err.Error(), "modified since you read it") {
		t.Fatalf("changed bytes must still be refused, got: %v", err)
	}
}

// An expected_sha beside an expected_mtime settles it by content too: the sha is the
// caller's own proof of the version it read.
func TestEditFile_ExpectedShaOverridesAMovedMtime(t *testing.T) {
	deps, path := identicalRewriteFixture(t)
	sha, err := fileSHA256(path)
	if err != nil {
		t.Fatal(err)
	}
	token := readAndRewrite(t, deps, path, "alpha\nbeta\n")

	if _, err := editFileAs(deps, path, "beta", "BETA", map[string]any{"expected_mtime": token, "expected_sha": sha}); err != nil {
		t.Fatalf("matching expected_sha with identical bytes should be accepted: %v", err)
	}

	deps, path = identicalRewriteFixture(t)
	token = readAndRewrite(t, deps, path, "alpha\nbeta (peer)\n")
	_, err = editFileAs(deps, path, "beta (peer)", "BETA", map[string]any{"expected_mtime": token, "expected_sha": sha})
	if err == nil {
		t.Fatal("an expected_sha that no longer matches must refuse, whatever the mtime says")
	}
}

// With no read of the file behind the token there is nothing to prove the bytes are
// the ones the caller saw: the mtime mismatch stands.
func TestEditFile_ExpectedMtimeWithNoReadBehindItIsStillRefused(t *testing.T) {
	deps, path := identicalRewriteFixture(t)
	info, _ := os.Stat(path)
	token := info.ModTime().Format(time.RFC3339Nano)
	if err := os.WriteFile(path, []byte("alpha\nbeta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	nudgeMtimeForward(t, path)

	_, err := editFileAs(deps, path, "beta", "BETA", map[string]any{"expected_mtime": token})
	if err == nil || !strings.Contains(err.Error(), "modified since you read it") {
		t.Fatalf("a token the session never read must still be refused on a moved mtime, got: %v", err)
	}
}

// write_file's unguarded overwrite refuses a file that changed since this session
// read it; a rewrite of the same bytes is not such a change.
func TestWriteFile_SessionReadGuardAcceptsAByteIdenticalRewrite(t *testing.T) {
	deps, path := identicalRewriteFixture(t)
	readAndRewrite(t, deps, path, "alpha\nbeta\n")

	if _, err := NewWriteFile(deps).Execute(context.Background(), mustJSON(map[string]any{"file_path": path, "content": "new\n"})); err != nil {
		t.Fatalf("an overwrite after a byte-identical rewrite should not be refused: %v", err)
	}

	deps, path = identicalRewriteFixture(t)
	readAndRewrite(t, deps, path, "alpha\nbeta (peer)\n")
	_, err := NewWriteFile(deps).Execute(context.Background(), mustJSON(map[string]any{"file_path": path, "content": "new\n"}))
	if err == nil {
		t.Fatal("an overwrite of a file whose bytes changed since the read must still be refused")
	}
}

// Strict mode compares the recorded mtime; a byte-identical rewrite satisfies it too.
func TestStrictRead_AcceptsAByteIdenticalRewrite(t *testing.T) {
	deps, path := identicalRewriteFixture(t)
	deps.Strict = func() bool { return true }
	readAndRewrite(t, deps, path, "alpha\nbeta\n")

	if _, err := editFileAs(deps, path, "beta", "BETA", nil); err != nil {
		t.Fatalf("strict mode refused an edit of a file whose bytes are the ones read: %v", err)
	}

	deps, path = identicalRewriteFixture(t)
	deps.Strict = func() bool { return true }
	readAndRewrite(t, deps, path, "alpha\nbeta (peer)\n")
	_, err := editFileAs(deps, path, "beta (peer)", "BETA", nil)
	if err == nil || !strings.Contains(err.Error(), "has changed since you read it") {
		t.Fatalf("strict mode must still refuse changed bytes, got: %v", err)
	}
}

// The other half of judging by content: a write that puts the old mtime back over
// different bytes (cp -p, rsync -t, or a coarse clock that gives two writes one tick)
// leaves the mtime equal and the file changed. Strict mode took the equal mtime as
// proof the file was unchanged and let the edit through, over text the caller had
// never seen.
func TestStrictRead_RefusesChangedBytesUnderARestoredMtime(t *testing.T) {
	deps, path := identicalRewriteFixture(t)
	deps.Strict = func() bool { return true }
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewReadFile(deps.Reads).Execute(context.Background(), mustJSON(map[string]any{"file_path": path})); err != nil {
		t.Fatalf("read: %v", err)
	}
	if err := os.WriteFile(path, []byte("alpha\nbeta (peer)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}

	_, err = editFileAs(deps, path, "beta (peer)", "BETA", nil)
	if err == nil || !strings.Contains(err.Error(), "has changed since you read it") {
		t.Fatalf("strict mode must refuse bytes that changed under an unchanged mtime, got: %v", err)
	}
	if !strings.Contains(err.Error(), "mtime is unchanged") {
		t.Errorf("an equal mtime on both sides would read as a contradiction; the refusal should say the content differs:\n%v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != "alpha\nbeta (peer)\n" {
		t.Errorf("a refused edit must leave the file alone: %q", got)
	}
}

// With no SHA recorded for the read (a record restored from before shas were kept),
// the mtime is all there is to compare: equal is unchanged, anything else is not.
// With one, the bytes decide whatever the mtime says.
func TestReadTracker_UnchangedSinceRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(path, []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	mtime := info.ModTime()
	sha, err := fileSHA256(path)
	if err != nil {
		t.Fatal(err)
	}
	other := mtime.Add(time.Hour)

	for _, tc := range []struct {
		name     string
		recorded time.Time
		sha      string
		want     bool
	}{
		{"mtime and bytes as read", mtime, sha, true},
		{"mtime moved, bytes as read", other, sha, true},
		{"mtime as read, bytes differ", mtime, "0000", false},
		{"mtime moved, bytes differ", other, "0000", false},
		{"no sha, mtime as read", mtime, "", true},
		{"no sha, mtime moved", other, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := NewReadTracker()
			reads.Record(path, tc.recorded, tc.sha)
			if got := reads.unchangedSinceRead(path, mtime); got != tc.want {
				t.Errorf("unchangedSinceRead = %v, want %v", got, tc.want)
			}
		})
	}
	if NewReadTracker().unchangedSinceRead(path, mtime) {
		t.Error("a file never read cannot be unchanged since the read")
	}
}

// A recorded SHA vouches for the read it belongs to and no other. A token from some
// other moment (an older version, a read this session never made) names a version the
// session holds no record of, so bytes that match the session's own read prove nothing
// about what that caller saw: the refusal stands.
func TestEditFile_ExpectedMtimeFromAnotherVersionIsRefusedWhateverTheBytes(t *testing.T) {
	deps, path := identicalRewriteFixture(t)
	readAndRewrite(t, deps, path, "alpha\nbeta\n") // the session's own read now matches the bytes on disk
	other := time.Now().Add(-48 * time.Hour).Format(time.RFC3339Nano)

	_, err := editFileAs(deps, path, "beta", "BETA", map[string]any{"expected_mtime": other})
	if err == nil || !strings.Contains(err.Error(), "modified since you read it") {
		t.Fatalf("a token the session's read does not carry must be refused, got: %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != "alpha\nbeta\n" {
		t.Errorf("a refused edit must leave the file alone: %q", got)
	}
}

// A read that recorded no SHA leaves the mtime as the only evidence: moved on means
// changed. A recorded SHA of the same bytes overrules the same movement.
func TestChangedSinceSessionRead_WithoutARecordedShaTheMtimeDecides(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(path, []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	readAt := info.ModTime()
	sha, err := fileSHA256(path)
	if err != nil {
		t.Fatal(err)
	}
	reads := NewReadTracker()
	reads.Record(path, readAt, "")

	if changedSinceSessionRead(reads, path) {
		t.Fatal("a file whose mtime is the one read is unchanged")
	}
	later := readAt.Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	if !changedSinceSessionRead(reads, path) {
		t.Error("with no SHA recorded, an mtime that moved on is the only evidence there is: the file changed")
	}

	reads.Record(path, readAt, sha)
	if changedSinceSessionRead(reads, path) {
		t.Error("with the SHA recorded, the same movement over the same bytes is no change")
	}
}
