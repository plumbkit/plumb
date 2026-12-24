package clientsetup

import "github.com/spf13/cobra"

// Host is what this package needs from the plumb binary it is part of.
type Host struct {
	// Version is the running version, recorded in every skill file installed.
	Version func() string
	// Binary is the path a client's config should start plumb from.
	Binary func() (string, error)
	// RecordServiceProfile records this binary as the account's daemon. Every
	// `plumb setup` entry point calls it before anything else: without the
	// profile the next cold start refuses, silently from setup's side, so a test
	// substitutes this to pin that each entry point makes the call.
	RecordServiceProfile func() error
	// RemoveHooks takes plumb's lifecycle hooks back out of the named client and
	// returns the lines to report. Uninstalling removes them; setup never
	// installs them.
	RemoveHooks func(client string) []string
}

// host is set once, by Commands, before any command runs.
var host Host

// Commands returns `plumb setup` and `plumb skills`, wired to h.
func Commands(h Host) []*cobra.Command {
	host = h
	return []*cobra.Command{setupCmd, skillsCmd}
}
