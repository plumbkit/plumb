package tools

// error_class.go — the tools package's refusal seams, classified.
//
// Each helper here attaches a machine-readable classification
// (internal/toolerror) to an error the call site has already worded. The
// wording is never touched: toolerror.Error.Error() returns the wrapped cause
// verbatim, so a client that reads the sentence sees exactly what it saw
// before, and one that reads the classification learns which of plumb's
// refusals it hit and what to do about it.
//
// Several of these compose with *editLogicErr. The order matters only in that
// the toolerror wrapper goes OUTSIDE, so errors.As finds both: the
// classification via toolerror.Classify, and the retry verdict via
// isEditLogicError, exactly as before.

import (
	"errors"

	"github.com/plumbkit/plumb/internal/toolerror"
)

// staleRead classifies a read-before-write or optimistic-concurrency refusal —
// the caller never read the file, or read a version that has since changed.
// Retryable, because re-reading makes the same intent succeed; NOT replayable,
// because replaying the identical write is the clobber the guard prevents.
func staleRead(err error) error {
	return toolerror.Wrap(err, toolerror.KindUnreadOrStale, toolerror.ClassReRead,
		toolerror.WithTool("read_file"))
}

// dirtyWrite classifies the uncommitted-changes guard on a write: a file with
// uncommitted changes is KindDirtyFile, and a check that could not run (the
// refusal wraps errDirtyCheckFailed) is KindDirtyCheckFailed. Both are cleared by
// dirty_ok, but only the first says there is work to review, so a client keyed on
// the kind must not read the second that way.
func dirtyWrite(err error) error {
	if errors.Is(err, errDirtyCheckFailed) {
		return toolerror.Wrap(err, toolerror.KindDirtyCheckFailed, toolerror.ClassPassDirtyOk,
			toolerror.WithReason("The uncommitted-changes check could not run; fix git or the repository and retry, or retry with dirty_ok: true to proceed without the check."))
	}
	return toolerror.Wrap(err, toolerror.KindDirtyFile, toolerror.ClassPassDirtyOk)
}

// dirtyNoOverride classifies the same two refusals for a tool that has no dirty_ok
// to offer (mutation_test: a clean file is what makes `git checkout` a guaranteed
// recovery, so it refuses a dirty one outright). The kind says what went wrong,
// exactly as dirtyWrite's does; the class is ClassNone, because a client keyed on
// pass_dirty_ok would retry with a flag the call does not accept. What the caller
// can do is in the reason, and is not an argument: commit or stash, or fix git.
func dirtyNoOverride(err error) error {
	if errors.Is(err, errDirtyCheckFailed) {
		return toolerror.Wrap(err, toolerror.KindDirtyCheckFailed, toolerror.ClassNone,
			toolerror.WithReason("The uncommitted-changes check could not run, and this tool has no dirty_ok override; fix git or the repository, then call again."))
	}
	return toolerror.Wrap(err, toolerror.KindDirtyFile, toolerror.ClassNone,
		toolerror.WithReason("This tool refuses a file with uncommitted changes and has no dirty_ok override; commit or stash them, then call again."))
}

// staleOverride classifies a refusal the caller can knowingly override with a
// force-style flag — the write_file overwrite_changed guard and undo_edit's
// changed-under-you guards. It is the same "your view is stale" family as
// staleRead, but the remedy differs: re-reading is one answer, and deliberately
// proceeding anyway is the other, so the class names the flag rather than the
// read.
func staleOverride(err error) error {
	return toolerror.Wrap(err, toolerror.KindUnreadOrStale, toolerror.ClassPassForce)
}

// badArgument classifies a value the caller supplied that plumb cannot use — a
// malformed timestamp, a parameter the tool does not declare. Distinct from
// staleRead: nothing changed under the caller, the call itself is wrong.
//
// An err that already carries a classification is returned unchanged, so a
// caller can wrap a whole parse/validate step without overwriting a more
// specific claim one of its sites made (toolerror.Classify finds the OUTERMOST
// *Error first, so an unconditional wrap here would win). A nil err stays nil.
func badArgument(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := toolerror.Classify(err); ok {
		return err
	}
	return toolerror.Wrap(err, toolerror.KindInvalidArguments, toolerror.ClassFixArguments)
}

// ioFailure marks a read or hash of a file that failed for a reason outside the
// call: an internal failure nothing the caller passes will fix. It overrides
// editLogicErr's own invalid_arguments class (an explicit *toolerror.Error
// wins over a Classed type). Nil-safe.
func ioFailure(err error) error {
	if err == nil {
		return nil
	}
	return toolerror.Wrap(err, toolerror.KindInternal, toolerror.ClassNone)
}

// lspTimedOut classifies a language server that did not answer within the
// operation's deadline. Retryable: a server that is indexing answers the same
// question once it is done.
func lspTimedOut(err error) error {
	return toolerror.Wrap(err, toolerror.KindLSPTimeout, toolerror.ClassRetryWhenReady)
}

// lspNotReady classifies a hard failure against a still-warming language
// server — distinct from a timeout in that plumb never asked: it knows the
// server cannot answer yet.
func lspNotReady(err error) error {
	return toolerror.Wrap(err, toolerror.KindLSPUnavailable, toolerror.ClassRetryWhenReady)
}

// ClassifyPathRefusal attaches the workspace-boundary classification to a
// WorkspaceBoundaryError or UnattachedWorkspaceError. It is exported because
// the daemon's BoundaryGuard (internal/cli) constructs the unattached refusal
// itself, and a refusal classified in three of four places is worse than one
// classified nowhere — a client would learn to trust a signal that is
// sometimes absent.
//
// Not retryable: the same call against the same connection will be refused
// again for as long as the pin stands. The remedy is a different pin, not a
// wait, so the remediation names session_start rather than a delay.
func ClassifyPathRefusal(err error) error {
	if err == nil {
		// It crosses a package boundary, so it can be handed a nil from a caller
		// whose refusal did not fire. Classifying nothing must stay nothing —
		// otherwise the caller returns a non-nil error whose text is empty.
		return nil
	}
	if wbe := (WorkspaceBoundaryError{}); errors.As(err, &wbe) && wbe.scratchRoot() != "" {
		return toolerror.New(toolerror.KindWorkspaceBoundary, err, scratchRemediation)
	}
	return toolerror.New(toolerror.KindWorkspaceBoundary, err, toolerror.Remediation{
		Class: toolerror.ClassRepinWorkspace,
		Tool:  "session_start",
		Reason: "This connection is not pinned to the project the path belongs to; " +
			"re-pin it with session_start, then retry.",
	})
}
