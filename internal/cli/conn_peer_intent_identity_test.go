package cli

// conn_peer_intent_identity_test.go — a peer-intent warning tells the calling
// agent's own intents from a peer's, through the real registration.
//
// share_intent files an intent under the caller's MAILBOX ID. The git tool's
// warning left out the intents filed under the caller's SESSION ID, and the two
// differ for the connection's owner while it holds a roster row of its own (it
// works in a workspace the connection is not pinned to): its session ID is the
// row's, its intents are the connection's. The owner was then warned about its
// own intent as though a peer had claimed it. The path hint appended to a tool
// result left out the CONNECTION's session ID instead, which is the owner's, so
// a second agent on the connection was hinted about its own intent and never the
// owner's.

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/collab"
)

const (
	ownerIntent = "OWNER-CLAIM rebasing the release branch"
	subIntent   = "SUBAGENT-CLAIM reworking the importer"
)

func TestGitPeerIntentWarning_TwoAgentsOnOneConnectionSeeEachOthersAndNotTheirOwn(t *testing.T) {
	w := newIdentityWorld(t)
	w.cfg.Collab.Intents = true
	root, shared := identityRepo(t), identityRepo(t)
	conn := w.conn("")
	const conv, sub = "conv-1", "conv-1/agent-7"

	conn.start(conv, root, conv, nil)
	conn.start(sub, "", sub, nil) // the connection is now shared
	// Both agents work in a workspace the connection is not pinned to, so the
	// owner holds a roster row of its own there and its session ID is the row's.
	move := map[string]any{"force": true}
	conn.start(conv, shared, conv, move)
	conn.start(sub, shared, sub, move)
	owner := stampedCtx(conv)
	if row, mailbox := conn.s.sessionIDFor(owner), conn.s.mailboxIDFor(owner); row == mailbox {
		t.Fatalf("precondition: the owner's session ID and mailbox ID should differ off the connection's root, both %q", row)
	}

	for agent, body := range map[string]string{conv: ownerIntent, sub: subIntent} {
		if out, isErr := conn.call(agent, "share_intent", map[string]any{"body": body}); isErr {
			t.Fatalf("share_intent as %q: %s", agent, out)
		}
	}

	commit := func(agent, file string) string {
		t.Helper()
		writeIdentityFile(t, filepath.Join(shared, file), "x\n")
		if out, isErr := conn.call(agent, "git", map[string]any{"subcommand": "add", "files": []string{file}, "repo": shared}); isErr {
			t.Fatalf("git add as %q: %s", agent, out)
		}
		// confirm: the other agent's commit moved HEAD, which holds this one.
		out, isErr := conn.call(agent, "git", map[string]any{"subcommand": "commit", "message": "by " + agent, "repo": shared, "confirm": true})
		if isErr {
			t.Fatalf("git commit as %q: %s", agent, out)
		}
		return out
	}

	ownerSees := commit(conv, "owner.txt")
	subSees := commit(sub, "sub.txt")

	// Each sees the other's intent: the warning fires, so the absence below is
	// not an unarmed warning.
	if !strings.Contains(ownerSees, "SUBAGENT-CLAIM") {
		t.Errorf("control: the owner's commit was not warned of the subagent's intent:\n%s", ownerSees)
	}
	if !strings.Contains(subSees, "OWNER-CLAIM") {
		t.Errorf("control: the subagent's commit was not warned of the owner's intent:\n%s", subSees)
	}
	// And neither is warned of its own.
	if strings.Contains(ownerSees, "OWNER-CLAIM") {
		t.Errorf("the owner's commit was warned of the owner's own intent as a peer's:\n%s", ownerSees)
	}
	if strings.Contains(subSees, "SUBAGENT-CLAIM") {
		t.Errorf("the subagent's commit was warned of its own intent as a peer's:\n%s", subSees)
	}
}

func TestIntentHint_TwoAgentsOnOneConnectionSeeEachOthersAndNotTheirOwn(t *testing.T) {
	w := newIdentityWorld(t)
	w.cfg.Collab.Intents = true
	root := identityRepo(t)
	conn := w.conn("")
	const conv, sub = "conv-1", "conv-1/agent-7"

	conn.start(conv, root, conv, nil)
	conn.start(sub, "", sub, nil) // the connection is now shared; both work in its root
	target := filepath.Join(root, "importer.go")
	for agent, body := range map[string]string{conv: ownerIntent, sub: subIntent} {
		args := map[string]any{"body": body, "path_globs": []string{"importer.go"}}
		if out, isErr := conn.call(agent, "share_intent", args); isErr {
			t.Fatalf("share_intent as %q: %s", agent, out)
		}
	}
	args := []byte(`{"file_path":"` + target + `"}`)
	ownerSees := conn.s.intentHint(stampedCtx(conv), args, root)
	subSees := conn.s.intentHint(stampedCtx(sub), args, root)

	// Each is hinted about the other's intent, so the hint is armed and the
	// absence below means something.
	if !strings.Contains(ownerSees, "SUBAGENT-CLAIM") {
		t.Errorf("control: the owner was not hinted about the subagent's intent: %q", ownerSees)
	}
	if !strings.Contains(subSees, "OWNER-CLAIM") {
		t.Errorf("control: the subagent was not hinted about the owner's intent: %q", subSees)
	}
	if strings.Contains(ownerSees, "OWNER-CLAIM") {
		t.Errorf("the owner was hinted about its own intent as a peer's: %q", ownerSees)
	}
	if strings.Contains(subSees, "SUBAGENT-CLAIM") {
		t.Errorf("the subagent was hinted about its own intent as a peer's: %q", subSees)
	}
}

// While a non-owner's roster row is catching up with its root (the row's folder
// lags the shard's), the inbox preview has no proven address for it: SelfID is "".
// An intent it filed is still bound to its row's ID, so comparing against that
// blank showed the agent its own claim as a peer's. The hint knows the caller by
// the identity its intents were filed under, not by the inbox's address.
func TestIntentHint_ARosterRowCatchingUpDoesNotShowAnAgentItsOwnIntent(t *testing.T) {
	w := newIdentityWorld(t)
	w.cfg.Collab.Intents = true
	root := identityRepo(t)
	conn := w.conn("")
	const conv, sub = "conv-1", "conv-1/agent-7"

	conn.start(conv, root, conv, nil)
	conn.start(sub, "", sub, nil)
	for agent, body := range map[string]string{conv: ownerIntent, sub: subIntent} {
		args := map[string]any{"body": body, "path_globs": []string{"importer.go"}}
		if out, isErr := conn.call(agent, "share_intent", args); isErr {
			t.Fatalf("share_intent as %q: %s", agent, out)
		}
	}
	args := []byte(`{"file_path":"` + filepath.Join(root, "importer.go") + `"}`)
	subCtx := stampedCtx(sub)
	if conn.s.knownInboxFor(subCtx).SelfID == "" {
		t.Fatal("precondition: the subagent should have an address before its row falls behind")
	}

	// The roster row now names a folder the agent has left.
	sh, owner := conn.s.callerFor(subCtx)
	if sh == nil || owner {
		t.Fatalf("precondition: the subagent should be a non-owner with a shard, got shard=%v owner=%v", sh, owner)
	}
	sh.mu.Lock()
	sh.rosterFolder = filepath.Join(root, "left-behind")
	sh.mu.Unlock()
	if got := conn.s.knownInboxFor(subCtx).SelfID; got != "" {
		t.Fatalf("precondition: a row catching up should leave the inbox without an address, got %q", got)
	}

	hint := conn.s.intentHint(subCtx, args, root)
	if !strings.Contains(hint, "OWNER-CLAIM") {
		t.Errorf("control: the subagent was not hinted about the owner's intent: %q", hint)
	}
	if strings.Contains(hint, "SUBAGENT-CLAIM") {
		t.Errorf("a subagent whose roster row was catching up was hinted about its own intent as a peer's: %q", hint)
	}
}

// A hint states an age once: "declared just now", or "declared 3 mins ago", never
// "declared just now ago".
func TestIntentHint_ReadsAsAnAgeNotAnAgeAgo(t *testing.T) {
	w := newIdentityWorld(t)
	w.cfg.Collab.Intents = true
	root := identityRepo(t)
	conn := w.conn("")
	const conv, sub = "conv-1", "conv-1/agent-7"

	conn.start(conv, root, conv, nil)
	conn.start(sub, "", sub, nil)
	args := map[string]any{"body": ownerIntent, "path_globs": []string{"importer.go"}}
	if out, isErr := conn.call(conv, "share_intent", args); isErr {
		t.Fatalf("share_intent: %s", out)
	}
	hint := conn.s.intentHint(stampedCtx(sub), []byte(`{"file_path":"`+filepath.Join(root, "importer.go")+`"}`), root)
	if !strings.Contains(hint, "declared just now:") {
		t.Errorf("a fresh intent should read \"declared just now:\": %q", hint)
	}
	if strings.Contains(hint, "ago") {
		t.Errorf("a fresh intent read as an age-ago: %q", hint)
	}
}

// The caller's identity is looked up only when an intent covers the path: a call
// on a workspace with no intents, or none on this file, pays nothing for it.
func TestFirstPeerIntent_ResolvesTheCallerOnlyWhenAnIntentCoversThePath(t *testing.T) {
	t.Parallel()
	own := collab.Row{AuthorID: "me", PathGlobs: []string{"a.go"}, Body: "mine"}
	peer := collab.Row{AuthorID: "them", PathGlobs: []string{"a.go"}, Body: "theirs"}
	elsewhere := collab.Row{AuthorID: "them", PathGlobs: []string{"b.go"}, Body: "elsewhere"}
	for _, tc := range []struct {
		name      string
		intents   []collab.Row
		wantBody  string
		wantCalls int
	}{
		{"no intents", nil, "", 0},
		{"none covers the path", []collab.Row{elsewhere}, "", 0},
		{"only the caller's own covers it", []collab.Row{own}, "", 1},
		{"a peer's covers it", []collab.Row{peer}, "theirs", 1},
		// Newest first: the caller's own claim is skipped and the peer's behind it shown,
		// resolving the caller once for both.
		{"own then peer", []collab.Row{own, peer}, "theirs", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			got, ok := firstPeerIntent(tc.intents, "a.go", func() string { calls++; return "me" })
			if calls != tc.wantCalls {
				t.Errorf("the caller was resolved %d times, want %d", calls, tc.wantCalls)
			}
			if ok != (tc.wantBody != "") || got.Body != tc.wantBody {
				t.Errorf("firstPeerIntent = (%q, %v), want body %q", got.Body, ok, tc.wantBody)
			}
		})
	}
}

func TestHumaniseSince_ReadsAsAPhraseOnItsOwn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		d    time.Duration
		want string
	}{
		{0, "just now"},
		{59 * time.Second, "just now"},
		{time.Minute, "1 min ago"},
		{3 * time.Minute, "3 mins ago"},
		{2 * time.Hour, "2 h ago"},
		{24 * time.Hour, "1 day ago"},
		{72 * time.Hour, "3 days ago"},
	} {
		if got := humaniseSince(tc.d); got != tc.want {
			t.Errorf("humaniseSince(%v) = %q, want %q", tc.d, got, tc.want)
		}
	}
}
