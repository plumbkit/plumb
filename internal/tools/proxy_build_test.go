package tools

import "testing"

// TestProxyBuildDiffers is what the connection logs on: a serve proxy of the
// same build must not be logged as differing on every connection, which every
// revision-stamped build would be under a plain string compare (review of #764).
func TestProxyBuildDiffers(t *testing.T) {
	const rev = "71e086a6c4f1aa00bb11cc22dd33ee44ff556677"
	for _, tc := range []struct {
		declared, version, rev string
		want                   bool
	}{
		{"", "0.30.1", rev, false},
		{"0.30.1+71e086a6c4f1", "0.30.1", rev, false},
		{"v0.30.1+71e086a6c4f1.dirty", "0.30.1", rev, false},
		{"0.30.1+c625a9920000", "0.30.1", rev, true},
		{"0.30.1+71e086a6c4f1", "0.30.2", "", true},
		{"v0.30.1", "0.30.1", rev, false},
		{"0.30.1", "0.30.2", rev, true},
		// A stamped proxy against an unstamped daemon: only the version is known.
		{"0.30.1+71e086a6c4f1", "0.30.1", "", false},
		// Seven hex digits is a revision, and is compared: a match, then not.
		{"0.30.1+71e086a", "0.30.1", rev, false},
		{"0.30.1+c625a99", "0.30.1", rev, true},
		// Six is build metadata, not a revision: the versions decide.
		{"0.30.1+c625a9", "0.30.1", rev, false},
		// The daemon's revision under seven digits is no revision either.
		{"0.30.1+c625a9920000", "0.30.1", "71e086", false},
		// Case does not make two builds of one commit differ.
		{"0.30.1+71e086a6c4f1", "0.30.1", "71E086A6C4F1AA00BB11CC22DD33EE44FF556677", false},
		{"0.30.1+c625a9920000", "0.30.1", "71E086A6C4F1AA00BB11CC22DD33EE44FF556677", true},
	} {
		if got := ProxyBuildDiffers(tc.declared, tc.version, tc.rev); got != tc.want {
			t.Errorf("ProxyBuildDiffers(%q, %q, rev set %v) = %v, want %v", tc.declared, tc.version, tc.rev != "", got, tc.want)
		}
	}
}
