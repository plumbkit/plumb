package treesitter

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tsg "github.com/odvcencio/gotreesitter"

	"github.com/plumbkit/plumb/internal/topology"
)

// The extractors are the pure-Go gotreesitter path, whose GLR error recovery can
// go superlinear on a file the size caps happily admit (upstream
// odvcencio/gotreesitter#576). extractWith therefore hands the context's
// remaining budget to the parser; these tests pin the two ends of that contract.

func TestExtractWith_ExpiredContextDoesNotParse(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	time.Sleep(time.Millisecond) // ensure the deadline is behind us

	nodes, edges, err := NewPython().Extract(ctx, "a.py", []byte("def f():\n    pass\n"))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want context.DeadlineExceeded — an expired budget must not start a parse", err)
	}
	if nodes != nil || edges != nil {
		t.Error("expected no nodes/edges when the deadline has already passed")
	}
}

func TestExtractWith_NoDeadlineParsesNormally(t *testing.T) {
	// context.Background() has no deadline: the parser must run unbounded, which
	// is what every existing caller and the disabled-timeout config rely on.
	nodes, _, err := NewPython().Extract(context.Background(), "a.py", []byte("def f():\n    pass\n"))
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if len(nodes) == 0 {
		t.Error("expected symbols from a well-formed file parsed without a deadline")
	}
}

func TestExtractWith_AmpleDeadlineParsesNormally(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	nodes, _, err := NewPython().Extract(ctx, "a.py", []byte("def f():\n    pass\n"))
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if len(nodes) == 0 {
		t.Error("expected symbols — a deadline the parse fits inside must not change the result")
	}
}

// midParseFuncs sizes the oversized Python source the mid-parse tests share:
// that many two-line functions, about 1.8 MB.
//
// The tests below cut a parse off part-way, so the parse has to outlast the cut
// with room to spare. Under gotreesitter 0.56 this source took about 3.5 s, and
// the tests cut it at 200-500 ms. 0.58 moved Python onto upstream's C-faithful
// core, which parses it in 0.15-0.35 s (about 4 s under -race): a 500 ms budget
// then outlasted the parse, so the budget test correctly saw a COMPLETE parse
// and failed, and the 200 ms cancel tests became flaky (about a third failed
// over 25 runs). The cuts below are therefore tens of milliseconds, and are
// timed from the moment the parse starts rather than from when the test built
// its context — see budgetCtx and trippedCtx — so neither the parser's speed
// nor scheduling jitter before the parse can decide the outcome.
// TestExtractWith_MidParseCompleteParseReturnsNodes fails loudly, rather than
// letting the cut tests pass vacuously, if a future upstream speed-up ever makes
// the source too small again.
const midParseFuncs = 50000

// midParseCut is how far into the parse the cut tests stop it. It must stay far
// below the parse time of the source (see midParseFuncs).
const midParseCut = 20 * time.Millisecond

var (
	midParseOnce sync.Once
	midParseSrc  []byte
)

// midParseSource returns the shared oversized source, built once per process.
func midParseSource() []byte {
	midParseOnce.Do(func() {
		var src strings.Builder
		for i := range midParseFuncs {
			fmt.Fprintf(&src, "def f%d(x):\n    return x + %d\n\n", i, i)
		}
		midParseSrc = []byte(src.String())
	})
	return midParseSrc
}

// warmPython loads the lazy Python grammar and seeds the parser pool before a
// test starts its clock, or the one-off grammar load would itself burn the
// budget and trip the guard.
func warmPython(t *testing.T) *PythonExtractor {
	t.Helper()
	ex := NewPython()
	if _, _, err := ex.Extract(context.Background(), "warm.py", []byte("def w():\n    pass\n")); err != nil {
		t.Fatalf("warm-up Extract: %v", err)
	}
	return ex
}

// budgetCtx is a context whose deadline is budget away from whenever extractWith
// asks for it, and which can never be cancelled: it has no Done channel, so the
// cancellation flag is never set and the parser's own timeout is the only thing
// that can stop the parse. Computing the deadline on demand removes the window
// between building the context and the parse starting, which a context.WithTimeout
// of a few tens of milliseconds would otherwise lose to a scheduling stall.
type budgetCtx struct {
	context.Context
	budget time.Duration
}

func (c budgetCtx) Deadline() (time.Time, bool) { return time.Now().Add(c.budget), true }

func TestExtractWith_MidParseDeadlineReturnsError(t *testing.T) {
	// The middle of the contract: the deadline is still ahead when Extract is
	// called, so the remaining <= 0 guard passes and the parse starts — but
	// the budget handed to SetTimeoutMicros is far smaller than the parse
	// needs. gotreesitter reports that stop as a tree flagged
	// ParseStoppedEarly with a nil error (an empty ERROR tree since 0.59, a
	// partial one before); extractWith must turn it into an error, because
	// walking that tree would record a truncated — or empty — symbol set as the
	// whole file.
	//
	// The budget is cut from a budgetCtx, so it is measured from the moment
	// extractWith asks for it and the one-off per-Extract costs cannot spend it.
	ex := warmPython(t)

	nodes, edges, err := ex.Extract(budgetCtx{Context: context.Background(), budget: midParseCut}, "big.py", midParseSource())
	if err == nil || !strings.Contains(err.Error(), "parse stopped early") {
		t.Errorf("err = %v, want a \"parse stopped early\" error for a parse the budget cut short", err)
	}
	if nodes != nil || edges != nil {
		t.Error("expected no nodes/edges from a parse that stopped early — a partial symbol set must not be returned")
	}
}

// TestExtractWith_MidParseCompleteParseReturnsNodes is the positive control for
// the cut tests: the SAME source, with a budget it fits inside, parses to
// completion and yields every function. Without it a cut test could pass for the
// wrong reason — a source the grammar rejects, or a walk that returns nothing —
// and the error it asserts would say nothing about the budget.
//
// It also pins the sizing precondition: the unbounded parse must take well over
// midParseCut, because otherwise the cut tests above and below are not cutting
// anything.
func TestExtractWith_MidParseCompleteParseReturnsNodes(t *testing.T) {
	ex := warmPython(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	start := time.Now()
	nodes, edges, err := ex.Extract(ctx, "big.py", midParseSource())
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Extract: %v — a parse that fits its budget must complete", err)
	}
	var funcs int
	for _, n := range nodes {
		if n.Kind == topology.KindFunction {
			funcs++
		}
	}
	if funcs != midParseFuncs {
		t.Errorf("got %d functions (of %d nodes, %d edges), want %d — a complete parse must return every symbol", funcs, len(nodes), len(edges), midParseFuncs)
	}
	if elapsed < 3*midParseCut {
		t.Errorf("the unbounded parse took %v, under %v: the source no longer outlasts the %v cut, so the mid-parse tests would pass without cutting anything — raise midParseFuncs",
			elapsed, 3*midParseCut, midParseCut)
	}
}

// trippedCtx is a context that dies a fixed time after extractWith first asks
// for its Done channel — a fixed time INTO the parse, because the parse starts
// microseconds after that call. A time.AfterFunc armed by the test before Extract
// would instead race the parser's start-up, so a stall of a few tens of
// milliseconds could kill the context before the parse began and turn the
// "stopped early" error under test into a plain context error.
//
// Err reports nil until the context has died and err after, and the context is
// marked before Done is closed — the order context.WithTimeout's timer uses.
// deadlineAhead, when non-zero, is reported as a deadline that far in the
// future, so a test can give the parser a budget that cannot be what stops it.
type trippedCtx struct {
	context.Context
	after         time.Duration // how long after the first Done() call the context dies
	err           error         // what Err() reports once it has died
	deadlineAhead time.Duration // zero means no deadline

	once    sync.Once
	done    chan struct{}
	tripped atomic.Bool
}

func (c *trippedCtx) Deadline() (time.Time, bool) {
	if c.deadlineAhead == 0 {
		return time.Time{}, false
	}
	return time.Now().Add(c.deadlineAhead), true
}

func (c *trippedCtx) Done() <-chan struct{} {
	c.once.Do(func() {
		c.done = make(chan struct{})
		time.AfterFunc(c.after, func() {
			c.tripped.Store(true)
			close(c.done)
		})
	})
	return c.done
}

func (c *trippedCtx) Err() error {
	if c.tripped.Load() {
		return c.err
	}
	return nil
}

func TestExtractWith_MidParseCancelReportsCancelled(t *testing.T) {
	// The counter-case to the deadline above: a context genuinely cancelled
	// mid-parse must still be recorded as "cancelled", not reclassified.
	// Same oversized source, so the flag fires long before the parse ends.
	ex := warmPython(t)

	ctx := &trippedCtx{Context: context.Background(), after: midParseCut, err: context.Canceled}
	_, _, err := ex.Extract(ctx, "big.py", midParseSource())
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Errorf("err = %v, want the reason \"cancelled\" — a genuine mid-parse cancel must not be reclassified", err)
	}
}

func TestExtractWith_CancelledContextDoesNotParse(t *testing.T) {
	// The other half of the dead-context contract. A cancelled context usually
	// carries no deadline at all, so the budget check above cannot see it: the
	// envelope parsed the file to completion and handed back the symbols of a
	// file its caller had already abandoned. The walk sentinel is what
	// discriminates — the parse runs before it, so a walk that never ran means
	// no parse was started.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	walked := false
	nodes, edges, err := extractWith(ctx, NewPython().lang.get(), []byte("def f():\n    pass\n"),
		func(*tsg.Node) ([]topology.Node, []topology.Edge) {
			walked = true
			return []topology.Node{{Name: "f"}}, nil
		})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled — a dead context must not start a parse", err)
	}
	if walked {
		t.Error("the walk ran, so the parse did too: a cancelled context started work")
	}
	if nodes != nil || edges != nil {
		t.Error("expected no nodes/edges from a cancelled extract")
	}
}

// unmarkedExpiredCtx is a context whose deadline has already passed but which
// has not been marked: Err() is nil. That window is real — a context's Err() is
// set by the timer goroutine that fires at the deadline, so between the deadline
// passing and that goroutine running, Deadline() reports the past and Err()
// reports nothing. Stubbing it is the only way to reach the branch reliably,
// because a real expired context is almost always already marked by the time a
// test observes it: the ctx.Err() guard at the top of extractWith catches it
// first and returns context.DeadlineExceeded for its own reasons, so the budget
// branch could return anything at all and every existing test would still pass.
type unmarkedExpiredCtx struct{ context.Context }

func (unmarkedExpiredCtx) Deadline() (time.Time, bool) { return time.Now().Add(-time.Hour), true }
func (unmarkedExpiredCtx) Err() error                  { return nil }

// TestExtractWith_ExpiredBudgetOnUnmarkedContext pins what the budget branch
// returns. It must be context.DeadlineExceeded outright and not ctx.Err(), which
// is precisely nil here — a nil error alongside nil nodes reads to
// indexer_extract as "this file has no symbols", so the file would be recorded
// as successfully empty rather than retried.
func TestExtractWith_ExpiredBudgetOnUnmarkedContext(t *testing.T) {
	ctx := unmarkedExpiredCtx{context.Background()}
	if err := ctx.Err(); err != nil {
		t.Fatalf("the stub must be unmarked for this test to exercise the budget branch; Err() = %v", err)
	}

	walked := false
	nodes, edges, err := extractWith(ctx, NewPython().lang.get(), []byte("def f():\n    pass\n"),
		func(*tsg.Node) ([]topology.Node, []topology.Edge) {
			walked = true
			return []topology.Node{{Name: "f"}}, nil
		})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want context.DeadlineExceeded — an expired budget must not report success", err)
	}
	if walked {
		t.Error("the walk ran, so the parse did too: an expired budget started work")
	}
	if nodes != nil || edges != nil {
		t.Error("expected no nodes/edges from an extract whose budget was already spent")
	}
}

// TestExtractWith_DeadlineFlagStopRecordsTimeout pins the classification: when
// the watcher's cancellation flag is what stopped the parse but the context
// died of its deadline, the recorded reason must be "timeout", not the
// "cancelled" the parser reports.
//
// The context simulates the race the cancelled-for-timeout mislabel came from:
// its timer has fired — Done closed, Err reports DeadlineExceeded — while the
// deadline it reports still lies far ahead, so the parser's own timeout budget
// cannot be what stops the parse; only the cancellation flag can. A real
// context.WithTimeout produces this split only when the watcher goroutine wins
// a sub-millisecond race against the parser's poll loop (it lost 10/10 on an
// unloaded machine), so the classification would otherwise have no
// deterministic regression guard.
func TestExtractWith_DeadlineFlagStopRecordsTimeout(t *testing.T) {
	ex := warmPython(t)

	ctx := &trippedCtx{
		Context:       context.Background(),
		after:         midParseCut,
		err:           context.DeadlineExceeded,
		deadlineAhead: time.Hour,
	}
	_, _, err := ex.Extract(ctx, "big.py", midParseSource())
	if err == nil {
		t.Fatal("expected an early-stop error — the cancellation flag fired mid-parse")
	}
	if !strings.Contains(err.Error(), "timeout") {
		t.Errorf("err = %q, want \"timeout\": a context that died of its deadline must not be recorded as cancelled", err)
	}
	if strings.Contains(err.Error(), "cancelled") {
		t.Errorf("err = %q: the flag stopped the parse, and the recording must still say timeout", err)
	}
}
