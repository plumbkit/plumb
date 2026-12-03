package tools

import (
	"context"
	"path/filepath"
)

// Access is the permission level a PathPolicy root grants. Roots are additive:
// a path is allowed at the highest access of any root that contains it.
type Access int

const (
	// AccessNone is the zero value; a root with AccessNone is dropped on
	// construction and never matches.
	AccessNone Access = iota
	// AccessRead permits reads/searches only.
	AccessRead
	// AccessReadWrite permits reads and writes.
	AccessReadWrite
)

// AllowedRoot is one entry in a PathPolicy: a canonicalised directory and the
// access it grants. Label is a short human tag surfaced in annotations and
// errors ("workspace", "GOMODCACHE", "configured", …).
type AllowedRoot struct {
	Path   string
	Access Access
	Label  string
}

// PathPolicy is the per-connection allowlist enforced by the read and write
// boundary guards. It generalises the single-workspace boundary: every path a
// tool touches must fall under a root that grants at least the requested
// access. Construction canonicalises every root (symlink- and firmlink-aware
// via canonicalRoot), so matching is done on resolved paths and an in-allowlist
// symlink cannot be used to escape.
//
// The load-bearing invariant: dependency/read roots are added with AccessRead,
// so a write demanding AccessReadWrite can never resolve to one of them — writes
// outside the writable roots fail by construction.
//
// Concurrency: a PathPolicy is immutable after NewPathPolicy. The connection
// rebuilds a fresh one on workspace re-pin or config change rather than
// mutating in place.
type PathPolicy struct {
	primary    string // the workspace root, named in the boundary-violation error
	roots      []AllowedRoot
	provenance PinProvenance // attached to different-project boundary errors this policy produces
}

// NewPathPolicy canonicalises primary and roots and returns an immutable policy.
// primary is the workspace root named in the boundary-violation message; it
// should also appear in roots (typically with AccessReadWrite). Roots with an
// empty path or AccessNone are dropped, as is a root that does not canonicalise
// to an absolute path — see below.
func NewPathPolicy(primary string, roots []AllowedRoot) *PathPolicy {
	canon := make([]AllowedRoot, 0, len(roots))
	for _, r := range roots {
		if r.Path == "" || r.Access == AccessNone {
			continue
		}
		p := canonicalRoot(r.Path)
		// A relative root names no location, so it cannot grant access to one. The
		// only anchor available is the daemon's working directory, which belongs to
		// whichever client happened to spawn the singleton — so anchoring
		// "../sibling" against it would grant access somewhere the config author
		// never named (issue #181). Dropped here, where the decision is visible and
		// the policy's own root list is the record, rather than kept as an entry
		// that silently matches nothing in the longest-prefix scan.
		//
		// NOT an attacker-supplied value, and this comment used to claim it was. A
		// cloned repository cannot reach here: config_load forces
		// Workspace.ExtraRoots and ReadRoots back to the trusted global base, so
		// project config contributes no roots at all (closed in 0.9.24, stated in
		// SECURITY.md). What does reach here is the user's OWN global config, the
		// granted-roots store they typed into the TUI, --allow-dir (already absolute
		// from the serve process), and the dependency resolvers. So this is a
		// correctness fix for the user's own configuration, not a hardening one —
		// worth stating plainly, because a wrong threat model is a worse defect than
		// a missing one.
		//
		// One shape it makes visible: os.ExpandEnv does not expand "~", so a global
		// extra_roots = ["~/shared"] is a RELATIVE path, and is now dropped rather
		// than resolved against a daemon cwd where it never named the user's home
		// directory anyway.
		if !filepath.IsAbs(p) {
			continue
		}
		canon = append(canon, AllowedRoot{Path: p, Access: r.Access, Label: r.Label})
	}
	return &PathPolicy{primary: canonicalRoot(primary), roots: canon}
}

// WithProvenance attaches pin provenance to boundary errors this policy
// produces. Call only during construction, before the policy is published.
func (p *PathPolicy) WithProvenance(prov PinProvenance) *PathPolicy {
	p.provenance = prov
	return p
}

// match returns the longest-prefix root containing path (regardless of access)
// and whether one was found. path is canonicalised here.
func (p *PathPolicy) match(path string) (AllowedRoot, bool) {
	if p == nil || path == "" {
		return AllowedRoot{}, false
	}
	if hasParentTraversal(path) {
		// Fail closed for the non-error-returning callers (OutsideWorkspaceLabel):
		// an ambiguous path matches no root.
		return AllowedRoot{}, false
	}
	cand := canonicalRoot(path)
	var best AllowedRoot
	bestLen := -1
	for _, r := range p.roots {
		if len(r.Path) > bestLen && withinRoot(r.Path, cand) {
			best, bestLen = r, len(r.Path)
		}
	}
	return best, bestLen >= 0
}

// Check resolves path and returns the longest-prefix root that contains it,
// provided that root grants at least want. A nil policy or empty path is
// allowed (no-op), preserving unattached/test setups.
//
// Three distinct denials are possible:
//   - Path falls under a known root, but that root is read-only and a write
//     was requested: returns WorkspaceBoundaryError with ReadOnlyRoot set.
//   - Path falls under no allowed root at all: returns the generic
//     WorkspaceBoundaryError naming the primary workspace.
//   - A write was requested inside a git administrative directory, under a
//     root that would otherwise admit it: returns GitAdminPathError. Living
//     here rather than in each write tool is what makes it total: every
//     file a write tool touches, and txlog's replay of an orphaned manifest,
//     is asked this one question before the filesystem is (find_replace's
//     directory mode asks it per file, not just of the root it walks).
func (p *PathPolicy) Check(path string, want Access) (AllowedRoot, error) {
	if p == nil || path == "" {
		return AllowedRoot{}, nil
	}
	// Before deciding WHERE the path is, insist it names one file unambiguously.
	// An absolute path with an unresolved ".." does not: the check would rule on
	// the lexically cleaned reading while the syscall follows the kernel's.
	if err := requireCanonicalPath(path); err != nil {
		return AllowedRoot{}, err
	}
	r, ok := p.match(path)
	if ok && r.Access >= want {
		if want >= AccessReadWrite {
			if err := refuseGitAdminWrite(path, r.Path); err != nil {
				return AllowedRoot{}, err
			}
		}
		return r, nil
	}
	cleaned := cleanToolPath(path)
	if ok {
		// Matched a root, but its access level is insufficient (e.g. write to a read-only dep root).
		return AllowedRoot{}, ClassifyPathRefusal(WorkspaceBoundaryError{Workspace: p.primary, Path: cleaned, ReadOnlyRoot: r.Label})
	}
	return AllowedRoot{}, ClassifyPathRefusal(WorkspaceBoundaryError{Workspace: p.primary, Path: cleaned, Provenance: p.provenance})
}

// OutsideWorkspaceLabel returns the matched root's label when path resolves
// under a non-workspace root (a dependency/read root or a configured extra
// root), and "" when path is inside the workspace or unmatched. Tools use it to
// annotate out-of-workspace reads so the agent knows the content is not
// editable. A nil policy returns "".
func (p *PathPolicy) OutsideWorkspaceLabel(path string) string {
	if p == nil {
		return ""
	}
	// A path match() cannot rule on — an unresolved ".." makes it fail closed —
	// reaches the !ok branch below, which returns "", and a caller reads that as
	// "inside the workspace". That is the fail-OPEN direction for this advisory
	// label, and it is the opposite of what the same condition means everywhere
	// else in this type. Unreachable today (every caller guards first, and the
	// guard refuses such a path outright) but the annotation is the sort of thing
	// a future tool adds without a guard in front of it.
	if hasParentTraversal(path) {
		return "unresolved path"
	}
	r, ok := p.match(path)
	if !ok || r.Label == "workspace" {
		return ""
	}
	return r.Label
}

// WriteGuard derives a BoundaryGuard closure from the policy. The daemon
// prefers live per-call closures (the policy is rebuilt on re-pin), but this
// is convenient for tests and static wiring.
func (p *PathPolicy) WriteGuard() BoundaryGuard {
	return func(ctx context.Context, path string) error { _, err := p.Check(path, AccessReadWrite); return err }
}
