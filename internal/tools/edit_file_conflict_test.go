package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// edit_file_conflict_test.go pins edit_file's conflict mode: which text each
// take keeps, that a batch resolves hunks bottom-up against the file as read,
// that line endings and a missing final newline survive, every refused shape,
// and the dirty-guard exemption for a path git lists as unmerged.

const twoHunks = "head\n" +
	"<<<<<<< HEAD\nours one\n=======\ntheirs one\n>>>>>>> topic\n" + // lines 2-6
	"middle\n" +
	"<<<<<<< HEAD\nours two\n||||||| base\nbase two\n=======\ntheirs two\n>>>>>>> topic\n" + // lines 8-14
	"tail\n"

func TestResolveConflictEdits(t *testing.T) {
	crlf := strings.ReplaceAll(twoHunks, "\n", "\r\n")
	atEOF := "a\n<<<<<<< HEAD\nours\n=======\ntheirs\n>>>>>>> topic"
	for _, c := range []struct {
		name    string
		in      string
		edits   []strEdit
		want    string
		inNotes []string
	}{
		{
			"take ours everywhere drops the base", twoHunks,
			[]strEdit{{Take: takeOurs}},
			"head\nours one\nmiddle\nours two\ntail\n",
			[]string{`conflict 1 (lines 2-6): kept ours ("HEAD")`, `conflict 2 (lines 8-14): kept ours ("HEAD")`, "no conflict markers left"},
		},
		{
			"take theirs everywhere", twoHunks,
			[]strEdit{{Take: takeTheirs}},
			"head\ntheirs one\nmiddle\ntheirs two\ntail\n",
			[]string{`kept theirs ("topic")`},
		},
		{
			"both orders, one hunk each", twoHunks,
			[]strEdit{{Conflict: 1, Take: takeOursTheirs}, {Conflict: 2, Take: takeTheirsOurs}},
			"head\nours one\ntheirs one\nmiddle\ntheirs two\nours two\ntail\n",
			[]string{`kept ours ("HEAD") then theirs ("topic")`, `kept theirs ("topic") then ours ("HEAD")`},
		},
		// Numbers refer to the file as read: resolving hunk 1 first must not shift
		// hunk 2's span, so the later hunk is applied first.
		{
			"listed top-down, applied bottom-up", twoHunks,
			[]strEdit{{Conflict: 1, NewStr: "one\nmore lines\nthan before", hasNew: true}, {Conflict: 2, Take: takeTheirs}},
			"head\none\nmore lines\nthan before\nmiddle\ntheirs two\ntail\n",
			[]string{"conflict 1 (lines 2-6): replaced with new_string"},
		},
		{
			"one hunk of two leaves the other", twoHunks,
			[]strEdit{{Conflict: 2, Take: takeOurs}},
			"head\n<<<<<<< HEAD\nours one\n=======\ntheirs one\n>>>>>>> topic\nmiddle\nours two\ntail\n",
			[]string{"conflicts left, renumbered from 1: 1 hunk, lines 2-6"},
		},
		// The hunk left moves up by the four lines hunk 1 lost.
		{
			"the hunks left are listed where they now are", twoHunks,
			[]strEdit{{Conflict: 1, Take: takeOurs}},
			"head\nours one\nmiddle\n<<<<<<< HEAD\nours two\n||||||| base\nbase two\n=======\ntheirs two\n>>>>>>> topic\ntail\n",
			[]string{"conflicts left, renumbered from 1: 1 hunk, lines 4-10"},
		},
		// new_string that is itself a broken marker: the count still says what is left.
		{
			"left hunks unreadable after the edit", twoHunks,
			[]strEdit{{Conflict: 2, NewStr: "<<<<<<< stray", hasNew: true}},
			"head\n<<<<<<< HEAD\nours one\n=======\ntheirs one\n>>>>>>> topic\nmiddle\n<<<<<<< stray\ntail\n",
			[]string{"1 conflict hunk left; re-read the file first"},
		},
		{
			"new_string that deletes the hunk", twoHunks,
			[]strEdit{{Conflict: 1, hasNew: true}, {Conflict: 2, hasNew: true}},
			"head\nmiddle\ntail\n", nil,
		},
		{
			"CRLF: sides keep their bytes, new_string takes the file's endings", crlf,
			[]strEdit{{Conflict: 1, Take: takeTheirs}, {Conflict: 2, NewStr: "x\ny", hasNew: true}},
			"head\r\ntheirs one\r\nmiddle\r\nx\r\ny\r\ntail\r\n", nil,
		},
		{
			"a hunk that ended the file without a newline still does", atEOF,
			[]strEdit{{Take: takeOurs}},
			"a\nours", nil,
		},
		{
			"CRLF hunk that ended the file without a newline", strings.ReplaceAll(atEOF, "\n", "\r\n"),
			[]strEdit{{Take: takeOurs}},
			"a\r\nours", nil,
		},
		{
			"new_string at a newline-less end", atEOF,
			[]strEdit{{Conflict: 1, NewStr: "fixed\n", hasNew: true}},
			"a\nfixed", nil,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, notes, err := resolveConflictEdits(c.in, c.edits)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != c.want {
				t.Errorf("result:\n got %q\nwant %q", got, c.want)
			}
			joined := strings.Join(notes, "\n")
			for _, w := range c.inNotes {
				if !strings.Contains(joined, w) {
					t.Errorf("notes lack %q:\n%s", w, joined)
				}
			}
		})
	}
}

func TestResolveConflictEdits_Refusals(t *testing.T) {
	for _, c := range []struct {
		name, in string
		edits    []strEdit
		want     string
	}{
		{"hunk past the last", twoHunks, []strEdit{{Conflict: 3, Take: takeOurs}}, "conflict 3: the file has 2 hunks, lines 2-6, 8-14"},
		{"no markers", "plain\n", []strEdit{{Take: takeOurs}}, "no conflict markers"},
		{"8-character markers are text", "<<<<<<<< a\nx\n========\ny\n>>>>>>>> b\n", []strEdit{{Take: takeOurs}}, "only git's default 7-character markers"},
		{"a labelled ======= is text, not the separator", "<<<<<<< a\nx\n======= y\nz\n>>>>>>> b\n", []strEdit{{Take: takeOurs}}, "`>>>>>>>` before the `=======`"},
		{"malformed markers name the line", "a\n<<<<<<< x\nb\n", []strEdit{{Take: takeOurs}}, "line 2"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := resolveConflictEdits(c.in, c.edits)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want it to contain %q", err, c.want)
			}
			if !isEditLogicError(err) {
				t.Errorf("%v is retryable; a refusal about the file's markers must not be retried", err)
			}
		})
	}
}

func TestValidateEditItems(t *testing.T) {
	for _, c := range []struct {
		name    string
		args    string
		wantErr string // "" = valid
	}{
		{"take all", `{"file_path":"f","edits":[{"take":"ours"}]}`, ""},
		{"one hunk by take", `{"file_path":"f","edits":[{"conflict":2,"take":"theirs_ours"}]}`, ""},
		{"one hunk by new_string", `{"file_path":"f","edits":[{"conflict":1,"new_string":""}]}`, ""},
		{"a text edit still needs new_string", `{"file_path":"f","edits":[{"old_string":"a"}]}`, `missing required parameter "edits[].new_string"`},
		{"an empty new_string still deletes", `{"file_path":"f","edits":[{"old_string":"a","new_string":""}]}`, ""},
		{"a null new_string is missing, not a deletion", `{"file_path":"f","edits":[{"old_string":"a","new_string":null}]}`, `missing required parameter "edits[].new_string"`},
		{"a type error names the item field", `{"file_path":"f","edits":[{"take":5}]}`, "Go struct field editFileArgs.edits[].take of type string"},
		{"mixed with a text edit", `{"file_path":"f","edits":[{"conflict":1,"take":"ours"},{"old_string":"a","new_string":"b"}]}`, "text edit in a batch that resolves conflict hunks"},
		{"with apply_partial", `{"file_path":"f","apply_partial":true,"edits":[{"take":"ours"}]}`, "apply_partial"},
		{"take and new_string", `{"file_path":"f","edits":[{"conflict":1,"take":"ours","new_string":"x"}]}`, "not both"},
		{"conflict alone", `{"file_path":"f","edits":[{"conflict":1}]}`, "needs take"},
		{"unknown take", `{"file_path":"f","edits":[{"take":"mine"}]}`, `take "mine" is not one of`},
		{"negative hunk", `{"file_path":"f","edits":[{"conflict":-1,"take":"ours"}]}`, "numbered from 1"},
		{"hunk twice", `{"file_path":"f","edits":[{"conflict":1,"take":"ours"},{"conflict":1,"take":"theirs"}]}`, "resolved twice"},
		{"take all beside another", `{"file_path":"f","edits":[{"take":"ours"},{"conflict":1,"take":"theirs"}]}`, "must be the only edit"},
		{"with old_string", `{"file_path":"f","edits":[{"conflict":1,"take":"ours","old_string":"a"}]}`, "cannot be combined with old_string"},
		{"with a range", `{"file_path":"f","edits":[{"take":"ours","start_line":3}]}`, "cannot be combined"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := parseEditFileArgs(json.RawMessage(c.args))
			switch {
			case c.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)):
				t.Fatalf("err = %v, want it to contain %q", err, c.wantErr)
			}
		})
	}
}

// unmergedRepo stops a merge of topic into the default branch on c.txt, so
// c.txt is unmerged and carries one hunk: "main" ours, "topic" theirs.
func unmergedRepo(t *testing.T) string {
	t.Helper()
	repo, _, _ := conflictRepo(t)
	cmd := gitCommand(t.Context(), "merge", "-q", "topic")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("the merge was expected to stop on a conflict:\n%s", out)
	}
	return repo
}

// TestEditFile_ResolvesAnUnmergedFileWithoutDirtyOk: the dirty guard lets a
// conflict batch through for a path git lists as unmerged, and for nothing
// else: a text edit to that path, and a conflict edit to a dirty file git does
// not list, are still refused.
func TestEditFile_ResolvesAnUnmergedFileWithoutDirtyOk(t *testing.T) {
	t.Parallel()
	repo := unmergedRepo(t)
	c := filepath.Join(repo, "c.txt")

	_, err := callEditFile(t, map[string]any{"file_path": c, "edits": []map[string]any{{"old_string": "main", "new_string": "x"}}})
	if err == nil || !strings.Contains(err.Error(), "uncommitted changes") {
		t.Errorf("a text edit to the unmerged file: want the dirty refusal, got %v", err)
	}

	// A file that is dirty and carries markers, but that git does not list as unmerged.
	gwWrite(t, repo, "d.txt", "committed\n")
	gwGit(t, repo, "add", "d.txt")
	stray := filepath.Join(repo, "d.txt")
	if err := os.WriteFile(stray, []byte("<<<<<<< a\nx\n=======\ny\n>>>>>>> b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = callEditFile(t, map[string]any{"file_path": stray, "edits": []map[string]any{{"take": "ours"}}})
	if err == nil || !strings.Contains(err.Error(), "uncommitted changes") {
		t.Errorf("a conflict edit to a dirty file git does not list as unmerged: want the dirty refusal, got %v", err)
	}

	out, err := callEditFile(t, map[string]any{"file_path": c, "edits": []map[string]any{{"take": "theirs"}}})
	if err != nil {
		t.Fatalf("take theirs on the unmerged file: %v", err)
	}
	if body, _ := os.ReadFile(c); string(body) != "topic\n" {
		t.Errorf("c.txt = %q, want the topic side", body)
	}
	for _, want := range []string{`kept theirs ("topic")`, "no conflict markers left", `subcommand "add"`} {
		if !strings.Contains(out, want) {
			t.Errorf("reply lacks %q:\n%s", want, out)
		}
	}
	if staged := gwGit(t, repo, "diff", "--name-only", "--diff-filter=U"); staged != "c.txt" {
		t.Errorf("unmerged paths after the edit = %q, want c.txt still unmerged: edit_file never stages", staged)
	}
	if strings.Contains(out, "a rebase is in progress") {
		t.Errorf("a merge conflict reply must not speak of a rebase:\n%s", out)
	}
}

// TestEditFile_GlobNamedFileIsNotUnmerged: the unmerged check takes the file
// name literally. ?.txt as a pattern matches the unmerged q.txt beside it, so
// a dirty, merged ?.txt carrying marker text used to slip past the guard.
func TestEditFile_GlobNamedFileIsNotUnmerged(t *testing.T) {
	t.Parallel()
	repo, _, _ := conflictRepo(t)
	gwGit(t, repo, "mv", "c.txt", "q.txt")
	gwGit(t, repo, "commit", "-q", "-m", "rename to q")
	gwGit(t, repo, "switch", "-q", "topic")
	gwGit(t, repo, "mv", "c.txt", "q.txt")
	gwGit(t, repo, "commit", "-q", "-m", "rename to q")
	gwWrite(t, repo, "?.txt", "committed\n")
	gwGit(t, repo, "add", "--", ":(literal)?.txt")
	gwGit(t, repo, "commit", "-q", "-m", "glob-named file")
	gwGit(t, repo, "switch", "-q", "-")
	cmd := gitCommand(t.Context(), "merge", "-q", "topic")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("the merge was expected to stop on a conflict:\n%s", out)
	}
	if unmerged := gwGit(t, repo, "diff", "--name-only", "--diff-filter=U"); unmerged != "q.txt" {
		t.Fatalf("fixture: unmerged = %q, want q.txt", unmerged)
	}
	glob := filepath.Join(repo, "?.txt")
	const dirty = "<<<<<<< a\nmine\n=======\nyours\n>>>>>>> b\n"
	if err := os.WriteFile(glob, []byte(dirty), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := callEditFile(t, map[string]any{"file_path": glob, "edits": []map[string]any{{"take": "ours"}}})
	if err == nil || !strings.Contains(err.Error(), "uncommitted changes") {
		t.Errorf("a conflict edit to the dirty, merged ?.txt: want the dirty refusal, got %v", err)
	}
	if body, _ := os.ReadFile(glob); string(body) != dirty {
		t.Errorf("?.txt = %q, want it untouched", body)
	}
}

// TestEditFile_ConflictReplyDuringARebaseNamesTheSides: in a rebase git's ours
// is the upstream, the reverse of a merge, so the reply says so.
func TestEditFile_ConflictReplyDuringARebaseNamesTheSides(t *testing.T) {
	t.Parallel()
	repo, base, _ := conflictRepo(t)
	gwGit(t, repo, "config", "--unset", "core.editor")
	gwGit(t, repo, "switch", "-q", "topic")
	cmd := gitCommand(t.Context(), "rebase", base)
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("the rebase was expected to stop on a conflict:\n%s", out)
	}
	out, err := callEditFile(t, map[string]any{"file_path": filepath.Join(repo, "c.txt"), "edits": []map[string]any{{"take": "theirs"}}})
	if err != nil {
		t.Fatalf("take theirs mid-rebase: %v", err)
	}
	if !strings.Contains(out, rebaseSidesNote) {
		t.Errorf("reply lacks %q:\n%s", rebaseSidesNote, out)
	}
}

func TestReadFile_ListsConflictHunks(t *testing.T) {
	dir := t.TempDir()
	read := func(name, content string, extra map[string]any) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		args := map[string]any{"file_path": p}
		for k, v := range extra {
			args[k] = v
		}
		out, err := NewReadFile(nil).Execute(t.Context(), mustJSON(args))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	header := func(out string) string { return out[:strings.Index(out, "\n\n")] }

	if got := header(read("two.txt", twoHunks, nil)); !strings.Contains(got, "# conflicts: 2 hunks, lines 2-6, 8-14;") {
		t.Errorf("whole-file read header lacks the hunk list:\n%s", got)
	}
	if got := header(read("bad.txt", "a\n<<<<<<< x\nb\n", nil)); !strings.Contains(got, "line 2") {
		t.Errorf("malformed markers: header should name the line:\n%s", got)
	}
	for _, c := range []struct {
		name, content string
		extra         map[string]any
	}{
		{"plain.txt", "no markers\n=======\n", nil},
		{"ranged.txt", twoHunks, map[string]any{"start_line": 1, "end_line": 4}},
		// A read cut at the size cap is not the whole file either.
		{"cut.txt", twoHunks + strings.Repeat("filler line to pass the read cap\n", 8000), nil},
	} {
		if got := header(read(c.name, c.content, c.extra)); strings.Contains(got, "# conflicts") {
			t.Errorf("%s: unexpected conflicts line:\n%s", c.name, got)
		}
	}
}

// TestArrayItemKeysSharedWithTheTopLevel pins which edits-style array items
// declare a key the tool also takes at the top level. When the daemon wraps
// stray top-level item keys into a missing array, such a key travels with the
// wrap (internal/mcp/argrelocate.go); a new overlap would change what a
// shorthand call means, so it has to be added here on purpose.
func TestArrayItemKeysSharedWithTheTopLevel(t *testing.T) {
	type objSchema struct {
		Properties map[string]struct {
			Type  string     `json:"type"`
			Items *objSchema `json:"items"`
		} `json:"properties"`
	}
	var got []string
	for _, tl := range append(leanToolSet(), nonLeanToolSet()...) {
		var s objSchema
		if err := json.Unmarshal(tl.InputSchema(), &s); err != nil {
			t.Fatalf("%s: %v", tl.Name(), err)
		}
		for arr, p := range s.Properties {
			if p.Type != "array" || p.Items == nil {
				continue
			}
			for k := range p.Items.Properties {
				if _, top := s.Properties[k]; top {
					got = append(got, tl.Name()+"."+arr+"[]."+k)
				}
			}
		}
	}
	slices.Sort(got)
	if want := []string{"edit_file.edits[].new_string"}; !slices.Equal(got, want) {
		t.Errorf("array item keys also declared at the top level = %v, want %v", got, want)
	}
}
