package tools

import (
	"context"
	"fmt"

	"github.com/plumbkit/plumb/internal/toolerror"
)

// policySourceNote names the workspace whose [git] policy decided a refusal
// when the call's `repo` is a different repository, or returns "".
//
// The policy is the connection's: the global config plus the PINNED
// workspace's project config. `repo` chooses where git runs, not which policy
// applies. The same push was allowed pinned at a superproject and refused,
// "network operations disabled", pinned at a worktree whose checkout has no
// .plumb config, and nothing in the refusal said which workspace's config had
// decided (PLAN-567).
func (t *Git) policySourceNote(ctx context.Context, repo string) string {
	if repo == "" || t.deps.WorkspaceFn == nil {
		return "" // the call runs in the pinned workspace, so the policy's source is already the target
	}
	ws := t.deps.WorkspaceFn(ctx)
	target, err := t.deps.resolvePath(ctx, repo)
	if ws == "" || err != nil {
		return ""
	}
	// The tier gate runs before the call's boundary check, so this note must
	// apply that check itself: a `repo` outside the boundary (directly, or
	// through a symlink) gets the plain refusal, never its git toplevel, which
	// would name a directory the caller may not see and answer "is there a git
	// repository here?" for any path on disk. The toplevel is checked too, so
	// the note never names an ancestor the caller did not supply.
	if t.deps.checkBoundary(ctx, target) != nil {
		return ""
	}
	wsRoot, err := findGitRoot(ws)
	if err != nil {
		return ""
	}
	targetRoot, err := findGitRoot(target)
	if err != nil || targetRoot == wsRoot || t.deps.checkBoundary(ctx, targetRoot) != nil {
		return ""
	}
	return fmt.Sprintf(". The [git] policy in force is the pinned workspace's (%s: the global config, its .plumb/config.toml, and any [git] tiers it inherits from a trusted project above it); "+
		"`repo` chooses where git runs (%s), not which policy applies. To use that repository's own project policy, "+
		"pin it with session_start({workspace: %q}); add force: true if this connection already holds another explicit pin, "+
		"and note that the workspace boundary moves with the pin", ws, targetRoot, targetRoot)
}

// gate applies the tier policy (gateGit). When a tier's switch is off it adds
// what explains the refusal: an untrusted project config that asked for the
// tier, and the workspace whose policy decided when `repo` names another
// repository.
func (t *Git) gate(ctx context.Context, tier gitTier, policy GitPolicy, confirm bool, repo string) error {
	err := gateGit(tier, policy, confirm)
	if err == nil {
		return nil
	}
	if te, ok := toolerror.Classify(err); !ok || te.Remediation.Class != toolerror.ClassEnablePolicy {
		return err // a confirm request or an unknown tier: no switch to explain
	}
	note := untrustedTierNote(t.projectGitStatus(), tier, policy) + t.policySourceNote(ctx, repo)
	if note == "" {
		return err
	}
	return policyDisabled(err.Error() + note)
}
