package tools

// changeset_commit.go — landing a change set: every file, or none.

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/textfmt"
)

// commit checks the set, takes every file's write lock, makes sure nobody changed one
// since it was staged, and writes them all through transaction_apply's journalled engine.
//
// The check always runs, even right after a passing change_set check: what it depends on
// may have changed since, and when nothing has, the Go build cache answers at once. It
// runs before the locks are taken, so peers are not held up while it compiles. A staged
// file that changes meanwhile is caught under the locks; a write to a file outside the set
// in that interval is not, which is the exposure every edit has.
//
// There is no "committing" state to recover. After a crash the journal has put back every
// file or none, and the set still holds the drafts: a file that already landed is seen to
// match its draft, so running commit again finishes the job.
func (t *ChangeSetTool) commit(ctx context.Context, cs *changeSet, a changeSetArgs) (string, error) {
	if len(cs.Files) == 0 {
		return "", badArgument(fmt.Errorf("change_set commit: %s holds no files; stage a change, or discard the set", cs.ID))
	}
	verdict := fmt.Sprintf("FORCED: %s landed without a check\n", cs.ID)
	if !a.Force {
		v := checkChangeSet(ctx, cs, a.timeout())
		if v.kind != setPass {
			return "", &editLogicErr{fmt.Errorf("change_set commit: refused, nothing was written and %s stays open.\n%s"+
				"Fix the drafts with edit_file and commit again, or pass force: true to land them as they are", cs.ID, v.render())}
		}
		verdict = v.render()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	targets := make([]string, len(cs.Files))
	for i, f := range cs.Files {
		targets[i] = f.Path
	}
	unlocks := lockPaths(targets)
	defer unlockAll(unlocks)

	prepared, landed, err := t.prepare(ctx, cs)
	if err != nil {
		return "", err
	}
	engine := &TransactionApply{deps: t.deps, tool: changeSetToolName, write: safeWriteStaged}
	written, err := engine.land(ctx, prepared)
	if err != nil {
		return "", err
	}
	waiting := cs.waitersOf(nil)
	if err := cs.remove(); err != nil {
		// The files are on disk and that is what was asked for. The leftover set matches
		// them, so a second commit would only clean it up.
		verdict += fmt.Sprintf("the set could not be removed (%v); run change_set discard\n", err)
	}
	t.deps.tellFreed(ctx, cs.ID, waiting, "committed")
	if landed > 0 {
		verdict += fmt.Sprintf("%d %s already on disk as drafted\n", landed, textfmt.Plural(landed, "file was", "files were"))
	}
	return strings.TrimRight(verdict+formatTransactionResult(ctx, t.deps, "change set "+cs.ID+" committed", written), "\n") +
		"\nYour writes go to disk again.", nil
}

// prepare reads the drafts and compares every file with the disk, under the locks. All
// conflicts are named at once.
func (t *ChangeSetTool) prepare(ctx context.Context, cs *changeSet) (prepared []txPrepared, landed int, err error) {
	var conflicts []string
	for _, f := range cs.Files {
		if err := t.deps.checkBoundary(ctx, f.Path); err != nil {
			return nil, 0, fmt.Errorf("change_set commit: %w", err)
		}
		state, disk, err := cs.onDisk(f)
		if err != nil {
			return nil, 0, ioFailure(fmt.Errorf("change_set commit: %q: %w", f.Path, err))
		}
		switch state {
		case diskLanded:
			landed++
			continue
		case diskDrifted:
			conflicts = append(conflicts, relTo(cs.Workspace, f.Path)+causeTail(t.deps.staleAttrib(ctx), f.Path, staleEvidence{tokenSHA: f.Base}))
			continue
		case diskAtBase:
		}
		p, err := cs.prepared(f, disk)
		if err != nil {
			return nil, 0, ioFailure(fmt.Errorf("change_set commit: %q: %w", f.Path, err))
		}
		prepared = append(prepared, p)
	}
	if n := len(conflicts); n > 0 {
		return nil, 0, staleRead(&editLogicErr{fmt.Errorf("change_set commit: refused, nothing was written and %s stays open: %d %s changed on disk since you staged %s:\n  %s\n"+
			"For each one: change_set discard with its path (which prints your diff), read it again, and re-apply your edit",
			cs.ID, n, textfmt.Plural(n, "file", "files"), textfmt.Plural(n, "it", "them"), strings.Join(conflicts, "\n  "))})
	}
	return prepared, landed, nil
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
