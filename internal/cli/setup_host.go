package cli

import (
	"fmt"

	"github.com/plumbkit/plumb/internal/clientsetup"
	"github.com/plumbkit/plumb/internal/render"
)

// setupHost is what `plumb setup` and `plumb skills` need from this binary.
func setupHost() clientsetup.Host {
	return clientsetup.Host{
		Version:              func() string { return Version }, // resolved in another file's init
		Binary:               installedPlumbBinary,
		RecordServiceProfile: ensureServiceProfileForSetup,
		RemoveHooks:          removePlumbHooksFor,
	}
}

// removePlumbHooksFor takes plumb's lifecycle hooks back out of a client whose
// registration has just been removed, returning the report lines for the
// uninstall box. A client with no hooks pack, an unreadable hooks config, or no
// plumb hooks in it contributes nothing: an uninstall reports what it did, and
// a hook that was never there is not news.
func removePlumbHooksFor(client string) []string {
	h, ok := findHooksTarget(client)
	if !ok {
		return nil
	}
	path, err := h.pathFn()
	if err != nil {
		return nil
	}
	plumbBin, _ := installedPlumbBinary() // regenerates a partly-kept hook file; a full removal never uses it
	removed, err := h.removeAt(path, uninstallScope{}, plumbBin)
	if err != nil {
		return []string{fmt.Sprintf("hooks: error: %v", err)}
	}
	if removed == 0 {
		return nil
	}
	return []string{fmt.Sprintf("hooks removed: %d from %s", removed, render.ContractPath(path))}
}
