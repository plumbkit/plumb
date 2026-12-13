package tools_test

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/tools"
	"github.com/plumbkit/plumb/internal/topology"
)

// What the banner says when the server that declared call hierarchy reports that
// it is still indexing. The phrases are the claim and the evidence; the old caveat
// ("has not finished indexing, which plumb cannot see") is what it replaces, since
// plumb can now see.
const (
	claimsStillIndexing = "still indexing"
	// seesNothing is the old caveat's second half: what plumb said while it could
	// not tell, and must not say once a server has told it.
	seesNothing = "which plumb cannot see"
	// reportsNone is what a declaring server that reports no progress is told: the
	// caveat is kept, and says why plumb cannot rule indexing out.
	reportsNone = "reports none"
)

// askWithProgress is askCallHierarchy with the progress probe wired, and returns
// the answer plus how many times the tool asked the probe.
func askWithProgress(t *testing.T, caps *protocol.ServerCapabilities, store *topology.Store, uri string, progress tools.LSPProgressFn) (out string, asked int) {
	t.Helper()
	var calls atomic.Int32
	tool := tools.NewCallHierarchy(&mockLSP{caps: caps}, 0).WithLSPProgress(func(u string) []string {
		calls.Add(1)
		return progress(u)
	})
	if store != nil {
		tool = tool.WithTopologyFallback(func(context.Context) *topology.Store { return store })
	}
	args, _ := json.Marshal(map[string]any{"uri": uri, "line": 4, "character": 5, "direction": "both"})
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	return out, int(calls.Load())
}

func working(titles ...string) tools.LSPProgressFn { return func(string) []string { return titles } }

// A server that declares call hierarchy and resolves no item while it reports work
// in progress is told it is still indexing, by the title it gave the work, on both
// answers that carry a cause: the reconstructed banner and the empty result.
func TestCallHierarchyBanner_StillIndexingNamesTheServersOwnProgress(t *testing.T) {
	store, uri := newCallGraphStore(t)
	gopls := fixtureCaps(t, goplsFixture)

	for _, tt := range []struct {
		name  string
		store *topology.Store
		want  []string
	}{
		{"reconstructed", store, []string{"reconstructed", "declares call hierarchy", claimsStillIndexing, `"Indexing"`, "Callers (incoming)", "Bottom"}},
		{"empty", nil, []string{"No call hierarchy item found", "declares call hierarchy", claimsStillIndexing, `"Indexing"`}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, _ := askWithProgress(t, gopls, tt.store, uri, working("Indexing"))
			requireContains(t, out, tt.want...)
			// Told it is still indexing, the answer must not also say it "found no
			// callable symbol" as a verdict, nor keep the caveat for a state plumb
			// can now see, nor misreport the handshake.
			requireAbsent(t, out, claimsNoOffer, "declared absent", seesNothing, indexingCaveat, reportsNone)
			if first, _, _ := strings.Cut(out, "\n"); maxParenDepth(first) > 1 {
				t.Errorf("the banner nests parentheses:\n%s", first)
			}
		})
	}
}

// The control, in the other direction: the same declaring server, the same empty
// answer, with the probe reporting nothing (or not wired at all), keeps the
// long-standing honest wording and does not say it is indexing.
func TestCallHierarchyBanner_NoProgressKeepsTheHonestCaveat(t *testing.T) {
	store, uri := newCallGraphStore(t)
	gopls := fixtureCaps(t, goplsFixture)

	for _, tt := range []struct {
		name     string
		progress tools.LSPProgressFn
		store    *topology.Store
	}{
		{"reconstructed, server reports nothing", working(), store},
		{"empty, server reports nothing", working(), nil},
		{"reconstructed, probe returns an empty slice", func(string) []string { return []string{} }, store},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, asked := askWithProgress(t, gopls, tt.store, uri, tt.progress)
			requireContains(t, out, "declares call hierarchy but found "+claimsNoSymbol, indexingCaveat, reportsNone)
			requireAbsent(t, out, claimsStillIndexing, claimsNoOffer)
			if asked == 0 {
				t.Error("the probe was never asked, so this proves nothing about a probe that reports nothing")
			}
		})
	}

	// And with no probe at all, as in a tool wired without one: the wording is the same.
	out := askCallHierarchy(t, gopls, store, uri)
	requireContains(t, out, "declares call hierarchy but found "+claimsNoSymbol, indexingCaveat)
	requireAbsent(t, out, claimsStillIndexing)
}

// Progress is evidence about a declaring server only. A server that declared no
// call hierarchy keeps its handshake wording whatever it reports, and one whose
// capabilities are not known makes no claim at all, so an indexing server cannot be
// made to sound like one that answered.
func TestCallHierarchyBanner_ProgressChangesOnlyTheDeclaredState(t *testing.T) {
	store, uri := newCallGraphStore(t)
	for _, tt := range []struct {
		name                         string
		caps                         *protocol.ServerCapabilities
		wantReconstructed, wantEmpty string
		absent                       []string
	}{
		{"server declared none", fixtureCaps(t, zlsFixture), claimsNoOffer, claimsNoOffer, []string{claimsStillIndexing, claimsNoSymbol}},
		{"capabilities not known", nil, "no call hierarchy item came back", "No call hierarchy item found at the given position.", []string{claimsStillIndexing, claimsNoOffer, claimsNoSymbol}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, _ := askWithProgress(t, tt.caps, store, uri, working("Indexing"))
			requireContains(t, out, tt.wantReconstructed)
			requireAbsent(t, out, tt.absent...)
			out, _ = askWithProgress(t, tt.caps, nil, uri, working("Indexing"))
			requireContains(t, out, tt.wantEmpty)
			requireAbsent(t, out, tt.absent...)
		})
	}
}

// The probe is asked for the file the query is about, so a monorepo's second
// server cannot be reported as busy because the first one is.
func TestCallHierarchyBanner_AsksTheProbeAboutTheQueriedFile(t *testing.T) {
	store, uri := newCallGraphStore(t)
	var asked []string
	probe := func(u string) []string {
		asked = append(asked, u)
		if u == uri {
			return []string{"Indexing"}
		}
		return nil
	}
	out, _ := askWithProgress(t, fixtureCaps(t, goplsFixture), store, uri, probe)
	requireContains(t, out, claimsStillIndexing)
	if len(asked) == 0 || asked[0] != uri {
		t.Errorf("the probe was asked about %q, want the queried file %q", asked, uri)
	}
}

// Like the declaration, the probe is read only where a banner prints it. A server
// that resolved an item has nothing to caveat, and asking would be a lookup nobody
// reads.
func TestCallHierarchyBanner_ProbeIsAskedOnlyWhereTheBannerPrintsIt(t *testing.T) {
	_, uri := newCallGraphStore(t)
	var calls atomic.Int32
	tool := tools.NewCallHierarchy(&mockLSP{
		caps:    fixtureCaps(t, goplsFixture),
		chItems: []protocol.CallHierarchyItem{{Name: "Mid", Kind: protocol.SKFunction, URI: uri}},
	}, 0).WithLSPProgress(func(string) []string {
		calls.Add(1)
		return []string{"Indexing"}
	})
	args, _ := json.Marshal(map[string]any{"uri": uri, "line": 4, "character": 5})
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	requireContains(t, out, "Call hierarchy for Mid")
	requireAbsent(t, out, claimsStillIndexing)
	if n := calls.Load(); n != 0 {
		t.Errorf("the probe was asked %d time(s) for an answer that prints no banner", n)
	}
}

// The titles are the server's text, printed into the answer: several are listed and
// the rest counted, a long one is cut, a control character cannot reach the
// terminal, and a parenthesis cannot reopen the banner's one aside.
func TestCallHierarchyBanner_ProgressTitlesAreRenderedSafely(t *testing.T) {
	store, uri := newCallGraphStore(t)
	gopls := fixtureCaps(t, goplsFixture)

	out, _ := askWithProgress(t, gopls, store, uri, working("Roots Scanned", "Indexing", "Loading packages", "cargo check", "Building"))
	requireContains(t, out, `"Roots Scanned"`, `"Indexing"`, `"Loading packages"`, "2 more")
	requireAbsent(t, out, "Building", "cargo check")

	out, _ = askWithProgress(t, gopls, store, uri, working("Index\x1b[2Jing (3/9)\nforged line"))
	requireAbsent(t, out, "\x1b", "\nforged line")
	if first, _, _ := strings.Cut(out, "\n"); maxParenDepth(first) > 1 {
		t.Errorf("a parenthesis in a progress title nests the banner:\n%s", first)
	}

	out, _ = askWithProgress(t, gopls, store, uri, working(strings.Repeat("x", 400)))
	if strings.Contains(out, strings.Repeat("x", 100)) {
		t.Errorf("a 400-character title was printed whole:\n%s", out)
	}
}

// quotedTitles reads the titles a banner quotes after "reporting", the way a
// reader would: each is a Go quoted string, and the list ends where the banner's
// own words resume. It returns the titles and those words.
func quotedTitles(t *testing.T, banner string) (titles []string, rest string) {
	t.Helper()
	_, rest, found := strings.Cut(banner, "reporting ")
	if !found {
		t.Fatalf("the banner quotes no titles:\n%s", banner)
	}
	for {
		quoted, err := strconv.QuotedPrefix(rest)
		if err != nil {
			t.Fatalf("no well-formed quotation at %q: %v\n%s", rest, err, banner)
		}
		title, err := strconv.Unquote(quoted)
		if err != nil {
			t.Fatalf("unquote %s: %v", quoted, err)
		}
		titles = append(titles, title)
		next, more := strings.CutPrefix(rest[len(quoted):], ", ")
		if !more || !strings.HasPrefix(next, `"`) {
			return titles, rest[len(quoted):]
		}
		rest = next
	}
}

// A title is the server's text and may hold a quote or a backslash. Quoted
// naively it ends the quotation early and the rest of it reads as plumb's own
// words (a title that says every caller is listed), and a trailing backslash eats
// the closing quote. Each title must come back whole from the quotation, and the
// banner's own words must resume after it.
func TestCallHierarchyBanner_ProgressTitleQuotesStayInsideTheQuotation(t *testing.T) {
	store, uri := newCallGraphStore(t)
	gopls := fixtureCaps(t, goplsFixture)

	for _, title := range []string{
		`Indexing", so no caller is missing, "`,
		`C:\temp\`,
		`say "hi" \" there`,
	} {
		for _, tt := range []struct {
			name  string
			store *topology.Store
			want  string
		}{
			{"reconstructed", store, ", so finding no callable symbol at this position"},
			{"empty", nil, ", so finding no callable symbol there"},
		} {
			t.Run(tt.name+" "+title, func(t *testing.T) {
				out, _ := askWithProgress(t, gopls, tt.store, uri, working(title))
				got, rest := quotedTitles(t, out)
				if !slices.Equal(got, []string{title}) {
					t.Errorf("the banner quotes %q, want the one title %q:\n%s", got, title, out)
				}
				if !strings.HasPrefix(rest, tt.want) {
					t.Errorf("the banner's own words do not resume after the quotation: %q", rest)
				}
			})
		}
	}

	// Cut to length and then quoted, so the cut cannot land inside an escape: a
	// title that is all quotes still comes back as one well-formed quotation.
	out, _ := askWithProgress(t, gopls, store, uri, working(strings.Repeat(`"`, 100)))
	got, rest := quotedTitles(t, out)
	if len(got) != 1 || strings.Count(got[0], `"`) >= 100 {
		t.Errorf("a title of 100 quotes was not cut to length: %q", got)
	}
	if !strings.HasPrefix(rest, ", so finding no callable symbol") {
		t.Errorf("the banner's own words do not resume after the cut title: %q", rest)
	}
}
