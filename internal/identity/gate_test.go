package identity

import "testing"

func TestSet_Refusal(t *testing.T) {
	var l Set
	if l.Refusal("") != RefusalNone {
		t.Fatal("a single-agent connection must never refuse")
	}
	l.Declare("A") // attach-time session_id channel
	l.Record("A")
	// One committed identity: the connection IS the agent, so nothing is
	// refused. Note what does NOT explain this — there is no attach-time
	// fallback identity any more (it was deleted); the call is admitted
	// purely because len(seen) <= 1.
	if l.Refusal("") != RefusalNone {
		t.Fatal("a single-identity connection must not refuse an anonymous call")
	}
	if l.Refusal("A") != RefusalNone {
		t.Fatal("an explicit call ID must not refuse")
	}
	l.Record("B") // a second agent arrives per-call
	// Issue #513: presenting an id is not declaring one. B only ever stamped a
	// call, so on a shared connection it is refused until session_start
	// declares it; A declared at attach and is admitted.
	if l.Refusal("B") == RefusalNone {
		t.Fatal("an identity no session_start declared must refuse on a shared connection")
	}
	if l.Refusal("A") != RefusalNone {
		t.Fatal("an identity declared at attach must not refuse")
	}
	l.Declare("B")
	if l.Refusal("B") != RefusalNone {
		t.Fatal("a declared ID on a shared connection must not refuse")
	}
	// Once the connection is shared the attach-time id is whichever
	// peer attached LAST, not the caller — attributing on its strength was the
	// fail-open, so an anonymous call must refuse no matter how many attached.
	if l.Refusal("") == RefusalNone {
		t.Fatal("an anonymous call on a shared connection must refuse; the attach-time id is a peer's, not the caller's")
	}
}

func TestSet_RefusalNoAttach(t *testing.T) {
	var l Set
	l.Record("A")
	l.Record("B") // shared, via per-call identities
	if l.Refusal("") == RefusalNone {
		t.Fatal("an anonymous call on a shared, no-attach connection must refuse")
	}
	l.Declare("A") // session_start ran under A's per-call identity
	if l.Refusal("A") != RefusalNone {
		t.Fatal("a declared call ID on a shared connection must not refuse")
	}
}
