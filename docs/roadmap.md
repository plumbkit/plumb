# Roadmap

Plumb is pre-1.0. The core — concurrency-safe, atomic, transactional writes; the
crash-resilient daemon; the tree-sitter topology index; and per-project memory — is in
daily use. The road to 1.0 is about *proving* it beyond the validated core and smoothing
distribution, not rewriting it.

This page records what shipped under each planned theme, how the plan changed, and what
is still open. [`CHANGELOG.md`](../CHANGELOG.md) is the authoritative per-release record;
the current version is in `VERSION`.

## The 0.10–0.19 plan

In July 2026 the plan was to ship a series of focused minor releases — **0.10 through
0.19** — each with one coherent theme, then cut 1.0 as a deliberate *stability
commitment*, not a feature milestone. The themes below all landed.

| Version | Theme | What shipped |
|---|---|---|
| **0.10** | Distribution + honest claims | Homebrew install (`brew install plumbkit/plumb/plumb`, a GoReleaser build and the `plumbkit/homebrew-plumb` tap); semantic re-rank for topology search (opt-in, API or bring-your-own endpoint only; see [Configuration](configuration.md)); this roadmap; the TypeScript adapter validated; Linux CI (`verify` plus the real-binary `integration` job on `ubuntu-latest`). |
| **0.11** | Validate experimental adapters | `zls` validated on 2026-06-17 (it passes both real-binary integration tests once the `publishDiagnostics` client capability is advertised; the pull-diagnostics hypothesis was wrong). Kotlin validated on 2026-08-11 by *swapping the server*: fwcd/kotlin-language-server never passed, and the backend is now JetBrains' kotlin-lsp, which passes both tests on a Gradle project that actually resolves ([#13](https://github.com/plumbkit/plumb/issues/13)). |
| **0.12** | Swift on Xcode | Build Server Protocol guidance and trusted, default-off auto-configuration (`buildServer.json` via `xcode-build-server`) for bare `.xcodeproj` / `.xcworkspace` roots: safe marker and scheme selection, a scoped SourceKit-LSP restart, honest lifecycle states and real-Xcode cold/built/restart coverage. Plumb never builds the project automatically. |
| **0.13** | Daemon robustness | Crash-safety around plumb's own git writes (per-repo serialisation lock, graceful-shutdown drain, attributable stale-lock reaper); a lock-free liveness probe so `ping` and `daemon_info` stay responsive under write contention ([#15](https://github.com/plumbkit/plumb/issues/15)); a per-connection write deadline; language-server pool self-heal; and a provably bounded daemon shutdown. Tagged 2026-07-24. |
| **0.14** | Agent ergonomics | Client-aware tool profiles; `--allow-dir` / `PLUMB_ALLOWED_DIRS` for extra read-write roots; `plumb enable-lsp` to enable a language server live; `undo_edit`, anchor-bounded `edit_file`, `move_symbol` and the symbol-edit family; `run_task` and `agent_config`; configurable `[ui.keys]`; negotiated pull diagnostics; and `minimal_diff_review` with the `plumb-minimal-change` skill. Tagged 2026-07-25. |
| **0.15** | Honesty + config surface | A tokens-saved metric labelled as an estimate (two axes: capability and efficiency); a settings-screen row with inline help for every config field, driven by the `internal/config/fields.go` registry. |
| **0.16** | Stabilisation + cross-platform proving | The client smoke suite proven on Linux as well as macOS, plus bug cleanup. |
| **0.17** | Distribution + discoverability | MCP Registry publishing (`release.yml` stamps `server.json` and publishes through GitHub OIDC); `server.json` pinned to `VERSION` and the documentation tool counts pinned to the registry by tests. |
| **0.18** | Proof + docs | Measured tool-comparison [use cases](use-cases.md); runnable two-agents and crash-resilience [demos](demos/README.md). |
| **0.19** | Soak + feedback | A feedback window of rolling `0.x` patches rather than a formal release candidate. |

Several 0.13–0.15 items landed in 0.12.x patches ahead of their nominal minor, which is
why a theme can read as delivered early. Themes are buckets, not a strict release
order.

## What changed: 0.19 was not the last 0.x

The plan called 0.19.x the last 0.x release. It was not: releases from 0.20 into the
0.40s have shipped since September 2026. The themes, in rough order:

- **Write-diff history** (0.21–0.23): every file change recorded as a redacted diff,
  reviewed with [`plumb history`](cli-reference.md#plumb-history), the `write_history`
  tool, the TUI and the [web UI](web.md).
- **Identity continuity** (0.22, 0.30): a resume credential so a replacement
  `plumb serve` keeps its identity, and mail that follows the agent between workspaces
  (see the [design note](identity-resume-credential-design.md)).
- **One daemon per account** (0.25): the service profile, `plumb service`,
  `[service.env]` and the daemon census behind `plumb doctor`.
- **`context_for_task` and context hints** (0.25): a seeds-first context pack, the
  tests that run a seed, and opt-in hints for Claude Code and Codex.
- **Namespaces** (0.26): an end-to-end run isolated inside the one daemon.
- **More clients** (0.27–0.28): omp and Qwen Code join the supported clients, with
  skills and hooks.
- **Security hardening** (0.30): the `.git` write refusal and `safe.bareRepository` for
  git children; inherited and narrowed git tiers for worktrees.
- **Isolation on a shared serve** (0.40–0.41): identified conversations that
  share one `plumb serve` each work only in the project they chose, and every tool
  answers from it. The [isolation model](isolation.md) names the test behind each guarantee and the
  gaps that remain.
- **Measuring the agent's own use** (0.40): `plumb trace`, call-phase
  timings, subsystem counts in `plumb stats`, the opt-in lane guard, and trimming the
  default tool list.
- **Diagnostics that do not overstate** (0.40–0.41): a file is not called clean while
  its server is still checking it, and an error that arrives late reaches the agent on
  its next call.
- **Repository upkeep** (0.41): conflict-hunk edits, an evidence-checked rebase of your
  own branch, and `plumb memory audit`.
- **Several agents on one branch** (0.42): private drafts that land together, one
  agent's lines committed out of a shared checkout, and opt-in holds on a function a
  peer is drafting. So far tried only with scripted agents.

## Toward 1.0

1.0 is still meant as a stability commitment — behaviour and language-breadth promises
made after they have been demonstrated, not before — and not a feature milestone.
There is no date. Open items on the way:

- **Verify `plumb setup cursor` and `plumb setup augment` end to end**
  ([#4](https://github.com/plumbkit/plumb/issues/4)).
- **Community Linux testing** across distributions and desktops
  ([#9](https://github.com/plumbkit/plumb/issues/9)).
- **Keep adapter tiers honest.** All nine shipped adapters are validated. A new one
  starts as experimental and is promoted only when its real-binary integration tests
  pass (see [Adding an LSP adapter](adding-an-lsp.md)).

## Shipped outside any themed row

Two capabilities landed as standalone surfaces rather than under a themed minor:

- **`plumb web`**: a daemon-hosted, loopback-only web UI (Svelte 5 + ECharts/uPlot)
  with Dashboard, Sessions, History, Memory, Logs and a scope-aware Settings editor. See
  [`docs/web.md`](web.md) and the `[web]` config section.
- **`[collab]` cross-agent sharing** (0.10): config-gated, advisory tiers for agents that
  share one daemon on a machine: peer awareness (daemon-observed writes), intents and a
  mailbox (`share_intent`, `leave_note`, `check_messages`), and on-demand knowledge
  handoff (`share_findings`). Peer awareness and the mailbox are on by default;
  intents and knowledge handoff are opt-in. All of it is advisory (never blocks a write)
  and per workspace, apart from mail bound to a live session. See
  [Tools](tools.md#cross-agent-sharing-collab) and the `[collab]`
  [config section](configuration.md#collab--cross-agent-sharing).

## After 1.0

- **1.1 — Native Windows support.** Port the daemon's Unix-socket transport to named
  pipes or loopback TCP — preserving the resilient reconnecting proxy and per-connection
  isolation — and add a Windows CI matrix
  ([#8](https://github.com/plumbkit/plumb/issues/8)). Windows is intentionally not a
  1.0 gate.
- **TypeScript call-edge parity.** On a 2026-12 corpus, four `zod` files attribute
  call edges differently from the reference measured at the TS flip, while their
  nodes are identical. Worth closing before promising exact call graphs for
  TypeScript.

Issues and ideas are welcome — see [CONTRIBUTING.md](../CONTRIBUTING.md).
