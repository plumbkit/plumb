package cli

// conn_stale_attribution_test.go — stale-read attribution end to end: two real
// connection sessions on one workspace, the real write tools, the real history
// writer and a real history.db read back through writersSince. Nothing about who
// wrote is faked, so these tests fail if the identity stamped on a history row,
// the sha chain, the flush before the read, or the classifier is wrong.

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/history"
	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/testkit"
	"github.com/plumbkit/plumb/internal/tools"
)

// attribRig is a workspace with a shared history store and a factory for
// sessions attached to it, as the daemon shares one store across connections.
type attribRig struct {
	t     *testing.T
	root  string
	store *config.Store // the global config every session subscribes to
	hs    *historyStore
	cs    func(proxy, root string) *connSession
}

func newAttribRig(t *testing.T) *attribRig {
	t.Helper()
	return newAttribRigMarked(t, true)
}

// newAttribRigMarked is a rig whose root carries a project marker (.git) or, with
// marked false, none, so a path under it detects no project of its own.
func newAttribRigMarked(t *testing.T, marked bool) *attribRig {
	t.Helper()
	return newAttribRigWith(t, marked, nil)
}

// newAttribRigWith is newAttribRigMarked over a global config the caller adjusts.
func newAttribRigWith(t *testing.T, marked bool, adjust func(*config.Config)) *attribRig {
	t.Helper()
	store, ss := newOriginStore(t) // also points XDG_DATA_HOME at a private dir
	if adjust != nil {
		cfg := config.Defaults()
		adjust(&cfg)
		store = config.NewStore(cfg)
	}
	root := testkit.TempDir(t)
	if marked {
		testkit.GitDir(t, root)
	}
	r := &attribRig{t: t, root: root, store: store, hs: newHistoryStore(nil)}
	t.Cleanup(r.hs.Close)
	r.cs = func(proxy, pin string) *connSession {
		s := newPersistSession(t, store, ss, proxy)
		s.historyStore = r.hs
		if _, err := s.repinWorkspace(context.Background(), "file://"+pin, "", false, false); err != nil {
			t.Fatalf("pin %s: %v", proxy, err)
		}
		return s
	}
	return r
}

func (r *attribRig) session(name string) *connSession { return r.cs("proxy-"+name, r.root) }

// sessionAt is a session pinned at a root other than the rig's, such as a project
// inside it.
func (r *attribRig) sessionAt(name, root string) *connSession { return r.cs("proxy-"+name, root) }

// file writes a fixture file and returns its path. The file is backdated: Linux
// stamps mtimes from a coarse clock (a jiffy, about 4 ms), so an edit made right
// after the fixture was written can keep its mtime, and an expected_mtime token
// taken before that edit would still match and not be refused.
func (r *attribRig) file(name, content string) string {
	r.t.Helper()
	p := filepath.Join(r.root, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
	earlier := time.Now().Add(-2 * time.Second)
	if err := os.Chtimes(p, earlier, earlier); err != nil {
		r.t.Fatal(err)
	}
	return p
}

var readHeader = regexp.MustCompile(`mtime=(\S+) sha256=([0-9a-f]{64})`)

// read is the real read_file, recorded in s's read tracker; it returns the
// version header an agent would copy into expected_mtime / expected_sha.
func (r *attribRig) read(s *connSession, path string) (mtime, sha string) {
	r.t.Helper()
	rf := tools.NewReadFile(s.readTracker).WithReadsFor(s.readTrackerFor).WithWorkspace(s.workspaceFor)
	out, err := rf.Execute(context.Background(), attribJSON(r.t, map[string]any{"file_path": path}))
	if err != nil {
		r.t.Fatalf("read_file: %v", err)
	}
	m := readHeader.FindStringSubmatch(out)
	if m == nil {
		r.t.Fatalf("no version header in read_file output:\n%s", out)
	}
	return m[1], m[2]
}

// edit is the real edit_file on s's connection.
func (r *attribRig) edit(s *connSession, path, old, repl string, extra map[string]any) (string, error) {
	r.t.Helper()
	args := map[string]any{
		"file_path": path,
		"edits":     []map[string]string{{"old_string": old, "new_string": repl}},
	}
	for k, v := range extra {
		args[k] = v
	}
	return tools.NewEditFile(s.buildWriteDeps()).Execute(context.Background(), attribJSON(r.t, args))
}

func attribJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// nativeWrite changes path the way an editor, a formatter or git would: no plumb
// tool, so no history row.
func (r *attribRig) nativeWrite(path, content string) {
	r.t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
	later := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, later, later); err != nil {
		r.t.Fatal(err)
	}
}

// settle opens the shared store, if nothing has yet, and waits until the writer has
// dealt with every write recorded so far, so that a lookup finds neither to be done.
func (r *attribRig) settle() {
	r.t.Helper()
	store := r.hs.store()
	if store == nil {
		r.t.Fatal("setup: the shared history store did not open")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := store.Sync(ctx); err != nil {
		r.t.Fatalf("setup: the recorded writes were not committed: %v", err)
	}
}

// refuse is refuseUnsettled once history has settled. A refusal looks its cause up
// within a few hundred milliseconds, its flush of the queue included, and gives a
// vaguer answer when that runs out, as a commit on a loaded machine makes it.
// TestStaleAttribution_ALookupFlushesTheQueue covers the flush.
func (r *attribRig) refuse(s *connSession, path, old, repl string, extra map[string]any) string {
	r.t.Helper()
	r.settle()
	return r.refuseUnsettled(s, path, old, repl, extra)
}

// refuseUnsettled runs an edit that must be refused and returns the refusal's text.
func (r *attribRig) refuseUnsettled(s *connSession, path, old, repl string, extra map[string]any) string {
	r.t.Helper()
	out, err := r.edit(s, path, old, repl, extra)
	if err == nil {
		r.t.Fatalf("the edit must be refused, but it applied:\n%s", out)
	}
	return err.Error()
}

func requireAll(t *testing.T, msg string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(msg, w) {
			t.Errorf("refusal lacks %q:\n%s", w, msg)
		}
	}
}

func requireNone(t *testing.T, msg string, banned ...string) {
	t.Helper()
	for _, b := range banned {
		if strings.Contains(msg, b) {
			t.Errorf("refusal must not contain %q:\n%s", b, msg)
		}
	}
}

// Acceptance 1: A reads, B writes through plumb, A's edit with the old token is
// refused with B's session name, "peer" and an age. Control: when B changes the
// file with a native write instead, A's refusal says "outside plumb", so the
// classifier is not a constant.
func TestStaleAttribution_PeerWriteIsNamed(t *testing.T) {
	for _, token := range []string{"expected_mtime", "expected_sha"} {
		t.Run(token, func(t *testing.T) {
			rig := newAttribRig(t)
			a, b := rig.session("a"), rig.session("b")
			path := rig.file("shared.txt", "alpha\nbeta\n")
			mtime, sha := rig.read(a, path)
			tok := map[string]any{"expected_mtime": mtime}
			if token == "expected_sha" {
				tok = map[string]any{"expected_sha": sha}
			}

			if out, err := rig.edit(b, path, "alpha", "alpha (B)", nil); err != nil {
				t.Fatalf("B's edit: %v\n%s", err, out)
			}
			msg := rig.refuse(a, path, "beta", "beta (A)", tok)
			requireAll(t, msg, "cause: peer", b.sessionName(), " ago (history #")
			requireNone(t, msg, "cause: self", "cause: outside plumb", "cause: unknown")
			if a.sessionName() == b.sessionName() {
				t.Fatal("the two sessions share a name, so the assertion above cannot tell them apart")
			}
			requireNone(t, msg, "changed it "+a.sessionName()) // never the refused agent itself
		})
	}

	t.Run("control: a native write is outside plumb", func(t *testing.T) {
		rig := newAttribRig(t)
		a := rig.session("a")
		path := rig.file("shared.txt", "alpha\nbeta\n")
		mtime, _ := rig.read(a, path)
		rig.nativeWrite(path, "alpha (native)\nbeta\n")

		msg := rig.refuse(a, path, "beta", "beta (A)", map[string]any{"expected_mtime": mtime})
		requireAll(t, msg, "cause: outside plumb")
		requireNone(t, msg, "cause: peer", "cause: self", "cause: unknown")
	})

	t.Run("control: a formatter after a recorded write is outside plumb", func(t *testing.T) {
		rig := newAttribRig(t)
		a, b := rig.session("a"), rig.session("b")
		path := rig.file("shared.txt", "alpha\nbeta\n")
		mtime, _ := rig.read(a, path)
		if _, err := rig.edit(b, path, "alpha", "alpha (B)", nil); err != nil {
			t.Fatal(err)
		}
		rig.nativeWrite(path, "alpha (B) formatted\nbeta\n") // after B's recorded write

		msg := rig.refuse(a, path, "beta", "beta (A)", map[string]any{"expected_mtime": mtime})
		requireAll(t, msg, "cause: outside plumb")
		requireNone(t, msg, "cause: peer") // B did write, but the current bytes are not B's
	})
}

// Acceptance 2: A reads, A writes, A edits with the original token: "self", and
// the message says the token predates the agent's own write. Control: remove A's
// intervening write and "self" never appears.
func TestStaleAttribution_OwnWriteIsSelf(t *testing.T) {
	for _, token := range []string{"expected_mtime", "expected_sha"} {
		t.Run(token, func(t *testing.T) {
			rig := newAttribRig(t)
			a := rig.session("a")
			path := rig.file("shared.txt", "alpha\nbeta\n")
			mtime, sha := rig.read(a, path)
			tok := map[string]any{"expected_mtime": mtime}
			if token == "expected_sha" {
				tok = map[string]any{"expected_sha": sha}
			}

			if out, err := rig.edit(a, path, "alpha", "alpha (A)", nil); err != nil {
				t.Fatalf("A's own edit: %v\n%s", err, out)
			}
			msg := rig.refuse(a, path, "beta", "beta (A2)", tok)
			requireAll(t, msg, "cause: self", "your own write", "your token predates it", "history #")
			requireNone(t, msg, "cause: peer", "cause: outside plumb", "cause: unknown")
		})
	}

	t.Run("control: without A's own write the same refusal is never self", func(t *testing.T) {
		rig := newAttribRig(t)
		a, b := rig.session("a"), rig.session("b")
		path := rig.file("shared.txt", "alpha\nbeta\n")
		mtime, _ := rig.read(a, path)
		if _, err := rig.edit(b, path, "alpha", "alpha (B)", nil); err != nil { // B, not A, intervenes
			t.Fatal(err)
		}
		msg := rig.refuse(a, path, "beta", "beta (A)", map[string]any{"expected_mtime": mtime})
		requireNone(t, msg, "cause: self")
		requireAll(t, msg, "cause: peer")
	})

	t.Run("a peer's write before A's own still names the peer", func(t *testing.T) {
		rig := newAttribRig(t)
		a, b := rig.session("a"), rig.session("b")
		path := rig.file("shared.txt", "alpha\nbeta\ngamma\n")
		_, sha := rig.read(a, path)
		if _, err := rig.edit(b, path, "alpha", "alpha (B)", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := rig.edit(a, path, "gamma", "gamma (A)", map[string]any{"reconcile": true}); err != nil {
			t.Fatalf("A's reconciled edit: %v", err)
		}
		msg := rig.refuse(a, path, "beta", "beta (A2)", map[string]any{"expected_sha": sha})
		requireAll(t, msg, "cause: peer", b.sessionName())
		requireNone(t, msg, "cause: self")
	})
}

// Acceptance 3: with history disabled the message says "unknown (history off)",
// not "outside plumb". Control: with it on, the same sequence is classified.
func TestStaleAttribution_HistoryOffIsUnknown(t *testing.T) {
	sequence := func(t *testing.T, historyOn bool) string {
		t.Helper()
		rig := newAttribRig(t)
		a, b := rig.session("a"), rig.session("b")
		for _, s := range []*connSession{a, b} {
			s.mutate(func(v *sessionView) { v.history.Enabled = historyOn })
		}
		path := rig.file("shared.txt", "alpha\nbeta\n")
		mtime, _ := rig.read(a, path)
		if out, err := rig.edit(b, path, "alpha", "alpha (B)", nil); err != nil {
			t.Fatalf("B's edit: %v\n%s", err, out)
		}
		return rig.refuse(a, path, "beta", "beta (A)", map[string]any{"expected_mtime": mtime})
	}

	off := sequence(t, false)
	requireAll(t, off, "cause: unknown (history off)")
	requireNone(t, off, "outside plumb", "cause: peer", "cause: self")

	on := sequence(t, true)
	requireAll(t, on, "cause: peer")
	requireNone(t, on, "cause: unknown")
}

// History can be off for the project a write landed in while the connection's own
// project has it on: recording follows the config of the project the write landed
// in, and the connection's view describes only its own. Here the global [history]
// is off and the connection's project (alone) turned it on, as a trusted project
// config can, so a write into a nested project records no row. The refusal must say
// unknown, not "outside plumb": an empty history there is not proof that no plumb
// write happened. Control: with the global config on, the same layout names the peer.
func TestStaleAttribution_HistoryOffInTheWrittenProjectIsUnknown(t *testing.T) {
	sequence := func(t *testing.T, globalOn bool) string {
		t.Helper()
		rig := newAttribRigWith(t, true, func(c *config.Config) { c.History.Enabled = globalOn })
		nested := filepath.Join(rig.root, "nested")
		testkit.GitDir(t, nested)
		a, b := rig.session("a"), rig.session("b")
		for _, s := range []*connSession{a, b} {
			s.mutate(func(v *sessionView) { v.history.Enabled = true })
		}
		path := rig.file(filepath.Join("nested", "shared.txt"), "alpha\nbeta\n")
		if got := a.historyConfigFor(a.historyRootFor(context.Background(), path)).Enabled; got != globalOn {
			t.Fatalf("setup: history enabled for the written project = %v, want %v", got, globalOn)
		}
		if v := a.view(); !v.history.Enabled {
			t.Fatal("setup: the connection's own project must have history on")
		}
		mtime, _ := rig.read(a, path)
		if out, err := rig.edit(b, path, "alpha", "alpha (B)", nil); err != nil {
			t.Fatalf("B's edit: %v\n%s", err, out)
		}
		return rig.refuse(a, path, "beta", "beta (A)", map[string]any{"expected_mtime": mtime})
	}

	off := sequence(t, false)
	requireAll(t, off, "cause: unknown")
	requireNone(t, off, "outside plumb", "cause: peer", "cause: self")

	on := sequence(t, true)
	requireAll(t, on, "cause: peer")
	requireNone(t, on, "cause: unknown")
}

// Acceptance 4: a refusal for a never-read file (strict mode) is not attributed
// to a peer. Control: the same file after a peer write, once read, is.
func TestStaleAttribution_StrictNeverReadIsNotAPeer(t *testing.T) {
	rig := newAttribRig(t)
	a, b := rig.session("a"), rig.session("b")
	a.mutate(func(v *sessionView) { v.edits.Strict = true })
	path := rig.file("shared.txt", "alpha\nbeta\n")

	// B writes through plumb; A has never read the file.
	if out, err := rig.edit(b, path, "alpha", "alpha (B)", nil); err != nil {
		t.Fatalf("B's edit: %v\n%s", err, out)
	}
	msg := rig.refuse(a, path, "beta", "beta (A)", nil)
	requireAll(t, msg, "has not been read in this daemon session")
	requireNone(t, msg, "cause:", "peer", b.sessionName())

	// Control: A reads, B writes again, and A's strict refusal now names B.
	rig.read(a, path)
	if out, err := rig.edit(b, path, "beta", "beta (B)", nil); err != nil {
		t.Fatalf("B's second edit: %v\n%s", err, out)
	}
	msg = rig.refuse(a, path, "alpha (B)", "alpha (A)", nil)
	requireAll(t, msg, "strict mode", "cause: peer", b.sessionName())
}

// A refusal asks the history only once it is certain the file changed, and a
// clean write on a real connection never does: the history store is read, not
// touched, on the write path. The writer's own queue is the witness: a clean edit
// adds exactly its own row, and the lookup adds none.
func TestStaleAttribution_RefusalDoesNotWriteHistory(t *testing.T) {
	rig := newAttribRig(t)
	a, b := rig.session("a"), rig.session("b")
	path := rig.file("shared.txt", "alpha\nbeta\n")
	mtime, _ := rig.read(a, path)
	if _, err := rig.edit(b, path, "alpha", "alpha (B)", nil); err != nil {
		t.Fatal(err)
	}
	before := rig.hs.store().Enqueued()
	rig.refuse(a, path, "beta", "beta (A)", map[string]any{"expected_mtime": mtime})
	if after := rig.hs.store().Enqueued(); after != before {
		t.Errorf("a refusal enqueued %d history rows; it writes nothing", after-before)
	}
	// Control: a successful edit does enqueue, so the counter is live.
	if _, err := rig.edit(b, path, "beta", "beta (B)", nil); err != nil {
		t.Fatal(err)
	}
	if rig.hs.store().Enqueued() == before {
		t.Error("control: a clean edit enqueued nothing, so the counter above proves nothing")
	}
}

// The chain belongs to the file, not to one project's rows. With no project
// marker anywhere, a write is filed under the root its agent is pinned at, so a
// caller pinned at a directory and a peer pinned at a directory inside it file
// their rows for one file under different roots; the caller's refusal must still
// find the peer's.
func TestStaleAttribution_PeerPinnedAtAnotherRootIsFound(t *testing.T) {
	rig := newAttribRigMarked(t, false)
	inner := filepath.Join(rig.root, "inner")
	if err := os.MkdirAll(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	a, b := rig.session("a"), rig.sessionAt("b", inner)
	path := rig.file(filepath.Join("inner", "shared.txt"), "alpha\nbeta\n")
	if a.historyRootFor(context.Background(), path) == b.historyRootFor(context.Background(), path) {
		t.Fatal("setup: the two sessions must file this path under different roots")
	}
	mtime, _ := rig.read(a, path)

	if out, err := rig.edit(b, path, "alpha", "alpha (B)", nil); err != nil {
		t.Fatalf("B's edit: %v\n%s", err, out)
	}
	msg := rig.refuse(a, path, "beta", "beta (A)", map[string]any{"expected_mtime": mtime})
	requireAll(t, msg, "cause: peer", b.sessionName())
	requireNone(t, msg, "cause: outside plumb")
}

// Rows for other files are not part of this file's chain, and a write to another
// file after the peer's does not hide the peer.
func TestStaleAttribution_OtherFilesAreNotInTheChain(t *testing.T) {
	rig := newAttribRig(t)
	a, b := rig.session("a"), rig.session("b")
	path := rig.file("shared.txt", "alpha\nbeta\n")
	other := rig.file("other.txt", "one\n")
	mtime, _ := rig.read(a, path)
	if _, err := rig.edit(b, path, "alpha", "alpha (B)", nil); err != nil {
		t.Fatal(err)
	}
	if out, err := rig.edit(b, other, "one", "two", nil); err != nil { // newest row in the workspace, but not this file's
		t.Fatalf("B's other edit: %v\n%s", err, out)
	}
	msg := rig.refuse(a, path, "beta", "beta (A)", map[string]any{"expected_mtime": mtime})
	requireAll(t, msg, "cause: peer")
	requireNone(t, msg, "cause: outside plumb")
}

// writersFromEntries is the identity rule: who is "self", and when the answer is
// "cannot say".
func TestWritersFromEntries(t *testing.T) {
	sha := func(b byte) []byte { return []byte{b, 1, 2, 3} }
	entry := func(seq int64, agent, session string, before, after byte) history.Entry {
		return history.Entry{Seq: seq, LogicalAgent: agent, SessionID: session, BeforeSHA: sha(before), AfterSHA: sha(after), SessionName: "n" + session}
	}
	hexOf := func(b byte) string { return hex.EncodeToString(sha(b)) }

	t.Run("an identified caller owns its agent id on any connection", func(t *testing.T) {
		rows, ok := writersFromEntries([]history.Entry{
			entry(2, "me", "other-conn", 2, 3), entry(1, "peer", "conn", 1, 2),
		}, "", "conn", "me", 10)
		if !ok || len(rows) != 1 || !rows[0].Self {
			t.Fatalf("rows = %+v ok=%v, want the newest, self", rows, ok)
		}
	})
	t.Run("a sub-agent on the caller's connection is a peer, marked as sharing it", func(t *testing.T) {
		rows, ok := writersFromEntries([]history.Entry{entry(2, "sub", "conn", 2, 3)}, "", "conn", "me", 10)
		if !ok || rows[0].Self {
			t.Fatalf("a different agent on the same connection must not be self: %+v", rows)
		}
		if !rows[0].SameConnection {
			t.Fatalf("its session name is the caller's own, so the row must say it shares the connection: %+v", rows[0])
		}
		// Controls: another connection's peer and the caller's own row are not marked.
		other, _ := writersFromEntries([]history.Entry{entry(2, "sub", "other-conn", 2, 3)}, "", "conn", "me", 10)
		if other[0].SameConnection {
			t.Fatalf("a peer on another connection is not on the caller's: %+v", other[0])
		}
		own, _ := writersFromEntries([]history.Entry{entry(2, "me", "conn", 2, 3)}, "", "conn", "me", 10)
		if !own[0].Self || own[0].SameConnection {
			t.Fatalf("the caller's own row is self, not a peer sharing its connection: %+v", own[0])
		}
	})
	t.Run("an unidentified row beside an identified caller is ambiguous, not a guess", func(t *testing.T) {
		if rows, ok := writersFromEntries([]history.Entry{entry(2, "", "conn", 2, 3)}, "", "conn", "me", 10); ok || rows != nil {
			t.Fatalf("want (nil,false), got %+v ok=%v", rows, ok)
		}
	})
	t.Run("an unstamped row on another connection is that connection's agent, not ambiguous", func(t *testing.T) {
		rows, ok := writersFromEntries([]history.Entry{entry(2, "", "other-conn", 2, 3)}, "", "conn", "me", 10)
		if !ok || len(rows) != 1 || rows[0].Self {
			t.Fatalf("rows = %+v ok=%v, want one peer row", rows, ok)
		}
	})
	t.Run("control: the same unidentified row is self to an unidentified caller", func(t *testing.T) {
		rows, ok := writersFromEntries([]history.Entry{entry(2, "", "conn", 2, 3)}, "", "conn", "", 10)
		if !ok || !rows[0].Self {
			t.Fatalf("rows = %+v ok=%v", rows, ok)
		}
	})
	t.Run("an unidentified caller does not own a stamped agent's row on its own connection", func(t *testing.T) {
		rows, ok := writersFromEntries([]history.Entry{entry(2, "agent-x", "conn", 2, 3)}, "", "conn", "", 10)
		if !ok || rows[0].Self {
			t.Fatalf("rows = %+v ok=%v, want a peer row", rows, ok)
		}
	})
	t.Run("an unidentified caller never owns another connection's row", func(t *testing.T) {
		rows, _ := writersFromEntries([]history.Entry{entry(2, "", "other", 2, 3)}, "", "conn", "", 10)
		if rows[0].Self {
			t.Fatal("another connection's unidentified write is not the caller's")
		}
	})
	t.Run("cuts after the row whose before side is the version asked for", func(t *testing.T) {
		es := []history.Entry{entry(3, "p", "c", 3, 4), entry(2, "p", "c", 2, 3), entry(1, "p", "c", 1, 2)}
		rows, ok := writersFromEntries(es, hexOf(2), "conn", "me", 10)
		if !ok || len(rows) != 2 || rows[1].Seq != 2 {
			t.Fatalf("rows = %+v ok=%v, want seqs 3,2", rows, ok)
		}
	})
	t.Run("a full page that never reached the version cannot vouch", func(t *testing.T) {
		es := []history.Entry{entry(3, "p", "c", 3, 4), entry(2, "p", "c", 2, 3)}
		if _, ok := writersFromEntries(es, hexOf(9), "conn", "me", 2); ok {
			t.Fatal("a page of exactly the limit may have more behind it")
		}
		// Control: the same rows under a larger limit are the whole history.
		if _, ok := writersFromEntries(es, hexOf(9), "conn", "me", 3); !ok {
			t.Fatal("control: a short page is everything there is")
		}
	})
	t.Run("a rename or copy replaces the path's content", func(t *testing.T) {
		e := entry(2, "p", "c", 2, 3)
		e.From = "elsewhere.txt"
		rows, _ := writersFromEntries([]history.Entry{e}, "", "conn", "me", 10)
		if !rows[0].Replaces {
			t.Fatal("a row with a source must be marked as replacing")
		}
	})
	t.Run("the gap flags carry through", func(t *testing.T) {
		e := entry(2, "p", "c", 2, 3)
		e.GapBefore, e.GapDropped = true, true
		rows, _ := writersFromEntries([]history.Entry{e}, "", "conn", "me", 10)
		if !rows[0].GapBefore || !rows[0].GapDropped {
			t.Fatalf("flags lost: %+v", rows[0])
		}
	})
}

// A caller with no identity cannot tell its writes from a peer's, so it is told
// nothing rather than something false.
func TestWritersSince_NoIdentityIsUnknown(t *testing.T) {
	rig := newAttribRig(t)
	a := rig.session("a")
	path := rig.file("shared.txt", "alpha\n")
	rig.read(a, path)
	if _, err := rig.edit(a, path, "alpha", "alpha 2", nil); err != nil {
		t.Fatal(err)
	}
	rig.settle()
	if rows, ok := a.writersSince(mcp.WithLogicalAgent(context.Background(), ""), path, ""); !ok || len(rows) == 0 {
		t.Fatalf("control: an identified session reads its own row: %v %v", rows, ok)
	}
	a.setSessionID("")
	if rows, ok := a.writersSince(context.Background(), path, ""); ok || rows != nil {
		t.Fatalf("a caller with no identity must get (nil, false), got %v %v", rows, ok)
	}
}
