package cli

// conn_two_projects_test.go — G20, the two-project case: two agents on ONE
// connection, each pinned to a project of its own. Each sees its own project's
// sessions and intents and never the other's; the control pins both to one
// project first, so "only my project" is not an unarmed observation.

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/paths"
)

const (
	alphaClaim = "ALPHA-CLAIM reworking the importer"
	bravoClaim = "BRAVO-CLAIM rewriting the exporter"
)

func TestCollab_TwoProjectsOnOneConnectionStaySeparate(t *testing.T) {
	w := newIdentityWorld(t)
	w.cfg.Collab.Intents = true
	rootA, rootB := identityRepo(t), identityRepo(t)
	conn := w.conn("")
	const a, b = "conv-a", "conv-b"

	packetA := conn.start(a, rootA, a, nil)
	packetB := conn.start(b, rootA, b, nil) // a second agent, on A: the connection is now shared
	nameA, nameB := sessionNameOf(packetA), sessionNameOf(packetB)
	if nameA == "" || nameB == "" || nameA == nameB {
		t.Fatalf("precondition: two distinct session names, got %q and %q", nameA, nameB)
	}

	// Control: while both work on A, each sees the other, so a later "only me"
	// is the separation and not a view that never worked.
	both, _ := conn.call(a, "workspace_sessions", nil)
	if !strings.Contains(both, "active sessions: 2 (including you)") || !strings.Contains(both, nameB) {
		t.Fatalf("control: agent A does not see both agents on A:\n%s", both)
	}

	// B moves to its own project. The connection is shared, so this is B's own
	// shard moving; A stays on A.
	conn.start(b, rootB, b, map[string]any{"force": true})
	if got := conn.s.workspaceFor(stampedCtx(a)); paths.Canonical(got) != paths.Canonical(rootA) {
		t.Fatalf("agent A's workspace moved to %q, want A's %q", got, rootA)
	}
	if got := conn.s.workspaceFor(stampedCtx(b)); paths.Canonical(got) != paths.Canonical(rootB) {
		t.Fatalf("agent B's workspace is %q, want B's %q", got, rootB)
	}

	sessA, _ := conn.call(a, "workspace_sessions", nil)
	if !strings.Contains(sessA, "you are the only active session on this workspace") {
		t.Errorf("agent A's view counts another project's session:\n%s", sessA)
	}
	if strings.Contains(sessA, nameB) {
		t.Errorf("agent A's sessions name agent B, who works on another project:\n%s", sessA)
	}
	sessB, _ := conn.call(b, "workspace_sessions", nil)
	if !strings.Contains(sessB, "you are the only active session on this workspace") {
		t.Errorf("agent B's view counts another project's session:\n%s", sessB)
	}
	if strings.Contains(sessB, nameA) {
		t.Errorf("agent B's sessions name agent A, who works on another project:\n%s", sessB)
	}

	// Intents are the caller's project's too: each files one, and neither
	// project's commits are warned about the other project's claim.
	for agent, body := range map[string]string{a: alphaClaim, b: bravoClaim} {
		if out, isErr := conn.call(agent, "share_intent", map[string]any{"body": body}); isErr {
			t.Fatalf("share_intent as %q: %s", agent, out)
		}
	}
	commitIn := func(agent, root, file, otherClaim string) {
		t.Helper()
		writeIdentityFile(t, filepath.Join(root, file), "x\n")
		if out, isErr := conn.call(agent, "git", map[string]any{"subcommand": "add", "files": []string{file}, "repo": root}); isErr {
			t.Fatalf("git add as %q: %s", agent, out)
		}
		out, isErr := conn.call(agent, "git", map[string]any{"subcommand": "commit", "message": "by " + agent, "repo": root, "confirm": true})
		if isErr {
			t.Fatalf("git commit as %q: %s", agent, out)
		}
		if strings.Contains(out, otherClaim) {
			t.Errorf("agent %q's commit in its own project was warned of the other project's intent:\n%s", agent, out)
		}
	}
	commitIn(a, rootA, "alpha.txt", bravoClaim)
	commitIn(b, rootB, "bravo.txt", alphaClaim)
}

// sessionNameOf returns the display name from a session_start packet's Session:
// line, which reads "<name> (you, id <prefix>…)" — the name is the first word.
func sessionNameOf(packet string) string {
	line := strings.TrimSpace(strings.TrimPrefix(sessionLine(packet), "Session:"))
	name, _, _ := strings.Cut(line, " ")
	return name
}
