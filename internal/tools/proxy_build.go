package tools

import (
	"cmp"
	"strconv"
	"strings"
)

// proxyBuild is a serve proxy's declared version (mcp.MetaProxyVersionKey),
// parsed. A revision-stamped proxy declares `<version>+<rev12>[.dirty|.dirty-unknown]`
// (cli.declaredProxyVersion); an older one, or an unstamped build, declares its
// bare version, which may itself carry build metadata (a Go pseudo-version's
// `+dirty`).
type proxyBuild struct {
	version string // the version, build metadata removed
	rev     string // lower-case hex revision, "" when the proxy declared none
	// dirty: built from a modified tree. dirtyUnknown: the build could not tell,
	// which must never be read as clean (BuildProvenance's own rule).
	dirty, dirtyUnknown bool
}

// parseProxyBuild splits a declared proxy version. The revision is the build
// metadata after the LAST `+`, and only when it looks like a commit: a `+` the
// version already carried (`…+dirty` on a Go pseudo-version) is not one.
func parseProxyBuild(declared string) proxyBuild {
	i := strings.LastIndexByte(declared, '+')
	if i < 0 {
		return proxyBuild{version: baseVersion(declared)}
	}
	meta := strings.Split(declared[i+1:], ".")
	rev := strings.ToLower(meta[0])
	if !isRevision(rev) {
		return proxyBuild{version: baseVersion(declared)}
	}
	b := proxyBuild{version: baseVersion(declared[:i]), rev: rev}
	for _, flag := range meta[1:] {
		switch flag {
		case "dirty":
			b.dirty = true
		case "dirty-unknown":
			b.dirtyUnknown = true
		}
	}
	return b
}

// baseVersion is v without its build metadata or a leading `v`: a local build
// made on a release tag stamps "v0.30.1", any other "0.30.1" (Makefile).
func baseVersion(v string) string {
	if i := strings.IndexByte(v, '+'); i >= 0 {
		v = v[:i]
	}
	return strings.TrimPrefix(v, "v")
}

// isRevision reports whether s is an abbreviated or full commit SHA: at least
// seven hex digits, git's shortest default abbreviation.
func isRevision(s string) bool {
	if len(s) < 7 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// sameRevision compares two commit SHAs of any abbreviation, in either case:
// the shorter must be a prefix of the longer.
func sameRevision(a, b string) bool {
	a, b = strings.ToLower(a), strings.ToLower(b)
	if len(a) > len(b) {
		a, b = b, a
	}
	return isRevision(a) && strings.HasPrefix(b, a)
}

// VersionSegments splits v into its numeric release segments. A leading `v` and
// any pre-release or build suffix (the `-rc.1` in `0.16.3-rc.1`, a Go
// pseudo-version's `-0.2026…+dirty`) are dropped first, so a pre-release reads as
// its release. ok is false for a version with no numeric segments, such as the
// `dev` build stamp or a hand-typed value.
func VersionSegments(v string) (segments []int, ok bool) {
	v = strings.TrimPrefix(v, "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	if v == "" {
		return nil, false
	}
	parts := strings.Split(v, ".")
	nums := make([]int, len(parts))
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return nil, false
		}
		nums[i] = n
	}
	return nums, true
}

// CompareReleaseLines orders two versions by major and minor alone, the way a
// proxy's lag matters: a serve proxy keeps the binary it started with, so one a
// minor release behind its daemon lacks proxy-side routing and identity pieces the
// daemon relies on, while one a patch behind runs the same release line. The
// result is negative when a is on an older line than b, positive when newer, and
// zero for the same line, whatever the patch. ok is false when either side has no
// major.minor to compare (`dev`, an unparseable value), in which case nothing is
// known about the gap.
func CompareReleaseLines(a, b string) (order int, ok bool) {
	pa, okA := VersionSegments(a)
	pb, okB := VersionSegments(b)
	if !okA || !okB || len(pa) < 2 || len(pb) < 2 {
		return 0, false
	}
	if c := cmp.Compare(pa[0], pb[0]); c != 0 {
		return c, true
	}
	return cmp.Compare(pa[1], pb[1]), true
}

// ProxyBehindAdvice is what to tell the user of a serve proxy on an older
// release line than its daemon (CompareReleaseLines negative). Its one remedy is
// to restart the client: the serve is the client's child process, and restarting
// the daemon does not touch it. daemon_info and the reconnect note both carry it,
// so the two cannot give different advice.
const ProxyBehindAdvice = "restart this client to finish the upgrade (a running `plumb serve` keeps the binary " +
	"it started with, and one from an older release line lacks the proxy-side routing and identity " +
	"pieces this daemon relies on)"

// ProxyBuildDiffers reports whether a declared proxy build is known to differ
// from this daemon's: by revision when both sides carry one, otherwise by
// version with build metadata and a leading `v` ignored. "" declares nothing,
// so nothing is known to differ.
func ProxyBuildDiffers(declared, daemonVersion, daemonRev string) bool {
	if declared == "" {
		return false
	}
	b := parseProxyBuild(declared)
	if b.rev != "" && isRevision(strings.ToLower(daemonRev)) {
		return !sameRevision(b.rev, daemonRev)
	}
	return b.version != baseVersion(daemonVersion)
}
