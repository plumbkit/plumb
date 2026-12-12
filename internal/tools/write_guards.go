package tools

// write_guards.go — optimistic-concurrency and session-aware staleness guards
// shared by write_file and edit_file. Kept in one place so the two write tools
// enforce the same "did this change under me?" semantics with identical wording.

import (
	"fmt"
	"os"
	"time"
)

// verifyExpectedMtime is the expected_mtime half of verifyExpectedVersion: the
// file has moved on from the read the caller names when its mtime differs, unless
// the bytes are the ones that read saw (sameBytesAsRead), or when the mtime is the
// same but the content is not (changedAtSameMtime, checked only when the caller
// passed no expected_sha to say otherwise).
func verifyExpectedMtime(tool, path, expectedMtime, expectedSha string, currentMtime time.Time, reads *ReadTracker, att staleAttrib) error {
	want, err := time.Parse(time.RFC3339Nano, expectedMtime)
	if err != nil {
		return badArgument(fmt.Errorf("%s: expected_mtime is not RFC3339Nano: %w", tool, err))
	}
	if !currentMtime.Equal(want) {
		cur, _ := fileSHA256(path)
		if !sameBytesAsRead(reads, path, want, expectedSha, cur) {
			return staleRead(fmt.Errorf(
				"%s: file %q was modified since you read it\n"+
					"  expected_mtime: %s\n"+
					"  current mtime:  %s\n"+
					"%s"+
					"%s"+
					"  Re-read the file and try again",
				tool, path, want.Format(time.RFC3339Nano), currentMtime.Format(time.RFC3339Nano),
				shaLine(cur), causeLines(att, path, staleEvidence{tokenMtime: want, tokenSHA: expectedSha, curSHA: cur})))
		}
	} else if expectedSha == "" {
		if readSha, cur, changed := changedAtSameMtime(reads, path, want); changed {
			return staleRead(fmt.Errorf(
				"%s: file %q was modified since you read it (same mtime, different content)\n"+
					"  expected_mtime:  %s\n"+
					"  read sha256:     %s\n"+
					"  current sha256:  %s\n"+
					"%s"+
					"  Re-read the file and try again",
				tool, path, want.Format(time.RFC3339Nano), readSha, cur,
				causeLines(att, path, staleEvidence{tokenMtime: want, curSHA: cur})))
		}
	}

	return nil
}

// verifyExpectedVersion enforces the optional optimistic-concurrency guards
// (expected_mtime / expected_sha) that a caller may pass from a prior read_file
// header. Empty values are skipped. tool names the calling tool for the error
// message. A mismatch is a hard refusal — the file changed since the caller read
// it, so the intended write would clobber an unseen change.
//
// Both write tools funnel through this one helper: write_file calls it directly,
// and edit_file's checkExpectedVersion delegates here (wrapping a failure as an
// edit-logic error, and appending a reconcile hint for an anchored batch), so the
// two enforce identical semantics and wording.
//
// att, when non-nil, adds a `cause:` line naming who changed the file (see
// stale_attrib.go). It is consulted only once a mismatch is certain, so a write
// whose guards pass never reaches it.
func verifyExpectedVersion(tool, path, expectedMtime, expectedSha string, reads *ReadTracker, att staleAttrib) error {
	if expectedMtime == "" && expectedSha == "" {
		return nil
	}

	// Stat once up front: both branches below report the CURRENT mtime inline
	// (not just whichever guard was actually supplied), so a one-call retry never
	// needs a follow-up read_file just to learn the other value.
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("%s: stat %q: %w", tool, path, err)
	}
	currentMtime := info.ModTime()

	if expectedMtime != "" {
		if err := verifyExpectedMtime(tool, path, expectedMtime, expectedSha, currentMtime, reads, att); err != nil {
			return err
		}
	}
	if expectedSha != "" {
		current, err := fileSHA256(path)
		if err != nil {
			return fmt.Errorf("%s: computing sha256 of %q: %w", tool, path, err)
		}
		if current != expectedSha {
			return staleRead(fmt.Errorf(
				"%s: file %q content has changed since you read it\n"+
					"  expected sha256: %s\n"+
					"  current  sha256: %s\n"+
					"  current mtime:   %s\n"+
					"%s"+
					"  Re-read the file and try again",
				tool, path, expectedSha, current, currentMtime.Format(time.RFC3339Nano),
				causeLines(att, path, staleEvidence{tokenSHA: expectedSha, curSHA: current})))
		}
	}
	return nil
}

// shaLine returns a formatted "  current sha256: <hex>\n" line for a hash, or ""
// when there is none (the hash could not be computed). Informational only: a
// secondary read error must never mask the primary mtime-mismatch rejection it
// decorates.
func shaLine(sha string) string {
	if sha == "" {
		return ""
	}
	return fmt.Sprintf("  current sha256: %s\n", sha)
}

// causeLines is the attribution line, newline-terminated for the multi-line
// refusal formats, or "" when no attributor is wired.
func causeLines(att staleAttrib, path string, ev staleEvidence) string {
	if line := att.cause(path, ev); line != "" {
		return line + "\n"
	}
	return ""
}

// sameBytesAsRead reports whether a file whose mtime no longer matches the caller's
// expected_mtime token still holds the bytes the caller read, so the mismatch is a
// timestamp and not a change. mutation_test restores the file it mutated by writing
// the original bytes back, which advances the mtime on purpose (a build cache keyed
// on mtime must see the restore as a change); a formatter or `touch` does the same.
// Refusing that as "modified since you read it" sent the caller to re-read a file
// that had not changed.
//
// The proof is the caller's own expected_sha when it passed one, else the SHA this
// session recorded when it read the file AT that mtime. A token with neither behind
// it proves nothing and keeps the refusal. cur is the file's current SHA-256, "" when
// it could not be read.
func sameBytesAsRead(reads *ReadTracker, path string, want time.Time, expectedSha, cur string) bool {
	if cur == "" {
		return false
	}
	if expectedSha != "" {
		return cur == expectedSha
	}
	entry, ok := reads.recorded(path)
	return ok && entry.sha == cur && entry.mtime.Equal(want)
}

// changedAtSameMtime reports whether path's content differs from what this
// session read at mtime want: the check behind an expected_mtime that matches.
// An equal mtime does not prove equal content — a coarse timestamp clock (ext4
// stamps from the jiffy-granular coarse clock; HFS+ 1 s; FAT 2 s) gives two
// writes in one tick the same mtime, and mtime-preserving tools (cp -p, rsync -t,
// tar) alias it on purpose. When the session recorded a SHA at that same mtime it
// is authoritative, as changedSinceSessionRead treats it on the unguarded path.
// A session that never read the file, or read it at another mtime, is not
// second-guessed: the caller's token matches the file, and nothing contradicts it.
func changedAtSameMtime(reads *ReadTracker, path string, want time.Time) (readSha, current string, changed bool) {
	entry, ok := reads.recorded(path)
	if !ok || entry.sha == "" || !entry.mtime.Equal(want) {
		return "", "", false
	}
	cur, err := fileSHA256(path)
	if err != nil || cur == entry.sha {
		return "", "", false
	}
	return entry.sha, cur, true
}

// changedSinceSessionRead reports whether this session read path earlier (via
// the per-connection ReadTracker) and its content has changed since — i.e. a
// peer agent or a human edited it after this session's last read, with no
// explicit expected_mtime/expected_sha guard to catch it.
//
// The recorded read SHA is the authority when there is one: a mtime that advanced
// over the very bytes that were read (a mutate-and-restore, a formatter's no-op
// rewrite, `touch`) is no change, and a mtime that did NOT advance can still hide
// one (a same-tick write, or a tool that preserves mtime). With no SHA recorded the
// mtime is all there is: advanced means changed.
//
// It returns false when the file was never read this session (so creating or
// blind-writing a brand-new file is never flagged), when reads is nil, on a
// stat error, or when no read SHA was recorded and the mtime did not advance.
// write_file uses it to refuse-with-override; edit_file uses it to warn (its
// str_replace anchor already protects the edited region, but the surrounding
// file may have moved under the caller).
func changedSinceSessionRead(reads *ReadTracker, path string) bool {
	entry, ok := reads.recorded(path)
	if !ok {
		return false
	}
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	advanced := info.ModTime().After(entry.mtime)
	if entry.sha == "" {
		return advanced // no recorded SHA to fall back on; trust the mtime verdict
	}
	current, err := fileSHA256(path)
	if err != nil {
		return advanced
	}
	return current != entry.sha
}
