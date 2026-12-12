package memory

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func file(ref string) Candidate        { return Candidate{Kind: AnchorFile, Ref: ref} }
func weakFile(ref string) Candidate    { return Candidate{Kind: AnchorFile, Ref: ref, Weak: true} }
func symbol(ref string) Candidate      { return Candidate{Kind: AnchorSymbol, Ref: ref} }
func flag(ref string) Candidate        { return Candidate{Kind: AnchorFlag, Ref: ref} }
func weakFlag(ref string) Candidate    { return Candidate{Kind: AnchorFlag, Ref: ref, Weak: true} }
func makeTargetC(ref string) Candidate { return Candidate{Kind: AnchorMake, Ref: ref} }
func symbolIn(ref, f string) Candidate { return Candidate{Kind: AnchorSymbol, Ref: ref, File: f} }

// dirC is a path written with a trailing slash; rootedC one written `./name`.
func dirC(ref string) Candidate    { return Candidate{Kind: AnchorFile, Ref: ref, Dir: true} }
func rootedC(ref string) Candidate { return Candidate{Kind: AnchorFile, Ref: ref, Rooted: true} }

func TestExtractCandidates(t *testing.T) {
	tests := []struct {
		name string
		body string
		want []Candidate
	}{
		{"backtick path", "see `internal/mcp/server.go` for it", []Candidate{file("internal/mcp/server.go")}},
		{"bare prose path with a known extension", "edit store.go. Then stop.", []Candidate{file("store.go")}},
		{"bare prose slash word is not a path", "use the read/write split and a/b", nil},
		{"backtick slash word is a weak path", "the repo `owner/repo`", []Candidate{weakFile("owner/repo")}},
		{"trailing slash says directory", "under `internal/mcp/`", []Candidate{dirC("internal/mcp")}},
		{"line suffix is dropped", "see `store.go:441` and `store.go:10-20`", []Candidate{file("store.go")}},
		{"leading dot-slash is dropped", "run `./scripts/check.sh`", []Candidate{file("scripts/check.sh")}},
		{"dot directory", "the `.plumb/memories/` folder", []Candidate{dirC(".plumb/memories")}},
		{"extensionless file name", "run `Makefile` targets", []Candidate{file("Makefile")}},
		{"path#symbol gives both, tied together", "`internal/memory/store.go#Delete`", []Candidate{file("internal/memory/store.go"), symbolIn("Delete", "internal/memory/store.go")}},
		{"a forge line anchor is not a symbol", "`store.go#L12`", []Candidate{file("store.go")}},
		{"exported symbol", "`ReadMeta` returns the header", []Candidate{symbol("ReadMeta")}},
		{"unexported camel symbol", "`runGit` locks the repo", []Candidate{symbol("runGit")}},
		{"receiver method", "`Server.Start` is called", []Candidate{symbol("Server.Start")}},
		{"a symbol in plain prose is a word", "ReadMeta is how it reads", nil},
		{"acronym, snake_case and kebab are not symbols", "`LSP` `read_file` `check-brief` `plain`", nil},
		{"package-qualified stdlib name is not a symbol", "`fmt.Println` and `os.Exit`", nil},
		{"file name beats receiver.method reading", "`README.md`", []Candidate{file("README.md")}},
		{"flag inside a plumb command is strong", "run `plumb history --since 7d --json`", []Candidate{flag("--since"), flag("--json")}},
		{"flag followed by punctuation", "pass --since, then --until. Also --json: yes", []Candidate{weakFlag("--since"), weakFlag("--until"), weakFlag("--json")}},
		{"flag in prose is weak", "pass --workspace to it", []Candidate{weakFlag("--workspace")}},
		{"flag inside another tool's command is weak", "`gh pr merge --squash`", []Candidate{weakFlag("--squash")}},
		{"flag value is cut", "`plumb stats --limit=5`", []Candidate{flag("--limit")}},
		{"a lone double dash is not a flag", "wait -- what -- or ---", nil},
		{"make target", "run `make check-brief`", []Candidate{makeTargetC("check-brief")}},
		{"make with options and several targets", "`make -C plumb verify-full > out.log`", []Candidate{makeTargetC("verify-full")}},
		{"make targets stop at a pipe", "`make verify | tail`", []Candidate{makeTargetC("verify")}},
		{"make variable and option values", "`make -j 4 VAR=1 build test`", []Candidate{makeTargetC("build"), makeTargetC("test")}},
		{"make in prose is not a command", "make sure the build is green", nil},
		{"url, absolute, home, variable, glob and placeholder", "`https://x.io/a/b.go` `/etc/hosts` `~/a/b.go` `$HOME/a.go` `internal/**/*.go` `<name>.md`", nil},
		{"parent traversal", "`../outside/file.go`", nil},
		{"bare extension tokens", "`.py` and `_test.go` and `*.go`", nil},
		{"markdown link keeps its target", "[the note](other-note.md) and [x](docs/a.md)", []Candidate{file("other-note.md"), file("docs/a.md")}},
		{"fenced block words and make lines", "```\n$ make verify\ngo test ./internal/cli/store.go\n```\n", []Candidate{makeTargetC("verify"), file("internal/cli/store.go")}},
		{"duplicates collapse", "`a/b.go` then `a/b.go` and a/b.go", []Candidate{file("a/b.go")}},
		{"empty", "", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ExtractCandidates(tc.body)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ExtractCandidates(%q)\n got  %+v\n want %+v", tc.body, got, tc.want)
			}
		})
	}
}

func TestExtractCandidates_ParentSegments(t *testing.T) {
	tests := []struct {
		name string
		body string
		want []Candidate
	}{
		{"a leading parent segment", "`../outside/file.go`", nil},
		{"a parent segment in the middle", "`internal/../secret.go`", nil},
		{"a trailing parent segment", "`internal/..`", nil},
		{"a parent segment with a directory slash", "`../outside/`", nil},
		{"a bare parent segment in prose", "see ../notes.md", nil},
		{"control: a dotted name that is not a parent segment", "`internal/..hidden/file.go` and `internal/a..b/c.go`", []Candidate{file("internal/..hidden/file.go"), file("internal/a..b/c.go")}},
		{"control: the same path without the segment", "`internal/secret.go`", []Candidate{file("internal/secret.go")}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExtractCandidates(tc.body); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ExtractCandidates(%q)\n got  %+v\n want %+v", tc.body, got, tc.want)
			}
		})
	}
}

// A leading `./` on a bare name and a trailing slash are explicit: the first names
// the workspace root's entry, the second a directory. They are kept apart from the
// plain spelling because they resolve differently.
func TestExtractCandidates_ExplicitForms(t *testing.T) {
	tests := []struct {
		name string
		body string
		want []Candidate
	}{
		{"dot-slash on a bare name is rooted", "`./README.md`", []Candidate{rootedC("README.md")}},
		{"dot-slash in prose is rooted too", "see ./README.md", []Candidate{rootedC("README.md")}},
		{"trailing slash on a bare name is a directory", "`src/`", []Candidate{dirC("src")}},
		{"both: the root's directory", "`./src/`", []Candidate{{Kind: AnchorFile, Ref: "src", Rooted: true, Dir: true}}},
		{"a trailing slash on a name with an extension is still a directory", "`data.json/`", []Candidate{dirC("data.json")}},
		{"the plain and the rooted spelling are two anchors", "`README.md` and `./README.md`", []Candidate{file("README.md"), rootedC("README.md")}},
		{"control: dot-slash before a directory part marks nothing", "`./scripts/check.sh`", []Candidate{file("scripts/check.sh")}},
		{"control: dot-slash before a directory part and a slash is a directory only", "`./internal/mcp/`", []Candidate{dirC("internal/mcp")}},
		{"control: a plain bare name is neither", "`README.md`", []Candidate{file("README.md")}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExtractCandidates(tc.body); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ExtractCandidates(%q)\n got  %+v\n want %+v", tc.body, got, tc.want)
			}
		})
	}
}

func TestChooseBaseline(t *testing.T) {
	mod := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	first := time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)
	mtime := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	future := now.Add(time.Second)
	farFuture := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name     string
		meta     AuditMeta
		first    time.Time
		mtime    time.Time
		want     time.Time
		wantSrc  string
		wantWeak bool
	}{
		{"modified wins over everything", AuditMeta{Modified: mod, Created: created}, first, mtime, mod, BaselineModified, false},
		{"created next", AuditMeta{Created: created}, first, mtime, created, BaselineCreated, false},
		{"first commit next", AuditMeta{}, first, mtime, first, BaselineGit, false},
		{"mtime last, labelled unreliable and weak", AuditMeta{}, time.Time{}, mtime, mtime, BaselineMtime, true},
		{"a modified date in the future is passed over for created_at", AuditMeta{Modified: farFuture, Created: created}, first, mtime, created, BaselineCreated + " (" + BaselineModified + " in the future, ignored)", false},
		{"modified and created in the future fall through to the first commit", AuditMeta{Modified: farFuture, Created: farFuture}, first, mtime, first, BaselineGit + " (" + BaselineModified + ", " + BaselineCreated + " in the future, ignored)", false},
		{"a future mtime is passed over too", AuditMeta{}, time.Time{}, farFuture, time.Time{}, BaselineNone + ": " + BaselineMtime + " in the future", false},
		{"every source in the future gives no baseline", AuditMeta{Modified: farFuture, Created: farFuture}, farFuture, farFuture, time.Time{}, BaselineNone + ": " + BaselineModified + ", " + BaselineCreated + ", " + BaselineGit + ", " + BaselineMtime + " in the future", false},
		{"a date exactly now is usable", AuditMeta{Modified: now}, first, mtime, now, BaselineModified, false},
		{"a date one second after now is not", AuditMeta{Modified: future}, first, mtime, first, BaselineGit + " (" + BaselineModified + " in the future, ignored)", false},
		{"no date at all says so", AuditMeta{}, time.Time{}, time.Time{}, time.Time{}, BaselineNone + ": the memory carries no date", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ChooseBaseline(tc.meta, tc.first, tc.mtime, now)
			if !got.At.Equal(tc.want) || got.Source != tc.wantSrc || got.Weak != tc.wantWeak {
				t.Errorf("ChooseBaseline = %v, %q, weak %v; want %v, %q, weak %v", got.At, got.Source, got.Weak, tc.want, tc.wantSrc, tc.wantWeak)
			}
		})
	}
	if BaselineMtime != "file mtime (unreliable)" {
		t.Errorf("the mtime fallback must be labelled unreliable, got %q", BaselineMtime)
	}
}

func TestBaseline_Raise(t *testing.T) {
	base := Baseline{At: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC), Source: BaselineModified}
	later := base.At.Add(24 * time.Hour)
	if got, raised := base.Raise(later); !raised || !got.At.Equal(later) || got.Source != BaselineModified+"; raised to --since" {
		t.Errorf("a later floor must raise the baseline, got %+v %v", got, raised)
	}
	if got, raised := base.Raise(base.At.Add(-time.Hour)); raised || !got.At.Equal(base.At) {
		t.Errorf("an earlier floor must change nothing, got %+v %v", got, raised)
	}
	if got, raised := base.Raise(time.Time{}); raised || !got.At.Equal(base.At) {
		t.Errorf("a zero floor must change nothing, got %+v %v", got, raised)
	}
	none := Baseline{Source: BaselineNone}
	if got, raised := none.Raise(later); raised || !got.At.IsZero() {
		t.Errorf("a floor says which changes to count, not when the memory was written, so it cannot date a memory that has no date: %+v %v", got, raised)
	}
	weak := Baseline{At: base.At, Source: BaselineMtime, Weak: true}
	if got, _ := weak.Raise(later); !got.Weak || got.Doubt() == "" {
		t.Errorf("raising a file modification time to the floor must not make it evidence: %+v", got)
	}
}

func TestBaseline_Doubt(t *testing.T) {
	at := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		b    Baseline
		want string // a fragment of the cause; empty means no doubt
	}{
		{"a dated memory has no doubt", Baseline{At: at, Source: BaselineModified}, ""},
		{"a git date has no doubt", Baseline{At: at, Source: BaselineGit}, ""},
		{"a file modification time is doubted", Baseline{At: at, Source: BaselineMtime, Weak: true}, "modification time is unreliable"},
		{"no date at all is doubted", Baseline{Source: BaselineNone + ": " + BaselineModified + " in the future"}, "no usable date"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.b.Doubt()
			if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Errorf("Doubt = %q; want it to contain %q", got, tc.want)
			}
		})
	}
}

// The reason a memory with no date is undetermined reads once, not as "no usable
// date for the memory (no usable date: ...)".
func TestBaseline_DoubtSaysNoUsableDateOnce(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for name, meta := range map[string]AuditMeta{
		"every date in the future": {Modified: now.Add(time.Hour)},
		"no date at all":           {},
	} {
		doubt := ChooseBaseline(meta, time.Time{}, time.Time{}, now).Doubt()
		if n := strings.Count(doubt, "no usable date"); n != 1 {
			t.Errorf("%s: %q says \"no usable date\" %d times, want once", name, doubt, n)
		}
	}
	// Control: the cause is still given, once.
	future := ChooseBaseline(AuditMeta{Modified: now.Add(time.Hour)}, time.Time{}, time.Time{}, now).Doubt()
	if want := "the memory has no usable date (" + BaselineModified + " in the future), so no change can be compared with it"; future != want {
		t.Errorf("Doubt = %q, want %q", future, want)
	}
}
