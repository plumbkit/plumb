// Package identity keeps what one daemon connection knows about the agents that
// share it: which identities it has seen (Set), who is fighting over its
// workspace pin (PinContest), and which of them asked for a workspace and were
// refused (Refused).
//
// One `plumb serve` connection may carry several logical agents, and the daemon
// can only tell them apart by the ids they declare. This package answers the
// questions that follow from those ids: is the connection shared, may a call be
// attributed to its caller, do two ids belong to one conversation. It holds the
// facts and the rules over them. Writing a fact to the database, refusing the
// call and telling the operator are the caller's (internal/cli's connSession).
//
// Concurrency: every type guards itself with a mutex that is a leaf lock: no
// method calls out while holding it, so each may be used under any other lock.
package identity
