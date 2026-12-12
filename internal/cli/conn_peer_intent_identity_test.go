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
