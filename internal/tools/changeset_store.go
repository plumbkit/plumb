package tools

// changeset_store.go — where a change set lives while it is open.
//
// A change set is one agent's private draft of a change to several files. It is kept as
// real files under paths.StateDir, outside the workspace, so no watcher, index, search or
// `git add -A` can see it, and so the ordinary edit tools can run on the copies unchanged
// (changeset_route.go).
//
// The disk is the only copy of the state. Finding an agent's open set is one read of one
// small file, which most writes answer with "not found", and in exchange nothing has to
// be reloaded, reconciled or handed over when the daemon restarts.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/plumbkit/plumb/internal/fsync"
	"github.com/plumbkit/plumb/internal/paths"
)

const (
	changeSetDirName  = "changesets"
	changeSetManifest = "manifest.json"
	// maxStagedFileBytes is the largest file a set takes: a commit journals the previous
	// content, and that is the journal's own limit.
	maxStagedFileBytes = 10 << 20
	maxStagedFiles     = 200
	// changeSetMaxAge is how long a set nobody touches is kept.
	changeSetMaxAge = 14 * 24 * time.Hour
)

// ChangeSetCaller is who is asking about change sets, and where. A set belongs to one
// agent in one workspace.
type ChangeSetCaller struct {
	Workspace string
	// Owners are the identities this agent may have opened a set under, the current one
	// first. There can be several because a connection learns its agent's lasting identity
	// only at session_start, and a set opened before that must stay that agent's.
	Owners []string
	Name   string // what peers call this agent
}

// ChangeSetCallerFn resolves the caller of the call in ctx.
type ChangeSetCallerFn = func(ctx context.Context) ChangeSetCaller

// changeSet is one open set, as its manifest stores it.
type changeSet struct {
	ID        string        `json:"id"`
	Workspace string        `json:"workspace"`
	Owner     string        `json:"owner"`
	OwnerName string        `json:"owner_name,omitempty"`
	Opened    time.Time     `json:"opened"`
	Touched   time.Time     `json:"touched"`
	NextN     int           `json:"next_n"`
	Files     []*stagedFile `json:"files"`

	dir string
}

// stagedFile is one file of a set. Its draft and the content it started from are kept
// beside the manifest, under N and Rev.
type stagedFile struct {
	Path string      `json:"path"`
	N    int         `json:"n"`
	Base string      `json:"base,omitempty"` // SHA-256 of the file when it was first staged; "" when it did not exist
	Perm os.FileMode `json:"perm"`
	Rev  int         `json:"rev,omitempty"` // counts the times the draft was rebuilt on a newer Base
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

func changeSetsRoot() string { return filepath.Join(paths.StateDir(), changeSetDirName) }

func changeSetWorkspaceDir(workspace string) string {
	return filepath.Join(changeSetsRoot(), shortHash(paths.CanonicalKey(workspace)))
}

// changeSetDir is where owner's set in workspace lives. Both are hashed: an identity is
// client-supplied text and must not choose a path.
func changeSetDir(workspace, owner string) string {
	return filepath.Join(changeSetWorkspaceDir(workspace), shortHash(owner))
}

// loadChangeSet reads the set in dir. It returns nil when there is none. Any other
// failure is an error, never "no set": the caller would then write to disk what its agent
// believes is a draft.
func loadChangeSet(dir string) (*changeSet, error) {
	data, err := os.ReadFile(filepath.Join(dir, changeSetManifest)) //nolint:gosec // G304: a hashed name under plumb's own state directory
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil //nolint:nilnil // "no set" is an ordinary answer, not a failure
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read the open change set in %s: %w", dir, err)
	}
	cs := &changeSet{}
	if err := json.Unmarshal(data, cs); err != nil {
		return nil, fmt.Errorf("the change set in %s is damaged: %w", dir, err)
	}
	cs.dir = dir
	return cs, nil
}

// findChangeSet is the caller's open set, or nil.
func findChangeSet(who ChangeSetCaller) (*changeSet, error) {
	if who.Workspace == "" {
		return nil, nil //nolint:nilnil // no workspace, no set
	}
	for _, owner := range who.Owners {
		if cs, err := loadChangeSet(changeSetDir(who.Workspace, owner)); cs != nil || err != nil {
			return cs, err
		}
	}
	return nil, nil //nolint:nilnil // see loadChangeSet
}

// lock serialises everything that reads and then changes this set, commit included.
func (cs *changeSet) lock() func() { return lockPath(filepath.Join(cs.dir, changeSetManifest)) }

// lockChangeSet finds the caller's open set and locks it. The set is read again under the
// lock: another call of the same agent may have committed or discarded it meanwhile.
func lockChangeSet(who ChangeSetCaller) (*changeSet, func(), error) {
	cs, err := findChangeSet(who)
	if cs == nil || err != nil {
		return nil, func() {}, err
	}
	unlock := cs.lock()
	if cs, err = loadChangeSet(cs.dir); cs == nil || err != nil {
		unlock()
		return nil, func() {}, err
	}
	return cs, unlock, nil
}

func newChangeSet(who ChangeSetCaller) (*changeSet, error) {
	var id [2]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	cs := &changeSet{
		ID: "cs-" + hex.EncodeToString(id[:]), Workspace: who.Workspace, Owner: who.Owners[0], OwnerName: who.Name,
		Opened: now, dir: changeSetDir(who.Workspace, who.Owners[0]),
	}
	if err := os.MkdirAll(cs.dir, 0o700); err != nil {
		return nil, fmt.Errorf("creating the change set: %w", err)
	}
	return cs, cs.save()
}

func (cs *changeSet) save() error {
	cs.Touched = time.Now().UTC()
	data, err := json.MarshalIndent(cs, "", "  ")
	if err != nil {
		return err
	}
	return fsync.AtomicWrite(filepath.Join(cs.dir, changeSetManifest), data, fsync.Options{Mode: 0o600, Label: "change set"})
}

// remove deletes the set. The manifest goes first, because it is what makes a set exist:
// a removal cut short must not leave one with files missing.
func (cs *changeSet) remove() error {
	if err := os.Remove(filepath.Join(cs.dir, changeSetManifest)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.RemoveAll(cs.dir)
}

// draftPath is the staged copy the edit tools work on. It keeps the file's own name, for
// whatever they decide by extension.
func (cs *changeSet) draftPath(f *stagedFile) string {
	return filepath.Join(cs.dir, "draft", f.copyName(), filepath.Base(f.Path))
}

func (cs *changeSet) basePath(f *stagedFile) string {
	return filepath.Join(cs.dir, "base", f.copyName())
}

func (f *stagedFile) copyName() string {
	if f.Rev == 0 {
		return strconv.Itoa(f.N)
	}
	return fmt.Sprintf("%d.%d", f.N, f.Rev)
}

func (cs *changeSet) file(path string) *stagedFile {
	key := lockPathKey(path)
	if i := slices.IndexFunc(cs.Files, func(f *stagedFile) bool { return lockPathKey(f.Path) == key }); i >= 0 {
		return cs.Files[i]
	}
	return nil
}

func (cs *changeSet) drop(f *stagedFile) {
	cs.Files = slices.DeleteFunc(cs.Files, func(g *stagedFile) bool { return g == f })
	_ = cs.removeCopies(f)
	records, _ := filepath.Glob(filepath.Join(cs.waitersDir(), strconv.Itoa(f.N)+"-*.json"))
	for _, r := range records {
		_ = os.Remove(r)
	}
}

func (cs *changeSet) draft(f *stagedFile) (string, error) {
	b, err := os.ReadFile(cs.draftPath(f))
	return string(b), err
}

// base is the content f started from, "" for a file that did not exist.
func (cs *changeSet) base(f *stagedFile) (string, error) {
	if f.Base == "" {
		return "", nil
	}
	b, err := os.ReadFile(cs.basePath(f))
	return string(b), err
}

// StagedCopy returns the caller's draft of path and the id of the set that holds it, or ""
// when path is not staged.
func StagedCopy(who ChangeSetCaller, path string) (draft, set string, err error) {
	cs, err := findChangeSet(who)
	if cs == nil || err != nil {
		return "", "", err
	}
	f := cs.file(path)
	if f == nil {
		return "", "", nil
	}
	return cs.draftPath(f), cs.ID, nil
}

// changeSetsIn is every open set of workspace, the longest open first. A set that cannot
// be read is left out: this answers what peers are doing, and no write depends on it.
func changeSetsIn(workspace string) []*changeSet {
	entries, err := os.ReadDir(changeSetWorkspaceDir(workspace))
	if err != nil {
		return nil
	}
	var out []*changeSet
	for _, e := range entries {
		if cs, err := loadChangeSet(filepath.Join(changeSetWorkspaceDir(workspace), e.Name())); err == nil && cs != nil {
			out = append(out, cs)
		}
	}
	slices.SortFunc(out, func(a, b *changeSet) int { return a.Opened.Compare(b.Opened) })
	return out
}

// PruneChangeSets removes sets nobody has touched for changeSetMaxAge and sets whose
// workspace is gone. Each removal is logged with the files it held, since it is the only
// trace the draft leaves.
func PruneChangeSets(now time.Time) {
	dirs, err := filepath.Glob(filepath.Join(changeSetsRoot(), "*", "*"))
	if err != nil {
		return
	}
	for _, dir := range dirs {
		cs, err := loadChangeSet(dir)
		if cs == nil || err != nil {
			continue
		}
		_, statErr := os.Stat(cs.Workspace)
		if now.Sub(cs.Touched) < changeSetMaxAge && !errors.Is(statErr, fs.ErrNotExist) {
			continue
		}
		files := make([]string, len(cs.Files))
		for i, f := range cs.Files {
			files[i] = f.Path
		}
		unlock := cs.lock()
		err = cs.remove()
		unlock()
		slog.Info("change set: removed an abandoned set", "id", cs.ID, "owner", cs.OwnerName,
			"workspace", cs.Workspace, "last_touched", cs.Touched, "files", files, "err", err)
	}
}
