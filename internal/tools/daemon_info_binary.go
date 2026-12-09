package tools

// WithBinaryOnDisk wires the row that says whether the executable this daemon
// was started from has been replaced on disk since (PLAN-601). After
// `make install` or a Homebrew upgrade, daemon_info used to say only
// "restart needed: no" — a row about the config store, which an agent read as
// "the daemon runs the installed code". fn returns the row's value; nil or
// empty leaves the row out. Returns the receiver for chaining.
func (t *daemonInfo) WithBinaryOnDisk(fn func() string) *daemonInfo {
	t.binaryOnDisk = fn
	return t
}

// binaryOnDiskRow renders the binary row, empty when nothing is wired.
func (t *daemonInfo) binaryOnDiskRow() string {
	if t.binaryOnDisk == nil {
		return ""
	}
	if v := t.binaryOnDisk(); v != "" {
		return "\nbinary on disk: " + v
	}
	return ""
}
