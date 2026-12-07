package cli

import (
	"errors"
	"fmt"

	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/render"
	"github.com/plumbkit/plumb/internal/service"
)

// serviceProfileCheckName is the doctor row for the account's launch profile.
const serviceProfileCheckName = "service profile"

// checkServiceProfile reports whether the account's launch profile can start a
// daemon: whether one exists, whether its executable is there and runnable, and
// whether it is pinned to one Homebrew version.
//
// The missing case matters most on a fresh install. A package manager's
// post-install step runs sandboxed, with a throwaway HOME (Homebrew on macOS)
// or none it may write (Homebrew on Linux), so it cannot record the profile;
// `plumb setup` does. Until one of them has run, the first cold start refuses,
// and this row is where a user finds out why before an agent does.
//
// It reads the profile and stats its executable, nothing else: doctor is a
// diagnosis and must not write the state it reports on. Legacy mode ignores
// the profile entirely, so the row is omitted there.
func checkServiceProfile() []checkResult {
	if !paths.AuthorityEnabled() {
		return nil
	}
	p, err := service.Load()
	switch {
	case errors.Is(err, service.ErrNoProfile):
		return []checkResult{{
			name:   serviceProfileCheckName,
			ok:     false,
			detail: "none recorded — the daemon cannot cold-start",
			fix:    "run `plumb setup <client>` (it records the profile), or `plumb service install`",
		}}
	case err != nil:
		return []checkResult{{
			name:   serviceProfileCheckName,
			ok:     false,
			detail: err.Error(),
			fix:    "run `plumb service install` to rewrite it",
		}}
	}
	if stable, ok := service.HomebrewStable(p.Executable); ok {
		return []checkResult{{
			name: serviceProfileCheckName,
			ok:   true,
			warn: true,
			detail: fmt.Sprintf("%s names one Homebrew version; launches use %s",
				render.ContractPath(p.Executable), render.ContractPath(stable)),
			fix: "run `plumb service install` to record the version-independent path",
		}}
	}
	if err := checkLaunchExecutable(p.Executable); err != nil {
		return []checkResult{{
			name:   serviceProfileCheckName,
			ok:     false,
			detail: err.Error(),
			fix:    "run `plumb service install` from the plumb you use",
		}}
	}
	return []checkResult{{
		name:   serviceProfileCheckName,
		ok:     true,
		detail: render.ContractPath(p.Executable),
	}}
}
