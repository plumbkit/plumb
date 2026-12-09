package tools

import "strings"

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
