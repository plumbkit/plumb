package service

import (
	"os"
	"path/filepath"
	"strings"
)

// Homebrew keeps each installed version of a formula in its own keg,
// <prefix>/Cellar/<formula>/<version>/, and points two version-independent
// links at the current one: <prefix>/opt/<formula> (the keg itself, kept even
// while the formula is unlinked) and <prefix>/bin/<name> (the shim on PATH).
// An upgrade installs a new keg and moves both links; `brew cleanup` then
// deletes the old keg.
//
// A profile that records a keg path is therefore pinned to one version. On
// Linux it is the ordinary case, not an edge one: os.Executable reads
// /proc/self/exe, which is fully resolved, so `plumb setup` run through the
// shim records <prefix>/Cellar/plumb/<version>/bin/plumb. After an upgrade the
// daemon would keep starting the old version, and after cleanup it would not
// start at all. macOS reports the path the binary was invoked by, so the shim
// survives there; a keg path can still arrive by invoking the keg directly.

// cellarSegment is the path element Homebrew names its keg store by.
const cellarSegment = "Cellar"

// kegPath is a path inside a Homebrew keg, split into its parts.
type kegPath struct {
	prefix  string // <prefix>, the directory holding Cellar, opt and bin
	formula string // <formula>
	rest    string // the path below the keg, such as bin/plumb
}

// parseKegPath splits path when it lies inside a keg:
// <prefix>/Cellar/<formula>/<version>/<rest>. The LAST Cellar element counts,
// so a prefix that happens to contain a directory named Cellar still parses.
//
// A path that is not already clean is refused, not cleaned: Clean collapses
// "dir/.." as text, before any link is followed, so a cleaned path can name a
// different prefix from the one the kernel would reach (#264's rule).
//
// Only the standard layout parses, where the Cellar sits in the prefix. The
// old Intel layout kept it under the repository (/usr/local/Homebrew/Cellar);
// that parses with the repository as the prefix, finds no opt link there, and
// so maps nothing, which is the behaviour before this mapping existed.
func parseKegPath(path string) (kegPath, bool) {
	clean := filepath.Clean(path)
	if clean != path || !filepath.IsAbs(clean) {
		return kegPath{}, false
	}
	parts := strings.Split(clean, string(filepath.Separator))
	// i >= 2: a prefix is at least one directory deep; / is never one.
	for i := len(parts) - 1; i >= 2; i-- {
		if parts[i] != cellarSegment {
			continue
		}
		// formula, version and at least one element below the keg.
		if len(parts) < i+4 {
			return kegPath{}, false
		}
		prefix := string(filepath.Separator) + filepath.Join(parts[1:i]...)
		return kegPath{
			prefix:  prefix,
			formula: parts[i+1],
			rest:    filepath.Join(parts[i+3:]...),
		}, parts[i+1] != "" && parts[i+2] != ""
	}
	return kegPath{}, false
}

// HomebrewStable maps a path inside a Homebrew keg to the version-independent
// path of the same file in the formula's CURRENT keg, and reports whether it
// did. Every other path comes back unchanged with false.
//
// It prefers <prefix>/opt/<formula>/<rest>, Homebrew's documented stable path
// for a service, and falls back to the <prefix>/bin shim for a binary. A
// candidate is accepted only when it exists, is executable, and resolves into a
// keg of the SAME formula under the SAME prefix: a link pointing anywhere else
// (another formula, another prefix, a hand-placed file) is not this install,
// and is never adopted.
//
// The recorded keg need not exist any more. That is the point at launch: after
// an upgrade and a cleanup the profile's keg is gone, and the formula's current
// keg is what the user installed. Nothing here is taken from the calling
// process; the only input is the path the profile, or the installer, named.
func HomebrewStable(path string) (string, bool) {
	k, ok := parseKegPath(path)
	if !ok {
		return path, false
	}
	candidates := []string{filepath.Join(k.prefix, "opt", k.formula, k.rest)}
	if dir, name := filepath.Split(k.rest); filepath.Clean(dir) == "bin" {
		candidates = append(candidates, filepath.Join(k.prefix, "bin", name))
	}
	for _, c := range candidates {
		if sameFormulaKeg(c, k) {
			return c, true
		}
	}
	return path, false
}

// sameFormulaKeg reports whether candidate is an executable regular file that
// resolves into a keg of k's formula under k's prefix, at the same path below
// the keg.
func sameFormulaKeg(candidate string, k kegPath) bool {
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return false
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return false
	}
	got, ok := parseKegPath(resolved)
	if !ok || got.formula != k.formula || got.rest != k.rest {
		return false
	}
	// The prefix is compared resolved on both sides: /home/linuxbrew can itself
	// be a link, and /tmp is one on macOS.
	wantPrefix, err := filepath.EvalSymlinks(k.prefix)
	if err != nil {
		return false
	}
	return got.prefix == wantPrefix
}
