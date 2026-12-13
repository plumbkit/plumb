package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/memory"
)

// changedRepo is a repository whose src/app.go changed twice (2026-03-01 and
// 2026-03-05) after it was added (2026-01-10); src/other.go never changed.
func changedRepo(t *testing.T) *auditFixture {
	t.Helper()
	f := newGitFixture(t)
	f.write("src/app.go", "package src\n\nfunc App() {}\n")
	f.write("src/other.go", "package src\n\nfunc Other() {}\n")
	f.commit("2026-01-10T12:00:00Z", "add app")
	f.write("src/app.go", "package src\n\nfunc App() { _ = 1 }\n")
	f.commit("2026-03-01T12:00:00Z", "change app: first")
	f.write("src/app.go", "package src\n\nfunc App() { _ = 2 }\n")
	f.commit("2026-03-05T12:00:00Z", "change app: second")
	return f
}

func TestMemoryAudit_SuspectWhenAnchorChangedAfterBaseline(t *testing.T) {
	f := changedRepo(t)
	f.memory("before", "project", "2026-02-01T00:00:00Z", "`src/app.go` holds the app, and `src/other.go` the rest.")
	f.memory("after", "project", "2026-04-01T00:00:00Z", "`src/app.go` holds the app, and `src/other.go` the rest.")
	rep := f.audit()

	before, after := entryOf(t, rep, "before"), entryOf(t, rep, "after")
	if before.Verdict != memory.VerdictSuspect {
		t.Fatalf("a memory dated before the commits that edit its file must be suspect, got %s (%s)", before.Verdict, before.Reason)
	}
	if after.Verdict != memory.VerdictOK {
		t.Fatalf("a memory dated after the commits must be ok, got %s (%s)", after.Verdict, after.Reason)
	}
	app := anchorOf(t, before, memory.AnchorFile, "src/app.go")
	if app.State != memory.StateChanged || app.Commits != 2 {
		t.Errorf("src/app.go: state %s, %d commits; want changed with 2", app.State, app.Commits)
	}
	if app.Last == nil || app.Last.Date != "2026-03-05" || app.Last.Subject != "change app: second" || len(app.Last.Hash) != 10 {
		t.Errorf("the last commit must be the newest one, got %+v", app.Last)
	}
	if other := anchorOf(t, before, memory.AnchorFile, "src/other.go"); other.State != memory.StateUnchanged {
		t.Errorf("src/other.go never changed, got %s", other.State)
	}
	if anchorOf(t, after, memory.AnchorFile, "src/app.go").State != memory.StateUnchanged {
		t.Error("nothing touched src/app.go after the later memory's baseline")
	}
	if rep.Entries[0].Name != "before" || rep.Counts[memory.VerdictSuspect] != 1 || rep.Counts[memory.VerdictOK] != 1 {
		t.Errorf("suspect must sort first: %+v counts %v", names(rep), rep.Counts)
	}
	if rep.Git != "ok" {
		t.Errorf("Git = %q", rep.Git)
	}
}

func names(rep memory.AuditReport) []string {
	out := make([]string, 0, len(rep.Entries))
	for _, e := range rep.Entries {
		out = append(out, string(e.Verdict)+":"+e.Name)
	}
	return out
}

func TestMemoryAudit_DirectoryAnchorSeesChangesBelowIt(t *testing.T) {
	f := changedRepo(t)
	f.memory("dir-old", "project", "2026-02-01T00:00:00Z", "everything under `src/` is the app")
	f.memory("dir-new", "project", "2026-04-01T00:00:00Z", "everything under `src/` is the app")
	rep := f.audit()
	if a := anchorOf(t, entryOf(t, rep, "dir-old"), memory.AnchorDir, "src"); a.State != memory.StateChanged || a.Commits != 2 {
		t.Errorf("a directory is changed by commits to files below it: %+v", a)
	}
	if entryOf(t, rep, "dir-new").Verdict != memory.VerdictOK {
		t.Errorf("dir-new must be ok: %+v", entryOf(t, rep, "dir-new"))
	}
}

func TestMemoryAudit_DeletedFileIsUnresolved(t *testing.T) {
	f := newGitFixture(t)
	f.write("src/gone.go", "package src\n")
	f.write("src/kept.go", "package src\n")
	f.commit("2026-01-10T12:00:00Z", "add both")
	if err := os.Remove(filepath.Join(f.root, "src/gone.go")); err != nil {
		t.Fatal(err)
	}
	f.commit("2026-01-20T12:00:00Z", "drop gone")
	f.memory("cites-gone", "project", "2026-02-01T00:00:00Z", "see `src/gone.go`")
	f.memory("cites-kept", "project", "2026-02-01T00:00:00Z", "see `src/kept.go`")
	rep := f.audit()

	gone := entryOf(t, rep, "cites-gone")
	if gone.Verdict != memory.VerdictUnresolved {
		t.Fatalf("a deleted file must make its memory unresolved, got %s", gone.Verdict)
	}
	if a := anchorOf(t, gone, memory.AnchorFile, "src/gone.go"); a.State != memory.StateUnresolved {
		t.Errorf("anchor state = %s", a.State)
	}
	if kept := entryOf(t, rep, "cites-kept"); kept.Verdict != memory.VerdictOK {
		t.Errorf("control: the file that still exists must be ok, got %s (%s)", kept.Verdict, kept.Reason)
	}
}

func TestMemoryAudit_AmbiguousSymbolIsNotAlive(t *testing.T) {
	f := newGitFixture(t)
	f.write("a/foo.go", "package a\n\nfunc Foo() {}\n")
	f.write("b/foo.go", "package b\n\nfunc Foo() {}\n")
	f.write("c/bar.go", "package c\n\nfunc Bar() {}\n")
	f.commit("2026-01-10T12:00:00Z", "add")
	f.memory("bare", "project", "2026-02-01T00:00:00Z", "`Foo` does the thing")
	f.memory("qualified", "project", "2026-02-01T00:00:00Z", "`a/foo.go#Foo` does the thing")
	f.memory("unique", "project", "2026-02-01T00:00:00Z", "`Bar` does the thing, in `c/bar.go`")
	rep := f.audit()

	bare := entryOf(t, rep, "bare")
	foo := anchorOf(t, bare, memory.AnchorSymbol, "Foo")
	if bare.Verdict != memory.VerdictAmbiguous || foo.State != memory.StateAmbiguous {
		t.Fatalf("a name declared in two files must be ambiguous, got %s / %s", bare.Verdict, foo.State)
	}
	if len(foo.Candidates) != 2 || foo.Candidates[0] != "a/foo.go" || foo.Candidates[1] != "b/foo.go" {
		t.Errorf("both declaring files must be named, in order: %v", foo.Candidates)
	}
	if !strings.Contains(foo.Note, "approximate, Go declarations") {
		t.Errorf("a symbol check must say it is approximate: %q", foo.Note)
	}

	q := entryOf(t, rep, "qualified")
	if got := anchorOf(t, q, memory.AnchorSymbol, "Foo"); got.State != memory.StateResolved || got.Path != "a/foo.go" {
		t.Errorf("control: path#Foo must resolve to its file, got %+v", got)
	}
	if q.Verdict != memory.VerdictOK {
		t.Errorf("control: the qualified memory must be ok, got %s (%s)", q.Verdict, q.Reason)
	}
	if got := anchorOf(t, entryOf(t, rep, "unique"), memory.AnchorSymbol, "Bar"); got.State != memory.StateResolved {
		t.Errorf("control: a name declared once resolves, got %s", got.State)
	}
}

func TestMemoryAudit_FeedbackAnchorsAreContextOnly(t *testing.T) {
	f := changedRepo(t)
	body := "Lesson learnt while editing `src/app.go`."
	f.memory("as-feedback", "feedback", "2026-02-01T00:00:00Z", body)
	f.memory("as-project", "project", "2026-02-01T00:00:00Z", body)
	rep := f.audit()

	fb := entryOf(t, rep, "as-feedback")
	if fb.Verdict != memory.VerdictOK {
		t.Fatalf("a feedback memory whose only anchor changed must be ok, got %s (%s)", fb.Verdict, fb.Reason)
	}
	a := anchorOf(t, fb, memory.AnchorFile, "src/app.go")
	if a.State != memory.StateChanged || a.Role != memory.RoleOrigin {
		t.Errorf("the change must still be reported, as origin: %+v", a)
	}
	if fb.Kind != memory.KindLesson || fb.KindSource != "type: feedback" {
		t.Errorf("kind = %s (%s)", fb.Kind, fb.KindSource)
	}
	if pr := entryOf(t, rep, "as-project"); pr.Verdict != memory.VerdictSuspect {
		t.Errorf("control: the same body typed project must be suspect, got %s", pr.Verdict)
	}
}

func TestMemoryAudit_UntypedMemoryKindFromItsNameAndOpening(t *testing.T) {
	f := changedRepo(t)
	f.memory("incident-app-crash", "", "2026-02-01T00:00:00Z", "A post-mortem of `src/app.go`.")
	f.memory("how-app-works", "", "2026-02-01T00:00:00Z", "How `src/app.go` works.")
	rep := f.audit()
	if v := entryOf(t, rep, "incident-app-crash").Verdict; v != memory.VerdictOK {
		t.Errorf("an untyped lesson is guessed from its name: want ok, got %s", v)
	}
	if v := entryOf(t, rep, "how-app-works").Verdict; v != memory.VerdictSuspect {
		t.Errorf("control: an untyped description of code is state: want suspect, got %s", v)
	}
}

func TestMemoryAudit_NoGitHistoryIsUndeterminedNeverOK(t *testing.T) {
	f := newAuditFixture(t)
	f.write("src/app.go", "package src\n")
	f.memory("m", "project", "2026-02-01T00:00:00Z", "see `src/app.go`")
	// The test tree sits inside the real checkout, so stop git from finding it.
	ceiling := filepath.Dir(f.root)
	if resolved, err := filepath.EvalSymlinks(ceiling); err == nil {
		ceiling += string(os.PathListSeparator) + resolved
	}
	t.Setenv("GIT_CEILING_DIRECTORIES", ceiling)

	rep := f.audit()
	e := entryOf(t, rep, "m")
	if e.Verdict != memory.VerdictUndetermined || !strings.Contains(e.Reason, "not inside a git repository") {
		t.Fatalf("outside git the verdict must be undetermined, got %s (%s)", e.Verdict, e.Reason)
	}
	if rep.Counts[memory.VerdictOK] != 0 || !strings.Contains(rep.Git, "not inside a git repository") {
		t.Errorf("counts %v, git %q", rep.Counts, rep.Git)
	}
	if !limitMentions(rep, "undetermined") {
		t.Errorf("the report must say what it could not determine: %v", rep.Limits)
	}

	// A repository with no commit has no history either.
	f.git("init", "-q", "-b", "main")
	if e := entryOf(t, f.audit(), "m"); e.Verdict != memory.VerdictUndetermined || !strings.Contains(e.Reason, "no commits") {
		t.Errorf("a repository with no commits must be undetermined, got %s (%s)", e.Verdict, e.Reason)
	}

	// Control: the same directory with history reports normally.
	f.git("config", "commit.gpgsign", "false")
	f.commit("2026-01-10T12:00:00Z", "add")
	rep = f.audit()
	if e := entryOf(t, rep, "m"); e.Verdict != memory.VerdictOK || rep.Git != "ok" {
		t.Errorf("control: inside git it must report normally, got %s (%s), git %q", e.Verdict, e.Reason, rep.Git)
	}
}

func limitMentions(rep memory.AuditReport, fragment string) bool {
	for _, l := range rep.Limits {
		if strings.Contains(l, fragment) {
			return true
		}
	}
	return false
}

func TestMemoryAudit_ShallowCloneIsUndetermined(t *testing.T) {
	f := changedRepo(t)
	f.memory("m", "project", "2026-02-01T00:00:00Z", "see `src/app.go`")
	clone := filepath.Join(filepath.Dir(f.root), "shallow")
	f.gitAt(filepath.Dir(f.root), "", "clone", "-q", "--depth", "1", "file://"+f.root, clone)
	if err := os.CopyFS(filepath.Join(clone, ".plumb"), os.DirFS(filepath.Join(f.root, ".plumb"))); err != nil {
		t.Fatal(err)
	}
	rep, err := RunMemoryAudit(t.Context(), MemoryAuditRequest{Workspace: clone, Sources: []MemoryAuditSource{{Label: "workspace", Dir: memory.Dir(clone)}}})
	if err != nil {
		t.Fatal(err)
	}
	if e := entryOf(t, rep, "m"); e.Verdict != memory.VerdictUndetermined || !strings.Contains(rep.Git, "shallow") {
		t.Errorf("a shallow clone cuts history, so no change proves nothing: got %s, git %q", e.Verdict, rep.Git)
	}
}

func TestMemoryAudit_RoutingWrongRootAndSubmoduleHistory(t *testing.T) {
	f := newGitFixture(t)
	sub := f.siblingRepo("plumbsrc")
	sub.write("internal/mcp/server.go", "package mcp\n\nfunc Serve() {}\n")
	sub.commit("2026-01-01T12:00:00Z", "add server")
	f.write("README.md", "ops\n")
	f.commit("2026-01-02T12:00:00Z", "ops root")
	f.addSubmodule("2026-01-03T12:00:00Z", "plumb", sub)
	// A commit made inside the submodule's own repository, after the pointer was added.
	subDir := filepath.Join(f.root, "plumb")
	if err := os.WriteFile(filepath.Join(subDir, "internal/mcp/server.go"), []byte("package mcp\n\nfunc Serve() { _ = 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.gitAt(subDir, "2026-03-01T12:00:00Z", "add", "-A")
	f.gitAt(subDir, "2026-03-01T12:00:00Z", "commit", "-q", "-m", "serve changes")
	f.commit("2026-03-02T12:00:00Z", "bump submodule")

	routed := func(name, glob string) {
		f.rawMemory(name, "---\nname: "+name+"\ndescription: d\npaths: "+glob+"\nmetadata:\n  type: project\n  modified: 2026-02-01T00:00:00Z\n---\n\n`plumb/internal/mcp/server.go` serves.\n")
	}
	routed("wrong-root", "internal/mcp/**")
	routed("right-root", "plumb/internal/mcp/**")
	routed("nowhere", "nothing/here/**")
	f.memory("after-submodule-commit", "project", "2026-04-01T00:00:00Z", "`plumb/internal/mcp/server.go` serves.")
	f.memory("by-trailing-path", "project", "2026-02-01T00:00:00Z", "`internal/mcp/server.go` serves.")
	rep := f.audit()

	wr := entryOf(t, rep, "wrong-root")
	if len(wr.Routing) != 1 || wr.Routing[0].Cause != memory.CauseWrongRoot || wr.Routing[0].Suggest != "plumb/internal/mcp/**" {
		t.Errorf("a glob missing the submodule prefix must be reported as wrong root with the fix: %+v", wr.Routing)
	}
	if rr := entryOf(t, rep, "right-root"); len(rr.Routing) != 0 {
		t.Errorf("control: the prefixed glob matches, so nothing is reported: %+v", rr.Routing)
	}
	nw := entryOf(t, rep, "nowhere")
	if len(nw.Routing) != 1 || nw.Routing[0].Cause != memory.CauseMatchesNothing || nw.Routing[0].Suggest != "" {
		t.Errorf("a glob that matches nothing anywhere: %+v", nw.Routing)
	}

	// The submodule's own history is read: the change made inside it counts.
	if a := anchorOf(t, wr, memory.AnchorFile, "plumb/internal/mcp/server.go"); a.State != memory.StateChanged || a.Commits != 1 {
		t.Errorf("a commit inside the submodule after the baseline must count: %+v", a)
	}
	if wr.Verdict != memory.VerdictSuspect {
		t.Errorf("wrong-root's anchor changed after its baseline: %s", wr.Verdict)
	}
	if after := entryOf(t, rep, "after-submodule-commit"); after.Verdict != memory.VerdictOK {
		t.Errorf("control: dated after the submodule commit must be ok, got %s", after.Verdict)
	}
	tp := entryOf(t, rep, "by-trailing-path")
	if a := anchorOf(t, tp, memory.AnchorFile, "internal/mcp/server.go"); a.Path != "plumb/internal/mcp/server.go" || a.State != memory.StateChanged {
		t.Errorf("a path written inside the submodule resolves through its trailing path: %+v", a)
	}
}

func TestMemoryAudit_SubmoduleNotCheckedOutIsUndetermined(t *testing.T) {
	f := newGitFixture(t)
	sub := f.siblingRepo("plumbsrc")
	sub.write("internal/mcp/server.go", "package mcp\n")
	sub.commit("2026-01-01T12:00:00Z", "add server")
	f.write("README.md", "ops\n")
	f.commit("2026-01-02T12:00:00Z", "ops root")
	f.addSubmodule("2026-01-03T12:00:00Z", "plumb", sub)
	f.memory("m", "project", "2026-02-01T00:00:00Z", "`plumb/internal/mcp/server.go` serves, and `README.md` too.")
	if got := anchorOf(t, entryOf(t, f.audit(), "m"), memory.AnchorFile, "plumb/internal/mcp/server.go"); got.State != memory.StateChanged && got.State != memory.StateUnchanged {
		t.Fatalf("control: with the submodule checked out the anchor resolves, got %s", got.State)
	}

	f.git("submodule", "deinit", "-q", "-f", "plumb")
	rep := f.audit()
	got := anchorOf(t, entryOf(t, rep, "m"), memory.AnchorFile, "plumb/internal/mcp/server.go")
	if got.State != memory.StateUndetermined || !strings.Contains(got.Note, "not checked out") {
		t.Errorf("an anchor under an absent submodule is neither found nor missing: %+v", got)
	}
	if !limitMentions(rep, "submodule that is not checked out") {
		t.Errorf("the limits must say so: %v", rep.Limits)
	}
}

func TestMemoryAudit_ReadOnlyAndDeterministic(t *testing.T) {
	f := changedRepo(t)
	f.memory("dated", "project", "2026-02-01T00:00:00Z", "`src/app.go` `src/other.go` `App`")
	f.memory("feedback-one", "feedback", "2026-02-01T00:00:00Z", "learnt in `src/app.go`")
	f.rawMemory("undated", "---\nname: undated\n---\nsee `src/app.go`\n")
	f.rawMemory("episodic-20260101-abc", "---\nconfidence: generated\n---\nsession\n")
	f.rawMemory("MEMORY", "- [dated](dated.md)\n")

	before := treeDigest(t, f.root)
	first := marshalReport(t, f.audit())
	second := marshalReport(t, f.audit())
	after := treeDigest(t, f.root)

	if first != second {
		t.Errorf("two runs over the same files must print the same bytes:\n%s\n----\n%s", first, second)
	}
	if before != after {
		t.Errorf("the audit changed the workspace:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if _, err := os.Stat(filepath.Join(f.root, ".git", "index.lock")); err == nil {
		t.Error("the audit left an index lock behind")
	}
	if !strings.Contains(before, "memories/dated.md ") {
		t.Errorf("the digest must cover the memory files: %s", before)
	}
}

func marshalReport(t *testing.T, rep memory.AuditReport) string {
	t.Helper()
	b, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestMemoryAudit_SkipsGeneratedAndIndexFiles(t *testing.T) {
	f := changedRepo(t)
	f.memory("real", "project", "2026-02-01T00:00:00Z", "`src/app.go`")
	f.rawMemory("episodic-20260101-abc", "---\nconfidence: generated\n---\nsession on `src/app.go`\n")
	f.rawMemory("finding-x", "a shared finding about `src/app.go`")
	f.rawMemory("MEMORY", "- [real](real.md)\n")
	if err := os.WriteFile(filepath.Join(f.memoryDir(), "notes.txt"), []byte("not markdown"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep := f.audit()
	if len(rep.Entries) != 1 || rep.Entries[0].Name != "real" {
		t.Fatalf("only the real memory is audited: %v", names(rep))
	}
	if s := rep.Sources[0]; s.Memories != 1 || s.Skipped != 3 {
		t.Errorf("source = %+v, want 1 memory and 3 skipped", s)
	}
}

func TestMemoryAudit_MissingSourceAndSourceOrder(t *testing.T) {
	f := changedRepo(t)
	f.memory("zeta", "project", "2026-04-01T00:00:00Z", "`src/app.go`")
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "alpha.md"), []byte("---\nmetadata:\n  modified: 2026-04-01T00:00:00Z\n---\n`src/app.go`\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	req := f.request()
	req.Sources = append(req.Sources, MemoryAuditSource{Label: "extra", Dir: other}, MemoryAuditSource{Label: "absent", Dir: filepath.Join(other, "nope")})
	rep := f.auditWith(req)

	if got := names(rep); len(got) != 2 || got[0] != "ok:alpha" || got[1] != "ok:zeta" {
		t.Errorf("within a verdict, entries sort by source label then name (extra < workspace): got %v", got)
	}
	if rep.Entries[0].Source != "extra" {
		t.Errorf("source order: %+v", rep.Entries)
	}
	if !rep.Sources[2].Missing || rep.Sources[2].Memories != 0 {
		t.Errorf("a missing directory is reported as missing: %+v", rep.Sources[2])
	}
}

func TestMemoryAudit_BaselinePrecedence(t *testing.T) {
	f := changedRepo(t)
	f.memory("has-modified", "project", "2026-02-01T00:00:00Z", "`src/app.go`")
	f.rawMemory("has-created", "---\nname: has-created\ncreated_at: 2026-02-02T00:00:00Z\n---\n`src/app.go`\n")
	f.rawMemory("committed", "---\nname: committed\n---\n`src/app.go`\n")
	f.commitMemories("2026-02-10T12:00:00Z", "add committed memory")
	f.rawMemory("untracked", "---\nname: untracked\n---\n`src/app.go`\n")
	stamp := time.Date(2026, 1, 15, 9, 0, 0, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(f.memoryDir(), "untracked.md"), stamp, stamp); err != nil {
		t.Fatal(err)
	}
	rep := f.audit()

	want := map[string][2]string{
		"has-modified": {"2026-02-01T00:00:00Z", memory.BaselineModified},
		"has-created":  {"2026-02-02T00:00:00Z", memory.BaselineCreated},
		"committed":    {"2026-02-10T12:00:00Z", memory.BaselineGit},
		"untracked":    {"2026-01-15T09:00:00Z", memory.BaselineMtime},
	}
	for name, w := range want {
		e := entryOf(t, rep, name)
		if e.Baseline != w[0] || e.BaselineSource != w[1] {
			t.Errorf("%s: baseline %s (%s), want %s (%s)", name, e.Baseline, e.BaselineSource, w[0], w[1])
		}
	}
	if !strings.Contains(memory.BaselineMtime, "unreliable") || !limitMentions(rep, "unreliable") {
		t.Errorf("the mtime fallback must be labelled unreliable in the report: %v", rep.Limits)
	}
}

func TestMemoryAudit_SinceRaisesTheBaseline(t *testing.T) {
	f := changedRepo(t)
	f.memory("m", "project", "2026-02-01T00:00:00Z", "`src/app.go`")

	count := func(since string) (int, string, memory.Verdict) {
		req := f.request()
		if since != "" {
			s, err := time.Parse(time.RFC3339, since)
			if err != nil {
				t.Fatal(err)
			}
			req.Since = s
		}
		e := entryOf(t, f.auditWith(req), "m")
		return anchorOf(t, e, memory.AnchorFile, "src/app.go").Commits, e.BaselineSource, e.Verdict
	}
	if n, src, v := count(""); n != 2 || src != memory.BaselineModified || v != memory.VerdictSuspect {
		t.Errorf("control, no floor: %d commits, %q, %s", n, src, v)
	}
	if n, src, _ := count("2026-03-03T00:00:00Z"); n != 1 || !strings.Contains(src, "raised to --since") {
		t.Errorf("a floor between the two commits leaves one: %d commits, %q", n, src)
	}
	if n, _, v := count("2026-03-10T00:00:00Z"); n != 0 || v != memory.VerdictOK {
		t.Errorf("a floor after both commits leaves none, so the memory reads ok: %d, %s", n, v)
	}
	if n, src, _ := count("2026-01-01T00:00:00Z"); n != 2 || src != memory.BaselineModified {
		t.Errorf("a floor before the baseline changes nothing: %d, %q", n, src)
	}
}
