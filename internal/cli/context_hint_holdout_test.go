package cli

import (
	"context"
	"fmt"
	"hash/fnv"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/contexthints"
)

func TestInHoldout(t *testing.T) {
	if inHoldout("", "conv-1", 0) || inHoldout("", "conv-1", -5) {
		t.Error("a 0 or negative holdout held a session out")
	}
	if !inHoldout("", "conv-1", 100) || !inHoldout("", "conv-1", 250) {
		t.Error("a holdout of 100 or more let a session through")
	}
	if inHoldout("", "", 100) {
		t.Error("a session with no id was held out; it could never be compared")
	}
	held := 0
	for i := range 2000 {
		id := fmt.Sprintf("conv-%d", i)
		a := inHoldout("", id, 50)
		if a != inHoldout("", id, 50) {
			t.Fatalf("%s changed arm between two calls", id)
		}
		if a {
			held++
		}
	}
	// 2000 draws at p=0.5: sd ≈ 22, so ±150 is about 7 sd.
	if held < 850 || held > 1150 {
		t.Errorf("50%% holdout held out %d of 2000 sessions", held)
	}
	differs := false
	for i := range 64 {
		id := fmt.Sprintf("conv-%d", i)
		if inHoldout("ns-a", id, 50) != inHoldout("ns-b", id, 50) {
			differs = true
			break
		}
	}
	if !differs {
		t.Error("the namespace never changed a session's arm: it is not part of the hash")
	}
}

// TestInHoldout_PercentIsExact pins the boundary: a session whose bucket is k
// is outside the arm at percent=k and inside it at k+1. Off by one here would
// make 99% withhold from every session and 1% from two in a hundred, which the
// statistical band above cannot see. The bucket is the documented assignment
// (FNV-32a over namespace, NUL, session id, mod 100), computed here on its own
// so a change to the assignment shows up as a failure, not as a new baseline.
func TestInHoldout_PercentIsExact(t *testing.T) {
	bucket := func(namespace, id string) int {
		h := fnv.New32a()
		_, _ = h.Write([]byte(namespace + "\x00" + id))
		return int(h.Sum32() % 100)
	}
	checked := 0
	for i := 0; i < 400 && checked < 20; i++ {
		id := fmt.Sprintf("conv-%d", i)
		k := bucket("ns", id)
		if k == 0 {
			continue // percent=0 is the off switch, tested above
		}
		checked++
		if inHoldout("ns", id, k) {
			t.Errorf("%s (bucket %d) held out at %d%%; the arm is buckets below the percent", id, k, k)
		}
		if !inHoldout("ns", id, k+1) {
			t.Errorf("%s (bucket %d) not held out at %d%%", id, k, k+1)
		}
	}
	if checked < 20 {
		t.Fatalf("only %d sessions checked", checked)
	}
}

// The two arms differ ONLY in whether the text is sent. The same request
// sequence, run once with nothing held out and once with everything held out,
// must give the same outcomes step for step (emitted in one, withheld in the
// other), throttling included: a withheld hint spends the allowance exactly
// as an emitted one does, so neither arm gets more hint traffic or a later
// throttle than the other.
func TestContextHint_HoldoutArmsAreChargedIdentically(t *testing.T) {
	run := func(percent int) ([]contexthints.Outcome, []contextHintReply, []contexthints.Observation) {
		f := newHintFixture(t)
		root := hintRepo(t, "a.go")
		f.roots["conv-1"] = root
		f.roots["conv-1/sub-1"] = root
		f.svc.holdout = func() int { return percent }
		const steps = 200
		outcomes := make([]contexthints.Outcome, 0, steps)
		replies := make([]contextHintReply, 0, steps)
		for i := range steps {
			req := prompt("conv-1", fmt.Sprintf("Pkg.Func%03d", i))
			if i%7 == 3 {
				req.AgentID = "sub-1" // a subagent shares its conversation's arm
			}
			r := f.svc.serve(context.Background(), req)
			outcomes = append(outcomes, r.Outcome)
			replies = append(replies, r)
		}
		rows, err := f.ledger.Since(time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		return outcomes, replies, rows
	}
	sent, _, _ := run(0)
	held, heldReplies, heldRows := run(100)

	if !slices.Contains(sent, contexthints.OutcomeThrottled) {
		t.Fatal("control: the sequence never reached the allowance, so it cannot show that both arms throttle alike")
	}
	if !slices.Contains(sent, contexthints.OutcomeEmitted) {
		t.Fatal("control: nothing was emitted with no holdout")
	}
	for i := range sent {
		want := sent[i]
		if want == contexthints.OutcomeEmitted {
			want = contexthints.OutcomeWithheld
		}
		if held[i] != want {
			t.Fatalf("step %d: held-out arm gave %s, the sent arm %s; the arms must differ only in emitted/withheld", i, held[i], sent[i])
		}
		if heldReplies[i].Text != "" {
			t.Fatalf("step %d: a held-out session was sent text %q", i, heldReplies[i].Text)
		}
	}

	var withheld int
	for _, o := range heldRows {
		if o.Outcome != contexthints.OutcomeWithheld {
			continue
		}
		withheld++
		if len(o.Emitted) != 1 || o.EmittedBytes != 0 {
			t.Fatalf("withheld row = %+v: want the one would-be selector and no emitted bytes", o)
		}
	}
	if withheld == 0 {
		t.Fatal("no withheld row was recorded")
	}
	first := heldRows[0]
	if !reflect.DeepEqual(first.Emitted, []string{"Pkg.Func000"}) {
		t.Errorf("first withheld row names %q, want the selector the hint would have named", first.Emitted)
	}
}

// No holdout configured (nil, as every caller but the daemon passes) never
// withholds.
func TestContextHint_NoHoldoutConfiguredEmits(t *testing.T) {
	f := newHintFixture(t)
	f.roots["conv-1"] = hintRepo(t, "a.go")
	if r := f.svc.serve(context.Background(), prompt("conv-1", "Pkg.Func")); r.Outcome != contexthints.OutcomeEmitted || r.Text == "" {
		t.Fatalf("reply = %+v, want an emitted hint with no holdout configured", r)
	}
}

// A subagent is held out with its conversation, never on its own id: otherwise
// a held-out parent's subagent could be told what the parent's arm withholds.
// The conversation is chosen so that hashing the subagent's own id would put
// it in the other arm, which is what makes the test able to fail.
func TestContextHint_SubagentSharesItsConversationsArm(t *testing.T) {
	conv := ""
	for i := range 1000 {
		id := fmt.Sprintf("conv-%d", i)
		if inHoldout("", id, 50) && !inHoldout("", hintExternal(id, "sub-1"), 50) {
			conv = id
			break
		}
	}
	if conv == "" {
		t.Fatal("control: no conversation whose subagent id hashes to the other arm")
	}
	f := newHintFixture(t)
	root := hintRepo(t, "a.go")
	f.roots[conv] = root
	f.roots[hintExternal(conv, "sub-1")] = root
	f.svc.holdout = func() int { return 50 }
	req := prompt(conv, "Pkg.Func")
	req.AgentID = "sub-1"
	if r := f.svc.serve(context.Background(), req); r.Outcome != contexthints.OutcomeWithheld || r.Text != "" {
		t.Fatalf("subagent of a held-out conversation got %+v, want it withheld", r)
	}
}
