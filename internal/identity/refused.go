package identity

import (
	"sync"

	"github.com/plumbkit/plumb/internal/sessionstate"
)

// Refused holds, per logical-agent id, a workspace the agent named in an
// explicit session_start that the daemon REFUSED while the agent still sat on a
// root it never chose.
//
// It exists because the refusal used to leave the agent silently seeded there,
// and every later relative-path or implicit-repository call resolved inside
// someone else's project with nothing in the response saying so. Until the
// declaration is settled the agent's path-bearing calls are refused BY NAME,
// naming the one call that clears it.
//
// A refusal carries where the agent sits (SittingOn), captured when it was
// refused, because this type's lock is a leaf and cannot be held while looking
// it up.
type Refused struct {
	mu      sync.Mutex
	byAgent map[string]sessionstate.DeclarationRefusal
}

// Set records that agentID's declaration was refused.
func (r *Refused) Set(agentID string, d sessionstate.DeclarationRefusal) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byAgent == nil {
		r.byAgent = make(map[string]sessionstate.DeclarationRefusal)
	}
	r.byAgent[agentID] = d
}

// Clear drops agentID's refusal.
func (r *Refused) Clear(agentID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.byAgent, agentID)
}

// For returns agentID's refused declaration, if any.
func (r *Refused) For(agentID string) (sessionstate.DeclarationRefusal, bool) {
	if agentID == "" {
		return sessionstate.DeclarationRefusal{}, false // the connection itself declares nothing
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.byAgent[agentID]
	return d, ok
}
