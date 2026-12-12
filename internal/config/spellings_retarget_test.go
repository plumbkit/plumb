package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// spellings_retarget_test.go covers what spellings.go does when the spelling a
// grant was recorded under is a symlink that is later pointed somewhere else: the
// grant belongs to the directory it was made for, so it follows neither the link
// nor the old target, and a revoke still finds it.

// retargetable is one symlink that can point at either of two directories holding
// the same config, so only the grant, never the content, tells them apart.
type retargetable struct{ first, second, link string }

// newRetargetable returns the fixture with the link pointing at first.
func newRetargetable(t *testing.T) retargetable {
	t.Helper()
	root := realTempDir(t)
	f := retargetable{
		first:  filepath.Join(root, "first"),
		second: filepath.Join(root, "second"),
		link:   filepath.Join(t.TempDir(), "link"),
	}
	for _, dir := range []string{f.first, f.second} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeProjectConfig(t, dir, worktreeTrustConfig)
	}
	f.pointAt(t, f.first)
	return f
}

// pointAt retargets the link.
func (f retargetable) pointAt(t *testing.T, dir string) {
	t.Helper()
	if err := os.Remove(f.link); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, f.link); err != nil {
		t.Fatal(err)
	}
}

// fullyTrusted is every trust the store holds for root: the policy, the task
// commands and the coarse flag.
func fullyTrusted(t *testing.T, s *TrustStore, root string) bool {
	t.Helper()
	return policyTrusted(t, s, root) && tasksTrusted(t, s, root) && s.IsTrusted(root)
}

// anyTrusted is any trust at all the store holds for root.
func anyTrusted(t *testing.T, s *TrustStore, root string) bool {
	t.Helper()
	return policyTrusted(t, s, root) || tasksTrusted(t, s, root) || s.IsTrusted(root)
}

// withoutTargets rewrites the store as one written before records remembered the
// directory they were granted for.
func withoutTargets(t *testing.T, s *TrustStore) {
	t.Helper()
	m, err := s.load()
	if err != nil {
		t.Fatal(err)
	}
	for k, rec := range m {
		rec.Target = ""
		m[k] = rec
	}
	if err := s.save(m); err != nil {
		t.Fatal(err)
	}
}

func TestTrust_AGrantMadeThroughALinkDoesNotFollowItWhenItIsRetargeted(t *testing.T) {
	f := newRetargetable(t)
	s := tempTrustStore(t)
	trustForProject(t, s, f.link)
	for _, via := range []string{f.link, f.first} {
		if !fullyTrusted(t, s, via) {
			t.Fatalf("control: the grant is not found through %s before the link moves", via)
		}
	}
	if anyTrusted(t, s, f.second) {
		t.Fatal("control: the directory the link is about to point at is trusted before it is")
	}

	f.pointAt(t, f.second)
	for _, tc := range []struct{ name, via string }{
		{"the directory the link now points at, which was never granted", f.second},
		{"the link, which now names a directory that was never granted", f.link},
		{"the directory it was granted for, which the link no longer names", f.first},
	} {
		if anyTrusted(t, s, tc.via) {
			t.Errorf("%s is trusted after the link was retargeted", tc.name)
		}
	}

	// The record is ignored, not lost: put the link back and the grant is again as
	// it was.
	f.pointAt(t, f.first)
	for _, via := range []string{f.link, f.first} {
		if !fullyTrusted(t, s, via) {
			t.Errorf("pointing the link back did not restore the grant through %s", via)
		}
	}
}

func TestTrust_ARevokeFindsALinkRecordThatNoLongerPointsAtTheDirectory(t *testing.T) {
	for _, tc := range []struct {
		name, revokedAs string
		removed         bool
	}{
		{"through the directory it was granted for", "first", true},
		{"through the link it was recorded under", "link", true},
		// Control: a directory that was never granted removes nothing, so the two
		// rows above are the record's directory and not a revoke that removes anything.
		{"through the directory the link now points at", "second", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRetargetable(t)
			s := tempTrustStore(t)
			trustForProject(t, s, f.link)
			f.pointAt(t, f.second)
			via := map[string]string{"first": f.first, "link": f.link, "second": f.second}[tc.revokedAs]

			if err := s.SetTrusted(via, false); err != nil {
				t.Fatal(err)
			}
			left := recordedKeys(t, s)
			if tc.removed && len(left) != 0 {
				t.Errorf("records left after a revoke %s: %q", tc.name, left)
			}
			if !tc.removed && !slices.Equal(left, []string{canonRoot(f.link)}) {
				t.Errorf("records = %q, want the link's record untouched", left)
			}

			// A record left behind would grant again the moment the link is put back.
			f.pointAt(t, f.first)
			if got := anyTrusted(t, s, f.link); got == tc.removed {
				t.Errorf("link trusted = %v after the link was put back, want %v", got, !tc.removed)
			}
		})
	}
}

func TestTrust_AGrantThroughARetargetedLinkReplacesItsStaleRecord(t *testing.T) {
	f := newRetargetable(t)
	s := tempTrustStore(t)
	trustForProject(t, s, f.link)
	f.pointAt(t, f.second)
	trustForProject(t, s, f.link)

	if got := recordedKeys(t, s); !slices.Equal(got, []string{canonRoot(f.link)}) {
		t.Errorf("records = %q, want only the link's, replaced", got)
	}
	for _, via := range []string{f.link, f.second} {
		if !fullyTrusted(t, s, via) {
			t.Errorf("the new grant is not found through %s", via)
		}
	}
	if anyTrusted(t, s, f.first) {
		t.Error("the directory the link used to point at is trusted by a grant made for the new one")
	}
}

// A record written before targets were remembered has none to compare, and is
// judged as it always was, by where its spelling points now. The next write
// through the directory records the target, and protects it from then on.
func TestTrust_ARecordWithoutATargetFollowsItsLinkAsItAlwaysDid(t *testing.T) {
	f := newRetargetable(t)
	s := tempTrustStore(t)
	trustForProject(t, s, f.link)
	withoutTargets(t, s)

	f.pointAt(t, f.second)
	if !fullyTrusted(t, s, f.second) {
		t.Fatal("a record with no target no longer follows its link")
	}
	f.pointAt(t, f.first)
	if err := s.SetTrusted(f.link, true); err != nil {
		t.Fatal(err)
	}
	f.pointAt(t, f.second)
	if anyTrusted(t, s, f.second) {
		t.Error("a record the store has since written still follows its link")
	}
}

// A coarse grant through a link keeps the hashes bound to the content it already
// holds, but not when the link has been pointed at another directory: those hashes
// belong to the directory it used to name, and would approve the one it names now
// the moment their content matches.
func TestTrust_ACoarseGrantKeepsItsBindingsOnlyWhileTheLinkNamesTheSameDirectory(t *testing.T) {
	for _, tc := range []struct {
		name      string
		retarget  bool
		wantBound bool
	}{
		{"a link that was not retargeted keeps them", false, true},
		{"a retargeted link starts a record of its own", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRetargetable(t)
			s := tempTrustStore(t)
			trustForProject(t, s, f.link)
			if tc.retarget {
				f.pointAt(t, f.second)
			}
			if err := s.SetTrusted(f.link, true); err != nil {
				t.Fatal(err)
			}
			if !s.IsTrusted(f.link) {
				t.Error("the coarse grant was not recorded")
			}
			if got := policyTrusted(t, s, f.link) && tasksTrusted(t, s, f.link); got != tc.wantBound {
				t.Errorf("bound hashes carried over = %v, want %v", got, tc.wantBound)
			}
		})
	}
}

func TestWorkspaceRootsStore_AGrantMadeThroughALinkDoesNotFollowItWhenItIsRetargeted(t *testing.T) {
	f := newRetargetable(t)
	s := newRootsStore(t)
	if err := s.SetExtraRoots(f.link, []string{"/data/rw"}); err != nil {
		t.Fatal(err)
	}
	for _, via := range []string{f.link, f.first} {
		if got := s.Get(via); !slices.Equal(got.ExtraRoots, []string{"/data/rw"}) {
			t.Fatalf("control: the grant is not found through %s before the link moves: %+v", via, got)
		}
	}
	if got := s.Get(f.second); len(got.ExtraRoots) != 0 {
		t.Fatalf("control: the directory the link is about to point at is granted before it is: %+v", got)
	}

	f.pointAt(t, f.second)
	for _, tc := range []struct{ name, via string }{
		{"the directory the link now points at, which was never granted", f.second},
		{"the link, which now names a directory that was never granted", f.link},
		{"the directory it was granted for, which the link no longer names", f.first},
	} {
		if got := s.Get(tc.via); len(got.ExtraRoots) != 0 || len(got.ReadRoots) != 0 {
			t.Errorf("%s is granted %+v after the link was retargeted", tc.name, got)
		}
	}

	f.pointAt(t, f.first)
	for _, via := range []string{f.link, f.first} {
		if got := s.Get(via); !slices.Equal(got.ExtraRoots, []string{"/data/rw"}) {
			t.Errorf("pointing the link back did not restore the grant through %s: %+v", via, got)
		}
	}
}

func TestWorkspaceRootsStore_AClearFindsALinkRecordThatNoLongerPointsAtTheDirectory(t *testing.T) {
	for _, tc := range []struct {
		name, clearedAs string
		removed         bool
	}{
		{"through the directory it was granted for", "first", true},
		{"through the link it was recorded under", "link", true},
		// Control: a directory that was never granted removes nothing.
		{"through the directory the link now points at", "second", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRetargetable(t)
			s := newRootsStore(t)
			if err := s.SetExtraRoots(f.link, []string{"/data/rw"}); err != nil {
				t.Fatal(err)
			}
			f.pointAt(t, f.second)
			via := map[string]string{"first": f.first, "link": f.link, "second": f.second}[tc.clearedAs]

			if err := s.SetExtraRoots(via, nil); err != nil {
				t.Fatal(err)
			}
			left := rootKeys(t, s)
			if tc.removed && len(left) != 0 {
				t.Errorf("records left after a clear %s: %q", tc.name, left)
			}
			if !tc.removed && !slices.Equal(left, []string{canonRoot(f.link)}) {
				t.Errorf("records = %q, want the link's record untouched", left)
			}

			f.pointAt(t, f.first)
			if got := s.Get(f.link); (len(got.ExtraRoots) == 0) != tc.removed {
				t.Errorf("link granted %+v after the link was put back, removed=%v", got, tc.removed)
			}
		})
	}
}

// A write through the directory the link now points at makes that directory's own
// grant and leaves the one it does not own alone.
func TestWorkspaceRootsStore_AWriteThroughTheNewTargetLeavesTheLinksOldGrantAlone(t *testing.T) {
	f := newRetargetable(t)
	s := newRootsStore(t)
	if err := s.SetExtraRoots(f.link, []string{"/data/rw"}); err != nil {
		t.Fatal(err)
	}
	f.pointAt(t, f.second)
	if err := s.SetExtraRoots(f.second, []string{"/data/other"}); err != nil {
		t.Fatal(err)
	}

	if got := s.Get(f.second); !slices.Equal(got.ExtraRoots, []string{"/data/other"}) {
		t.Errorf("the new target is granted %+v, want only what was set for it", got)
	}
	f.pointAt(t, f.first)
	if got := s.Get(f.link); !slices.Equal(got.ExtraRoots, []string{"/data/rw"}) {
		t.Errorf("the link's own grant was disturbed: %+v", got)
	}
}

// A grant written before targets were remembered follows its link as it always
// did; the next write through the directory records the target.
func TestWorkspaceRootsStore_AGrantWithoutATargetFollowsItsLinkAsItAlwaysDid(t *testing.T) {
	f := newRetargetable(t)
	s := newRootsStore(t)
	legacy := map[string]WorkspaceRoots{canonRoot(f.link): {ExtraRoots: []string{"/data/rw"}}}
	if err := writeJSONAtomic(s.path, legacy); err != nil {
		t.Fatal(err)
	}

	f.pointAt(t, f.second)
	if got := s.Get(f.second); !slices.Equal(got.ExtraRoots, []string{"/data/rw"}) {
		t.Fatalf("a grant with no target no longer follows its link: %+v", got)
	}
	f.pointAt(t, f.first)
	if err := s.SetReadRoots(f.link, []string{"/data/ro"}); err != nil {
		t.Fatal(err)
	}
	f.pointAt(t, f.second)
	if got := s.Get(f.second); len(got.ExtraRoots) != 0 || len(got.ReadRoots) != 0 {
		t.Errorf("a grant the store has since written still follows its link: %+v", got)
	}
}
