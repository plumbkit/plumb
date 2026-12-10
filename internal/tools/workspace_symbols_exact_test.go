package tools

import (
	"fmt"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// What counts as "named exactly": the search ignores case, so the ranking
// does too; a qualified query names a dotted tail of the symbol, never a
// fragment of a segment; Swift's argument labels are not part of the name.
func TestWorkspaceSymbols_NamesExactly(t *testing.T) {
	for _, tc := range []struct {
		name, query string
		want        bool
	}{
		{"pkg.Server.Start", "Start", true},
		{"pkg.Server.Start", "start", true},
		{"pkg.Server.Start", "Server.Start", true},
		{"pkg.Server.Start", "server.start", true},
		{"pkg.Server.Start", "pkg.Server.Start", true},
		{"pkg.Server.Start", "erver.Start", false},
		{"pkg.Server.Start", "Star", false},
		{"StartAll", "Start", false},
		{"foo(a:b:)", "foo", true},
		{"foo(a:b:)", "FOO", true},
		{"Box.foo(a:)", "Box.foo(a:)", true},
		{"Box.foo(a:)", "foo", true},
		{"Box.foo(a:)", "Box.foo", true},
		{"pkg.Box.foo(a:)", "box.FOO", true},
		{"Box.foo(a:)", "ox.foo", false},
		{"(anonymous)", "anonymous", false},
		{"(anonymous)", "", false}, // an empty query names nothing exactly
	} {
		if got := namesExactly(tc.name, tc.query); got != tc.want {
			t.Errorf("namesExactly(%q, %q) = %v, want %v", tc.name, tc.query, got, tc.want)
		}
	}
}

// More exact matches than the cap: the footer says how many of the unlisted
// ones are exact, so an agent knows to narrow rather than assume fuzz. The
// non-exact tail keeps the server's order.
func TestWorkspaceSymbols_FooterCountsUnlistedExactMatches(t *testing.T) {
	var syms []protocol.SymbolInformation
	add := func(name string) {
		syms = append(syms, protocol.SymbolInformation{
			Name: name, Kind: protocol.SKMethod,
			Location: protocol.Location{URI: "file:///w/a.go"},
		})
	}
	add("zeta.Rankfirst")
	add("alpha.Ranksecond")
	for i := range 60 {
		add(fmt.Sprintf("t%d.Run", i))
	}
	out := formatWorkspaceSymbols("run", syms)
	if !strings.Contains(out, "(60 named exactly") {
		t.Errorf("header: %q", strings.SplitN(out, "\n", 2)[0])
	}
	if !strings.Contains(out, "12 more match(es), 10 of them named exactly, not listed") {
		t.Errorf("footer:\n%s", out[len(out)-200:])
	}

	// Under the cap: the fuzzy tail follows the server's order (control).
	short := formatWorkspaceSymbols("Rank", syms[:2])
	if i, j := strings.Index(short, "zeta.Rankfirst"), strings.Index(short, "alpha.Ranksecond"); i < 0 || j < i {
		t.Errorf("fuzzy tail reordered:\n%s", short)
	}
}
