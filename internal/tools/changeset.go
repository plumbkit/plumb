package tools

// changeset.go — the change_set tool: open a private draft, look at it, check it, and
// land it or drop it. Where drafts live is changeset_store.go, how writes reach them
// changeset_route.go, what "check" means changeset_check.go, and landing changeset_commit.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/textfmt"
)

const changeSetToolName = "change_set"

var changeSetSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "action": {"type": "string", "enum": ["begin", "status", "check", "commit", "discard", "override"], "description": "Default status."},
    "path": {"type": "string", "description": "status: show this staged file's diff. discard: drop only this file. override: write here although a peer's set holds it."},
    "timeout_seconds": {"type": "integer", "minimum": 1, "maximum": 3600, "description": "Budget for check or commit (default 300)."},
    "force": {"type": "boolean", "description": "commit without a passing check. A conflict still refuses."}
  },
  "additionalProperties": false
}`)

const (
	changeSetCheckDefault = 300 * time.Second
	changeSetCheckMax     = time.Hour
)

// ChangeSetTool is the change_set tool.
//
// Concurrency: Execute is safe for concurrent use; calls on one set are serialised.
type ChangeSetTool struct {
	deps WriteDeps
}

func NewChangeSet(deps WriteDeps) *ChangeSetTool { return &ChangeSetTool{deps: deps} }

func (*ChangeSetTool) Name() string                 { return changeSetToolName }
func (*ChangeSetTool) InputSchema() json.RawMessage { return changeSetSchema }
func (*ChangeSetTool) Description() string {
	return "Draft a multi-file change privately before it touches disk (Go workspaces). begin: from then on your edit_file, " +
		"write_file and transaction_apply stage their result instead of writing it, and read_file shows your draft. " +
		"check compiles the tree with your drafts, importers included, and reports only what they broke. " +
		"commit re-checks, then lands every file at once. If a file changed on disk meanwhile, it keeps both changes, or refuses when they meet. discard drops the drafts. " +
		"One open set per agent; peers see only what you commit."
}

type changeSetArgs struct {
	Action         string `json:"action"`
	Path           string `json:"path"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	Force          bool   `json:"force"`
}

func (a changeSetArgs) timeout() time.Duration {
	if a.TimeoutSeconds <= 0 {
		return changeSetCheckDefault
	}
	return min(time.Duration(a.TimeoutSeconds)*time.Second, changeSetCheckMax)
}

func (t *ChangeSetTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var a changeSetArgs
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return "", badArgument(fmt.Errorf("change_set: invalid arguments: %w", err))
		}
	}
	if t.deps.ChangeSetFor == nil {
		return "", errors.New("change_set: not available on this connection")
	}
	who := t.deps.ChangeSetFor(ctx)
	switch a.Action {
	case "begin":
		return t.begin(who)
	case "override": // the caller's own set, if any, has no part in it
		return t.override(ctx, who, a.Path)
	}
	cs, unlock, err := lockChangeSet(who)
	if err != nil {
		return "", fmt.Errorf("change_set: %w", err)
	}
	defer unlock()
	if cs == nil {
		if a.Action == "" || a.Action == "status" {
			return "no change set is open: your writes go to disk. change_set begin opens one.\n" + peerSets(who, nil), nil
		}
		return "", badArgument(fmt.Errorf("change_set %s: no change set is open; change_set begin opens one", a.Action))
	}
	switch a.Action {
	case "", "status":
		return t.status(ctx, who, cs, a.Path)
	case "check":
		return t.check(ctx, cs, a)
	case "commit":
		return t.commit(ctx, cs, a)
	case "discard":
		return t.discard(ctx, cs, a.Path)
	}
	return "", badArgument(fmt.Errorf("change_set: unknown action %q; use begin, status, check, commit, discard or override", a.Action))
}

// check compiles the set as commit would land it. With a conflict it still compiles the
// drafts as they are, and says that commit would refuse.
func (t *ChangeSetTool) check(ctx context.Context, cs *changeSet, a changeSetArgs) (string, error) {
	merged, conflicts, err := t.catchUp(ctx, cs)
	if err == nil {
		err = cs.save() // working on the set keeps its holds
	}
	if err != nil {
		return "", fmt.Errorf("change_set check: %w", err)
	}
	out := cs.headline() + cs.mergedNote(merged) + checkChangeSet(ctx, cs, a.timeout()).render()
	if len(conflicts) > 0 {
		return out + "nothing is on disk yet, and change_set commit would refuse: " + conflictText(conflicts) + ".", nil
	}
	return out + "nothing is on disk yet: change_set commit lands the set.", nil
}

func (t *ChangeSetTool) begin(who ChangeSetCaller) (string, error) {
	switch {
	case who.Workspace == "":
		return "", badArgument(errors.New("change_set begin: no workspace is attached; call session_start with workspace first"))
	case len(who.Owners) == 0:
		return "", badArgument(errors.New("change_set begin: this call carries no agent identity, so the drafts could not be told from another agent's; call session_start with session_id first"))
	case !hasGoModule(who.Workspace):
		return "", badArgument(fmt.Errorf("change_set begin: %s has no Go module, and Go is the only language whose drafts can be checked before they land; edit the files directly", who.Workspace))
	}
	if info, err := os.Stat(filepath.Join(who.Workspace, ".plumb")); err != nil || !info.IsDir() {
		return "", badArgument(fmt.Errorf("change_set begin: %s has no .plumb directory, which holds the journal a commit needs to survive a crash; run plumb init there", who.Workspace))
	}
	unlock := lockPath(filepath.Join(changeSetDir(who.Workspace, who.Owners[0]), changeSetManifest))
	defer unlock()
	cs, err := findChangeSet(who)
	if err != nil {
		return "", fmt.Errorf("change_set begin: %w", err)
	}
	if cs != nil {
		return cs.headline() + "It was already open, and your writes keep going to it.", nil
	}
	if cs, err = newChangeSet(who); err != nil {
		return "", fmt.Errorf("change_set begin: %w", err)
	}
	return fmt.Sprintf("change set %s is open. edit_file, write_file and transaction_apply now stage your changes; nothing reaches the disk "+
		"until change_set commit. Tools that build, test or search still read the disk, without your drafts.\n%s", cs.ID, peerSets(who, cs)), nil
}

// hasGoModule looks for a go.mod at the workspace root or up to two directories down,
// where a repository with several modules keeps them.
func hasGoModule(workspace string) bool {
	for _, pattern := range []string{"go.mod", "*/go.mod", "*/*/go.mod"} {
		if m, err := filepath.Glob(filepath.Join(workspace, pattern)); err == nil && len(m) > 0 {
			return true
		}
	}
	return false
}

func (cs *changeSet) headline() string {
	return fmt.Sprintf("change set %s: %s\n", cs.ID, cs.count())
}

// diskState says how a staged file stands against the disk.
type diskState int

const (
	diskAtBase  diskState = iota // the disk still holds what the draft started from
	diskLanded                   // the disk already holds the draft
	diskDrifted                  // somebody else changed or created it
	diskDeleted                  // somebody else deleted it
)

// onDisk compares f with the disk, and returns what the disk holds.
func (cs *changeSet) onDisk(f *stagedFile) (diskState, string, error) {
	data, err := os.ReadFile(f.Path)
	if err != nil && !os.IsNotExist(err) {
		return diskDrifted, "", err
	}
	exists := err == nil
	draft, err := cs.draft(f)
	if err != nil {
		return diskDrifted, "", err
	}
	switch {
	case !exists && f.Base == "":
		return diskAtBase, "", nil
	case !exists:
		return diskDeleted, "", nil
	case exists && string(data) == draft:
		return diskLanded, string(data), nil
	case exists && f.Base != "" && sha256OfString(string(data)) == f.Base:
		return diskAtBase, string(data), nil
	}
	return diskDrifted, string(data), nil
}

func (t *ChangeSetTool) status(ctx context.Context, who ChangeSetCaller, cs *changeSet, path string) (string, error) {
	if path != "" {
		f, err := t.staged(ctx, cs, path)
		if err != nil {
			return "", err
		}
		diff, err := t.diff(ctx, cs, f)
		return cs.headline() + diff, err
	}
	var sb strings.Builder
	sb.WriteString(cs.headline())
	for _, f := range cs.Files {
		state, disk, err := cs.onDisk(f)
		if err != nil {
			return "", fmt.Errorf("change_set status: %q: %w", f.Path, err)
		}
		fmt.Fprintf(&sb, "  %s%s%s\n", relTo(cs.Workspace, f.Path), cs.describe(f), t.deps.describeDisk(ctx, cs, f, state, disk))
	}
	sb.WriteString(cs.waitingLine() + peerSets(who, cs))
	return sb.String(), nil
}

func (cs *changeSet) describe(f *stagedFile) string {
	base, baseErr := cs.base(f)
	draft, draftErr := cs.draft(f)
	switch {
	case baseErr != nil || draftErr != nil:
		return " — unreadable draft"
	case f.Base == "":
		return " — new file"
	}
	return " — " + summariseLineChanges(base, draft)
}

// describeDisk says what became of f's file on disk, and what commit will do about it.
func (d WriteDeps) describeDisk(ctx context.Context, cs *changeSet, f *stagedFile, state diskState, disk string) string {
	switch state {
	case diskAtBase:
		return ""
	case diskLanded:
		return "; already on disk"
	}
	_, clash, err := d.mergeDraft(ctx, cs, f, state, disk)
	switch {
	case err != nil:
		return "; changed on disk since you staged it"
	case clash != "":
		return "; CHANGED ON DISK since you staged it, so commit will refuse (" + clash + "): discard it with path, re-read and re-apply"
	}
	return "; also changed on disk since you staged it: check and commit combine the two changes"
}

func (t *ChangeSetTool) diff(ctx context.Context, cs *changeSet, f *stagedFile) (string, error) {
	base, err := cs.base(f)
	if err != nil {
		return "", fmt.Errorf("change_set: reading the base of %q: %w", f.Path, err)
	}
	draft, err := cs.draft(f)
	if err != nil {
		return "", fmt.Errorf("change_set: reading the draft of %q: %w", f.Path, err)
	}
	return t.deps.gatedDiff(ctx, f.Path, unifiedDiff(f.Path, base, draft)), nil
}

func (t *ChangeSetTool) staged(ctx context.Context, cs *changeSet, arg string) (*stagedFile, error) {
	path, err := t.deps.resolvePath(ctx, arg)
	if err != nil {
		return nil, fmt.Errorf("change_set: %w", err)
	}
	if f := cs.file(path); f != nil {
		return f, nil
	}
	return nil, badArgument(fmt.Errorf("change_set: %q is not staged in %s", arg, cs.ID))
}

func (t *ChangeSetTool) discard(ctx context.Context, cs *changeSet, path string) (string, error) {
	if path == "" {
		waiting := cs.waitersOf(nil)
		out := fmt.Sprintf("change set %s discarded: %s dropped, and the disk is unchanged. Your writes go to disk again.", cs.ID, cs.count())
		if err := cs.remove(); err != nil {
			return "", fmt.Errorf("change_set discard: %w", err)
		}
		t.deps.tellFreed(ctx, cs.ID, waiting, "discarded")
		return out, nil
	}
	f, err := t.staged(ctx, cs, path)
	if err != nil {
		return "", err
	}
	// Shown so that a file that conflicted can be re-applied by hand.
	diff, err := t.diff(ctx, cs, f)
	if err != nil {
		diff = "" // an unreadable draft must still be possible to drop
	}
	waiting := cs.waitersOf(f)
	cs.drop(f)
	if err := cs.save(); err != nil {
		return "", fmt.Errorf("change_set discard: %w", err)
	}
	t.deps.tellFreed(ctx, cs.ID, waiting, "dropped it from")
	return fmt.Sprintf("%sdropped the draft of %s; the file on disk is unchanged. What it held:\n%s", cs.headline(), relTo(cs.Workspace, f.Path), diff), nil
}

// maxPeerSets caps the peers one answer lists; the rest are counted.
const maxPeerSets = 5

// peerSets lists the other agents' open sets in the workspace, or "".
func peerSets(who ChangeSetCaller, mine *changeSet) string {
	var lines []string
	for _, cs := range changeSetsIn(who.Workspace) {
		if (mine != nil && cs.dir == mine.dir) || len(cs.Files) == 0 {
			continue
		}
		names := make([]string, len(cs.Files))
		for i, f := range cs.Files {
			names[i] = relTo(paths.Canonical(cs.Workspace), paths.Canonical(f.Path))
		}
		lines = append(lines, fmt.Sprintf("  %s is drafting %s (%s, last change %s ago)", cs.peerName(), joinCappedNames(names, maxPeerSets), cs.ID,
			time.Since(cs.Touched).Round(time.Second)))
	}
	if len(lines) == 0 {
		return ""
	}
	extra := ""
	if n := len(lines); n > maxPeerSets {
		lines, extra = lines[:maxPeerSets], fmt.Sprintf("  …(+%d more)\n", n-maxPeerSets)
	}
	return "other open change sets here:\n" + strings.Join(lines, "\n") + "\n" + extra
}

// peerName is the owner as peers know it. The name reached plumb from a client.
func (cs *changeSet) peerName() string {
	if cs.OwnerName == "" {
		return "another agent"
	}
	return textfmt.Ellipsis(textfmt.TerminalSafeLine(cs.OwnerName), maxWriterName)
}
