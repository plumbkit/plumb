package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/toolerror"
)

// tempDirRoots are the system temporary directories a refused path is checked
// against. os.TempDir() is $TMPDIR (on macOS a per-user /var/folders path);
// /tmp and /var/tmp are where clients put session scratch space regardless
// (Claude Code's scratchpad lives under /tmp/claude-<uid>, which macOS spells
// /private/tmp once resolved). Var for tests.
var tempDirRoots = func() []string { return []string{os.TempDir(), "/tmp", "/var/tmp"} }

// tempDirOf returns the temporary directory that contains path, or "" when it
// is under none. Path and root are compared as written and both canonical
// (paths.Canonical), because a refused path may arrive in either spelling and
// /tmp is a symlink on macOS.
//
// Concurrency: safe for concurrent use; it reads only the filesystem.
func tempDirOf(path string) string {
	if path == "" {
		return ""
	}
	canonPath := paths.Canonical(path)
	for _, root := range tempDirRoots() {
		if root == "" {
			continue
		}
		if r := filepath.Clean(root); under(path, r) {
			return r
		}
		if r := paths.Canonical(root); under(canonPath, r) {
			return r
		}
	}
	return ""
}

// under reports whether p is root or inside it. A root of "/" would make every
// path temporary, so it never matches.
func under(p, root string) bool {
	if root == "" || root == string(filepath.Separator) {
		return false
	}
	return p == root || strings.HasPrefix(p, root+string(filepath.Separator))
}

// scratchRoot is the temporary directory that gets this refusal the
// scratch-space advice instead of the re-pin one, or "" when the ordinary
// refusal applies. The prose (Error) and the structured remediation
// (ClassifyPathRefusal) both ask here, so they cannot disagree.
//
// The ordinary refusal stands when the workspace itself lives in a temporary
// directory (a /tmp checkout has real sibling projects there), and when the
// path is inside the project this connection was pinned to before a re-pin
// moved it: that is the displacement case the provenance notice exists for, and
// "not a project" would be false advice there.
func (e WorkspaceBoundaryError) scratchRoot() string {
	if e.ReadOnlyRoot != "" {
		return ""
	}
	tmp := tempDirOf(e.Path)
	if tmp == "" || tempDirOf(e.Workspace) != "" {
		return ""
	}
	// Forced only, as DisplacementNotice reads it: an agent's own re-pin away
	// from a temp directory (a first attach on /tmp from a cwd hint) displaced
	// nothing, and its scratch writes still want the scratch advice.
	if p := e.Provenance; p.Forced && p.Previous != "" && PathWithinWorkspace(p.Previous, e.Path) {
		return ""
	}
	return tmp
}

// scratchRemediation is the structured remedy for a scratch-space refusal: fix
// the call (write the file inside the project), never re-pin.
var scratchRemediation = toolerror.Remediation{
	Class: toolerror.ClassFixArguments,
	Reason: "The path is in a temporary directory, not a project; do not re-pin. Write the file inside the " +
		"pinned project, or ask the user to grant that directory ([workspace] extra_roots or plumb serve --allow-dir).",
}

// tempBoundaryMessage is the refusal for a path under a temporary directory.
// The ordinary refusal calls the path "a different project" and sends the
// agent to re-pin there, which for a client's scratch space is the wrong cure:
// a pin on a temp directory moves every later call out of the project. Agents
// told to keep temporary files in such a scratchpad then switched to native
// file tools for the rest of the session (PLAN-604), so this names the two
// ways that keep them in plumb.
func tempBoundaryMessage(workspace, path, tmp string) string {
	return fmt.Sprintf(
		"workspace boundary violation: this connection is pinned to %s; %s is in a temporary directory (%s), "+
			"not a project, so do not re-pin the connection there. "+
			"Keep scratch files inside the pinned project (an ignored directory), "+
			"or have the user grant the scratch directory as a read-write root: "+
			"[workspace] extra_roots in the global config, or `plumb serve --allow-dir`.",
		workspace, path, tmp,
	)
}
