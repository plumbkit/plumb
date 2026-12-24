package tools

import (
	"slices"
	"testing"
)

// TestCompareReleaseLines pins the rule both the reconnect note and daemon_info use
// to tell a serve proxy a release behind its daemon from one a patch behind:
// major.minor decides, and anything that cannot be read decides nothing.
func TestCompareReleaseLines(t *testing.T) {
	cases := []struct {
		name          string
		proxy, daemon string
		wantOrder     int
		wantOK        bool
	}{
		{"the same release", "0.40.0", "0.40.0", 0, true},
		{"a patch behind is the same line", "0.40.0", "0.40.7", 0, true},
		{"a patch ahead is the same line", "0.40.7", "0.40.0", 0, true},
		{"a minor behind", "0.30.1", "0.40.0", -1, true},
		{"a minor ahead", "0.40.0", "0.30.1", 1, true},
		{"a minor behind is numeric, not lexical", "0.9.0", "0.10.0", -1, true},
		{"a major behind", "0.40.0", "1.0.0", -1, true},
		{"a major ahead beats a lower minor", "2.0.0", "1.9.0", 1, true},
		{"a leading v on either side", "v0.30.1", "0.40.0", -1, true},
		{"a pseudo-version reads as its release line", "v0.40.1-0.20261212081854-2a722e8df788+dirty", "0.40.0", 0, true},
		{"a proxy build suffix is ignored", "0.30.1+c625a9920000.dirty", "0.40.0", -1, true},
		{"an unstamped build is not comparable", "dev", "0.40.0", 0, false},
		{"an unreadable daemon version is not comparable", "0.40.0", "", 0, false},
		{"a version with no minor is not comparable", "1", "1.2.0", 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			order, ok := CompareReleaseLines(tc.proxy, tc.daemon)
			if ok != tc.wantOK || order != tc.wantOrder {
				t.Errorf("CompareReleaseLines(%q, %q) = (%d, %v), want (%d, %v)",
					tc.proxy, tc.daemon, order, ok, tc.wantOrder, tc.wantOK)
			}
		})
	}
}

// TestVersionSegments keeps the parser the comparison stands on honest, since it
// also orders skill markers (clientsetup.VersionOlder): only numeric segments count.
func TestVersionSegments(t *testing.T) {
	cases := []struct {
		in   string
		want []int
		ok   bool
	}{
		{"0.40.0", []int{0, 40, 0}, true},
		{"v1.2.3", []int{1, 2, 3}, true},
		{"0.16.3-rc.1", []int{0, 16, 3}, true},
		{"0.30.1+dirty", []int{0, 30, 1}, true},
		{"1", []int{1}, true},
		{"", nil, false},
		{"dev", nil, false},
		{"1.x.3", nil, false},
		{"1.-2.3", nil, false},
	}
	for _, tc := range cases {
		got, ok := VersionSegments(tc.in)
		if ok != tc.ok || !slices.Equal(got, tc.want) {
			t.Errorf("VersionSegments(%q) = (%v, %v), want (%v, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}
