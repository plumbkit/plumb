package cli

// context_hint_holdout.go — the holdout arm of advisory context hints
// (PLAN-563): a share of sessions whose hints are composed and charged exactly
// as usual and then not sent, so `plumb hooks uptake` can compare how often an
// agent follows a hint with how often it names the same code unprompted.

import (
	"hash/fnv"

	"github.com/plumbkit/plumb/internal/contexthints"
)

// withhold turns an emitted decision into a withheld one when the caller's
// session is in the holdout arm. It runs after charge, so both arms spend the
// allowance, remember their seeds and throttle identically: the only
// difference an agent can see is whether the text reached it. The selectors
// stay on the decision for the ledger; the text and its bytes do not.
func (c *contextHintService) withhold(req contextHintRequest, d hintDecision) hintDecision {
	if d.outcome != contexthints.OutcomeEmitted || c.holdout == nil {
		return d
	}
	if !inHoldout(req.namespace, req.SessionID, c.holdout()) {
		return d
	}
	d.outcome, d.text = contexthints.OutcomeWithheld, ""
	return d
}

// inHoldout places a session in the holdout arm for percent of sessions. The
// arm is a hash of the namespace and the session id, never the agent: a
// conversation and its subagents share one arm for life, so a subagent can
// never be told what its parent's arm withholds. A session with no id is never
// held out; it is also never attributable, so it could not be compared.
func inHoldout(namespace, sessionID string, percent int) bool {
	switch {
	case percent <= 0 || sessionID == "":
		return false
	case percent >= 100:
		return true
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(namespace))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(sessionID))
	return int(h.Sum32()%100) < percent
}
