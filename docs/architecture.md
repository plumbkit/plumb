# Architecture

Plumb is an MCP (Model Context Protocol) server that exposes LSP (Language
Server Protocol) capabilities to LLMs.  Instead of dumping raw source files
into an LLM's context, clients call structured tools (`workspace_symbols`,
`read_symbol`, `find_references`) and receive focused, language-aware
answers from a real language server running under the hood.

## Layers

```mermaid
flowchart TD
    P["Presentation — internal/cli · internal/clientsetup · internal/tui · internal/web · cmd/*"]
    A["Application — internal/tools"]
    I["Intelligence — internal/topology (SQLite/FTS5)"]
    D["Domain — internal/config · session · stats · memory · collab · cache · history · …"]
    T["Transport — internal/mcp · internal/lsp"]
    F["Foundation — internal/paths · fsync · sqlitex · redact · quality · render · …"]
    P --> A --> I --> D --> T --> F
```

**Rule: lower layers must never import higher layers** (an arrow reads "may
import").  The transport layer knows nothing about tools or the CLI; tools know
nothing about the TUI.  The rule is data, not convention: `internal/arch/layers.go`
assigns every first-party package a layer, and tests reject an import that
inverts the order, a package missing from the map, and a stale entry.  Read that
file rather than guessing where a package sits.

### Package map

Grouped by layer, lowest first.

**Foundation** — stdlib-adjacent primitives that import nothing above them.

| Package | Role |
|---|---|
| `internal/arch` | The layer map above, as data, and the tests that enforce it |
| `internal/paths` | The one source of plumb's OS-appropriate config, data, state, log and runtime directories (via `adrg/xdg`) |
| `internal/account` | Who this process runs as, and so where the account-wide files live |
| `internal/service` | The service launch profile: which binary is the account's daemon and which global directories it serves from (`plumb service`) |
| `internal/fsync` | `AtomicWrite`, the shared durable-write path every write tool uses |
| `internal/sqlitex` | The one place a SQLite DSN is built (the driver silently ignores the wrong pragma spelling) |
| `internal/syncx` | Waiting primitives the pools share: opening one resource per key without holding the pool's lock, and a bounded wait for a component to stop |
| `internal/ignore` | Gitignore-style exclusion shared by every filesystem walk |
| `internal/fswatch` | Recursive OS file watching for the topology and LSP watchers; picks a backend that never opens watched files (FSEvents via purego on macOS, inotify on Linux, none on kqueue-only platforms) so `.plumb`'s SQLite locks survive a watcher stopping |
| `internal/procgroup` | Process-group primitives for child processes: lead a group, signal it as a unit, and (Linux) die with the parent. Shared by the LSP supervisor and the command and git child runners in `internal/tools` |
| `internal/tokenise` | Identifier tokenisation shared by the topology and memory FTS indexes |
| `internal/textfmt`, `internal/textdiff` | Stdlib-only text primitives; Myers line diffs rendered and applied as unified diffs (used by write responses and the history store), and a three-way merge (used by `change_set`) |
| `internal/toolerror`, `internal/callphase` | The structured tool-failure `kind` contract; per-call phase timing (lock wait, render, diagnostics wait, …) carried in a context |
| `internal/redact` | Strips likely secrets from anything persisted (memories, history diffs, mail) |
| `internal/separateenv` | Whether a test harness runs somewhere it may start a daemon of its own |
| `internal/theme`, `internal/render` | UI-agnostic colour palettes shared by the TUI and the web UI; shared, pure CLI/TUI presentation helpers |
| `internal/quality` | Offline post-write code analysers against changed files; findings appended to write responses. `registry.go` is the closed set of names `[quality] analysers` accepts and which of them have adapters; `golangcilint` and `ruff` are the two that do |
| `internal/clientcaps`, `internal/clienttemplates` | Static per-client capability data; the per-client instruction prose handed to an agent |

**Transport** — the wire.

| Package | Role |
|---|---|
| `internal/mcp` | MCP server, `Tool` interface, stdio transport, hook callbacks |
| `internal/lsp` | `lsp.Client` interface (23 methods), process supervisor (each server leads its own process group; see "Language-server process lifecycle") |
| `internal/lsp/jsonrpc` | JSON-RPC 2.0 over LSP content-framed stdio (server-request support); mock for testing |
| `internal/lsp/protocol` | LSP types and method-name constants |
| `internal/lsp/watcher` | Tracks the file-watcher globs a server registers, and filters `didChangeWatchedFiles` to what it asked for |
| `internal/lsp/lsptest`, `internal/lsp/conformance` | A scenario-driven fake language server, and the reusable adapter contract that runs against it |
| `internal/lsp/adapters/base` | The half of every adapter that is identical across servers: all 23 `lsp.Client` methods, capability cache, notification fan-out, server-request handler, error labelling. Adapters embed `*base.Adapter` |
| `internal/lsp/adapters/{gopls,pyright,jdtls,rust,swift,zig,typescript,kotlin,html}` | The nine adapters (two first-class, seven validated), each embedding the base adapter. Each activates automatically when its server binary is on `PATH` (`jdtls` also needs a Java 21+ runtime); set `[lsp.<language>] enabled = false` to exclude one |

**Domain** — plumb's own concepts.

| Package | Role |
|---|---|
| `internal/config` | TOML config, XDG path resolution, project-config merging; `config.Store` holds the live global base (atomic pointer + generation + observers) for hot-reload |
| `internal/session` | Per-connection session registry with client identity tracking |
| `internal/sessionstate` | The per-connection state that survives a daemon restart (read tracking, pinned workspace, identity) |
| `internal/stats` | Global SQLite tool-call statistics, row-scoped by workspace and session (WAL, per-tool summary, P95, client-aware, `user_version` 26); also holds the `episodic_memories` table for idle-session summaries |
| `internal/history` | The write-diff history store (`history.db`): every file change plumb makes, as a compressed diff linked to its tool call |
| `internal/memory` | Per-workspace markdown memory store (`<workspace>/.plumb/memories/`); also the pure half of `plumb memory audit` (`audit_*.go`): which code names a memory's prose mentions, which date it describes the code as of, and the verdict that follows from what was found |
| `internal/collab` | The per-workspace store behind intents and the mailbox (`collab.db`) |
| `internal/cache` | Sharded TTL cache + LSP invalidator |
| `internal/contexthints` | The bounded observation ledger and per-agent allowance behind advisory context hints |
| `internal/daemons` | A read-only census of this account's `plumb daemon` processes (behind `plumb debug daemons` and the `plumb doctor` Daemon section) |
| `internal/identity` | What a connection knows about the agents that share it: the identities seen and declared, whether a call can be attributed to its caller, who is fighting over the workspace pin, and which workspace declarations were refused. `internal/cli` persists these facts and acts on them |
| `internal/testkit` | Helpers shared by the tests of several packages; no production package imports it |
| `internal/fsguard` | Guards filesystem walks against macOS TCC false-positive prompts on protected dirs ($HOME, Desktop, Documents, …) |
| `internal/langsupport` | The registry of each language's structural engine and LSP adapter: the single source of truth, and the seam for moving a language between engines |
| `internal/minchange` | The deterministic engine behind `minimal_diff_review` |
| `internal/semantics` | The embedding client for opt-in semantic re-rank of `topology_search` (hosted or user-run HTTP endpoints; plumb bundles no model) |
| `internal/monitor` | Process resource-usage snapshots (CPU %, memory) plus the daemon start time, with per-OS implementations; feeds the TUI daemon metrics and its uptime baseline |
| `internal/xcodebsp` | Inspects an Xcode workspace for SourceKit-LSP build-server configuration (side-effect free) |

**Intelligence**

| Package | Role |
|---|---|
| `internal/topology` | SQLite/FTS5 semantic graph; background indexer; Go AST + pure-Go tree-sitter (gotreesitter — every indexed language, Swift included) (`extractors/{golang,treesitter}`); search + BFS explore/impact/affected/routes |

**Application**

| Package | Role |
|---|---|
| `internal/coord` | Maps a write to the functions and types it touches, from topology spans, and says whether two changes share one; behind the symbol lines of a stale-read refusal. Also divides a file several agents changed into each one's lines (`share.go`), behind `git commit` with `own_changes` |
| `internal/lsppool` | The running language servers: finds a path's project and languages, keeps one server per (root, language) for every session on it, hibernates idle ones, restarts those whose config changed, and routes each call to the server that owns its file |
| `internal/tools` | MCP tool implementations (63 tools — see `docs/tools.md`); `WriteDeps` bundles write-tool dependencies; the `txlog` subpackage is the transaction rollback WAL. Also the I/O half of `plumb memory audit` (`memory_audit*.go`, no MCP tool): the read-only git reads, the Go declaration screen and the `paths:` routing check |

**Presentation**

| Package | Role |
|---|---|
| `cmd/plumb` | Entry point — calls `cli.Execute()` |
| `internal/cli` | Cobra subcommands (see the [CLI reference](cli-reference.md)); the daemon, its control socket and the resilient `serve` proxy; per-connection session wiring; the topology, memory and collaboration stores the sessions share; client hooks; the daemon-free `plumb memory audit` report (`memory_cmd.go`) |
| `internal/clientsetup` | `plumb setup` and `plumb skills`: each client's config format, registering plumb in it and removing it, and the skill files shipped with plumb |
| `internal/termout` | What the commands print: styled output that degrades to plain text in a pipe, the logo, and whether a terminal is attached |
| `internal/tui` | Bubble Tea v2 TUI: dashboard widgets, sessions, memory, logs, settings, stats, and recent calls |
| `internal/web` | The opt-in, loopback-only web UI, hosted inside the daemon (see [Web UI](web.md)) |
| `cmd/smoke`, `cmd/clientsmoke` | Test-only end-to-end harnesses: `smoke` drives a real `plumb serve` over the MCP wire protocol; `clientsmoke` checks plumb through each supported client CLI (on demand, behind build tags) |

`internal/domain` and `internal/workspace` are empty placeholder directories
(`.gitkeep` only); nothing imports them and they are not in the layer map.

### The base adapter's exported surface

`internal/lsp/adapters/base` is the half of every adapter that is identical
across servers: the plumbing behind all 23 `lsp.Client` methods, the capability
cache, the notification fan-out, the server-request handler, and the
`"<server> <label>: <cause>"` error labelling. Adapters embed `*base.Adapter`
and shadow only what their server does differently.

**Its exported surface is exactly `lsp.Client`, and must stay that way.** Go
promotes an embedded type's exported methods into all nine adapters, and
`internal/lsppool` resolves optional capabilities *structurally* — so one extra
exported method here silently opts every language server into a capability it
does not have.

The consequences for anyone editing that package:

- Escape hatches are package-level **functions** (`base.Call`, `CallPtr`,
  `CallRaw`, `Notify`, `Wrap`), never methods.
- `base.OpenTracker` accounts for the documents every adapter has open. Each
  `base.Adapter` owns one and routes `DidOpen` and `DidClose` through it
  (`OpenTracker.Open`, `OpenTracker.Close`), which counts the calls holding a
  document: it is closed when the last lets go. swift/zig/html/kotlin, which open
  documents lazily for their own queries, take the tracker from
  `base.NewOpenTracker`, hold it as a **named field**, never embedded, and wrap
  each query that needs the document open in `OpenTracker.Hold`, so a request in
  flight keeps its document open and the next query reopens it instead of
  assuming it open. pyright and typescript-language-server need the same six
  requests held and get them from one place, `base.LazyAdapter` (which exports
  exactly `lsp.Client` and keeps the tracker as a named field), so
  `find_references` by `symbol_name` finds a symbol in a file the server does not
  hold. The tracker is also the one place a `didOpen` or `didClose`
  leaves the adapter, so it announces each to the adapter's subscribers just
  before sending it (`$/plumb/documentOpened`, `$/plumb/documentClosed`, never
  put on the wire); the diagnostics invalidator hears them through the same
  `Subscribe` that carries `publishDiagnostics`, and so knows exactly which closes
  a server owes an answer to.
- Five tests guard it: `TestLazyAdapter_ExportsExactlyTheLSPClientSurface`,
  `TestExportedSurface_IsExactlyLSPClient`,
  `TestAdapters_OptionalInterfaceSurface`,
  `TestLazyOpenAdapters_LanguageIDAndExportedSurface`, and
  `TestLazyOpenAdapters_DidOpenMatrix` — the per-method `didOpen` count of each
  lazy-open adapter, in both directions. **The ensure-open set is asymmetric on
  purpose**, so making the two sides "consistent" is not tidying; it is a
  behaviour change the matrix will catch.

### Structural extractors and their memory discipline

`internal/topology/extractors/` holds two engines, and which one is
production for a language is a deliberate per-language choice
(`internal/langsupport` is the registry, and the seam for moving a language):

| Extractor | Status |
|---|---|
| `golang` | Go, via `go/parser`+`go/ast` (no CGo) |
| `treesitter` | gotreesitter (pure Go), pinned in `go.mod`, embeds the `grammars` package (~+26 MB). Python, Ruby, C, C#, Elixir, Scala, PHP, JSON, CSS, SCSS, XML, Lua, C++, Objective-C, Dart, JavaScript, Rust, Zig, Kotlin, Swift, Java, Bash, HCL, SQL, Dockerfile, TOML, YAML, Markdown, HTML. JavaScript (`.js`/`.mjs`/`.cjs`) and TypeScript/TSX/JSX (`.ts`/`.tsx`/`.jsx`) are primary here, and so is Swift. `callresolve.go` holds the one set of rules by which all of them match a call to its callee |

Config/IaC/markup grammars extract named declarations; TOML/YAML/Markdown/HTML
also index nesting via containment edges, and HTML and Markdown are flagged
`PreferStructuralOutline` so outline tools use the Map over the noisy LSP.

**Memory discipline.** Each extractor decodes its grammar **lazily** — a
`lazyGrammar` resolved on first `Extract`, not in the constructor — and
`defer tree.Release()`s its parse arena back to gotreesitter's pool after the
walk. So grammar memory scales with the languages a workspace actually
contains rather than the full supported set, and a resync recycles one arena
instead of allocating per file. This is why idle daemon RSS is dominated by
that pool rather than by a leak.

### Charm dependency rule

Plumb's UI stack is Bubble Tea v2 only. Use `charm.land/bubbletea/v2`,
`charm.land/lipgloss/v2`, and `charm.land/bubbles/v2` for all TUI and CLI
presentation work. Do not add or import the v1 module paths (`charm.land/bubbletea`,
`charm.land/lipgloss`, or `charm.land/bubbles`); mixing v1 and v2 Charm modules
causes incompatible model, command, and style types.

## Plumb Topology vs. LSP (The Dual-Engine Architecture)

Plumb pairs two complementary technologies to solve the context efficiency problem for AI agents: **Topology** and **LSP**. They do not compete; they handle different phases of the agent's workflow.

```mermaid
flowchart LR
    Q["Agent question"] --> TOPO["Topology (the Map)<br/>FTS5 search · BFS explore<br/>instant, syntactic"]
    TOPO -->|found where to work| LSP["LSP (the GPS)<br/>rename · diagnostics · references<br/>precise, type-aware"]
    LSP --> EDIT["Safe edit + verify"]
```

### 1. Plumb Topology (The Map)
Topology uses **Go AST plus pure-Go tree-sitter (gotreesitter) extractors for every indexed language, Swift included,** and a local **SQLite/FTS5** database to maintain a persistent semantic graph of the codebase (symbols, calls, imports). **On by default** (opt out with `[topology] enabled = false`). It is exposed through the `topology_*` tools (`topology_status`, `topology_search`, `topology_explore`, `topology_impact`, `topology_affected`, `topology_routes`) plus `structural_query`. See the dedicated [Topology guide](topology.md) for an accessible overview of what it is, why it exists, and how it works.
*   **Strengths:** Instant availability (no LSP boot time), minimal memory footprint, handles broken code gracefully, FTS5 ranked search, BFS neighbourhood exploration.
*   **Role in Plumb:** Discovery engine. When an agent asks "Where is the routing logic?" or needs to see a symbol's neighbourhood, Topology handles it without waiting for the language server to index.
*   **Trade-offs:** Syntactic extraction only — no type resolution. "Broad" recall, not compiler-level precision.

### 2. Language Server Protocol (The GPS)
LSP uses heavy, compiler-backed servers (like `gopls` or `pyright`) to provide 100% accurate semantic truth.
*   **Strengths:** Perfect type awareness, safe cross-file refactoring, real-time diagnostics, and compiler-level guarantees.
*   **Role in Plumb:** Precision engine. Once Topology has helped the agent find *where* to work, LSP tools (`rename_symbol`, `diagnostics`) safely manipulate the code and verify the change.
*   **Trade-offs:** Heavy resource usage, slow indexing times on large codebases ("startup gap"), and strictly limited to languages where the user has a validated LSP installed.

By combining the **Speed and Breadth of Topology** with the **Precision and Safety of LSP**, Plumb provides agents with the optimal balance of token efficiency and operational reliability.

## Tooling Ecosystem Integration

While Plumb focuses on providing the **Map** (Topology) and the **GPS** (LSP), it is designed to work within a broader ecosystem of language-specific tooling. This ecosystem ensures code quality, consistency, and correctness through several key categories:

1. **Formatters (fmt)**: These tools (e.g., `gofumpt`, `ruff format`, `prettier`) automatically adjust code layout. Plumb integrates with formatters via the `format_after: true` flag in tools like `find_replace`, ensuring that any text-based changes adhere to the project's style guide.
2. **Linters (lint)**: Linters (e.g., `golangci-lint`, `ruff check`, `eslint`) analyze code for bugs and convention violations. While LSP provides real-time feedback, linters often perform deeper or more opinionated checks that complement the LSP's diagnostics.
3. **Type Checkers**: For dynamic languages, type checkers (e.g., `mypy`, `pyright`, `tsc`) provide static guarantees. Plumb surfaces these guarantees by proxying the diagnostics emitted by the underlying language server.
4. **Test Runners**: Automated tests (e.g., `go test`, `pytest`, `jest`) validate the semantic correctness of changes. Plumb does not bundle a runner: `topology_affected` names the tests a change implicates, and `run_task` runs the project's own configured `[tasks.<lang>]` test command (no shell, bounded output, trust-gated).
5. **Build Tools**: Orchestrators (e.g., `go build`, `maven`, `npm`) manage dependencies and compilation. The LSP relies on these tools to maintain an accurate internal project model, and Plumb ensures that filesystem writes are atomic and visible to the build system.

## Data flow: MCP tool call

```mermaid
sequenceDiagram
    participant C as MCP client
    participant S as mcp.Server
    participant T as tools (Tool.Execute)
    participant Ca as cache
    participant P as cli.routingProxy
    participant A as adapter (gopls/pyright)
    participant LS as language server

    C->>S: tools/call (JSON-RPC over stdio)
    S->>T: dispatch to Tool.Execute()
    T->>Ca: check cache
    alt cache hit
        Ca-->>T: cached result
    else cache miss
        T->>P: LSP request (per-session routing)
        P->>A: forward to pooled adapter
        A->>LS: JSON-RPC 2.0, Content-Length framed
        LS-->>A: response
        A-->>T: response (via proxy)
        T->>Ca: store result
    end
    T-->>C: text result
```

Cache invalidation runs in the opposite direction: when gopls sends a
`textDocument/publishDiagnostics` notification, `cache.Invalidator.Handle`
is invoked (via `adapter.Subscribe`) and evicts all cache entries whose key
contains the changed file's URI.

## Daemon architecture

`plumb serve` is a thin stdio proxy. The real server is `plumb daemon`, a
long-lived background process that owns the gopls subprocesses:

```mermaid
flowchart TD
    CC["Claude Desktop / Claude Code"] --> SV["plumb serve (per conversation)"]
    SV -->|Unix socket| SOCK["plumb.sock"]
    SOCK --> D["plumb daemon (one shared process)"]
    D --> WP["lsppool.Pool — one language server per (root, language)"]
    WP --> PE1["lsppool.Entry · (/projects/web, go) — gopls + cache + invalidator + refcount"]
    WP --> PE2["lsppool.Entry · (/projects/web, html) — vscode-html-language-server (lazy secondary)"]
    WP --> PE3["lsppool.Entry · (/projects/bar, python) — pyright + cache + invalidator + refcount"]
    D --> HC["handleConn — per-connection MCP session"]
```

Key design properties:

- **Single source of truth for runtime files** — socket, PID and locks live
  under `paths.RuntimeDir()`: `$XDG_RUNTIME_DIR/plumb` on Linux/BSD when that is
  usable, else `os.UserCacheDir()/plumb`, which keeps paths stable across
  GUI-app and terminal launches (macOS `$TMPDIR` is unreliable across these).
  "Single source" is literal — one function, consulted by the CLI, the TUI and
  both command sandboxes. The daemon log is the one exception: it lives in the
  OS log dir (`~/Library/Logs/plumb/` on macOS), not the runtime dir. See
  *Persistence layout* for the `$XDG_RUNTIME_DIR` validity checks.
- **Singleton enforced by `flock(2)`** — three advisory locks (`plumb.spawn.lock`
  held briefly by `plumb serve` around its dial-or-spawn block, and two held by
  `plumb daemon` for its lifetime: the account's `daemon.authority.lock` under
  its data directory, and the runtime's `plumb.daemon.lock`) guarantee at most
  one daemon process ever binds the socket. Without them, two `plumb serve`
  processes racing from a cold start could each spawn a daemon and the second
  would `os.Remove(socketPath); net.Listen(...)`, quietly stealing the path from
  the first. The two daemon locks are also the right to launch: `plumb serve`,
  `plumb restart` and `plumb web` take them — the authority first, then the runtime
  lifetime lock — before starting a daemon, and hand them to the child on fds 3
  and 4, so they are held from the moment the daemon exists, and a launcher that
  finds either held (a daemon running or still starting) never starts another;
  it keeps dialling for up to 30 s (`PLUMB_DAEMON_START_TIMEOUT`) and then
  fails. What those three launches start, and the directories, `PATH` and
  recorded `[service.env]` variables the child inherits, come from the
  account's service launch profile
  (`<account data dir>/service.toml`, written by `plumb service install` and
  changed through `plumb service set-*`): a launch never infers an executable,
  a `PATH` or a global directory from the calling client's environment.
  The account authority sits outside the runtime directory because that
  directory is derived from `$HOME`: a client whose environment resolves
  elsewhere still contends for this one file, and reaches the daemon holding it
  by dialling the socket that daemon recorded in the lock's metadata. An
  inherited lock fd is adopted only when it is the very file it must be (same
  device and inode); anything else fails closed rather than taking a second lock
  at the expected path. Lock release is automatic via fd close on process exit
  (clean or crash) — see `internal/cli/lock.go` and
  `internal/cli/daemon_launch.go`.
- **Legacy migration and the handover fence** — an upgrade moves where
  the daemon lives, but not the daemon an older binary already started: it is
  still serving at the runtime directory *its* environment resolved. Every
  runtime location is one directory with five paths — MCP socket, control socket,
  pid file, version file and lifetime lock — and a migration that resolves them
  from two directories is half-migrated (`serve.go` records what that cost). So
  `plumb serve`, `plumb serve --attach-only` and `plumb daemon` probe each legacy
  location **before** deciding anything: a daemon that published this binary's
  build version is reused (logged as `migration pending; run plumb restart`), one
  from a different build — or one that published no version — makes serve fail
  with the `plumb restart` / `plumb service install` instruction, and the daemon
  refuses to start beside either. The probe takes no lock and creates nothing.
  The window a restart or a crash opens is closed by the launcher taking the
  authority, the runtime lifetime lock **and every known legacy lifetime lock**
  before the successor exists — handing all of them over on `ExtraFiles` (fds 3,
  4, then 5 onwards, with the paths in `PLUMB_DAEMON_LEGACY_LOCKS`) so no instant
  exists in which an old launcher can win a legacy lock and start a legacy
  successor. `plumb restart` stops by authority or pid identity, never by a
  process scan, and starts the successor only once the old daemon's exit *and*
  the release of every lock are confirmed, within the same 30 s deadline;
  otherwise it fails closed and starts nothing.
- **The legacy bridge, and what retires it** — an old `plumb serve`
  proxy from before the account authority (0.24.0 and earlier; the account
  authority first ships in 0.25.0) knows only its legacy socket
  path, and after a migration its daemon is gone and it cannot start another (the
  canonical daemon holds that location's lifetime lock). So the canonical daemon
  also binds the **MCP** socket — never the control socket — of every legacy
  location whose lifetime lock it holds, and serves old clients there through the
  same handler and drain as the account socket. Holding the lock is the ownership
  proof; a live socket that is not ours is reported and never displaced; each
  bridge socket is a `socketGuard`, recorded and removed by identity and re-bound
  if its path is deleted. The bridge sockets and their identities are published
  in the authority record, which is how the legacy probe, `plumb doctor` and the
  census tell the account's own daemon answering there from a daemon an older
  binary left running (identity match + a live, fresh publisher, no lock, no
  dial). A bridge binds only in a 0700 directory this user owns, its socket is
  0600, and each bind, re-bind and first client is published at once. The
  first client through each path is logged with the remedy (restart that client
  so it uses the account socket), and `plumb debug daemons` shows each bridge and
  whether an old client has used it since the daemon started. **Removal horizon:**
  the bridge exists only to make the upgrade to the account authority seamless
  for clients that were running before it. It is to be removed in the first
  minor release at least three months after the first release that ships the
  account authority, once `plumb debug daemons` on maintained installs shows no
  bridge with a recorded client; removing it means deleting
  `daemon_legacy_bridge.go`, the `Bridges` field of the authority record and its
  readers — nothing else depends on it.
- **One language server per (root, language)** — multiple MCP connections to
  the same project share each server, its cache, and its diagnostic stream. A
  root may bind several servers at once (e.g. Go + HTML for a web app): each
  file is routed to the server that owns its extension. The **primary** language
  (resolved from root markers — `go.mod` beats `index.html` when both are
  present) is pinned, and each connection that attaches a workspace as its
  primary holds a reference; when the last session on a root detaches, the
  primary is torn down after a 90 s idle grace so it stays warm across a quick
  disconnect-reconnect but is eventually reclaimed when the workspace is idle.
  The grace is counted from the server's last call, so a server that has just
  been used always stays a full grace, however the teardown was scheduled.
  **Secondary** servers start lazily on the first file of their language. A
  secondary activates automatically when its server binary is on PATH
  (`[lsp.<lang>] enabled = false` excludes it).
- **Leases decide when a server goes**. The pool owns every entry;
  nothing else closes one. A connection holds a *session lease* on its primary
  (the pin) and on every other server it routes to — a secondary language, a
  nested root such as a parent repository routing into a submodule, a
  workspace-symbol fan-out target — which it *borrows* on first use and returns
  when it disconnects or switches workspace. Each call holds a *call lease* for
  its whole duration, including the primary's lock-free fast path (the file
  watcher's change notifications hold none: one racing a hibernation fails
  harmlessly, and the woken server re-reads the disk). Hibernation
  needs no call in progress; reaping needs no call and no session lease, then
  the same 90 s grace. A server no connection holds is therefore reclaimed, not
  kept until daemon shutdown. Entries move through `starting`, `active`,
  `hibernating`, `hibernated` and `waking`.
- **Namespaces isolate an end-to-end run inside the one daemon** (the
  owner's decision E2). `plumb namespace create` returns a token; a serve started
  with `--namespace <token>` joins it at initialize, before any other hook runs,
  and a refused token refuses the connection outright. A namespace is the set of
  proxy sessions that joined it (`namespace_member` in `session_state.db`), since
  every per-connection table is keyed by proxy session ID; release or expiry
  revokes it, drains its connections for 30 s, cancels them, and on a later
  janitor tick purges their rows and session files. Shared stores stay shared
  and their ROWS carry the namespace: collab.db rows (mail, intents) are read
  and written through a namespace view of the one store, stats.db rows and
  episodic summaries carry a `namespace` column, and the purge deletes them in
  the roots the namespace recorded and the daemon-level store. Discovery
  (rosters, peers, mail, resume) sees only the caller's own namespace; language
  servers, indexes and write locks stay shared, and session names stay unique
  across namespaces.
- **Per-connection sessions** — `handleConn` registers a `session.Info`
  immediately on connection (with `Folder=""` until workspace resolves). The
  session is then patched as workspace and client identity become known.
  This means `plumb sessions` and the TUI show new conversations *instantly*,
  not after the first LSP tool call.
- **Stop strategy** — `plumb stop` searches for the daemon in three stages:
  PID file → `lsof` on the socket → `pgrep -f "plumb daemon"`. The pgrep
  fallback covers binary upgrades that change the socket/PID path.

### Resilient proxy

`plumb serve` is a frame-aware reconnecting proxy (`internal/cli/serve_proxy*.go`) that survives a daemon crash or hang without the client noticing. On a daemon failure it keeps the client's stdio open, dial-or-spawns a fresh daemon, and **replays the captured MCP handshake** (the client only sends `initialize` once). In-flight requests get a synthesised retryable error (`code -32000`) instead of hanging; non-idempotent writes are never auto-replayed. A *hung* daemon is caught by an idle `ping` heartbeat, then `SIGTERM`→`SIGKILL`'d and respawned. Reconnects are bounded. The replayed handshake also carries a stable per-proxy session ID (in the `initialize` params' `_meta`) so the fresh daemon recognises the reconnected connection as a continuation and rehydrates its persisted per-connection state (see `[session]` `persist_state`) — making the restart transparent rather than merely non-fatal. The proxy also announces that it consumes the resume credential (`dev.plumbkit/resume-credential-consumer: 1`), reads the credential the daemon discloses out of every frame, and strips it from every frame it forwards to the client (`writeClient`, `serve_resume_strip.go`), because Claude Code persists a tool result's `_meta` to disk where a model can read it.

The session-identity half of that transparency is resolved from the **durable identity record** keyed by that same proxy session ID (`internal/sessionstate/identity.go`), and the daemon states the result back in the `initialize` RESULT's `_meta` (`dev.plumbkit/session-identity`, plus a per-process `dev.plumbkit/daemon-instance` marker). Three consequences follow, and each replaces a gate that had nothing to do with identity:

- Recovery is driven by the record alone, so it does not need the proxy to replay an ID, does not need a `session_start`, and does not need a workspace argument. A long-lived `plumb serve` predating the replay channel still comes back as itself.
- The proxy learns its own identity on the handshake rather than from a tool result, so it holds one before the first tool call and re-learns it on every reconnect.
- Because the daemon reports an *outcome* (`established` / `restored` / `degraded` / `unavailable`) and a process marker, the reconnect note can state what happened instead of asserting a restart and a wholesale state loss it has not established.

A refused recovery — a predecessor still detaching, a genuinely different live owner — leaves the record untouched and runs under a temporary identity, so a momentary overlap cannot become a permanent identity fork. Knobs: `PLUMB_PROXY_RECONNECT` (default on; off ⇒ legacy `io.Copy` proxy), `PLUMB_PROXY_HEARTBEAT` (`0` disables hang detection), `plumb serve --no-reconnect`.

After a reconnect the proxy also emits `notifications/tools/list_changed` to the
client. The daemon fires that itself when a connection's tool *profile* changes,
but it cannot for a restart — the restart is what destroys the connection that
would have sent it — and only the proxy survives the gap. Without it, a tool a
rebuilt daemon **gained** stays invisible: the client fetched its tool list once
at connect, and from its side the server never went away, so it never re-lists.
The notification is unconditional rather than gated on a version change, because
`serverInfo.version` is the `VERSION` file and the dev loop (`make install`)
rebuilds the daemon with a new tool set at the *same* version — the case this
exists for, and the one a version check would miss.

**Upgrade caveat.** This behaviour lives in `plumb serve`, and a proxy process is
spawned per client connection and lives as long as that connection. Upgrading
plumb therefore does **not** upgrade the proxies of sessions already running:
each client keeps the binary it started with, and gains this from its *next*
session onward. So the first daemon rebuild after an upgrade still leaves a new
tool invisible to any client connected across it. The `daemon_info` tool reports the
proxy's own version alongside the daemon's when the two differ.

### Per-connection write deadline

Each MCP response write to the socket is bounded by a `SetWriteDeadline` (`internal/mcp/server.go`; default 30 s, `[daemon] write_timeout`; `0` disables). Without it a blocked `conn.Write` would hold the connection's write mutex forever and wedge every later reply on that connection (`daemon_info` included) to the client timeout. A lapsed deadline fails the write, marks the connection broken, and cancels its `Serve` loop so the connection is torn down with a clear error — the resilient proxy then reconnects — rather than hanging. Transports without `SetWriteDeadline` (test pipes) are unaffected.

### Memory bounds & introspection

At startup the daemon applies a *soft* heap limit via `debug.SetMemoryLimit` (`internal/cli/memlimit.go`): `PLUMB_MEMORY_LIMIT` (a byte size like `1500MiB`, or `0`/`off`/`unlimited` to disable) overrides a tight-but-comfortable 1 GiB anti-OOM backstop default — Go GCs harder near the limit and never hard-fails, so a transient spike is bounded. The active limit is logged. Three admin commands over `plumb.ctrl.sock` expose live state: `plumb debug mem` prints a `runtime.ReadMemStats` snapshot (`HeapAlloc`/`HeapInuse`/`HeapSys`/`HeapReleased`/`NumGC`/`Goroutines`), `plumb debug heap` forces a GC and writes a `runtime/pprof` heap profile to the cache dir (`plumb.heap.<ns>.pprof`) for `go tool pprof`, and `plumb debug stacks` writes a full goroutine stack dump (`plumb.stacks.<ns>.txt`, the pprof `goroutine` profile at `debug=2` — the non-destructive `SIGQUIT` equivalent) for diagnosing a live hang. A full topology resync ends with `debug.FreeOSMemory()` so the large transient working set returns to the OS rather than lingering as idle heap spans. Note: the TUI daemon widget's RSS row is the *current* sample, not a peak.

## Workspace detection

`lsppool.Pool.Detect(dir)` walks up from `dir`:

1. **`.plumb/` marker** — explicit workspace. Returns `(dir, language)` if an LSP language is detectable here or in an ancestor; otherwise `(dir, "none")` (filesystem tools, stats, project config still work; LSP tools fail until a language attaches).
2. **A strong language root marker** (`go.mod`, `Cargo.toml`, `Package.swift`, `pyproject.toml`, …) at `dir` or any ancestor — returns `(dir, language)`.
3. **A `.git/` directory** — an unambiguous project boundary. Returns `(dir, "none")` so a multi-language repo with no language marker still resolves. `$HOME` is excluded; nearest-wins, so a `.plumb/` or language marker beats a `.git/` further up. **Content sniff (last resort):** before returning `"none"` at a `.git/` boundary (or resolving a `.plumb/` marker root), plumb scans that root — bounded, up to 2 levels deep, noise dirs pruned, `.gitignore`/`.ignore` honoured — for source files of an **active** language and, if one dominates, resolves that language instead (`ExtLangAt`, `internal/lsppool/detect_sniff.go`). So a git repo full of `.py` files with **no** `pyproject.toml`/`setup.py` attaches Python when pyright is installed — matching the "install → on" philosophy for ecosystems with no mandatory manifest. It fires only after all strong/weak markers fail, is confined to the confirmed boundary (never ascends, never `$HOME`), and is gated on the language server being installed. Ignore rules are read per directory as the walk descends and an excluded directory is *pruned*, not filtered — what a repository excludes from version control is not what the repository is written in, and a gitignored tree of generated output is both the wrong evidence and large enough to spend the file budget before the real sources are reached. The hardcoded prunes stay alongside them: a repo is free not to ignore `node_modules`.

Walks to the parent otherwise; errors after passing the filesystem root — or on **reaching the home directory**, which terminates the walk. `$HOME` (matched by filesystem identity across both the `$HOME` environment variable and the OS user database, so a symlinked spelling or a repointed environment cannot slip past) is never a detection result and never ascended past: a dotfiles `.git` or a stray `~/go.mod` must not turn the whole home directory into a workspace, and nothing above it can legitimately be a project root. The one thing honoured *at* `$HOME` is a **deliberate** `.plumb/` marker — one carrying a `context.md` (`plumb init`) — `config.toml` is deliberately not accepted, since plumb writes it itself; a bare or purely machine-generated `.plumb/` there is treated as auto-attach residue and ignored, with a logged remediation.

**Multi-language discovery (two contributors).** For a `LanguageNone` root the daemon builds the workspace's language set from **two** sources, and they compose rather than excluding one another: **child markers** name the languages that carry a manifest, and a **census of the unclaimed remainder** names the ones that do not. Historically each stood down whenever the other had answered — the census (then only the last-resort sniff) ran solely when child discovery found nothing — so a single marker-carrying child hid every markerless language in the workspace: a repo with `app/tsconfig.json` and forty `.py` files in sibling directories, with no `pyproject.toml` anywhere, resolved TypeScript alone and Python appeared in no identity line, no badge, no `workspace_symbols` fan-out and no `run_task` reachability, even though per-file routing was serving those files all along.

*Child-marker discovery.* Detection only walks *up*. A `.plumb/` root that carries no language marker of its own — a Ghostty-style monorepo where the languages live one level down (`core/build.zig` + `app/Package.swift` under a bare `.plumb/` root) — would otherwise resolve as `LanguageNone` with nothing attached. So on a `LanguageNone` attach the daemon additionally descends up to `[workspace] child_scan_depth` levels (default 2) for **strong** language root markers in subdirectories (`DiscoverChildLanguages`, `internal/lsppool/detect.go`; prunes dotdirs/`node_modules`/build outputs, stops at a matched root, never scans `$HOME`). Each discovered child language attaches its own server **rooted at the subdirectory** (`core/` for zig, `app/` for swift) via the existing multi-LSP-per-root machinery; one is elected the connection **primary** (go-first, then alphabetical), the rest attach lazily on first file. All discovered languages are listed in the `session_start` identity line (e.g. `Language: Swift, Zig`) and `workspace_sessions`, and `workspace_symbols` **fans out** across them.

*Markerless census.* After child discovery, plumb censuses the part of the root **no discovered marker claims** (`CensusMarkerlessLanguages`, `internal/lsppool/detect_census.go`) and nominates every **active** language holding a material share of it. The claimed subtrees are pruned from the walk — a server already covers them, and counting them would let the claimed tree decide the remainder's answer — through a `skipPath` predicate that prunes by absolute path where the existing `skipDir` prunes by base name. A language a marker has already named is skipped: a manifest is a declaration, a file count only an inference. A seat requires **both** at least 5 source files **and** at least 10% of the unclaimed remainder; a floor alone would admit eight `.py` helpers in a 30k-file TypeScript monorepo, a share alone would let a single `.py` file qualify on the strength of the directory it sits in. The share's denominator counts only languages that could themselves be nominated **and are not already claimed** — `langsupport` recognises `json`, `yaml` and `markdown`, none of which has a language server, and a language that already has one is not part of the remainder that decides whether to start another. Both exclusions are load-bearing: counting non-servable types let a 400-file JSON fixture tree veto a real nomination, and counting the claimed language put a Go repo's 40-file `tools/` Python tree at 9% of 440 files and nominated nothing at all. Under this denominator the absolute floor does more of the work — 8 `.py` helpers in a 30k-file TypeScript monorepo are 100% of the *unserved* code and qualify on the floor alone — while the share still decides between several unserved languages. The walk is bounded at 4 levels and 5000 files (its own constants, so tuning it never moves the last-resort sniff), prunes the same noise dirs — including `testdata`, `fixtures` and `third_party`, whose manifests are test assets rather than projects to serve — and honours `.gitignore`/`.ignore`. Nominated languages are rooted at the **workspace root** — the same root per-file routing resolves for those files, so discovery and routing share one server rather than starting two — and are marked *sniffed*. The census is independent of `child_scan_depth`, which asks a different question.

*A root that has its own language discovers its siblings too* (`[workspace] discover_siblings`, default on; `siblingLanguages`, `conn_attach_siblings.go`). Both contributors run beneath a marker-carrying root as well, so a `go.mod` repo with `web/tsconfig.json` and a manifest-less `tools/` Python tree reports all three rather than Go alone. This was the mirror of the markerless gap: discovery stopped as soon as the root's own marker answered, so the siblings reached no identity line, no badge, no fan-out and no `run_task` reachability, while per-file routing served them lazily throughout.

The root's own language stays the **primary** — `lsppool.ElectPrimary` is deliberately not called here, since re-electing could hand the primary to a sibling and silently swap the server of every workspace that gains one on upgrade. Siblings are surfaced, fan out and route; they do not compete. A child root whose language IS the primary is dropped, its files being covered by the root's own server by containment, and the root's own language is put back at the head of the displayed set, which describes the whole workspace rather than "what else is here". A root with no siblings keeps a nil discovered set, so a single-language repo keeps the primary-only symbol path and its one-word label. Turning the knob off restores the older single-language attach, buying back a child walk and a census on every attach.

*Election is two-tier.* A **marker-backed** root always outranks a sniffed one when the primary is elected. Within the **sniffed** tier the census's file count decides, falling back to the usual go-first-then-alphabetical order only on an equal count; within the marker-backed tier that language order applies as before, tie-broken by root path (`lessDiscovered`). Ordering the sniffed tier alphabetically instead — the first version of this — elected `html` for a markerless repo of 100 `.py` files and 30 `.html` templates, which is both the failure `weakLangAt` records as already fixed once and a silent change to what a markerless root attaches, since that path was previously `ExtLangAt` and `ExtLangAt` picks the dominant language. So a censused language is surfaced, fans out and routes, but never displaces a primary a marker chose: without this tier a sniffed `python` would outrank a marker-backed `typescript` purely alphabetically and silently swap the server of every workspace it joined. When neither contributor finds anything, the last-resort content sniff in step 3 above still applies, **unthresholded**, so a small single-language markerless repo keeps attaching as it always has.

**Strong vs weak root markers.** Promiscuous markers — `package.json` (typescript), `index.html` (html), `requirements.txt`/`uv.lock` (python) — are **weak** (`weak_root_markers`): they name the language only of the directory they sit in directly (the resolution dir, or a `.git/`/`.plumb/` boundary), **never** an ancestor. So a stray tooling `package.json` up the tree (a docs build, or a global `~/package.json`) cannot hijack a Go/Swift/Rust workspace as TypeScript; a real JS/TS project — `package.json` at its own root or `.git` boundary — still resolves. Strong markers always beat weak ones at the same directory. The ancestor walks are additionally bounded at `$HOME`: a stray marker in the home directory never captures a workspace beneath it.

**Contested markers (either kind).** Several languages can claim the same directory: `build.gradle.kts` is a strong marker for both java and kotlin, and an ordinary frontend app ships `index.html` beside `package.json`. Language order alone cannot settle that — it is go-first-then-alphabetical, so java would win every Kotlin Gradle project and html every app with a landing page. A contested directory is instead decided by what the project *contains*: the tied language owning the most source files beneath it (`resolveMarkerTie`, shared by `strongLangAt` and `weakLangAt`). The markers that created the tie cast no vote, because a build script or an `index.html` is itself a source file of one of the languages contesting it. The scan runs only on a tie, and falls back to language order when it cannot separate the candidates. The two paths differ in one respect: when the scan hits its file cap, the **strong** path discards the partial count and falls back to language order (every candidate brought a build file, so no ordering of peers is systematically wrong), while the **weak** path reads the partial count, because there the order is a standing bias towards markup rather than a neutral choice.

**Automatic enablement (install → on).** Every language is `enabled = true` by default; the *effective* set is gated on the server binary being installed (`exec.LookPath`, cross-platform — honours `PATHEXT` on Windows). So installing `rust-analyzer` activates Rust for every Cargo project with no config; a language whose server is absent stays dormant at zero cost and its markers never enter detection. Set `[lsp.<lang>] enabled = false` to exclude a language even when its server is installed. `plumb config show` prints an `active` row per language (`yes (installed)` / `no (… not installed)` / `no (disabled in config)`); `plumb doctor` reports the same.

**Detection uses global config, not project config.** `Detect`/`detectLanguageAt` consult the daemon's resolved **global** language set, *before* any `<root>/.plumb/config.toml` loads. So a language enabled **only** in a subfolder's project config (e.g. `[lsp.html] enabled = true` in `site/.plumb/config.toml`) does **not** make that subfolder resolve as that language — enable it in **global** config. With multi-LSP-per-root (0.9.0) this rarely bites: enable the secondary globally and per-file routing sends each extension to the right server within one workspace, no subfolder pin needed.

`LanguageNone` (`"none"`) keeps non-Go/non-Python projects fully attached minus LSP; the `.git/` fallback extends this to any git repo, so a repo without a language marker resolves on the first path-bearing tool call. **Auto-attach** (opt-in, `[workspace].auto_attach`) covers the residual case — a seed dir with *no* `.git/` above — via `SynthesiseRoot`; synthetic sessions are marked `(auto)`, and `auto_attach_persist` creates `<root>/.plumb/` on first attach. `SynthesiseRoot` carries the same home-directory rules as `Detect` — the ascent stops at `$HOME`, falling back to the seed — plus one of its own: a seed that *is* `$HOME` is honoured only for an **explicit** pin (a `session_start` `workspace` arg, live or replayed with that stored origin). An incidental seed — a tool-path argument, a client-reported root, a persisted pin from a weaker origin — is refused, because reading `~/.zshrc` is not a declaration that the home directory is the workspace. `auto_attach_persist` likewise refuses to materialise `~/.plumb`. **How the root is chosen is part of the boundary** (see `docs/threat-model.md`, B3): every path check downstream is only as tight as the root selection that fed it.

Cold-start resolution in `session_start`: the daemon's already-attached root → explicit `workspace` arg → `roots/list` query → the serve workspace pre-pin (`--workspace`/`PLUMB_WORKSPACE`) → otherwise an honest "pass `workspace`" error. There is **no daemon-side `os.Getwd()` fallback** (the daemon is a singleton shared across connections), and **no serve-cwd fallback either** — cwd is not intent (an MCP client spawns `serve` from its own launcher's directory), so the proxy transports only an explicit pre-pin in the initialize `_meta` (`dev.plumbkit/workspace`): always validated through `Detect` (marker required, `$HOME` excluded) and never persisted as the sticky pin. A `serve` started without `--workspace`/`PLUMB_WORKSPACE` starts **unattached** — no workspace, no pin — and `session_start({workspace})` is then the sole pin authority; a client that reports no folder (Claude Desktop sends no `roots`) pins the project with an absolute `workspace`, and a relative-path call fails closed until it does. Run `plumb init` to create a `.plumb/` marker.

**Reconnect resolution in `OnInit`** is a different, longer ladder — the connection is being re-established, so the caller is not there to pass anything. Highest wins, first-wins-idempotent (`internal/cli/conn_attach_oninit.go`):

1. the workspace the proxy watched an accepted `session_start` succeed with, replayed in the initialize `_meta` under `dev.plumbkit/pinned-workspace`;
2. the persisted pin whose stored source is `session_start`;
3. the client's `roots/list`;
4. a persisted pin whose source is `roots`, or a legacy row with no source;
5. the serve workspace pre-pin above (`--workspace`/`PLUMB_WORKSPACE`; a serve started without either stays unattached here), then first-tool-call path seeding.

Rung 1 outranks client roots because it is the workspace the caller chose, not where the client happened to launch — ranking roots first is what silently undid a deliberate re-pin and sent relative-path writes into the wrong repository (issue #181). But rung 1 carries **rank, not full authority**: the daemon reads that `_meta` key from whatever process spoke to it and cannot tell a genuine proxy replay from any other client that set it, so it does not receive the home-containment exemption — neither at attach nor on a later path-policy rebuild — and a wide claim nothing else corroborates marks the session blocked (issue #318). See `docs/threat-model.md` for what the daemon can and cannot verify about a declaration.

**Forcing the primary language.** `session_start` also takes an optional `language` arg (the `[lsp.<lang>]` key) that forces the primary language server when detection cannot infer it — now rarely needed for Xcode since `*.xcodeproj`/`*.xcworkspace` are root markers; still useful when even those are absent (e.g. a loose `.swift` directory), where the workspace would otherwise be `LanguageNone` (per-file routing still attaches secondaries, but `workspace_symbols` and the hierarchies need a *primary*). It re-pins the current workspace (or pins alongside an explicit `workspace`) to that server and shows it in the identity line. The language must be active (installed + enabled); an unknown, uninstalled or disabled value is **refused**, naming which of those it is and the remedy for that case, and leaves both the pin and the primary untouched. It used to be ignored, with detection's answer kept silently — which meant an agent on a workspace that had misdetected could correct it explicitly, be answered with the original wrong language, and have nothing to read that distinguished an honoured override from a discarded one.

**Single-workspace-per-connection contract.** Once a connection has attached a workspace, every path-bearing tool refuses paths outside the connection's allowed roots with a `workspace boundary violation` error (the allowed set is the workspace plus `extra_roots` read-write and `read_roots` / Go dependency roots read-only). `rename_symbol` also boundary-checks each output URI before applying. To switch projects, call `session_start` with an explicit `workspace`: a deliberate `workspace` arg re-pins the connection (re-attaching LSP/topology/quality/config) rather than being refused — clients may reuse one `plumb serve` across chats, so a fresh chat is not a fresh connection. The pin is **sticky once explicit** (issue #182): after a pin was set by `session_start`, a conflicting re-pin to a different project is refused unless the caller passes `force: true`; the exception is the conversation that chose the pin, which may move it unforced at the default agent scope while it is the only identity the connection has carried (no identified peer is displaced, and an identity-less caller that was resolving against that pin follows it — G5). A `roots/list_changed` that drops the pinned root can no longer move it — a peer agent multiplexed over the same `plumb serve` connection must not silently steal another agent's workspace (the refusal error names the `force: true` remediation, so a deliberate switch still self-heals; a roots- or auto-attach-held pin is not sticky, so the first explicit pin always lands). On a connection several conversations share, the connection's pin belongs to the conversation that chose it: any other conversation starts with no workspace and makes its own first pin, which always lands (see below). A connection that hits a violation is marked `Health: blocked` for the TUI, as is a refused sticky re-pin (cleared by the next successful explicit `session_start`, same-root or forced). `git`'s `repo` arg defaults to the pinned workspace when omitted.

**Contested pins.** A `force: true` re-pin away from a root that an explicit `session_start` pinned is a *displacement*. A connection is marked *contested* when at least two displacements within 30 minutes reach two distinct roots and more than one agent is behind them: two declared agents force moves, or a move takes a pin its forcer did not set (one an undeclared caller, another agent or an unknown party set). One declared agent moving between its own worktrees displaces nobody and never contests the connection. Some cases stay conservative and count as someone else's: a connection-scoped move (`scope: "connection"`) counts as undeclared, a pin restored after a daemon restart has no known owner, and a pin attached from client roots then declared in place has none until the agent moves off it. A second caller that declares the pinned root, or re-acquires it with a different language, shares the pin rather than claiming it. The latch holds for the life of the connection. A contested connection still allows a forced re-pin; it refuses relative paths and `run_task`, and a `git` call with no `repo`, and says why, because none of them can be attributed to one of the agents sharing the connection (an absolute path is still checked against the pinned workspace's boundary). The check runs in the daemon, so it applies to every client that declares an agent identity.

**Shared connections key the pin per logical agent.** When a client identifies its agents (per-call `_meta` or the runtime-stamped argument on every call; `session_start.session_id` identifies only that call), each gets its own shard: its own pin, read/write trackers, undo store, rate budget, LSP routing and workspace-wide diagnostics/symbol aggregates. A shard is served to a state-changing call only when the identity's conversation half has declared itself through a successful `session_start` on the connection (a hook-stamped `<conversation>/<agent>` rides its conversation); an undeclared identity is refused with that remedy instead of being handed a shard seeded from the connection's root (#513), except while every identity on the connection shares one conversation. Only the conversation the connection's pin belongs to starts at it, and every other stamped agent gets a shard of its own from its first call, even while it is the only identity the connection has seen. The pin belongs first to the conversation that chose it, which is recorded with the pin in `session_state.db` (`pinned_workspace.chosen_by`, schema v13) when it changes and is cleared when the pin moves, and only when nobody chose it to the conversation the connection is linked to (`session_id`): a conversation's first `session_start` links an unlinked connection, which says nothing about who chose its pin, while a handover of the whole connection (a `/clear`, or an unstamped `session_start` relinking it) passes the chooser on with the linkage. The chooser is the conversation whose explicit `session_start` set it, or, for a pin nobody chose (the client's roots) on a client that does not multiplex conversations, the one conversation using the connection, which adopts it (the Claude Code CLI, whose roots are its project). A pin set by a `session_start` with no identity is no conversation's, and on Claude desktop's connector, which serves several conversations over one `plumb serve`, the client's roots are no conversation's either. After a daemon restart the chooser is read back from its row, so whoever calls first after a restart takes nothing it did not hold before. A `/clear` handover of a connection that was never linked goes by the pin's chooser. On a client that multiplexes conversations (`multiplexesConversations`: Claude desktop, recognised by its client name, or any client whose serve passes `--multiplexed` / `PLUMB_MULTIPLEXED`, transported as `_meta` `dev.plumbkit/multiplexed`) there is no `/clear` handover, an unstamped `session_start` does not take the linkage, a pin nobody chose is no conversation's, the connection's reads seed only the conversation whose pin it is, and a call with no identity on a pin a conversation chose is treated as on a shared connection even while that conversation is the only identity seen. Every other conversation's shard is detached: it starts with no workspace, its path-bearing calls are refused with `reason: agent_unpinned` and the `session_start` remedy (absolute paths too), its first `session_start` lands (nothing is held for the sticky guard to protect), and a move of the connection never drags it. A `scope: "connection"` move takes only the mover's own conversation: the pin is its conversation's from then on, its unpinned agents take that root, and an agent of another conversation that would have followed is kept where it is, durably: its root is written as its own pin row with origin `kept`, which restores after a restart and is not sticky (an agent that named its root has a row of its own already and is not moved). On a shared connection a call with no identity resolves against no workspace: its relative paths and pathless reads (a search, `git`'s default repository, the memories) fail as they do on a contested connection, a path-bearing call is refused with `reason: anonymous_on_shared_connection` and no root named, absolute path or not (a refusal naming the pin, then an absolute path into it, was a way in), and `session_start` refuses it with the remedy (identify yourself) instead of orienting it on that project; a re-pin it asks for that is refused does not name the connection's root or its provenance to it either (`conn_anonymous_shared.go`). The anonymous forced-move refusal also covers an anonymous move, forced or not, off a pin an identified conversation's `session_start` chose, from before the connection is shared: while that conversation is the only one there, the connection's pin is its workspace. A plain identity is its own conversation, so a subagent not stamped `<conversation>/<agent>` is detached too and names its workspace in its first `session_start`. A subagent's shard is seeded from its conversation's chosen root (its shard, or its persisted pin after a restart), follows its conversation when the conversation re-pins itself (including the conversation's first pin, from no workspace), is not dragged by a connection move while it sits on its conversation's chosen root, and inherits its conversation's refused declaration; a subagent that chose a root of its own keeps it. Whether a connection move drags a shard is one predicate (`followsConnectionLocked`), shared by the move and by `session_start`'s report of where the mover now resolves, so the two agree on which shards follow, including on a connection's first pin, where the following shard sits at no workspace (the caller's own is created there before the pin) and moves with the connection (#567). A per-agent pin row records only a root that agent itself chose, by its own move or confirmation; a shard dragged along by a connection move holds none and loses any it had, and a shard restored from its row counts as having chosen that root, so a connection move does not drag it; a row with origin `roots` can only be a follower row an earlier release wrote, so it is ignored and that agent follows the connection (#527). After a restart every stamped agent is routed exactly as it was before it, from its first call and whether or not its peers have called yet: a subagent with no row of its own is seeded from its conversation's persisted pin, as above, and starts its own read tracker instead of sharing the connection's (#523). See *Routing state lives in the database* below. A `session_start` that moved only the caller's own pin is marked `dev.plumbkit/pin-scope: agent` in its result, and the serve proxy then records no replay pin, since the replay pin is the connection's (#527); the result still names the connection's root as the resolved workspace, so a proxy built before the key records that rather than the agent's own worktree. `daemon_info` and the workspace-boundary refusal quote the provenance of the pin that resolved the call: the agent's own, or the connection's for a shard that follows it (#529). Declarations are persisted under the proxy session and restored on reconnect, including across a daemon restart, and are reclaimed only with the rest of a gone serve's state; with `persist_state` off a reconnected connection must declare again. Three consequences are refusals a caller can meet. A shard seeded from the connection's pin is correctable only within the same tree; an unrelated workspace is refused, and the refusal carries `kind: pin_refused` with `details.scope = "agent"` — where `force: true` moves that agent's shard alone. A shard that has never chosen a workspace and is refused one it declared is RECORDED, and that agent's path-bearing calls are then refused by name until the declaration lands, so a relative path or a defaulted `git` repository cannot resolve inside the seeded root (another conversation's workspace); `session_start` is deliberately not behind that gate, so the remedy stays reachable. A refusal at `details.scope = "connection"` is a different animal: there `force: true` moves the pin every agent on the connection resolves against, so a client must surface it rather than retry it automatically.

**Routing state lives in the database.** Every fact that decides which workspace a call resolves to, or whether it is refused, is written to `session_state.db` when it changes, keyed by (proxy session, agent) (`conn_routing_state.go`, schema v14): the connection's pin with its origin, its chooser (`chosen_by`, written in the same statement as a move and bound to the root it was recorded for by `chosen_root`, so a chooser an older binary left behind on a moved pin is read as unknown: the anonymous chooser for a `session_start` pin, nobody otherwise) and whether it arrived only as an unverified replay (`unverified`); each agent's pin, with whether that agent chose it (`logical_agent.chose_root`) or was `kept` there by another conversation's move; the identities the connection saw (every `logical_agent` row, the set that arms the anonymous-write gate, whether or not an older binary set its `committed` flag); the conversations that declared themselves (`declared_linkage`) and the declarations refused (`declaration_refusal`); and whether the pin was contested (`connection_state`). The daemon's memory only caches those rows. A live change whose row cannot be written is refused (`kind: pin_refused`, `details.reason = "pin_not_recorded"`) and never applied in memory alone; a fact that only tightens routing (an identity seen, a refusal recorded, a contest latched) is kept in memory when its write fails and the failure is logged. When a serve reconnects (`onProxySession`), the connection's routing is rebuilt from the rows (`restoreRoutingState`) before any call is served: the identities it had committed arm the anonymous-write gate exactly as they had, and an agent that chose a root has it back. Nothing is inferred from how recently a row was written or from who calls first. A restored pin is attached in a fixed order (`attachOnInit`): the session_start row first, then the serve's replayed pin only when no row exists (a wide root is refused, and the replay is recorded as an unverified claim that never earns the home-directory exemption, chosen by no conversation, since it does not say whose it was), then the client's roots, then a roots row. Every restored root, the connection's or an agent's, must still resolve to itself, and a root that is or contains a home directory is restored only from a row an explicit `session_start` wrote (the containment guard, #306). An agent whose row says it chose a root that can no longer be restored is detached (`reason: agent_unpinned`), never seeded onto the connection's pin, which is another conversation's (`refuseLostChoiceLocked`). Facts that are deliberately not persisted: the multiplexing override (`--multiplexed` / `PLUMB_MULTIPLEXED`, which the serve sends again on every handshake) and the live contest detection (the window of recent forced moves and who first held the pin; only the latched verdict is stored). A store that cannot be opened at daemon start, or read at restore, treats every reconnecting connection as multiplexed, the stricter rules; they hold identified agents, but a call with no identity then resolves against, and may write to, the serve's replayed pin, since nothing records who chose it or which identities armed the anonymous-write gate. With `persist_state` off nothing is restored, so an unrecognised client that multiplexes conversations needs `--multiplexed` (`docs/configuration.md`).

**Shared connections give each agent its own identity and mail.** A connection registers one session: one name, one session ID, one set of predecessor IDs whose mail it may still read. That identity belongs to the conversation the connection is linked to (the *owner*: the agent whose id equals the connection's external id, which the identity hook stamps on a conversation's main thread and extends to `<conversation>/<agent>` for a subagent), and to no other agent (#556). Every other stamped agent gets a session row of its own (`conn_agent_roster.go`), registered when it first needs an identity (`session_start`, a mail tool, a commit trailer; the preview that rides tool results never registers one) and kept on the root it works in, retired with the connection; the row carries no external id, so `plumb mail --external-id` and resume-by-linkage still resolve to the conversation alone. `session_start`, `leave_note`, `check_messages`, the `workspace_sessions` mail listing and the `Plumb-Session:` commit trailer answer for the *calling* agent (`conn_agent_identity.go`), and the per-call answer is final: an agent with no row and no claim on the connection's identity (an unstamped call on a shared connection, or one whose row could not be written) has no identity, so it claims nothing and signs nothing rather than borrowing another agent's. A subagent of the linked conversation is never the connection, even alone on it: after a restart its parent is routinely parked while it is the first stamped caller. Inherited predecessor session IDs are the owner's alone. The external-ID linker (`conn_link_external.go`) decides who may relink the connection by what a call can prove about itself (#564). A *stamped* `session_start` from a conversation other than the one the connection is linked to is a second conversation sharing the connection, as on Claude desktop's Code tab, and it leaves the connection's linkage, name and mail with the first: it is declared, and gets a session row of its own on first need, persisted under (proxy session, agent) exactly like a subagent's, so each conversation has its own name and its own mail, and both survive a restart. An *unstamped* `session_start` cannot be told from the conversation it would replace, so it relinks and the owner moves with it, as it always has. The exception is Claude Code's `/clear`, which keeps the connection and starts a new conversation id: the `SessionStart` hook announces it (`source: "clear"`, sent as `conversation-cleared <new session id>` on the control socket, best effort and fail-open), and the daemon holds that as a one-shot, in-memory marker (kept 24 hours, at most 256, since the hook fires when `/clear` is typed and the first call may be far off) keyed by the new id. The first stamped call of that id to reach a connection that has not seen it consumes the marker and hands the connection over (`conn_clear_handover.go`), but only when that is unambiguous: the linked conversation is the only conversation the connection has seen (a subagent's stamp counts for its conversation). The linkage then moves, and the new conversation keeps the name its peers already write to, the mail bound to the connection's session, and its threads. A marker only ever acts on the connection that receives that first call, only on that connection's own linked identity, and only once; it names no connection and no predecessor, and no stamp, claim or `session_id` can request it. The marker names the conversation that began and not the one it replaced, so where several conversations share the connection it cannot say whose `/clear` it was: the marker is left unconsumed, nothing moves, and the caller is a newcomer with an identity of its own, as any second conversation is. That costs a `/clear` on a shared connection its handover even when the cleared conversation was the linked one, and the name and mail stay with the linked conversation; the alternative is taking them from a conversation that is still running. A connection that has seen no conversation since a daemon restart cannot show that the one it is linked to is the one that cleared, so it hands over nothing either. Taking back the conversation's name on resume happens when the connection is linked to it, whichever agent's call it was; what resuming means (the "resumed" wording) waits for the owner and is delivered to it once, and only the name comes back. The predecessor's session ID, with the threads and mail bound to it, is never granted by the linkage, because the linkage is a conversation id a model can type; only the serve proxy's credential carries it, across a restart or reconnect, to the owner, and only when the name came back too. Carrying a predecessor's session ID, mail and threads to a resumed conversation is the resume credential's job: the daemon mints one for a proven identity and discloses it once in `_meta`, only to a proxy that announced it strips the key before forwarding a frame to its client, and a `session_start` that presents it in its request `_meta` is restored in full and the credential rotates (`conn_resume_credential.go`, `conn_resume_accept.go`; `docs/identity-resume-credential-design.md`). `plumb serve` is that proxy (`serve_resume*.go`): it announces, strips the key from every frame it forwards, stores the credential per conversation, and presents it from a replacement serve, so a serve replacement now resumes the full identity, but only for a `session_start` whose conversation the identity hook proved (`plumb_hook_proof`, an HMAC of the stamp under a per-user key, `resume_proof.go`), because a conversation id is a string a model can type; against a daemon that predates the credential, or a client that is not `plumb serve`, the linkage alone still recovers only the name. A non-owner agent's roster identity is persisted and comes back with the connection (#526): its name and session ID are recorded under (proxy session, agent) in `session_state.db` (`logical_agent.roster_name` and `roster_session_id`, schema v10), and a connection that presents the same proxy secret gets them back on that agent's first stamped call, by the connection's own two-step (register fresh, adopt the recorded session ID, take the recorded name; any refusal keeps a fresh identity and leaves the record alone). The proxy session ID is the whole key, so a different proxy that stamps the same `<conversation>/<agent>`, or a connection with no credential, finds no record: a typed stamp gains no power it does not already have live, and nothing here reads the linkage or decides who the owner is. The names are reserved while the agent is away, as a connection's own is, and are released by the same TTL prune as the rest of the row.

## Persistence layout

| Path | Owner | Purpose |
|---|---|---|
| `~/.config/plumb/config.toml` | user | LSP commands, cache TTL, log level |
| `~/.local/share/plumb/sessions/<id>.json` | daemon | Active session metadata (one file per MCP connection) |
| `~/.local/share/plumb/session_state.db` | daemon | Per-proxy-session state that outlives a daemon restart, keyed by the proxy secret: pins, reads, the routing state a reconnecting connection is rebuilt from (schema v14), the durable identity record, and each logical agent's declaration and roster name and session ID, and the hash and generation of each identity's resume credential |
| `~/.local/share/plumb/stats.db` | daemon (writer) / TUI + `plumb stats` (readers) | Global tool call statistics, SQLite WAL, row-scoped by workspace and session |
| `~/.local/share/plumb/history.db` | daemon (writer) / `plumb history` (readers) | Write diff history, SQLite WAL, row-scoped by workspace, path, and call |
| `~/.local/share/plumb/collab-xproject.db` | daemon | The daemon-level mail store: mail bound to a session, and mail from other projects a recipient opted in to receive (`[collab] cross_project`) |
| `~/.local/share/plumb/context_hints.db` | daemon | The bounded observation ledger behind advisory context hints (`[context] hints`); created by the first request that finds hints on |
| `<runtime>/plumb.sock` | daemon | Unix socket for MCP proxy connections |
| `<runtime>/plumb.pid` | daemon | PID for `plumb stop` lookup |
| `<runtime>/plumb.version` | daemon | Build version; `plumb serve` warns on mismatch |
| `<runtime>/plumb.ctrl.sock` | daemon | Admin socket; line-based commands such as `set-level <level>` from `plumb log-level` and `web-start` from `plumb web` |
| `~/.local/state/plumb/serve/resume-credentials/<hash>.json` | serve | The resume credential the daemon disclosed, one file per conversation (0600, written atomically, bound to the daemon whose `session_state.db` issued it, capped at 256 with the oldest evicted); presented by a replacement serve, never in a workspace (OS state dir; `~/Library/Application Support/plumb/` on macOS) |
| `~/.local/state/plumb/serve/hook-proof.key` | hook, serve | The per-user 32-byte key the identity hook proves a `session_start`'s conversation with and `plumb serve` verifies it against (0600; made by `plumb hooks install` or the hook's first run; never in a workspace) |
| `~/.local/state/plumb/changesets/<workspace>/<agent>/` | daemon | One agent's open `change_set`: its drafts, the content each started from, and a manifest (in 0700 directories, names hashed). **The only copy of the drafts**: deleting it discards unsaved work. Removed on commit or discard, after 14 days without use, or when the workspace is gone |
| `~/.local/state/plumb/overlay/<id>/` | daemon | The files of one Go compile check, removed when it ends; one a killed daemon left behind is removed by the daily clean-up once it is a day old |
| `<runtime>/plumb.spawn.lock` | serve | Advisory `flock` serialising daemon spawn decisions across racing `plumb serve` processes |
| `~/.local/share/plumb/daemon.authority.lock` | serve, restart, daemon | The **account authority**: the advisory `flock` held by the one daemon for its lifetime and taken by every launcher before it starts a child (handed over on fd 3, with the runtime lifetime lock on fd 4); on macOS the data dir is `~/Library/Application Support/plumb/`. It sits outside the runtime dir on purpose: that dir is derived from `$HOME`, so this is the lock a client whose environment resolves elsewhere still contends for. The holder writes its pid, version, executable and MCP socket through the held fd, and a launcher that finds it held dials that socket |
| `<runtime>/plumb.daemon.lock` | serve, restart, daemon | Advisory `flock` held for the daemon's lifetime and taken by the launcher before it starts one (handed to the daemon on fd 4); rejects duplicate daemons and launches beside a starting one |
| `<legacy runtime>/plumb.daemon.lock` | serve, restart, daemon | The lifetime lock of a runtime location an **older binary** would use — the environment-derived runtime dir when the account's is in use, and the cache-dir location — taken and held exactly like the one above (fd 5 onwards), so an old launcher's reconnect cannot win it and start a legacy successor in the gap a restart or a crash opens. The path travels to the child in `PLUMB_DAEMON_LEGACY_LOCKS` beside its fd, because a canonical daemon's own environment is the service profile's |
| `~/.local/state/plumb/daemon.log` | daemon | slog text output (OS log dir; `~/Library/Logs/plumb/` on macOS) |
| `<workspace>/.plumb/context.md` | user | Project-wide context loaded at session start |
| `<workspace>/.plumb/memories/<name>.md` | LLM via memory tools | Per-workspace persistent notes |
| `<workspace>/.plumb/topology.db` | daemon (when `[topology] enabled`) | Per-workspace SQLite/FTS5 semantic code index (rebuildable) |
| `<workspace>/.plumb/memory.db` | daemon (when `[memory] enabled`) | Per-workspace SQLite/FTS5 index over `.plumb/memories/*.md` (rebuildable) |
| `<workspace>/.plumb/collab.db` | daemon | Per-workspace intents and mail (created on the first send; auto-gitignored) |

`<runtime>` is `paths.RuntimeDir()`: `$XDG_RUNTIME_DIR/plumb` on Linux/BSD when
that variable is usable, otherwise `os.UserCacheDir()/plumb`
(`~/Library/Caches/plumb` on macOS, `~/.cache/plumb` on Linux). It is one
function, and the CLI, the TUI's daemon-liveness check and both command
sandboxes all resolve through it — a sandbox that disagreed would go on
protecting an empty directory.

`$XDG_RUNTIME_DIR` is preferred because that is what the spec designates for
sockets: a per-user tmpfs, mode 0700, owned and cleaned up by the login session.
plumb applies the checks the spec puts on the consumer — absolute, exists, is a
directory, mode 0700, owned by the caller — and falls back rather than trusting
the variable, since a world-readable runtime dir would expose the daemon socket.
The fallback is the cache dir and deliberately **not** `os.TempDir()`: on macOS
`$TMPDIR` differs between a GUI-app launch and a terminal launch, so the socket
would move depending on how the client started plumb. (`os.TempDir()` is the
last resort behind that, reached only when `os.UserCacheDir()` itself fails —
which means `$HOME` is unset.)

The runtime directory determines the socket, the control socket, the pid and
the version file **as a set**: every command resolves all of them from the one
directory it computed. That is a deliberate constraint. Connecting to one
directory's socket while reading another's files was tried and reverted — it
left `plumb web` and `plumb log-level` dialling a control socket that was not
there, doctor calling a version file missing when it existed one directory
over, and `plumb restart` spawning a duplicate.

Because that directory is removable, the daemon treats every file in it as its
own only while the path still names the file it created there — its device,
inode and change time, the last because a filesystem that reuses freed inodes
(ext4 hands a just-deleted inode straight back) would otherwise make a stranger's
file indistinguishable from the daemon's own (`fileMarker` in
`internal/cli/daemon_hygiene.go`): both listeners bind with
`SetUnlinkOnClose(false)`, so `net` never unlinks a path it no longer owns, and
the pid, socket and version files are removed at shutdown only when the identity
still matches. A file somebody else put at the socket path is never removed, and
is logged as the fault it is. The daemon also re-checks its socket paths every
30 s and on any accept error: a path deleted while the daemon holds the account
authority is re-bound (`socketGuard` — the authority is what guarantees no
competitor is binding it; a daemon without it leaves the path alone), and a path
that now holds a different file is left exactly where it is while the daemon
keeps serving the connections it already has. Each socket's identity is
published in the authority record, which is how `plumb doctor` and
`plumb debug daemons` report a daemon that is alive but unreachable — the state
64 leaked daemons reached.

The consequence is that the runtime directory identifies the daemon instance,
and `$XDG_RUNTIME_DIR` is absent under cron, systemd system units,
`docker exec` and ssh without `pam_systemd`. A plumb launched from one of those
contexts therefore uses the cache dir and will start its own daemon rather than
reusing a desktop session's. `plumb serve` warns before doing so and
`plumb doctor` names the other directory rather than only reporting "cannot
dial"; `plumb stop` consolidates, since it finds daemons by process name
regardless of which socket they opened. This is the same property the flock
singleton has always had — `plumb.daemon.lock` lives *in* the runtime dir, so it
has only ever guaranteed one daemon per directory.

XDG: by default the account's service launch profile, not the calling client's
environment, decides these directories, so a client with a different
`XDG_DATA_HOME` or `XDG_CONFIG_HOME` cannot move them; an XDG base the service
has explicitly adopted (`plumb service install`) is honoured, and so is any base
with `[daemon] account_authority = false`. See
[`docs/configuration.md`](configuration.md#the-service-launch-profile).

plumb resolves these locations through `internal/paths`, which delegates to
`github.com/adrg/xdg` for config/data/state/cache. The daemon log is the sole
hand-rolled per-OS path: macOS keeps user logs in `~/Library/Logs/` (which no
XDG base maps to), so `paths.LogDir` special-cases it. The table above shows the
Linux layout. On macOS config and data (sessions, `stats.db`) live under
`~/Library/Application Support/plumb/`, the daemon log under `~/Library/Logs/plumb/`,
and cache files (socket, pid, locks) under `~/Library/Caches/plumb/`. A pre-0.9.8 config at
`~/.config/plumb/config.toml` is still read as a fallback.

### Databases at a glance

plumb persists to SQLite databases — **global** ones in the account's data
directory and **per project** ones inside each workspace's `.plumb/` — alongside
plain files (config, sessions, markdown memories). The split follows ownership:
the daemon is a singleton shared across every conversation, so global state lives
in one file keyed by `workspace` and `session_id`, while each project's semantic
indexes live inside that project's `.plumb/` directory.

| Database | Scope | Location (Linux / macOS) | Tables | Lifecycle |
|---|---|---|---|---|
| `stats.db` | **Global** — every project, one per daemon | `~/.local/share/plumb/` · `~/Library/Application Support/plumb/` | `tool_calls`, `episodic_memories`, `health_daily`, `subsystem_uses` | Durable primary data; forward-migrated (`PRAGMA user_version`, currently 26) |
| `history.db` | **Global** — every project, one per daemon | `~/.local/share/plumb/` · `~/Library/Application Support/plumb/` | `changes`, `workspaces`, `paths`, `meta`, `marks` | Durable write diff history; forward-migrated (`PRAGMA user_version`, currently 1). `marks` (per project root: when recording began, and the newest change a prune removed) is additive: created on every read-write open without moving the version, so an older plumb still opens the file |
| `topology.db` | **Per project** | `<workspace>/.plumb/` | `topology_files`, `topology_nodes`, `topology_edges`, `topology_call_sites`, `topology_fts`, `topology_embeddings` | Rebuildable index; dropped & recreated on a version bump |
| `memory.db` | **Per project** | `<workspace>/.plumb/` | `memory_files`, `memory_records`, `memory_fts` | Rebuildable index over the markdown memories |
| `collab.db` | **Per project** | `<workspace>/.plumb/` | intents and mail | Created lazily on the first *send*, never by a read; rows expire and are pruned on the session-reaper tick |
| `session_state.db` | **Global** | `~/.local/share/plumb/` · `~/Library/Application Support/plumb/` | per-proxy-session pins, reads, routing state, identity records, namespaces | State that must outlive a daemon restart; a gone serve's expendable state pruned whole after the TTL |
| `collab-xproject.db` | **Global** | same | mail | Daemon-level mail store: mail bound to a session, and cross-project mail |
| `context_hints.db` | **Global** | same | hint observations | Bounded ledger behind advisory context hints; created by the first request that finds hints on |

`stats.db` and `history.db` hold primary data, so they are the ones with
data-preserving migrations. `topology.db` and `memory.db` are *rebuildable*
indexes — their source of truth lives elsewhere (the working tree for
`topology.db`, the markdown files under `.plumb/memories/` for `memory.db`) — so
`.plumb/.gitignore` excludes them and a schema bump simply drops and rebuilds
rather than migrating. Every database opens in WAL mode.

The per-project handles (`topology.db`, `memory.db`, and the workspace's
`collab.db`) are pooled by the daemon and opened on first use. A janitor
(`store_drain.go`) closes a project's handles once no connection is attached to
it (its project-config watch is the hold) and it has gone ten minutes unused:
it claims the root's open flight, unpublishes the store and closes it outside
the pool lock, which stops and joins the topology watcher and indexer and the
memory reindex. The next use re-opens it; a session's cached topology handle
re-acquires. The daemon-level mail store (`collab-xproject.db`, which holds cross-project mail and mail bound to a session) stays open.

```mermaid
flowchart TD
    D["plumb daemon (singleton)"]
    D --> SDB[("stats.db — GLOBAL<br/>~/…/share/plumb/")]
    D --> HDB[("history.db — GLOBAL<br/>~/…/share/plumb/")]
    D --> W1["workspace /projects/foo"]
    D --> W2["workspace /projects/bar"]
    W1 --> T1[(".plumb/topology.db")]
    W1 --> M1[(".plumb/memory.db")]
    W2 --> T2[(".plumb/topology.db")]
    W2 --> M2[(".plumb/memory.db")]
```

The per-database schemas, indexes, and relationships follow.

### Statistics database (`stats.db`)

Single global SQLite file with four tables. The primary `tool_calls` table
records every MCP tool invocation:

```sql
CREATE TABLE tool_calls (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id   TEXT    NOT NULL DEFAULT '',  -- session.Info.ID
    session_name TEXT    NOT NULL DEFAULT '',  -- session.Info.Name
    workspace    TEXT    NOT NULL DEFAULT '',  -- absolute project root
    tool         TEXT    NOT NULL,              -- e.g. "workspace_symbols"
    called_at    INTEGER NOT NULL,              -- Unix milliseconds, stamped when the call FINISHED
    duration_ms  INTEGER NOT NULL DEFAULT 0,    -- wall-clock execution time
    input_bytes  INTEGER NOT NULL DEFAULT 0,    -- raw JSON arg length
    output_bytes INTEGER NOT NULL DEFAULT 0,    -- text response length
    success      INTEGER NOT NULL DEFAULT 1,    -- 1 = ok, 0 = error
    error_msg    TEXT    NOT NULL DEFAULT '',
    input_json   TEXT    NOT NULL DEFAULT '',   -- raw tool args, capped
    output_text    TEXT  NOT NULL DEFAULT '',   -- tool output, capped
    client_name    TEXT  NOT NULL DEFAULT '',   -- MCP clientInfo.name
    client_version TEXT  NOT NULL DEFAULT '',   -- MCP clientInfo.version
    tokens_saved          INTEGER NOT NULL DEFAULT 0,  -- counterfactual savings total
    savings_model_version INTEGER NOT NULL DEFAULT 0,  -- scoring-model version (0 = pre-redesign, excluded)
    capability_tokens     INTEGER NOT NULL DEFAULT 0,  -- work a thin client couldn't do natively
    efficiency_tokens     INTEGER NOT NULL DEFAULT 0,  -- fewer tokens for the same result
    purpose               TEXT    NOT NULL DEFAULT '', -- optional session purpose tag (session.Info.Purpose)
    error_kind            TEXT    NOT NULL DEFAULT '',
    error_retryable       INTEGER NOT NULL DEFAULT 0,
    remediation_class     TEXT    NOT NULL DEFAULT '',
    logical_agent         TEXT    NOT NULL DEFAULT '',
    call_id               TEXT    NOT NULL DEFAULT '',
    namespace             TEXT    NOT NULL DEFAULT '', -- '' is the default namespace
    phases_json           TEXT    NOT NULL DEFAULT ''  -- v25: {"phase": ms} from internal/callphase; '' when nothing was timed
);
CREATE INDEX idx_tc_tool      ON tool_calls(tool);
CREATE INDEX idx_tc_called_at ON tool_calls(called_at);
CREATE INDEX idx_tc_session   ON tool_calls(session_id);
CREATE INDEX idx_tc_workspace ON tool_calls(workspace);
CREATE INDEX idx_tc_ws_session ON tool_calls(workspace, session_id);
CREATE INDEX idx_tc_tool_dur  ON tool_calls(tool, duration_ms);
CREATE INDEX idx_tc_call      ON tool_calls(call_id);
```

The second table, `episodic_memories` (added in schema v8), stores the
rule-based summaries written when a session goes idle — the "last session"
recap surfaced at `session_start`:

```sql
CREATE TABLE episodic_memories (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    workspace     TEXT    NOT NULL DEFAULT '',
    session_id    TEXT    NOT NULL DEFAULT '',
    session_name  TEXT    NOT NULL DEFAULT '',
    generated_at  INTEGER NOT NULL,              -- Unix milliseconds
    summary       TEXT    NOT NULL DEFAULT '',
    touched_files TEXT    NOT NULL DEFAULT '',
    read_count    INTEGER NOT NULL DEFAULT 0,
    write_count   INTEGER NOT NULL DEFAULT 0,
    namespace     TEXT    NOT NULL DEFAULT ''    -- "" = the default namespace
);
CREATE INDEX idx_em_ws ON episodic_memories(workspace, generated_at);
CREATE INDEX idx_em_producer ON episodic_memories(workspace, session_id, generated_at); -- v26
```

Neither table is FK-linked: both carry `workspace` + `session_id` as plain
columns so the single global store can be filtered down to one project or one
session at query time.

In `tool_calls`, `session_id` is the connection and `logical_agent` is the agent
that made the call, stored only once several agents share the connection. In
`episodic_memories`, `session_id` is the *producer*: one row per conversation,
filed under the mailbox ID that conversation answers to (the connection's session
ID for its owner, its own roster row ID for any other). Calls nobody can claim are
filed under `unattributed:<connection session ID>`, which no caller's identity
equals, so no caller reads that summary as its own, and which is the connection's
own: another connection's unclaimed work is another producer. The summaries of one
idle spell are split from the connection's calls by `logical_agent`, a hook-stamped
subagent (`<conversation>/<agent>`) counting as its conversation. A call without
one that was recorded before the connection's first agent-stamped call is
attributed to the owner: until then no call carries an id, whoever made it, and
plumb answered whichever agent had called as the connection's owner. That is exact
when the conversation the connection is linked to was calling, and an
approximation when another used the connection first. A conversation's row ID is
read from its live roster row or, once teardown (idle eviction) or a restart has
dropped that, from the identity recorded for it under the proxy session in
`session_state`. A record that cannot be read costs only that conversation's
summary: the others are written, the unreadable one's calls are skipped rather
than filed under a guess, and the pass reports that it did not settle. The idle
reaper then runs it again at its next sweep, up to three times in all (counted per
idle spell, and dropped with the session). An eviction whose own sweep starts the
pass waits for it to settle, or for the last attempt, before it cancels the
session, since no pass follows one; a spell the idle sweep started earlier is not
waited for, and the session is cancelled at once. A producer is summarised again
only when it has a call newer than its newest row (`LastEpisodicAt`, keyed by the
producer); that gate failing to answer is an error, not a yes. Every row of a pass is stamped
with when the pass began, not when its row was written, so a call that lands
mid-pass is newer than the row that never held it and is summarised by the next
pass. `session_start` reads the newest row under any of the caller's own
identities, and the newest of any producer's when it has none. Both queries are
keyed by an index: `idx_em_ws` for the workspace's newest, and `idx_em_producer`
(v26, a step that only adds the index) for one agent's, so finding it is a seek on
the producer rather than a walk of every summary the workspace has; the
`tool_calls` side is keyed by `idx_tc_ws_session`. Rows of one pass share a
stamp, so the newest is picked by `generated_at`, then by the row written last.

Two small tables sit beside them. `health_daily` holds the standing health
metrics `plumb stats --health` computes, one idempotent row per UTC day, metric
and client. `subsystem_uses` counts how often the parts of plumb that are not MCP
tools ran (the dashboard, the web UI, the quality runner): a subsystem name, a
time and the plumb version, nothing else.

Concurrency model:

- **WAL journal mode** is enabled at open time (through `internal/sqlitex`, the
  one place a DSN is built). This
  is essential because the daemon (writer) and the TUI / `plumb stats`
  (readers) run in separate OS processes — WAL allows concurrent readers
  while a single writer proceeds, without blocking either side.
- **Single writer** — the daemon process holds one connection
  (`SetMaxOpenConns(1)`) protected by an internal `sync.Mutex` around the
  insert path. Rows are appended; the only rewrites are a session rename
  updating `session_name` and the purge of a released namespace's rows.
- **Read-only readers** — the TUI opens the same file with `?mode=ro`. If
  the file does not yet exist (no calls recorded), the read open returns
  `(nil, nil)` and the caller renders "No statistics yet."
- **Best-effort writes** — `Record` returns insert errors so the daemon can log
  storage failures, but stats must never break a tool call.

Every successful or failed `tools/call` triggers `srv.OnAfterTool`, which the
daemon connects to `statsDB.Record(stats.Call{...})` capturing tool name,
workspace, session, timing, and I/O sizes. The workspace and session fields are
required row attributes because the single stats database contains all projects
served by the single daemon.

Schema versioning is driven by `PRAGMA user_version` (currently 26). `stats.Open()`
(the daemon — the single writer) applies forward migrations (`ALTER TABLE ADD
COLUMN`) when the on-disk version is older, then stamps the current version, so
existing history is preserved across upgrades. `OpenReadOnly()` (TUI, `plumb
stats`) does not migrate; it reports a schema-upgrade-required notice until the
daemon migrates the file. Two openers can race an `ADD COLUMN` step (the daemon
and `plumb stats health`); the loser re-checks the column after its `ALTER`
fails, so a step another process finished is not an error.

### Topology database (`topology.db`)

Per-workspace semantic index of the code graph — **nodes** (symbols) and
**edges** (relationships between them) — plus an FTS5 search index and an
optional embedding cache. Built and kept live by the background indexer; it
backs the six `topology_*` tools and the LSP→topology fallback. Lives at
`<workspace>/.plumb/topology.db` (WAL, `PRAGMA foreign_keys = ON`). Defined in
`internal/topology/db.go`.

```sql
CREATE TABLE topology_meta (            -- key/value: schema version, last sync
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL DEFAULT ''
);

CREATE TABLE topology_files (           -- one row per indexed file
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    path          TEXT    NOT NULL UNIQUE,       -- workspace-relative path
    language      TEXT    NOT NULL DEFAULT '',
    mtime_ns      INTEGER NOT NULL DEFAULT 0,    -- freshness anchor
    content_hash  TEXT    NOT NULL DEFAULT '',    -- SHA-256; reindex trigger
    extractor_ver TEXT    NOT NULL DEFAULT '',    -- version of the extractor that read it; reindex trigger
    indexed_at    INTEGER NOT NULL DEFAULT 0,
    error_msg     TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX idx_tf_path ON topology_files(path);

CREATE TABLE topology_nodes (           -- one row per symbol
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    file_id    INTEGER NOT NULL REFERENCES topology_files(id) ON DELETE CASCADE,
    kind       TEXT    NOT NULL,                 -- function, type, method, …
    name       TEXT    NOT NULL DEFAULT '',      -- unqualified name
    qualified  TEXT    NOT NULL DEFAULT '',      -- fully-qualified name
    signature  TEXT    NOT NULL DEFAULT '',
    start_line INTEGER NOT NULL DEFAULT 0,
    end_line   INTEGER NOT NULL DEFAULT 0,
    docstring  TEXT    NOT NULL DEFAULT '',
    language   TEXT    NOT NULL DEFAULT '',
    has_bytes      INTEGER NOT NULL DEFAULT 0,   -- 1 ⇒ byte/col spans valid
    start_byte     INTEGER NOT NULL DEFAULT 0,
    end_byte       INTEGER NOT NULL DEFAULT 0,
    start_col      INTEGER NOT NULL DEFAULT 0,
    end_col        INTEGER NOT NULL DEFAULT 0,
    doc_start_byte INTEGER NOT NULL DEFAULT 0,   -- 0 ⇒ no doc comment
    doc_end_byte   INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_tn_file ON topology_nodes(file_id);
CREATE INDEX idx_tn_name ON topology_nodes(name);
CREATE INDEX idx_tn_kind ON topology_nodes(kind);

CREATE TABLE topology_edges (           -- directed relationship between two nodes
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    from_id    INTEGER NOT NULL REFERENCES topology_nodes(id) ON DELETE CASCADE,
    to_id      INTEGER NOT NULL REFERENCES topology_nodes(id) ON DELETE CASCADE,
    kind       TEXT    NOT NULL,                 -- call, reference, contains, …
    confidence REAL    NOT NULL DEFAULT 1.0,
    source     TEXT    NOT NULL DEFAULT 'extractor', -- who derived the edge
    to_identity TEXT   NOT NULL DEFAULT ''       -- derived edges: target path + NUL + name
);
CREATE INDEX idx_te_from ON topology_edges(from_id);
CREATE INDEX idx_te_to   ON topology_edges(to_id);
CREATE INDEX idx_te_identity ON topology_edges(source, to_identity);
CREATE INDEX idx_te_source_from ON topology_edges(source, from_id);

CREATE TABLE topology_call_sites (      -- raw calls and import bindings, before resolution
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    file_id          INTEGER NOT NULL REFERENCES topology_files(id) ON DELETE CASCADE,
    enclosing_id     INTEGER          REFERENCES topology_nodes(id) ON DELETE CASCADE,
    language         TEXT    NOT NULL DEFAULT '',
    site_kind        TEXT    NOT NULL DEFAULT 'call',
    callee           TEXT    NOT NULL DEFAULT '',
    qualifier        TEXT,                       -- NULL ⇒ the call has no qualifier
    start_byte       INTEGER NOT NULL DEFAULT 0,
    start_line       INTEGER NOT NULL DEFAULT 0,
    first_string_arg TEXT,                       -- NULL ⇒ no string-literal argument
    arg_idents       TEXT    NOT NULL DEFAULT '',
    arg_count        INTEGER NOT NULL DEFAULT 0,
    arg_spread       INTEGER NOT NULL DEFAULT 0,
    receiver_type    TEXT    NOT NULL DEFAULT '', -- Go only
    outcome          INTEGER NOT NULL DEFAULT -1 -- the call resolver's result; -1 until it runs
);
CREATE INDEX idx_tcs_file ON topology_call_sites(file_id);
CREATE INDEX idx_tcs_enclosing ON topology_call_sites(enclosing_id); -- for the cascade from topology_nodes
CREATE INDEX idx_tcs_lookup ON topology_call_sites(language, site_kind, qualifier);
CREATE INDEX idx_tcs_callee ON topology_call_sites(language, callee);

-- FTS5 search index; rowid mirrors topology_nodes.id
CREATE VIRTUAL TABLE topology_fts USING fts5(
    name, name_tokens, qualified, signature, docstring, path, kind,
    tokenize = 'unicode61 remove_diacritics 2'
);

-- opt-in embedding cache for semantic re-rank; keyed by content hash (not node
-- id) so a vector survives a resync and is shared across identical symbol text
CREATE TABLE topology_embeddings (
    model        TEXT    NOT NULL,
    content_hash TEXT    NOT NULL,
    dim          INTEGER NOT NULL,
    vector       BLOB    NOT NULL,               -- little-endian float32
    PRIMARY KEY (model, content_hash)
);
```

Relationships (every FK is `ON DELETE CASCADE`, so deleting a file removes its
nodes, and deleting a node removes its edges):

```mermaid
erDiagram
    topology_files ||--o{ topology_nodes : "file_id"
    topology_nodes ||--o{ topology_edges : "from_id"
    topology_nodes ||--o{ topology_edges : "to_id"
    topology_nodes ||--|| topology_fts   : "rowid = node id"
```

`topology_fts` is an FTS5 virtual table whose `rowid` equals the indexed
`topology_nodes.id`. `topology_embeddings` is deliberately **not** FK-linked to
a node — keying it on `(model, content_hash)` lets one vector serve every symbol
with identical text and outlive a reindex.

**What is indexed.** The resync walk is top-down and prunes, with three
additive exclusions: a hardcoded floor (`vendor`, `node_modules`, `testdata`,
`dist`, `build`, `__pycache__`, and every dot-directory — `shouldSkipDir`), the
tree's own `.gitignore` / `.ignore` files (`internal/ignore`, an `ignore.Stack`
loaded per directory), and `[topology] exclude_patterns` for a vendored tree the
repository tracks on purpose. The floor applies whether or not an ignore file
mentions those directories; the workspace ROOT is never judged by it, or a
checkout at `~/.config/repo` would prune itself. The OS watcher applies the same
three, and a change to a `.gitignore` / `.ignore` escalates to a full resync so
the prune pass can un-index a newly ignored tree — which is why the watcher's
source exclusion is anchored at the workspace root and must let those two
filenames through (`watchExcludeRegexFor`, `internal/topology/watcher.go`).

**Lifecycle.** `topology.db` is a *rebuildable* index, versioned by `PRAGMA
user_version` (`topology.SchemaVersion`, currently 10). When the on-disk version is older the indexer DROPs
and recreates every table rather than migrating — the working tree is the source
of truth, so the resync that runs at each attach repopulates it. `topology.db`
(and its `-wal`/`-shm` siblings) is auto-added to `<workspace>/.plumb/.gitignore`.

**Extractor versions.** A file is re-indexed when its mtime or content changes, and
also when the extractor that read it does. Each row records that extractor's version
(`topology.ExtractorVersion`), a hash of every declaration the extractor can reach
plus its parser's version in `go.mod` (the Go toolchain's, for Go), so a changed extractor re-reads its own
language's files and no others. The table is generated: after changing an extractor,
run `go generate ./internal/topology`. A test in `internal/cli` fails when it is
behind the code. `SchemaVersion` is for changes to the tables,
or to what `internal/topology` itself writes to them (tokenising, inserting).

**Disk space.** SQLite reuses the pages of deleted rows but never shortens the
file. The indexer therefore compacts the database (`compactIfSparse`,
`internal/topology/compact.go`) at the two moments that free pages in bulk: a
schema rebuild, and a full resync whose prune removed a large tree. It rewrites
only when at least 64 MiB and a quarter of the file are free. Readers carry on
meanwhile; a failure is logged and retried after the next full resync.

### Memory index database (`memory.db`)

Per-workspace FTS5 index over the markdown memory files in
`<workspace>/.plumb/memories/`. The markdown files stay the source of truth;
`memory.db` is a rebuildable, ranked search index (plain `grep` is the fallback
when it is stale or absent). Lives at `<workspace>/.plumb/memory.db` (WAL,
`PRAGMA foreign_keys = ON`, a single serialised connection). Defined in
`internal/memory/index.go`.

```sql
CREATE TABLE memory_meta (              -- key/value metadata
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL DEFAULT ''
);

CREATE TABLE memory_files (             -- one row per .plumb/memories/<name>.md
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    name        TEXT    NOT NULL UNIQUE,
    content_sha TEXT    NOT NULL DEFAULT '',     -- freshness anchor
    mtime_ns    INTEGER NOT NULL DEFAULT 0,
    size_bytes  INTEGER NOT NULL DEFAULT 0,
    indexed_at  INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE memory_records (           -- parsed frontmatter + body, one per file
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    file_id        INTEGER NOT NULL REFERENCES memory_files(id) ON DELETE CASCADE,
    name           TEXT    NOT NULL UNIQUE,
    description    TEXT    NOT NULL DEFAULT '',
    paths_json     TEXT    NOT NULL DEFAULT '',  -- path globs for hint injection
    source_paths   TEXT    NOT NULL DEFAULT '',  -- provenance …
    source_symbols TEXT    NOT NULL DEFAULT '',
    source_session TEXT    NOT NULL DEFAULT '',
    source_calls   TEXT    NOT NULL DEFAULT '',
    confidence     TEXT    NOT NULL DEFAULT 'user', -- user|generated|imported|inferred
    content_sha    TEXT    NOT NULL DEFAULT '',
    created_at     INTEGER NOT NULL DEFAULT 0,
    updated_at     INTEGER NOT NULL DEFAULT 0,
    last_used_at   INTEGER NOT NULL DEFAULT 0,
    supersedes     TEXT    NOT NULL DEFAULT '',  -- lineage, by name
    superseded_by  TEXT    NOT NULL DEFAULT '',
    stale_after    INTEGER NOT NULL DEFAULT 0    -- 0 ⇒ never expires
);
CREATE INDEX idx_mr_conf ON memory_records(confidence);
CREATE INDEX idx_mr_used ON memory_records(last_used_at);

-- FTS5 search index; rowid mirrors memory_records.id
CREATE VIRTUAL TABLE memory_fts USING fts5(
    name, name_tokens, description, body, path_globs,
    source_paths, source_symbols, provenance,
    tokenize = 'unicode61 remove_diacritics 2'
);
```

```mermaid
erDiagram
    memory_files   ||--o{ memory_records : "file_id"
    memory_records ||--|| memory_fts     : "rowid = record id"
```

`memory_records.supersedes` / `superseded_by` track memory lineage by `name`
(logical, not a FK). Like `topology.db`, `memory.db` is a rebuildable index
(`PRAGMA user_version` 1): on any markdown add/change/delete the index is
reconciled against the files (content-SHA + size freshness check), and a version
bump drops and rebuilds it. It is gitignored alongside `topology.db`.

### Session registry (`sessions/<id>.json`)

Each `handleConn` invocation writes one JSON file on connect and, on
disconnect, marks it ended (`session.Unregister` stamps `EndedAt` rather than
deleting the file) so a reconnecting agent can inherit its previous name. A
connection that several agents share also gets a row per logical agent
(`ParentID` names the connection). The main fields of `session.Info`:

```go
type Info struct {
    ID            string    // 12-hex-time + 8-hex-random
    Name          string    // the generated, human-readable session name
    PID           int       // daemon's PID, used for liveness check
    Language      string    // the primary attached language; "none" when no adapter attached
    Folder        string    // "" until workspace resolves; absolute path otherwise
    Adapter       string    // the primary language server; Adapters lists every active one
    StartedAt     time.Time
    EndedAt       time.Time // zero while the session is live
    ClientName    string    // from MCP `initialize.clientInfo.name`
    ClientVersion string    // from MCP `initialize.clientInfo.version`
    ExternalID    string    // the client's own conversation id, from session_start's session_id
    Purpose       string    // optional tag from session_start's purpose
    Namespace     string    // "" for the default namespace
    // … plus ParentID, MailboxID, DaemonVersion, DetectedLanguage and health fields
}
```

`session.List()` filters out files whose PID is no longer running (it removes
them on the way out), so the on-disk view self-heals after daemon crashes.

`session.Patch(id, fn)` is the read-modify-write API used to update fields as
they become known: client identity arrives during `initialize`; folder
arrives later, when `OnInit` or `OnBeforeTool` resolves the workspace.

### Memory store (`<workspace>/.plumb/memories/<name>.md`)

Per-workspace markdown notes for persistent project context. Names are
constrained to `[A-Za-z0-9_-]+` to prevent path traversal. Files may carry
optional YAML-style frontmatter:

```markdown
---
name: auth-architecture
description: How the auth middleware composes with rate limiting
---

The auth middleware sits in front of …
```

The `description` field is surfaced by `list_memories` so the LLM can decide
whether to load the full body. Writes are atomic (`<file>.tmp` + rename).
Memory tools use a `WorkspaceFn` accessor to default to the connection's
resolved workspace when the caller doesn't pass `workspace` explicitly,
making cross-project memory access possible.

## Startup sequence

`plumb serve` is a resilient stdio proxy: it takes the spawn lock, dials the
daemon socket (spawning `plumb daemon` if none is running), and proxies MCP
frames between the client and the Unix socket. It is frame-aware and
reconnecting — on a daemon crash or hang it respawns the daemon and replays the
captured `initialize` handshake so the client never notices (`--no-reconnect`
falls back to a plain byte copy). It registers no tools and owns no LSP processes.

```mermaid
sequenceDiagram
    participant C as MCP client
    participant SV as plumb serve
    participant D as plumb daemon
    participant CS as connSession
    C->>SV: launch (stdio)
    SV->>SV: acquire spawn lock
    SV->>D: dial socket (spawn daemon if absent)
    C->>D: initialize
    D->>CS: handleConn → register session.Info
    Note over CS: workspace resolves lazily<br/>(roots/list, then cwd/path walk)
    CS->>CS: acquire language server, cache, project config
    CS->>CS: registerAllTools + lifecycle hooks
    C->>D: tools/call …
```

The daemon does the real work. For each accepted connection, `handleConn` builds
a `connSession` (`internal/cli/conn.go`) which:

1. Registers a `session.Info` immediately (Folder empty until the workspace resolves).
2. Resolves the workspace lazily — via `roots/list` on `initialize`, then by
   walking up from the first tool call's path argument.
3. On attach: acquires the shared primary language server for the workspace from
   `lsppool.Pool` (one per (root, language); secondaries spin up lazily as
   files of other enabled languages are touched), opens the per-connection cache + invalidator,
   loads project config, and — when enabled — acquires the topology store and
   the quality runner.
4. Registers all MCP tools (`registerAllTools`) and lifecycle hooks
   (`registerHooks`: `OnInit`, `OnRootsChanged`, `OnBeforeTool`, `OnAfterTool`,
   `OnClientInfo`).

On daemon shutdown (SIGINT/SIGTERM) the workspace and topology pools are stopped,
the stats DB is closed, and the socket / PID / lock files are removed.

### Language-server process lifecycle

Every language server runs as the leader of its own process group
(`Setpgid`, via `internal/procgroup`), so the daemon can stop the server and
its helpers together instead of only the process it started:

- **Stop and context cancellation.** `Supervisor.Stop`, or cancelling the
  supervisor's context (pool close, hibernation, idle teardown), sends SIGTERM
  to the group, then SIGKILLs the leader if it has not exited after 500 ms.
  Once the leader is reaped, the supervisor SIGKILLs whatever the group still
  holds. The same sweep runs when a server crashes, before its restart.
- **Daemon exit.** After the pool closes, and again from the shutdown watchdog
  immediately before `os.Exit`, `lsp.KillAllGroups` SIGKILLs every group in a
  process-wide registry, so a server whose orderly stop wedged does not outlive
  the daemon.
- **Daemon killed outright (SIGKILL, crash).** No cleanup runs. On Linux the
  kernel delivers SIGKILL to each direct child (`Pdeathsig`). That signal is
  tied to the thread that forked the child, which Go keeps for the life of the
  process, and it reaches the direct child only, not its helpers. **Darwin has
  no equivalent**, so a server there is reclaimed only if it notices that its
  stdin has closed; servers that ignore stdin EOF can outlive a SIGKILLed
  daemon on macOS.
- **Out of reach.** A descendant that starts a process group of its own (the
  background `swift-build` that `sourcekit-lsp` launches) is not in the
  server's group, so a group signal does not reach it.

## Concurrency model

| Component | Contract |
|---|---|
| `mcp.Server.Serve` | One goroutine per in-flight request; responses serialised by a `sync.Mutex`. |
| `cache.Cache` | Sharded map; each shard has its own `sync.RWMutex`. Stats counters use `atomic.Int64`. |
| `cache.Invalidator` | Called from the adapter's notification goroutine; thread-safe via the cache's own locking. |
| `lsp/jsonrpc.Conn` | Write serialised by `sync.Mutex`; pending calls tracked in a `sync.Map`; read loop on a dedicated goroutine. |
| `cli.routingProxy` | Per-session proxy; `sync.RWMutex` around the primary pool-entry pointer; set on workspace attach. |
| `config.Store` | Live global config; `Current()`/`Generation()` are lock-free atomic loads; `publishMu` serialises reloads so generations/notifications stay ordered; listeners invoked outside the lock so they may re-enter `Current`/`LoadProject`. |
| `lsp.Supervisor` | Supervision loop on one goroutine; exported methods protected by `sync.RWMutex`. Live process groups are tracked in a process-wide registry (mutex-guarded) so `lsp.KillAllGroups` can run from the shutdown watchdog. |
| `adapters/*.Adapter` | Capabilities stored under `sync.RWMutex`; subscribers stored under `sync.RWMutex`; notification dispatch copies the handler slice before releasing the lock. |

## Transport protocols

### MCP (client ↔ plumb)

Newline-delimited JSON-RPC 2.0 over stdio.  Each message is one UTF-8 line.
No Content-Length header.  Protocol version: negotiated per connection at `initialize` —
the client's offered revision when plumb implements it, otherwise the newest entry of the
supported set (currently `2024-11-05`).

Handled methods: `initialize`, `ping`, `tools/list`, `tools/call`,
`resources/list`, `resources/read`, `prompts/list` and `prompts/get`.
Notifications (no `id` field) are accepted and silently discarded.

Beyond tools, each connection serves two smaller surfaces:

- **Resources.** The workspace's markdown memories as `plumb-memory://<name>`,
  and `.plumb/context.md` as `plumb://workspace/context`. A connection with no
  resolved workspace lists none.
- **Prompts.** Four argument-light playbooks a client can offer as commands, each
  taking an optional `workspace`: `orient` (load context, memories and
  diagnostics and summarise the project), `whats-broken` (surface current
  diagnostics, grouped by file, errors first), `recent-changes` (summarise recent
  commits, with an optional `since`) and `selftest` (drive every tool against a
  disposable sandbox and report PASS/FAIL/SKIP).

### LSP (plumb ↔ language server)

JSON-RPC 2.0 with LSP content framing over the subprocess's stdin/stdout:

```
Content-Length: <N>\r\n
\r\n
<N bytes of UTF-8 JSON>
```

`internal/lsp/jsonrpc.Conn` implements the framing and demultiplexes
responses by request ID using a `sync.Map` of pending channels.

## Configuration

Global config file: `~/.config/plumb/config.toml` on Linux and
`~/Library/Application Support/plumb/config.toml` on macOS; see
[`docs/configuration.md`](configuration.md#file-locations) for
how the location resolves.

Environment overrides: `PLUMB_LOG_LEVEL`, `PLUMB_LOG_FILE`, `PLUMB_LOG_FORMAT`
(and the other `PLUMB_*` variables). The running daemon's level can also be
changed live with `plumb log-level <level>` — there is no `--log-level` flag.

Configuration resolves in layers, each overriding the previous:

```mermaid
flowchart LR
    A["Compiled defaults"] --> B["Global config.toml"]
    B --> C["Project .plumb/config.toml"]
    C --> E["Environment variables"]
```

The global base config is held in a live `config.Store` (`internal/config/store.go`)
and **hot-reloaded** without a daemon restart. Three inputs trigger a reload: an
fsnotify watch on the global `config.toml` (debounced; the FILE is watched, never
its directory, and re-attached after `config.Save`'s atomic temp-file→rename
swaps the inode, with a one-second stat tick for a file that appears or moves
without an event), the `reload-config`
control-socket command (used by `plumb config reload`), and the TUI settings editor
after a save. Each MCP session subscribes to the store and re-merges its per-project
view on a change, so `[edits]`, `[git]`, `[walk]`, and the rate limit apply live;
`[topology]` is reconciled live by the daemon (`topologyPool.Reconcile`).
`[lsp.<lang>]` is applied by the pool (`lsppool.Pool.ApplyGlobalLSP`, and
`ReconfigureRoot` after a project reload): each live entry whose effective config
changed is hibernated once no call holds it, given a supervisor built from the new
config, and woken in place, so its leases and map slot survive. Settings the
daemon cannot apply live — `[cache]`, `log_format` and `[daemon] account_authority`
(`config.RestartSensitiveEqual`) — are reported as restart-needed by
`Store.RestartNeeded()`: a daemon WARN on the offending reload, a line in the
`daemon_info` tool, and a "Reload behaviour" legend in `plumb config show`.

No config watcher ever watches a directory that holds a database (the project
watcher's root watch is non-recursive and never lists `.plumb`). On kqueue (macOS, the BSDs)
fsnotify opens every file in a watched directory, and closing any descriptor to
a file releases every fcntl lock the process holds on it — the locks SQLite's
WAL mode depends on. `<workspace>/.plumb` holds `collab.db`, `topology.db` and
`memory.db`, and the global config directory can be the data directory, so a
directory watch silently stripped the daemon's database locks; another process
then checkpointed and unlinked a WAL the daemon was still writing.
`internal/cli/config_file_watch.go` holds the single-file watch they share.

A third watcher follows the trust store (`trust.json` in the data directory), the
same way as the global config. Recording or revoking a grant leaves the project's
own file untouched, and one grant can move sessions in several directories (the
repository's linked worktrees, a workspace that inherits its `[git]` tiers), so
the daemon re-applies every live session. It also re-checks every open index and
every running language server, whoever holds them (`trustReconciler`): a server
started from a project's own command must not outlive the grant that allowed it.
Every reload, whichever watcher or
command started it, applies the session's settings (`connSession.reapplyPolicy`)
and re-tunes its open topology index (`reapplyIndex`). A reload that covers several
sessions does the first for all of them before the second for any, because
re-opening an index waits for its indexer and must not hold up a revocation.

The recursive workspace watchers (the topology index and the LSP
`didChangeWatchedFiles` feed) obey the same rule through `internal/fswatch`,
the one place an OS backend is chosen: on macOS plumb's own FSEvents binding
(`fsevents_darwin.go`, via purego, so no cgo and release builds get it too),
sgtdi/fswatcher's inotify and ReadDirectoryChangesW backends on Linux and
Windows, and nothing elsewhere. None of these opens a watched file. Release
builds used to get sgtdi/fswatcher's kqueue backend on macOS, which opened every
file in the tree, `.plumb`'s databases included, and released their locks
whenever a watcher stopped.

Every backend keeps one contract (`internal/fswatch/fswatch.go`, tested by
`scenarios_test.go` on each platform): event paths are the changed entry's own
(a symlink is never reported under its target), anything it cannot report one
by one is signalled on `Lost` (consumers then resync), a root directory that is
renamed away, recreated or replaced is watched again, and a backend that can no
longer see every change closes `Failed`: it stopped, a restart's walk hung for
a minute, or on Linux the inotify watch limit left part of the tree unwatched,
in the initial walk or in a directory created later (sgtdi discards that
error, so each new directory is probed). The topology index then falls back to
`resync_interval_minutes`. `New` returns, and the `Lost` after a root's
return is signalled, only once the backend has finished adding its watches, so
a resync that follows cannot finish inside an unwatched gap. A directory moved
away is reported under its own name only, so deleting a path in the topology
index also deletes every file indexed below it.

A root's consumers share one OS watcher (`internal/fswatch/hub.go`):
the daemon's `fswatch.Hub` opens it on the first subscription for a root —
with the topology index's cooldown and exclusions, the set every consumer
excludes — and closes it on the last unsubscribe. Each subscription has its own
buffer: a full one is `Lost` for that subscription only, so one slow consumer
never blocks another, while the OS watcher's own `Lost` and `Failed` reach every
subscription. Exclusions beyond the shared set (the language servers' `target/`
and `out/`) are filtered on the subscription. A Go and TypeScript workspace used
to run three OS watchers — three FSEvents streams, or three inotify watch sets
against `fs.inotify.max_user_watches` — and now runs one.

See [`docs/configuration.md`](configuration.md) for every section and field,
and `plumb config show` for the resolved values with per-field provenance.

## Cache key convention

Tools prefix cache keys with the document URI so that `cache.InvalidateByPath`
can evict all results for a changed file in one scan:

```
file:///project/main.go:docSymbols
file:///project/main.go:hover:10:5
file:///project/main.go:def:10:5
wsSymbols:Greeter
```

`cache.Invalidator` calls `cache.InvalidateByPath(uri)` which does a
`strings.Contains` scan over all shard entries.  This is O(total entries) but
only triggered on `textDocument/publishDiagnostics` notifications.

## Error handling

- LSP errors propagate as `fmt.Errorf("…: %w", err)` up through the tool and
  are returned to the MCP client as `isError: true` result payloads (not
  JSON-RPC error objects), per the MCP spec.
- JSON-RPC protocol errors (unknown method, bad params) are returned as
  JSON-RPC `error` objects.
- Supervisor restart errors are logged with `slog` and the supervisor retries
  with exponential backoff (base 500 ms, max 30 s).

## Adding features

- **New MCP tool**: follow the `add-mcp-tool` project skill in `.claude/skills/`
  (the full checklist), summarised in `docs/contributing.md`.
- **New LSP adapter**: see `docs/adding-an-lsp.md`.
- **New config field**: add to `config.Config`, update `defaults`, add
  validation in `validate()`, document in this file and in
  `docs/configuration.md`. If the daemon cannot apply the field without a
  restart (e.g. a cache setting), add it to
  `config.RestartSensitiveEqual` so `Store.RestartNeeded()` reports it;
  otherwise it is picked up live via the per-session store subscription.
  Consider exposing it as a row in the TUI Settings screen
  (`internal/tui/model_settings.go`).
