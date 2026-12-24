// Package clientsetup is `plumb setup` and `plumb skills`: it registers plumb in
// the config of each MCP client, takes it out again, and installs the skill files
// shipped with plumb.
//
// Target describes one client: where its config is, how plumb's entry is written,
// read back and removed, and where its skills go. Targets lists them all; `plumb
// doctor` and `plumb hooks` read the same list. LeanClient describes the clients
// whose own config can narrow plumb's tool list (--lean).
//
// The package does not know the binary it is part of: Host carries that in.
package clientsetup
