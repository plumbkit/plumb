package cli

import (
	"os"

	"github.com/plumbkit/plumb/internal/service"
)

// selfExecutable is os.Executable, a variable so a test can run as a stand-in
// Homebrew keg.
var selfExecutable = os.Executable

// installedPlumbBinary is the path a RECORD of this binary names: an MCP client
// config, a hook command, the doctor comparison against those. It is this
// binary's path, except that a Homebrew keg path is recorded as the formula's
// version-independent one (service.HomebrewStable).
//
// On Linux os.Executable reads /proc/self/exe, which is fully resolved, so
// `plumb setup` run through Homebrew's bin/ shim reports
// <prefix>/Cellar/plumb/<version>/bin/plumb. A client config recording that
// keeps starting the old `plumb serve` after `brew upgrade`, and cannot start
// plumb at all once `brew cleanup` deletes the keg. The stable path follows
// every upgrade.
//
// Use it for a path written somewhere to be run LATER. A record of the running
// process itself (the authority metadata) keeps os.Executable.
func installedPlumbBinary() (string, error) {
	exe, err := selfExecutable()
	if err != nil {
		return "", err
	}
	stable, _ := service.HomebrewStable(exe)
	return stable, nil
}
