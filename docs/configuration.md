# Configuration Reference

Plumb is configured through TOML files and environment variables. Every setting
has a compiled-in default, so plumb works with no config at all — you only set
what you want to change.

To see the configuration plumb actually resolved (and where each value came
from), run:

```sh
plumb config show --workspace .   # values + source provenance
plumb config print                # the resolved config as plain TOML
```

## How configuration resolves

Configuration is built in layers. Each layer overrides only the fields it sets;
everything else is inherited from the layer below.

1. **Compiled defaults** — baked into the binary (`internal/config/config_defaults.go`).
2. **Global config** — the account's `config.toml`: `~/.config/plumb/config.toml`
   on Linux, `~/Library/Application Support/plumb/config.toml` on macOS. It is
   *not* moved by `$XDG_CONFIG_HOME` in the default mode; an XDG base that
   already holds a plumb config is adopted into the service profile by
   `plumb service install` (see [`[daemon]`](#daemon--the-account-wide-service-global-only)),
   and with `[daemon] account_authority = false` it is
   `$XDG_CONFIG_HOME/plumb/config.toml`, falling back to `~/.config/plumb`.
   Held in a live `config.Store` and
   hot-reloaded: an fsnotify watch on the file, the `reload-config`
   control-socket command, and `plumb config reload` each trigger a re-read
   that propagates to every live session. Settings the daemon cannot apply
   live (cache, log format, `[daemon] account_authority`) are flagged as
   restart-needed by `plumb config show` and the `daemon_info` tool. An
   `[lsp.<lang>]` change restarts only the servers it affects (see below).
3. **Project config** — `<workspace>/.plumb/config.toml`. Loaded when a
   connection's workspace resolves and merged onto the global config. A project
   file that sets one field inherits the rest. Hot-reloaded per workspace: the
   daemon keeps one `fsnotify` watch per live workspace on the file itself,
   never on `.plumb` (create, edit, atomic-save, and deletion of the file are
   all picked up; a file created inside an existing `.plumb` within about a
   second) and re-applies the
   merged view to **every** session pinned to that workspace, without a
   reconnect. Deleting the file or breaking its TOML fails closed to the global
   policy. If the OS watcher cannot start or errors, the per-session 30-second
   mtime poll reconciles that workspace and the daemon log says so. A project
   config is read only as a regular file of at most 1 MiB: a FIFO, a device or an
   oversized file is refused, and the workspace falls back to the global policy.
   `plumb trust` and `plumb trust --revoke` do not touch this file, so the daemon
   also watches the trust store and re-applies every live session when a grant is
   recorded or removed.
4. **Environment variables** — highest precedence, in the process that reads them.
   A daemon launched the usual way does not see the variables your client exports;
   see [Environment variables](#environment-variables).

Most sections are **hot-reloaded** without a reconnect: an `fsnotify` watch on
the global `config.toml` (plus the `reload-config` control command and
`plumb config reload`) re-reads the file and re-merges every live session's
project view. `[edits]`, `[walk]`, `[git]`, `[topology]`, `[session]`,
`[memory]`, `[collab]`, and `[semantics]` apply live. A change to a `[collab]`
capability switch (mailbox, cross_project, intents, knowledge_handoff,
peer_awareness) is also announced to the affected sessions on their next tool
result or `session_start`. `[xcode]` is evaluated
once per workspace on the next session, because enabling it may launch trusted
project-sensitive tooling. An `[lsp.<lang>]` change — global or project —
restarts exactly the running servers whose effective config it changes (that
language's, under the roots it governs), each once no call holds it; every other
server and its warm state is left alone. A change to `idle_timeout` or
`max_workspaces` alone is adopted without restarting anything, and a language
turned on with `plumb enable-lsp` stays on across a reload. The restart-bound
exceptions are `[cache]`, `log_format` and `[daemon] account_authority`;
`plumb config show` and `daemon_info` flag those as restart-needed.

## File locations

| Path | Scope | Notes |
|---|---|---|
| `~/.config/plumb/config.toml` (macOS: `~/Library/Application Support/plumb/config.toml`) | Global | The account's config file — not moved by `$XDG_CONFIG_HOME` in the default mode, and not moved by `[daemon] account_authority` either ([why](#daemon--the-account-wide-service-global-only)). Optional — defaults apply if absent. |
| `<workspace>/.plumb/config.toml` | Project | Created next to `.plumb/`; overrides the global layer. |
| `<account data dir>/service.toml` | Global, service-owned | The service **launch profile** — see below. Not a settings file: change it with `plumb service set-*`. |

### The service launch profile

`<account data dir>/service.toml` is the record of the account's one plumb
service: the **executable** a managed launch starts, the **PATH** its language
servers inherit, the resolved **config / data / state / log / cache**
directories, and any XDG base directory the service has explicitly **adopted**.
It is written by `plumb service install`, by `plumb setup` and by the `make
install` target, and changed only through `plumb service set-*`. A package
manager cannot write it: Homebrew runs a formula's post-install step sandboxed,
away from your home, so a Homebrew install records it at `plumb setup`. All of them are idempotent and preserving: they update
the recorded executable and leave your directories, PATH and adopted XDG
settings alone.

It exists because a launch used to mean "whatever binary the calling client
happened to be, with whatever environment it happened to have". A managed launch
now starts the profile's executable with an environment built from the profile
and the account database — `HOME` and `USER` from the account database, `PATH`
from the profile, `XDG_*` only as recorded, the profile's
[`[service.env]`](#the-service-environment-serviceenv), plus the launching
session's locale.
A client's `HOME`, `XDG_*` or `PATH` cannot retarget the daemon, its files or
its language servers, and a client whose environment would have resolved
elsewhere is told so, once (`plumb serve` logs it; where the ignored directory
holds a real `config.toml`, the message names the
`plumb service set-xdg --config-home <dir>` remedy).

#### The service environment (`[service.env]`)

The clean launch environment drops what a corporate or CI machine's tools need:
an HTTP proxy, a custom CA bundle, the ssh-agent socket, private Go module rules.
Those are recorded per account in the profile's `[service.env]` and given to the
daemon, and so to its children (git, the language servers, `run_task`):

```toml
[service.env]
GOPRIVATE = "github.com/acme/*"                                      # a literal
SSH_AUTH_SOCK = { inherit = true, value = "/private/tmp/…/Listeners" } # captured from a shell
HTTPS_PROXY = { inherit = true }                                     # recorded, not set when captured: not passed
```

**Values are captured at configuration time, never at launch.** `plumb service
env set NAME` (bare), `plumb service env refresh` and the first `plumb service
install` read the variable from the shell you run them in and store it. A launch
reads only the profile — never the environment of the client that happened to
start the daemon — because a transient client (a dev container, a session with
a temporary proxy or token) would otherwise freeze *its* values into the one
daemon every later client shares. The cost is that a captured value is frozen:
after a proxy, certificate or agent socket moves, run `plumb service env
refresh` from a shell that has the new value, then `plumb restart`.

- **Corporate proxy** — `http_proxy`/`https_proxy`/`no_proxy`/`all_proxy` (both
  cases) are seeded by the first install; `plumb service env refresh` updates them.
- **Custom CA** — `SSL_CERT_FILE`, `SSL_CERT_DIR`, `CURL_CA_BUNDLE`,
  `REQUESTS_CA_BUNDLE`, `NODE_EXTRA_CA_CERTS` are seeded.
- **ssh-agent** — `SSH_AUTH_SOCK` and `GIT_SSH_COMMAND` are seeded. macOS's
  launchd agent socket is stable across logins; an agent whose socket changes
  per session needs `env refresh` (or a literal pointing at a stable symlink).
- **Private Go modules** — `GOPRIVATE`, `GONOSUMDB`, `GOPROXY` are seeded.
- **Anything else** — `plumb service env set NAME` (captured) or
  `plumb service env set NAME=VALUE` (literal); `plumb service env unset NAME`
  removes one, and the seeding never brings it back.

`plumb setup` records the profile through the same path, so the first setup
seeds too, from the shell it runs in, and prints the names it captured. Seeding
is preserving and happens once: an entry you have is never replaced, and
a name you unset stays unset across upgrades. Upgrades do not re-capture
anything: run `plumb service env refresh` from your own shell after a proxy or
certificate path moves.

`HOME`, `USER`, `LOGNAME` (the account's), `PATH` (`set-path`), every `XDG_*`
(`set-xdg`), every `PLUMB_*` and `TSM_ORIG_*` decide *where* the service is, and
`GIT_DIR`/`GIT_WORK_TREE` would point every workspace's git at one repository, so
they can never be entries: `env set` refuses them with the reason, and the
reader ignores one written by hand (`plumb serve` logs it; `env show` marks it
`IGNORED`). No entry can move the authority, the sockets, the locks or any of
the service's directories. The file is mode 0600, because a proxy URL can carry
credentials; the launcher logs the names it applied, never their values. A
profile `plumb service install` cannot read is replaced, and the old file is kept
beside it as `service.toml.bak`.

**A missing profile is never inferred.** A cold start with no profile fails with
the `plumb service install` instruction: plumb does not fall back to the calling
binary, does not probe a login shell for a PATH, and does not derive directories
from the environment. With `[daemon] account_authority = false` the profile is
ignored entirely and directories resolve from `XDG_*` as they always did.

---

## `[daemon]` — the account-wide service (global only)

| Field | Type | Default | Env | Effect |
|---|---|---|---|---|
| `account_authority` | bool | `true` | `PLUMB_ACCOUNT_AUTHORITY` | Resolve the daemon, its runtime, its state, its logs, its caches and a managed launch from the OS account (and the service profile) instead of this process's environment. **Restart the daemon to apply.** |
| `tool_exec_timeout` | duration | `"10s"` | `PLUMB_TOOL_EXEC_TIMEOUT` | How long one `read_file` call may take, so a stalled network, iCloud or FUSE mount returns an error instead of hanging. `"0"` removes the limit. |
| `write_timeout` | duration | `"30s"` | `PLUMB_WRITE_TIMEOUT` | How long one response write to a client may block before plumb closes that connection. `"0"` removes the limit. |

The two time limits are read when a client connects. A change needs no restart, but
a client that is already connected keeps its old limits until it reconnects;
`plumb restart` makes every client reconnect, except one that runs `plumb serve`
with `PLUMB_PROXY_RECONNECT=0`. The variables also accept `off`.

**On (the default): one plumb service per account.** The runtime directory (the
MCP and control sockets, the pid and version files, the daemon's lifetime lock),
the data, state, log and cache directories, and the executable a managed launch
starts all come from the account database and the service profile rather than
from `HOME`, `XDG_*` or `PATH`. `plumb serve`, `plumb restart` and `plumb web`
therefore start
the *installed* binary, whatever client asked and whatever environment it had;
`plumb service install`, `plumb setup` and `make install` are what record that
profile. A client whose environment would have resolved a global directory
somewhere else is told so once, with the `plumb service set-xdg` remedy.

**Off is an explicit opt-out, and it is narrow.** It changes exactly three
things, and deliberately nothing else:

- **It does** return the runtime, data, state, log and cache directories to the
  environment-derived resolution they had before the account authority existed,
  and it **does** return a launch to the earlier behaviour: this binary, this
  environment, the profile ignored entirely.
- **It does not** stop plumb taking the **account authority lock**
  (`<account data dir>/daemon.authority.lock`) before it serves or starts
  anything, and it **does not** stop a launcher refusing to start a daemon beside
  one that holds that lock. One daemon per account is not configurable: an
  opted-out plumb that finds the authority held attaches to the holder, and a
  second `plumb daemon` started by hand exits instead of serving.
- **It does not** move the config file. The account's `config.toml` stays the
  file plumb reads whichever way the setting is set, because a config directory
  that followed the setting would move out from under it: the next write of the
  global config file — the TUI's settings screen, or your editor — would land in a
  file the next start never read. To serve an existing XDG setup,
  adopt its base into the service profile instead (`plumb service set-xdg`).

`PLUMB_ACCOUNT_AUTHORITY` overrides the file for the process that reads it —
exactly `0`, `false` or `no` (lowercase) turn the authority off, anything else turns
it on — and a
managed launch passes the value it resolved down to the daemon it starts, so a
client and its daemon cannot disagree about where the daemon lives. One case
takes the value from the environment only: a `plumb daemon` started **by hand**
acquires its locks before it reads any configuration (by design — the lock is
what keeps a second daemon from starting), so it uses the compiled default and
the environment at that instant. Start the daemon the usual way (`plumb serve`,
`plumb restart`) for the configured mode to apply.

`[daemon]` is account-wide, so a project `.plumb/config.toml` cannot set it: every
key is forced back to the global value, like `[web]`, `[ui]` and
`agent_config_writes`. A cloned repository must not be able to move your daemon, or
to lift the limits that protect it.

---

## Resetting frozen defaults

Earlier versions of Plumb (prior to v0.17.8) serialized the entire configuration struct when saving settings from the TUI, which could explicitly write compiled-in default values into `~/.config/plumb/config.toml` (for example, `command = []`, `git.protected_branches = ['main', 'master']`, `quality.analysers = ['golangci-lint']`, `topology.exclude_patterns = []`, or `workspace.extra_roots = []`).

Because an explicit setting in `config.toml` overrides built-in defaults, these frozen entries prevent newly shipped default commands or settings from taking effect.

`plumb doctor` checks for these frozen defaults under the **Configuration** section and flags them if found. To reset them and track compiled-in defaults automatically, open `~/.config/plumb/config.toml` and remove the redundant lines that match defaults, or run `plumb config show` to compare your configured values against compiled-in defaults.

---

## Logging (top level)

| Field | Type | Default | Env | Effect |
|---|---|---|---|---|
| `log_level` | string | `"info"` | `PLUMB_LOG_LEVEL` | One of `debug`, `info`, `warn`, `error`. Change a running daemon at runtime with [`plumb log-level`](cli-reference.md#plumb-log-level). |
| `log_format` | string | `"text"` | `PLUMB_LOG_FORMAT` | `text` or `json`. |
| `log_file` | string | `""` | `PLUMB_LOG_FILE` | Empty writes to the daemon log under the OS log dir (`~/Library/Logs/plumb/` on macOS). |

## `[ui]` — TUI presentation (global only)

| Field | Type | Default | Effect |
|---|---|---|---|
| `theme` | string | `"plumb"` | Active colour theme. Set interactively via the TUI **Settings** picker, which persists it here. Applies to the TUI dashboard and the CLI's styled output alike. |
| `path_style` | string | `"compact"` | How workspace folder paths are abbreviated in the Sessions sidebar: `compact`, `truncate-middle`, or `full`. |
| `keys` | table | `{}` | Rebinds TUI keyboard shortcuts — an action-name → key-string map. See below. |

Built-in themes: `nordico`, `darcula`, `dracula`, `gruvbox`, `plumb` (dark);
`github-light`, `solarized-light`, `plumb-light` (light). The `plumb`/
`plumb-light` pair is derived from the project website's own terracotta/sage
palette (`site/index.html`). The theme picker writes the setting live via a
sparse `SetGlobalValue(["ui", "theme"])` that rewrites only the `[ui].theme` key
(preserving the rest of the file and never baking in `PLUMB_*` env overrides);
the whole-file `config.Save` path that other global Settings writes use still
rewrites the file, so user TOML comments are lost on first save there. The
palette catalogue lives in the UI-agnostic `internal/theme` package (hex
strings, no bubbletea import), consumed by both the TUI and the web UI.

### `[ui.keys]` — keyboard shortcuts

Rebind TUI actions by mapping a stable **action name** to a **key string**.
Global config only, like the rest of `[ui]`; project config is ignored. Any
action left unset keeps its default, so an empty or absent table changes
nothing.

```toml
[ui.keys]
quit         = "ctrl+w"   # default ctrl+q
section_menu = "s"        # default /
refresh      = "R"        # default a
nav_up       = "w"        # default up  (the vim alias k stays active)
nav_down     = "s"        # default down (the vim alias j stays active)
```

**Rebindable actions** (the full set):

| Action | Default | What it does |
|---|---|---|
| `quit` | `ctrl+q` | Quit immediately |
| `nav_up` | `up` | Move selection / scroll up |
| `nav_down` | `down` | Move selection / scroll down |
| `page_up` | `pgup` | Page up |
| `page_down` | `pgdown` | Page down |
| `section_menu` | `/` | Open the section selector |
| `panel_next` | `tab` | Cycle focus / tab forward |
| `panel_prev` | `shift+tab` | Cycle focus / tab backward |
| `refresh` | `a` | Refresh sessions and stats |
| `help` | `ctrl+h` | Open the help overlay |
| `rename` | `r` | Rename the selected session |
| `filter` | `f` | Filter the memories list |

**Fixed keys** (not rebindable — a binding onto one is reported and ignored):
`ctrl+c` (interrupt / quit confirmation), `esc`, `enter`, `space`, the vim
aliases `j`/`k`, the section shortcuts `ctrl+1`–`ctrl+5` / `alt+1`–`alt+5`,
`ctrl+t` (theme picker), `c` (copy), `G` (jump to latest log), `[` / `]`
(resize), and `backspace` (filter editing). Rebinding the arrow/named default of
`nav_up`/`nav_down` moves that key but leaves the `k`/`j` vim aliases active.

**Conflict handling** (all reported to stderr at startup and ignored, defaults
left intact):

- An **unknown action name** is warned about (listing the valid actions) and skipped.
- A key that **collides with a fixed key** is warned about (naming the fixed behaviour) and skipped.
- When **two actions request the same key**, the warning names both and the later one — deterministically, the alphabetically-greater action name — is dropped; the earlier keeps the key.
- When a binding **shadows another action's default** (e.g. `refresh = "up"` takes the arrow from `nav_up`), the explicit binding wins, the shadowed action is left with no key, and the displacement is reported. The displaced default then dispatches nothing.

The help overlay (`ctrl+h`) and the Sessions footer render the live keys, so
they always reflect your bindings. Editing `[ui.keys]` from the Settings screen
is not yet supported — edit the global `config.toml` directly for now.

## `[web]` — web UI (global only)

The opt-in, loopback-only web UI launched with `plumb web`. See [Web UI](web.md).

| Field | Type | Default | Effect |
|---|---|---|---|
| `port` | int | `8870` | Loopback TCP port for the web UI. The listener is always bound to `127.0.0.1` only. Read when the listener binds, so a web UI that is already up keeps its port until the daemon restarts. |

Like `[ui]`, `[web]` is read from the global config only and ignored in project
config. `plumb web --port` overrides it for a single launch.

## `[cache]` — session symbol cache

| Field | Type | Default | Effect |
|---|---|---|---|
| `ttl` | duration | `"5m"` | Time-to-live for cached LSP query results. |
| `max_size` | int | `1000` | Maximum cache entries (approximate — enforced per shard). `0` disables the limit (unbounded). Must be ≥ 0. |

## `[edits]` — write-tool safety

| Field | Type | Default | Env | Effect |
|---|---|---|---|---|
| `strict` | bool | `false` | `PLUMB_STRICT_EDITS` | Require every content-authoring write target — `edit_file` and the four symbol-edit tools (`replace_symbol_body`, `insert_before_symbol`, `insert_after_symbol`, `safe_delete_symbol`) — to have been read via `read_file` this session and to be unchanged since: by content (the SHA the read recorded) where there is one, so a rewrite of the same bytes passes and a write that restores the old mtime over different bytes does not, by mtime otherwise. `rename_symbol` is exempt (see below). |
| `rate_limit_per_minute` | int | `120` | `PLUMB_WRITE_RATE_LIMIT` | Sliding-window cap on writes per session. `0` disables. A shared parent budget (keyed by (client, workspace)) caps the combined rate across connections from the same client to one project. |
| `post_write_diagnostics_ms` | int | `300` | `PLUMB_POST_WRITE_DIAG_MS` | Ceiling on how long to wait for the LSP server to re-publish diagnostics after a write; the effective wait adapts down to the server's observed latency. `0` disables. |
| `post_write_cross_file` | bool | `true` | `PLUMB_POST_WRITE_CROSS_FILE` | After a write, compare workspace diagnostics against a pre-write baseline and flag NEW errors the edit introduced in OTHER files (the "edit A silently breaks B" case). The edited file's own diagnostics block keeps priority. |
| `compile_gate` | bool | `true` | `PLUMB_COMPILE_GATE` | With `fail_on_new_errors`, compile a change to `.go` files **before** writing it, and refuse one that does not compile: nothing reaches the disk. A change that compiles then lands without waiting for the language server to confirm it. Set false to check after the write and roll back, as for every other language. See [Compile check before the write](tools.md#compile-check-before-the-write). |
| `post_write_cross_file_settle_ms` | int | `200` | `PLUMB_POST_WRITE_CROSS_FILE_SETTLE_MS` | Bounded grace the cross-file sweep waits, after the edited file's own diagnostics land, for dependent-file re-publishes before comparing. `0` compares immediately. |
| `concurrent_write_skew_ms` | int | `100` | `PLUMB_CONCURRENT_WRITE_SKEW_MS` | Clock-skew allowance for `edit_file`'s concurrent-write detector. Raise on slow/network filesystems. |
| `show_write_diff` | bool | `true` | `PLUMB_SHOW_WRITE_DIFF` | Append a diff of the change to every content-changing write response — `write_file`, `edit_file`, `delete_file`, `rename_file`, `copy_file`, `undo_edit`, `find_replace`, the symbol edits, `move_symbol`, `transaction_apply` and the `.plumb/` writers (`write_memory`, `delete_memory`, `agent_config`, `git_init`). A create renders every line added, a delete every line removed; a rename renders nothing unless it destroyed an existing destination. Set false to return only metadata. A path matching `[history] sensitive_globs` never shows content — it reports `… (diff withheld: sensitive path)` instead. A diff over the response cap is cut at a hunk boundary where it can be and ends with how many hunks are not shown (`… (diff truncated: 11 more hunks not shown; the full diff is in write_history, mode=show)`). |
| `relay_write_diff` | bool | `false` | `PLUMB_RELAY_WRITE_DIFF` | When a write response shows a diff, append one line asking the agent to include that diff in its reply to the user. Emitted once per response, only when content was actually shown (never for a withheld or empty diff). Off by default: the diff is already in the tool result, where the transcript shows it, and asking the agent to repeat it costs output tokens the diff itself does not. Turn it on globally, or for one project, to have the agent surface changes in its own words. An ordinary setting rather than a one-way safety knob. |
| `block_dirty_writes` | bool | `true` | `PLUMB_BLOCK_DIRTY_WRITES` | Refuse a destructive write (`write_file`, `edit_file`, `delete_file`, `find_replace`, `rename_file`, `copy_file`, `transaction_apply`) to a file with uncommitted git changes that plumb did not write this session, unless `dirty_ok: true`. Set false to disable the guard — for a workflow that iterates on uncommitted WIP. Re-editing a file plumb wrote this session is never blocked either way. Inside a git work tree the guard fails closed: when git cannot be asked (missing, or unable to read the repository) the write is refused, with a message saying so, unless `dirty_ok: true`. A conflict-resolution `edit_file` batch on a path git lists as unmerged needs no `dirty_ok`. |
| `fsync` | bool | `true` | `PLUMB_FSYNC` | Fsync-before-ack: fsync the staged temp file before the atomic rename and the parent directory after it, so an acknowledged write (and plumb's own state files) survive a hard crash or power cut. Set false to skip both fsyncs — restores the old behaviour for benchmarks and exotic filesystems that refuse fsync. **Daemon-global** (the only `[edits]` key that is): it gates write primitives shared by every session, so it is resolved from global config (or `PLUMB_FSYNC`) once at daemon start and re-read live on a global reload; a per-project `.plumb/config.toml` override is ignored, because honouring it would let the last workspace to attach set the durability contract for every other live session. |

### Cross-file diagnostics honesty

The cross-file sweep is honest by construction: it only reports a file whose error count ROSE versus the pre-write baseline AND that the language server re-published after the write, so pre-existing errors and untouched files are never mis-attributed; the edited file's own block is unaffected and returned first, and the heads-up hedges the mid-series case rather than claiming "the build is broken".

### Strict mode and `rename_symbol`

`strict = true` asks a single question before every write: *has this session read
the file it is about to author content into?* It therefore covers `edit_file` and
the four symbol-edit tools, all of which write agent-authored text into one named
file.

`rename_symbol` is **deliberately exempt**. It authors no content — the new text
is a single identifier — and the file set is computed by the language server, not
chosen by the agent. Requiring a prior `read_file` of every file in a forty-file
rename would make the tool unusable under strict mode, and requiring it of the
anchor file alone would guarantee nothing, since the rename's ranges are resolved
server-side regardless of what the agent read. The dirty guard
(`block_dirty_writes`) is what protects unreviewed work from a rename.

## `[history]` — write diff history

Plumb records every file change made on an agent's behalf as a timestamped unified diff in a SQLite WAL database (`~/.local/share/plumb/history.db`), linked to its MCP tool call. A sensitive file is recorded as metadata only (path, size and SHA-256), with its content withheld. Every other diff is redacted, compressed with zstd and stored.

| Field | Type | Default | Scope | Effect |
|---|---|---|---|---|
| `enabled` | bool | `true` | Global; a project's value needs `plumb trust` | Whether write history is recorded. When `false`, write tools skip recording entirely. Applies live per call. A project config's value is honoured only once you approve it with `plumb trust`: switching history off would leave no record of what agents wrote in that repository, and switching it on would override your own global choice. |
| `sensitive_globs` | list of string | `[".env", ".env.*", "*.pem", "*.key", "*.p12", "*.pfx", "*.jks", "*.keystore", "id_rsa*", "id_dsa*", "id_ecdsa*", "id_ed25519*", ".netrc", ".npmrc", ".pypirc", "credentials", "credentials.*", "*.tfvars", "secrets.*"]` | Global; a project may only add | Paths whose contents are never recorded in `history.db` and never shown in a write response. A change to a matching file records the path, timestamps and hashes, with the content withheld (`withheld:sensitive`). Each glob is a `filepath.Match` pattern, tried against the file's base name and against its workspace-relative path, so `secrets/*` matches `secrets/prod.yaml`. `**` is not supported. A change matches when its path, its resolved path (through symlinks) or, for a copy or rename, its source matches. A project config's globs are ADDED to the global list; it cannot remove one. |
| `max_content_bytes` | int | `8388608` (8 MiB) | Global | A side larger than this is not read into memory, and the change is recorded by size and hash (`withheld:too_large`). |
| `max_diff_bytes` | int | `4194304` (4 MiB) | Global | The largest diff stored. The limit is on the rendered diff text before redaction and compression. A larger diff is withheld (`withheld:too_large`). |

### Privacy and secret redaction

Diffs written to `history.db` pass through the same redaction plumb applies to generated memories (`internal/redact`), which replaces what it recognises as a secret with a labelled placeholder such as `[REDACTED:aws-key]`. The redaction relies on recognisable shapes: known key formats, and assignments such as `password = ...` or `api_key: ...`. A secret written in free-form prose can slip past it.

For files that are secrets as a whole (credential stores, certificates, private keys), `sensitive_globs` withholds the content entirely, before the change reaches the history queue.

## `[walk]` — filesystem-traversal safety

| Field | Type | Default | Env | Effect |
|---|---|---|---|---|
| `refuse_home_roots` | bool | `true` | `PLUMB_REFUSE_HOME_ROOTS` | Refuse walks rooted exactly at `$HOME` or a protected macOS directory (Desktop, Documents, …) to avoid spurious TCC consent prompts. Subpaths like `~/Documents/MyProject` are still walked. No-op off macOS. |

## `[workspace]` — root-detection fallback

Detection walks up looking for a `.plumb/` marker, a language root marker
(`go.mod`, `pyproject.toml`, …), or a `.git/` directory (since 0.7.20; `$HOME`
excluded). Because any git repo now resolves on its own, `auto_attach` only
comes into play for a directory that is *neither* a git repo *nor* a marked
project.

| Field | Type | Default | Env | Effect |
|---|---|---|---|---|
| `auto_attach` | bool | `false` | `PLUMB_AUTO_ATTACH` | When detection finds no marker at all (no `.plumb/`, language marker, or `.git/`), fall back to a synthetic root (the seed directory). Stats, TUI, and project config work; LSP is unavailable. |
| `auto_attach_persist` | bool | `false` | `PLUMB_AUTO_ATTACH_PERSIST` | Create `.plumb/` at the synthetic root on first attach so later sessions resolve normally. **Implies `auto_attach`.** |
| `allow_dependency_reads` | bool | `true` | — | Allow read/search (never write) to reach the session language's toolchain stdlib + dependency cache read-only (Go: GOMODCACHE/GOROOT; Zig: stdlib + cache; Rust: rust-src + cargo registry; Python: stdlib + site-packages; Swift: SDK; JVM: Gradle/Maven caches). TypeScript is intentionally excluded (node_modules is in-workspace). |
| `extra_roots` | []string | `[]` | — | Additional read-**write** directories, additive to the workspace (`$VAR`-expanded). Honoured from **global** config only (see below). |
| `read_roots` | []string | `[]` | — | Additional read-**only** directories — vendored deps, shared libs (`$VAR`-expanded). Honoured from **global** config only (see below). |
| `discover_siblings` | bool | `true` | — | Also discover the OTHER languages of a root that has one of its own — a `go.mod` repo with `web/tsconfig.json` and a manifest-less `tools/` Python tree reports all three, not Go alone. The root's own language stays the primary; siblings are surfaced, fan out and route. Set `false` for the older single-language attach, which buys back a child walk and a markerless census on every attach. See [Architecture → Workspace detection](architecture.md#workspace-detection). |
| `child_scan_depth` | int | `2` | — | Levels below a markerless `.plumb/` root to scan for language markers in subdirectories (multi-language monorepo). `0` disables. Applies to **marker** discovery only: the markerless-language census is independent of this knob and is not disabled by `0`, because "do not hunt for subproject markers" and "do not look at what this root is written in" are different questions. See [Architecture → Workspace detection](architecture.md#workspace-detection). |

### Per-workspace roots (trusted grants)

`extra_roots` / `read_roots` set in a **project** `.plumb/config.toml` are ignored
— `LoadProject` forces them back to the global value, because a cloned repo is
an untrusted surface and must not be able to widen its own filesystem access the
moment a session attaches. To grant **one** workspace extra roots, add them
manually in the TUI Settings screen under that workspace's scope (Extra roots /
Read roots rows). Such a grant is recorded in plumb's own data dir
(`<DataDir>/workspace_roots.json`), keyed by the workspace root —
**never** in the repo — so a cloned repository can neither write it nor change a
granted path after the fact (the VS Code "workspace trust" model). The grants are
additive to the global config roots and shown by `plumb config show --workspace
<dir>` with a `data-dir grant` source. As with a trust grant, the workspace is the
directory and not one way of writing its path: roots granted through a symlinked
spelling of it (macOS's `/var/...` for `/private/var/...`, or a link to the
checkout) apply when it is attached by the real path, and the reverse. A grant
remembers the directory its spelling named when it was recorded and applies only
while the spelling still names it, so a link pointed somewhere else does not lend
its read-write roots to the new target; clearing the roots through the directory
they were granted for, or through the link, removes the grant. A grant recorded
before plumb remembered the directory is found by where its spelling points now,
until the next time its roots are set or cleared. Reading never rewrites the file;
setting or clearing a root through either spelling changes the one record the
workspace has.

The workspace boundary itself is enforced per-connection by a **`PathPolicy`**
(`internal/tools/pathpolicy.go`): an allowlist of roots tagged read-only or
read-write. The detected workspace is always read-write; `extra_roots` add
read-write roots; `read_roots` (and, with `allow_dependency_reads`, the session
language's toolchain stdlib + dependency cache) add read-only roots. Read/search
tools admit any allowed root; write tools demand read-write, so a write outside
the workspace is refused by construction.

## `[git]` — tiered git-tool gating

The `git` tool's read tier always runs. Higher tiers are gated here; destructive
and network calls additionally require `confirm: true` per call.

> **Per-workspace trust required.** `[git]` is a safety policy, so a project's
> `.plumb/config.toml` may set it only for a workspace you have approved with
> `plumb trust` — a cloned repository would otherwise grant itself history
> destruction and pushes with your credentials the moment a session attaches.
> Until then the whole block falls back to your global config, and `plumb doctor`,
> `plumb config show` and `session_start`'s git-policy section all report which
> keys are being ignored. See [Project-config trust](#project-config-trust).

**Inherited tiers, and narrowing.** The *tier set* is the three `allow_*`
switches and `protected_branches`, and it is inherited whole or not at all. A
workspace whose own config sets no part of it takes the whole set from the
nearest project config *above* it, when that config is trusted and sets part of
the set. A worktree checked out inside a trusted superproject
(`super/wt-12`) therefore pushes exactly as a session pinned at the superproject
would. Failing that, it takes the set from a trusted checkout of its own
repository (a linked worktree's main checkout, found through its trust record).
Only the nearest config above counts: one that is untrusted, or sets no tier,
passes nothing on. A workspace whose own *trusted* config sets any part of the
set keeps its own set, filled from the global config, and inherits nothing:
mixing keys from two configs could pair one config's `allow_push` with
another's shorter protected-branch list. An *untrusted* config may still
**narrow**, because narrowing grants nothing: `allow_* = false` closes that
tier, and the names in `protected_branches` are added. It can never open a tier
or shorten the list. `[git] env`, `commit_trailer` and the timeouts are never
inherited.

`session_start` names the source (`Git: … (inherited from <dir>)`, and
`INHERITED`/`NARROWED` lines in the full packet), and `plumb config show`
labels an inherited tier with its source directory. The inherited set is read
when the workspace's config is resolved: at attach, and when its own config,
the global config or the trust store changes. Granting or revoking the
ancestor's config therefore reaches a live inheriting session; an edit to the
ancestor's config alone does not until then. An ancestor's narrowing protects only the workspaces whose own config
loads: a workspace with an unparseable config falls back to the global config,
so an ancestor cannot lock the workspaces below it down. Grant less globally
for that.

The tiers are the pinned workspace's for every call, whatever `repo` the call
names: `repo` chooses where git runs, not which config decides. A refusal from a
disabled tier on a call aimed at another repository says so, and says to pin that
repository with `session_start` to use its own policy.

| Field | Type | Default | Env | Effect |
|---|---|---|---|---|
| `allow_writes` | bool | `true` | `PLUMB_GIT_ALLOW_WRITES` | Safe-write tier: `add`, `commit`, `switch`, `merge`, `branch`/`tag` create, `stash` push/pop, and `rebase <upstream>`/`--onto`/`--continue`/`--abort` on a branch that is not protected and whose replayed commits no other remote branch holds, run with `rebase.updateRefs`, `rebase.autoStash` and `rebase.rebaseMerges` forced off (see [`git`](tools.md#git)). |
| `allow_destructive` | bool | `false` | `PLUMB_GIT_ALLOW_DESTRUCTIVE` | Destructive tier: `reset`, `clean`, `checkout`, `restore`, every other `rebase` (`-i`, `--skip`, `--quit`, other options, or failed evidence), `revert`, `cherry-pick`, `merge --abort`/`--quit`, `switch -C`/`checkout -B`/`tag -f` on an existing ref (or on any name that is not a plain new one given once; on a new plain name they are writes), every forced `branch` form (`-f`, `-M`, `-C`, `-D`) whether or not the branch exists, branch/tag delete, `stash` drop. Also needs `confirm:true`. |
| `allow_push` | bool | `false` | `PLUMB_GIT_ALLOW_PUSH` | Network tier: `push`, `fetch`, `pull`. Also needs `confirm:true`. |
| `protected_branches` | []string | `["main", "master"]` | — | Branch names that may never be force-pushed, even with `allow_push` + `confirm`, and that a `rebase` never rewrites or moves at the write tier (a tag of the same name does not change that). A force-push refspec is compared without regard to case, since the remote may not tell `Main` from `main`; the checked-out branch of a `rebase` is compared without regard to case only where the repository sets `core.ignoreCase`. |
| `commit_trailer` | bool | `false` | `PLUMB_GIT_COMMIT_TRAILER` | Stamp each plumb-mediated commit with a `Plumb-Session: <session-name>` trailer, attributing it to the authoring agent session. **Requires git ≥ 2.32** — `git commit --trailer` does not exist on older git, and plumb runs no version probe, so enabling this against an older binary fails every commit issued through the tool. Attribution is queryable without it — `workspace_sessions` lists recent commits per session either way. |
| `env` | table | `{}` | — | Environment variables set on the git child process. See [The git child's environment](#the-git-childs-environment) below. |
| `write_timeout` | duration | `"10m"` | `PLUMB_GIT_WRITE_TIMEOUT` | How long plumb waits for an index/ref-mutating git child before killing it. See [When plumb stops waiting](#when-plumb-stops-waiting) below. |
| `detach_after` | duration | `"45s"` | `PLUMB_GIT_DETACH_AFTER` | How long a write/destructive git **call** waits before returning "still running in the background" and letting the child finish. See [When the call stops waiting](#when-the-call-stops-waiting) below. |

### When plumb stops waiting

A write- or destructive-tier git child is decoupled from request and daemon
cancellation, so that a shutdown mid-commit lets git finish rather than
stranding a half-written index. Something still has to bound it, and
`write_timeout` is that bound.

The bound was previously a hardcoded two minutes, described in the source as
"generous enough for a slow pre-commit hook". That is false on any machine where
several agents share one toolchain: a hook running `golangci-lint` queues behind
a peer's run on the same shared cache, and those waits have been observed to
exceed ten minutes on plumb's own repository.

**A wrong bound is expensive in both directions**, which is why this is a knob
rather than a better constant. Too short kills a hook that was going to succeed.
Too long leaves a wedged child holding the per-repo lock, so every other git
operation on that repository queues behind it. There is deliberately **no value
that disables the bound** — an unbounded child is the failure this exists to
prevent.

**When it fires, plumb says so.** A killed child exits signalled, which git
reports as exit code `-1`; plumb used to render that as an ordinary git failure
under a remediation stating that no plumb setting changes the outcome. That
inverts the truth — plumb's own bound caused it, and this is the setting. The
timeout is now reported as plumb's, names the elapsed bound, and points here.

It is trust-gated for the same reason as the rest of `[git]`: shortening it is a
denial of service on every commit, and lengthening it lets a hostile hook hold
the repository lock. Neither is a choice a cloned repository's
`.plumb/config.toml` should make unasked.

### When the call stops waiting

`write_timeout` bounds the git child; `detach_after` bounds the **call**. They
differ because the MCP client has a timeout of its own — commonly 60 seconds —
and a pre-commit hook can easily outlast it. When one did, the client reported
`Request timed out` while the commit carried on inside the daemon and landed a
minute later: a caller that believed the error retried, collided on
`.git/index.lock` or, once the lock cleared, committed the same change twice.

With `detach_after` (default `45s`, below that client timeout) a write- or
destructive-tier call that is still waiting at the deadline — on the child, or
on the per-repository lock in front of it — stops waiting. A child that is
running is **not killed** (that strands `index.lock`); the call returns a
success result saying the operation is **still running in the background**,
with the child's pid, when it started and the HEAD at that moment. Until it
finishes:

- every further write, destructive or network call on that repository is
  refused with that explanation, and nothing is run;
- reads (`status`, `log`, `diff`, …) keep working and carry a note that the
  operation is still in flight. A read passed `wait: true` waits up to
  `detach_after` for the operation to finish and leads with its outcome, so a
  caller repeats one call instead of polling.

Once it has finished, the next `git` call from each session leads with the
outcome — `landed as <sha> <subject>`, or `FAILED` with git's and the hook's
output. A call whose wait for the per-repository lock reaches the deadline runs
nothing and says so.

A write passed `wait: true` is not detached at all: the call is held open for the
real result, up to `write_timeout`, and reports progress every 15 seconds to a
client that asked for it. Use it when a hook is known to be slow and the client's
own timeout allows.

`0` means the default. A value at or above `write_timeout` never detaches, which
restores the old wait-it-out behaviour. It sits in `[git]`, so a project value
needs `plumb trust` like the rest of the block.

### The git child's environment

The daemon is long-lived and its environment is whatever started it — a login
shell, an editor, a launchd job. Everything it spawns inherits that verbatim,
including the `git` process that runs **your repository's hooks**. When the
inherited environment is wrong for the repository, the hook is what breaks:

```toml
[git]
env = { GOWORK = "off" }
```

That example is the motivating one. Go discovers a workspace by walking *up*
from the process's working directory, and plumb runs git with `cwd` set to the
repository root — so a `go.work` above a git worktree or submodule silently
swallows the module, and a pre-commit hook running `go build ./...` fails on
every commit. Before this knob the only way out was to leave plumb and run
`GOWORK=off git commit` in a shell.

**It extends, it does not replace.** Entries are applied on top of the inherited
environment, so `PATH` (git finding its own subcommands), `HOME` (`~/.gitconfig`,
`known_hosts`) and `SSH_AUTH_SOCK` (authenticating a fetch or push) survive
untouched. An entry whose name is already present replaces that value — that is
the point, `GOWORK = "off"` has to beat an inherited `GOWORK`. There is no way to
*unset* an inherited variable; setting a name to `""` sets it to the empty
string. With no entries the child inherits as it always did, apart from the
non-interactive defaults under **Editors** below and the one automatic `GOWORK`
decision described next.

**`GOWORK` is decided per repository, so the example above is rarely needed.**
A static `GOWORK = "off"` is project-wide, and the main checkout of a Go
repository legitimately *needs* its `go.work`. The case that breaks is a git
**worktree** — the recommended way to isolate an agent — under an enclosing
`go.work` that lists the main checkout's directory for the module, not the
worktree's. From the worktree, workspace mode has nothing that works: `./...` is
refused (`pattern ./...: directory prefix . does not contain modules listed in
go.work`), and the module's own import path resolves to the *main checkout's*
copy. So before it spawns git, plumb finds the `go.work` the way `go` does and
adds `GOWORK=off` to **that one child** when all of these hold:

- no `GOWORK` is set for the child — not in its environment (inherited, or under
  `env` here, whatever the value, including empty or `auto`), and not in the two
  files `go` also reads for it: the `go env` file (`GOENV`) and the toolchain's
  `$GOROOT/go.env`;
- a `go.work` is found walking up from the repository root, and it parses the way
  `go` parses it;
- a `go.mod` is found at or above the repository root and no higher than that
  `go.work`'s directory;
- that module's directory is not a `use` directory, and no `use` directory sits
  inside it;
- **another** `use` directory declares the **same module path** — the workspace
  has a different copy of this very module, so workspace mode here can only refuse
  or build that copy.

Paths are compared the way `go` compares them: lexically, from the directory the
child runs in, so a `use ./alias` whose link points at the module does not count
as listing it (to `go` it does not). A module the `go.work` simply does not list,
with no copy of itself listed, is left alone: workspace mode still resolves the
listed modules by import path there (`go run example.com/devtools/cmd/lint`), and
switching it off would break that. The main checkout, or any worktree the
`go.work` lists, never gets `GOWORK=off`.

It never overrides a choice, and every doubt leaves the environment alone: no
`go.work` above, no `go.mod` below it (a monorepo whose module is in a
subdirectory is not recognised), a `go.work` or `go.mod` that cannot be read or
parsed, or one that is not a regular file — a `go.work` committed as a link to a
device is left alone rather than read. The one cost, stated: a hook that relies on
a tool listed only in the workspace (`go tool x` with the `tool` directive in a
separately listed tools module) loses it under `GOWORK=off`. Such a repository
sets `GOWORK` under `env` here, which is then used as is. A failed git command
that ran with the automatic `GOWORK=off` says so, and names this setting.

When plumb gives the child an environment of its own — this `env` table, or the
automatic `GOWORK=off` — it also sets `PWD` to the directory the child runs in.
`os/exec` does that only for an inherited environment, and without it a hook saw
the daemon's own `PWD` (`/` for an auto-spawned daemon), which a `$(PWD)` in a
Makefile or a script reading `$PWD` would trust.

The same decision is made for the stored `[tasks.<lang>]` commands `run_task` and
`mutation_test` run, keyed on the directory the command runs in, and `run_task`
reports it, and for the Go language server (see [The Go language server and
`GOWORK`](#the-go-language-server-and-gowork)). It is not made for
`run_command`, whose commands are the agent's own — one of them may be exactly
the `go work use .` that fixes a workspace.

It applies to the git process plumb runs on your behalf — the one that runs
hooks and can open an editor. The auxiliary read queries around it (`ls-files`,
`log -1`, `rev-parse`, `diff --cached`) are plumbing whose output plumb parses,
and deliberately keep inheriting.

**A project's entries compose with your global ones**, the way every other
setting in this file does: the project's value wins for the names it sets, and a
global entry it does not mention survives. Any of the three TOML spellings gives
the same result — `env = { X = "y" }` under `[git]`, a `[git.env]` sub-table, or
a `git.env.X = "y"` dotted key. (TOML's own unmarshalling does not: an inline
table replaces a map where the other two merge into it. plumb normalises that,
so a project cannot drop one of your global entries by choosing a spelling.)

> **This is a capability, not a preference, and it is gated as one.** A git
> child's environment can name commands git will run — `GIT_SSH_COMMAND`,
> `GIT_EXTERNAL_DIFF`, `GIT_PROXY_COMMAND` and `GIT_PAGER` all do, and
> `GOFLAGS=-toolexec=…` reaches any `go` a hook invokes. It lives inside `[git]`
> so it inherits that block's per-workspace trust boundary exactly: a cloned
> repository's `.plumb/config.toml` cannot set it until you have approved that
> exact content with `plumb trust`, and `plumb trust` discloses the variables and
> their values. Note that no allowlist of "safe" variable names is offered as a
> substitute — the dangerous set is open-ended and reaches into other tools'
> variables entirely, so the trust boundary is the whole mechanism.

**Editors and prompts.** plumb runs git with no terminal and nobody to type
into one, so it gives every git child three variables of its own:

| Variable | Value | Effect |
|---|---|---|
| `GIT_EDITOR` | `true` | `rebase --continue`, `cherry-pick -e`, `revert --edit` and the like keep the message git prepared, as `--no-edit` would. A verb with no prepared message (`tag -a` without `-m`) gets an empty one, which git refuses. |
| `GIT_SEQUENCE_EDITOR` | `true` | `rebase -i` runs the todo list git wrote, unchanged. |
| `GIT_TERMINAL_PROMPT` | `0` | An HTTPS credential prompt fails instead of waiting. |

Before these, such a verb launched `core.editor` and failed (`cannot exec
'/usr/local/bin/nvim'`) or waited on it, holding the repository's git lock.
They replace an **inherited** value — unlike `GOWORK`, whose inherited value is
used as is — because a `GIT_EDITOR` in the daemon's environment is the
interactive editor of whatever shell started it, the one thing that cannot run
here. A value under `env` here is a choice about plumb and wins; to run a
non-interactive editor script of your own:

```toml
[git]
env = { GIT_EDITOR = "/path/to/write-message.sh" }
```

If an editor configured there does wait on a terminal, plumb still does not
hang on it: the child wait is bounded (5s past the
child's exit), and cancellation kills the whole process group rather than the
direct child alone. If a process the command started outlives git while still
holding its output pipes, plumb stops waiting and says so — quoting git's own
output, so you can see whether the operation completed.

**Bare repositories.** Every git child plumb starts, the auxiliary read queries
included, also runs with `safe.bareRepository=explicit`, passed as one more
`GIT_CONFIG_COUNT` entry appended to any already set (one inherited or under
`env` here is extended, not replaced). git then refuses a bare repository it
would only have found by walking up from its working directory, and still opens
one named with `--git-dir`; a repository's own config cannot turn the setting
off. git before 2.38 ignores it. Commands a project task (`run_task`) or
`run_command` runs are the user's own and are not changed. See
[Threat model → A3](threat-model.md#a3--prompt-injection-steering-the-agent).

Ambiguous subcommands (`checkout`, `switch`, `restore`, `branch`, `tag`,
`stash`) are classified by their arguments and biased towards the higher tier —
e.g. `checkout -b` is a write but any other `checkout` is destructive, and
`restore --staged` is a write but `restore --worktree` is destructive. `add` and
`commit` are typed (only `commit -m <message>` / `add -- <files>` ever run, so
`--amend`/`--no-verify`/globs are unreachable; pre-commit hooks always run). A
denylist rejects global flags that would reconfigure git (`-c`/`-C`/`--git-dir`/
`--work-tree`/etc.), and no shell is involved; output is capped (200 lines for
`log`/`blame`, 100 KiB overall). See
[Tools → `git`](tools.md#git) for the full behavioural contract.

## `[quality]` — post-write code analysis

**Global only.** The runner is built from your global config when a session
attaches, so a `[quality]` block in a workspace's `.plumb/config.toml` is parsed
and then never read. The TUI Settings pane says so: a quality row set at a
workspace scope renders with the ⁶ *set here, not in effect* mark rather than
the ⁴ override mark, and editing one tells you to set it in the Global scope.

| Field | Type | Default | Effect |
|---|---|---|---|
| `enabled` | bool | `false` | Run offline analysers against changed files; findings appended to write responses. |
| `mode` | string | `"background"` | `background` (findings on the next request) or `sync` (block up to `timeout_ms` and append inline). |
| `analysers` | []string | `["golangci-lint"]` | Which analysers to run, **by name** — see the table below. An entry plumb does not recognise is skipped, and named in the daemon log and in `plumb doctor`. |
| `bin` | table | `{}` | Optional per-analyser executable override, keyed by the same name: `[quality.bin] ruff = "~/.local/bin/ruff"`. `~` and `$VARs` are expanded. Global only, and never settable by a project — it names a program plumb runs. |
| `timeout_ms` | int | `2000` | Per-analyser run cap. |
| `max_findings_per_file` | int | `5` | Cap on findings appended per file. |

### Recognised analysers

Entries are **names, not paths**. A path is refused — that closure is what keeps
this key from being a way to name an arbitrary program — and if its basename is
a name plumb knows, the refusal says which name to use instead.

plumb runs two of them today. The rest are recognised so that "plumb has no
adapter for this" is something it can tell you, instead of an entry that
disappears:

| Name | Language | |
|---|---|---|
| `golangci-lint` | go | **runs** |
| `ruff` | python | **runs** |
| `staticcheck` | go | recognised, no adapter |
| `mypy`, `pylint` | python | recognised, no adapter |
| `eslint`, `biome`, `oxlint` | typescript / javascript | recognised, no adapter |
| `clippy` | rust | recognised, no adapter |
| `ktlint`, `detekt` | kotlin | recognised, no adapter |
| `checkstyle` | java | recognised, no adapter |
| `swiftlint` | swift | recognised, no adapter |
| `shellcheck` | bash | recognised, no adapter |
| `clang-tidy` | c / c++ | recognised, no adapter |
| `rubocop` | ruby | recognised, no adapter |
| `phpstan` | php | recognised, no adapter |
| `luacheck` | lua | recognised, no adapter |
| `hadolint` | dockerfile | recognised, no adapter |
| `tflint` | hcl | recognised, no adapter |
| `sqlfluff` | sql | recognised, no adapter |
| `yamllint` | yaml | recognised, no adapter |
| `markdownlint` | markdown | recognised, no adapter |
| `stylelint` | css / scss | recognised, no adapter |
| `taplo` | toml | recognised, no adapter |

The source of truth is `internal/quality/registry.go`.

### Finding the binary

An analyser needs its executable. plumb looks at `[quality.bin]` first, then
`PATH`, then the directories that language's package manager installs into —
`$GOBIN`, `$GOPATH/bin`, `~/go/bin` for Go tools; `$VIRTUAL_ENV/bin` and
`~/.local/bin` for Python ones.

That fallback is not a nicety. The daemon inherits the environment of whichever
`plumb serve` proxy started it, which frequently lacks `~/go/bin` or
`~/.local/bin` even when your shell has both — so a `go install`ed or
`uv tool install`ed linter that works fine in your terminal is invisible to a
PATH-only lookup.

If a binary is found nowhere, writes still succeed, findings are simply absent,
and the daemon log says so **once** rather than leaving you to wonder.
`plumb doctor`'s **Dev Tools** section lists every configured analyser with its
language and resolved path, or the reason it will not run.

## `[topology]` — semantic index

| Field | Type | Default | Effect |
|---|---|---|---|
| `enabled` | bool | `true` | The persistent SQLite/FTS5 semantic index at `<workspace>/.plumb/topology.db`. On by default; set `false` to opt out (per-project or global). The index is created on first attach — the one case where plumb materialises `.plumb/`. See the [Topology guide](topology.md). |
| `resync_on_attach` | bool | `false` | Force a full resync each time the workspace attaches. |
| `exclude_patterns` | []string | `[]` | Extra path globs the indexer and the file watcher skip, **on top of** the hardcoded skip list (`vendor`, `node_modules`, `testdata`, `dist`, `build`, `__pycache__`, every dot-directory) and the tree's own `.gitignore` / `.ignore`. Since those cover generated and ignored trees already, this exists for the case they cannot express: a vendored or generated tree the repository **tracks on purpose**. Globs use the same syntax as `find_files` — a pattern containing `/` matches the workspace-relative path (`third_party/**`), one without matches a base name at any depth (`*.pb.go`), and `**` spans path components. A pattern that matches **every** path is refused — the write fails, naming the pattern — rather than honoured, because it would empty the index while every query still reported success; use `enabled = false` to turn the index off. The check is a probe through the matcher itself, not a list of spellings, so `**`, `**/**`, `**/**/*` and `?*` are all caught, as is a pattern made of wildcards alone (`*/**`) that names no tree at all. **Gated on `plumb trust`**: a pattern keeps named files out of the index while the rest of it stays healthy, so a cloned repository could hide a file from `topology_search`, `topology_explore`, `topology_affected` and `workspace_search` — every one of which would then answer successfully about a tree with a hole in it. Your global value stands until you approve the project's. |
| `max_file_size_bytes` | int64 | `524288` (512 KiB) | Largest file considered for extraction. `0` uses the default. |
| `extract_timeout_seconds` | int | `10` | Longest one file's parse may take before it is abandoned, recorded as a file error, and the indexer moves on. Bounded by a built-in 2-minute ceiling: this setting can LOWER the bound but not remove it, because an unbounded parse can wedge the single indexer worker permanently. `0` means "use the ceiling", not "unbounded". Size caps bound how much source a grammar sees, not how long it spends: a pathological error-recovery path can burn tens of seconds on a small file, and the indexer runs one worker, so that would stall the whole index. |
| `resync_batch` | int | `100` | Files the full resync extracts before pausing, to throttle CPU. `0` disables pacing. |
| `resync_pause_ms` | int | `25` | Pause (milliseconds) after each `resync_batch` files. `0` disables pacing. |
| `resync_interval_minutes` | int | `60` | Periodic full-resync **fallback**, used only when `watch = false` or the platform watcher cannot start; suppressed while the watcher is live. `0` disables. |
| `index_worktrees` | bool | `false` | Also index, and watch, the workspace's linked git worktrees (`git worktree add`, of its repository or of one of its submodules). Off by default: each is a second full copy of the tree, and agents create and remove them by the dozen. Only a worktree git's own bookkeeping verifies (its `commondir` and back-link) is left out; submodules always stay. With it off, the OS watcher the index shares with the language servers drops every event inside such a worktree; with it on, the index uses a watcher of its own. |
| `watch` | bool | `true` | OS-level file watching (`internal/fswatch`: FSEvents on macOS, inotify on Linux; other platforms fall back to `resync_interval_minutes`): re-index a file the instant it changes on disk, whoever changed it — this agent, another agent, or your editor. Replaces time-based polling; a mass change (e.g. `git checkout`) coalesces to a single paced resync via the bounded queue + overflow path. Set `false` to fall back to `resync_interval_minutes`. |

Note the two different meanings of `0` in this table: `max_file_size_bytes = 0` means *use the default*, and `extract_timeout_seconds = 0` means *use the built-in 2-minute ceiling* -- it no longer disables bounding entirely, since an unbounded parse can wedge the indexer.

`topology.db` (+ `-wal`/`-shm`) is auto-added to `<workspace>/.plumb/.gitignore`,
and `.plumb/` itself is excluded from watching. Per-project `[topology]` config
is honoured on attach and re-applied on reload. Only the full resync walk is
paced; write-triggered upserts are never delayed.

## `[session]` — idle detection & eviction

| Field | Type | Default | Env | Effect |
|---|---|---|---|---|
| `idle_threshold_minutes` | int | `30` | — | How long after the last tool call a session is shown idle (a `~` marker) in the TUI Sessions panel. Cosmetic. |
| `eviction_ttl_minutes` | int | `60` | — | How long after the last tool call the daemon force-closes an idle connection — reclaiming a `plumb serve` whose agent silently disconnected but kept its stdio pipe open. A reaper checks every 5 min (fixed). `0` disables eviction. Read live (hot-reloaded). |
| `persist_state` | bool | `true` | `PLUMB_PERSIST_SESSION_STATE` | Persist a connection's session state (pinned workspace, strict-mode read-tracking, session identity) to disk so it survives a daemon restart/upgrade transparently, instead of resetting on reconnect. Identity recovery requires it: with no durable record there is nothing that proves which session a reconnecting proxy continues, so it comes back as a new one. |
| `persist_state_ttl_minutes` | int | `1440` | — | How long the EXPENDABLE persisted state (read-tracking, the pinned workspace and the rest of the routing state) of a serve that is **gone** is kept after it was last seen before it's discarded, all of it at once. A connected serve's state never expires, however old. It does **not** apply to the durable identity record, which is retained regardless of age — see below. |

Global or per-project; no environment override except `persist_state`. Activity is a tool call: the session file's mtime is advanced after each call (`session.Touch`) and read back as the last-seen time.

`persist_state` (default on; env `PLUMB_PERSIST_SESSION_STATE`) makes a **daemon restart transparent to a connected agent**. Everything is written to `session_state.db` (in the data dir, beside `stats.db`) and keyed by a stable proxy session ID that `plumb serve` generates for itself, injects into the `initialize` handshake `_meta`, and replays on every reconnect. That ID is a 122-bit secret plumb never writes to a session file, a log line, or any tool result — presenting it is evidence of being the same serve process, which is what makes the record an authorisation rather than a hint.

What is stored divides into two kinds with **opposite expiry rules**, and the distinction is the point:

- **Expendable state** — strict-mode read-tracking and the routing state: the pinned workspace (the connection's and each agent's, with who chose it and whether it arrived only as an unverified replay), the agent identities the connection committed, their declarations and refused declarations, and whether the pin was contested. Losing it costs a re-read or a re-declaration, so it expires, but by the serve and never by the row: `persist_state_ttl_minutes` (config-only, default 24h; `0` disables pruning) bounds how long the state of a serve proxy that is gone lingers. The retention rule: every 5 minutes the idle reaper first stamps every connected serve as seen now (`connection_state.last_seen_at`, which a serve's reconnect also stamps), then reclaims the expendable rows of a serve that is not connected, has not been seen within the TTL, and has written no row within it. A serve is reclaimed **whole or not at all**, and **a connected serve's rows are never reclaimed**, however old: a pin is written once and held for as long as the conversation works, and deleting one fact by its age while keeping the others would rebuild, after a restart, a routing state the connection never had. Nothing is pruned at daemon start: no surviving serve has reconnected yet, so a live serve cannot be told from a dead one. The reaper's first pass, 5 minutes after start, comes after they have (a serve retries within seconds), and a serve between connections at that moment is still within the TTL of its last stamp. A gone serve's state is therefore reclaimed within 5 minutes of the TTL elapsing since it was last seen, once the daemon has stayed up for 5 minutes (a daemon restarted more often than that, such as one in a crash loop, never prunes). It is independent of `eviction_ttl_minutes` (eviction must not delete state a reconnect may rehydrate). Rehydration is **safe by construction**: a restored read still passes `checkStrictRead`'s on-disk `os.Stat`+mtime comparison, so it can only satisfy an unchanged file, never bypass a dirty-file check. Read-tracking is scoped by `(proxy session, workspace)`, so a re-pin to a different project never resurrects the old project's reads.
- **The durable identity record** — the connection's internal session ID, its current name, and its authorised external-conversation linkage. This is **never expired by age**. Deleting it would not degrade a session, it would fork one: the surviving proxy comes back as a stranger under a new ID and name, and mail addressed to the old one is orphaned. Elapsed time is no evidence that a serve process died, and a sweep can find a surviving serve between connections, with nothing to exempt it — so retention is a property of the record, not of a live-session exemption list. The cost is one small row per proxy session, kept indefinitely, whose **name stays reserved** so no new session can be handed it. Reclaiming one would need explicit retirement semantics (proof the serve is gone, not a guess from age), which plumb deliberately does not invent.

On reconnect the fresh daemon resolves the identity from that record and RESUMES it — same internal session ID, same name, same linkage — before any tool is served, and states the outcome in the `initialize` result's `_meta` so the proxy can report it accurately rather than guess. Stats, memories and collab therefore see one continuous identity. No extra `session_start` is needed, and recovery does not depend on the caller having named a workspace, linked a conversation, or made any tool call at all.

Authorisation is the record and nothing else. A plumb session ID or a session name is **disclosed** to clients, so presenting one is a claim, never proof; only the proxy secret selects a record. When the identity cannot be resumed — a predecessor connection still detaching, or a genuinely different live owner — the session says so (a `degraded` outcome), runs under a temporary identity, and **leaves the record untouched** so the next reconnect tries again. A session that holds the predecessor's name in that state additionally inherits the predecessor's ID as a second mailbox identity, so bound mail still reaches it; that grant too comes only from the proxy secret, never from answering to a name, which is what keeps `addressee_id` a real boundary.

With `persist_state` off there is no durable continuity at all, and plumb says so rather than implying otherwise: the reconnect note reports that this connection has no durable identity, and its name and ID are new. Nothing is written, and — equally — nothing is enforced: name reservations are ignored, because with the feature off no session could ever reclaim one, and an opt-out that kept the cost while removing the benefit would be worse than not having the feature.

With `persist_state` off a shared connection's routing does not survive a daemon restart either: nothing records which conversation chose the pin or which conversations were using the connection. The serve still replays the pin, and on a client that is not under the shared-connection rules the first conversation to call afterwards is the only one the connection has seen, so it adopts that pin, whoever chose it. **A client that runs several conversations over one serve must keep `persist_state` on, or run `plumb serve --multiplexed`** (below); Claude desktop is recognised by name and gets the rules either way. The same holds, with persistence on, for a serve that stayed away longer than `persist_state_ttl_minutes`, except that a replay with no row behind it is then recorded as nobody's conversation, so no conversation adopts it and each must name its workspace again. A daemon that cannot open `session_state.db` at all applies the shared-connection rules to every serve that reconnects, since it cannot tell which connections were shared. That holds identified agents to the workspace each names; a call with no identity is not held, since nothing records who chose the replayed pin or which identities armed the anonymous-write gate, so it resolves against and may write to the replayed pin, as before this release.

The reservation half reads the **global** setting only. `persist_state` is a preference-class key, so a project's `.plumb/config.toml` may set it untrusted — acceptable while it governs how sticky a connection's own state is, and not once it also governs a guard that protects OTHER sessions' names. A repository could otherwise ship three lines of config that let the session attached to it take a name reserved for someone else, and receive the mail addressed to that name. A project setting still applies to everything else `persist_state` covers.

### Shared-connection rules (`plumb serve --multiplexed`)

Some clients run several conversations over one `plumb serve`: Claude desktop
serves every chat and Code tab over one connection. On such a client plumb
applies the shared-connection rules from the first call:

- every conversation works on a pin of its own, and one that has not named its
  project works on none;
- a pin nobody chose (the client's roots) belongs to no conversation;
- a `/clear` marker never hands the connection to the conversation it began;
- an unstamped `session_start` never takes the connection's linkage, and with
  it the linked conversation's name and mail;
- a call with no identity is treated as another conversation: on a pin a
  conversation chose it is refused, with the remedy and no project named.

plumb recognises Claude desktop by its client name (the `local-agent-mode-`
prefix). Any other client gets the one-conversation rules, which suit a client
that runs one conversation per `serve` (the Claude Code CLI). A client that does
multiplex but is not recognised, including Claude desktop under a changed
client name, MUST force the rules on in its server entry. Without the flag such
a client gets the one-conversation rules, under which an unstamped
`session_start` that relinks the connection takes over the connection's pin, as
a one-conversation client is meant to; on a multiplexing client that pin is
another conversation's.

```json
{ "command": "plumb", "args": ["serve", "--multiplexed"] }
```

or set `PLUMB_MULTIPLEXED=1` in the server entry's `env`. The setting travels
in the `initialize` handshake (`_meta` key `dev.plumbkit/multiplexed`), so it
applies per connection and survives a reconnect of that `serve`. It is not
persisted anywhere else: a `serve` relaunched without the flag (or the variable)
falls back to recognition by client name. It only tightens isolation:
nothing in it can relax a rule, so a client that sends the key itself gains
nothing. The default (off) leaves recognition by name exactly as before.

After a daemon restart the rules are restored from `session_state.db` only
with `persist_state` on. Without it, an unrecognised client that multiplexes
needs this setting: see the `persist_state` note above.

## `[memory]` — per-workspace memory engine

Markdown memories under `<workspace>/.plumb/memories/` are the source of truth;
`memory.db` is a rebuildable FTS5 index. Project-overridable; no env override.

| Field | Type | Default | Effect |
|---|---|---|---|
| `enabled` | bool | `true` | The `memory.db` FTS5 index backing ranked `search_memories`. Off ⇒ memory tools use a grep fallback. |
| `generated_summaries` | bool | `true` | Write rule-based episodic summaries (no LLM, always redacted) when a session goes idle. |
| `inject_hints` | bool | `true` | Append a compact "[Hint: relevant memory …]" block to path-bearing tool responses. |
| `hint_budget_bytes` | int | `512` | Byte cap on an injected hint block. |
| `episodic_budget_bytes` | int | `1024` | Byte cap on the "last session" summary in `session_start`. |
| `max_hints` | int | `3` | Max memories hinted per response. |
| `idle_summary_minutes` | int | `0` | Idle threshold before an episodic summary; `0` falls back to `[session] idle_threshold_minutes`. |
| `generated_memory_keep` | int | `50` | Newest generated episodic memories retained per workspace; `0` disables pruning. |

Generated and episodic memories are always redaction-scrubbed and clearly
lower-confidence than user-authored ones. Hint injection reads only frontmatter
(never bodies) on the hot path via a per-connection snapshot of the resolved
`[memory]` config (no per-call config read); when user-authored and generated
memories compete for the capped hint slots, user-authored ones always win.
Hybrid memory v1 (0.9.16): `write_memory` accepts `paths` globs (stored as
frontmatter, driving `relevant_memories` and hints), and an idle session that
wrote workspace files also leaves a durable `episodic-*` markdown memory —
redacted, provenance-stamped, indexed, and pruned to the newest
`generated_memory_keep`. On a connection several agents share (other
conversations, a conversation's subagents) each conversation, with its subagents,
idles into a summary and a memory file of its own, when it has made a call since
its last; so `generated_memory_keep` counts one per conversation rather than one
per connection, and `episodic_budget_bytes` bounds each summary.

Three behaviours worth knowing: **per-project `generated_summaries` is one-way**
— a project may *disable* episodic summaries under a global opt-in, but may no
longer *enable* them under a global opt-out. Summaries are written to disk from
session content, so a repository turning them on for you produces an artefact
you did not ask for; turning them off costs nothing. (This tightened the 0.9.16
behaviour, which honoured the field in both directions — see
`docs/project-config-trust.md`.) Only the idle *threshold* is global-resolved
(`idle_summary_minutes` → `[session] idle_threshold_minutes`), and a session is
always summarised before it is evicted, even when `eviction_ttl_minutes` is
shorter than the threshold.
**`search_memories` auto mode greps when FTS finds nothing** — a fresh index
that returns zero FTS5 hits (the tokeniser is whole-token, so a substring like
`essio` inside `UserSession` won't match) falls through to substring grep;
`case_sensitive: true` always uses grep (FTS5 is case-insensitive); a literal
`mode: fts` keeps the empty FTS result. **Hint and episodic budgets are byte
caps** (`*_bytes`), enforced in bytes on a UTF-8 boundary, so a multi-byte
summary cannot overrun.

## `[collab]` — cross-agent sharing

Multiple agents (Claude Code, Codex, Gemini CLI, …) share one plumb daemon per
machine, and the daemon is the only process that observes every agent's activity
on a workspace. This layer surfaces that **advisorily** — nothing here ever
blocks a write. Hot-reloaded; strictly per-workspace; no env override except the
two wake windows.

**Trust split.** The four channel switches — `intents`, `mailbox`,
`cross_project`, `knowledge_handoff` — are **gated on `plumb trust`**. A project
may ask for them, but the request is only honoured once you have approved that
exact config for that workspace; until then the global value stands, in both
directions.

The reason is that `.plumb/config.toml` is an untrusted surface — a cloned
repository ships it — and each of these opens a cross-agent channel. A channel a
repository can open for itself is one it can use. `cross_project` is the plainest
case: its contract is that receiving is the *recipient's* decision, which means
nothing while the recipient's own repo can flip it.

So "per workspace" is supported; "the repository decides" is not. The grant is
recorded in plumb's data dir (never in the project, so a clone cannot mark itself
trusted) and is bound to the config's exact content — editing it afterwards
lapses the grant. `plumb trust` prints each requested key as `key = value` with a
warning on the ones that open a channel.

Everything else in `[collab]` — `peer_awareness` and every budget and TTL — stays
freely project-overridable in both directions, because tuning cannot open
anything.

One consequence worth knowing: a trust grant binds to the workspace's *whole*
capability request, so changing any gated key — including flipping one of these
toggles in the TUI — lapses the grant for **all** of them, and the workspace
falls back to your global values until you run `plumb trust` again. That is what
makes the grant TOCTOU-proof, but it means a casual toggle can silently revert an
unrelated `[git]` or `[lsp.<lang>]` grant in the same file. A `[collab]` key plumb does not recognise is gated by default, so a
field added later fails closed rather than being silently free.

Three tiers, each behind its own flag. **Tier 1 (`peer_awareness`, default on)** is
passive and derived from writes the daemon itself performed or watched — verifiable
**observations**, never agent claims. **Tier 2 (`intents`, default off; `mailbox`,
default on)** adds agent-authored **claims**: `share_intent`, and the `leave_note`
/ `check_messages` mailbox (see
[Cross-agent sharing](tools.md#cross-agent-sharing-collab) in the tool reference).
Claims are always rendered distinctly from observations, secret-scrubbed
(`internal/redact`) before storage, byte-budgeted when injected, and stored in
`<workspace>/.plumb/collab.db` (WAL, auto-gitignored like `topology.db`), created
lazily on first **send** and pruned on the daemon session-reaper tick (reads filter
expired rows regardless). No read path ever creates the file, so a workspace whose
agents never send anything never gets a `collab.db`. Mail bound to a live session
is the exception to "stored in the workspace": it is kept in the daemon-level
store and follows that session (see the `mailbox` row below). **Tier 3
(`knowledge_handoff`, default off)** adds
`share_findings`: an on-demand flush of an agent's findings through the
generated-memory pipeline (redacted, provenance-stamped, FTS-indexed, retained
under `[memory] generated_memory_keep`), instantly discoverable by peers via the
ordinary memory channels — no new storage.

When `peer_awareness` is on it adds three signals:

- **Topology-annotated `recent_writes`** — each entry in `workspace_sessions`
  gains its enclosing package/symbol from the topology index (best-effort,
  `source=topology`), so a peer's activity reads as "edited `RateLimiter.Allow` in
  `internal/tools/rate_limit.go`" rather than a bare path.
- **Peer-activity hint** — a path-bearing tool response gains a bounded
  `[Peer: session … edited this file N min ago — consider file_status before
  editing.]` block when another currently-active session recently wrote that file.
  Recency window = `min(idle threshold, 30 min)`.
- **`session_start` peer digest** — when peers are active at attach time, the
  orientation packet gains a short "Active peers" block naming them and the areas
  (directories/packages) they recently touched.

| Field | Type | Default | Effect |
|---|---|---|---|
| `peer_awareness` | bool | `true` | Turn the three tier-1 signals on. Set `false` (globally or per project, either direction) to fall back to bare, unannotated output. |
| `hint_budget_bytes` | int | `512` | Byte cap (UTF-8 boundary) on any injected peer-signal block — the peer-activity hint, the `session_start` peer digest, the intent-aware write hint, and the git tool's repo-intent warning share it. Delivered message bodies use `chat_budget_bytes` instead. |
| `intents` | bool | `false` | **Gated on `plumb trust`.** Tier 2, opt-in: the `share_intent` tool, its listing in `workspace_sessions`, and the intent-aware peer write hint. |
| `mailbox` | bool | `true` | **Gated on `plumb trust`.** Agent-to-agent messaging between sessions **on this workspace**: `leave_note`, `check_messages`, message delivery at `check_messages`/`session_start` with a non-consuming preview on other tool results, and unread listing in `workspace_sessions`. On by default — same-project agents are working on shared code. `next` mail and notes to an unknown name stay in the workspace's own `.plumb/collab.db`; mail **bound** to a session (addressed to a live peer, or a reply in a thread) is kept in the daemon-level store in the user data directory, so it follows that session to whichever workspace it pins next and survives the deletion of the worktree it was sent in. |
| `cross_project` | bool | `false` | **Gated on `plumb trust`.** Opt-in: also **receive** messages from sessions pinned to a *different* workspace. Not needed between checkouts of one repository — a worktree and its main checkout, or a submodule and its superproject — which exchange mail as one project; git ownership verified on disk decides, never path nesting. Deliberately the recipient's decision, not the sender's — a session reads another project's unbound mail from the daemon-level store only when its own project sets this, and a message bound to a session here is admitted from another project only when this project sets it (checked when the message is written), so another project can never inject text into this one's context uninvited. The one exception is a reply in a thread a session here is already in: a conversation is not severed because a participant moved to another project. `leave_note` checks this before sending: an un-opted-in recipient refuses the send up front, naming the reason, rather than accepting a message that would otherwise sit unclaimed until it expires. It is also the **display** consent the TUI and web dashboards read: a cross-project thread appears in their daemon-wide "Cross-Project Conversations" panel only when *every* workspace in it has set this, and what appears is volume alone (opaque thread id, note and unread counts, last activity) — never a body, a session name, or a workspace path. |
| `max_exchanges` | int | `10` | Messages allowed in one **conversation** before further replies are refused. A speed bump against two agents answering each other indefinitely, not an enforced ceiling: plumb cannot observe a human turn, so it counts total messages in a thread rather than consecutive agent replies, and opening a new thread starts a fresh budget. `0` uses the default. |
| `chat_budget_bytes` | int | `2048` | Byte cap (UTF-8 boundary) on a single delivered message body. Separate from `hint_budget_bytes` because a message is content the agent must act on, not a pointer to look up. `0` uses the default. |
| `max_wait_seconds` | int | `55` | Ceiling on how long `check_messages` will block waiting for a message. Kept below the client's own MCP call timeout so a wait expires cleanly rather than surfacing as a tool timeout. `0` uses the default. |
| `knowledge_handoff` | bool | `false` | **Gated on `plumb trust`.** Tier 3, opt-in: the `share_findings` tool — hand findings to peers now as a generated memory, instead of waiting for the idle episodic summary. |
| `intent_ttl_minutes` | int | `120` | Expiry applied to a new intent — and the fallback expiry for notes (see `note_ttl_minutes`). Rows past expiry are pruned on the reaper tick and filtered from every read. `0` uses the default. |
| `hold_minutes` | int | `0` | How long after its last change an open [`change_set`](tools.md#change_set) keeps other agents from writing the functions it is changing. The refused agent is told who holds the function and until when, the holder is told who waits, and `change_set override` lifts it. `0` holds nothing; `10` is a reasonable start. |
| `note_ttl_minutes` | int | `0` | Expiry applied to a new note **while it is unread**. `0` follows `intent_ttl_minutes` — the expiry notes always had before this key existed — so setting the key changes nothing until you set it. With `keep_delivered_notes` on, this is the unread window, not the row's lifetime. |
| `wake_window_seconds` | int | `300` | Base window the Claude Code Stop-hook watcher polls for mail after a turn ends: what a session with no live peer costs. `0` uses the default; at most `21600` (6 h). Env `PLUMB_WAKE_WINDOW` wins over config. A project may narrow it but not raise it past the global value. Read by the hook, not the daemon, and the installed hook's timeout is written from it, so re-run `plumb hooks install claude-code` after changing it. |
| `wake_peer_window_seconds` | int | `3600` | Ceiling the watch may slide out to while another live session shares the workspace. `0` turns the extension off, leaving the single fixed base window; at most `21600`. Env `PLUMB_WAKE_PEER_WINDOW`; narrowing and re-install rules as for `wake_window_seconds`. See [`plumb hooks`](cli-reference.md#plumb-hooks). |
| `keep_delivered_notes` | bool | `false` | Keep **claimed** notes as a permanent transcript: the claim stamps a far-future expiry, so the read flag is the permanence trigger and unclaimed mail still ages out per the TTLs above. A note that has only been previewed is not claimed, and keeps its unread TTL. The **recipient's** policy — whoever claims a row decides its retention, including rows in the shared daemon-level cross-project store. Note the interaction: a spent conversation stays closed at `max_exchanges` forever once its rows stop aging out, so raise `max_exchanges` alongside if long threads matter. |

A session holds at most **one live intent** — a new `share_intent` replaces it,
and it is cleared when the session ends. A `next` note is consumed by the first
claim (and is previewed as a count only, never a body); an addressed note
persists until its TTL while unread, and — with `keep_delivered_notes = true` —
as a kept transcript once claimed. Delivery is polling plus hint injection only
— plumb does not push to a peer (a property of plumb, not of MCP: it wires no
server→client wake path for any client it supports today). `share_findings` writes its
memory as `finding-<timestamp>-<session>`, retention-shared with the idle
`episodic-*` summaries under `[memory] generated_memory_keep`, and it never
displaces a user-authored memory in a capped hint slot. Rule-based only — the
agent supplies the text; no LLM summary.

## `[context]` — advisory context hints (global only)

```toml
[context]
hints = true          # default
holdout_percent = 0   # default; 0-100
```

On by default. `plumb hooks install <client>` adds two hint-only hook handlers
(UserPromptSubmit and SubagentStart) unless given `--no-context`, and
`hints = false` (or `PLUMB_CONTEXT_HINTS=off`) turns hints off. Hints point at
`context_for_task`, the explicit tool. When on, a hook can put a short,
advisory hint in front of an agent: a few code selectors with their locations, never
source, documentation, memory or mail text. A hint is offered when a prompt names
files or symbols explicitly (backticked selectors and path-shaped tokens; the
prompt itself never leaves the hook process), after a resume or compaction, and
when a subagent starts. A hint is for the workspace the session already uses.
The first prompt of a session usually arrives before its first plumb call, when
the daemon does not know the session yet. That prompt is hinted from the
workspace the hook runs in, but only when a running plumb session already serves
that workspace, and the hint says so. It never attaches or moves a workspace.
Hints are capped at 1 KiB per turn and 8 KiB per
logical agent, and neither a compaction nor a daemon restart refills the
allowance. Asking for a hint never counts as reading a file: the edit guards
still require an explicit read.

`PLUMB_CONTEXT_HINTS` overrides `hints` in either direction (`on`/`1`/`true`,
`off`/`0`/`false`), and the hook reads it from its own environment as well as
the daemon's. Off costs nothing: an installed hook still starts, but with
`PLUMB_CONTEXT_HINTS=off`, or with it unset and `hints = false` (an unreadable
config counts as off), it does not
call the daemon, and a daemon asked while off answers without touching the
ledger. To remove
the hint-only hooks, run `plumb hooks uninstall <client> --only context`; the
SessionStart hook stays, because it also links the session. `plumb hooks` says
whether hints are not installed, installed but off, or on.

The daemon keeps one bounded observation ledger for hints, `context_hints.db`
in the data directory, created by the first request that finds hints on (a user
who turns them off before any hook fires has none): metadata only (session, agent, event, capped
selectors, bytes, outcome), at most 1000 rows and 1 MiB per workspace. Emitted
and withheld hints are kept 30 days, every other row seven, and the caps evict
those other rows first. A project config's `[context]` has no effect.

`holdout_percent` measures whether hints help. That share of sessions gets
every hint composed and charged exactly as usual, then not sent: the ledger
records it as `withheld`, with the selectors it would have named. A session's
arm is fixed by its id, so its subagents share it, and both arms spend the
same allowance, so they throttle alike. `plumb hooks uptake` then reports,
beside how often an agent's later plumb calls named an emitted hint's
selectors, how often a held-out agent named them untold: the baseline the
first figure means nothing without. It also compares the two arms on reads
before a first edit, failed edits and time to a first edit, and prints whether
the rule (drop the hint path when under 20% of hints are followed and the hint
arm shows no gain) says to keep or drop hints, once each arm has 20 sessions
with an edit and 20 emitted hints can be judged. Leave it at 0 outside an experiment; a held-out session gets no
hints at all.

## `[rastro]` — Rastro associative-memory integration

```toml
[rastro]
enabled = false     # off by default; nothing is looked up or executed while disabled
path    = "rastro"  # executable name resolved on PATH, or an absolute path
```

Project-overridable; no env override; both fields are `ReloadNextSession` in the
field registry, so the TUI Settings screen marks them `²`. Surfaced in the TUI
under a **Rastro** group (Enabled toggle, Path text) and written scope-aware
like every other row — a workspace row lands in `<workspace>/.plumb/config.toml`,
a global row in the global config.

`plumb doctor`'s **Integrations** section reports the integration's state:
`disabled in config` when off; the resolved executable path (via
`exec.LookPath`) when on and found; a **failure** naming the binary and how to
fix it when on and absent. An unloadable config is reported there as a
*warning*, not a second failure — the Configuration section already fails the
run for that fault. `plumb` never executes the binary; it only resolves it.

## `[semantics]` — opt-in semantic re-rank for `topology_search`

Off by default — zero cost until enabled. When on, `topology_search` re-ranks its
FTS5 candidates by embedding similarity (`mode=fts+semantic`); FTS5 stays the
authoritative spine and any error falls back to plain ranking. **API /
bring-your-own-endpoint only — plumb never bundles, downloads, or supervises a
model.** Project-overridable, hot-reloaded.

Semantic re-rank is **generally available** as of 0.10 — a supported, stable
capability, not an experiment. It stays opt-in (and off by default) only because
it needs an embedding endpoint you supply; nothing about it is provisional.

| Field | Type | Default | Effect |
|---|---|---|---|
| `enabled` | bool | `false` | Turn semantic re-rank on. |
| `provider` | string | `"openai"` | Preset: `openai` \| `voyage` \| `jina` \| `mistral` \| `cohere` \| `custom`. |
| `model` | string | `""` | Embedding model id; `""` uses the preset default. |
| `base_url` | string | `""` | Override the provider API base; **required** for `custom` (Ollama / llama.cpp / LM Studio / TEI / vLLM). |
| `api_key` | string | `""` | Literal key — highest precedence. Prefer `api_key_env`. |
| `api_key_env` | string | `""` | Env var holding the key, used when `api_key` is empty; `""` uses the preset default (e.g. `OPENAI_API_KEY`). |
| `rerank_candidates` | int | `50` | How many FTS5 hits to re-rank. |
| `timeout` | duration | `"10s"` | Per embedding HTTP call. |

One OpenAI-compatible client (`internal/semantics`) covers `openai`, `voyage`
(`voyage-code-3`), `jina`, `mistral`, and any self-run OpenAI-compatible server
(Ollama / llama.cpp / LM Studio / TEI / vLLM) via `provider = "custom"` +
`base_url`; `cohere` uses a small adapter. A local-model spike found a bundled
model does not beat FTS5, which is why plumb never bundles, downloads, or
supervises one. Embeddings are cached lazily in `topology.db`
(`topology_embeddings`, keyed by content hash).

## `[xcode]` — trusted Build Server Protocol setup

Bare `.xcodeproj` and `.xcworkspace` roots need `buildServer.json` plus Xcode
build data for complete SourceKit-LSP semantics. Automatic setup is deliberately
off by default and always requires per-workspace trust, even when enabled in the
global config:

```toml
[xcode]
auto_build_server = true
scheme = "MyApp"
timeout = "2m"
```

Review the workspace first, then run `plumb trust` from its root. On the next
session Plumb safely selects one project/workspace marker, validates the configured
scheme (or requires exactly one discovered scheme), and runs only bounded argv
commands for `xcodebuild -list -json` and `xcode-build-server config`. It never
uses a shell and never builds the project. `xcode-build-server` itself invokes
Xcode tooling and its current implementation may interpolate Xcode-derived values,
which is why trust is per workspace rather than implied by a global opt-in. After
generation Plumb restarts only that root's SourceKit-LSP entry through the shared
pool.

Configuration, build-data availability, restart/warm-up, and a proven non-empty
semantic result are separate states in logs, `plumb doctor`, `session_start`,
and empty-result guidance. If build data is absent, build the selected scheme once
in Xcode; Plumb will not do that automatically.

| Field | Type | Default | Env | Effect |
|---|---|---|---|---|
| `auto_build_server` | bool | `false` | `PLUMB_XCODE_AUTO_BUILD_SERVER` | Opt in to trusted attach-time generation. Per-workspace trust remains mandatory for global and project opt-ins. |
| `scheme` | string | `""` | — | Explicit scheme, validated against `xcodebuild -list -json`. Empty selects only when exactly one scheme exists. |
| `timeout` | duration | `"2m"` | — | Per-command bound for scheme discovery and build-server generation. Must be positive while automatic setup is enabled. |

## `[lsp_query]` — LSP operation timeout (global only)

| Field | Type | Default | Env | Effect |
|---|---|---|---|---|
| `timeout` | duration | `"30s"` | `PLUMB_LSP_QUERY_TIMEOUT` | Caps a single LSP tool operation when the caller's context carries no deadline, so a wedged language server can't hang a request. `0` disables. |

The timeout is applied at the tool layer (`withLSPDeadline`) and is a no-op when
the context already carries a deadline, so the cold-start handshake is never
shortened.

**Except for the fallback-capable tools.** Every tool that can answer from the
tree-sitter index instead — `read_symbol`, `file_outline`, `workspace_symbols`
(both modes), `call_hierarchy`, `insert_before_symbol`, `insert_after_symbol`,
`replace_symbol_body`, `move_symbol` — goes through `withFallbackLSPDeadline`
and deliberately bounds its **server attempt** at half the time available, even
when the caller already carries a deadline. The remainder is reserved for the
local parse, which needs both headroom and a live context to run on. The tool's
own budget is unchanged; only the lookup gives up sooner. The trade-off is that
a server slower than that half-budget — one that would previously have answered
— now yields an approximate index result, and the response says so
(`LSP did not answer within <budget>`) rather than claiming the server is
unavailable.

**LSP → topology fallback:** on LSP error/timeout, `workspace_symbols`,
`file_outline`, `read_symbol` and `call_hierarchy` fall back to the topology
index (when enabled), annotated `source=topology, mode=indexed-approximate`
(`call_hierarchy` reconstructs the hierarchy: callers via LSP references,
callees via the topology call graph); a no-op when topology is disabled or has
no match. `get_definition` **by name** (`symbol_name`) also falls back to the
index when the server is unavailable — approximate (the declaration line
resolved by name, annotated `source=topology, mode=indexed-approximate`), since
the index has no position-level go-to-definition. The raw-position form of
`get_definition` and the other position/semantic tools (`find_references`,
`explain_symbol`, `type_hierarchy`, `rename_symbol`) have no equivalent and
surface the error unchanged — they need a precise position or a whole-workspace
reference graph the index does not hold. **Empty-result fill:** `workspace_symbols` additionally
supplements an *empty-but-no-error* LSP answer from the index for **tree-sitter**
languages (annotated `topology fill … source=topology, mode=indexed-approximate`)
— lazy servers like zls only answer for files they have already analysed, so a
freshly-attached session would otherwise report "No symbols found" for a symbol
the Map knows. Native-AST languages (Go via gopls, which indexes eagerly) are
excluded so an authoritative empty answer is never supplanted.

## `[tools]` — tool advertisement profile

Governs which tools are *advertised* in `tools/list` — a hidden tool stays
callable by name via `tools/call` (hidden ≠ unregistered); this only trims the
advertised set so a client with its own native filesystem tools isn't billed for
the non-lean remainder (41 tools today). Project-overridable.

A *schema-discovery-only* client cannot use this knob at all — it can only
invoke what `tools/list` advertised, so hiding a tool removes the capability
rather than the schema. Kimi Code is one, and takes the same saving on the
**client side** instead, as do Codex and Gemini CLI (which have their own
allowlists but no verified deferred discovery, so `auto` still serves them
`full`): `plumb setup <client> --lean` writes plumb's lean tool names into the
client's own config — `enabledTools` in Kimi Code's `mcp.json`, `enabled_tools`
on `[mcp_servers.plumb]` in Codex's `config.toml`, `includeTools` on
`mcpServers.plumb` in Gemini CLI's `settings.json`. The list is a snapshot of
`tools.LeanToolNames()` (its only permitted source — a client-enforced filter
cannot be rescued by plumb's server-side bootstrap guarantee), and `plumb doctor`
grades it. See [CLI reference → `plumb setup`](cli-reference.md#plumb-setup).

Codex also has a separate client-side **deferred presentation** mode: `plumb setup codex`
writes `omit_tools_from = ["direct"]` on its plumb entry. Plumb still advertises
the full MCP catalogue, so Codex retains every schema and uses its own
`tool_search` when a tool is needed; only the initial model-facing direct surface is
trimmed. This is the appropriate context saving for Codex. Setting Plumb's
server-side profile to `lean` instead withholds the schemas before Codex can search them,
so it is deliberately not enabled by auto mode.

plumb **cannot see** whether such an allowlist is in force: the client applies it
before a call is ever made, and the daemon is shared and long-lived, so its
environment is not reliably the connecting client's. `session_start` therefore
writes guidance for these three clients that is correct either way — it names
only lean-set tools, and its no-language-server fallbacks point at the client's
own file search rather than at `search_in_files`/`find_files`, which an allowlist
would have removed. The profile line still reports `full` for them, because that
is what plumb *advertised*; the filtering happens after — but a second, conditional
sentence (`tools.ClientSideAllowlistNote`) now follows it for exactly these three
clients, naming the real lean-tool count and pointing at `plumb doctor` — which
grades the allowlist's content (flags a stale, empty, or malformed one) and stays
silent when it already matches today's lean set, so a clean run is not proof a
filter is or isn't in force, only that doctor found nothing wrong with it.

**`auto` resolves by client capability, not by a single setting.** It picks
**lean** only when the connecting client's entry in `internal/clientcaps`
declares `ReliableDeferredToolDiscovery = true`: reviewed, evidence-based proof
that its model reliably discovers and invokes a tool absent from its initial
`tools/list` (a ToolSearch-style deferred mechanism). That flag is compiled-in
registry data, not a config key, and no shipped client carries it yet, so `auto`
resolves to **full** for every client today, including an actually-unrecognised
one (`Name == "unknown"`, which matched no registry prefix). The registry holds a
handful of rows against the roughly twenty `plumb setup` targets, so most
documented clients are "unrecognised" here, and hiding a lean-hidden tool from a
client with no evidence it can invoke one would remove the capability rather than
trim the schema. The resolution rungs are:

1. `SchemaDiscoveryOnly` (Claude Code, Kimi Code) → always `full`: the client
   builds even its ToolSearch deferred list purely from `tools/list`, so a
   lean-hidden tool has no schema to load.
2. `ReliableDeferredToolDiscovery = true` → `lean` (`verified-deferred-discovery`)
   — reviewed, evidence-based proof the client's model reliably discovers and
   invokes a tool absent from its initial `tools/list`. No shipped client
   carries it yet.
3. `ClientSideAllowlist` (Kimi Code, Codex, Gemini CLI) → `full`
   (`client-side-allowlist`) — plumb still serves everything; the reason is
   distinct from the generic default purely so the banner can carry the caveat
   above.
4. Everyone else — a registered client with none of the above (Claude
   Desktop, Junie), or an actually-unrecognised one — stays `full`
   (`unverified-deferred-discovery` or `unknown-deferred-discovery`
   respectively), unchanged from before this card.

`session_start` and `daemon_info` report which rule decided, via a stable
reason string: `client-override`, `explicit-config`, `unknown-deferred-discovery`,
`schema-discovery-only-client`, `verified-deferred-discovery`,
`client-side-allowlist`, or `unverified-deferred-discovery`. A fixed four-tool
bootstrap set (`session_start`, `git`, `read_file`, `edit_file`) is always
advertised regardless of the resolved profile.

| Field | Type | Default | Env | Effect |
|---|---|---|---|---|
| `profile` | string | `"auto"` | `PLUMB_TOOLS_PROFILE` | `auto` (capability-gated — lean only for a client with a verified deferred-discovery capability, full otherwise; see above) \| `lean` (non-bootstrap commodity tools hidden) \| `full` (every tool but the four hidden by default, below) \| `all` (every tool advertised). |
| `client_profiles` | map | `{}` | — | Per-client override, keyed by a case-insensitive `clientInfo.name` prefix (e.g. `"claude-code"`); each value is `auto`\|`lean`\|`full`\|`all`. An empty or absent entry falls through to `profile`. |

**Tools hidden by default.** `get_definition`, `explain_symbol`,
`call_hierarchy` and `type_hierarchy` are left out of `tools/list` under every
profile but `all` (`tools.DefaultHiddenTools`). Across 144 working sessions
they were almost never called — `get_definition` not once — while
`read_symbol` (a symbol's body by name) and `find_references` (every call site)
answered the same questions, so their schemas were context every session paid
for and did not use. They stay registered: a `tools/call` by name still runs
them. A client that builds its tool set only from `tools/list` (Claude Code,
Kimi Code) reaches them through `lsp_query`, which is listed, or lists them
when you set `profile = "all"`, globally or for that client in
`client_profiles`. A project config may widen the profile but
never narrow it: it may set `all` over anything, and `full` over `auto` or
`lean`, but not `full` over a global `all`.

**The lean set and the mutation-lane rule.** The lean set
(`internal/tools/profile.go` `LeanTools`, the single source of truth) keeps
`session_start`, the read/edit/write/transaction file tools, `git`,
`diagnostics`, the core LSP-semantic tools, the headline topology tools,
`search_memories`, and `run_task`. The **mutation-lane rule** governs it: a
read-only commodity tool may be hidden freely, but a mutation tool whose native
fallback is unsafe (`mv`/`rm`/`sed` bypass plumb's per-path locks, the LSP
notify, and the transaction WAL) stays lean; `read_file`/`read_symbol` stay lean
too because the edit lane needs their mtime/sha headers. `run_task` is lean for
the same reason: its only "native equivalent" is a raw shell `go test`/
`zig build`, so hiding it just routes a recognised CLI client to the shell-build
anti-pattern the profile exists to avoid. Under the lean profile `session_start`
prints a one-line note with the hidden count and how to list every tool (`all`).

**Mid-session profile changes.** The server advertises the `tools.listChanged`
capability and emits a `notifications/tools/list_changed` whenever a config
reload changes the connection's resolved profile (e.g. a per-project `[tools]`
override loaded at attach, or a hot-reloaded global setting). The resilient
proxy forwards that server-initiated frame to the client unchanged, so a client
that honours the notification re-lists and picks up the new profile mid-session;
a client that lists only once still won't (its choice).

**Always-loaded (pinned) tools — Claude Code MCP tool search.** Claude Code
defers MCP tool *schemas* by default (only tool names load at session start; the
model must call `ToolSearch` to page a schema in before invoking it — otherwise
it guesses parameter names and the call is rejected client-side, before it ever
reaches plumb). plumb exempts its highest-frequency tools from that deferral by
advertising them with `_meta["anthropic/alwaysLoad"] = true` in `tools/list`
(`MetaAlwaysLoadKey`, `internal/mcp/server.go`; emitted in `handleToolsList`
when `Server.AlwaysLoad` accepts the name, wired in `conn_register.go` to
`tools.IsPinned`). The pinned set is `tools.PinnedTools` — an explicit,
curated 19-tool list (`internal/tools/profile.go`), independent of the
`[tools]` profile's lean/bootstrap/mailbox sets. It answers a different
question than those sets: not "what does a lean client keep advertised" but
"what must never be deferred behind a `ToolSearch` round-trip", which is why
it is no longer derived from `LeanTools || BootstrapTools || MailboxTools` —
that derivation silently left `workspace_search`, the documented discovery
entry point, deferred on every full-profile Claude Code session. `PinnedTools`
happens to be a superset of `BootstrapTools` and `MailboxTools` (both listed
explicitly, each still pinned for its own stated reason), so
`session_start`/`git`/`read_file`/`edit_file` and the `leave_note`/
`check_messages` pair stay pinned as before.

Pinning is not visibility: it changes only whether a schema is deferred, so it
is independent of both the `[tools]` profile and `[collab] mailbox`. Clients
that predate the convention ignore the unknown `_meta` and are unaffected; no
config knob is exposed (a per-machine override is `alwaysLoad: true` on the
plumb server entry in the client's own MCP config).

## `[lsp.<language>]` — language servers

A map keyed by language name. **Every supported language is enabled by default**
and activates automatically when its server binary is on `PATH` (checked with
`exec.LookPath`). Installing `rust-analyzer` turns on Rust for every Cargo
project with no config; a language whose server is absent stays dormant at zero
cost and its markers never enter detection.

> **The knob is the opposite of "enable":** set `[lsp.<lang>] enabled = false` to
> *exclude* a language even when its server is installed. `plumb config show`
> prints an `eligible (this command)` row per language (`yes (installed)` /
> `no (… not installed)` / `no (disabled in config)`); `plumb doctor` reports the
> same. Both describe the **merged configuration and `PATH` of the command you
> just ran** — not what the running daemon has attached. For that, use
> `plumb debug lsp`.

### Per-project enablement

`enabled` in a project's `.plumb/config.toml` is authoritative **for that
project**, in both directions. A repository whose Python sources have no
`pyproject.toml` can turn Python on for itself:

```toml
# <workspace>/.plumb/config.toml
[lsp.python]
enabled = true
[lsp.typescript]
enabled = true
```

… on a machine whose global config leaves both off, and the same file can turn a
globally-enabled language off for one repository. The setting governs **every**
language question plumb asks about that workspace — marker detection, the
content sniff for a manifest-less root, child-root discovery in a monorepo,
per-file routing, a `session_start({language: …})` override, and starting the
server — so detection and routing can never disagree about which languages a
project has.

The governing project is the **nearest enclosing `.plumb/` or `.git/`**. A
language subroot inherits it: `app/tsconfig.json` under a `.plumb/` root is
served under that root's enablement, with no config of its own. A directory that
declares its own boundary does **not** inherit — a submodule or a vendored
checkout keeps its own policy, and a sibling project is untouched.

Changes take effect on the next request; no daemon restart, and no
`plumb enable-lsp` (which is the *global*, daemon-lifetime knob). Creating,
editing and deleting the file are all picked up, whether or not a session is
attached to that workspace.

> **What this changes in the threat model, stated deliberately.** A project
> config is an untrusted surface — cloning a repository ships one. `enabled` is
> one of the four fields honoured without `plumb trust`, and always has been, so
> a cloned repository can now cause a language server to **start** that your
> global config alone would never have started. It cannot choose **which
> binary**: `command`, `args`, `env`, `initialization_options`, `root_markers`
> and `weak_root_markers` are all forced back to your global config unless you
> have trusted that exact content, and a language your global config does not
> define is dropped outright. So the process is one you installed and configured;
> what the repository gains is a say in whether it runs **for that repository**.
>
> That matters most for the language servers that **execute project-controlled
> code as part of loading a project** — rust-analyzer (`build.rs`, proc-macro
> expansion), jdtls (Gradle/Maven import), tsserver (plugins resolved from the
> repository's own `node_modules`), gopls (the `toolchain` directive). For those,
> "the server starts" and "the repository's code runs" are the same event. If you
> globally disabled one of them *for that reason*, note that a global
> `enabled = false` is **not** a defence here: overriding it is precisely what
> this section describes. The controls that do work are to keep the binary off
> `PATH` (an uninstalled server never joins the set, project config or not) —
> which also disarms it for your own projects — or to read a clone's
> `.plumb/config.toml` before you open it. A narrower control (a global list of
> languages no project may enable) would fit this gap without touching the trust
> model; it does not exist today.

> **Limits, stated rather than implied.** The project's set decides which servers
> plumb *starts and routes to* from that point on. A server already attached to a
> live session is not torn down or swapped when the file changes: a session that
> resolved no primary language picks one up on its next tool call, but one already
> holding a primary keeps it until it re-attaches (a new session, or
> `session_start` with an explicit workspace). Revoking a language stops new
> acquisitions rather than killing a request in flight.

> **Per-workspace trust required for everything except four fields.** In a
> project's `.plumb/config.toml`, only `enabled`, `diagnostics`, `idle_timeout`
> and `max_workspaces` are honoured freely — none of them can change which process
> runs. **Every other key** in an `[lsp.<lang>]` table, recognised or not, is
> gated on `plumb trust`: `command`, `args`, `env`, `initialization_options`,
> `root_markers` and `weak_root_markers` decide which process plumb spawns and
> with what, and an unrecognised key is gated because plumb cannot prove it does
> not. (TOML keys reach a field case-insensitively, so `Command` is `command`;
> gating by exclusion is what stops a variant spelling slipping past.) A language
> your global config does not define is dropped from a project config either way —
> plumb has no adapter for it. See
> [Project-config trust](#project-config-trust).

### Project-config trust

A project config is an untrusted surface: cloning a repository ships one, and it
takes effect on attach with no prompt. Everything in it that grants a
**capability** rather than expressing a preference therefore needs your explicit
approval — the `[git]` tiers, the `[lsp.<lang>]` fields above, the `[collab]` channel
switches, `[history] enabled`, `[topology] exclude_patterns`, commands and tasks, and
`[xcode]`.

`plumb trust` (run from the workspace, or `plumb trust <dir>`) is that approval.
It prints every capability-granting key as `key = value`, then a block naming the
ones that are execution or a tier grant, then **asks**. Answer `y` to grant.
`--yes` skips the prompt; without a terminal and without `--yes` it refuses
rather than granting, so nothing acquires the grant as a side effect of running
in a script.

One `plumb trust` records **one grant per workspace**, covering the project's
task commands (with their `env` and `working_dir`), its `[[command]]` allow-list, its
`[commands]` execution policy, its LSP config, its git policy, its `[collab]` switches,
`[history] enabled`, `[topology] exclude_patterns` and `[xcode]`. The record lives in `DataDir/trust.json`, never
in the project, so a repository cannot mark itself trusted.

A grant belongs to a directory, not to one way of writing its path. One recorded
under a symlinked spelling (macOS's `/var/...` for `/private/var/...`, or a link
to the checkout) is found through the real path, and the reverse. Each record
remembers the directory its spelling named when you ran `plumb trust`, and is
found only while the spelling still names it. So a link that is later pointed
somewhere else does not lend the grant to its new target, which you never
trusted, and the grant is not found through the link or through the old target
either; pointing the link back restores it. `plumb trust` through the directory
you mean grants it afresh. `plumb trust --revoke` through the directory it was
granted for, or through the spelling it was recorded under, removes the record,
so a retargeted link leaves no grant behind to return later; revoking through the
link's new target removes nothing, because that directory holds no grant.
Finding a grant never rewrites `trust.json`; recording a new one replaces the
directory's record in place, under the spelling it already has.

A record written before plumb remembered the directory has none to compare. It is
found as it always was, by where its spelling points now, so a symlink recorded
that way still follows the link when it is retargeted. It stops doing so the next
time `plumb trust` records the directory; re-running `plumb trust` on a workspace
reached through a link is the way to bring it forward.

The grant is **bound to content**. Each part is hashed independently, so editing a
task command does not disturb the LSP grant — but rewriting a trusted `command`
does mean the new command is not honoured until you re-run `plumb trust`. An
unreadable or corrupt trust store fails closed.

**Linked git worktrees share their repository's grant — for identical content
only.** A grant is keyed on the path `plumb trust` ran in, and a worktree
(`git worktree add`, e.g. `<project>/.claude/worktrees/<name>`) is a new path.
The two content-bound grants — the capability config (`[git]`, the exec-deciding
`[lsp.<lang>]` fields) and the task commands — therefore also match when the
workspace is a linked worktree of the same repository (one common git directory)
as another trusted checkout, **and** its request hashes to what that checkout's
grant approved. A branch that widens `[git]` or rewrites a task command is
untrusted there exactly as anywhere else. The worktree must be one git vouches
for: its `.git` link must name a directory inside the trusted repository's own
`worktrees/` whose back-link (written there by git) names the worktree, so a
directory carrying a forged `.git` file, or a whole forged layout of its own,
does not qualify. A shared grant lives on the checkout it was recorded for:
`session_start`, `plumb config show` and the daemon log name that checkout, and
`plumb trust --revoke` in the worktree removes nothing but says where to revoke
it (`plumb trust --revoke <that checkout>`). A grant recorded through a symlink is
a checkout's only while the link still names the directory it was made for: a link
pointed at another checkout of the repository since does not lend that record to the
repository's worktrees. The coarse grant behind
`[[command]]`, `[commands]` and the Xcode build server is not content-bound, so it
stays per path. When a tier is refused because an untrusted project config asked
for it, the `git` tool's refusal says so and names the `plumb trust` command for
that path.

Nothing about this is silent. An untrusted request is reported by `plumb doctor`
(a warning naming the keys and the fix), by `plumb config show` (the row's
provenance reads `global config — project asked, UNTRUSTED`, and the requested
values are printed in full below the table), by a daemon log line at attach, and
in the TUI settings editor by a `⁶` marker on the row — which shows the value
actually in force, not the one in the project file.

All of those address the **user**. An untrusted `[git]` request is additionally
reported to the **agent**, in `session_start`'s git-policy section, beneath the
resolved policy it annotates: it names the ignored keys, explains that until the
request is approved the policy is the inherited or global one, narrowed by the
request but never widened, and gives both fixes (`plumb trust` here — `--yes` to skip the prompt —
or the global config everywhere; it also names `PLUMB_GIT_*`, which reaches only a
daemon that [reads your environment](#environment-variables)). Without it an agent sees only
`Push/fetch/pull: off.`, cannot reconcile that with the `allow_push = true` in
the repository it is looking at, and concludes the tier is unimplemented — which
is an argument for shelling out to raw git, bypassing the policy the drop exists
to enforce.

Three details keep every line of that notice checkable against the policy printed
above it:

- **It names only keys that genuinely differ.** The requested value is compared
  against the resolved policy field by field, so a workspace that already grants
  the tiers globally and then clones a repository asking for them too gets
  nothing — claiming those keys were "NOT in force" would be false, with a
  `plumb trust` that would change nothing attached to it. A `[git]` field the
  notice does not recognise cannot be compared, so it is named rather than
  assumed satisfied.
- **The reason says what an unapproved request can still do.** It can only
  narrow (`allow_* = false`, extra protected branches). It can neither open the
  destructive or network tier, shorten the protected-branch list, nor change
  `env` or `commit_trailer`. All four `PLUMB_GIT_*` variables are named, because
  they outrank every layer.
- **The remediation is stated per route, because they land at different
  moments.** `plumb trust` and a **global config** edit apply *mid-session*: the
  daemon watches `DataDir/trust.json` and the global `config.toml`, and re-applies
  either to every live session within a second or two; `plumb config reload`
  forces the same pass. The policy and the notice change together, because they
  are one snapshot captured when the project config is applied. A `PLUMB_GIT_*`
  variable needs *more* than a new session, not less — it is read from the daemon
  **process's** environment, so exporting it in your shell and re-running
  `session_start`, or re-pinning, changes nothing until the daemon itself is
  restarted with the variable set. That works only for a daemon started by hand or
  with `[daemon] account_authority = false`: one that `plumb serve` or
  `plumb restart` launches [never sees the variable](#environment-variables), so set
  the key in `config.toml` instead.

The notice is silent when the project sets no `[git]` key and when every
requested value already matches — which is the ordinary trusted session, since
the grant is what put those values in force.

Being trusted is not itself a reason for silence, and treating it as one
reintroduces the bug from the other side. Plumb applies `PLUMB_GIT_*` *after* the
project config (so that forcing an untrusted `[git]` back to base cannot discard
an override you set for the process), which means the environment outranks a
trust grant too: an approved `allow_push = true` plus `PLUMB_GIT_ALLOW_PUSH=0`
resolves to push **off**. That is the same unexplained `Push/fetch/pull: off.`
the notice exists to end, so it gets an `OVERRIDDEN` notice naming the
environment as the layer that beat the grant — `plumb trust` is already given and
recommending it would send the reader to re-approve something that is not the
obstacle. A trusted `[git]` field with no counterpart in the resolved policy
(`env`) is *not* reported there: the table was applied whole, so it is in force,
and naming it would invent an override that does not exist.

A `.plumb/config.toml` that **cannot be parsed** gets a third notice: it is
skipped whole, so its `[git]` block is as ignored as an untrusted one — and there
is no `plumb trust` that would help. That notice reports only what the *file*
contributed (nothing); it deliberately does **not** claim the policy above was
resolved without the file, because `applyProjectConfig` returns on a parse error
without reverting the session's git view. A config that parsed at attach and was
then broken in place leaves its already-applied values in force underneath the
notice — precisely the state you are in while editing the file. `plumb restart`
resolves the policy from scratch.

| Field | Type | Effect |
|---|---|---|
| `command` | string | Executable to launch (must be on `PATH`). Required when `enabled`. |
| `args` | []string | Arguments passed to the server. |
| `root_markers` | []string | Files whose presence identifies a workspace of this language. A marker containing `*` is a glob (`*.xcodeproj`); weak markers may be globs too (`*.py.lock`). |
| `weak_root_markers` | []string | Promiscuous markers (`package.json`, `index.html`, `requirements.txt`) that name the language only of the directory they sit in directly, never an ancestor. Strong markers beat weak ones at the same directory; a directory claimed by several weak markers is decided by the source files beneath it. |
| `env` | map | Extra environment variables for the server process. |
| `enabled` | bool | Whether plumb starts this server and detects this language. |
| `idle_timeout` | duration | Hibernate the server (stop its process, keep the warm cache) after this long without a tool call; the next call restarts it. `0` disables. Default `30m` for every language, except `java` = `20m`. A server hibernated for 4 h is trimmed: removed when no session holds it, otherwise its warm cache is dropped. Live (no restart). |
| `max_workspaces` | int | Cap on concurrently-running servers of this language, applied when a server starts or wakes: an idle one is hibernated to make room — one no session holds first, then the least recently used. A server a call is using is never stopped: when every one is busy, the newcomer is admitted over the cap, logged, and `daemon_info` reports the language over `max_workspaces` until it is back under. `0` = unlimited. Default `0`, except `java` = `2`. Live (no restart). |
| `diagnostics` | string | How plumb negotiates this language's diagnostics: `auto` (default; an absent/empty value is treated the same) defers to plumb's per-adapter policy — **pull for Go and Kotlin, push for every other adapter**; `push` consumes pushed `publishDiagnostics` only; `pull` advertises the LSP 3.17 `textDocument/diagnostic` client capability and negotiates the pull model when the server advertises `diagnosticProvider` (otherwise the connection degrades to `pull-requested-but-unavailable`). See *Diagnostics mode* below. Live: restarts that language's affected servers. |
| `initialization_options` | table | Free-form table sent verbatim as the LSP `initializationOptions` at `initialize`. Absent/empty sends nothing (the default). Advanced escape hatch — keys are server-specific and unvalidated by plumb. See *Server initialization options* below. Live: restarts that language's affected servers. |

Built-in defaults (all `enabled = true`; the *effective* set is whichever of
these servers are installed):

| Language | `command` | `root_markers` |
|---|---|---|
| `go` | `gopls` | `go.mod` |
| `python` | `pyright-langserver --stdio` | `pyproject.toml`, `setup.py`, `pyrightconfig.json` (weak: `requirements.txt`, `uv.lock`, `*.py.lock`) |
| `rust` | `rust-analyzer` | `Cargo.toml` |
| `swift` | `sourcekit-lsp` | `Package.swift`, `*.xcodeproj`, `*.xcworkspace` |
| `typescript` | `typescript-language-server --stdio` | `tsconfig.json`, `jsconfig.json` (weak: `package.json`) |
| `java` | `jdtls` (plumb appends `-data <dir>`) | `pom.xml`, `build.gradle`, `build.gradle.kts`, `.classpath` |
| `zig` | `zls` | `build.zig`, `build.zig.zon` |
| `kotlin` | `kotlin-lsp --stdio` (plumb appends `--system-path <dir>`) | `settings.gradle.kts`, `build.gradle.kts` |
| `html` | `vscode-html-language-server --stdio` | weak: `index.html` |

Go and Python are first-class; Java, Rust, Swift, Zig, TypeScript/JavaScript,
Kotlin and HTML are validated (see the status table under
*Validation levels* in [Adding an LSP Adapter](adding-an-lsp.md#validation-levels)).

jdtls is heavyweight (~0.8–1.5 GB RSS); it defaults to `idle_timeout = "20m"` and
`max_workspaces = 2` so idle JVMs are hibernated and concurrent JVMs are capped.
If your `jdtls` launcher is not named `jdtls` on `PATH` (e.g. `jdtls.sh`,
`jdtls.bat`, or an absolute path), set `command` accordingly. Use
`plumb debug lsp` to see each server's state, PID, RSS, and idle time.

### Diagnostics mode: push vs pull (LSP 3.17)

By default, for every language but Go and Kotlin, the language server pushes `publishDiagnostics` notifications as it re-analyses files, and
plumb's cache holds the latest snapshot per file. Go and Kotlin pull by default. Pulling, by default or with
`[lsp.<lang>] diagnostics = "pull"`, additionally advertises the LSP 3.17
`textDocument/diagnostic` client capability, so a server that implements the
pull model answers on-demand diagnostic requests — result IDs, unchanged
reports, and related documents included — instead of (or, commonly, alongside)
pushing. Pull is additive: the push capability stays advertised too, so a
dual-mode server keeps pushing if it wants to.

`gopls` needs one extra step to answer pulls at all: pull mode also sets its
experimental `pullDiagnostics: true` initialization option.

plumb resolves each connection to exactly one of four states, and **never
infers the mode from cache contents** — it is always the outcome of what was
requested and what the server advertised:

| Resolved mode | Meaning |
|---|---|
| `push` | Requested `push` (or `auto`, for every adapter but Go and Kotlin), or a `pull`/`hybrid` connection that downgraded after a method-not-found response (see below). |
| `pull` | Requested `pull` (or `auto`, for Kotlin), and the server advertised `diagnosticProvider`. |
| `hybrid` | Requested `pull`, negotiated pull, and the server also sends `publishDiagnostics`. gopls is known to do both, so Go is hybrid from the start; any other server is once it has pushed. |
| `pull-requested-but-unavailable` | Requested `pull` (or `auto`, for Go and Kotlin), but the server never advertised `diagnosticProvider` (e.g. typescript-language-server, zls, or gopls with `pullDiagnostics = false` in its options) — plumb logs one warning and the connection behaves as push. |

See [Troubleshooting → diagnostics mode](troubleshooting.md#how-do-i-read-the-resolved-diagnostics-mode)
for where the resolved mode is surfaced (`plumb doctor`, `lsp-status`,
`daemon_info`, `session_start`) and what the `-32601` downgrade looks like.

**What Go gets from it.** After a write, plumb asks gopls about the file and gets
an answer that is certain to be about that write, which the result labels
`authoritative post-write pass`. A push names no version for a file that is not
open, so plumb can only take the next one to be about the write
(`post-write pass, inferred from the server's next publish`). Everything else still
arrives by push: the errors a write causes in other files, the whole-workspace view,
and the diagnostics of `go.mod`, `go.work` and templates, which gopls does not answer
pulls for. A Go file the build leaves out is reported as not analysed.

gopls checks the files that depend on the edited one after it has answered for that
one, and publishes them together. Plumb waits for that until
`[edits] post_write_diagnostics_ms` has passed since the write, 5 seconds with
`await_diagnostics`. If it takes longer, an awaited result says that the other files
are not confirmed and gives no clean pass. When gopls has not even answered for the
edited file by then, the result says the diagnostics are pending, as it does when a
push is late.

The `diagnostics` tool waits for the same thing when it is asked about a file, because
gopls answers a pull without the package's `_test.go` files and publishes with them: a
name declared in both is an error only the publish has. On plumb's own source that takes
about 0.3 to 1 s for the first question about a file after any change, 1 to 2 s for 40
files (longer while gopls is still loading), and milliseconds from then on. If gopls has not published for a file within
5 seconds, because the project is very large or files keep changing several times a
second, the answer lists what the pull found and names the file as unverified instead of
calling it clean.

**Evidence-gated `auto` policy.** `auto` resolves to `pull` where there is evidence
for it and to `push` everywhere else. kotlin-lsp never pushes. For gopls (v0.25.0,
macOS arm64) it was measured with `write_file` on two files of plumb's own source, a
low-level package and a large one, with content not seen before on every write. In the
default 300 ms window the answer to a write that introduced an error lacked it in
28 of 32 cases under push and in none under pull; after a write that fixed the error it
was still listed in 2 of 32 against none. With `await_diagnostics` both found the error
every time, and the median call took 644 and 545 ms under push against 436 and 355 ms
under pull. A renamed function that broke 57 other files was reported with all of them
under both when awaited (644 against 432 ms), and under neither within the default
window, which is shorter than gopls needs for that many. typescript-language-server and
zls do not currently advertise `diagnosticProvider` under pull, so requesting `pull` for
either degrades to `pull-requested-but-unavailable` and behaves as push.
Set `[lsp.go] diagnostics = "push"` to go back to pushes only.

### Server initialization options (advanced)

`[lsp.<lang>].initialization_options` is a free-form table passed **verbatim** to
the language server as the LSP `initializationOptions` at `initialize`. plumb does
not validate or interpret the keys — they are whatever the specific server accepts.
When absent or empty, plumb sends no options, so the init handshake is byte-for-byte
unchanged from the default. It is a restart-bound, per-language escape hatch for
server-specific tuning plumb does not model with a dedicated field.

Interaction with pull diagnostics (gopls): a configured options table
replaces gopls's typed defaults, but pull mode still injects the experimental
`pullDiagnostics: true` flag into the sent table unless you set that key
yourself — an explicit user value (either way) always wins.

A configured table replaces **all** of gopls's typed defaults, including
`diagnosticsDelay = "0s"`, without which gopls holds each post-write
diagnostics pass back by about a second. Add that key to your own table to keep
edits' diagnostics fast.

The headline case is **Zig / zls**. By default zls reports only `ast-check` *syntax*
diagnostics; real compile and semantic errors require build-on-save, which is off
unless you turn it on:

```toml
[lsp.zig.initialization_options]
enable_build_on_save = true
build_on_save_step   = "check"   # a step defined in your build.zig
```

> **⚠ Cost & security — opt-in only.** `enable_build_on_save` makes zls run
> `zig build` on **every save**, which has a real CPU cost and **executes your
> project's own `build.zig` logic**. A project's `.plumb/config.toml` can set this
> only once you have run `plumb trust` on it, so do not trust a repository whose
> `build.zig` you would not run. Set globally, it applies to every Zig repository
> you open, whose build script then runs on save. plumb never turns build-on-save
> on for you.

### The Go language server and `GOWORK`

The `GOWORK` decision [the git child gets](#the-git-childs-environment) is also
made for the **Go language server** plumb starts for a workspace root, keyed on
that root: gopls resolves the same `go.work`, and from a worktree it would
otherwise answer `workspace_symbols` from the main checkout and never type-check
the worktree's files. A `GOWORK` under `[lsp.go]`'s `env`, or in gopls's own
`env` setting under `[lsp.go.initialization_options]`, is a choice and is used as
is. `session_start` shows a `Go LSP:` line naming the `go.work` when the server
serving the calling agent's workspace runs with `GOWORK=off` — or, when that
server has not started yet (a subagent's own worktree before its first semantic
call), the `go.work` it **will start** with `GOWORK=off` against, decided from
disk the same way. The daemon log says so when it starts one.

**The decision is made once per language-server start.** A running server keeps
the environment it started with, and so does one restarted after a crash or woken
from hibernation. Editing `go.work` — `go work use` to list a worktree, or
dropping a `use` line — therefore changes nothing for a server already running
for that root until it starts again. `plumb restart` is always enough. It is not
the only way: a server is torn down 90 s after the last connection using it
detaches (or switches workspace) and its last call ends, and the next one decides
again. That holds for a server started on demand for another root (a subagent's
worktree, say) as much as for a workspace's primary. The git child and the
`[tasks.<lang>]` commands decide afresh for every command, so they follow the
edit at once.

### Multiple language servers in one project

Enabling more than one language binds them all to the same workspace: a single
root can run several servers at once (e.g. Go + HTML for a web app). Each file is
routed to the server that owns its extension. The **primary** language is the one
resolved from root markers — with both `go.mod` and `index.html` present, `go`
wins — and is started on attach; **secondary** servers start lazily the first
time a file of their language is opened, and the sessions view lists every active
server. So to add HTML support to a Go project:

```toml
[lsp.html]
enabled = true   # gopls stays primary; the HTML server handles .html files
```

`workspace_symbols` consults the primary for a single-language root but **fans
out** across every server for a multi-language root (child markers or the
markerless census — see [Architecture → Workspace
detection](architecture.md#workspace-detection)), merging and deduplicating
results; the call/type hierarchies are URI-bearing and route per-file. Both
paths treat a **still-warming** server the same way: the query waits for it, and
if no server can answer yet the call reports that it is still warming rather
than returning an empty result — "no symbols here" and "nothing could answer
yet" are opposite facts and an empty list cannot distinguish them. The wait is
bounded once for the whole fan-out, not per server.
`diagnostics` aggregates across every server bound to the root.

---

## `[tasks.<language>]` — per-language build/test commands

Five built-in command slots per language, keyed by the `[lsp.<lang>]` id, plus
any slot the project names for itself — run by the `run_task` tool and the
`plumb build|lint|test|e2e|verify` and `plumb task <slot>` CLI.

```toml
[tasks.go]
build       = "go build ./..."
lint        = "golangci-lint run"
test        = "go test {verbose:-v} {run:-run} {target:./...}"   # placeholders — see below
e2e         = "go test -tags=integration ./..."
working_dir = ""                         # relative to the workspace root; "" or "." is the root
env         = { GOTMPDIR = "{workspace}/.testcache" }   # optional — see `env` below
# verify is a COMPOSITE (build then test); it stores no command of its own
```

A command is a **single argv executed without a shell** — shell metacharacters
(`&&`, `;`, `|`, `$(`, backtick, redirects) are rejected (`config.ParseTaskCommand`).
The only agent-supplied input that reaches the argv is `{target}` (up to 32
space-separated words, each its own argument and each shell-safe:
`^[A-Za-z0-9._/:@-]+$`) and a `{run}` test-name filter (see below). Shipped defaults exist
for common languages (Go fully populated; a slot is left empty rather than guess
an uninstalled tool). Output and runtime are bounded (100 KiB/200 lines, timeout).

**Which project's block.** `run_task`, `mutation_test` and `run_command` read
`[tasks.<lang>]` and `[[command]]` from the calling agent's own workspace. On a
`plumb serve` connection that several agents share, an agent that pinned itself
to another project (or a worktree) with `session_start` gets that project's
commands, `working_dir`, `env` and `plumb trust` state, not the connection's,
and its `agent_config` writes go to that project's `.plumb/config.toml`.

### `{target}` and its default

A placeholder is a **whole argv element**, in one of two spellings:

| written | no target given | target given |
|---|---|---|
| `{target}` | **error** — the command requires one | substituted |
| `{target:./...}` | `./...` | substituted |
| `{target:}` | the element is **omitted** | substituted |

The defaulted form is what makes scoping usable out of the box: the shipped
`go`, `python` and `rust` test commands carry one, so
`run_task {slot: "test", target: "./internal/tools"}` works with no configuration
and a bare `run_task {slot: "test"}` still runs the whole suite. A bare
`{target}` keeps its strict contract, so a command you wrote yourself never
silently guesses a scope. The empty default exists for runners where "everything"
is the *absence* of an argument (`cargo test`, `swift test`).

`typescript`, `swift` and `zig` ship without a placeholder: they scope through
runner-specific flags whose spelling depends on the project, and a wrong guess is
worse than none. Add your own `{target}` to those slots.

### `{run}` and `{verbose}` — a test-name filter and verbose output

`{target}` fills positionals — in practice packages — so it cannot run one
test, a pattern of tests, or show which tests were skipped. `run_task`'s `run`
and `verbose` arguments (and `mutation_test`'s `test_run`) fill two more
placeholders. Both follow `{target}`'s rule that an absent value adds nothing, so
an unscoped run builds the argv it always did:

| written | not asked for | asked for |
|---|---|---|
| `{run}` | omitted | the filter, as one argument |
| `{run:-run}` | omitted | `-run <filter>` |
| `{verbose:-v}` | omitted | `-v` |

The shipped defaults carry them where the runner has one: `go test {verbose:-v}
{run:-run} {target:./...}`, `pytest {verbose:-v} {run:-k} {target:}`, and
`cargo test {target:} {run:--}` (the filter goes to libtest after `--`, since
cargo's one positional is already `{target}`; cargo already lists every test, so
rust has no `{verbose}`). `typescript`, `swift` and `zig` carry neither.

The filter is validated like a target but admits what a test-name expression
needs: letters, digits, space and `._/:@|^$*+?()[]-`, up to 1000 characters, not
starting with `-` or a space (a bare `{run}` would otherwise put a flag such as
`-exec=…` on the command line). It reaches the command as **one** argv element and
no shell ever sees it, so `TestA|TestB` and `slow and not db` are inert text.

A filter that opens with an inline flag is **refused** when `go test -run` would
apply the flag to part of it only. Go splits a `-run` pattern at each top-level
`|` and `/` and compiles every part separately, so `(?i)write|delete` is
case-insensitive for `write` alone and silently skips the `Delete` tests
(`go test -list` applies the flag to the whole pattern, so it looks right). The
refusal suggests putting the flag on every part: `(?i)write|(?i)delete`, or
`(?i)TestFoo/(?i)bar` for a subtest. Without a `/`, grouping works too:
`(?i)(write|delete)`. This applies to `run_task`'s `run` and `mutation_test`'s
`test_run`.

A filter given to a command with no `{run}` is **refused**, as a target is — an
unfiltered run would report a green over tests nobody asked about — and the
refusal quotes the stored command and the placeholder to add. `verbose` on a
command with no `{verbose:<flag>}` is only **noted**: ignoring it changes how much
is printed, never what ran. On the composite `verify`, `verbose` reaches both
steps while `target` and `run` are not applied (and a note says so).

A command stored as an earlier shipped default — `go test {target:./...}`, or
`go test ./...` — is reconciled to the current one, by the equivalence described
next: with nothing asked for, all three build the same argv.

#### A stored command with the placeholder spelled out

If your config sets a slot to the shipped default **with the placeholder written
out** — `[tasks.go] test = "go test ./..."`, the command plumb shipped before the
placeholder existed — plumb restores the placeholder rather than refusing every
scoped call. The rewrite is an exact equivalence, never a guess: the two
spellings build the same argv when no target is given, so nothing about an
unscoped run changes, and a target lands in the position plumb's own default
designates.

It fires **only** for that exact match. `go test -count=1 ./...` and
`gotestsum ./...` are commands plumb never wrote, so they keep their refusal —
which now quotes the stored command and names the config file holding it, so you
can add a `{target}` where it belongs.

### Project-defined slots

`build`, `lint`, `test`, `e2e` and `verify` are Go's verbs, and they are not
every toolchain's. A slot named under `[tasks.<lang>]` that is not one of those
is a **project-defined slot**, run exactly like a built-in:

```toml
[tasks.typescript]
check = "pnpm run check"       # run_task {slot: "check"}  /  plumb task check
audit = "pnpm audit --prod"
```

A slot name is a lowercase identifier (`^[a-z][a-z0-9_-]{0,31}$`); a malformed
name, or one shadowing a built-in, is rejected at load rather than ignored, since
an ignored slot is a command you wrote and believe is configured. Project-defined
slots are trust-gated and validated identically to built-ins — the trust hash
binds every `(language, slot, command)` triple regardless of slot name.

They are deliberately **not agent-writable**: `agent_config op=set` works from a
registry of known keys, and a project-defined slot has no registry entry, so the
allowlist fails closed. Add one by editing `.plumb/config.toml` and running
`plumb trust`.

Because the vocabulary belongs to the workspace, `run_task`'s `slot` carries no
JSON-schema `enum` — a client would enforce one on its side and close the
vocabulary again. A slot with no command is refused with the list of slots that
have one, and `plumb task` with no arguments prints the same list.

The five built-in verbs are registered before any workspace is known, so a
project-defined slot cannot have a verb of its own; `plumb task <slot>` is the
CLI path to it, and works for the built-ins too.

### JavaScript package manager detection

The shipped `typescript` defaults name the package manager the workspace
declares, rather than assuming npm:

| the workspace has | build | test |
|---|---|---|
| `pnpm-lock.yaml` | `pnpm run build` | `pnpm run test` |
| `yarn.lock` | `yarn run build` | `yarn run test` |
| `bun.lockb` / `bun.lock` | `bun run build` | `bun run test` |
| `package-lock.json`, or nothing | `npm run build` | `npm test` |

A corepack `"packageManager"` field in `package.json` wins over a lockfile — it
is an explicit statement, whereas a lockfile can be a leftover. For the same
reason a non-npm lockfile wins over `package-lock.json` when both are present: an
abandoned npm lockfile is the usual residue of a migration.

This is not the "never guess an uninstalled tool" rule being relaxed — it is that
rule being applied. `npm run build` was *already* a guess for every JS/TS
workspace, and on a pnpm or yarn project it is frequently wrong rather than
merely unhelpful. A lockfile is the project stating its runner; reading it is
evidence. Note `bun run test`, not `bun test`: the latter invokes bun's own test
runner instead of the project's `test` script.

Only a slot still holding the shipped default is rewritten, compared byte for
byte. Anything you, your global config or the project set is left exactly as
written — including a command that names npm deliberately.

### `working_dir` — when the module is not at the root

Commands run from the workspace root unless `working_dir` names a subdirectory of
it. This matters for a **holder repository**: a root with no `go.mod`, only a
`go.work` pointing at a module below. There `go build ./...` fails instantly
(`directory prefix . does not contain modules listed in go.work`) while the tree
itself compiles perfectly, and `mutation_test` cannot run at all, because its
compile gate can never pass.

```toml
[tasks.go]
working_dir = "src"   # commands run in <workspace>/src
```

It is explicit rather than inferred: a workspace may hold several modules, and
silently relocating a command that already works is worse than asking. The value
must be relative and must not escape the workspace — checked lexically at load
and again **after symlink resolution** when it is resolved, so a `working_dir`
naming a symlink out of the tree is refused rather than silently followed. A
project-supplied `working_dir` is trust-gated exactly like a command, and it
makes *every* slot for that language project-supplied — choosing where the
shipped default runs is as much influence as choosing what it runs. A
`working_dir` that does not exist is refused before the command starts, naming
the directory and the setting it came from.

**Trust gate.** A task command supplied by a *project* `.plumb/config.toml` is
not run until the workspace is trusted with `plumb trust` (recorded per workspace
root in `DataDir/trust.json`, never in the project — a cloned repo cannot
self-trust). Trust is **bound to a hash of the trusted command set**: if any task
command is later added, removed, or changed, the grant no longer matches and the
command is refused until you re-run `plumb trust` — so an agent that rewrites a
trusted command cannot have the new command run without a re-prompt. A
`trust.json` written by an older plumb (the legacy boolean format) is treated as
untrusted and re-confirmed once on the next `plumb trust`. When it records trust,
`plumb trust` prints each command being trusted and flags any that invoke an
interpreter with inline code (`bash -c`, `sh -c`, `python -c`, `node -e`,
`perl -e`, `ruby -e`) — arbitrary code execution by design, so review it before
trusting. Default- and global-config commands always run.

### `env` — the environment the commands run with

`env` sets environment variables on every command of the language — `run_task`,
`mutation_test`'s compile and test steps, and `plumb build|test|…`:

```toml
[tasks.go.env]
GOTMPDIR = "{workspace}/.testcache"   # what plumb's own `make test` sets
```

It exists so a stored command can run the way the project's CI does. plumb's CI
runs `make test`, which puts `t.TempDir()` inside the checkout; `go test` under
`run_task` put it in the system temp directory, so a test that depended on the
difference passed locally and failed on CI. plumb's own `.plumb/config.toml` sets
exactly the entry above.

- **It extends the inherited environment**, like `[git] env`: an entry replaces
  the inherited value of its name, and the rest survive. A project's entries
  compose with your global ones per name, whichever TOML spelling it uses.
- **Placeholders.** `{workspace}` is the workspace root and `{working_dir}` the
  directory the command runs in; they expand at run time, so when `mutation_test`
  re-roots a command into another worktree they follow it there. Any other
  `{…}` token is rejected at load.
- **`GOTMPDIR` / `TMPDIR` directories are created** when they lie inside the
  workspace (checked after resolving symlinks), because `go` refuses to run
  without them and a fresh worktree has none — the job `make test`'s
  `$(TESTCACHE)` prerequisite does. Nothing outside the workspace is created.
- **`GOWORK`.** The entries are in place before the automatic `GOWORK=off`
  decision (see [`[git]`](#the-git-childs-environment)), so a `GOWORK` here is used
  as is — the same rule an inherited `GOWORK` follows.
- **Reported.** `run_task` prints the applied entries (`env: GOTMPDIR=…`); a value
  whose name marks it a credential (`…TOKEN`, `…SECRET`, `…PASSWORD`, …) or that
  the redactor recognises is shown as `[REDACTED]`. `plumb config show` lists each
  entry with its provenance.

**Trust.** An environment variable changes what a command runs as surely as the
command does (`PATH`, `GOFLAGS=-toolexec=…`, `LD_LIBRARY_PATH`), so a project's
`env` is trust-gated like a command: every entry is part of the hash `plumb trust`
records, a changed value needs a new `plumb trust`, and a project `env` makes
*every* slot of that language project-supplied, shipped defaults included — the
rule `working_dir` follows. The one exception is Go's scratch directory inside
the workspace: `GOTMPDIR` set to `{workspace}` or `{workspace}/<relative path>`
moves go's temporary files and changes neither what runs nor where, so on its
own it needs no trust (it is still hashed, and still applied); a checked-in
`GOTMPDIR = "{workspace}/.testcache"` therefore works in every fresh clone and
worktree. A refused command names the setting that made it project-supplied.
`plumb trust` lists the entries and flags the ones that change which program or
code runs (`PATH`, `GOFLAGS`, `GOENV`, `GOPROXY`, `CC`, `HOME`, `GIT_*`, `CGO_*`,
`NODE_OPTIONS`, `PYTHONPATH`, `RUSTC_WRAPPER`, `CARGO_TARGET_*`, `DYLD_*`, …). Names must be portable
(`^[A-Za-z_][A-Za-z0-9_]*$`), values may not contain NUL, and the dynamic-loader
injection variables `LD_PRELOAD`, `LD_AUDIT`, `DYLD_INSERT_LIBRARIES` and
`DYLD_FORCE_FLAT_NAMESPACE` are refused in every layer: they run extra code in
every process a command starts, and no build or test needs them. The table itself
is config-only; a single call's own changes are the subsection below.

**Per-call overrides — `run_task`'s `env` and `unset`.** The table above is the
project's standing environment; a call may change the environment for itself
without touching it. `env = { MODE = "experiment" }` sets names for that call,
and `unset = ["GOTMPDIR"]` removes them — an inherited entry and a table entry
alike, so a stored command that mirrors CI's temp directory can be reproduced
under the system one. Values take the same `{workspace}` and `{working_dir}`
placeholders, a `GOTMPDIR`/`TMPDIR` inside the workspace is created for them the
same way, and the response lists what was applied, noting any value that replaced
a table entry or removed one.

The constraint is the point, and it cuts both ways. A name that decides *which
program or code* a command runs — `PATH`, `GOFLAGS`, `GOWORK`, `GOENV`, `GOPROXY`,
`CC`, `HOME`, `GIT_*`, `CGO_*`, `NODE_OPTIONS`, `PYTHONPATH`, `RUSTC_WRAPPER`,
`CARGO_TARGET_*`, `DYLD_*`, `MAKEFLAGS`, … — is refused whether a call sets it or
removes it: setting one replaces what the stored command runs, and removing a
configured `GOFLAGS=-mod=vendor` or `GOWORK=off` changes what it builds just as
surely — the state being removed is the one `plumb trust` approved. The
dynamic-loader variables above are refused here too. A project that needs one of
these writes it in the table, where `plumb trust` lists it and flags it.

That refusal list is a **guard rail, not a boundary**, and it cannot be completed:
`make` imports every variable of its environment as a make variable, so any name a
Makefile reads with `?=` — or leaves undefined — steers that build by name alone.
The table's `plumb trust` gate is the real consent; the per-call rule exists so a
call cannot change what a trusted command does through the names that list is
known to read, and what `run_task` promises is the argv: the stored command, with
no shell and no agent-supplied command line. Everything else about a per-call
change is the shape rule — a portable name, one bounded line with no control
characters, at most 4096 bytes, no
unknown `{…}` token (refused here exactly as it is at load, so a typo does not
reach the command as literal text), at most 64 names in one call — and naming one
variable in both lists is refused as contradictory.

## `[[command]]` / `[commands]` — safe command execution

Run workspace commands (build/test/lint/scripts) from within plumb, two ways.

**`run_command` — the safe default.** A named allow-list of **fixed-argv**
commands. The argv is never built from agent free-text, so it is injection-proof
by construction; the one exception is a single `{target}` token, bounded to one
shell-safe argument (`[A-Za-z0-9._/:@-]`).

```toml
[[command]]
name         = "test-one"
exec         = ["go", "test", "-run", "{target}", "./..."]  # fixed argv; optional {target}
working_dir  = "."          # relative to the workspace root; must not escape it
timeout      = "60s"        # default 60s
allow_writes = true         # sandbox: may write inside the workspace (default: only $TMPDIR/caches)
deny_network = false        # sandbox: cut network for this command (default: allowed)
```

**`[commands]` — the execution policy table.**

```toml
[commands]
require_sandbox = false     # if true, refuse to run a command when no OS sandbox is active
```

> **Removed in 0.17.3: the `execute_shell_command` tool, and the two keys that
> gated it.** plumb no longer registers an ad-hoc `sh -c` tool. Use `run_command`
> with a `[[command]]` allow-list entry (a fixed argv, no free text on the command
> line), or `run_task` for an ordinary build/lint/test slot.
>
> `[commands] allow_shell` and `[commands] deny_network` went with it, so
> `require_sandbox` above is the whole table. Delete both keys from your config;
> nothing else is needed. An existing config keeps loading either way — plumb
> ignores an unknown key — and a workspace already granted `plumb trust` keeps its
> grant, since the key has not changed. A leftover key in a *project*
> `.plumb/config.toml` is still trust-gated (only `require_sandbox` is on the
> `[commands]` free-list) and `plumb trust` discloses it as a `[commands]` key
> plumb does not recognise. Table-level `deny_network` never applied to
> `run_command`: set `deny_network` on the individual `[[command]]` entry.

**Trust gate.** A `[[command]]` entry supplied by a *project* `.plumb/config.toml`
is honoured only after `plumb trust` (recorded per workspace root in `DataDir/trust.json`, never in
the project — a cloned repo cannot self-enable execution). Commands and policy in
your *global* config are user-authored and always honoured. Editing a command in
the TUI Settings **Commands** tab auto-trusts that workspace. A project that
declares its own `[[command]]` block **replaces** the global allow-list entirely
(global entries are shadowed while the project defines any) — to keep a global
command in a project, redefine it there.

**OS sandbox.** `run_command` runs under a best-effort write jail: reads and process
execution stay permissive (toolchains need them), writes are confined to a
temp/cache set plus the workspace (when `allow_writes`), and the network is cut
only when `deny_network`. macOS uses `sandbox-exec`, Linux uses `bwrap`; when the
sandbox binary is absent the command runs unsandboxed with a clear status note
(set `require_sandbox = true` to refuse instead). plumb's own runtime dir
(`<cache>/plumb`) is excluded from the writable set so a command cannot clobber
the daemon's socket/locks. Output and runtime are bounded (100 KiB/200 lines,
timeout).

**Two limits to understand.** (1) The sandbox is **integrity-only, not
confidentiality**: reads stay permissive and a command inherits the daemon's
environment, so a trusted `[[command]]` entry can *read* any file or secret your
user can (`~/.ssh`, API keys in the daemon env). Set that entry's `deny_network =
true` (default false, since an allow-list argv is deliberate) when it has no
business reaching the network — a read secret then cannot be exfiltrated over the
wire. When a command runs with the network off, the tool's reply says
`network=off` with a note, so the agent can tell you to flip it. Still: only
trust a project's own commands for repositories you trust. (2) The writable set is tuned for **Go** (build
cache, module cache, `$TMPDIR`, the workspace). Other toolchains that write
outside those (e.g. `cargo`'s `~/.cargo/registry`, `npm`'s cache) may need
`allow_writes` and may fail under `require_sandbox = true`; only Go is validated.
Commands inherit the daemon's environment so `go`/`npm`/linters find their
toolchain.

## `agent_config_writes` — agent-writable config (top level)

```toml
agent_config_writes = false   # default off; user-settable only
```

When `true`, the `agent_config` tool may write a small allowlist of project
config keys: the `[tasks.<lang>]` slots plus `log_level`, `ui.theme`,
`ui.path_style`, `topology.exclude_patterns`. Every other key — including this
knob itself and all safety guardrails — is never agent-writable.

`quality.analysers` was on that list and is not any more. `agent_config` writes
at project scope only and `[quality]` is read from the global config, so every
use of it was a silent no-op reported as success.

Agent writes are validated and applied atomically, tagged
`provenance=agent` in a (gitignored) `.plumb/config.provenance.json` sidecar,
shown by `plumb config show`, and revertible with `plumb config unset <key>`.
The knob is editable only by the user (e.g. the TUI Settings screen).

---

## Environment variables

Environment variables are the highest-precedence layer **of the process that reads
them**, and for most of the table below that process is the daemon. A daemon that
`plumb serve` or `plumb restart` launches gets an environment built from the
[service profile](#the-service-environment-serviceenv), not from your shell or your
client, and `PLUMB_*` names are never recorded there. So exporting
`PLUMB_STRICT_EDITS=1` in a client's MCP configuration does not change that daemon:
**set the key in `config.toml` instead.** The variables do apply to:

- a daemon started by hand (`plumb daemon`), and any daemon while
  `[daemon] account_authority = false`;
- the `plumb` command you run, so `plumb config show` can report an environment
  value the running daemon does not have. It then names those variables under the
  table;
- the hooks, which run in the client's environment, and `plumb serve`, which reads
  its own `PLUMB_WORKSPACE`, `PLUMB_ALLOWED_DIRS`, `PLUMB_MULTIPLEXED`,
  `PLUMB_NAMESPACE`, `PLUMB_PROXY_RECONNECT` and `PLUMB_PROXY_HEARTBEAT`.

Booleans accept
`1`/`true`/`yes`, and any other value means off. `PLUMB_SHOW_WRITE_DIFF` and
`PLUMB_GIT_ALLOW_WRITES` instead treat only `0`/`false`/`no` as off; all three
keep their configured default when unset (on for those two, off for
`PLUMB_RELAY_WRITE_DIFF`).

| Variable | Overrides |
|---|---|
| `PLUMB_LOG_LEVEL` | `log_level` |
| `PLUMB_LOG_FORMAT` | `log_format` |
| `PLUMB_LOG_FILE` | `log_file` |
| `PLUMB_STRICT_EDITS` | `edits.strict` |
| `PLUMB_WRITE_RATE_LIMIT` | `edits.rate_limit_per_minute` |
| `PLUMB_POST_WRITE_DIAG_MS` | `edits.post_write_diagnostics_ms` |
| `PLUMB_POST_WRITE_CROSS_FILE` | `edits.post_write_cross_file` |
| `PLUMB_COMPILE_GATE` | `edits.compile_gate` |
| `PLUMB_POST_WRITE_CROSS_FILE_SETTLE_MS` | `edits.post_write_cross_file_settle_ms` |
| `PLUMB_CONCURRENT_WRITE_SKEW_MS` | `edits.concurrent_write_skew_ms` |
| `PLUMB_SHOW_WRITE_DIFF` | `edits.show_write_diff` |
| `PLUMB_RELAY_WRITE_DIFF` | `edits.relay_write_diff` |
| `PLUMB_BLOCK_DIRTY_WRITES` | `edits.block_dirty_writes` |
| `PLUMB_FSYNC` | `edits.fsync` |
| `PLUMB_REFUSE_HOME_ROOTS` | `walk.refuse_home_roots` |
| `PLUMB_GIT_ALLOW_WRITES` | `git.allow_writes` |
| `PLUMB_GIT_ALLOW_DESTRUCTIVE` | `git.allow_destructive` |
| `PLUMB_GIT_ALLOW_PUSH` | `git.allow_push` |
| `PLUMB_GIT_COMMIT_TRAILER` | `git.commit_trailer` |
| `PLUMB_GIT_WRITE_TIMEOUT` | `git.write_timeout` |
| `PLUMB_GIT_DETACH_AFTER` | `git.detach_after` |
| `PLUMB_AUTO_ATTACH` | `workspace.auto_attach` |
| `PLUMB_AUTO_ATTACH_PERSIST` | `workspace.auto_attach_persist` |
| `PLUMB_LSP_QUERY_TIMEOUT` | `lsp_query.timeout` |
| `PLUMB_TOOLS_PROFILE` | `tools.profile` |
| `PLUMB_PERSIST_SESSION_STATE` | `session.persist_state` |
| `PLUMB_CONTEXT_HINTS` | `context.hints` (`on`/`off`, read by the hook too) |
| `PLUMB_WAKE_WINDOW` | `collab.wake_window_seconds` (read by the Stop hook) |
| `PLUMB_WAKE_PEER_WINDOW` | `collab.wake_peer_window_seconds` (read by the Stop hook) |
| `PLUMB_ACCOUNT_AUTHORITY` | `daemon.account_authority` |
| `PLUMB_TOOL_EXEC_TIMEOUT` | `daemon.tool_exec_timeout` (`0` or `off` removes the limit) |
| `PLUMB_WRITE_TIMEOUT` | `daemon.write_timeout` (`0` or `off` removes the limit) |
| `PLUMB_XCODE_AUTO_BUILD_SERVER` | `xcode.auto_build_server` |

One time limit has no config key, only a variable. It takes a Go duration such as
`45s`.

| Variable | Default | Limits |
|---|---|---|
| `PLUMB_DAEMON_START_TIMEOUT` | `30s` | How long `plumb serve` waits for a daemon it launched to accept connections (at most `5m`); read by `plumb serve`, so set it in the client's environment |

---

## Validation rules

`plumb` refuses to start with an invalid config (and reports it via
`plumb doctor`):

- `log_level` ∈ {`debug`, `info`, `warn`, `error`}; `log_format` ∈ {`text`, `json`}.
- `cache.max_size`, all `edits.*_ms`, `edits.rate_limit_per_minute`,
  `quality.timeout_ms`, `quality.max_findings_per_file`, `lsp_query.timeout`,
  `daemon.tool_exec_timeout`, and `daemon.write_timeout` must be non-negative.
- `quality.mode` ∈ {`background`, `sync`} (empty allowed → default).
- `context.holdout_percent` must be between 0 and 100.
- An enabled `[lsp.<language>]` must set `command`.

---

## Annotated sample `config.toml`

Every value below is the compiled-in default — copy only the lines you want to
change.

```toml
log_level  = "info"      # debug | info | warn | error
log_format = "text"      # text | json
log_file   = ""          # empty = daemon log under the OS log dir (~/Library/Logs/plumb on macOS)

[ui]
theme = "plumb"          # global only; set via the TUI Settings picker

[cache]
ttl      = "5m"
max_size = 1000

[edits]
strict                    = false   # require read_file before edit_file / symbol edits
rate_limit_per_minute     = 120     # 0 disables
post_write_diagnostics_ms = 300     # ceiling; effective wait adapts down to observed latency; 0 disables
post_write_cross_file          = true  # flag NEW errors the edit introduced in OTHER files (edit A breaks B)
compile_gate                   = true  # with fail_on_new_errors, compile a Go change before writing it
post_write_cross_file_settle_ms = 200  # bounded grace for dependent-file re-publishes; 0 compares immediately
concurrent_write_skew_ms  = 100     # clock-skew allowance for concurrent-write detection
show_write_diff           = true    # append a diff to every content-changing write response
relay_write_diff          = false   # ask the agent to show that diff to the user in its reply

[walk]
refuse_home_roots = true            # macOS TCC guard; no-op elsewhere

[workspace]
auto_attach            = false      # synthetic-root fallback when no marker found
auto_attach_persist    = false      # create .plumb/ at the synthetic root (implies auto_attach)
allow_dependency_reads = true       # read/search the Go module cache (GOMODCACHE) + GOROOT read-only; writes there always refused
extra_roots            = []         # additional read-WRITE directories, additive to the workspace ($VAR-expanded)
read_roots             = []         # additional read-ONLY directories (vendored deps, shared libs), additive ($VAR-expanded)

[git]
allow_writes       = true                   # add, commit, switch, merge, branch/tag create, stash, rebase of your own branch
allow_destructive  = false                  # reset, clean, checkout… (also needs confirm:true)
allow_push         = false                  # push, fetch, pull (also needs confirm:true)
protected_branches = ["main", "master"]     # never force-pushable
commit_trailer     = false                  # stamp commits with a Plumb-Session: <name> trailer
env                = {}                     # extra env for the git child (hooks see it); trust-gated
write_timeout      = "10m"                  # bound on a mutating git child before plumb kills it; trust-gated
detach_after       = "45s"                  # a slower write returns "still running in the background"; trust-gated

[quality]                                   # GLOBAL ONLY — a project value is never read
enabled               = false               # post-write offline analysers
mode                  = "background"         # background | sync
analysers             = ["golangci-lint"]   # names, not paths; unknown names are skipped and logged
timeout_ms            = 2000
max_findings_per_file = 5

[quality.bin]                               # optional explicit executables
# ruff = "~/.local/bin/ruff"

[topology]
enabled                 = true              # on by default; set false to opt out
resync_on_attach        = false
exclude_patterns        = []
max_file_size_bytes     = 524288            # 512 KiB
extract_timeout_seconds = 10                # abandon one file's parse after this long (0 = the 2 min ceiling)
resync_batch            = 100               # files per pause during a full resync (0 disables)
resync_pause_ms         = 25                # pause after each batch, ms (0 disables)
resync_interval_minutes = 60                # periodic full resync FALLBACK (suppressed while watch is on); 0 disables
watch                   = true              # OS-level file watching: re-index on change, whoever made it

[session]
idle_threshold_minutes    = 30              # TUI idle marker threshold (cosmetic)
eviction_ttl_minutes      = 60              # daemon force-closes a connection idle this long; 0 disables
persist_state             = true            # persist read-tracking + pinned workspace + session identity across a daemon restart (env PLUMB_PERSIST_SESSION_STATE)
persist_state_ttl_minutes = 1440            # how long a gone serve's EXPENDABLE state (reads, pins, routing) lingers after it was last seen; 0 disables pruning. The identity record is retained regardless of age.

[daemon]                           # global only
account_authority = true           # one daemon per account; restart to apply
tool_exec_timeout = "10s"          # one read_file call; "0" removes the limit
write_timeout     = "30s"          # one response write to a client; "0" removes the limit

[lsp_query]
timeout = "30s"          # per-operation cap; 0 disables; global only

[lsp.go]
command      = "gopls"
args         = []
root_markers = ["go.mod"]
enabled      = true

[lsp.python]
command      = "pyright-langserver"
args         = ["--stdio"]
root_markers      = ["pyproject.toml", "setup.py", "pyrightconfig.json"]
weak_root_markers = ["requirements.txt", "uv.lock", "*.py.lock"]
enabled           = true # auto-activates when pyright-langserver is on PATH; false excludes

[lsp.java]
command      = "jdtls"
args         = []
root_markers = ["pom.xml", "build.gradle", "build.gradle.kts", ".classpath"]
enabled      = true      # auto-activates when jdtls (+ Java 21+) is on PATH; false excludes

# rust, swift, typescript, zig, kotlin, and html share the same shape and are
# also enabled by default — each activates when its server binary is on PATH.
```
