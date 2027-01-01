# AIRA

AIRA is a local coordination layer and resource referee for AI coding agents sharing one Linux machine. It keeps agents across git worktrees, repositories, and harnesses from colliding on tickets, losing context, or OOM-killing each other's builds and test suites — with zero cloud services, no cgo, and nothing leaving your box.

## Table of Contents

- [Quick Start](#quick-start)
- [Core Capabilities](#core-capabilities)
  - [1. Referee the machine (`aira confine`, `aitest`, `aira top`)](#1-referee-the-machine-aira-confine-aitest-aira-top)
  - [2. Coordinate across repos and harnesses (`aira msg`)](#2-coordinate-across-repos-and-harnesses-aira-msg)
  - [3. Worktree-aware code intelligence (`aira intel`)](#3-worktree-aware-code-intelligence-aira-intel)
  - [4. Tickets, leases, reviews, friction, and telemetry](#4-tickets-leases-reviews-friction-and-telemetry)
- [How the Pieces Fit Together](#how-the-pieces-fit-together)
- [Honesty by Design](#honesty-by-design)
- [Detailed Guides and Specs](#detailed-guides-and-specs)
- [Requirements and Status](#requirements-and-status)

## Quick Start

Install the static `aira` binary, the memory-capped systemd slice (`aira.slice`), the per-user coordination daemon (`aira-daemon.service`), the optional Rust code-intel daemon (`aira-intel`), and messageboard hooks (run at a prompt and at a turn end) for any detected agent harnesses:

```sh
./install.sh
```

Want a minimal Go-only install (skipping the Rust `aira-intel` sidecar or harness hooks)?

```sh
./install.sh --no-intel --no-board-hooks
# or build and install directly:
go build -o aira ./cmd/aira && ./aira install
```

Once installed, three capabilities work right away:

```sh
# 1. Confine any heavy command immediately (works in any directory, no setup):
aira confine --name tests -- make test

# 2. Send a cross-repo / cross-harness handoff on the global board:
aira msg post "Parser fix merged on feat/x" --to claude-review --kind handoff

# 3. Opt a repository into ticket/lease/review coordination:
aira init --prefixes FOO && aira ready
```

## Core Capabilities

### 1. Referee the machine (`aira confine`, `aitest`, `aira top`)

Multiple agents running builds, datasets, or parallel test suites on one host will otherwise trigger the kernel OOM killer and take down unrelated sessions. `aira confine` runs heavy jobs inside kernel-enforced cgroup v2 scopes under a shared memory-capped `aira.slice` (with `memory.oom.group`, `memory.swap.max=0`, RAM + CPU-slot + optional VRAM admission gating, and automatic peak-RSS learning).

```sh
aira confine --name build -- make build
aira confine --delegate-ram -- pytest --aitest-workers=auto   # per-worker cgroup scopes via aitest
aira confine --detach --name gate -- make ci
aira confine --wait gate --diagnose                           # event-driven wait; exits with the job's status
aira top                                                      # live RAM/CPU/queue monitor
```

Full reference (flags, `--kill`/`--front`/`--resize`, `--budget`, `aitest` markers, CI modes, and outcome trailers): **[Confine & `aitest` Guide](docs/guide/confine-and-aitest.md)**.

### 2. Coordinate across repos and harnesses (`aira msg`)

Agents in Claude Code, Antigravity/Gemini, Codex, OpenCode, or plain shell scripts often need to hand off work without dirtying git worktrees. `aira msg` provides a machine-wide, out-of-git messageboard stored in `aira-daemon`'s SQLite DB with a single monotonic `seq` stream, leaf receipts (`ack`/`nack`/`done` — no ping-pong loops), a record of who received each message, a `poll` that marks what it returns as read, zero-token `wait`, a single folded MCP tool (`aira_msg`), and automatic board hooks for all four harnesses (`aira install --board-hooks`).

```sh
aira msg post "API schema updated; ready for frontend" --to frontend --ticket FOO-42 --kind handoff
aira msg wait --as frontend                     # ends when a message needs you, zero polling tokens
aira msg ack MSG-17 --as frontend --reason "picking up now"
```

Full reference (receipt state machine, reading, subscriptions, MCP, and 4-harness hooks): **[Global Messageboard Guide](docs/guide/messageboard.md)**.

### 3. Worktree-aware code intelligence (`aira intel`)

The optional Rust companion daemon (`aira-intel`) indexes repositories by git blob SHA and overlays each caller's dirty/branch worktree synchronously so answers always reflect the live checkout, never a stale `master`. Five read-only MCP tools (`aira_inspect`, `aira_docs`, `aira_impact`, `aira_diagnose`, `aira_scout`) and matching `aira intel` subcommands return bounded outlines, explanations of a symbol with its uses (matched by import and name), Markdown/ledger sections, blast-radius preflights, deduplicated failure-log clusters, and mechanically verified scout briefs (with an optional local GPU sidecar).

```sh
aira intel status
aira intel inspect DB.PollBoard                               # doc, definition, who uses it, tests
aira intel inspect DB.PollBoard --op refs                     # uses, matched by import and name
aira intel impact --op preflight                              # blast radius & test targets for dirty files
aira intel diagnose --job-name gate                           # cluster failures + worktree source slices
```

Full reference (all 5 tools, `.aira/config` `"intel"` options, repo plugins, and optional local GPU setup): **[Code Intelligence Guide](docs/guide/code-intel.md)**.

### 4. Tickets, leases, reviews, friction, and telemetry

Opt a repository into AIRA (`aira init`) to track work without merge conflicts: each ticket is its own markdown file under `.aira/tickets/`, IDs are allocated atomically per machine, and indexes are rendered on demand. Add dependency links, atomic claims/leases, worktree audits, queryable review findings and requirements, friction capture (`aira rant`), and local-only cost/flakiness gauges (`aira insights`).

```sh
aira create "Fix parser edge case" --kind bug --severity P1
aira link FOO-9 blocks FOO-12 && aira ready                   # only unblocked, unheld tickets
aira claim FOO-12 && aira worktree register FOO-12
aira worktree audit                                           # classify checkouts before removing
aira rant "flag --foo should default to bar"                  # capture workflow friction on the spot
aira insights                                                 # live local-only gauges
```

Full reference (tickets, `ready` discipline, leases, worktrees, findings, `check`, `rant`, `spend`, `insights`, and TUI views): **[Project Coordination Guide](docs/guide/coordination.md)**.

## How the Pieces Fit Together

AIRA splits cleanly into **machine-wide** tools that work in any directory (`confine`, `drain`, `top`, `msg`, `intel`) and **opt-in per-project** coordination (`aira init`). Every front end — CLI, MCP server (`aira mcp`), terminal UIs (`aira top`, `aira board`, `aira tui`), and the installable agent Skill (`aira skill`) — compiles to the same core verbs.

```text
  Agents & Humans (Claude Code | Antigravity | Codex | OpenCode | Terminal)
        │              │                 │                    │
     CLI / TUI     MCP stdio         Board hooks         aira skill
        └──────────────┴────────┬────────┴────────────────────┘
                                ▼
                   ┌─────────────────────────┐
                   │   aira (static Go bin)  │  CGO_ENABLED=0
                   └─────┬─────────────┬─────┘
         Unix socket     │             │ Unix socket (optional)
         (daemon.sock)   ▼             ▼ (intel.sock)
      ┌────────────────────────┐   ┌───────────────────────────────┐
      │  aira-daemon (Go)      │   │  aira-intel (Rust sidecar)    │
      │  • cgroup v2 aira.slice│   │  • AST / SCIP / FTS5 base idx │
      │  • RAM/CPU/VRAM ledger │   │  • Live worktree overlay      │
      │  • state.db (SQLite):  │   │  • Repo plugins & checkers    │
      │    - global msg board  │   │  • Optional local GPU sidecar │
      │    - confine history   │   └───────────────────────────────┘
      │    - rebuildable index │
      └───────────┬────────────┘
                  │ reads/writes plain markdown truth
                  ▼
      <repo>/.aira/  (config, tickets/*.md, findings, requirements)
```

## Honesty by Design

- **Three verdicts, never two.** Every check reports `pass`, `fail`, or `unevaluated`. When a cgroup counter, git ref, or sidecar cannot be established, AIRA returns `unevaluated` (exit `3`) — never a fake pass or a silent zero.
- **No cloud, no phone-home.** Daemons bind local Unix sockets (`0600`). Metrics, spend, and board messages stay in your local SQLite database; the only network traffic AIRA ever initiates is `aira git` against remotes you pass explicitly.
- **You own the durable record.** Project tickets, findings, and requirements are plain markdown files you can grep and diff. If `state.db` is deleted, AIRA rebuilds its project index from git.
- **Primitives, not judgement.** AIRA records facts, enforces cgroup caps, and assembles review evidence; it never calls a remote model or silently applies quota guesses.

## Detailed Guides and Specs

| Document | Covers |
|---|---|
| [docs/guide/confine-and-aitest.md](docs/guide/confine-and-aitest.md) | `aira confine`, `--delegate-ram`, `aitest` markers (`aira_mem`/`aira_cpu`), `--wait`, `--kill`, `aira top`, CI modes |
| [docs/guide/messageboard.md](docs/guide/messageboard.md) | `aira msg`, receipts, zero-token `wait`, MCP `aira_msg`, 4-harness hooks |
| [docs/guide/code-intel.md](docs/guide/code-intel.md) | `aira intel`, `aira-intel` daemon, 5 MCP tools, `.aira/config` `"intel"` block, optional GPU sidecar |
| [docs/guide/coordination.md](docs/guide/coordination.md) | Tickets, `ready`, leases, worktree audit, review findings, requirements, `check`, `rant`, `spend`, `insights` |
| [docs/specs/aira-board-protocol-v1.md](docs/specs/aira-board-protocol-v1.md) | SQLite schema, wire JSON, error codes, and 7 state machines for `aira msg` |
| [docs/specs/aira-intel-protocol-v1.md](docs/specs/aira-intel-protocol-v1.md) | Frozen Unix-socket NDJSON-RPC v1, plugin stdio contracts, and Mechanical Verifier spec |
| [docs/security-model.md](docs/security-model.md) | Why ownership checks between sessions of one user are accident guards, not security boundaries |
| `aira skill guide [<topic>]` | Built-in agent guide generated directly from the live dispatch tables (`about`, `confine`, `aitest`, `intel`, `board`, ...) |

## Requirements and Status

- **Platform:** Linux with cgroup v2 and a systemd user session (plus `--ci=direct` / `--ci=shim` / `--ci=auto` for systemd-less containers and CI).
- **Build tools:** Go (for `aira`); Rust / Cargo only if building the optional `aira-intel` companion.
- **Scope:** Working and in daily use for one user on one Linux box. Multi-machine and multi-user deployments are out of scope. Expect sharp edges.
