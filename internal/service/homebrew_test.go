package service

import (
	"os"
	"path/filepath"
	"testing"
)

// brewPrefix lays out a fake Homebrew prefix: one keg per version of formula
// "plumb", each holding an executable bin/plumb.
type brewPrefix struct {
	t    *testing.T
	root string
}

func newBrewPrefix(t *testing.T) brewPrefix {
	t.Helper()
	return brewPrefix{t: t, root: t.TempDir()}
}

func (b brewPrefix) keg(formula, version string) string {
	b.t.Helper()
	bin := filepath.Join(b.root, "Cellar", formula, version, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		b.t.Fatal(err)
	}
	exe := filepath.Join(bin, "plumb")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // G306: a stand-in binary must be executable
		b.t.Fatal(err)
	}
	return exe
}

// link points <root>/<at> at <target>, relative as Homebrew writes them.
func (b brewPrefix) link(at, target string) {
	b.t.Helper()
	full := filepath.Join(b.root, at)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		b.t.Fatal(err)
	}
	_ = os.Remove(full)
	if err := os.Symlink(target, full); err != nil {
		b.t.Fatal(err)
	}
}

func (b brewPrefix) path(elems ...string) string {
	return filepath.Join(append([]string{b.root}, elems...)...)
}

func TestHomebrewStable_AKegPathBecomesTheOptPath(t *testing.T) {
	b := newBrewPrefix(t)
	exe := b.keg("plumb", "0.30.0")
	b.link("opt/plumb", "../Cellar/plumb/0.30.0")
	b.link("bin/plumb", "../Cellar/plumb/0.30.0/bin/plumb")

	got, ok := HomebrewStable(exe)
	if !ok || got != b.path("opt", "plumb", "bin", "plumb") {
		t.Fatalf("HomebrewStable(%s) = %q, %v; want the opt path", exe, got, ok)
	}
}

// Without the opt link (an old Homebrew, a hand-pruned prefix) the bin shim is
// the stable path.
func TestHomebrewStable_FallsBackToTheBinShim(t *testing.T) {
	b := newBrewPrefix(t)
	exe := b.keg("plumb", "0.30.0")
	b.link("bin/plumb", "../Cellar/plumb/0.30.0/bin/plumb")

	got, ok := HomebrewStable(exe)
	if !ok || got != b.path("bin", "plumb") {
		t.Fatalf("HomebrewStable(%s) = %q, %v; want the bin shim", exe, got, ok)
	}
}

// The launch case: the profile names a keg that an upgrade and a cleanup have
// deleted. The formula's current keg is what the user installed.
func TestHomebrewStable_ARemovedKegMapsToTheCurrentVersion(t *testing.T) {
	b := newBrewPrefix(t)
	b.keg("plumb", "0.30.1")
	b.link("opt/plumb", "../Cellar/plumb/0.30.1")
	recorded := b.path("Cellar", "plumb", "0.30.0", "bin", "plumb") // never created: cleaned up

	got, ok := HomebrewStable(recorded)
	if !ok || got != b.path("opt", "plumb", "bin", "plumb") {
		t.Fatalf("HomebrewStable(%s) = %q, %v; want the current opt path", recorded, got, ok)
	}
}

// A link that resolves anywhere but this formula's keg is not this install.
func TestHomebrewStable_RefusesALinkIntoAnotherFormula(t *testing.T) {
	b := newBrewPrefix(t)
	recorded := b.path("Cellar", "plumb", "0.30.0", "bin", "plumb")
	b.keg("impostor", "1.0")
	b.link("opt/plumb", "../Cellar/impostor/1.0")
	b.link("bin/plumb", "../Cellar/impostor/1.0/bin/plumb")

	if got, ok := HomebrewStable(recorded); ok {
		t.Fatalf("HomebrewStable adopted %q, which resolves into another formula's keg", got)
	}
}

// A regular file planted at the stable path is not a keg at all.
func TestHomebrewStable_RefusesAPlantedFile(t *testing.T) {
	b := newBrewPrefix(t)
	recorded := b.path("Cellar", "plumb", "0.30.0", "bin", "plumb")
	planted := b.path("opt", "plumb", "bin", "plumb")
	if err := os.MkdirAll(filepath.Dir(planted), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(planted, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // G306: a stand-in binary must be executable
		t.Fatal(err)
	}

	if got, ok := HomebrewStable(recorded); ok {
		t.Fatalf("HomebrewStable adopted %q, a file outside any keg", got)
	}
}

// A link into the same formula's keg in ANOTHER prefix is not this install.
func TestHomebrewStable_RefusesAnotherPrefixsKeg(t *testing.T) {
	ours, theirs := newBrewPrefix(t), newBrewPrefix(t)
	recorded := ours.path("Cellar", "plumb", "0.30.0", "bin", "plumb")
	other := theirs.keg("plumb", "0.30.0")
	ours.link("opt/plumb/bin/plumb", other)

	if got, ok := HomebrewStable(recorded); ok {
		t.Fatalf("HomebrewStable adopted %q, which resolves into another prefix", got)
	}
}

func TestHomebrewStable_RefusesANonExecutableTarget(t *testing.T) {
	b := newBrewPrefix(t)
	exe := b.keg("plumb", "0.30.0")
	if err := os.Chmod(exe, 0o644); err != nil {
		t.Fatal(err)
	}
	b.link("opt/plumb", "../Cellar/plumb/0.30.0")

	if got, ok := HomebrewStable(exe); ok {
		t.Fatalf("HomebrewStable adopted %q, which is not executable", got)
	}
}

// A directory where the binary should be carries execute bits, so only the
// regular-file check refuses it.
func TestHomebrewStable_RefusesADirectoryTarget(t *testing.T) {
	b := newBrewPrefix(t)
	recorded := b.path("Cellar", "plumb", "0.30.0", "bin", "plumb")
	if err := os.MkdirAll(b.path("Cellar", "plumb", "0.30.1", "bin", "plumb"), 0o755); err != nil {
		t.Fatal(err)
	}
	b.link("opt/plumb", "../Cellar/plumb/0.30.1")

	if got, ok := HomebrewStable(recorded); ok {
		t.Fatalf("HomebrewStable adopted %q, which is a directory", got)
	}
}

// A shim must resolve to the same file below the keg, not to any executable
// the formula ships.
func TestHomebrewStable_RefusesAShimIntoADifferentFileOfTheKeg(t *testing.T) {
	b := newBrewPrefix(t)
	recorded := b.path("Cellar", "plumb", "0.30.0", "bin", "plumb")
	other := b.path("Cellar", "plumb", "0.30.1", "libexec", "other")
	if err := os.MkdirAll(filepath.Dir(other), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // G306: a stand-in binary must be executable
		t.Fatal(err)
	}
	b.link("bin/plumb", "../Cellar/plumb/0.30.1/libexec/other")

	if got, ok := HomebrewStable(recorded); ok {
		t.Fatalf("HomebrewStable adopted %q, which is another file of the keg", got)
	}
}

// The prefix is compared resolved. A profile recorded through a linked prefix
// (/home/linuxbrew is one on some hosts) still maps; this is what pins the
// resolution on a host whose temp directory is not itself behind a link.
func TestHomebrewStable_MapsThroughALinkedPrefix(t *testing.T) {
	b := newBrewPrefix(t)
	b.keg("plumb", "0.30.0")
	b.link("opt/plumb", "../Cellar/plumb/0.30.0")
	linked := filepath.Join(t.TempDir(), "brew")
	if err := os.Symlink(b.root, linked); err != nil {
		t.Fatal(err)
	}
	recorded := filepath.Join(linked, "Cellar", "plumb", "0.30.0", "bin", "plumb")

	got, ok := HomebrewStable(recorded)
	if want := filepath.Join(linked, "opt", "plumb", "bin", "plumb"); !ok || got != want {
		t.Fatalf("HomebrewStable(%s) = %q, %v; want %q", recorded, got, ok, want)
	}
}

// "dir/.." is refused, not cleaned: Clean would collapse it before the link
// at dir is followed, and so name a prefix the kernel would not reach.
func TestHomebrewStable_RefusesAnUncleanPath(t *testing.T) {
	b := newBrewPrefix(t)
	b.keg("plumb", "0.30.0")
	b.link("opt/plumb", "../Cellar/plumb/0.30.0")
	recorded := b.root + "/sub/../Cellar/plumb/0.30.0/bin/plumb"

	if got, ok := HomebrewStable(recorded); ok {
		t.Fatalf("HomebrewStable mapped the unclean %q to %q", recorded, got)
	}
}

func TestHomebrewStable_LeavesEverythingElseAlone(t *testing.T) {
	for _, p := range []string{
		"/opt/homebrew/bin/plumb",
		"/usr/local/bin/plumb",
		"/home/me/go/bin/plumb",
		"relative/Cellar/plumb/1/bin/plumb",
		"/x/Cellar/plumb",         // no version, nothing below the keg
		"/x/Cellar/plumb/0.30.0",  // the keg itself
		"/x/Cellar/plumb/0.30.0/", // the keg itself, trailing slash
	} {
		if got, ok := HomebrewStable(p); ok || got != p {
			t.Errorf("HomebrewStable(%q) = %q, %v; want it unchanged", p, got, ok)
		}
	}
}

func TestParseKegPath(t *testing.T) {
	for _, c := range []struct {
		in                    string
		prefix, formula, rest string
		ok                    bool
	}{
		{"/opt/homebrew/Cellar/plumb/0.30.0/bin/plumb", "/opt/homebrew", "plumb", "bin/plumb", true},
		{"/home/linuxbrew/.linuxbrew/Cellar/plumb/0.30.0_1/bin/plumb", "/home/linuxbrew/.linuxbrew", "plumb", "bin/plumb", true},
		// The last Cellar element counts.
		{"/srv/Cellar/brew/Cellar/plumb/1.0/libexec/bin/plumb", "/srv/Cellar/brew", "plumb", "libexec/bin/plumb", true},
		{"/opt/homebrew/bin/plumb", "", "", "", false},
		{"/Cellar/plumb/1.0/bin/plumb", "", "", "", false},
		{"relative/x/Cellar/plumb/1.0/bin/plumb", "", "", "", false},
		{"/x/y/../Cellar/plumb/1.0/bin/plumb", "", "", "", false},
	} {
		got, ok := parseKegPath(c.in)
		if ok != c.ok || (ok && (got.prefix != c.prefix || got.formula != c.formula || got.rest != c.rest)) {
			t.Errorf("parseKegPath(%q) = %+v, %v; want {%s %s %s}, %v", c.in, got, ok, c.prefix, c.formula, c.rest, c.ok)
		}
	}
}
