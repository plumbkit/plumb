package tools

// changeset_commit.go — landing a change set: every file, or none.

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/textfmt"
)

// commitRounds is how often a commit starts over because a staged file changed while the
// set was being compiled. The build cache makes every round after the first a short one.
const commitRounds = 4

// commit combines the drafts with what has changed on disk, checks the set, takes every
// file's write lock, makes sure nothing changed since, and writes the files through
// transaction_apply's journalled engine.
//
// The check always runs, even right after a passing change_set check: what it depends on
// may have changed since, and when nothing has, the Go build cache answers at once. It
// runs before the locks are taken, so peers are not held up while it compiles. A staged
// file that changes meanwhile is caught under the locks, and the commit starts over; a
// write to a file outside the set in that interval is not, which is the exposure every
// edit has.
//
// There is no "committing" state to recover. After a crash the journal has put back every
// file or none, and the set still holds the drafts: a file that already landed is seen to
// match its draft, so running commit again finishes the job.
func (t *ChangeSetTool) commit(ctx context.Context, cs *changeSet, a changeSetArgs) (string, error) {
	if len(cs.Files) == 0 {
		return "", badArgument(fmt.Errorf("change_set commit: %s holds no files; stage a change, or discard the set", cs.ID))
	}
	deadline := time.Now().Add(a.timeout())
	var merged []mergedDraft
	for range commitRounds {
		more, out, done, err := t.commitRound(ctx, cs, a.Force, deadline)
		merged = append(merged, more...)
		note := cs.mergedNote(merged)
		switch {
		case err != nil && note != "": // the set stays open, with other drafts than the agent left
			return "", fmt.Errorf("%w\n%s", err, note)
		case err != nil:
			return "", err
		case done:
			return note + out, nil
		}
	}
	return "", staleRead(&editLogicErr{fmt.Errorf("change_set commit: refused, nothing was written and %s stays open: its files kept changing on disk "+
		"while the set was compiled, %d times in a row. Commit again when the other agents pause (workspace_sessions shows them)\n%s",
		cs.ID, commitRounds, cs.mergedNote(merged))})
}

// commitRound is one attempt. done is false when a file changed while the set was compiled.
func (t *ChangeSetTool) commitRound(ctx context.Context, cs *changeSet, force bool, deadline time.Time) (merged []mergedDraft, out string, done bool, err error) {
	merged, conflicts, err := t.catchUp(ctx, cs)
	if err != nil {
		return nil, "", false, fmt.Errorf("change_set commit: nothing was written: %w", err)
	}
	if len(conflicts) > 0 {
		return nil, "", false, staleRead(&editLogicErr{fmt.Errorf("change_set commit: refused, nothing was written and %s stays open: %s", cs.ID, conflictText(conflicts))})
	}
	verdict := fmt.Sprintf("FORCED: %s landed without a check\n", cs.ID)
	if !force {
		v := checkChangeSet(ctx, cs, time.Until(deadline))
		if v.kind != setPass {
			return merged, "", false, &editLogicErr{fmt.Errorf("change_set commit: refused, nothing was written and %s stays open.\n%s"+
				"Fix the drafts with edit_file and commit again, or pass force: true to land them as they are", cs.ID, v.render())}
		}
		verdict = v.render()
	}
	if err := ctx.Err(); err != nil {
		return merged, "", false, err
	}
	out, done, err = t.landSet(ctx, cs, verdict)
	return merged, out, done, err
}

// landSet writes the set. done is false, and nothing is written, when a file changed on
// disk since the drafts were last brought up to date.
func (t *ChangeSetTool) landSet(ctx context.Context, cs *changeSet, report string) (out string, done bool, err error) {
	targets := make([]string, len(cs.Files))
	for i, f := range cs.Files {
		targets[i] = f.Path
	}
	unlocks := lockPaths(targets)
	defer unlockAll(unlocks)

	prepared, landed, drifted, err := t.prepare(ctx, cs)
	if err != nil || drifted {
		return "", false, err
	}
	engine := &TransactionApply{deps: t.deps, tool: changeSetToolName, write: safeWriteStaged}
	written, err := engine.land(ctx, prepared)
	if err != nil {
		return "", false, err
	}
	cs.unread(t.deps.reads(ctx), written)
	waiting := cs.waitersOf(nil)
	if err := cs.remove(); err != nil {
		// The files are on disk and that is what was asked for. The leftover set matches
		// them, so a second commit would only clean it up.
		report += fmt.Sprintf("the set could not be removed (%v); run change_set discard\n", err)
	}
	t.deps.tellFreed(ctx, cs.ID, waiting, "committed")
	if landed > 0 {
		report += fmt.Sprintf("%d %s already on disk as drafted\n", landed, textfmt.Plural(landed, "file was", "files were"))
	}
	return strings.TrimRight(report+formatTransactionResult(ctx, t.deps, "change set "+cs.ID+" committed", written), "\n") +
		"\nYour writes go to disk again.", true, nil
}

// prepare reads the drafts and compares every file with the disk, under the locks.
func (t *ChangeSetTool) prepare(ctx context.Context, cs *changeSet) (prepared []txPrepared, landed int, drifted bool, err error) {
	for _, f := range cs.Files {
		if err := t.deps.checkBoundary(ctx, f.Path); err != nil {
			return nil, 0, false, fmt.Errorf("change_set commit: %w", err)
		}
		state, disk, err := cs.onDisk(f)
		if err != nil {
			return nil, 0, false, ioFailure(fmt.Errorf("change_set commit: %q: %w", f.Path, err))
		}
		switch state {
		case diskLanded:
			landed++
			continue
		case diskDrifted, diskDeleted:
			return nil, 0, true, nil
		case diskAtBase:
		}
		p, err := cs.prepared(f, disk)
		if err != nil {
			return nil, 0, false, ioFailure(fmt.Errorf("change_set commit: %q: %w", f.Path, err))
		}
		prepared = append(prepared, p)
	}
	return prepared, landed, false, nil
}

func (cs *changeSet) prepared(f *stagedFile, disk string) (txPrepared, error) {
	draft, err := cs.draft(f)
	if err != nil {
		return txPrepared{}, err
	}
	p := txPrepared{path: f.Path, target: paths.Canonical(f.Path), before: disk, after: draft, perm: f.Perm, existed: f.Base != ""}
	if p.existed {
		info, err := os.Stat(f.Path)
		if err != nil {
			return txPrepared{}, err
		}
		p.preMtime, p.perm = info.ModTime(), info.Mode().Perm()
	}
	return p, nil
}

// land writes prepared as one journalled transaction and does for each file what follows
// any landed write. The caller holds the locks.
func (t *TransactionApply) land(ctx context.Context, prepared []txPrepared) ([]txPrepared, error) {
	if len(prepared) == 0 {
		return nil, nil
	}
	written, txl, err := t.txPhase2Write(ctx, prepared, false)
	if err != nil {
		return nil, err
	}
	if err := txl.Commit(); err != nil {
		return nil, t.txAbort(ctx, written, txl, err)
	}
	t.txPhase3Notify(ctx, written)
	for _, p := range written {
		t.deps.recordUndo(ctx, p.path, p.before, p.after, p.existed, t.tool)
		t.deps.notifyTopology(p.path)
	}
	return written, nil
}
