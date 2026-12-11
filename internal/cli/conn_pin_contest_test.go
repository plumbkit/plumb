package cli

// conn_pin_contest_test.go — the contested-pin signal (conn_pin_contest.go) and
// the remedy it changes.
//
// The incident behind it: two agents multiplexed one `plumb serve` without
// declaring a session_id, so per-agent shards never engaged and both
// fought over the connection-level pin. Each refusal named force: true as the
// remedy, each agent took it, and the pin changed hands fourteen times in
// thirty-five minutes. These tests pin the shape plumb now recognises, and that
// recognising it stops plumb from recommending the move that produced it.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/tools"
)

// TestContestedRing_VerdictShape drives the verdict as a pure function, so the
// window and distinct-destination terms can be tested without a clock or a
// workspace. contestedRing takes `now`, which is what makes the expiry case
// possible at all.
func TestContestedRing_VerdictShape(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }

	cases := []struct {
		name string
		ring []pinDisplacement
		want bool
	}{
		{
			name: "one displacement is a project switch, not a fight",
			ring: []pinDisplacement{{from: "/a", to: "/b", at: ago(time.Minute)}},
			want: false,
		},
		{
			name: "two displacements alternating between two roots",
			ring: []pinDisplacement{
				{from: "/a", to: "/b", at: ago(9 * time.Minute)},
				{from: "/b", to: "/a", at: ago(2 * time.Minute)},
			},
			want: true,
		},
		{
			// The false positive that matters: one agent forcing its way to the
			// same project twice (a raced roots notification, a re-orientation
			// after a restart) has moved the pin once as far as anyone is
			// concerned. Calling that contested would withhold correct advice
			// from a connection nobody is contending.
			name: "two displacements to the SAME destination is not contested",
			ring: []pinDisplacement{
				{from: "/a", to: "/b", at: ago(9 * time.Minute)},
				{from: "/a", to: "/b", at: ago(2 * time.Minute)},
			},
			want: false,
		},
		{
			name: "displacements outside the window do not count",
			ring: []pinDisplacement{
				{from: "/a", to: "/b", at: ago(pinContestWindow + time.Minute)},
				{from: "/b", to: "/a", at: ago(2 * time.Minute)},
			},
			want: false,
		},
		{
			name: "three roots in the window",
			ring: []pinDisplacement{
				{from: "/a", to: "/b", at: ago(20 * time.Minute)},
				{from: "/b", to: "/c", at: ago(10 * time.Minute)},
			},
			want: true,
		},
		{name: "empty ring", ring: nil, want: false},
		{
			// One stamped agent moving between its own worktrees forces
			// the pin from root to root but displaces nobody.
			name: "one declared agent moving between its own roots is not contested",
			ring: []pinDisplacement{
				{from: "/a", to: "/b", by: "agent-a", own: true, at: ago(9 * time.Minute)},
				{from: "/b", to: "/c", by: "agent-a", own: true, at: ago(5 * time.Minute)},
				{from: "/c", to: "/a", by: "agent-a", own: true, at: ago(2 * time.Minute)},
			},
			want: false,
		},
		{
			// The reviewed escape: one declared agent takes a pin it did not set
			// (an undeclared peer's), then moves its own. Counting forcers would
			// call this one agent; the first move displaced someone.
			name: "a declared agent that took someone else's pin, then moved its own",
			ring: []pinDisplacement{
				{from: "/a", to: "/b", by: "agent-a", at: ago(9 * time.Minute)},
				{from: "/b", to: "/c", by: "agent-a", own: true, at: ago(2 * time.Minute)},
			},
			want: true,
		},
		{
			name: "two declared agents taking the pin from each other",
			ring: []pinDisplacement{
				{from: "/a", to: "/b", by: "agent-a", at: ago(9 * time.Minute)},
				{from: "/b", to: "/a", by: "agent-b", at: ago(2 * time.Minute)},
			},
			want: true,
		},
		{
			// An anonymous displacement may be a different agent, and plumb cannot
			// tell, so it keeps the conservative verdict.
			name: "a declared agent and an anonymous one",
			ring: []pinDisplacement{
				{from: "/a", to: "/b", by: "agent-a", at: ago(9 * time.Minute)},
				{from: "/b", to: "/a", at: ago(2 * time.Minute)},
			},
			want: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := contestedRing(tc.ring, now); got != tc.want {
				t.Errorf("contestedRing = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestContestState_LatchesOnce: record reports "just became contested" exactly
// once, so the WARN and the health mark do not repeat on every later
// displacement — and the verdict does not decay out of the window afterwards. A
// connection that has been fought over is one whose agents are not declaring
// identities, and that does not stop being true because they paused.
func TestContestState_LatchesOnce(t *testing.T) {
	var p pinContestState
	now := time.Unix(1_800_000_000, 0)

	if p.record("/a", "/b", "", now) {
		t.Fatal("a single displacement must not flip the signal")
	}
	if p.isContested() {
		t.Fatal("isContested true after one displacement")
	}
	if !p.record("/b", "/a", "", now.Add(time.Minute)) {
		t.Fatal("the second displacement to a different root must flip the signal")
	}
	if p.record("/a", "/b", "", now.Add(2*time.Minute)) {
		t.Error("the signal flipped a second time; the WARN and health mark would repeat")
	}
	if !p.isContested() {
		t.Error("the latch did not hold")
	}
	// Far outside the window: still contested.
	if !p.isContested() {
		t.Error("the latch decayed")
	}
}

// TestContestState_RingIsBounded: history is capped, and the cap keeps the most
// RECENT entries — dropping the newest would make the verdict blind to the
// fight actually in progress.
func TestContestState_RingIsBounded(t *testing.T) {
	var p pinContestState
	now := time.Unix(1_800_000_000, 0)
	for i := range pinDisplacementRing + 5 {
		p.record("/a", "/b", "", now.Add(time.Duration(i)*time.Second))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.ring) != pinDisplacementRing {
		t.Fatalf("ring holds %d entries, want the cap %d", len(p.ring), pinDisplacementRing)
	}
	newest := now.Add(time.Duration(pinDisplacementRing+4) * time.Second)
	if !p.ring[len(p.ring)-1].at.Equal(newest) {
		t.Errorf("newest retained entry is %v, want %v — the cap dropped the wrong end", p.ring[len(p.ring)-1].at, newest)
	}
}

// TestForcedRepin_MarksProvenanceAndContests drives the real re-pin path: an
// explicit pin, then a forced move off it, then a forced move back. It asserts
// the two facts the displaced agent depends on — that the pin records it was
// FORCED and what it displaced, and that the second alternation makes the
// connection contested.
func TestForcedRepin_MarksProvenanceAndContests(t *testing.T) {
	store, ss := newOriginStore(t)
	rootA, rootB := freshTempDir(t), freshTempDir(t)
	mustGitDir(t, rootA)
	mustGitDir(t, rootB)
	ctx := context.Background()

	s := newPersistSession(t, store, ss, "proxyX")
	if _, err := s.repinWorkspace(ctx, rootA, "", false, false); err != nil {
		t.Fatalf("repinWorkspace(A): %v", err)
	}
	if prov := s.pinProvenance(); prov.Forced || prov.Contested {
		t.Fatalf("a first explicit pin is neither forced nor contested: %+v", prov)
	}

	// A peer takes the pin, exactly as the sticky refusal tells it to.
	if _, err := s.repinWorkspace(ctx, rootB, "", true, false); err != nil {
		t.Fatalf("forced repin(B): %v", err)
	}
	prov := s.pinProvenance()
	if !prov.Forced {
		t.Error("a forced re-pin did not record Forced; the displaced agent gets no notice")
	}
	if prov.Previous != rootA {
		t.Errorf("Previous = %q, want the displaced root %q", prov.Previous, rootA)
	}
	if prov.Contested {
		t.Error("one displacement made the connection contested; that is an ordinary project switch")
	}

	// The displaced agent takes it back — the second half of the alternation.
	if _, err := s.repinWorkspace(ctx, rootA, "", true, false); err != nil {
		t.Fatalf("forced repin back to A: %v", err)
	}
	if !s.pinProvenance().Contested {
		t.Fatal("two forced alternations between two roots did not make the connection contested")
	}

	// The operator-facing half, and an ORDERING assertion, not a duplicate of the
	// line above. attachOrRepinTo resets Health to "" late in the same mutate
	// closure — a successful re-pin means the session is healthy again — so a
	// contested mark written before that reset is silently wiped by the very
	// re-pin that earned it. The signal survives only because
	// announceContestedPin runs AFTER the reset, and this is what says so: move
	// the announce earlier and every other assertion in this file still passes.
	if health, msg := sessionHealth(t, s.sessionID()); health != "contested_pin" {
		t.Errorf("session health = %q (%q), want contested_pin — the re-pin's own Health reset wiped the mark it just earned", health, msg)
	}
}

// TestForcedRepin_OneDeclaredAgentDoesNotContest drives the real re-pin path
// with a stamped caller: one agent working several worktrees
// forces the connection's pin from one to the next. Its pin moves and records
// Forced, but nobody was displaced, so the connection must not latch as
// contested and start refusing that agent's relative paths and run_task.
// TestForcedRepin_MarksProvenanceAndContests is the anonymous positive control
// on the same sequence.
func TestForcedRepin_OneDeclaredAgentDoesNotContest(t *testing.T) {
	store, ss := newOriginStore(t)
	roots := []string{freshTempDir(t), freshTempDir(t), freshTempDir(t)}
	for _, r := range roots {
		mustGitDir(t, r)
	}
	ctx := mcp.WithLogicalAgent(context.Background(), "agent-a")

	s := newPersistSession(t, store, ss, "proxyX")
	if _, err := s.repinWorkspace(ctx, roots[0], "", false, false); err != nil {
		t.Fatalf("repinWorkspace(A): %v", err)
	}
	for _, r := range []string{roots[1], roots[2], roots[0], roots[1]} {
		if _, err := s.repinWorkspace(ctx, r, "", true, false); err != nil {
			t.Fatalf("forced repin(%s): %v", r, err)
		}
	}
	prov := s.pinProvenance()
	if !prov.Forced || prov.Previous != roots[0] {
		t.Errorf("the forced moves were not recorded: %+v", prov)
	}
	if prov.Contested || s.pinContested() {
		t.Fatal("one declared agent moving between its own worktrees made the connection contested")
	}
	if health, msg := sessionHealth(t, s.sessionID()); health == "contested_pin" {
		t.Errorf("health marked contested_pin for a single agent: %q", msg)
	}
}

// TestForcedRepin_DeclaredAgentCannotTakeAnUndeclaredPin is the reviewed
// escape, on the real re-pin path: an undeclared agent (B: a client with no
// identity stamp) pins the connection, then a declared agent (A) forces moves
// twice. It used to take B's pin, and the contest latch was what then refused B's
// next relative path rather than let it land silently in A's checkout. Now the
// pin B chose anonymously is no conversation's (conn_pin_chooser.go), so A's
// moves land on a pin of A's own and B's stays exactly where B put it: there is
// nothing left to contest.
func TestForcedRepin_DeclaredAgentCannotTakeAnUndeclaredPin(t *testing.T) {
	store, ss := newOriginStore(t)
	roots := []string{freshTempDir(t), freshTempDir(t), freshTempDir(t)}
	for _, r := range roots {
		mustGitDir(t, r)
	}
	anonymous := context.Background()
	declared := mcp.WithLogicalAgent(context.Background(), "agent-a")

	s := newPersistSession(t, store, ss, "proxyX")
	if _, err := s.repinWorkspace(anonymous, roots[0], "", false, false); err != nil {
		t.Fatalf("undeclared repinWorkspace(r0): %v", err)
	}
	for _, r := range roots[1:] {
		if _, err := s.repinWorkspace(declared, r, "", true, false); err != nil {
			t.Fatalf("declared forced repin(%s): %v", r, err)
		}
	}
	if got := s.workspace(); got != roots[0] {
		t.Errorf("a declared agent moved the undeclared caller's pin to %q, want it kept at %q", got, roots[0])
	}
	if got := s.workspaceFor(declared); got != roots[2] {
		t.Errorf("the declared agent resolves to %q, want its own last pin %q", got, roots[2])
	}
	if s.pinContested() {
		t.Error("the connection was latched contested, though nobody took anybody's pin")
	}
}

// TestForcedRepin_UndeclaredJoinerMakesThePinShared: a declared agent pins r0,
// then an undeclared caller declares the same r0, so it relies on that pin too.
// The first agent's later forced moves displace the joiner and must contest,
// even though the first agent set r0 itself.
func TestForcedRepin_UndeclaredJoinerMakesThePinShared(t *testing.T) {
	store, ss := newOriginStore(t)
	roots := []string{freshTempDir(t), freshTempDir(t), freshTempDir(t)}
	for _, r := range roots {
		mustGitDir(t, r)
	}
	declared := mcp.WithLogicalAgent(context.Background(), "agent-a")

	s := newPersistSession(t, store, ss, "proxyX")
	if _, err := s.repinWorkspace(declared, roots[0], "", false, false); err != nil {
		t.Fatalf("declared repinWorkspace(r0): %v", err)
	}
	if _, err := s.repinWorkspace(context.Background(), roots[0], "", false, false); err != nil {
		t.Fatalf("undeclared same-root session_start(r0): %v", err)
	}
	for _, r := range roots[1:] {
		if _, err := s.repinWorkspace(declared, r, "", true, false); err != nil {
			t.Fatalf("declared forced repin(%s): %v", r, err)
		}
	}
	if !s.pinContested() {
		t.Fatal("an undeclared caller relied on the pin and was displaced twice, and the connection was not contested")
	}
}

// TestForcedRepin_OwnerRedeclaringKeepsOwnership: the same declared agent
// re-declaring its own root is not a second party, so its later moves between
// its own worktrees still do not contest.
func TestForcedRepin_OwnerRedeclaringKeepsOwnership(t *testing.T) {
	store, ss := newOriginStore(t)
	roots := []string{freshTempDir(t), freshTempDir(t), freshTempDir(t)}
	for _, r := range roots {
		mustGitDir(t, r)
	}
	declared := mcp.WithLogicalAgent(context.Background(), "agent-a")

	s := newPersistSession(t, store, ss, "proxyX")
	for _, step := range []struct {
		root  string
		force bool
	}{{roots[0], false}, {roots[0], false}, {roots[1], true}, {roots[2], true}, {roots[0], true}} {
		if _, err := s.repinWorkspace(declared, step.root, "", step.force, false); err != nil {
			t.Fatalf("repin(%s): %v", step.root, err)
		}
	}
	if s.pinContested() {
		t.Fatal("one declared agent re-declaring its own root, then moving between its own roots, was latched as contested")
	}
}

// TestForcedRepin_SameRootLanguageChangeDoesNotClaim: an undeclared caller pins
// r0, then a declared agent names r0 again, then forces moves. Naming the same
// root must not make r0 the declared agent's own, or its forced moves would
// displace the undeclared caller. They land on a pin of the agent's own (the
// anonymous pin is no conversation's, conn_pin_chooser.go), and a language
// override there is refused: the language server is bound per connection.
func TestForcedRepin_SameRootLanguageChangeDoesNotClaim(t *testing.T) {
	store, ss := newOriginStore(t)
	roots := []string{freshTempDir(t), freshTempDir(t), freshTempDir(t)}
	for _, r := range roots {
		mustGitDir(t, r)
	}
	declared := mcp.WithLogicalAgent(context.Background(), "agent-a")

	s := newPersistSession(t, store, ss, "proxyX")
	if _, err := s.repinWorkspace(context.Background(), roots[0], "", false, false); err != nil {
		t.Fatalf("undeclared repinWorkspace(r0): %v", err)
	}
	if _, err := s.repinWorkspace(declared, roots[0], "go", false, false); err == nil {
		t.Error("a declared agent's language override on a pin of its own was honoured, retargeting the connection's language server")
	}
	if _, err := s.repinWorkspace(declared, roots[0], "", false, false); err != nil {
		t.Fatalf("declared same-root session_start: %v", err)
	}
	for _, r := range roots[1:] {
		if _, err := s.repinWorkspace(declared, r, "", true, false); err != nil {
			t.Fatalf("declared forced repin(%s): %v", r, err)
		}
	}
	if got := s.workspace(); got != roots[0] {
		t.Errorf("the declared agent's moves took the undeclared caller's pin to %q, want it kept at %q", got, roots[0])
	}
	if got := s.workspaceFor(declared); got != roots[2] {
		t.Errorf("the declared agent resolves to %q, want its own last pin %q", got, roots[2])
	}
}

// TestForcedRepin_UndeclaredLanguageChangeEndsOwnership: the declared agent's
// own pin is re-acquired by an undeclared caller with a different language, so
// that caller now relies on it too; the owner's later forced moves contest.
func TestForcedRepin_UndeclaredLanguageChangeEndsOwnership(t *testing.T) {
	store, ss := newOriginStore(t)
	roots := []string{freshTempDir(t), freshTempDir(t), freshTempDir(t)}
	for _, r := range roots {
		mustGitDir(t, r)
	}
	declared := mcp.WithLogicalAgent(context.Background(), "agent-a")

	s := newPersistSession(t, store, ss, "proxyX")
	if _, err := s.repinWorkspace(declared, roots[0], "", false, false); err != nil {
		t.Fatalf("declared repinWorkspace(r0): %v", err)
	}
	if _, err := s.repinWorkspace(context.Background(), roots[0], "go", false, false); err != nil {
		t.Fatalf("undeclared same-root language change: %v", err)
	}
	for _, r := range roots[1:] {
		if _, err := s.repinWorkspace(declared, r, "", true, false); err != nil {
			t.Fatalf("declared forced repin(%s): %v", r, err)
		}
	}
	if !s.pinContested() {
		t.Fatal("an undeclared caller joined the pin by a language change and was displaced twice, and the connection was not contested")
	}
}

// TestForcedRepin_MoveOffARootsPinIsOwn: a roots-attached pin is not sticky,
// so a declared agent moves off it without force and owns where it lands; its
// later moves between its own roots do not contest.
func TestForcedRepin_MoveOffARootsPinIsOwn(t *testing.T) {
	store, ss := newOriginStore(t)
	roots := []string{freshTempDir(t), freshTempDir(t), freshTempDir(t)}
	for _, r := range roots {
		mustGitDir(t, r)
	}
	declared := mcp.WithLogicalAgent(context.Background(), "agent-a")

	s := newPersistSession(t, store, ss, "proxyX")
	s.attachWorkspace(context.Background(), "file://"+roots[0])
	if _, err := s.repinWorkspace(declared, roots[1], "", false, false); err != nil {
		t.Fatalf("declared move off the roots pin: %v", err)
	}
	for _, r := range []string{roots[2], roots[0], roots[1]} {
		if _, err := s.repinWorkspace(declared, r, "", true, false); err != nil {
			t.Fatalf("declared forced repin(%s): %v", r, err)
		}
	}
	if s.pinContested() {
		t.Fatal("one declared agent moving between roots it set itself was latched as contested")
	}
}

// TestUnforcedRepin_DoesNotContest: the guard is on force, not on movement. An
// agent that re-pins its own connection without overriding anything, however
// often, is not contending with anyone.
func TestUnforcedRepin_DoesNotContest(t *testing.T) {
	store, ss := newOriginStore(t)
	rootA, rootB := freshTempDir(t), freshTempDir(t)
	mustGitDir(t, rootA)
	mustGitDir(t, rootB)
	ctx := context.Background()

	s := newPersistSession(t, store, ss, "proxyX")
	// Attach from client roots first: a roots-origin pin is not sticky, so the
	// re-pins below land without force and displace nothing deliberate.
	s.attachWorkspace(ctx, "file://"+rootA)
	if _, err := s.repinWorkspace(ctx, rootB, "", false, false); err != nil {
		t.Fatalf("repinWorkspace(B): %v", err)
	}
	if s.pinContested() {
		t.Fatal("an unforced re-pin off a roots-origin pin contested the connection")
	}
	if prov := s.pinProvenance(); prov.Forced {
		t.Error("an unforced re-pin recorded Forced")
	}
}

// TestContestedPin_RemedyStopsLeadingWithForce is the behavioural point of the
// whole change. Once contested, neither the sticky refusal nor the boundary
// error may hand the caller "retry with force: true" as its headline move —
// that sentence is what both agents were following.
func TestContestedPin_RemedyStopsLeadingWithForce(t *testing.T) {
	store, ss := newOriginStore(t)
	rootA, rootB, rootC := freshTempDir(t), freshTempDir(t), freshTempDir(t)
	for _, r := range []string{rootA, rootB, rootC} {
		mustGitDir(t, r)
	}
	ctx := context.Background()

	s := newPersistSession(t, store, ss, "proxyX")
	if _, err := s.repinWorkspace(ctx, rootA, "", false, false); err != nil {
		t.Fatalf("repinWorkspace(A): %v", err)
	}

	// Before contest: the ordinary remedy, which names force first.
	_, err := s.repinWorkspace(ctx, rootB, "", false, false)
	if err == nil {
		t.Fatal("a plain re-pin off an explicit pin must be refused (sticky, issue #182)")
	}
	if !strings.Contains(err.Error(), repinStickyRemedy) {
		t.Errorf("uncontested refusal does not carry the ordinary remedy: %v", err)
	}

	// Two forced alternations make it contested.
	if _, err := s.repinWorkspace(ctx, rootB, "", true, false); err != nil {
		t.Fatalf("forced repin(B): %v", err)
	}
	if _, err := s.repinWorkspace(ctx, rootA, "", true, false); err != nil {
		t.Fatalf("forced repin(A): %v", err)
	}

	_, err = s.repinWorkspace(ctx, rootC, "", false, false)
	if err == nil {
		t.Fatal("the sticky guard stopped refusing once contested; ownership semantics must not change")
	}
	if !strings.Contains(err.Error(), repinContestedRemedy) {
		t.Errorf("contested refusal does not carry the contested remedy: %v", err)
	}
	if strings.Contains(err.Error(), repinStickyRemedy) {
		t.Error("the contested refusal still carries the remedy that leads with force: true")
	}

	// The boundary error the DISPLACED agent hits must be corrected too — it is
	// the surface that agent actually reads, and it carries the same advice.
	berr := s.checkBoundary(rootC+"/x.go", tools.AccessRead)
	if berr == nil {
		t.Fatal("a path in a third project must still be refused")
	}
	if !strings.Contains(berr.Error(), tools.PerCallIdentityRemedy) {
		t.Errorf("contested boundary error does not name the real remedy: %v", berr)
	}
	if strings.Contains(berr.Error(), "retry with force: true") {
		t.Errorf("contested boundary error still leads with force: true: %v", berr)
	}
}

// TestContestedPin_DisplacedAgentIsTold: the victim asking for a file in the
// project it was displaced from is told the workspace was taken, not merely
// that it is pinned elsewhere. This is the signal whose absence made the
// incident read as a daemon-restart bug.
func TestContestedPin_DisplacedAgentIsTold(t *testing.T) {
	store, ss := newOriginStore(t)
	rootA, rootB := freshTempDir(t), freshTempDir(t)
	mustGitDir(t, rootA)
	mustGitDir(t, rootB)
	ctx := context.Background()

	s := newPersistSession(t, store, ss, "proxyX")
	if _, err := s.repinWorkspace(ctx, rootA, "", false, false); err != nil {
		t.Fatalf("repinWorkspace(A): %v", err)
	}
	if _, err := s.repinWorkspace(ctx, rootB, "", true, false); err != nil {
		t.Fatalf("forced repin(B): %v", err)
	}

	err := s.checkBoundary(rootA+"/main.go", tools.AccessRead)
	if err == nil {
		t.Fatal("a path in the displaced project must still be refused — the pin really did move")
	}
	if !strings.Contains(err.Error(), "force-re-pinned away from "+rootA) {
		t.Errorf("the displaced agent is not told its workspace was taken: %v", err)
	}
	if !strings.Contains(err.Error(), "session_start.session_id") {
		t.Errorf("the displacement notice does not name the fix: %v", err)
	}
}

// TestContestedPin_DoesNotClobberSharedConnectionHealth: contested is the
// WEAKER, inferred signal — nobody declared anything and plumb is reading
// behaviour. It must defer to a mark made on evidence.
func TestContestedPin_DoesNotClobberSharedConnectionHealth(t *testing.T) {
	store, ss := newOriginStore(t)
	s := newPersistSession(t, store, ss, "proxyX")

	// Two declared identities: the connection is shared on evidence.
	s.recordLogicalAgentAttach("agent-a")
	s.recordLogicalAgentAttach("agent-b")
	if got, _ := sessionHealth(t, s.sessionID()); got != "shared_connection_detected" {
		t.Fatalf("health = %q, want shared_connection_detected as the precondition", got)
	}

	s.markContestedPin(2, []string{"/a", "/b"})
	if got, _ := sessionHealth(t, s.sessionID()); got != "shared_connection_detected" {
		t.Errorf("health = %q; the inferred contested mark overwrote a mark made on evidence", got)
	}
}

// TestContestedPin_MarksHealthWhenUnmarked is the other direction: with nothing
// else claiming the field, the operator does get told.
func TestContestedPin_MarksHealthWhenUnmarked(t *testing.T) {
	store, ss := newOriginStore(t)
	s := newPersistSession(t, store, ss, "proxyX")

	s.markContestedPin(2, []string{"/a", "/b"})
	got, msg := sessionHealth(t, s.sessionID())
	if got != "contested_pin" {
		t.Errorf("health = %q, want contested_pin", got)
	}
	for _, want := range []string{"plumb hooks install claude-code", "one plumb serve per agent"} {
		if !strings.Contains(msg, want) {
			t.Errorf("health message gives the operator no next step (%q): %q", want, msg)
		}
	}
}
