// Package lsppool runs the daemon's language servers and routes calls to them.
//
// A Pool finds the project a path belongs to and its languages (Detect,
// SynthesiseRoot, DiscoverChildLanguages), and keeps one server process for each
// (root, language), shared by every session on that root. It starts servers on
// demand, hibernates idle ones, restarts those whose config changed and stops
// them once nobody holds a lease.
//
// A session does not talk to a server directly. It has a RoutingProxy and a
// RoutingInvProxy, which send each call to the server that owns the file it is
// about, starting that server if need be, and read diagnostics from the same one.
//
// What a session is, and which workspace it is on, belongs to internal/cli; this
// package never sees a connection. Tests of other packages build a pool of fake
// servers with NewFake.
package lsppool
