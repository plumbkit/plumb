# CLI Reference

Every `plumb` command, argument, and flag. Run `plumb <command> --help` for the
same information at the terminal.

Plumb has **no global flags**: no flag is inherited by a subcommand. The one
flag on the bare command is `plumb --version` (`-v`), which prints what
[`plumb version`](#plumb-version) prints and is rejected by every subcommand.
Daemon logging is controlled through [configuration](configuration.md)
(`log_level`, `log_format`, `log_file`), the `PLUMB_LOG_*` environment
variables (which [a managed daemon does not see](configuration.md#environment-variables)), and — at runtime — the [`log-level`](#plumb-log-level) command.
Human-readable output is plain text when piped or redirected; `NO_COLOR` drops the
colour in a terminal, and `CLICOLOR_FORCE` keeps it in a pipe.

Many commands resolve the *workspace* by walking up from the given path (or the
current directory) until they find a `.plumb/` marker, a language root marker
(`go.mod`, `pyproject.toml`, …), or a `.git/` directory — the same way the
daemon does. A git repo with no language marker resolves to its git root with
language `none`.

## Command index

| Command | Summary |
|---|---|
| [`plumb`](#plumb-dashboard) | Launch the interactive TUI dashboard |
| [`plumb serve`](#plumb-serve) | Start the MCP server over stdio (the command MCP clients run) |
| [`plumb daemon`](#plumb-daemon) | Run the shared background daemon (usually automatic) |
| [`plumb stop`](#plumb-stop) | Stop the background daemon |
| [`plumb restart`](#plumb-restart) | Restart the daemon (stop + fresh spawn) |
| [`plumb service`](#plumb-service) | Manage the account-wide service: its launch profile (`install` / `show` / `set-*`) |
| [`plumb init`](#plumb-init) | Create a `.plumb/` workspace marker |
| [`plumb setup`](#plumb-setup) | Register plumb as an MCP server for a client |
| [`plumb skills`](#plumb-skills) | Show or sync plumb's embedded skills per client |
| [`plumb hooks`](#plumb-hooks) | Status of the opt-in lifecycle hooks, per client (`install` / `uninstall` write them) |
| [`plumb doctor`](#plumb-doctor) | Run health checks |
| [`plumb config`](#plumb-config) | Inspect resolved configuration |
| [`plumb sessions`](#plumb-sessions) | List active sessions |
| [`plumb namespace`](#plumb-namespace) | Create, renew, release and list namespaces for isolated end-to-end runs |
| [`plumb mail`](#plumb-mail) | Report whether a session has unread agent-to-agent messages |
| [`plumb history`](#plumb-history) | Review the diffs of every file write plumb made |
| [`plumb memory audit`](#plumb-memory-audit) | Report which memories are most likely out of date, from the repository's history (read-only) |
| [`plumb stats`](#plumb-stats) | Show tool-call statistics (alias: `status`) |
| [`plumb stats collisions`](#plumb-stats-collisions) | How often a write was refused because the file changed, and who changed it |
| [`plumb trace`](#plumb-trace) | One session's tool calls in order, what each cost, and the patterns worth fixing |
| [`plumb web`](#plumb-web) | Open the opt-in, loopback-only web UI |
| [`plumb build` / `test` / `lint` / `e2e` / `verify`](#plumb-build--test--lint--e2e--verify) | Run the workspace's configured task command for that slot |
| [`plumb task`](#plumb-task) | Run a task slot by name, including one this project defined |
| [`plumb trust`](#plumb-trust) | Trust the commands and capability requests in this workspace's `.plumb/config.toml` |
| [`plumb diagnostics`](#plumb-diagnostics) | Print LSP diagnostics (alias: `diag`, `diags`) |
| [`plumb log-level`](#plumb-log-level) | Change the running daemon's log level |
| [`plumb enable-lsp`](#plumb-enable-lsp) | Enable a language server in the running daemon without a restart |
| [`plumb debug`](#plumb-debug) | Daemon introspection: memory, heap/stack dumps, LSP state, daemon census |
| [`plumb version`](#plumb-version) | Print version information |

---

## `plumb` (dashboard)

```
plumb
```

Run with no subcommand, `plumb` launches the interactive **TUI dashboard** — a
read-only live monitor of the daemon built with Bubble Tea v2. Sections
(opened with `/`): **Dashboard**, **Sessions**, **Memory**, **Logs**,
**Settings**. The Settings section includes a live theme picker; the active
theme is read from `[ui].theme` in the global config.

In the **Sessions** section, press `r` to rename the selected session and `a`
to refresh; both are also listed in the right panel's footer and the in-app help
overlay (`ctrl+h`). Press `q` or `ctrl+c` to quit. See the
[TUI conventions in CONTRIBUTING.md](contributing.md#tui-conventions-bubble-tea-v2) for navigation details.

**Copying (`c`).** In the log detail and the call-detail popup, `c` copies to
the system clipboard by piping into a platform helper: `pbcopy` on macOS, and on
Linux `wl-copy` under Wayland (`wl-clipboard`) or `xclip`/`xsel` under X11 —
including XWayland, when `DISPLAY` is set but `wl-copy` is not installed. With
no helper available, and on a bare SSH session or TTY, it falls back to an
OSC 52 escape sequence, which needs no binary but depends on the terminal
honouring it. The status line says which happened and never reports a copy it
cannot verify. `plumb doctor` reports the resolved helper under **Dev Tools**.

---

## `plumb serve`

```
plumb serve [--namespace <token>] [--workspace <path>] [--allow-dir <path>]... [--attach-only]
```

Start the MCP server over stdio. **This is the command MCP clients invoke.**
`serve` is a resilient, frame-aware proxy: it dials the daemon's Unix socket —
spawning `plumb daemon` if none is running — and proxies MCP frames between the
client and the socket. On a daemon crash or hang it respawns the daemon and
replays the captured `initialize` handshake, so the client never notices. It
registers no tools and owns no language-server processes itself.

If the running daemon's build version differs from this binary's, `serve`
prints a warning to stderr suggesting `plumb restart` to refresh.

**A daemon an older binary left running is found first.** An upgrade moves where
the daemon lives, but not the daemon already started: it is still serving at the
runtime directory *its* environment resolved. Before deciding to start anything,
`serve` probes each of those legacy locations by dialling its MCP socket, and
resolves the socket, control socket, pid file and version file of that location
**as a set** — reading the version from one directory and dialling another is
what makes a half-migrated process. A daemon that published *this* binary's build
version is **reused**, and the log says `migration pending; run plumb restart`.
One from a different build, or one that published no version at all (which cannot
be confirmed compatible), makes `serve` **fail** and say what to do:

```
plumb: a plumb daemon from a different build is already running at <socket>
(its version: <its build>; this binary is <yours>): this plumb will not start a
second daemon beside it, and it is not migrated on its own — run `plumb restart`
to replace it with this build, or `plumb service install` to record which binary
the account service runs
```

Nothing is started beside it and nothing about it is migrated silently. A socket
*file* nobody accepts on is not a daemon — that is what a crashed daemon leaves
behind, and it does not block a launch. The probe takes no lock and creates no
file: a probe that held the lifetime lock, even for an instant, would make a
concurrent `serve` wait out its whole start deadline and fail.

| Flag | Default | Effect |
|---|---|---|
| `--no-reconnect` | `false` | Disable the reconnecting proxy; fall back to a plain byte copy (legacy behaviour). |
| `--allow-dir <path>` | — | Grant an extra **read-write** root to this connection (repeatable). Additive to the pinned workspace and config `extra_roots`; never replaces them. On a serve with no workspace pinned yet (no `--workspace`/`PLUMB_WORKSPACE`, no `session_start` yet) the grant is **inert** until the first pin, then additive to it — a grant never supplies a workspace. Also read from `PLUMB_ALLOWED_DIRS` (OS-list-separated). Each path is `$VAR`-expanded and made absolute, then canonicalised (symlink-aware) by the daemon. Requires the resilient proxy (the default); ignored under `--no-reconnect`. |
| `--attach-only` | `false` | Dial the running daemon and **never start one**: if nothing is listening, `serve` fails instead of spawning. The resilient proxy's redial takes the same path, so a reconnect cannot start a daemon either. Use it in scripts and test harnesses that must not become the reason a daemon exists. |
| `--multiplexed` | `false` | Apply the **shared-connection rules** from the first call, for a client that runs several conversations over one `serve` but that plumb does not recognise by name (it recognises Claude desktop's `local-agent-mode-` client name). **Mandatory** for such a client: without it, an unstamped `session_start` that relinks the connection takes over the connection's pin, as a one-conversation client is meant to. Also read from `PLUMB_MULTIPLEXED` (`1`, `true`, `yes`, `on`). Not persisted: a `serve` relaunched without it falls back to recognition by client name. It only tightens isolation; see [Configuration → shared-connection rules](configuration.md#shared-connection-rules-plumb-serve---multiplexed). Requires the resilient proxy (the default); ignored under `--no-reconnect`. |
| `--workspace <path>` | — | Pre-pin this connection's **workspace** to `<path>` — for MCP clients that spawn `serve` without controlling its directory and report no roots. Also read from `PLUMB_WORKSPACE`; the flag wins over the env var. Without either, `serve` starts **unattached** and `session_start` pins the workspace. The value is `$VAR`-expanded and made absolute, then validated (symlink-aware) by the daemon. Requires the resilient proxy (the default); ignored under `--no-reconnect`. |

The `--allow-dir` grant is transported to the daemon inside the captured
`initialize` frame's `params._meta` (`dev.plumbkit/allow-dirs`), so it rides the
handshake replay automatically — a reconnected daemon re-applies it with no
separate message. The grant is per-connection: it never leaks into another
client's session, and it survives a workspace re-pin.

`--attach-only` exists for callers that must not start anything. Ordinarily a
`serve` that finds no daemon starts one — the installed binary the service
profile records (`plumb service show`) — but a scripted client, a harness or a
diagnostic wants to know whether a daemon is *already* there. With the flag,
`serve` dials, waits only while a daemon is demonstrably starting or running,
and exits non-zero otherwise.

`serve` also transports an explicit workspace pre-pin the same way
(`dev.plumbkit/workspace`) for clients that report no MCP roots (e.g. Claude
Desktop): `--workspace`/`PLUMB_WORKSPACE`, when given. There is deliberately no
serve-cwd fallback — the proxy's working directory is wherever the MCP client's
launcher happened to run it, so it is not treated as a declaration of intent. A
`serve` started with neither starts **unattached**: no workspace, no pin, and
relative-path calls fail closed until the caller pins with
`session_start({"workspace": …})`. The pre-pin is validated against project
markers, never overrides an explicit choice, and is never persisted as the
sticky pin.

---

## `plumb daemon`

```
plumb daemon
```

Run the shared background daemon. **Usually started automatically by
`serve`** — you rarely run this by hand. The daemon owns the language-server
subprocesses (one per `(root, language)` — a single workspace root may host
several, e.g. `gopls` + an HTML server), the per-connection MCP sessions, the
stats database, and the topology pool.

It takes two exclusive `flock`s, in this order, for its lifetime: the
**account authority** (`<account data dir>/daemon.authority.lock`, outside the
removable runtime directory) and then the **runtime lifetime lock**
(`plumb.daemon.lock`). A second `plumb daemon` invocation sees either held and
exits immediately, enforcing the one-daemon-per-account invariant. Managed
launches — `plumb serve`, `plumb restart` and `plumb web` — take both
*before* starting a child and hand them over on fds 3 and 4, so the locks are
held from the moment the daemon exists; a launcher that finds either held waits
and re-dials instead of starting a second candidate. A direct `plumb daemon`
attempts the locks itself and exits if another daemon holds them.

No flags.

---

## `plumb stop`

```
plumb stop [--force]
```

Stop the background daemon. The daemon is located in three stages: PID file →
`lsof` on the socket → `pgrep -f "plumb daemon"`. The `pgrep` fallback covers
binary upgrades that changed the socket/PID path. It keeps only a daemon that
holds a file under this environment's own runtime directory, so a stop in an
isolated tree never reaches another account's or a test harness's daemon. It
fails closed, and is inert on a host without `lsof`.

| Flag | Default | Effect |
|---|---|---|
| `--force` | `false` | Stop without asking for confirmation. |

Use `plumb stop` (or `plumb restart`) after rebuilding the binary so the next
`serve` starts a daemon running your new code.

---

## `plumb restart`

```
plumb restart [--force]
```

Stop the running daemon and bring a fresh one straight back up — the resilient
proxy reconnects active clients. Use it after rebuilding so new code activates
without manually stopping and waiting for the next `serve`. It is also how a
daemon left behind by an older binary is **migrated**: `serve` reuses a
compatible one and refuses an incompatible one, and `restart` is the command that
replaces either with this build.

It stops by **authority or pid identity, never by a process scan**: the pid the
holder of the account authority published, the pid file of the runtime directory
in use and of every legacy one, and the process owning any of their sockets. A
process that merely *looks* like a plumb daemon is left alone — a stray daemon
surviving a restart is visible and recoverable, and killing somebody else's is
neither.

The successor starts only after the old daemon's **exit** and the **release of
every lock** are both confirmed, within the 30 s launcher deadline; if either
cannot be confirmed, `restart` fails closed and starts nothing. There is no
two-daemon window, `restart` included. The new daemon inherits the account
authority, the runtime lifetime lock and the lifetime lock of every known legacy
runtime location, so an old client's reconnect cannot win one and start a legacy
successor in the gap.

| Flag | Default | Effect |
|---|---|---|
| `--force` | `false` | Skip the confirmation prompt. |

---

## `plumb service`

```
plumb service install
plumb service show
plumb service set-executable <path>
plumb service set-path <path>
plumb service set-xdg [--config-home <dir>] [--data-home <dir>] [--state-home <dir>] [--cache-home <dir>] [--runtime-dir <dir>]
plumb service env show | set NAME=VALUE | set NAME | unset NAME | refresh
```

Manage the account-wide service's **launch profile**
(`<account data dir>/service.toml`) — the record of which binary is *the*
daemon, the PATH its language servers inherit, and the global directories it
serves from, and the environment a launched daemon is given. The profile is what
a **managed launch** obeys — `plumb serve`, `plumb restart` and `plumb web`, the
three commands that start a daemon — so that no client's `HOME`, `XDG_*` or `PATH` can decide
what runs or where it keeps its files. `plumb service install` does not start
anything: it only writes the profile.

| Subcommand | Effect |
|---|---|
| `install` | Write the profile, or update the executable in an existing one. **Starts nothing** — run from the binary that should be the service. `plumb setup` runs it too; a package manager cannot (Homebrew sandboxes a formula's post-install step away from your home). **Idempotent, and it never resets your settings**: an existing profile keeps its directories, PATH and adopted XDG overrides, and only the recorded executable changes. |
| `show` | Print the profile path and its contents. |
| `set-executable <path>` | Point the service at another installed binary (an absolute path to a runnable file). |
| `set-path <path>` | Replace the PATH the daemon and its children inherit. |
| `set-xdg` | Adopt an XDG base directory explicitly, or drop one by passing an empty value. The service's directories for the roles that base governs follow it. |
| `env show` | Print the variables recorded in `[service.env]` — literals, captured values, and names that were not set when captured. |
| `env set NAME=VALUE` | Record a literal value for the daemon's children. |
| `env set NAME` | Record `NAME` from **this shell**: its value is captured now and frozen until `env refresh`. |
| `env unset NAME` | Stop passing `NAME` to the service. |
| `env refresh` | Re-capture every variable recorded from a shell (after a proxy or certificate path moves). Literals are left alone. |

`install` records the account's standard directories by default (macOS:
`~/Library/Application Support/plumb`, `~/Library/Logs/plumb` and
`~/Library/Caches/plumb`; Linux: `~/.config/plumb`, `~/.local/share/plumb`,
`~/.local/state/plumb` and `~/.cache/plumb`). If the environment it runs in sets
an XDG base that already holds a plumb directory of its own, that base is
**adopted** and printed, so a real XDG setup keeps its configuration instead of
being silently abandoned. A base that holds no plumb state — a session
manager's throwaway temp directory — is never adopted.

The daemon's children — git, the language servers, `run_task` commands — get
the profile's `[service.env]` on top of that clean environment. The first
`install` seeds it from the installing shell with the proxy (`http_proxy`,
`https_proxy`, `no_proxy`, `all_proxy`, both cases), CA (`SSL_CERT_FILE`,
`SSL_CERT_DIR`, `CURL_CA_BUNDLE`, `REQUESTS_CA_BUNDLE`, `NODE_EXTRA_CA_CERTS`),
agent (`SSH_AUTH_SOCK`, `GIT_SSH_COMMAND`) and Go module (`GOPRIVATE`,
`GONOSUMDB`, `GOPROXY`) variables; see
[the service environment](configuration.md#the-service-environment-serviceenv).
`HOME`, `USER`, `LOGNAME`, `PATH`, `XDG_*`, `PLUMB_*`, `TSM_ORIG_*`, `GIT_DIR` and
`GIT_WORK_TREE` can never be recorded there. Run `plumb restart` for a change to reach the daemon.

A launch with **no profile refuses**: `plumb serve` fails with the
`plumb service install` instruction rather than guessing an executable, a PATH
or a directory, and `plumb doctor` reports the missing profile. With
`[daemon] account_authority = false` the profile is ignored.

**Homebrew.** The profile records a version-independent path: the `bin/` shim
where the binary reports the path it was run by (macOS), and
`$(brew --prefix)/opt/plumb/bin/plumb` where it reports its versioned keg
(Linux, where the running binary's path is always resolved). A profile that
names a keg, such as `…/Cellar/plumb/0.30.0/bin/plumb`, is launched as the
formula's *current* version (the keg the formula's `opt` link points at, and
only one of the same formula under the same prefix), so an upgrade never
leaves the service on the old version or, after `brew cleanup`, on none;
`plumb doctor` flags such a profile and `plumb service install` rewrites it.
`plumb setup` and `plumb hooks install` record the same version-independent
path in client configs and hook commands.
The same mapping applies to a keg path set with `set-executable`, so pin a
version with a binary outside the Cellar. After `brew upgrade`, `plumb restart`
moves the running daemon to the new version.

---

## `plumb init`

```
plumb init [directory] [--discover]
```

Create a `.plumb/` workspace marker in the current directory (or `directory` if
given) and seed `.plumb/context.md` from a template. If `.plumb/` already
exists, the command reports its location and does nothing else.

| Argument | Description |
|---|---|
| `directory` | Optional. Directory to initialise. Defaults to the current directory. (Max 1.) |

| Flag | Default | Effect |
|---|---|---|
| `--discover` | `false` | Auto-detect project structure (languages, build systems, entry points, test layout) and seed `context.md` from the discovery instead of the blank template. |

`.plumb/` also holds the `memories/` store and — when `[topology]` is enabled —
`topology.db`. Commit it to share project context with your team, or add it to
`.gitignore` to keep it local.

---

## `plumb setup`

```
plumb setup <client> [flags]
plumb setup --all
plumb setup
```

Register the current `plumb` binary as a stdio MCP server in a client's config.
Setup helpers preserve any existing MCP servers (and any extra keys on an existing
plumb entry, such as Codex's per-tool approval tables) and back up the config
before modifying it. Registration is **config-only** — it never installs skill
files; those come from [`plumb skills sync`](#plumb-skills), and a named
registration prints a hint when it notices the client's skills missing or stale.
Subcommand descriptions are one short line each — "Register plumb in <Client>" —
with the detail living in the tables below.

Bare `plumb setup` (no client, no flag) opens an **interactive client picker**
on a terminal: one row per client, pre-classified from the filesystem, with
the registered ones arriving checked. `space` toggles the row under the
cursor — unchecking a registered client flips it to an explicit uninstall,
shown in the warn colour, and pressing `space` again backs out, so the
destructive direction is never a default; `a` marks every unregistered client
for registration without ever creating an uninstall; `enter` applies the
selection — registrations go through the `--all` engine (a re-register also
repoints at the current binary), removals through the `--uninstall` writers —
and reports the outcomes in one grouped status table; `q` quits without
changing anything. Without a terminal, bare `plumb setup` prints help.

| Subcommand | Config target |
|---|---|
| `plumb setup claude-desktop` | Claude Desktop's platform-specific JSON config (macOS: `~/Library/Application Support/Claude/claude_desktop_config.json`); also heuristically repoints any sibling `Claude*/claude_desktop_config.json` profile that already exists (e.g. `Claude-Personal`) |
| `plumb setup claude-code` | `~/.claude.json` (user scope) + `~/.claude/skills/` (skills via `plumb skills sync`) |
| `plumb setup claude-code --project` | `.mcp.json` in the current directory (project scope) + `~/.claude/skills/` (skills via `plumb skills sync`) |
| `plumb setup codex` | `$CODEX_HOME/config.toml` (or `~/.codex/config.toml`) + `$CODEX_HOME/skills/` (skills via `plumb skills sync`); writes `omit_tools_from = ["direct"]` so Codex defers Plumb schemas from its initial model surface while retaining the full MCP catalogue |
| `plumb setup codex --lean` | Same, plus an `enabled_tools` allowlist pinning plumb's lean tool set |
| `plumb setup gemini` | `~/.gemini/settings.json` |
| `plumb setup gemini --lean` | Same, plus an `includeTools` allowlist pinning plumb's lean tool set |
| `plumb setup cursor` | `~/.cursor/mcp.json` (shared by the editor and the `cursor-agent` CLI) |
| `plumb setup augment` | `~/.augment/settings.json` (the `auggie` CLI) |
| `plumb setup qwen` | `~/.qwen/settings.json` + `~/.qwen/skills/` (skills via `plumb skills sync`) |
| `plumb setup junie` | `~/.junie/mcp/mcp.json` (`mcpServers` key) + `~/.junie/skills/` (skills via `plumb skills sync`) |
| `plumb setup kimi-code` | `$KIMI_CODE_HOME/mcp.json` (or `~/.kimi-code/mcp.json`; `mcpServers` key — the legacy Kimi Desktop reads the same file; Kimi Work does NOT, register it with `kimi-work`) + `$KIMI_CODE_HOME/skills/` (skills via `plumb skills sync`) |
| `plumb setup kimi-code --lean` | Same, plus an `enabledTools` allowlist pinning plumb's lean tool set |
| `plumb setup kimi-work` | The Kimi Work desktop app's bundled kernel config: `~/Library/Application Support/kimi-desktop/daimon-share/daimon/runtime/kimi-code/home/mcp.json` on macOS (`mcpServers` key; `KIMI_WORK_HOME` overrides the kernel home, and is the only route on other platforms — the app's data layout there is unverified). The app does not read `~/.kimi-code/mcp.json`, so the `kimi-code` registration does not cover it. No `--lean` (`enabledTools` is unverified against the app); skills need no separate channel — the app's kernel reads the CLI's `~/.kimi-code/skills`, which `plumb skills sync kimi-code` already populates |
| `plumb setup antigravity` | `~/.gemini/antigravity-cli/mcp/plumb.json` (a standalone `{command, args}` entry — Antigravity's per-server config format; the legacy flat `mcp_config.json` layer under `~/.gemini` is no longer written or managed) |
| `plumb setup antigravity-desktop` | `~/.gemini/antigravity/mcp/plumb.json` (same standalone `{command, args}` entry) |
| `plumb setup opencode` | `~/.config/opencode/opencode.json` (`mcp` key; `type:"local"`, command array) |
| `plumb setup crush` | `~/.config/crush/crush.json` (`mcp` key; `type:"stdio"`) |
| `plumb setup goose` | `~/.config/goose/config.yaml` (`extensions` key; YAML) |
| `plumb setup hermes` | `~/.hermes/config.yaml` (`mcp_servers` key; YAML) |
| `plumb setup zcode` | `~/.zcode/cli/config.json` (nested `mcp.servers` key; strict server schema — `command` must be a plain string, unknown keys are dropped) + `~/.zcode/skills/` (skills via `plumb skills sync`) |
| `plumb setup dsh` | DeepSeek Harness's home-level user patch layer (`$DSH_HOME/cordis.patch.yml`, or `~/.dsh/cordis.patch.yml`) — a YAML patch row for the in-box `@deepseek-ai/dsh-mcp-client` plugin. The home layer applies to **every** dsh profile (web, headless, custom), so one registration covers all of them; the bridged tools appear as `mcp__plumb__*`. |
| `plumb setup omp` | omp's user agent directory: `~/.omp/agent/mcp.json` (the `mcpServers` shape with `"type": "stdio"`) + `~/.omp/agent/skills/` (skills via `plumb skills sync`). The directory follows omp's own precedence: a named profile (`OMP_PROFILE`, else `PI_PROFILE`) uses `~/.omp/profiles/<name>/agent`, `PI_CODING_AGENT_DIR` replaces the default profile's directory, and `PI_CONFIG_DIR` renames `.omp`. A repoint keeps the entry's other keys, such as a raised `timeout`. Run `/mcp reload` in a running omp to pick the change up. |
All clients funnel through one format-agnostic merge (`mergeServerEntry`)
backed by JSON, TOML, or YAML serialisers; config locations are resolved via
OS/user-home helpers — no hardcoded paths. (Aider is intentionally absent — it
has no native MCP **client**, only third-party servers that wrap it.) ZCode
keeps the same merge contract but cannot use the shared helper — its server
map sits one level deeper, under `mcp.servers` (`internal/clientsetup/zcode.go`).

| Flag | Applies to | Effect |
|---|---|---|
| `--project` | `claude-code` | Write to `.mcp.json` in the current directory (project-scoped) instead of the user-level config. |
| `--lean` | `kimi-code`, `codex`, `gemini` | Also write a **client-side tool allowlist** on the plumb entry, pinning the 22 tools of plumb's lean set (`tools.LeanToolNames()`, its only source) so the client loads those schemas instead of all 63 (59 of them are listed by default). Each client has its own key, and none supports globbing — the value is always exact tool names: `enabledTools` for Kimi Code, `enabled_tools` for Codex (a TOML array on `[mcp_servers.plumb]`), `includeTools` for Gemini CLI (whose sibling `excludeTools` wins wherever both are present; plumb never touches the deprecated global `tools.allowed`/`tools.exclude` settings). The saving has to be taken client-side because none of these clients carries a verified deferred-discovery capability: plumb's own `[tools] profile = "lean"` would remove capability rather than schemas, where a filtered-out tool in the client's own config is the user's explicit choice. The list is a **snapshot**: re-run `plumb setup <client> --lean` after upgrading plumb to refresh it. Re-running with `--lean` **replaces** a hand-edited list with plumb's; the bulk `plumb setup --all` sweep carries no `--lean` state and therefore **preserves** whatever key is on disk, so a routine binary repoint never widens a surface you narrowed. A later **bare** named re-register differs by client: `plumb setup codex`/`plumb setup gemini` **clear** the key (the flag state on the command line is authoritative) and say so in their output, while `plumb setup kimi-code` **preserves** it — Kimi shipped first with no clearing path, so delete the key from `mcp.json` by hand to go back to its full surface. Because a bare re-register clears, `plumb doctor`'s repoint fix keeps `--lean` on the command it suggests whenever that client's config carries an allowlist today — following doctor's advice about a moved binary never widens a surface you narrowed. |
| | | `plumb doctor` grades all three the same way, one parameterised check per client. It mentions the flag when a client registers plumb without an allowlist (informational — a full surface is a valid default), stays silent when the allowlist equals today's lean set, and otherwise grades the key's *content* rather than its shape: a list naming no tool plumb registers earns a warning with a fix (it leaves the client with no plumb tools at all, however well-formed the file), an aged snapshot of the lean set earns an informational drift hint naming what is missing or no longer registered, and a value that cannot be an allowlist at all — `[]`, `null`, or a non-list — earns a warning worded for that specific shape, since only `[]` definitely means "no tools" (`null` most likely reads as no allowlist at all, and a wrong-typed value is one plumb cannot predict the client's handling of). |
| `--all` | `plumb setup` | The single bulk flag: **repoint** every already-registered client at the current `plumb` binary (the repair after the binary moves or is rebuilt elsewhere — pairs with `plumb doctor`'s registered-binary check), and **register** plumb in installed clients that don't have it yet — any client whose config file already exists but has no plumb entry. Clients with no config file at all are left untouched (plumb can't tell an absent config from an uninstalled client — use the client's named subcommand to create one), with six exceptions: Junie is detected via its home dir (`~/.junie`), Kimi Code via its data dir (`$KIMI_CODE_HOME`, or `~/.kimi-code`), Kimi Work via its bundled kernel home (`$KIMI_WORK_HOME`, or the app's data dir on macOS), ZCode via its home dir (`~/.zcode`), DeepSeek Harness via its home dir (`$DSH_HOME`, or `~/.dsh`), and omp via its agent directory (`~/.omp/agent`, or wherever its profile and env overrides put it), because their MCP configs (`mcp.json`, the home `cordis.patch.yml`) only exist once an entry is configured, so `--all` creates them fresh. Triggers the bulk run on its own, so `plumb setup --all` is the one-shot first-time setup for every client already present on the machine — and the repair sweep afterwards. A client plumb cannot read or write is reported `error` in the table like any other status, against its own config path; the reason prints in a counted block **below** the table (after the summary line), because a parser message naming the file, the line and the syntax it choked on is far wider than any config path and stretched the Config column past the terminal width when it was inlined. Home directories inside those messages are contracted to `~` to match the table, and the summary line stops short of vouching for every installed client whenever any error is reported. |
| `--repair`, `--install-missing` | `plumb setup` | Deprecated hidden aliases of `--all`: both still parse and print a deprecation warning, then run the full `--all` sweep. `--repair` used to be the repoint-only sweep and `--install-missing` the only register-missing path; `--all` now does both, so neither old spelling has a behaviour of its own. |
| `--uninstall` | every `<client>` subcommand | Reverse the registration: back the config up, then remove plumb's entry — **only plumb's**; sibling MCP servers survive, and repeating the call on a client plumb is not registered in is a no-op. It also removes that client's lifecycle hooks (`plumb hooks uninstall`'s writer, so only plumb's own handlers go and the user's survive), and for a skill-capable client the skill directories plumb's sync installed — but only those still carrying plumb's provenance marker or exactly matching the embedded content, so a skill the user rewrote survives and is reported as left in place; each removed skill directory is backed up to a sibling `<name>.<timestamp>.bak` directory first. `plumb setup claude-code --project --uninstall` touches only the project's `.mcp.json`, never the user-level config or the user-scoped skills, which live in the user scope. |

---

## `plumb hooks`

```
plumb hooks                      # read-only status, per client, per hook
plumb hooks install [client]     # install or refresh, context-hint handlers included
plumb hooks install [client] --no-context       # leave the context-hint handlers out
plumb hooks install claude-code --lane          # also add the lane guard (opt-in)
plumb hooks uninstall [client]   # remove plumb's handlers, and only those
plumb hooks uninstall [client] --only context   # remove just the context-hint handlers
plumb hooks uninstall [client] --only lane      # remove just the lane guard
plumb hooks uptake [--since 168h] [--json]       # are context hints configured, trusted, invoked, consumed; holdout outcomes and verdict
```

**Lane guard.** `install --lane` (Claude Code only) adds a second PreToolUse
group, matched to `Bash|Read|Grep|Glob|Edit|MultiEdit|Write`, that steers a
native call plumb covers back to plumb: a file read, an edit or write inside the
project, a grep or find, a scoped `go test` or a whole-module `go build`, a
read-only git command the git tool accepts. A call it would hint at a plumb
call that refuses or drops part of it (an env assignment before `go` or `git`,
`-count`, `grep -w`/`-l`, a Grep with context or multiline) is left alone. An
agent's first such call is allowed with a note naming the plumb call; a later
one is refused with that call in the reason, and an identical retry of any of
its last 16 refused calls goes through, interleaved or in parallel, so a call
plumb cannot really serve costs one retry, never a dead end. A command carrying a
`plumb-lane:` comment marker is exempt. Anything it cannot classify, a path
outside the project, or any failure of its own allows the call. It runs
entirely in the hook process (no daemon round trip) and keeps one small state
file per agent, a subagent getting its own nudge, under the user cache
directory; a call with no session identity is only ever nudged. `PLUMB_LANE_HOOK=off`
disables it; `uninstall --only lane` removes it and leaves the identity stamp
beside it.

**Context hints.** `install` adds two advisory hint handlers, UserPromptSubmit
and SubagentStart, for Claude Code, for Codex (which asks you to trust them in
`/hooks` before they run) and for omp, unless given `--no-context`; with hints on (the
default, `[context] hints = true`, overridden by `PLUMB_CONTEXT_HINTS`) the
client's SessionStart handler also appends a hint after the linkage sentence.
`--no-context` does not remove handlers already installed, and a later plain
`install` keeps them current. The old `--context` flag is still accepted and
deprecated. A hint names code (selectors and locations, never source) when a
prompt names files or symbols explicitly, after a resume or compaction, and when
a subagent starts; it is capped at 1 KiB a turn and 8 KiB per agent, and never
counts as reading a file. A user turn that carries only client-generated text —
a background task's `<task-notification>`, a `<system-reminder>`, each a closed
block starting its own line — is not a prompt: it gets no hint and is recorded
as `noop:non-human-turn`, and selectors are lifted only from what a person
wrote. A tag written inline or left open is the person's own text. `hooks uninstall --only context`
removes the two hint-only handlers. `plumb hooks
uptake` reports configured (handlers on disk), trusted (Codex's own approval
record), invoked (the daemon's bounded hint ledger, by outcome and reason) and
consumed (a later plumb call by the same agent named what the hint named: a
proxy, and hints with no attributable later call are reported as unattributed;
a hint that named nothing, such as the rule a starting subagent is told, is
counted as rule only). A call is the agent's when it carries the agent's
identity, or when it is an unstamped call on a connection only that agent and
its own subagents declared through `session_start` and stamped, which covers
Codex and Claude Code sessions with or without subagents. A subagent's stamped
call is only ever its own. An agent that never identifies itself on such a
connection leaves no trace, so its calls count as the declaring agent's, and a
subagent's unstamped call counts as its parent's. The ledger keeps an emitted
or withheld hint 30 days and every other row 7 days, and its per-workspace caps
evict other rows before those, so over a window longer than 7 days the report's
other counts cover only the last 7 days and it says so. With
`[context] holdout_percent` set, a `holdout:` line runs the same proxy over the
hints held-out sessions were never sent: how often an agent named that code
untold, which is what the consumed count has to beat.

The report then compares the two arms on how their sessions went, and ends on a
verdict. A session's calls are the ones attributed to it as above (its
subagents' stamped calls included), from the start of the `--since` window, and
the arms are the sessions whose hints were sent (hint) or composed and
withheld (holdout); a session in both, because `holdout_percent` changed
mid-window, is left out and counted. Three measures:

- **reads before first edit**: read-type calls (`read_file`,
  `read_multiple_files`, `read_symbol`, `search_in_files`, `find_files`,
  `file_outline`, `workspace_search`, `topology_search`, `context_for_task`,
  `find_references`, `get_definition`, `explain_symbol`, `topology_explore`)
  before the session's first successful edit, as a median over the sessions
  that made one. `context_for_task` counts like any read: a hint that swaps four
  reads for one saved three;
- **failed edits per attempt**: edit-type calls (`edit_file`, `write_file`,
  `find_replace`, `transaction_apply`, `replace_symbol_body`,
  `insert_before_symbol`, `insert_after_symbol`, `rename_symbol`, `move_symbol`,
  `safe_delete_symbol`) that errored, over those that errored or really edited,
  pooled over every measured session;
- **time to first edit**: the median time from the session's first call to that
  edit.

A successful edit is an edit-type call that succeeded and was not a preview:
`find_replace` and the symbol-edit tools default `dry_run` to true, so a call
to one that did not say `dry_run: false` changed nothing and counts as
neither an edit nor an attempt (an error counts as an attempt either way).
Sessions with no attributable call are not measured, and the report says how
many of each arm were.

The verdict applies this rule mechanically, with no judgement in the output:

- **not enough data (n<20 per arm)** unless each arm has at least 20 sessions
  with a successful edit and at least 20 emitted hints had an attributable call
  to judge by;
- otherwise **drop the hint path (rule: follow-through <20% and no outcome
  gain)** when fewer than 20% of those hints were followed (consumed, over
  consumed plus not consumed, pooled over hosts; exactly 20% is not under it)
  and the hint arm was strictly better on fewer than 2 of the 3 measures (a
  tie is no gain);
- otherwise **keep hints**.

The thresholds are constants in `internal/contexthints`, not configuration. The
comparison has no significance test: it is the owner's rule, applied as written,
so a difference of one read counts as a gain once there are 20 sessions per arm.
Known limits, the same in both arms, so they blur a difference rather than
favour an arm: a session's measures start at the window's start, not at its
first hint, so an edit made before any hint counts; the failure rate is pooled
over attempts, so a session with thousands of attempts outweighs many small
ones; and a failed preview is an attempt while a successful one is not. Calls an
agent makes through its client's own tools leave no row and are not counted.
`--json` carries the same figures as `measures` and `decision`.

Lifecycle hooks are the one place plumb can reach an agent between tool calls:
at the start of a session, and at the end of a turn. Bare `plumb hooks` is
**read-only** — a per-client, per-hook table showing `installed`, `missing`, or
`stale` (present, but written by a different binary path or an older entry
shape), with `unregistered` for a client whose config does not register plumb.
The two writers are `install` and `uninstall`; with no client argument each
sweeps every client, and `install` skips an unregistered one with the
`plumb setup <client>` fix rather than writing hooks for a plumb the client
cannot reach.

| Client | Config | Hooks installed |
|---|---|---|
| `claude-code` | `~/.claude/settings.json` (hooks live here, not in `~/.claude.json`, which is where the MCP registration goes) | `SessionStart` (timeout 5s), `Stop` (`async` + `asyncRewake`, timeout 3630s by default — the wake ceiling plus slack) and `PreToolUse` (matcher `mcp__plumb__.*`, timeout 5s) |
| `codex` | `$CODEX_HOME/hooks.json`, or `~/.codex/hooks.json` | `SessionStart` and `Stop`, both `command` handlers with a 5s timeout |
| `qwen` | `~/.qwen/settings.json` (the same file as the MCP registration; plumb edits only its own handlers) | `SessionStart` (timeout 5s), `Stop` (synchronous watcher, timeout 3630000 by default — the wake ceiling plus slack, written in Qwen's millisecond notation) and `PreToolUse` (matcher `mcp__plumb__.*`, timeout 5s) |
| `omp` | `<agent dir>/extensions/plumb.ts` (`~/.omp/agent/extensions/plumb.ts` by default; the agent directory resolves as for `plumb setup omp`) | One generated extension module carrying `SessionStart` and `Stop`; each handler pipes one JSON document to `plumb hooks run-omp` with a 5s timeout |

Every client gets the `SessionStart`/`Stop` pair. The hooks are user-scoped,
so they fire for every session on the machine; `SessionStart` prints nothing for
a session that starts outside a `.plumb` workspace, a git repository and a
project with a language root marker (`go.mod`, `pyproject.toml`, `Cargo.toml`,
`*.xcodeproj`, …). Weak markers such as `package.json` or `requirements.txt`
alone do not count.
**`SessionStart`** states the client's own conversation ID as a fact, so the agent's first `session_start`
can pass it as `session_id` — the linkage that lets `plumb mail`, `leave_note`
and the wake path address that exact session rather than guessing from a
shared directory. **`Stop`** reports unread peer mail as a turn ends. Claude
Code's `SessionStart` does one more thing when its `source` is `clear` (the
conversation was begun by `/clear`, which keeps the `plumb serve` connection and
starts a new conversation id): it sends `conversation-cleared <new session id>`
to the daemon's control socket, so the connection can hand its identity, name
and mail to the new conversation instead of treating it as a second one sharing
the connection. The notification is best effort and fails open: it has a one
second budget, an absent or older daemon is ignored, and the hook's stdout is
still only the linkage sentence. The daemon keeps it as a one-shot marker for
24 hours (the hook fires when `/clear` is typed, not when the next prompt is
sent), consumed by that conversation's first call, and only when the linked
conversation is the only one on the connection. Without it (the hook not
installed, a daemon restart in between, or other conversations on the
connection) the new conversation simply gets an identity of its own. Codex's
`SessionStart` sends the same notification for `source: "clear"` (Codex 0.161.0
also reports `startup`, `resume`, `compact` and `fork`, none of which announce),
with the same budget and an unchanged JSON stdout. Codex calls carry no
identity stamp, so its next `session_start` relinks the connection by itself;
the marker records that the old conversation ended. Qwen Code's `SessionStart`
sends the same notification for `source: "clear"`, and its calls carry the
identity stamp, so the handover behaves as Claude Code's. Claude Code and Qwen
Code get a third hook:

- **`PreToolUse` stamps identity.** Claude Code runs every subagent over the
  parent's one `plumb serve`, and its transport carries no per-agent identity,
  so the daemon could not tell a subagent's call from its parent's — and, once
  two agents had declared themselves, refused every write from both as
  unattributable. The hook closes that: on every `mcp__plumb__*` call it adds
  one top-level argument, `plumb_agent`, holding the conversation id (main
  thread) or `<conversation>/<agent_id>` (subagent), and on `session_start` it
  also sets `session_id` to the same value, so no agent has to remember one.
  The daemon lifts the key out before validation; no tool ever sees it. For a
  client that forwards only declared arguments (Claude desktop's connector)
  the daemon declares `plumb_agent` in every tool's schema so the stamp gets
  through. The hook asks the running daemon what it accepts (over the control
  socket, one `identity-keys` dial that also reports the version, cached for
  ten minutes under `PLUMB_WAKE_DIR`): its version, and whether its
  `identity-keys` answer lists `plumb_agent`. A daemon that does
  not list it gets the older key `dev.plumbkit/logical-agent` instead, which
  Claude desktop's connector strips, and bare `plumb hooks` says so. One
  older than 0.19.1 would reject either as an unknown parameter, so against it
  the hook stamps nothing and bare `plumb hooks` says that too. `PLUMB_IDENTITY_HOOK=off` disables it. It never blocks
  a call: normally the worst case is an unstamped call, which is what the
  client sent anyway. The cached answer belongs to one daemon instance (its
  PID file and control socket), so a daemon restarted or replaced is asked
  again; when the daemon cannot be asked at that moment (a machine at full CPU
  can starve its control socket) the hook stamps from the cached answer for the
  same instance rather than send the call unstamped, and never from another
  instance's. A plumb call the hook does leave unstamped leaves one line on
  stderr (`plumb identity hook: left the call unstamped: tool_name=… tool_use_id=…
  reason=…`), which Claude Code shows only in its debug output. A plugin-scoped registration (`mcp__plugin_<p>_plumb__*`) is
  not matched. Codex is not covered: its `updatedInput` requires
  `permissionDecision: "allow"`, a permission side-effect plumb will not take
  silently. Qwen Code is covered: a deferred `tool_call` invocation is
  re-dispatched under the underlying tool's name and arguments before hooks
  fire, and its `updatedInput` carries no permission side-effect (verified
  against Qwen Code 0.28.0). **After upgrading, re-run `plumb hooks install claude-code`** — an
  older install has only the first two hooks, and the table shows the third as
  `missing` until it does, with a note beneath saying what that costs: nothing
  stamps a per-agent identity, so agents sharing one connection share one
  session and their writes are refused.

What `plumb hooks install claude-code` writes, in full:

```json
{
  "hooks": {
    "SessionStart": [{ "hooks": [{ "type": "command", "command": "\"/opt/homebrew/bin/plumb\" hooks run-claude", "timeout": 5 }] }],
    "Stop":         [{ "hooks": [{ "type": "command", "command": "\"/opt/homebrew/bin/plumb\" hooks run-claude", "timeout": 3630, "async": true, "asyncRewake": true }] }],
    "PreToolUse":   [{ "matcher": "mcp__plumb__.*", "hooks": [{ "type": "command", "command": "\"/opt/homebrew/bin/plumb\" hooks run-claude", "timeout": 5 }] }]
  }
}
```

What `Stop` can do differs by client, and the difference is not cosmetic:

- **Claude Code wakes.** The handler installs as a background watcher (`async` +
  `asyncRewake`), which is the pair that lets a hook reach a session with **no
  turn in flight**. It probes the daemon every `PLUMB_WAKE_INTERVAL` seconds
  (default 7, never longer than the base window) and exits 2 with one line on
  stderr the moment mail is waiting — that pair is the wake payload.

  **How long it watches depends on whether anyone could write to it.** The
  deadline starts one *base* window out and slides forward by another base window
  on every poll that sees another live session on the same workspace, capped at
  the *peer* ceiling:

  | Setting | Env override | Default | Meaning |
  |---|---|---|---|
  | `[collab] wake_window_seconds` | `PLUMB_WAKE_WINDOW` | 300 | base window; what a session with no peer costs |
  | `[collab] wake_peer_window_seconds` | `PLUMB_WAKE_PEER_WINDOW` | 3600 | ceiling while a live peer shares the workspace; `0` disables the extension |

  Nobody outside the workspace can write to that mailbox uninvited, so a solo
  session keeps the short window — and the one resident watcher process it costs
  — exactly as before. A session with a peer stays reachable for up to an hour,
  which is the case the mechanism exists for: mail landing six minutes into an
  idle stretch used to wake nothing until that session's next turn ended, and for
  an idle agent that may be never. A watcher whose peer goes away exits within
  one base window of the last sighting, and a session whose probe never resolves
  never extends at all.

  The hour is measured from the turn end that ARMED the watcher, not from the
  last turn: while one watcher holds a session's lock, later turn ends arm
  nothing (that is the one-watcher-per-session guarantee). A session that goes
  quiet late in a watcher's hour therefore has the remainder of that hour, not a
  fresh one — the same shape the fixed window always had, at a longer scale.

  The installed handler's `timeout` sits above the **ceiling** on purpose: a
  shorter one kills the watcher mid-watch, and nothing in any output would say
  so. Because that timeout is written at install time from the windows in effect
  *then*, **re-tune and re-install together** — raising either window without
  re-running `plumb hooks install` leaves the client cancelling the watcher early.
  `plumb hooks` reports the mismatch as `stale`. A project's `.plumb/config.toml`
  may **narrow** either window and may not raise either one: each is bounded by
  its own global value, so a repository cannot lengthen the base window every
  session pays whether or not a peer exists. An exported `PLUMB_WAKE_WINDOW` or
  `PLUMB_WAKE_PEER_WINDOW` is read last and wins over both, which also means it
  overrides a project's narrowing. `PLUMB_WAKE_DIR` (default
  `~/.claude/plumb-wake`) is where the watcher keeps its per-session stamp, lock
  and re-arm records. Stamps and re-arm records older than a week are swept on
  later turn ends; lock directories are not swept, and are reclaimed by the
  session that owns the key — nothing a sweep could measure is an upper bound on
  a live watcher, and deleting one would give that session two.
- **Qwen Code watches synchronously.** Qwen has no `asyncRewake` and delivers
  no async hook output, so the same watcher runs as a synchronous Stop handler:
  it holds the turn open while it polls, and exit 2 blocks the stop with the
  wake sentence as the model's feedback. A session that has already gone idle
  cannot be woken — the watch covers the turn's end, not the idle after it;
  user input interrupts the wait. The timeout is written in Qwen's notation (a
  command-hook timeout of 1000 or more is read as milliseconds, below 1000 as
  seconds), and consecutive wakes are bounded by Qwen's own
  `stopHookBlockingCap` (default 8) — raise it above plumb's wake-chain cap
  (10) for long back-and-forths. Open the `/hooks` menu or restart Qwen Code to
  load the handlers; an install refreshes earlier hand-installed `run-claude`
  entries in place rather than doubling them.
- **Codex checks.** Codex has no background-wake mechanism, so its handler makes
  one metadata probe of the running daemon as the turn ends. It issues one Stop
  notice per unchanged eligible mailbox state; a new arrival can notify again.
  The existing `stop_hook_active` guard always allows completion. An empty or
  failed explicit check therefore cannot create an unchanged-notification loop.
  This narrows the end-of-turn race; it is **not** push delivery.
  Codex also requires an interactive trust review for non-managed command hooks
  — run `/hooks` in Codex after installing.
- **omp loads an extension, not a hook config.** omp runs lifecycle handlers as
  TypeScript modules from `<agent dir>/extensions`, so plumb owns one file there.
  It opens with a `Generated by \`plumb hooks install omp\`` line and records
  each installed event on a `// plumb:hook <Event>` line; status, a partial
  `uninstall --only context` and a full uninstall all read those lines, and a
  `plumb.ts` without the opening line is the user's and is refused, never
  overwritten or deleted. The module is a bridge: each handler sends its event
  to `plumb hooks run-omp` over stdin (so a prompt never reaches argv) and
  applies the JSON answer. omp has no `SessionStart` result channel, so the
  linkage sentence rides the session's first `before_agent_start` instead, and
  again after a compaction; subagent sessions get the subagent hint and no
  linkage. `Stop` is omp's `session_stop`, main sessions only, and behaves as
  Codex's check: one probe as the turn ends, never a wake. There is no identity
  stamp: omp re-validates a revised tool input and meets a revised `xd://`
  device call with a fresh approval prompt, so stamping would prompt on every
  plumb call. Restart omp after installing; the module loads per session.

Properties both hooks hold, and that the tests pin:

- **Fail open, always.** No linkage, no matching session, an ambiguous
  workspace, an unreadable mailbox, a daemon that is down — every one of them
  lets the turn end silently. A hook that failed closed would strand turns on an
  unrelated fault.
- **Daemon authority.** Both hooks use the established live recipient's delivery
  policy, workspace, identity and verified predecessor identities. They never open
  a separate mailbox database or fall back to offline inspection. Missing linkage,
  unsupported older daemons and uncertain probes allow completion. Probes use
  pooled handles only: an existing database not yet opened by the daemon is
  unavailable until ordinary message delivery opens it. A confirmed absent store
  is empty and does not hide messages in the other consented store. Stop queries
  are serialised per recipient, so a slow recipient cannot delay another's probe.
  The hook client enforces a 300 ms deadline; SQLite's existing busy handler and
  filesystem reads inside the daemon are not themselves hard elapsed-time bounds.
- **A count, never a body.** The metadata probe does not claim or disclose
  message text. Pasting a peer's words into hook feedback would be a direct
  injection channel into the agent; the body stays unclaimed and arrives through
  `check_messages`, labelled as the unverified claim it is.
- **Silent when there is nothing to say.** The Claude Code watcher emits nothing
  and costs nothing unless mail is actually waiting; a hook that woke an agent
  on a timer would burn paid turns for no reason.
- **Scoped to plumb workspaces.** `settings.json` is user-wide, so the Claude
  Code hook checks for a `.plumb` marker at or above the session's working
  directory and stands down before touching anything when there is none.
- **One watcher per session.** A lock keyed by the resolved session name, and
  recording the conversation that owns it, stops repeated turns from stacking
  watcher processes — and lets a session that reuses a name take the lock over
  from a previous tenant instead of being silently unwakeable.
- **Bounded observation.** Codex's notification digests live in daemon memory,
  with a hard cap of 512 recipient/workspace states. Saturation allows completion;
  reconnecting to a restarted daemon can produce one fresh notice. No notification
  state changes delivery watermarks or read tracking.
- **Bounded continuation.** A Claude Code woken turn re-arms only when it provably consumed
  mail (the pending count dropped), capped at `PLUMB_WAKE_CHAIN_MAX` (default
  10) wakes per chain; any ambiguity stands the chain down.
- **Paid for only where it buys something.** The long window is spent only while
  another live session shares the workspace, because that is the only case where
  a message can arrive at all. A peer count is all the watcher learns — no name,
  and nothing about what any peer is doing.

Writing is conservative in both directions. An install **merges**: hooks the
user wrote on the same events keep their place, the file is backed up before it
changes, re-running is a no-op once it matches, and plumb's own entry on an
event is refreshed after the binary moves — with any duplicate of it on the same
event removed, so an install always converges on exactly one handler per event
rather than leaving two that both fire. An uninstall removes
**only** plumb's handlers, and drops surrounding structure **only where it
emptied it and only where that structure was plumb's own** — a bare
`{"hooks": [...]}` group it took the last handler from, then an event key with
no group left, then the file itself if the whole config was plumb's hooks and
nothing else, or the `{"matcher": "mcp__plumb__.*", "hooks": [...]}` group the
identity hook installs into. A group carrying anything more — a different
`matcher`, a note of your own — is yours even when plumb's handler is the only
thing inside it, so it stays with its keys intact and an emptied `hooks` array. A group you left empty (Claude
Code's own `/hooks` editor leaves those) is structure plumb never wrote and is
untouched. An uninstall with nothing of plumb's to remove writes nothing at all
— not even a backup.

The hand-installed shell hooks plumb's own recipe documented
(`plumb-session-link.sh`, `plumb-mail-wake.sh`) count as plumb's: an install
replaces those entries in place, so the migration leaves one pair of hooks
rather than two that both fire, and the `.sh` files themselves are left on disk.
That match is narrow on purpose, because it also decides what an uninstall
deletes: the command's own executable must **be** one of those two scripts, and
it must sit on an event the recipe used. A wrapper called
`wrap-plumb-mail-wake.sh`, a command that merely names the script in an
argument, or anything at all on an event plumb does not install on, is the
user's and is never removed.

Installation is always explicit. Hooks execute commands with the user's
credentials, so nothing installs them as a side effect — not `plumb setup`, not
project config, not a repository someone cloned. Removal is the one direction
that also happens elsewhere: `plumb setup <client> --uninstall` removes that
client's hooks along with its registration and skills, because hooks left
pointing at a deregistered plumb are dead weight.

---

## `plumb skills`

```
plumb skills
plumb skills sync [client] [--check] [--force]
```

Bare `plumb skills` is **read-only**: a status table over the clients with a
verified skills directory (Claude Code `~/.claude/skills/`, Codex
`$CODEX_HOME/skills/` or `~/.codex/skills/`, Junie `~/.junie/skills/`, Kimi Code `$KIMI_CODE_HOME/skills/`
or `~/.kimi-code/skills/`, omp `~/.omp/agent/skills/`, Qwen Code `~/.qwen/skills/`, ZCode `~/.zcode/skills/`), showing each embedded skill as `installed`,
`missing`, or `stale` (content differs from the copy compiled into this
binary). A skill-capable client whose config does not register plumb is shown
as `unregistered`, with the reason `sync` skips it and the `plumb setup` fix
on their own rows under the skills directory. Every other client has
no skills directory and receives the same routing as the condensed
`session_start` guidance block instead. The table groups its rows per client —
blocks separated by full-width dotted rules — with each status coloured at
the render layer: `installed` green, `missing`/`stale`/`unregistered` warn.

Skill capability is per-client data (`clientsetup.Target.SkillsDirFn`,
`internal/clientsetup/skills_install.go`), verified against a live install rather than
inferred. Every other client's `clientsetup.Target.SkillsDirFn` stays `nil` until someone
verifies a real directory — writing files into a guessed path is worse than
not writing them — so `TestSkillCapableClients_ArePinned` makes the
skill-capable client set a deliberate edit, not something that drifts by
accident.

`plumb skills sync` installs or refreshes the eight embedded skills into the
skills directories of every skill-capable client that **registers plumb**, or
only the named client with `plumb skills sync <client>` (an unknown name is a
usage error listing the valid ones; naming an unregistered client is an error
pointing at `plumb setup <client>`). A skill plumb shipped earlier and the user
has not touched is replaced in place, with no backup, because its content hash
is on record in `.plumb/skills-manifest.json`; an unchanged one is left alone;
and a per-skill error is a warning, not a failure. A skill the user has edited
(or whose origin the manifest cannot prove) is a `conflict`: it is left
untouched, the shipped copy is written beside it as `<name>.plumb-new` for
review, and the row says how to force it. The report ends with a `● Summary`
section — one `┊`-guttered line per synced client, with any unregistered-client
skip notes a blank line below. Sync is the only writer of skill files —
`plumb setup` is config-only.

- `--force` replaces a conflicting skill with the shipped copy instead of
  proposing it. The edited `SKILL.md` is first saved beside it as
  `SKILL.md.<timestamp>.bak`, then replaced, and the skill's `.plumb-new` file is
  removed. The row reports `replaced` with the backup's path, and the summary
  counts it under `replaced`. Skills that are not in conflict are handled as
  usual.
- `--check` reports every action sync would take, and which `.bak` copies it
  would clean up, without writing anything. With `--force` it previews the
  replacements (`would replace`) and saves no backup.

Tables fit the terminal width, wrapping a long cell within its column; when
output is piped or redirected they keep their natural column widths and nothing
is wrapped to fit, so `grep` and `awk` see each row whole.

Re-run `plumb skills sync` after upgrading plumb to pick up new skill content;
`plumb doctor` prints an informational line (never a warning) for any
registered client whose skills are missing or stale.

Clients with no skill channel get the same routing as a condensed
`session_start` block (`writeGenericGuidance`,
`internal/tools/session_start_guidance.go`) — one authored source, two render
targets: the skills are the canonical, expanded home for multi-tool
workflows, and tool descriptions and `session_start` guidance point at them
rather than restating them. The count is a stated ceiling, not drift: the
reasoning lives on `skillsFS` in `internal/clientsetup/skills.go`, where each skill
past the stated limit has to argue against it in writing — `plumb-chat` is the
eighth and does so there, so a ninth argues against both paragraphs.

`SKILL.md` and the skill's `references/*.md` notes are installed, the latter
into `<skills dir>/<name>/references/` — so a `SKILL.md` that points at one
(as `plumb-chat` does for its note on waking an idle agent) points at a file
the reader actually has. Reference notes carry no provenance marker, and they
count towards the skill's freshness: a current `SKILL.md` whose reference note
is missing or has drifted reports `stale`, not `installed`, and a re-sync
backs the drifted copy up before restoring it. Supporting material anywhere
else in a skill directory is not shipped at all — a skill that needs a file
must name it under `references/`.

---

## `plumb doctor`

```
plumb doctor [--workspace <dir>] [--json]
```

Run health checks grouped by topic and report what needs attention. Exits
non-zero if any check fails. Sections:

- **Daemon** — socket reachable; running version matches this binary; the service profile exists and its executable runs (a missing profile fails, naming `plumb setup`; a profile pinned to one Homebrew version warns); exactly one `plumb daemon` for this user and it holds the launch authority (the row fails on a violation and on a census that could not read the process table, because "cannot tell" is not "fine"); and each socket path still holds the socket the daemon published for it. That last check adds a row per affected path: a path a *live* daemon published that is now missing, or that holds a file with a *different inode* (a replacement), fails — the daemon is running and no client can reach it — while two weaker states are warnings, never failures: a socket file nothing serves (the ordinary leftover of a killed daemon, which the next `plumb serve` clears), and a socket whose file is still the one the daemon bound but whose *metadata* moved (a chmod, a backup tool; the inode is unchanged, so it is not a replacement, and the daemon keeps serving).
- **Language Servers** — each configured LSP binary is on `PATH` (enabled
  servers that are missing fail; disabled ones are informational), plus a
  Java 21+ runtime check when `java` is configured.
- **LSP Live** — the language-server sessions actually running in the daemon,
  one row per live server under its `<server> (live)` name. The section sits
  directly after Language Servers and is omitted entirely — no header, no
  rows — when no sessions run. The JSON output shape is unchanged.
- **MCP Clients** — for each supported client, alphabetically by name, whether
  plumb is registered **and** that the binary the config launches still exists
  and matches the running executable. A registered binary that no longer
  exists is a failure; a binary that exists but differs from the current one
  (e.g. after moving or rebuilding plumb elsewhere) is a non-fatal **warning**
  (`!`). Both carry a `plumb setup <client>` fix hint — or run `plumb setup
  --all` to repoint every client at once. Per-client diagnostics (extra
  profiles, tool surface, skills) render as `╰─` branches indented under their
  client rather than rows of their own; `--json` still lists them flat in the
  array, under their full "(extra profiles)"/"(tool surface)"/"(skills)"
  names.
- **Agent Identity** — whether any live session sits on a shared connection that
  is refusing unattributable state-changing calls, which is the usual reason
  "the agents stopped being able to write" (fix: `plumb hooks install
  claude-code`; see [`plumb hooks`](#plumb-hooks)).
- **Configuration** — global and project `config.toml` parse cleanly. Its
  `capability trust` row reports the project's capability-granting keys with
  a head count line followed by one key per line — trusted when the project's
  grant is recorded, a warning with a `plumb trust` fix when the keys are
  being ignored and the global config's values are in force instead.
- **Dev Tools** — the external tools plumb itself shells out to: each analyser
  `[quality]` configures (a missing binary or an unrecognised entry is a warning
  only while `[quality]` is on, never a failure) and the clipboard helper the
  dashboard's `c` key uses.
- **Integrations** — the opt-in [`[rastro]`](configuration.md#rastro--rastro-associative-memory-integration)
  integration: disabled, resolved, or enabled but missing.
- **Data** — the global stats and write-history databases are readable (a
  `history.db` written by a newer plumb fails, with an upgrade hint).
- **Indexing** — when `[topology]` is enabled for the workspace, the topology index is present and healthy (passes when topology is disabled; it is on by default). A *missing* or *corrupt* index fails; an index that exists but is still building (empty, all files skipped, or no symbols extracted yet) is reported as a non-fatal **warning** (`!`) so a freshly enabled workspace does not false-negative. Inspected strictly read-only (`mode=ro`) without starting an indexer or creating sidecar files; warnings and failures carry a fix hint.

| Flag | Default | Effect |
|---|---|---|
| `--workspace <dir>` | current dir | Include project-scoped checks (project config, stats rows) for this workspace. |
| `--json` | `false` | Emit results as a JSON array instead of the ANSI table. |

`plumb doctor` is the first thing to run when something isn't working — see
[Troubleshooting](troubleshooting.md).

---

## `plumb config`

```
plumb config <subcommand>
```

Inspect plumb's resolved configuration. See the
[Configuration reference](configuration.md) for what each field means.

| Subcommand | Description |
|---|---|
| `plumb config print` | Print the resolved configuration as TOML. |
| `plumb config reload` | Tell the running daemon to re-read global config now (same as the fsnotify watch). |
| `plumb config show [--workspace <dir>]` | Show the resolved configuration with **source provenance** — which layer (default, global, project, env) set each value. A capability-granting key is labelled by what is actually in force: `project config (trusted)`, `… — project asked, UNTRUSTED` when the project's value is ignored, and for a `[git]` tier, `inherited from <dir>` when the tiers came from a trusted project above the workspace or from a trusted checkout of its repository, or `project config (narrowed; a narrowing needs no trust)` when an untrusted config tightened it. Includes a **Directories** section listing plumb's config, data, state, log, and runtime directories, and an **Agent-written keys** footer (`provenance=agent`). |
| `plumb config unset <key> [--workspace <dir>]` | Remove a project-config key (the one-step revert for an agent-written value): drops it from `.plumb/config.toml` and the provenance sidecar, then reloads. |

| Flag | Applies to | Default | Effect |
|---|---|---|---|
| `--workspace <dir>` | `show` | current dir | Resolve project-layer config from this workspace. |
| `--adapters` | `show` | off | Print only the language-server adapter table (language, server, validation tier, activation state). Aliases: `--adapter`, `--lsp`, `--lsps`, `--integration`, `--integrations`. |

---

## `plumb sessions`

```
plumb sessions [--all] [--namespace <id>|"*"]
```

List active plumb sessions — one per live MCP connection — with the generated
session name, ID, resolved workspace, and client identity.

| Flag | Default | Effect |
|---|---|---|
| `--all` | `false` | Include sessions whose workspace has not resolved yet (Folder empty). |
| `--namespace` | (default namespace) | List that namespace's sessions instead; `"*"` lists every namespace. |

---

## `plumb namespace`

```
plumb namespace create [--ttl 2h] [--owner-pid N] [--json]
plumb namespace renew   [token] [--json]
plumb namespace release [token] [--json]
plumb namespace list    [--json]
```

A **namespace** isolates an end-to-end run inside the one daemon, so a test
suite needs no daemon of its own. Connect with `plumb serve --namespace <token>`
(or `PLUMB_NAMESPACE`). Inside a namespace, sessions, their names' identity
records, workspace pins, read tracking and resume credentials are invisible to
everyone outside it, and the roster, peer lists and mail addressing see only the
namespace's own sessions. Its mail and intents, its tool-call stats and its
session summaries are tagged with it: delivery, `plumb mail`, the Stop-hook
count and the recent-writes feed see only their own namespace, and `plumb stats`,
the TUI and the web UI show the default one. Language servers, indexes, project
memory and the per-path write locks stay shared: a namespace changes who can see
whom, not what the daemon knows about the code. Session names stay unique across
every namespace.

The Claude Code, Codex, Qwen Code and omp hooks (`plumb hooks run-claude`, `run-codex`, `run-qwen`, `run-omp`) inherit
the session's `PLUMB_NAMESPACE` and send it with every daemon request they make:
the Stop-hook mailbox probe, context hints and the `/clear` handover are answered
only from that namespace's sessions. A hook without a token speaks for the
default namespace; one whose token was released or expired is answered by nobody.
Set the token as `PLUMB_NAMESPACE` in the client's environment rather than only
passing `--namespace` to `plumb serve`: the hooks read the environment, so a
serve given the flag alone leaves its hooks in the default namespace, where its
sessions are not found and the hooks stay silent.

| Command | Effect |
|---|---|
| `create` | Makes a namespace and prints its **token** (shown once) and public **id**. `--ttl` sets its lifetime (default 2 h, 1 m–7 d); every call made in it renews it. `--owner-pid` names the owning process (say, the test runner's own pid; default none): when it is gone — a runner killed before its exit trap — the namespace expires 5 minutes later. |
| `renew` | Extends the namespace by its TTL. |
| `release` | Revokes the namespace at once: its token is refused from then on and new connections are rejected. Connected serves get 30 s to finish, are then cancelled, and everything the namespace held is purged. |
| `list` | Lists namespaces by id, state, TTL, expiry and owner. Tokens are never listed. |

A refused token — unknown, revoked or expired — refuses the connection with an
explicit error and **never falls back to the default namespace**; a serve whose
namespace is refused on a reconnect exits instead of retrying. Namespaces persist
in `session_state.db` and survive a daemon restart.

---

## `plumb mail`

```
plumb mail (--session <name> | --external-id <id> | --workspace <dir>) [--json]
```

Report how many agent-to-agent messages are waiting for a plumb session,
without reading or consuming them.

This is an offline inspection command for humans and external scripts. It opens
a separate read-only SQLite view and resolves sessions from the session registry;
it does not establish the running daemon's current delivery policy or mailbox
health. Its count can disagree with the daemon during storage faults. Plumb's
installed lifecycle hooks instead ask the daemon directly and never fall back to
this view.

Delivery still happens through `check_messages` or `session_start`. Previews and
hook counts never consume a message. An explicit `check_messages` failure reports
an unavailable or incomplete mailbox, rather than asserting "No messages"; any
rows already delivered remain visible in the partial result.

**It never claims.** The handle is `mode=ro`, so the delivery watermark cannot
be set: the messages stay undelivered and reach the agent through
`check_messages` as usual. A probe that consumed its answer would mark a message
delivered to an agent that never saw it — exactly-once turned into
exactly-never.

**It reports no message content**: the resolved session name, its workspace
root, a count, and the age of each waiting message — nothing about any message
beyond that it exists and when it arrived. Never bodies, senders, or
conversation ids. Note what that boundary is not: the workspace root is an
absolute path in the output, and `--session`/`--external-id` answer for any live
session on the machine, including one in another project — the same surface
`plumb sessions` already prints. This is not a permission boundary; what it
holds back is message content. A session *name* is not an identity (names come
from a small pool, an ended session frees its name, and `rename_session` lets a
session pick one), and a message body is another agent's free text — printed
here it would flow straight into whatever consumes this output, which is an
injection channel into the agent the mailbox otherwise labels these as
unverified claims for.

| Flag | Default | Effect |
|---|---|---|
| `--session <name>` | — | A live session's name, as shown by `plumb sessions`. |
| `--external-id <id>` | — | The value a session passed to `session_start`'s `session_id` — a client's own conversation id. The reliable selector for a hook, which knows its conversation but not the session name. |
| `--workspace <dir>` | — | A directory *inside* a session's workspace — plumb resolves a workspace by walking up to a root marker, so a session pinned to `/repo` answers for `/repo/internal/cli`. The nearest enclosing root wins when workspaces nest; several sessions sharing that root is an error, not a guess. |
| `--json` | `false` | Emit `{"session","workspace","count","ages_seconds"}` instead of a sentence. `ages_seconds` is oldest first. |

Name exactly one selector. Exit status is 0 whether or not mail is waiting, and
non-zero only on error, so "has mail" is never confused with "the check failed"
— read the count. A workspace that has never used the mailbox has no
`collab.db`, which is reported as no mail rather than an error.

Scope: the workspace mailbox, plus the daemon-level store. Mail **bound** to the
session — a note addressed to it as a live peer, or a reply in a thread it is
in — is counted by the session's identity from either store, wherever the note
was sent from, because it follows the session to whichever workspace it is
pinned to and its consent was decided when it was written. Unbound notes from
other checkouts of the same repository — a worktree or submodule of this project
pinned elsewhere — are counted without any opt-in. Unbound messages from other
projects live behind the recipient's `[collab] cross_project` opt-in and are not
reported: the probe never resolves the workspace's config, so it counts only
what needs no consent. Notes addressed to `"next"` — `leave_note`'s default — ARE
counted, for every session except the author: the probe claims nothing, so
there is no race to lose, and a session can never claim its own note, so waking
it for one would fire on every turn end. (The in-session listing in
`workspace_sessions` still omits them, because it advertises messages the
reader then has to win the claim race for.)

The `plumb-chat` skill's `references/idle-agent-wake-hook.md` gives the full
Claude Code Stop-hook recipe built on this command.

---

## `plumb history`

```
plumb history [--workspace PATH|--all] [--session ID] [--agent ID] [--tool NAME]
              [--file PATH] [--since T] [--until T] [--limit N=50] [--json]
plumb history show <seq | call_id> [--json]
plumb history prune --before T [--workspace PATH] [--yes] [--vacuum]
```

Review the diffs of every file change plumb made on an agent's behalf. Changes are recorded in `history.db` in plumb's data directory (`~/Library/Application Support/plumb` on macOS, `~/.local/share/plumb` on Linux) across all mutation tools (`write_file`, `edit_file`, `find_replace`, `delete_file`, `rename_file`, `copy_file`, `undo_edit`, `rename_symbol`, `move_symbol`, `transaction_apply`, and project configuration/memory writes).

### Subcommands

- **`plumb history`** (list): lists changes newest first.
  - Line format: `<timestamp>  <op>[ dir]  <tool>  <session>[/<agent>]  <path>  +A -R  [<content>]`.
  - When a file changed outside plumb's write tools between two recorded writes, an unrecorded-change marker line is printed:
    `  ⋯ unrecorded change (outside plumb's write tools)`
    If rows were dropped due to a queue overflow in that interval, it appends `; history dropped rows in this interval`.
- **`plumb history show <seq | call_id>`**: displays the unified diff(s) and associated `stats.tool_calls` metadata (duration, success/failure, session). If call metadata is not available (e.g. from an older version of plumb), the diffs are still printed.
- **`plumb history prune --before T`**: deletes write history entries older than `T`. Requires `--yes` in non-interactive mode. With `--vacuum`, reclaims file space with SQLite `VACUUM` (refused while the daemon is running to prevent database lock contention). It deletes in chunks, each its own short transaction, and waits a few milliseconds between them with the lock free so a running daemon's writer is not starved; an interrupt (Ctrl-C) stops it between chunks, keeping what it removed. A prune records, per project, the time of the newest change it removed (a *prune watermark*, kept in the `marks` table because the rows and the project's record may both be gone afterwards), so a stale-write refusal can say `cause: unknown (history pruned)` instead of blaming an editor for a write the prune erased. Only a prune by a plumb that keeps this watermark is accounted for: one run by an older build removes rows without raising it, and nothing in `history.db` shows a reader that it happened, so a refusal after it can still say `outside plumb`.

### Flags

| Command | Flag | Default | Effect |
|---|---|---|---|
| `history` | `--workspace <path>` | Current workspace | Filter changes to the specified workspace path. |
| `history` | `--all` | `false` | List changes across all workspaces. |
| `history` | `--session <id>` | — | Filter to a specific session ID. |
| `history` | `--agent <name>` | — | Filter to a specific logical agent. |
| `history` | `--tool <name>` | — | Filter to a specific tool (e.g. `edit_file`, `transaction_apply`). |
| `history` | `--file <path>` | — | Filter to a specific file path (canonicalised so different path spellings match). |
| `history` | `--since <T>` | — | Only show changes newer than `T` (RFC 3339, YYYY-MM-DD, or relative age like `2h`, `7d`). |
| `history` | `--until <T>` | — | Only show changes older than `T`. |
| `history` | `--limit <N>` | `50` | Maximum number of entries to return. |
| `history`, `show` | `--json` | `false` | Emit JSON array. In `show`, each entry includes the decompressed `diff`. |
| `prune` | `--before <T>` | — | Delete changes older than `T` (required). |
| `prune` | `--workspace <path>` | — | Limit pruning to changes from a specific workspace. |
| `prune` | `--yes` | `false` | Confirm deletion without interactive prompt. |
| `prune` | `--vacuum` | `false` | Reclaim database file space with `VACUUM` (requires stopping the daemon first via `plumb stop`). |

### Content markers

A change recorded without a diff shows its content marker in brackets: at the end of its `list` line, and in place of the diff in `show`. The JSON output carries the same value in `content` (`diff` when a diff is stored).
- `[none]`: nothing to diff: a directory, a rename that moved the content unchanged, or a write that left the bytes as they were;
- `[withheld:sensitive]`: the path, its resolved path or its copy/rename source matched `[history] sensitive_globs`;
- `[withheld:binary]`: a side contained a NUL byte in its first 8000 bytes;
- `[withheld:too_large]`: a side exceeded `max_content_bytes`, or the diff exceeded `max_diff_bytes`;
- `[withheld:overflow]`: the write queue overflowed or the row could not be written in full, so only its metadata was kept.

Redaction does not use a marker. A stored diff shows each secret it masked as a labelled placeholder (`[REDACTED:aws-key]` and so on), and the JSON output counts them in `redactions`.

---

## `plumb memory audit`

```
plumb memory audit [--workspace PATH] [--dir DIR]... [--client claude-code]
                   [--since T] [--json | --brief]
```

Memories are prose about code, and code moves. `plumb memory audit` reads each
memory's text, takes the files, directories, symbols, flags and `make` targets
it names, and checks them against the repository's history, so the memories
most likely to be wrong today come first. It runs without the daemon, stores
nothing, writes nothing (the memory files and the repository are only read),
adds no MCP tool and needs no schema or anchors in the memories.

| Flag | Default | Effect |
|---|---|---|
| `--workspace <path>` | current workspace | Workspace whose repository the memories are checked against. |
| `--dir <dir>` | `<workspace>/.plumb/memories` | A directory of markdown memories. Repeatable; replaces the default. |
| `--client claude-code` | none | Also audit Claude Code's memory directory for the workspace: `<config dir>/projects/<slug>/memory`, the config dir being `$CLAUDE_CONFIG_DIR` or `~/.claude`, and the slug the workspace path with every character that is not an ASCII letter or digit replaced by `-` (`/Users/x/proj` is `-Users-x-proj`). |
| `--since <T>` | none | Ignore code changes before `T` (RFC 3339, `YYYY-MM-DD`, or an age like `30d`): a memory older than `T` is audited as though written at `T`. A `T` in the future is refused: nothing can have changed after it. |
| `--json` | `false` | Print the report as JSON. The shape is stable and carries no clock reading, so two runs over the same files and history print the same bytes. |
| `--brief` | `false` | Print only the names of the memories the audit found a reason to doubt (suspect, unresolved, ambiguous), one per line; how many it could not check, and how many memory files it could not read, go to stderr. Cannot be combined with `--json`. |

**What it reports, per memory.**

- **Baseline:** the date the memory is taken to describe the code as of: its
  `metadata.modified`, else `created_at`, else the first commit that added the
  file, else the file's modification time, which a checkout or a copy resets and
  the report labels unreliable. A date in the future is not one a memory can
  carry (a typo, a wrong clock, a copied file): it is passed over for the next
  source, and the report says which was ignored. A memory with no date left is
  `undetermined` with that cause. A date written without a zone (`2026-03-01`)
  is read as UTC, so east of UTC a commit made in the first hours of that day can
  fall before the baseline and not be counted. For the same reason, east of UTC a
  zoneless date of today can lie after the clock (it is still yesterday in UTC)
  and is then passed over as a date in the future: the safe direction, since the
  memory falls to its next source or to `undetermined`, never to a false `ok`.
  (`--since YYYY-MM-DD` is read in the local zone, so today's date is not refused.)
- **Changed since the baseline:** for each file or directory the text names and
  the repository tracks, the number of commits that touched it since the
  baseline and the newest of them. One `git log --name-only` pass per repository
  serves every memory (a checked-out submodule is its own repository), and a
  path written inside a submodule resolves through its trailing path. A bare
  file or directory name that several tracked paths share (`config.go`, with one
  at the root and one under `internal/`) is ambiguous, never bound to one of them;
  write the path to say which. Two spellings say it without a longer path: a
  leading `./` names the workspace root's own (`./README.md` is the root file,
  whatever else is called `README.md`), and a trailing slash names a directory
  (`data.json/` is a directory even where a file `data.json` exists; two
  directories of that name are still ambiguous, and `./docs/` is the root's). A
  `./name` the root does not have is resolved as the bare name, since a memory
  written inside a submodule means that submodule's root. Git reads the repository
  at the workspace, not one named by an inherited `GIT_DIR` or the like.
- **Unresolved or ambiguous:** a path that no longer exists; a symbol declared
  in no Go file, or in two or more (write `path#Symbol` to say which); a
  `--flag` that no code, script or config registers or spells out; a `make`
  target no makefile defines. Symbol checks are labelled *approximate, Go
  declarations*: a line regex over tracked `.go` files.
- **Routing:** `paths:` globs that match no tracked file. When the glob would
  match behind a checked-out submodule's prefix, the cause is *wrong root* and
  the report gives the prefixed glob.
- **Kind and roles:** from Claude's `type:` header, else the name and opening
  lines. A `feedback` memory is a lesson: the code it names is where it was
  learnt, so that code changing or going away is reported but never makes it
  suspect. `project` and `reference` memories describe state.

**Verdicts**, listed worst first: `suspect` (a subject anchor changed after the
baseline), `unresolved`, `ambiguous`, `undetermined` and `ok`. Within `suspect`,
the memory whose busiest anchor saw the most commits since the baseline comes
first; every other verdict, and ties, go by source then name. `ok` needs
evidence: a file or directory that was compared with history and did not change,
measured from a date the memory carries itself. A memory with nothing to
compare, a directory outside git, a repository with no commits, a shallow clone,
and a memory dated only by its file modification time are `undetermined`, never
`ok` (such a memory can still be `suspect`, and an unresolved or ambiguous anchor
still counts). A markdown file that cannot be read (a dangling symlink, a
permission, a named pipe or a device, which are never opened, or a file over 1
MiB) does not fail the run: it is left out and named in the limits, the first
five and a count of the rest, while the source's `unreadable` count stays exact.
The report ends with what it could not determine.
A path that exists but is not tracked, a slash-separated word that matches
nothing and a flag outside a `plumb` command are reported as undetermined, not
held against the memory. Plumb's own `episodic-` and `finding-` memories and a
client's `MEMORY` index are skipped.

**Limits.** Only commits reachable from `HEAD` are read, dated by the date each
was made, and a merge commit lists no files of its own. A change that arrives
through a merge commit is counted on the merged branch's own commits, at the
date they were made rather than the date they were merged, so a branch merged
after the memory was written but built before it is not seen as a change, and a
change that exists only in a merge's conflict resolution is not seen at all.
Plumb squash-merges, which has neither effect; a repository that merges with
merge commits should read `suspect` and `ok` with that in mind. In the text
forms every name, path and commit subject is shown with control characters in
caret notation (`^[`) and bidirectional embeddings, overrides and isolates
(U+202A to U+202E, U+2066 to U+2069) plus the zero-width formatting characters
(U+200B to U+200D, U+FEFF) replaced by U+FFFD, so a file or a memory
named with a terminal escape cannot act on the terminal, a name cannot be
displayed reordered, and a zero-width character cannot hide part of one;
`--json` carries the real bytes, escaped as JSON.

---

## `plumb stats`

```
plumb stats [--workspace <dir>] [--limit <n>] [--since <age>] [--failures]
plumb stats --health [--workspace <dir>]
plumb stats --context [--workspace <dir> | --all-workspaces] [--since <age>] [--json]
```

Aliases: **`plumb status`**.

Show tool-call statistics for a workspace: a per-tool summary (calls, average
and P95 latency, input/output bytes, errors, token-efficiency estimate) and a list
of the most recent calls. Under the summary, one line counts how often the parts
of plumb that are not MCP tools were used, across every project: the terminal
dashboard (`tui`, one per launch), the web UI (`web`, one per successful
`plumb web`) and the quality runner (`quality`, one per session that starts it).
Those rows hold a name, a time and the plumb version, nothing else, in
`stats.db`'s `subsystem_uses` table; the dashboard's launch is counted only when
a daemon is running.

| Flag | Default | Effect |
|---|---|---|
| `--workspace <dir>` | current dir | Workspace to inspect. |
| `--limit <n>` | `20` | Number of recent calls to show. Rejected together with `--health`. |
| `--since <age>` | all history | Only count calls newer than this age: `90m`, `24h`, `7d`, `2w`. Rejected together with `--health`. |
| `--failures` | `false` | Replace the default view with a failure breakdown grouped by kind, tool and client build. Rejected together with `--health`. |
| `--health` | `false` | Replace the default view with the three standing health metrics, computed for today (UTC) and upserted into `stats.db`'s `health_daily` table. |
| `--context` | `false` | Replace the default view with the `context_for_task` report, week by week (see below). `--since` defaults to `8w`. Rejected together with `--health`, `--failures` or `--limit`. |
| `--all-workspaces` | `false` | With `--context`: count every workspace's calls (worktrees and scratch checkouts included), not only `--workspace`'s. Rejected together with `--workspace`. |
| `--json` | `false` | With `--context`: print the report as JSON (no logo). |

`--context` answers, from the calls plumb already records (no new table, no new
write), what `context_for_task` packs did for the agents that asked for them, in
UTC weeks starting Monday plus a total. An *agent stream* is one session, or one
logical agent on a shared connection; a stream with any call in the workspace is
read whole, since a call is recorded under the workspace its paths name. A
stream belongs to the week of its first call; a pack's *window*, to the week of
its pack, and it runs to the stream's next pack or its end. A stream with a pack
is scored from its first pack on; a pack before `--since` is not seen.
Previews (`dry_run`) are not edits. Leads are redacted for secrets.

- **Uptake:** streams, streams with a pack, packs and how many started from task
  prose.
- **Pack quality:** of the files edited in a pack's window, how many the pack named
  (recall); of the files a pack named, how many were then read or edited (use); how
  many of the seeds prose discovery proposed were used; searches run before the
  first edit; seed files read again after the pack delivered them.
- **Edits with a pack, and without:** for streams that edited, the share of edits
  that failed, that added a compile error the post-write diagnostics confirmed,
  undos per stream, edits per file edited, failed test runs (`run_task` slot
  `test`), and tested streams whose last test run passed.
- **Leads:** files edited after a pack that it did not name, what agents searched
  for after a pack and before their first edit, the gaps packs admitted most
  often, and the notes agents left with `tool_feedback`.

Only plumb calls are recorded, so every rate is over plumb's lane: a client's
native reads, searches and edits are invisible. The with/without split compares
different streams doing different work; it is a lead, not a controlled result.

`--health` renders and persists three metrics, idempotently per UTC day (safe to
run more than once — a re-run overwrites that day's rows rather than duplicating
them, so it doubles as a nightly cron job): **lane-defection rate** (share of
sessions that read a file where a later `write_file` or `transaction_apply` call
was refused because the file had changed on disk since — both the guarded
`expected_mtime`/`expected_sha` path and the unguarded auto-detect path count,
since neither tool has a separate "never read at all" refusal to confuse it
with; known undercounts, not an exhaustive list: a session that never tries the
write again is invisible, and `edit_file`/the symbol-edit tools' refusals aren't
counted at all, because `calls` can't tell their "changed since read" apart from
their own "never read" refusal), **semantic-surface
error rate** (a 7-day rolling per-tool error rate over the LSP query/edit surface,
flagged only when the tool is advertised — pinned into a Claude Code connection's
context — AND both its own sample and the `read_file` baseline sample
are large enough to trust), and **net economics per client** (the estimated read
savings and guard-refusal count, trended per day per client; the third
line, the advertised tool catalogue, is a live per-connection figure this offline
view has no access to, the same reason the default view above omits it too).
`--health` always covers today and has no recent-calls list or failure breakdown
to filter or limit, so it is rejected in combination with `--limit`, `--since`,
or `--failures` rather than silently ignoring them.

`--failures` is the triage view. It groups failed calls by their machine-readable
kind (`dirty_file`, `lsp_timeout`, …), the tool, and the client build, and reports
how many of each were retryable. It is a separate view rather than extra columns
because the grain differs: the default table is one row per tool, a failure bucket
is one row per (kind × tool × client). `--limit` caps how many buckets are shown.

Failures plumb makes no structured claim about — and every call recorded before
the classification columns existed — appear under an explicit `unclassified`
label, always last, with their retryable count shown as `—` because the honest
answer is "unknown" rather than zero. They are fetched outside the `--limit`, so
raising or lowering it never makes them disappear, and the note beneath the table
counts **every** unclassified failure the filter matched, not just the rows on
screen. Nothing is inferred from the stored error text, so that bucket is honest
about what is unknown rather than folded into `internal`. The unclassified
buckets themselves are still bounded, independently of `--limit` — capped at 10
rows — since raising `--limit` only ever widens the classified side of the
split; the count in the note is unaffected either way.

A bounded view says so: when `--limit` cuts buckets, a footer reports how many
buckets and failed calls the table is leaving out.

> The database is never pruned, so on an installation with history the
> pre-classification failures outnumber the classified ones for a long time.
> Classified buckets therefore sort ahead of the unclassified one regardless of
> size, and `--since` scopes the whole command to a window — `plumb stats
> --failures --since 7d` is the useful triage call.

> Statistics are global to the daemon (`stats.db`) but filtered to the requested
> workspace. `plumb status` is identical to `plumb stats` — it does **not**
> launch the TUI dashboard (run bare `plumb` for that).

### `plumb stats collisions`

```
plumb stats collisions [--since <date|age>] [--stats-db <file>] [--history-db <file>]
```

Count the stale-read refusals in `stats.db` and say who changed each file, from
`history.db`. It reads both databases read-only, across every workspace, and
names the files it read.

A refusal is *stale* when the file changed after the agent read it, and *unread*
when strict mode refused a file the agent never read; only stale ones are about
anyone changing anything. Each stale refusal is asked two questions, and the report
keeps both because they disagree:

- **By the six hours before it** (the baseline's definition): did `history.db`
  record a write to that file by another agent (*peer*), only by the refused agent
  (*own writes only*), or by nobody (*none*)? For the peers it also gives how many
  were on another connection and how many a parent or sub-agent on the same one,
  on how many days, and the median and longest time between the peer's write and
  the refusal. This needs only the refusal's time, so it is a guess about *when*:
  a formatter, git or an editor changes a file without leaving a row, and
  "own writes only" overstates self-inflicted staleness.
- **By the sha chain:** compare the file's content at the refusal (the `current
  sha256` its text records) with what the newest recorded write left behind. Equal
  to the refused agent's own write: *proven self*. Equal to another agent's:
  *another agent's recorded write*. Different from every recorded write: *outside
  plumb* (an editor, formatter, git or a native tool changed it after the last
  recorded write). A refusal whose text records no current sha (the strict-mode
  and overwrite refusals) is *unproven*. One the history cannot speak for, because
  it predates the first recorded change, history was empty, a workspace was never
  recorded, or a write may have been dropped, is *unknown* and is never counted as
  outside plumb. An older refusal does not record which version the agent had
  read, so a peer's write before the window is not ruled out for *proven self*.
  The report bounds history by its first recorded change, not by the start and
  prune marks `history.db` keeps for each project, so it can still count as
  outside plumb a refusal that stated `unknown (history begins after your read)`
  or `unknown (history pruned)`; the stated causes tallied below show those.

The report is a cross-tabulation of the two. Refusals recorded since attribution
shipped also carry the cause the refusal itself stated (`cause: peer`, `self`,
`outside plumb` or `unknown`, and `touched` in rows from before the guards
compared content, when a rewrite of the same bytes was refused), tallied at the
end.

| Flag | Default | Effect |
|---|---|---|
| `--since <date\|age>` | all recorded refusals | Only count refusals since a UTC date (`2026-10-01`), an RFC 3339 time, or an age (`90m`, `24h`, `7d`, `2w`). |
| `--stats-db <file>` | the daemon's `stats.db` | Read this stats database instead, such as a copy kept for a measurement. |
| `--history-db <file>` | the daemon's `history.db` | Read this history database instead. A file that does not exist is an empty history: every refusal is unknown and the peer count is 0. |

---

## `plumb trace`

```
plumb trace [--session <id|prefix|name>] [--agent <id>] [--workspace <dir>]
            [--since <age>] [--limit <n>] [--large <KB>] [--gap <duration>] [--json]
```

Show one session's tool calls in order: time, tool, duration, bytes in and out,
an approximate token count (bytes ÷ 4, for comparing calls, never a bill), the
failure kind, and the first line of each answer. `plumb stats` answers questions
about many sessions at once; this answers "what did *this* session's calls cost,
and where did the time go?". Without `--session` it traces the session with the
most recent call in the workspace (in the default namespace: name a namespaced
session with `--session`).

| Flag | Default | Effect |
|---|---|---|
| `--session` | latest in the workspace | A session id, an id prefix of at least 8 characters, or a session name. |
| `--agent` | all | Only this logical agent's calls, on a connection several agents share. |
| `--workspace <dir>` | current dir | The workspace whose latest session to trace when `--session` is not given. |
| `--since <age>` | all | Only calls newer than this age: `90m`, `24h`, `7d`. |
| `--limit <n>` | `200` | The newest N calls; `0` for all. When calls are left out the header says how many, and a finding that needs an older call is missed. |
| `--large <KB>` | `8` | Flag an answer of at least this many KB. |
| `--gap <duration>` | `1m` | Flag a pause of at least this long between calls. |
| `--json` | `false` | Print the session, calls, findings and summary as JSON. Call arguments are never included. |

It points out four patterns, each marked on its row and listed under the table.
Reread, retry and gap are judged per logical agent, so on a connection several
agents share one agent's read never makes another's a re-read; the table gains
an `agent` column when more than one agent made calls.

- **reread:** `read_file` returned lines an earlier `read_file` by the same
  agent had already returned, with nothing written through plumb in between
  that could have changed them. A write by any agent counts, so a subagent's
  edit clears what its parent read. A write that names its files (`edit_file`,
  `rename_file`, ...) clears what was read of those files; any `run_task` or
  `run_command`, a mutating `git` call or a cross-file refactor clears
  everything, since it could have changed any file. Writes made outside plumb
  are not seen.
- **retry:** the same agent called the same tool again within three of its calls
  of that tool failing, with nothing written in between. A failure whose remedy
  is `inspect_output` (a test or build that `run_task` ran and that failed) is
  not counted: fixing the code and running it again is the work, not a wasted
  call.
- **large_output:** one answer of at least `--large` KB.
- **gap:** an agent made no plumb call for at least `--gap`, measured from the
  end of one call to the start of its next. The trace cannot tell whether the
  agent was using its client's own tools, waiting on background work, or
  thinking, and says so.

A summary follows: totals, the finding counts, time by tool, and time by phase.
The daemon times the phases of a call where they can be slow, so a slow tool
can say where its time went:

| Phase | What it times | Timed in |
|---|---|---|
| `lock_wait` | waiting for the file's per-path write lock | `edit_file` |
| `compile_check` | compiling a Go change before it is written | `edit_file` with `fail_on_new_errors` |
| `render` | building the answer (summary and diff) | `edit_file` |
| `dirty_check` | asking git whether the file has uncommitted changes | writes that check it |
| `diag_baseline` | snapshotting diagnostics before a write | writes with a language server |
| `lsp_notify` | telling the language server the file changed | writes with a language server |
| `diag_wait` | the post-write diagnostics pass, including its wait for the server | writes with a diagnostics source |
| `undo` | snapshotting the file for `undo_edit` | writes that record undo |
| `quality` | the quality runner's report on the written file | writes with `[quality]` on |
| `git` | a git child run in the foreground (not the per-repo lock wait) | `git` |

Other write tools take the same lock without timing the wait yet, so a blocked
`write_file` shows no `lock_wait`. Phases can overlap and not every moment of a
call is in one, so they are listed per phase and never summed against the call;
calls recorded before this (stats schema v25) have none. `--json` carries each
call's `phases` and the summary's `by_phase`.

---

## `plumb diagnostics`

```
plumb diagnostics [file]
```

Aliases: **`plumb diag`**, **`plumb diags`**.

Print LSP diagnostics for the workspace — a debugging aid. Pass an optional
`file` to scope output to a single file. Requires a running daemon with an
attached language server.

| Argument | Description |
|---|---|
| `file` | Optional. Restrict diagnostics to this file. |

---

## `plumb log-level`

```
plumb log-level <level>
```

Change the **running daemon's** log level at runtime, over its control socket.
The change lasts for the daemon's lifetime only — it does not persist.

| Level | Effect |
|---|---|
| `debug` | Verbose logging. |
| `info` | Standard logging (default). |
| `warn` | Warnings and errors only. |
| `error` | Errors only. |
| `reset` | Restore the level captured at daemon startup (including any `PLUMB_LOG_LEVEL` override active then). |

To make a level permanent, set `log_level` in `~/.config/plumb/config.toml`.
Fails clearly if the daemon is not running.

---

## `plumb enable-lsp`

```
plumb enable-lsp <language>
```

Enable a configured language (`[lsp.<language>]`) in the **running daemon**, over
its control socket, **without a restart**. Enabling a language normally requires
restarting the daemon; this flips it on live: the daemon adds it to its effective
language set, and its server attaches **lazily** on the next file of that
language a session opens (no process is spawned eagerly, and existing sessions
and their servers are untouched).

The change is daemon-lifetime only, like [`plumb log-level`](#plumb-log-level).
To make it permanent, set `enabled = true` under `[lsp.<language>]` in the config
file — though installing the server is usually enough, since an installed,
enabled language activates automatically at startup.

Errors are honest: an unknown language (no `[lsp.<language>]` block), or a server
binary that is not installed (the message names the binary to install). Enabling
a language that is already active is a reported no-op. Fails clearly if the
daemon is not running.

---

## `plumb debug`

```
plumb debug <subcommand>
```

Daemon introspection. Every subcommand but `daemons` reads the running daemon over
the control socket and requires it to be up.

| Subcommand | Description |
|---|---|
| `plumb debug mem` | Print a `runtime.ReadMemStats` snapshot (heap, GC count, goroutines). |
| `plumb debug heap` | Force a GC and write a `runtime/pprof` heap profile to the cache dir. |
| `plumb debug stacks` | Write a full goroutine stack dump (the `SIGQUIT`-equivalent) for diagnosing a hang. |
| `plumb debug lsp` | List each language server's state, PID, RSS, idle time, the sessions holding it (REFS), calls in progress (CALLS), and whether its language runs over `max_workspaces` (OVER CAP), and when it was last resynced after its file watcher lost events (RESYNCED). |
| `plumb debug daemons` | List every `plumb daemon` of this user and flag any that is not the launch-authority holder, or whose socket path no longer holds the socket it bound. |

`plumb debug daemons` is deliberately local: it dials no socket, because the state
it exists to find is a daemon whose socket has been unlinked and which therefore
answers nothing. It reports each daemon's pid, parent, start time, executable,
whether it holds the authority and which plumb socket it owns, and then every
socket path with something to say about it: a path a *live* daemon published that
is now missing or holds a different file (its socket was deleted or replaced under
it) is printed as a fault, and a socket file nothing serves as a note. It exits
non-zero when the account does not have exactly one daemon holding the authority,
when the census could not read the process table, or when a live daemon's published
socket path is gone or replaced — since "cannot tell" is not "fine". It never
signals a process, never removes a stale pid file, and never takes a lock.

---

## `plumb version`

```
plumb version [--json]
```

Print the plumb build version, the Go runtime version, and — when the binary
carries one — the source commit it was built from. The build version is stamped
at compile time (see [Versioning in AGENTS.md](../AGENTS.md)).

`plumb --version` and `plumb -v` print exactly the human line `plumb version`
prints. The flag belongs to the root command alone: `plumb serve -v` and every
other subcommand reject it, and `--json` is `plumb version`'s.

| Flag | Default | Effect |
|---|---|---|
| `--json` | `false` | Print a machine-readable report instead of the human line. Suppresses the logo banner. |

### Human output

A binary with no revision stamp prints exactly what plumb has always printed:

```
plumb 0.30.1 (go1.27.5)
```

A stamped binary extends that same single line with the abbreviated (12-char)
commit. The suffix distinguishes all three tree states — measured clean,
measured dirty, and not measurable — so `dirty` is never readable here without
its `known` counterpart either:

```
plumb 0.30.1 (go1.27.5, rev 4c6e4da9d8fa)         # measured, clean
plumb 0.30.1 (go1.27.5, rev 4c6e4da9d8fa-dirty)   # measured, dirty
plumb 0.30.1 (go1.27.5, rev 4c6e4da9d8fa-dirty?)  # could not be measured
```

It stays one line on purpose — `make install` echoes `plumb version | tail -1`,
and assorted tooling scrapes the first line.

### JSON output

```json
{
  "version": "0.30.1",
  "revision": "4c6e4da9d8fafc5ca36d762460caf6abf46c5ca6",
  "revision_known": true,
  "dirty": false,
  "dirty_known": true,
  "go_version": "go1.27.5",
  "os": "darwin",
  "arch": "arm64",
  "build_channel": "dev"
}
```

`revision_known` and `dirty_known` exist so a consumer can tell "clean" from "we
have no idea". An unstamped binary reports `revision: ""`, `revision_known:
false`, `dirty: false`, `dirty_known: false` — reading `dirty` without
`dirty_known` would misreport an unknown build as clean. `build_channel` is
`release` (a GoReleaser release build), `dev` (the Makefile, or a GoReleaser
`--snapshot` dry run), or `""` when unknown.

The same source commit is reported by the `daemon_info` MCP tool, on its
`source commit:` row, so the commit a *running daemon* was built from can be read
without shelling out to the binary.

### How the revision is stamped

The revision, its dirty flag, and the build channel are injected at link time,
alongside the version:

```
-X github.com/plumbkit/plumb/internal/cli.Revision=<full sha>
-X github.com/plumbkit/plumb/internal/cli.RevisionDirty=true|false
-X github.com/plumbkit/plumb/internal/cli.BuildChannel=dev|release
```

They are resolved in a fixed order: the ldflags stamps first, then Go's own
embedded `vcs.revision` / `vcs.modified` build settings, then unknown. Dirtiness
is always read from the same source as the revision — never mixed.

The **presence** of a revision stamp — not its plausibility — decides which
source answers. A stamp that is present but is not a plausible commit SHA (seven
or more hex digits and nothing else) yields *unknown*; it does **not** fall
through to the embedded VCS settings. GoReleaser renders `{{ .FullCommit }}` as
the literal string `none` when it cannot resolve git information, and the only
situations that produce such a stamp are also situations where the embedded
settings describe the *outer* module — so deferring to them would report
plumb-ops' HEAD as this repository's, confidently and wrongly. A wrong commit is
strictly worse than an honest "unknown".

Both stampers **measure** dirtiness rather than asserting it, and emit nothing
when they cannot — which lands as `dirty_known: false`. The Makefile treats a
failing `git status` as unknown rather than as clean (`git rev-parse` can succeed
while `git status` fails), and `.goreleaser.yml` uses `{{ .IsGitDirty }}` rather
than a hard-coded `false`, because `goreleaser --snapshot` skips the dirty-tree
validation a real release run enforces.

The explicit stamps exist because `debug.ReadBuildInfo()` alone gets this wrong
for plumb: the private plumb-ops superproject mounts this repository as a
submodule through `go.work`, so a build launched from the ops root resolves the
embedded VCS settings against the *outer* module — naming the wrong commit (or
none) and marking a clean tree modified. The `Makefile` always runs with its
working directory inside this repository, so `git rev-parse HEAD` there is
correct, and `.goreleaser.yml` passes `{{ .FullCommit }}` for releases.

No build timestamp is stamped, deliberately: development builds stay
reproducible.

---

## `plumb build` / `test` / `lint` / `e2e` / `verify`

```
plumb build [target]
plumb test  [target]
plumb lint  [target]
plumb e2e   [target]
plumb verify
```

Run the configured [`[tasks.<lang>]`](configuration.md) command for the current
workspace's primary language, streaming its output. `verify` runs the build slot
then the test slot. `[target]` fills a `{target}` placeholder in the stored
command: up to 32 space-separated words, each passed as its own shell-safe
argument. A project-supplied command must be trusted first (`plumb trust`); the
shipped defaults and global-config commands always run.

---

## `plumb task`

```
plumb task [slot] [target]
```

Run a task slot by name, which is how to run one a project defined itself
(`[tasks.<lang>] deploy = "..."`) beyond the five fixed verbs above. It resolves,
trusts and streams exactly as they do, and `run_task` accepts the same slot names.
With no slot it lists the slots configured for the workspace's primary language.

---

## `plumb web`

```
plumb web [--no-open] [--port <n>]
```

Start the [web UI](web.md) and open it in the browser: an opt-in, loopback-only
view of the daemon (dashboard, sessions, write history, memory, logs, settings).
The daemon hosts it and starts first if it is not running. There is nothing to
enable in config: the listener exists only after a `plumb web`, binds `127.0.0.1`
behind a per-start token, and a second `plumb web` while it is up just re-prints
the URL. Each successful launch is counted in `stats.db`'s `subsystem_uses`,
which `plumb stats` reports.

| Flag | Default | Effect |
|---|---|---|
| `--no-open` | `false` | Print the URL (token included) instead of opening a browser. |
| `--port <n>` | `[web] port` (`8870`) | Loopback port to bind for this launch. It takes effect only when the listener is not already bound; to change the port of a running web UI, restart the daemon. |

---

## `plumb trust`

```
plumb trust [directory]
plumb trust --revoke [directory]
```

Trust this workspace's project-supplied task commands (those set in its
`.plumb/config.toml`), so `plumb build`/`test`/… and the `run_task` tool will run
them. Trust is recorded per workspace **root** in plumb's data directory (never
in the project itself), so a cloned repository can never mark itself trusted.

Trust is **bound to a hash of the trusted command set**: if a task command is
later added, removed, or rewritten (including via `agent_config`), the grant no
longer matches and the command is refused until you re-run `plumb trust` — so an
agent that changes a trusted command cannot have the new command run without a
fresh prompt. A `trust.json` written by an older plumb (the legacy boolean
format) is treated as untrusted and re-confirmed once.

A grant and its revocation both reach sessions that are already open, within a
second or two: the daemon watches the file they are recorded in. A language server
whose project-supplied settings were granted or revoked is restarted. The
exception is `[xcode]`, which is evaluated when a session starts.

`--revoke` removes the workspace's grant instead. A linked git worktree shares
its repository's grant for identical content and has no grant of its own to
remove, so `--revoke` there says the worktree is still trusted and names the
checkout to run `plumb trust --revoke` at.

When the grant sets a `[git]` tier (`allow_writes`, `allow_destructive`,
`allow_push` or `protected_branches`), `plumb trust` also says how far it reaches
beyond this checkout, because consent has to include where it applies: to every
workspace inside the checkout whose own config sets no `[git]` tier, nested
repositories included, and to every linked worktree of the repository, wherever
it is checked out and on any branch. See
[Configuration → `[git]`](configuration.md#git--tiered-git-tool-gating).

When it records trust, `plumb trust` **prints each command it is about to
trust** and flags any that invoke an interpreter with inline code (`bash -c`,
`sh -c`, `python -c`, `node -e`, `perl -e`, `ruby -e`) as arbitrary code
execution by design — review those before trusting. Default- and global-config
commands always run and never need trusting.

The disclosure prints in the shared CLI presentation style — `●` section
headers, `┊` row separators, muted values, warn-coloured warnings — with the
flood-defence ordering unchanged: the key listing is capped and the warnings
are grouped last, so a padded key set cannot scroll the dangerous lines out of
view.

Confirmation is the ❯ **Yes/No selector** — the same selector `plumb stop` and
`plumb restart` use — starting on **No**: press `y` (or move to Yes and press
enter) to grant; `n`, `q`, `esc`, and `ctrl+c` all decline. `--yes` records
the grant without asking and is the only way to grant without a terminal —
non-terminal stdin is refused outright rather than auto-accepted, so a script
or an agent pipeline cannot acquire the grant by side effect.
