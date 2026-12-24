package cli

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/lsppool"
)

var enableLSPCmd = &cobra.Command{
	Use:   "enable-lsp <language>",
	Short: "Enable a language server in the running daemon without a restart",
	Long: `Turn on a configured language ([lsp.<language>]) in the running plumb daemon,
without restarting it.

  plumb enable-lsp rust     — enable the Rust server now

Editing [lsp.<language>] in the config file also applies live; this command
turns a configured language on without editing the file: the daemon adds it to its effective language set, and its
server attaches lazily on the next file of that language a session opens (no
process is spawned eagerly). It is honest about failure — an unknown language,
or a server binary that is not installed (it names the binary to install).

The change is daemon-lifetime only, like ` + "`plumb log-level`" + `. To make it
permanent, set enabled = true under [lsp.<language>] in the config file
(installing the server is usually enough — an installed, enabled language
activates automatically at startup).`,
	Args: cobra.ExactArgs(1),
	RunE: runEnableLSP,
}

func runEnableLSP(_ *cobra.Command, args []string) error {
	lang := strings.TrimSpace(args[0])
	if lang == "" {
		return errors.New("no language given")
	}
	resp, err := dialDaemonCtrl("enable-lsp " + lang)
	if err != nil {
		return err
	}
	if msg, ok := strings.CutPrefix(resp, "error:"); ok {
		return fmt.Errorf("%s", strings.TrimSpace(msg))
	}
	fmt.Println(resp)
	return nil
}

// languageOverrideErr validates a session_start `language` argument, returning
// nil when it names an ACTIVE language (enabled and installed) and an
// actionable refusal otherwise.
//
// This used to be a silent drop: an override that named an unknown, disabled or
// uninstalled language was discarded and detection's answer kept. The caller
// was told nothing, so an agent on a repo that had misdetected asked for its
// real language, was answered with the wrong one, and had no way to tell the
// override from a language plumb genuinely believed in. Reported from the field
// as "session_start(language=...) — ignored once the workspace is already
// pinned", which was the visible half of this.
//
// The three cases get three remedies because they are three different problems:
// a typo needs the valid keys, a disabled language needs a config edit, and an
// uninstalled server needs an install. lsppool.ActiveStatus already draws the second
// two apart for `plumb config show`, so the wording cannot drift from it.
//
// Validated against the set governing ROOT, not the daemon's global one, so a
// project that enables a language in its own .plumb/config.toml can name it —
// the same set detection and routing use for that workspace. The fourth case
// falls out of that: a language active globally but turned off by this project
// needs its own remedy, because neither a config edit at the global level nor an
// install would change anything.
func (s *connSession) languageOverrideErr(root, name string) error {
	if s.pool == nil {
		return nil // no pool wired (tests / degraded start): nothing to validate against
	}
	if s.pool.HasActiveLanguageIn(root, name) {
		return nil
	}
	if s.pool.HasActiveLanguage(name) {
		return fmt.Errorf("session_start: language %q is active in this daemon but turned off for %s by that project's .plumb/config.toml "+
			"([lsp.%s] enabled = false). Remove that override to use it here, or omit the language argument",
			name, root, name)
	}
	cfg, known := s.store.Current().LSP[name]
	if !known {
		return fmt.Errorf("session_start: language %q has no [lsp.%s] adapter. Known languages: %s",
			name, name, strings.Join(knownLanguageNames(s.store.Current()), ", "))
	}
	// The pool's effective set and the config can disagree: the set is built at
	// pool construction and widened by enable-lsp, so a language enabled or
	// installed SINCE the daemon resolved it is configured-active but not yet
	// pool-active. Reporting lsppool.ActiveStatus here would print the flatly
	// self-contradicting "not active — yes (installed)", and send the caller to
	// edit config that is already correct. The remedy for this case is the live
	// enable that exists precisely for it.
	if lsppool.Active(cfg) {
		return fmt.Errorf("session_start: language %q is enabled and %s is installed, but this daemon has not picked it up "+
			"(its language set was resolved before that became true). Run `plumb enable-lsp %s` to activate it without a restart, then retry",
			name, cfg.Command, name)
	}
	return fmt.Errorf("session_start: language %q is configured but not active — %s. "+
		"Set [lsp.%s] enabled = true and install %s, then retry; "+
		"or omit the language argument to use what detection resolves",
		name, lsppool.ActiveStatus(cfg), name, cfg.Command)
}

// knownLanguageNames lists every configured [lsp.<lang>] key, sorted, for the
// remedy half of an unknown-language refusal. Every key is listed, active or
// not: a caller who named a disabled language needs to see that the key exists
// before the enablement advice makes sense.
func knownLanguageNames(cfg config.Config) []string {
	names := make([]string, 0, len(cfg.LSP))
	for name := range cfg.LSP {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
