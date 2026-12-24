package tools

// changeset_route.go — sending an agent's writes to its open change set.
//
// While an agent has a set open, edit_file, write_file and transaction_apply run on the
// set's copies of the files instead of the files. They are the same tools with the same
// checks: only the paths in their arguments are swapped, and swapped back in what they
// say. What follows a landed write (language server, history, undo, index, diagnostics)
// is left out, because nothing landed.
//
// Every other tool that changes files is refused while a set is open. An agent's work is
// then either all in the set or all on disk, never a mix it has to remember.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/textfmt"
)

// changeSetEffect is what an open change set does to a call of a state-changing tool.
type changeSetEffect int

const (
	setUnaffected changeSetEffect = iota + 1 // not a workspace file, or nothing plumb can redirect
	setStages                                // the write goes to the set
	setRefuses
)

// changeSetEffects answers for every state-changing tool. TestChangeSetEffects_CoverEveryTool
// fails for one that is missing: a new write tool would otherwise write to disk beside an
// open set.
var changeSetEffects = map[string]changeSetEffect{
	"edit_file": setStages, "write_file": setStages, "transaction_apply": setStages,

	"delete_file": setRefuses, "rename_file": setRefuses, "copy_file": setRefuses,
	"find_replace": setRefuses, "undo_edit": setRefuses, "rename_symbol": setRefuses,
	"replace_symbol_body": setRefuses, "insert_before_symbol": setRefuses, "insert_after_symbol": setRefuses,
	"safe_delete_symbol": setRefuses, "move_symbol": setRefuses, "mutation_test": setRefuses,

	// git decides by subcommand (changeSetRefusesGit).
	"git": setUnaffected, "git_init": setUnaffected, "change_set": setUnaffected,
	"run_command": setUnaffected, "run_task": setUnaffected,
	"write_memory": setUnaffected, "delete_memory": setUnaffected, "share_findings": setUnaffected,
	"rename_session": setUnaffected, "agent_config": setUnaffected,
	"share_intent": setUnaffected, "leave_note": setUnaffected, "check_messages": setUnaffected,
}

// ChangeSetRefusal is the refusal of tool while the caller has a change set open, or nil.
func ChangeSetRefusal(who func() ChangeSetCaller, tool string) error {
	if changeSetEffects[tool] != setRefuses {
		return nil
	}
	return refuseWhileSetOpen(who(), tool)
}

func refuseWhileSetOpen(who ChangeSetCaller, what string) error {
	cs, err := findChangeSet(who)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if cs == nil {
		return nil
	}
	return badArgument(fmt.Errorf("%s: not available while your change set %s is open (%s): it would change files on disk "+
		"beside your drafts. Run change_set commit or change_set discard first; edit_file, write_file and transaction_apply keep working on the drafts",
		what, cs.ID, cs.count()))
}

// gitRewritesTree are the subcommands that replace files in the working tree.
var gitRewritesTree = []string{
	"checkout", "switch", "restore", "reset", "merge", "rebase", "revert", "cherry-pick", "pull", "stash", "clean", "mv",
}

// changeSetRefusesGit refuses a git call that would rewrite working files under an open
// set: every draft it touched would then conflict at commit.
func (d WriteDeps) changeSetRefusesGit(ctx context.Context, sub string, tier gitTier) error {
	if tier == tierRead || d.ChangeSetFor == nil || !slices.Contains(gitRewritesTree, sub) {
		return nil
	}
	return refuseWhileSetOpen(d.ChangeSetFor(ctx), "git "+sub)
}

// readsDiskBesideSet are the tools whose answer comes from the files on disk, where an
// agent with drafts could take it for an answer about the drafts.
var readsDiskBesideSet = []string{
	"run_task", "run_command", "git", "diagnostics", "read_symbol", "file_outline", "search_in_files",
	"find_references", "file_diff", "file_status", "minimal_diff_review",
}

// ChangeSetNote is the line put in front of tool's result when the caller has drafts that
// the result does not see, or "".
func ChangeSetNote(who func() ChangeSetCaller, tool string) string {
	starting := tool == "session_start"
	if !starting && !slices.Contains(readsDiskBesideSet, tool) {
		return ""
	}
	cs, err := findChangeSet(who())
	switch {
	case err != nil || cs == nil:
		return ""
	case starting:
		return fmt.Sprintf("Your change set %s is open with %s: edit_file, write_file and transaction_apply go to it, not to disk. change_set status shows it.\n\n", cs.ID, cs.count())
	case len(cs.Files) == 0:
		return ""
	}
	return fmt.Sprintf("change set %s has %s that %s NOT in this result, which reads the disk.\n\n",
		cs.ID, cs.count(), textfmt.Plural(len(cs.Files), "is", "are"))
}

func (cs *changeSet) count() string {
	return fmt.Sprintf("%d staged %s", len(cs.Files), textfmt.Plural(len(cs.Files), "file", "files"))
}

type toolExecutor interface {
	Execute(ctx context.Context, raw json.RawMessage) (string, error)
}

// stageInstead runs a write on the caller's open change set. ok is false when there is no
// set, and the caller then writes to disk as usual.
func (d WriteDeps) stageInstead(ctx context.Context, tool string, raw json.RawMessage, build func(WriteDeps) toolExecutor) (out string, ok bool, err error) {
	if d.ChangeSetFor == nil {
		return "", false, nil
	}
	cs, unlock, err := lockChangeSet(d.ChangeSetFor(ctx))
	if err != nil {
		return "", true, fmt.Errorf("%s: %w", tool, err)
	}
	defer unlock()
	if cs == nil {
		return "", false, nil
	}
	s := &staging{deps: d, cs: cs, tool: tool}
	defer s.dropUnused()
	args, err := s.redirect(ctx, raw)
	if err != nil {
		return "", true, err
	}
	restore := func() {}
	if tool != "write_file" { // whose result is all the agent's own
		restore = s.keepUnread(ctx)
	}
	out, err = build(s.draftDeps(ctx)).Execute(ctx, args)
	if err != nil {
		return "", true, realPathsErr{err: err, real: s.real}
	}
	restore()
	if err := s.keep(ctx); err != nil {
		return "", true, fmt.Errorf("%s: the edit was not staged: %w", tool, err)
	}
	return fmt.Sprintf("STAGED in change set %s (%s): not on disk. change_set check, then commit.\n%s", cs.ID, cs.count(), s.real(out)), true, nil
}

// staging is one redirected write.
type staging struct {
	deps  WriteDeps
	cs    *changeSet
	tool  string
	files []*stagedFile // the files this call names
	added []*stagedFile // those it brought into the set, until keep accepts them
}

// redirect returns the call's arguments with every file replaced by its draft.
func (s *staging) redirect(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var args map[string]json.RawMessage
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, badArgument(fmt.Errorf("%s: invalid arguments: %w", s.tool, err))
	}
	var dirtyOK bool
	_ = json.Unmarshal(args["dirty_ok"], &dirtyOK)
	// The drafts are in no repository and no language server looks at them: the first
	// guard is applied to the real file below, and commit compiles the whole set.
	for _, key := range []string{"dirty_ok", "await_diagnostics", "fail_on_new_errors", "allow_nondurable"} {
		delete(args, key)
	}
	if s.tool != "transaction_apply" {
		if err := s.redirectPath(ctx, args, dirtyOK); err != nil {
			return nil, err
		}
		return json.Marshal(args)
	}
	var ops []map[string]json.RawMessage
	if err := json.Unmarshal(args["operations"], &ops); err != nil {
		return nil, badArgument(fmt.Errorf("%s: invalid arguments: %w", s.tool, err))
	}
	for _, op := range ops {
		if err := s.redirectPath(ctx, op, dirtyOK); err != nil {
			return nil, err
		}
	}
	var err error
	if args["operations"], err = json.Marshal(ops); err != nil {
		return nil, err
	}
	args["allow_nondurable"] = json.RawMessage("true") // a draft needs no crash journal
	return json.Marshal(args)
}

func (s *staging) redirectPath(ctx context.Context, args map[string]json.RawMessage, dirtyOK bool) error {
	var arg string
	if err := json.Unmarshal(args["file_path"], &arg); err != nil || arg == "" {
		return badArgument(fmt.Errorf("%s: file_path is required", s.tool))
	}
	path, err := s.deps.writeTarget(ctx, arg)
	if err != nil {
		return fmt.Errorf("%s: %w", s.tool, err)
	}
	f, err := s.stage(ctx, path, dirtyOK)
	if err != nil {
		return err
	}
	s.files = append(s.files, f)
	args["file_path"], err = json.Marshal(s.cs.draftPath(f))
	return err
}

// stage returns path's entry in the set, taking a copy of the file the first time.
func (s *staging) stage(ctx context.Context, path string, dirtyOK bool) (*stagedFile, error) {
	if f := s.cs.file(path); f != nil {
		return f, nil
	}
	if !PathWithinWorkspace(s.cs.Workspace, path) {
		return nil, badArgument(fmt.Errorf("%s: %q is outside %s, the workspace of your open change set %s; commit or discard the set first",
			s.tool, path, s.cs.Workspace, s.cs.ID))
	}
	if len(s.cs.Files) >= maxStagedFiles {
		return nil, badArgument(fmt.Errorf("%s: change set %s already holds %d files, the most it can take; commit it first", s.tool, s.cs.ID, maxStagedFiles))
	}
	if err := checkDirtyWrite(ctx, s.deps, path, dirtyOK, s.tool, "stage"); err != nil {
		return nil, dirtyWrite(&editLogicErr{err})
	}
	f := &stagedFile{Path: path, N: s.cs.NextN, Perm: 0o644}
	if err := s.copyIn(ctx, f); err != nil {
		s.cs.drop(f)
		return nil, fmt.Errorf("%s: staging %q: %w", s.tool, path, err)
	}
	s.cs.NextN++
	s.cs.Files = append(s.cs.Files, f)
	s.added = append(s.added, f)
	return f, nil
}

// copyIn makes f's draft and base from the file on disk. The draft gets the file's mtime,
// and the agent's read of the file counts as a read of the draft, so a version guard taken
// from the file holds against the draft exactly as it would have against the file.
func (s *staging) copyIn(ctx context.Context, f *stagedFile) error {
	draft := s.cs.draftPath(f)
	if err := errors.Join(os.MkdirAll(filepath.Dir(draft), 0o700), os.MkdirAll(filepath.Dir(s.cs.basePath(f)), 0o700)); err != nil {
		return err
	}
	info, err := os.Stat(f.Path)
	switch {
	case os.IsNotExist(err):
		return nil
	case err != nil:
		return err
	case !info.Mode().IsRegular():
		return errors.New("not a regular file")
	case info.Size() > maxStagedFileBytes:
		return fmt.Errorf("the file is over the %d MiB a change set can hold", maxStagedFileBytes>>20)
	}
	var data []byte
	unlock := lockPath(f.Path)
	data, err = os.ReadFile(f.Path)
	unlock()
	if err != nil {
		return err
	}
	f.Base, f.Perm = sha256OfString(string(data)), info.Mode().Perm()
	if err := errors.Join(
		os.WriteFile(s.cs.basePath(f), data, 0o600), //nolint:gosec // G703: a numbered name in the set's own hashed directory
		os.WriteFile(draft, data, 0o600),            //nolint:gosec // G703: as above, plus the base name of a path already checked
		os.Chtimes(draft, info.ModTime(), info.ModTime()),
	); err != nil {
		return err
	}
	if reads := s.deps.reads(ctx); reads != nil {
		if e, ok := reads.recorded(f.Path); ok {
			reads.Record(draft, e.mtime, e.sha)
		}
	}
	return nil
}

// draftDeps is the caller's WriteDeps with everything that acts on a landed file removed.
func (s *staging) draftDeps(ctx context.Context) WriteDeps {
	d := s.deps
	settings := WriteSettings{ShowWriteDiff: d.showWriteDiff(ctx), PostWriteDiagWindow: -1}
	for _, f := range s.files {
		settings.Strict = settings.Strict || d.strictAt(ctx, f.Path)
	}
	out := WriteDeps{
		Limiter: d.Limiter, LimiterFor: d.LimiterFor,
		Reads: d.Reads, ReadsFor: d.ReadsFor,
		SettingsFor: func(context.Context) WriteSettings { return settings },
		// Defence in depth: these deps check nothing about the workspace, so a path that
		// redirect did not swap must not be written with them.
		Boundary: func(_ context.Context, path string) error {
			if !PathWithinWorkspace(s.cs.dir, path) {
				return fmt.Errorf("%q is not a file of change set %s", path, s.cs.ID)
			}
			return nil
		},
	}
	out.stageHeld = func(ctx context.Context, tool, path string, before, after []byte) error {
		i := slices.IndexFunc(s.files, func(f *stagedFile) bool { return lockPathKey(s.cs.draftPath(f)) == lockPathKey(path) })
		if i < 0 {
			return nil
		}
		return d.refuseHeld(ctx, tool, s.files[i].Path, before, after)
	}
	if d.SensitivePathFn != nil {
		out.SensitivePathFn = func(ctx context.Context, path, from string) bool {
			return d.SensitivePathFn(ctx, s.real(path), s.real(from))
		}
	}
	return out
}

// keep records the write in the manifest. A file whose draft equals what it started from
// is not part of the change.
func (s *staging) keep(ctx context.Context) error {
	for _, f := range s.files {
		info, err := os.Stat(s.cs.draftPath(f))
		if err != nil {
			return err
		}
		if info.Size() > maxStagedFileBytes {
			return fmt.Errorf("%q is over the %d MiB a change set can hold", f.Path, maxStagedFileBytes>>20)
		}
	}
	added := slices.Clone(s.added)
	for _, f := range added {
		if draft, err := s.cs.draft(f); err == nil && f.Base != "" && sha256OfString(draft) == f.Base {
			s.cs.drop(f)
		}
	}
	if s.deps.holdWindow(ctx) > 0 {
		s.cs.OwnerName = cmp.Or(s.deps.Holds.name(ctx), s.cs.OwnerName) // a peer is told to write to this name, so it has to be the current one
	}
	if err := s.cs.save(); err != nil {
		return err
	}
	s.added = nil
	return nil
}

// dropUnused removes the copies a call that failed brought in.
func (s *staging) dropUnused() {
	for _, f := range s.added {
		s.cs.drop(f)
	}
}

// real puts the files' own paths back into text that names their drafts.
func (s *staging) real(text string) string {
	for _, f := range s.files {
		text = realPathText(text, s.cs.draftPath(f), f.Path)
	}
	return text
}

func realPathText(text, draft, path string) string {
	for _, spelling := range []string{paths.Canonical(draft), draft} {
		text = strings.ReplaceAll(text, spelling, path)
	}
	return text
}

// realPathsErr is an error of a redirected write, worded for the real files. What kind of
// error it is stays the wrapped one's to say.
type realPathsErr struct {
	err  error
	real func(string) string
}

func (e realPathsErr) Error() string { return e.real(e.err.Error()) }
func (e realPathsErr) Unwrap() error { return e.err }

// WithChangeSets makes read_file answer with the caller's draft of a file it has staged.
func (t *ReadFile) WithChangeSets(fn ChangeSetCallerFn) *ReadFile {
	t.changeSetFor = fn
	return t
}

// WithChangeSets is ReadFile.WithChangeSets for every file of the call.
func (t *ReadMultipleFiles) WithChangeSets(fn ChangeSetCallerFn) *ReadMultipleFiles {
	t.changeSetFor = fn
	return t
}

// readDraft reads the draft of path and says so. The version it prints is the draft's,
// which is what the next edit of the file is checked against.
func (t *ReadFile) readDraft(ctx context.Context, path, draft, set string, a readFileArgs) (string, error) {
	inner := *t
	inner.outsideFn = nil // the draft lives outside every workspace; the file does not
	out, err := inner.read(ctx, draft, a)
	if err != nil {
		return "", realPathsErr{err: err, real: func(s string) string { return realPathText(s, draft, path) }}
	}
	header, body, _ := strings.Cut(realPathText(out, draft, path), "\n")
	return fmt.Sprintf("%s\n# your draft in change set %s, not the file on disk\n%s", header, set, body), nil
}
