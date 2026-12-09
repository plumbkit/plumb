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
	} {
		if got := ProxyBuildDiffers(tc.declared, tc.version, tc.rev); got != tc.want {
			t.Errorf("ProxyBuildDiffers(%q, %q, rev set %v) = %v, want %v", tc.declared, tc.version, tc.rev != "", got, tc.want)
		}
	}
}
