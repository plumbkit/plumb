package config

import (
	"bytes"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/plumbkit/plumb/internal/paths"
)

// trust_spellings_test.go covers the trust store's use of spellings.go: a grant
// recorded under one spelling of a directory is found through the other (the real
// path and a symlink to it, the shape of macOS's /var and /private/var), in both
// directions, and a revoke or a re-grant through either spelling leaves exactly
// one record behind.

// otherConfig differs from worktreeTrustConfig in both what the policy hash and
// the task hash cover.
const otherConfig = "[git]\nallow_push = false\n\n[tasks.go]\nbuild = \"go vet ./...\"\n"

// spellings is one project directory under two names, with a config that needs
// trust.
type spellings struct{ actual, link string }

func newSpellings(t *testing.T) spellings {
	t.Helper()
	actual := filepath.Join(realTempDir(t), "proj")
	if err := os.MkdirAll(actual, 0o755); err != nil {
		t.Fatal(err)
	}
	writeProjectConfig(t, actual, worktreeTrustConfig)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(actual, link); err != nil {
		t.Fatal(err)
	}
	return spellings{actual: actual, link: link}
}

// eachDirection runs fn for a grant recorded under the real path and looked up
// through the symlink, and the reverse.
func eachDirection(t *testing.T, fn func(t *testing.T, f spellings, grantedAs, askedAs string)) {
	t.Helper()
	for _, tc := range []struct {
		name string
		pick func(f spellings) (grantedAs, askedAs string)
	}{
		{"granted at the real path, asked through the symlink", func(f spellings) (string, string) { return f.actual, f.link }},
		{"granted through the symlink, asked at the real path", func(f spellings) (string, string) { return f.link, f.actual }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSpellings(t)
			grantedAs, askedAs := tc.pick(f)
			fn(t, f, grantedAs, askedAs)
		})
	}
}

// recordedKeys returns the store's record keys, sorted.
func recordedKeys(t *testing.T, s *TrustStore) []string {
	t.Helper()
	m, err := s.load()
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func TestTrust_AGrantIsFoundThroughEitherSpellingOfItsDirectory(t *testing.T) {
	eachDirection(t, func(t *testing.T, f spellings, grantedAs, askedAs string) {
		t.Helper()
		s := tempTrustStore(t)
		trustForProject(t, s, grantedAs)
		before, err := os.ReadFile(s.path)
		if err != nil {
			t.Fatal(err)
		}

		// Control: the spelling it was recorded under finds it, so a miss below is
		// the spelling and not the fixture.
		if !policyTrusted(t, s, grantedAs) || !tasksTrusted(t, s, grantedAs) || !s.IsTrusted(grantedAs) {
			t.Fatal("control: the grant is not found under the spelling it was recorded with")
		}
		if !policyTrusted(t, s, askedAs) {
			t.Error("the policy grant is not found through the other spelling of its directory")
		}
		if !tasksTrusted(t, s, askedAs) {
			t.Error("the task grant is not found through the other spelling of its directory")
		}
		if !s.IsTrusted(askedAs) {
			t.Error("the coarse grant is not found through the other spelling of its directory")
		}

		// Finding it never rewrites the user's trust file.
		after, err := os.ReadFile(s.path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(before, after) {
			t.Errorf("a lookup rewrote the trust file:\nbefore %s\nafter  %s", before, after)
		}
		if got := recordedKeys(t, s); !slices.Equal(got, []string{canonRoot(grantedAs)}) {
			t.Errorf("records = %q, want only the spelling it was granted under, %q", got, canonRoot(grantedAs))
		}
	})
}

// A grant is bound to content and to the directory: neither a changed config nor
// a different directory with the same config is trusted through the other
// spelling. These are the controls that the match is not simply "always yes".
func TestTrust_AnotherSpellingBorrowsNothingButTheDirectorysOwnGrant(t *testing.T) {
	eachDirection(t, func(t *testing.T, f spellings, grantedAs, askedAs string) {
		t.Helper()
		s := tempTrustStore(t)
		trustForProject(t, s, grantedAs)
		// Controls: the same two lookups say yes for the unchanged content, so the
		// refusals below are the content and the directory, not the fixture.
		for _, spelling := range []string{grantedAs, askedAs} {
			if !policyTrusted(t, s, spelling) || !tasksTrusted(t, s, spelling) {
				t.Fatalf("control: the approved content is not trusted through %s", spelling)
			}
		}

		elsewhere := filepath.Join(realTempDir(t), "elsewhere")
		writeProjectConfig(t, elsewhere, worktreeTrustConfig)
		if policyTrusted(t, s, elsewhere) || tasksTrusted(t, s, elsewhere) || s.IsTrusted(elsewhere) {
			t.Error("a different directory with the same config was trusted")
		}

		writeProjectConfig(t, f.actual, otherConfig)
		if policyTrusted(t, s, askedAs) || policyTrusted(t, s, grantedAs) {
			t.Error("a changed capability request was trusted through a spelling of the approved directory")
		}
		if tasksTrusted(t, s, askedAs) || tasksTrusted(t, s, grantedAs) {
			t.Error("a changed task command was trusted through a spelling of the approved directory")
		}
	})
}

func TestTrust_RevokingThroughOneSpellingRevokesTheDirectory(t *testing.T) {
	eachDirection(t, func(t *testing.T, f spellings, grantedAs, askedAs string) {
		t.Helper()
		s := tempTrustStore(t)
		trustForProject(t, s, grantedAs)
		if !policyTrusted(t, s, grantedAs) {
			t.Fatal("control: not trusted before the revoke")
		}

		if err := s.SetTrusted(askedAs, false); err != nil {
			t.Fatal(err)
		}
		for _, spelling := range []string{f.actual, f.link} {
			if policyTrusted(t, s, spelling) || tasksTrusted(t, s, spelling) || s.IsTrusted(spelling) {
				t.Errorf("revoked through %s, still trusted through %s", askedAs, spelling)
			}
		}
		if got := recordedKeys(t, s); len(got) != 0 {
			t.Errorf("records left after the revoke: %q", got)
		}
	})
}

// A second grant replaces the record in place instead of adding a record under
// the other spelling: a record left for the older content would approve that
// content again when the file is put back.
func TestTrust_ARegrantThroughAnotherSpellingReplacesTheRecord(t *testing.T) {
	eachDirection(t, func(t *testing.T, f spellings, grantedAs, askedAs string) {
		t.Helper()
		s := tempTrustStore(t)
		trustForProject(t, s, grantedAs)

		writeProjectConfig(t, f.actual, otherConfig)
		trustForProject(t, s, askedAs)
		if !policyTrusted(t, s, grantedAs) || !policyTrusted(t, s, askedAs) {
			t.Fatal("control: the new content is not trusted after the re-grant")
		}
		if got := recordedKeys(t, s); !slices.Equal(got, []string{canonRoot(grantedAs)}) {
			t.Errorf("records = %q, want the one already held, %q", got, canonRoot(grantedAs))
		}

		writeProjectConfig(t, f.actual, worktreeTrustConfig)
		if policyTrusted(t, s, grantedAs) || policyTrusted(t, s, askedAs) {
			t.Error("the content the re-grant replaced is trusted again")
		}
	})
}

// A file that already holds the directory under both spellings (written by a
// version that did not know they were one, or by hand) is left with one record by
// the next grant: the record under the other spelling approved the content the
// grant replaces, and would approve it again when that content is put back.
func TestTrust_ARegrantDropsAStaleRecordUnderTheOtherSpelling(t *testing.T) {
	eachDirection(t, func(t *testing.T, f spellings, grantedAs, askedAs string) {
		t.Helper()
		s := tempTrustStore(t)
		trustForProject(t, s, grantedAs)
		m, err := s.load()
		if err != nil {
			t.Fatal(err)
		}
		m[canonRoot(askedAs)] = m[canonRoot(grantedAs)]
		if err := s.save(m); err != nil {
			t.Fatal(err)
		}
		// Control: the file holds both spellings, so the one-record result below is the
		// grant's doing.
		if got := recordedKeys(t, s); len(got) != 2 {
			t.Fatalf("control: seeded records = %q, want one under each spelling", got)
		}

		writeProjectConfig(t, f.actual, otherConfig)
		trustForProject(t, s, grantedAs)
		if got := recordedKeys(t, s); !slices.Equal(got, []string{canonRoot(grantedAs)}) {
			t.Errorf("records = %q, want only %q after the re-grant", got, canonRoot(grantedAs))
		}

		writeProjectConfig(t, f.actual, worktreeTrustConfig)
		for _, spelling := range []string{f.actual, f.link} {
			if policyTrusted(t, s, spelling) || tasksTrusted(t, s, spelling) {
				t.Errorf("the content the re-grant replaced is trusted again through %s", spelling)
			}
		}
	})
}

// The coarse flag is set on the record the directory already has, keeping the
// hashes bound to it, not on a second record under the other spelling.
func TestTrust_ACoarseGrantThroughAnotherSpellingChangesTheRecordInPlace(t *testing.T) {
	eachDirection(t, func(t *testing.T, f spellings, grantedAs, askedAs string) {
		t.Helper()
		s := tempTrustStore(t)
		trustForProject(t, s, grantedAs)
		if err := s.SetTrusted(askedAs, true); err != nil {
			t.Fatal(err)
		}
		if got := recordedKeys(t, s); !slices.Equal(got, []string{canonRoot(grantedAs)}) {
			t.Errorf("records = %q, want the one already held, %q", got, canonRoot(grantedAs))
		}
		if !policyTrusted(t, s, grantedAs) || !tasksTrusted(t, s, grantedAs) {
			t.Error("the coarse re-grant dropped the hashes bound to the record")
		}
	})
}

// A linked worktree's own record, under another spelling of it, is not a sibling
// checkout whose [git] it could inherit.
func TestTrust_AWorktreesOwnRecordUnderAnotherSpellingIsNotItsFamily(t *testing.T) {
	main, wt := worktreeFixture(t)
	link := filepath.Join(t.TempDir(), "wt-link")
	if err := os.Symlink(wt, link); err != nil {
		t.Fatal(err)
	}
	s := tempTrustStore(t)
	trustForProject(t, s, main)
	trustForProject(t, s, link)

	got := s.familyCheckouts(wt)
	if !slices.Equal(got, []string{canonRoot(main)}) {
		t.Errorf("familyCheckouts = %q, want only the main checkout %q, not the worktree's own spelling", got, canonRoot(main))
	}
}

// A file that holds the directory under three spellings is searched through all
// of them, not just the first, or the first other one: asked through the spelling
// whose own record does not match, a grant that only the lexically last of the
// others carries is still found.
func TestTrust_AGrantIsFoundUnderAnySpellingTheFileHolds(t *testing.T) {
	for _, tc := range []struct {
		name       string
		withTarget bool
	}{
		{"records that remember their directory", true},
		{"records written before they did", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachDirection(t, func(t *testing.T, f spellings, _, askedAs string) {
				t.Helper()
				extra := filepath.Join(t.TempDir(), "extra")
				if err := os.Symlink(f.actual, extra); err != nil {
					t.Fatal(err)
				}
				var others []string
				for _, spelling := range []string{f.actual, f.link, extra} {
					if spelling != askedAs {
						others = append(others, canonRoot(spelling))
					}
				}
				slices.Sort(others)
				decoy, holder := others[0], others[1]

				s := tempTrustStore(t)
				trustForProject(t, s, holder)
				m, err := s.load()
				if err != nil {
					t.Fatal(err)
				}
				target := ""
				if tc.withTarget {
					target = paths.Canonical(f.actual)
				}
				matching := m[holder]
				matching.Target = target
				m[holder] = matching
				// The records a lookup meets first are for older content: only the last
				// spelling's record matches what is on disk.
				older := trustRecord{Trusted: true, TaskHash: "older", PolicyHash: "older", Target: target}
				m[canonRoot(askedAs)], m[decoy] = older, older

				withoutHolder := maps.Clone(m)
				delete(withoutHolder, holder)
				if err := s.save(withoutHolder); err != nil {
					t.Fatal(err)
				}
				if policyTrusted(t, s, askedAs) || tasksTrusted(t, s, askedAs) {
					t.Fatal("control: the records for older content grant on their own")
				}
				if err := s.save(m); err != nil {
					t.Fatal(err)
				}
				if keys := recordedKeys(t, s); len(keys) != 3 {
					t.Fatalf("control: seeded records = %q, want one under each of three spellings", keys)
				}

				if !policyTrusted(t, s, askedAs) {
					t.Error("the policy grant, held only under the last spelling, is not found")
				}
				if !tasksTrusted(t, s, askedAs) {
					t.Error("the task grant, held only under the last spelling, is not found")
				}
			})
		})
	}
}
