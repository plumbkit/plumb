package tools

// memory_audit.go — `plumb memory audit`: which memories are most likely wrong
// today.
//
// A memory is prose about code, and code moves. The audit takes the file,
// directory, symbol, flag and make-target names the prose mentions, checks them
// against the repository the way a reader would, and reports the memories whose
// subject changed after the memory was written or no longer resolves. It needs
// no stored anchors and no schema, runs without the daemon, and writes nothing:
// the memory files and the repository are only ever read.
//
// The pure rules (what counts as an anchor, how a verdict follows from what was
// found) live in internal/memory; this file is the part that touches the disk
// and git. See memory_audit_repo.go for the repository reads and
// memory_audit_screen.go for the name checks.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/memory"
	"github.com/plumbkit/plumb/internal/textfmt"
)

// MemoryAuditSource is one directory of markdown memories to audit.
type MemoryAuditSource struct {
	Label string // how the report names it, e.g. "workspace"
	Dir   string
}

// MemoryAuditRequest is one audit run.
type MemoryAuditRequest struct {
	// Workspace is the directory whose repository the memories are checked
	// against, and the root their `paths:` globs are matched under.
	Workspace string
	Sources   []MemoryAuditSource
	// Since raises every memory's baseline to at least this time (zero: no
	// floor), so a run can ask what changed after a date whatever the memories
	// say about themselves. A time after Now is refused: nothing can have changed
	// after it.
	Since time.Time
	// Now is the clock. A date after it is not one a memory can carry, so it is
	// not used as a baseline. Nil means time.Now; a test sets it.
	Now func() time.Time
}

const (
	// maxAuditListed bounds a list of paths or files the report prints: the
	// candidates of one ambiguous anchor, the memory files a run could not read.
	maxAuditListed = 5
	// maxAuditMemoryBytes is the largest memory file the audit reads. A memory is a
	// page of notes; one over it is not read, and the report's limits name it.
	maxAuditMemoryBytes = 1 << 20
)

// RunMemoryAudit audits the memories in req.Sources against the repository at
// req.Workspace. It reads files and runs read-only git commands; it writes
// nothing and needs no daemon.
func RunMemoryAudit(ctx context.Context, req MemoryAuditRequest) (memory.AuditReport, error) {
	return runMemoryAudit(ctx, req, runAuditGit)
}

// auditMemory is one memory file as the audit reads it.
type auditMemory struct {
	source, dir, file, name string
	meta                    memory.AuditMeta
	body                    string
	mtime                   time.Time
	cands                   []memory.Candidate
	baseline                memory.Baseline
}

// auditRun is the state of one audit.
type auditRun struct {
	ctx    context.Context
	repo   *auditRepo // nil when blind
	blind  string
	screen *auditScreen
	floor  time.Time
	now    time.Time

	// firstAdds caches the one first-commit pass per source directory.
	firstAdds map[string]map[string]time.Time
	// memFiles is every file name in the audited directories. A memory that links
	// to a sibling memory by file name is pointing at a memory, not at code.
	memFiles map[string]bool

	// unreadable names the memory files that could not be read, with the cause.
	unreadable []string

	// tallies for the report's limits
	mtimeBaselines, noBaseline, floored, absentSub, weakUnresolved int
	sawSymbol                                                      bool
}

func runMemoryAudit(ctx context.Context, req MemoryAuditRequest, run auditRunner) (memory.AuditReport, error) {
	now := time.Now()
	if req.Now != nil {
		now = req.Now()
	}
	if req.Since.After(now) {
		return memory.AuditReport{}, fmt.Errorf("--since %s is in the future (it is %s): nothing can have changed after it",
			req.Since.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339))
	}
	corpus, err := loadAuditCorpus(req.Sources)
	if err != nil {
		return memory.AuditReport{}, err
	}
	a := &auditRun{ctx: ctx, floor: req.Since, now: now, memFiles: corpus.files, firstAdds: map[string]map[string]time.Time{}, unreadable: corpus.unreadable}
	a.repo, a.blind = openAuditRepo(ctx, run, req.Workspace)
	a.setBaselines(corpus.memories, req.Workspace)
	a.prepare(corpus.memories)

	rep := memory.AuditReport{Workspace: req.Workspace, Git: "ok", Sources: corpus.sources, Entries: []memory.AuditEntry{}}
	if a.blind != "" {
		rep.Git = a.blind
	}
	for _, m := range corpus.memories {
		rep.Entries = append(rep.Entries, a.entry(m))
	}
	memory.SortEntries(rep.Entries)
	rep.Counts = memory.Tally(rep.Entries)
	rep.Limits = a.limits()
	return rep, nil
}

// auditCorpus is everything read from the memory directories.
type auditCorpus struct {
	memories []*auditMemory
	sources  []memory.AuditSource
	// files is every markdown file name in them, skipped or not.
	files map[string]bool
	// unreadable is "source/file (cause)" for each markdown file that could not
	// be read. It is left out of the audit and named in the report's limits.
	unreadable []string
}

// loadAuditCorpus reads every markdown file of each source. A directory that
// does not exist is reported as missing; one that cannot be read is an error. A
// file that cannot be read (a dangling symlink, a permission) is not: one bad
// file must not hide the audit of the rest, so it is skipped and listed.
func loadAuditCorpus(srcs []MemoryAuditSource) (auditCorpus, error) {
	c := auditCorpus{sources: make([]memory.AuditSource, 0, len(srcs)), files: map[string]bool{}}
	for _, src := range srcs {
		entry := memory.AuditSource{Label: src.Label, Dir: src.Dir}
		files, err := os.ReadDir(src.Dir)
		if os.IsNotExist(err) {
			entry.Missing = true
			c.sources = append(c.sources, entry)
			continue
		}
		if err != nil {
			return auditCorpus{}, fmt.Errorf("reading %s: %w", src.Dir, err)
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".md") {
				continue
			}
			c.files[f.Name()] = true
			m, err := readAuditMemory(src, f.Name())
			if err != nil {
				entry.Unreadable++
				c.unreadable = append(c.unreadable, src.Label+"/"+f.Name()+" ("+readCause(err)+")")
				continue
			}
			if m.meta.Skip {
				entry.Skipped++
				continue
			}
			entry.Memories++
			c.memories = append(c.memories, m)
		}
		c.sources = append(c.sources, entry)
	}
	return c, nil
}

// readAuditMemory reads one memory file of a directory the caller named. A name
// that is a FIFO, a device or a directory in disguise, or a file over
// maxAuditMemoryBytes, is an error: readRegularFile does not open the first
// three kinds, so the audit cannot hang on a pipe called `note.md`.
func readAuditMemory(src MemoryAuditSource, file string) (*auditMemory, error) {
	full := filepath.Join(src.Dir, file)
	data, err := readRegularFile(full, maxAuditMemoryBytes)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(full)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSuffix(file, ".md")
	meta, body := memory.ParseAuditMeta(name, data)
	return &auditMemory{
		source: src.Label, dir: src.Dir, file: file, name: name,
		meta: meta, body: body, mtime: info.ModTime(), cands: memory.ExtractCandidates(body),
	}, nil
}

// setBaselines gives every memory the date it is taken to describe the code as
// of. The first-commit fallback is one git pass per source directory, and only
// for a directory inside the workspace's repository that holds a memory with
// no usable date in its header (none, or none that is not in the future).
func (a *auditRun) setBaselines(mems []*auditMemory, workspace string) {
	for _, m := range mems {
		var first time.Time
		if !a.usable(m.meta.Modified) && !a.usable(m.meta.Created) {
			first = a.firstAdd(m, workspace)
		}
		m.baseline = memory.ChooseBaseline(m.meta, first, m.mtime, a.now)
		switch {
		case m.baseline.At.IsZero():
			a.noBaseline++
		case m.baseline.Weak:
			a.mtimeBaselines++
		}
		if raised, ok := m.baseline.Raise(a.floor); ok {
			m.baseline = raised
			a.floored++
		}
	}
}

// usable reports whether t is a date a memory can have been written on: set, and
// not after the audit's clock.
func (a *auditRun) usable(t time.Time) bool {
	return !t.IsZero() && !t.After(a.now)
}

// firstAdd is the time of the commit that first added m's file, or zero when
// git cannot say.
func (a *auditRun) firstAdd(m *auditMemory, workspace string) time.Time {
	if a.repo == nil {
		return time.Time{}
	}
	rel, ok := repoRelative(workspace, m.dir)
	if !ok {
		return time.Time{}
	}
	adds, cached := a.firstAdds[m.dir]
	if !cached {
		var err error
		if adds, err = a.repo.firstAdds(a.ctx, rel); err != nil {
			adds = nil
		}
		a.firstAdds[m.dir] = adds
	}
	return adds[path.Join(rel, m.file)]
}

// prepare sets how far back the history pass reads and builds the name screens
// the memories' anchors need.
func (a *auditRun) prepare(mems []*auditMemory) {
	if a.repo == nil {
		return
	}
	var wants screenWants
	wants.symbols = map[string]bool{}
	for _, m := range mems {
		// The history pass reads back to the earliest usable baseline; a memory with
		// none is not compared with history at all.
		if at := m.baseline.At; !at.IsZero() && (a.repo.since.IsZero() || at.Before(a.repo.since)) {
			a.repo.since = at.Add(-time.Second)
		}
		for _, c := range m.cands {
			switch c.Kind {
			case memory.AnchorSymbol:
				wants.symbols[c.Ref] = true
				a.sawSymbol = true
			case memory.AnchorFlag:
				wants.flags = true
			case memory.AnchorMake:
				wants.targets = true
			}
		}
	}
	a.screen = buildScreen(a.repo, wants)
}

// entry audits one memory.
func (a *auditRun) entry(m *auditMemory) memory.AuditEntry {
	kind, kindSource := memory.GuessKind(m.meta, m.name, m.body)
	role := memory.DefaultRole(kind)
	e := memory.AuditEntry{
		Name: m.name, Source: m.source, Kind: kind, KindSource: kindSource, Role: role,
		BaselineSource: m.baseline.Source, Anchors: []memory.AnchorResult{},
	}
	if !m.baseline.At.IsZero() {
		e.Baseline = m.baseline.At.UTC().Format(time.RFC3339)
	}
	if a.repo != nil {
		for _, c := range m.cands {
			if !a.isMemoryLink(c) {
				e.Anchors = append(e.Anchors, a.anchor(c, role, m.baseline.At))
			}
		}
		e.Routing = a.repo.routingIssues(m.meta.Paths)
	}
	e.Verdict, e.Reason = memory.Judge(memory.JudgeInput{Blind: a.blind, Doubt: m.baseline.Doubt(), Anchors: e.Anchors})
	return e
}

// isMemoryLink reports whether c is a bare file name that is one of the audited
// memories: a cross-reference between memories, which says nothing about code.
func (a *auditRun) isMemoryLink(c memory.Candidate) bool {
	return c.Kind == memory.AnchorFile && !strings.Contains(c.Ref, "/") && a.memFiles[c.Ref]
}

// anchor checks one thing a memory names.
func (a *auditRun) anchor(c memory.Candidate, role memory.Role, baseline time.Time) memory.AnchorResult {
	res := memory.AnchorResult{Kind: c.Kind, Ref: c.Ref, Role: role}
	switch c.Kind {
	case memory.AnchorFile:
		a.pathAnchor(&res, c, baseline)
	case memory.AnchorSymbol:
		a.symbolAnchor(&res, c)
	case memory.AnchorFlag:
		a.nameAnchor(&res, c, a.screen.flags[c.Ref], "no code, script or config registers or spells out this flag")
	case memory.AnchorMake:
		a.nameAnchor(&res, c, a.screen.targets[c.Ref], "no makefile defines this target")
	}
	return res
}

// nameAnchor records a flag or make target as found, missing, or (for a weak
// flag that is not part of a `plumb` command) merely not found.
func (a *auditRun) nameAnchor(res *memory.AnchorResult, c memory.Candidate, found bool, missing string) {
	switch {
	case found:
		res.State = memory.StateResolved
	case c.Weak:
		a.weakUnresolved++
		res.State, res.Note = memory.StateUndetermined, missing+"; it is not part of a plumb command, so it may belong to another tool"
	default:
		res.State, res.Note = memory.StateUnresolved, missing
	}
}

// pathAnchor resolves a path and, when it names something, compares it with history.
func (a *auditRun) pathAnchor(res *memory.AnchorResult, c memory.Candidate, baseline time.Time) {
	m := a.repo.resolveWritten(c)
	switch {
	case m.absentSub != "":
		a.absentSub++
		res.State, res.Note = memory.StateUndetermined, "lies under the submodule "+m.absentSub+", which is not checked out"
	case len(m.candidates) > 1:
		var cut string
		res.Kind, res.State = m.kind, memory.StateAmbiguous
		res.Candidates, cut = capCandidates(m.candidates)
		res.Note = joinNote(strconv.Itoa(len(m.candidates))+" paths end with it", cut)
	case m.path == "" && a.repo.existsOnDisk(c.Ref):
		res.State, res.Note = memory.StateUndetermined, "exists in the work tree but git does not track it (untracked or ignored), so it has no history"
	case m.path == "" && c.Weak:
		a.weakUnresolved++
		res.State, res.Note = memory.StateUndetermined, "no such path in the repository; the text may not mean a path"
	case m.path == "":
		res.State, res.Note = memory.StateUnresolved, "no such file or directory in the repository"
	default:
		res.Kind, res.Path, res.Note = m.kind, m.path, m.note
		a.compare(res, baseline)
	}
}

// compare counts the commits that touched res.Path since baseline, from the
// history pass of the repository that holds it.
func (a *auditRun) compare(res *memory.AnchorResult, baseline time.Time) {
	if baseline.IsZero() {
		res.State, res.Note = memory.StateUndetermined, "the memory has no usable date to compare with"
		return
	}
	prefix, rel := a.repo.ownerOf(res.Path)
	h, err := a.repo.historyOf(a.ctx, prefix)
	if err != nil {
		res.State, res.Note = memory.StateUndetermined, "history unreadable: "+err.Error()
		return
	}
	n, last := h.since(rel, baseline)
	if n == 0 {
		res.State = memory.StateUnchanged
		return
	}
	res.State, res.Commits, res.Last = memory.StateChanged, n, &last
}

// symbolAnchor checks that a symbol is declared exactly once, in the file the
// memory names when it names one.
func (a *auditRun) symbolAnchor(res *memory.AnchorResult, c memory.Candidate) {
	const approx = "approximate, Go declarations: "
	if a.repo.goFiles == 0 {
		res.State, res.Note = memory.StateUndetermined, approx+"the repository has no Go files to check against"
		return
	}
	files := a.screen.decls[c.Ref]
	if c.File != "" {
		target := a.repo.resolvePath(c.File).path
		if target == "" {
			res.State, res.Note = memory.StateUndetermined, "its file "+c.File+" did not resolve to one file"
			return
		}
		if slices.Contains(files, target) {
			res.State, res.Path, res.Note = memory.StateResolved, target, approx+"declared in "+target
		} else {
			res.State, res.Note = memory.StateUnresolved, approx+"not declared in "+target
		}
		return
	}
	switch len(files) {
	case 0:
		if a.screen.referenced[c.Ref] {
			res.State, res.Note = memory.StateUndetermined, approx+"declared in no Go file, but tracked code spells the name out (a library, a field or a string), so the screen cannot judge it"
			return
		}
		res.State, res.Note = memory.StateUnresolved, approx+"declared in no Go file, and no tracked code spells the name out"
	case 1:
		res.State, res.Path, res.Note = memory.StateResolved, files[0], approx+"declared once"
	default:
		var cut string
		res.State = memory.StateAmbiguous
		res.Candidates, cut = capCandidates(files)
		res.Note = joinNote(approx+"declared in "+strconv.Itoa(len(files))+" Go files; write path#"+c.Ref+" to say which", cut)
	}
}

// readCause is why a file could not be read, without the path the operating
// system repeats: "permission denied", "no such file or directory".
func readCause(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}

// capCandidates returns at most maxAuditListed of paths, and says so when it cut
// any: the verdict counts the anchor whole, but a reader is told that the list is
// not.
func capCandidates(paths []string) (shown []string, cut string) {
	if len(paths) <= maxAuditListed {
		return paths, ""
	}
	return paths[:maxAuditListed], "first " + strconv.Itoa(maxAuditListed) + " of " + strconv.Itoa(len(paths)) + " listed"
}

// listFirst joins the first n of items with commas and counts the rest ("a, b and
// 3 more"), so a line that names every file of a long list stays a line.
func listFirst(items []string, n int) string {
	if len(items) <= n {
		return strings.Join(items, ", ")
	}
	return strings.Join(items[:n], ", ") + " and " + strconv.Itoa(len(items)-n) + " more"
}

// joinNote appends a parenthesised remark to a note when there is one.
func joinNote(note, remark string) string {
	if remark == "" {
		return note
	}
	return note + " (" + remark + ")"
}

// largeSkipped counts the tracked files the name checks left unread for size.
func (a *auditRun) largeSkipped() int {
	if a.repo == nil {
		return 0
	}
	return len(a.repo.largeSkipped)
}

// limits says what this run could not determine, so a clean report is read as
// no more than it is.
func (a *auditRun) limits() []string {
	out := []string{
		"Only HEAD's history is read, and a commit counts as a change to a file whatever it did to it: a changed anchor means look, not wrong.",
		"Absolute paths, home paths and URLs in a memory are not checked.",
	}
	if a.blind != "" {
		out = append(out, "History could not be read ("+a.blind+"): every memory is undetermined, and `paths:` globs were not checked.")
	}
	if a.sawSymbol {
		out = append(out, "Symbol checks are approximate, Go declarations: a line regex over tracked .go files, so generated or non-Go declarations read as missing.")
	}
	if a.mtimeBaselines > 0 {
		out = append(out, strconv.Itoa(a.mtimeBaselines)+textfmt.Plural(a.mtimeBaselines,
			" memory has no date of its own: its baseline is", " memories have no date of their own: their baseline is")+
			" the file modification time, which a checkout or a copy resets (unreliable), so it can be suspect but never ok.")
	}
	if a.noBaseline > 0 {
		out = append(out, strconv.Itoa(a.noBaseline)+textfmt.Plural(a.noBaseline, " memory has", " memories have")+
			" no usable date ("+textfmt.Plural(a.noBaseline, "every date it carries is", "every date they carry is")+
			" in the future): "+textfmt.Plural(a.noBaseline, "it", "they")+" cannot be compared with history and "+
			textfmt.Plural(a.noBaseline, "is", "are")+" undetermined unless an anchor is gone or ambiguous.")
	}
	if len(a.unreadable) > 0 {
		out = append(out, strconv.Itoa(len(a.unreadable))+textfmt.Plural(len(a.unreadable), " memory file could", " memory files could")+
			" not be read and "+textfmt.Plural(len(a.unreadable), "was", "were")+" left out: "+listFirst(a.unreadable, maxAuditListed)+".")
	}
	if a.floored > 0 {
		out = append(out, "--since raised the baseline of "+strconv.Itoa(a.floored)+textfmt.Plural(a.floored, " memory", " memories")+": changes before it are not counted.")
	}
	if a.absentSub > 0 {
		out = append(out, strconv.Itoa(a.absentSub)+textfmt.Plural(a.absentSub, " anchor lies", " anchors lie")+" under a submodule that is not checked out and could not be looked at.")
	}
	if n := a.largeSkipped(); n > 0 {
		out = append(out, strconv.Itoa(n)+textfmt.Plural(n, " tracked file", " tracked files")+" over 1 MiB were not read by the symbol, flag and make-target checks, so a name only they hold reads as missing.")
	}
	if a.weakUnresolved > 0 {
		out = append(out, strconv.Itoa(a.weakUnresolved)+textfmt.Plural(a.weakUnresolved, " token", " tokens")+" (slash-separated words, flags outside a plumb command) matched nothing and were not held against their memories: they may be words or belong to another tool.")
	}
	return out
}
