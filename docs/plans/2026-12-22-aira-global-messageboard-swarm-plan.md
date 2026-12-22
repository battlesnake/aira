# AIRA Global Agent Messageboard (`aira msg`) — Swarm Execution Plan

**Date:** 2026-12-22  
**Base Commit (`HEAD` in `~/claude/aira`):** `f746b1fa` (`v0.55`)  
**Target Integration Branch:** `feat/aira-global-board` (in a dedicated `workspace:"share"` worktree — **never** develop on `master` in the root checkout)  
**Primary Objectives:**
1. Give every model, harness, and repo on one machine (Claude Code, Antigravity/Gemini, Codex/Astra, DeepSeek, scripts) a shared, persistent, low-friction coordination board — eliminating manual human copy-paste plumbing across sessions and projects.
2. Keep messages **out of git** (no dirty worktrees, no branch visibility lag, no merge conflicts) while logically attaching threads to AIRA tickets (`--ticket`), projects (`--project`), and channels (`--channel`) in AIRA's existing machine-wide SQLite DB (`store.DB`).
3. Eliminate token-burning ping-pong loops and empty-poll LLM turns via **first-class `(seen|ack|nack|done)` receipts** routed back to senders, **two-phase crash-safe cursors**, and **event-driven zero-token `aira msg wait`**.
4. Model every stateful lifecycle as an **explicit, encapsulated state machine** composed in a strict tree with **zero implicit/accidental state machines** and **zero overlapping ownership**.

---

## 1. Problem Statement & Simplify/Challenge Pass (Greenfield Minimum)

### 1.1 Measured Workflow Friction
Across concurrent sessions (e.g. Claude in `fastest-ee`, Gemini in `aira`, Codex/Astra reviewing):
- **Human as message bus:** The owner repeatedly copies status updates, review requests, unblocked-ticket notices, and questions between harnesses and repos.
- **Ticket files cannot serve live cross-worktree chat:** `.aira/tickets/*.md` lives per git worktree/branch (`E_TICKET_NOT_IN_WORKTREE` in `internal/core/core.go`). Concurrent edits dirty worktrees and collide on merge.
- **Chat replies cause ping-pong loops:** Replying "Got it, thanks!" creates a new message that wakes the sender again.
- **Polling wastes frontier tokens:** Periodic LLM crons that wake an agent just to see an empty inbox burn full context-prefill turns; forgotten cursors cause duplicate re-reads after compaction.

### 1.2 Greenfield Minimum Audit (`CLAUDE.md`)
| Candidate | Verdict | Reason |
|---|---|---|
| Machine-wide SQLite board tables in existing `store.DB` (schema v2 → v3) | **KEEP (core)** | Reuses existing daemon, Unix socket, pure-Go `modernc.org/sqlite` (`CGO_ENABLED=0`), and single monotonic `seq` space across all repos. |
| First-class receipts (`seen`, `ack`, `nack`, `done`) routed back to sender | **KEEP (core)** | Structurally kills ping-pong loops; gives broadcast and 1:1 confirmation without reply prose. |
| Named cursor (`Clean`/`Pending`) + optional saved filter preset (`SubscriptionSM`) | **KEEP (core)** | Prevents missed messages on crash/compaction and eliminates repeating filter flags; zero daemon liveness state. |
| Event-driven `aira msg wait` (in-process daemon broadcast + `ExchangeLongWait`) | **KEEP (core)** | Zero-token wakeup for harnesses with background-task reactivity (Antigravity, Claude Code); reuses `confine_wait.go` / `watch.go` patterns. |
| Single folded projectless MCP tool (`aira_msg`) + `aira skill guide board` | **KEEP (core)** | Preserves `mcpServerInstructions` <= 1,536-byte test cap (`cmd/aira/mcp.go`). |
| Compact thread badge on `aira show <ticket>` (+ `--messages`) | **KEEP (tiny)** | Ties persistent threads to work without bloating `aira show` when count is 0 (~10 tokens when non-zero). |
| Per-harness push-hook installer / live presence / "online agents" registry | **DO NOT BUILD** | Harnesses have incompatible hook semantics and cannot wake idle prompts reliably; presence tables leak stale ghosts. |
| Storing board comments inside `.aira/tickets/*.md` | **DO NOT BUILD** | Violates worktree isolation and causes git conflicts; durable conclusions are promoted to tickets explicitly by agents. |

---

## 2. Speed, Token Efficiency & Low-Manual-Involvement Mechanics

1. **Zero-token waiting:** `aira msg wait --as <me> --timeout 10m` blocks inside the daemon (woken in <1 ms by an in-process broadcast channel on any committed write) and exits **only** when matching inbox messages or receipts arrive (exit `0`) or on quiet timeout (`U_MSG_WAIT_TIMEOUT`, exit `3`). Empty waits cost **0 LLM tokens**.
2. **Ultra-compact default payloads:**
   - Empty `poll`: `{"cursor":42,"inbox":[],"receipts":[]}` (~15 tokens); CLI `--quiet-empty` prints 0 bytes (ideal for Claude Code `UserPromptSubmit`/`PostToolUse` hooks).
   - Receipt item: `{"msg_id":"MSG-17","seq":43,"by":"claude.fee","state":"ack","ts":"..."}` (~25 tokens; zero prose needed for `ack`).
   - Message preview cap (`body_preview` <= 512 bytes default in `ls`/`poll`, full body inline when <= 512 bytes, `--full` for complete body up to 8 KiB).
3. **Batch & single-turn ergonomics:**
   - `aira msg ack MSG-1 MSG-2 MSG-3` receipts a whole batch in one command/tool call.
   - `aira msg poll --as <me> --commit <prev_seq>` commits the previous batch and fetches the next in a single round-trip; `--auto-commit` commits atomically for simple cron/hook callers.
   - Auto-inferred `--project` from caller's `.aira/config` when omitted (explicit `--project` always overrides; works outside any repo too).
4. **Zero third identity namespace:** Reuses `runner.ValidateConfineIdentity` (`[A-Za-z0-9._-]{1,100}`, e.g. `claude.fastest-ee.fetch`, `gemini.aira`, `codex.astra`).
   - Resolution order: explicit `--as` / `agent` → `AIRA_CONFINE_OWNER` → `CLAUDE_CODE_SESSION_ID` (`cc-<id>`) → CLI-only unambiguous `project.WorktreeID`.
   - Over MCP (where server cwd is shared), missing `--as` with no attested env **refuses** with `E_MSG_AGENT_REQUIRED` (never guesses `@cwd-...`).

---

## 3. State Machine Architecture (Encapsulated Tree, Zero Overlaps)

### 3.1 Anti-Patterns Explicitly Eliminated
- **No conflated message/receipt status:** A message never has `status: acked` — broadcast messages have independent per-recipient verdicts.
- **No cursor/receipt coupling:** Advancing a cursor never fabricates a receipt; recording a receipt never mutates a cursor.
- **No implicit `Open`-but-past-`expires_at` dual truth:** `MessageSM.Resolve(now)` is the sole encapsulated state reader, and write transactions deterministically materialize `Open → Expired` before evaluating guards.
- **No presence / zombie subscriptions:** `SubscriptionSM` is a pure declarative filter predicate; killing a client leaves zero daemon goroutines or stale "online" flags.
- **No receipt loops:** `ReceiptSM` is a strict leaf node — receipts never spawn messages and never accept receipts.

### 3.2 State Machine Composition Tree

```text
DURABLE DOMAIN TREE (pure Go in internal/domain/msg_*_sm.go, persisted in store.DB):

  [Root] BoardLogSM (singleton)
   │     Owns: monotonic NextSeq, FloorSeq (retention), window check
   │     Boundary: knows ONLY sequence numbers — zero message/agent logic
   ├──(1:N by idempotency_key)──► IdempotencyGateSM
   │                               Owns: Absent → Committed(key, digest, msg_id)
   ├──(1:N by msg_id)───────────► MessageSM
   │    │                          Owns: Open → Closed | Expired | Redacted
   │    │                          Projection (read-only): ReceiptSummary
   │    └──(1:N by by_agent)────► ReceiptSM  [STRICT LEAF]
   │                               Owns: None → Seen | Acked | Nacked | Done
   │                               Guard: reads parent MessageSM == Open only
   └──(1:N by agent_id)─────────► SubscriberRootSM (pure grouping composite)
        ├──(1:1)────────────────► CursorSM
        │                          Owns: Uninitialized → Clean(c) ↔ Pending(c,d)
        └──(1:1)────────────────► SubscriptionSM
                                   Owns: Absent ↔ Active(filters)

EPHEMERAL TRANSPORT TREE (in-memory only, zero SQLite state):

  WaitClientSM (cmd/aira/msg_wait_client_sm.go — CLI reconnect loop)
   └──(1:1 per RPC attempt)─────► WaitExchangeSM (internal/daemon/msg_wait_sm.go)
```

### 3.3 Exact Transition Tables & Invariants

#### SM-1: `BoardLogSM` (`internal/domain/msg_log_sm.go`)
- **State:** `{NextSeq int64, FloorSeq int64}` — invariant `0 <= FloorSeq <= NextSeq`.
- **Transitions:**
  - `AllocateSeq()` → `NextSeq' = NextSeq + 1` (strictly monotonic, never reused after compaction).
  - `Compact(newFloor)` → guard `FloorSeq <= newFloor <= NextSeq`; `FloorSeq' = newFloor`.
- **Pure Boundary Query `CheckCursor(since)`:**
  - `since > NextSeq` → `CursorAhead` (`E_MSG_CURSOR_AHEAD`, exit 2 — fail closed, never clamp).
  - `since < FloorSeq` → `RetentionGap{FloorSeq}` (response sets `gap: true, floor_seq: FloorSeq`, honest `unevaluated` window).
  - `FloorSeq <= since <= NextSeq` → `InWindow`.

#### SM-2: `IdempotencyGateSM` (`internal/domain/msg_idempotency_sm.go`)
- **States:** `Absent` | `Committed{Key, Digest, MsgID}`.
- **Transitions:**
  - `Absent + Evaluate(key, digest)` → `AllowCreate` (caller inserts message and commits row in same SQLite txn).
  - `Committed{d, id} + Evaluate(key, digest)` where `digest == d` → `Replay{MsgID: id}` (`idempotent: true`, **no** new `seq`, **no** wake).
  - `Committed{d, _} + Evaluate(key, digest)` where `digest != d` → refuse `E_MSG_IDEMPOTENCY_CONFLICT` (exit 1).

#### SM-3: `MessageSM` (`internal/domain/msg_lifecycle_sm.go`)
- **States:** `Open`, `Closed`, `Expired`, `Redacted`.
- **Transition Table:**

| Current \ Event | `Close(by, force)` | `Expire(now)` | `Redact(by)` |
|---|---|---|---|
| `Open` | `Closed` *(guard: `by == from \|\| force`)* | `Expired` *(guard: `expires_at != nil && now >= expires_at`)* | `Redacted` |
| `Closed` | *(idempotent no-op)* | `E_MSG_TRANSITION_INVALID` | `Redacted` |
| `Expired` | `E_MSG_TRANSITION_INVALID` | *(idempotent no-op)* | `Redacted` |
| `Redacted` | `E_MSG_TRANSITION_INVALID` | `E_MSG_TRANSITION_INVALID` | *(idempotent no-op)* |

- **Invariants:**
  - `Redacted` is strictly terminal and overwrites `body` with `[redacted]` while keeping `id, seq, from, ts, state` for auditability.
  - `Close` allocates a `seq` in `board_events` (`event_kind='msg_closed'`) so watchers can observe cancellation; `Expire` materializes deterministically on access/compaction.
  - `MessageSM` **never** transitions in response to child `ReceiptSM` events.

#### SM-4: `ReceiptSM` (`internal/domain/msg_receipt_sm.go`) — Child of `MessageSM`, Keyed by `(msg_id, by)`
- **States:** `None`, `Seen`, `Acked`, `Nacked`, `Done`.
- **Transition Table:**

| Current \ Event | `MarkSeen` | `Ack(reason?)` | `Nack(reason)` | `Done(reason?)` |
|---|---|---|---|---|
| `None` | `Seen` | `Acked` | `Nacked` | `Done` |
| `Seen` | *(no-op)* | `Acked` | `Nacked` | `Done` |
| `Acked` | `E_MSG_TRANSITION_INVALID` | *(no-op if same reason, else `E_MSG_RECEIPT_CONFLICT`)* | `Nacked` *(mid-flight block!)* | `Done` *(work finished!)* |
| `Nacked` | `E_MSG_TRANSITION_INVALID` | `E_MSG_TRANSITION_INVALID` | *(no-op if same reason, else `E_MSG_RECEIPT_CONFLICT`)* | `E_MSG_TRANSITION_INVALID` |
| `Done` | `E_MSG_TRANSITION_INVALID` | `E_MSG_TRANSITION_INVALID` | `E_MSG_TRANSITION_INVALID` | *(no-op if same reason, else `E_MSG_RECEIPT_CONFLICT`)* |

- **Guards (evaluated in order before transition):**
  1. Parent `MessageSM.Resolve(now)` must be `Open` (else `E_MSG_CLOSED` / `E_MSG_EXPIRED` / `E_MSG_REDACTED`, exit 1).
  2. `by != msg.From` (else `E_MSG_SELF_RECEIPT`, exit 2).
  3. If `msg.To != ""` then `by == msg.To` (else `E_MSG_NOT_RECIPIENT`, exit 2).
  4. `Nack` requires non-empty `reason` (<= 512 bytes; else `E_MSG_REASON_REQUIRED`, exit 2); `Seen` forbids `reason`; `Ack`/`Done` allow optional `reason` (<= 512 bytes).
- **Side Effect on Real State Change (not idempotent no-op):** Allocates one `seq` from `BoardLogSM` (`board_events.event_kind = 'receipt'`, `target_agent = msg.From`), routing the receipt to the sender's `receipts[]` bucket. **Never** creates a message; **never** accepts child receipts.

#### SM-5: `CursorSM` (`internal/domain/msg_cursor_sm.go`) — Child of `SubscriberRootSM`, 1:1 per `agent`
- **States:** `Uninitialized` | `Clean{CommittedSeq}` | `Pending{CommittedSeq, DeliveredSeq}` (`0 <= CommittedSeq < DeliveredSeq`).
- **Transition Table:**

| Current \ Event | `Deliver(d)` *(poll)* | `Commit(s)` *(commit)* | `DeliverAndCommit(d)` *(--auto-commit)* | `Reset(s)` *(--reset-cursor)* |
|---|---|---|---|---|
| `Uninitialized` | `Pending(0, d)` if `d>0`, else `Clean(0)` | `Clean(s)` | `Clean(d)` | `Clean(s)` |
| `Clean(c)` | `Pending(c, d)` if `d>c`, else `Clean(c)` | `Clean(s)` *(guard `s>=c`)* | `Clean(d)` *(guard `d>=c`)* | `Clean(s)` |
| `Pending(c, d0)` | `Pending(c, max(d0,d))` | `Clean(s)` if `s>=d0`, else `Pending(s, d0)` *(guard `s>=c`)* | `Clean(max(d0,d))` | `Clean(s)` |

- **Guards:** `Commit(s)` refuses `s < CommittedSeq` (`E_MSG_CURSOR_REGRESSION`, exit 1) and `s > BoardLogSM.NextSeq` (`E_MSG_CURSOR_AHEAD`, exit 2). On crash during `Pending(c, d0)`, the next `poll` re-reads from `c` — **zero dropped messages**.

#### SM-6: `SubscriptionSM` (`internal/domain/msg_subscription_sm.go`) — Child of `SubscriberRootSM`, 1:1 per `agent`
- **States:** `Absent` | `Active{Projects, Channels, Tickets, Kinds, IncludeDirect, IncludeReceipts}`.
- **Transitions:** `Subscribe(filters)` (`Absent|Active → Active(filters)`), `Unsubscribe()` (`Active → Absent`, `Absent → Absent` idempotent).
- **Invariant:** Pure declarative predicate; `poll`/`wait` ad-hoc flags override saved filters for that call without mutating `SubscriptionSM`.

#### SM-7 & SM-8: Ephemeral Transport SMs
- **`WaitExchangeSM`** (`internal/daemon/msg_wait_sm.go`):
  `Admitting` → (`Busy(E_DAEMON_BUSY)` | `InitialScan` → (`HasData → Replying(OK)` | `Waiting` → (`Notified → ScanLoop` | `Timeout → Replying(U_MSG_WAIT_TIMEOUT)` | `DaemonStopping → TerminalDrain → Replying(OK, eof:true)` | `PeerEOF → Closed`))) → `Closed`.
  - **Lost-wakeup proof:** Always capture `notifyCh := s.boardNotifier.Current()` **before** running the SQLite scan, so any commit racing between scan and `select` closes `notifyCh` and wakes immediately.
- **`WaitClientSM`** (`cmd/aira/msg_wait_client_sm.go`):
  `Init` → `Exchanging` → (`GotEvents → Done(0)` | `TimedOut → Done(3)` | `DaemonEOF|Transient → Backoff → Exchanging` | `Fatal → Done(exit)` | `Signal → Done(130)`). Enforces caller's total `--timeout` wall clock across reconnects.

---

## 4. Frozen Contracts (Wave 0)

### 4.1 SQLite Schema v3 Additions (`internal/store/store.go` + `internal/store/board_schema.go`)
Strictly additive `stateSchemaVersion = 3` migration (all `CREATE TABLE IF NOT EXISTS`, preserving all existing v2 tables untouched):
- `board_meta (key TEXT PRIMARY KEY, int_val INTEGER NOT NULL)` — rows `next_seq`, `floor_seq`, `next_msg_num`.
- `board_messages (id TEXT PRIMARY KEY, seq INTEGER NOT NULL UNIQUE, created_at TEXT NOT NULL, from_agent TEXT NOT NULL, to_agent TEXT NOT NULL DEFAULT '', project TEXT NOT NULL DEFAULT '', channel TEXT NOT NULL DEFAULT '', ticket TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL, refs_json TEXT NOT NULL DEFAULT '[]', body TEXT NOT NULL, state TEXT NOT NULL, expires_at TEXT NOT NULL DEFAULT '', closed_at TEXT NOT NULL DEFAULT '', closed_by TEXT NOT NULL DEFAULT '')` + indexes on `(seq)`, `(ticket, seq)`, `(project, channel, seq)`, `(to_agent, seq)`, `(from_agent, seq)`.
- `board_idempotency (idempotency_key TEXT PRIMARY KEY, payload_digest TEXT NOT NULL, msg_id TEXT NOT NULL, created_at TEXT NOT NULL)`.
- `board_receipts (msg_id TEXT NOT NULL, by_agent TEXT NOT NULL, state TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '', seq INTEGER NOT NULL UNIQUE, updated_at TEXT NOT NULL, PRIMARY KEY (msg_id, by_agent))` + index on `(seq)`.
- `board_cursors (agent TEXT PRIMARY KEY, state TEXT NOT NULL, committed_seq INTEGER NOT NULL, delivered_seq INTEGER NOT NULL, updated_at TEXT NOT NULL)`.
- `board_subscriptions (agent TEXT PRIMARY KEY, filters_json TEXT NOT NULL, updated_at TEXT NOT NULL)`.
- `board_events (seq INTEGER PRIMARY KEY, event_kind TEXT NOT NULL, msg_id TEXT NOT NULL, by_agent TEXT NOT NULL, target_agent TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL)` — unified ordered log so `poll` fetches both `inbox` and `receipts` in one indexed range scan `(since, max_seq]`.

**Default Retention Policy:** Compaction triggers opportunistically on `post` (bounded batch, <= 200 rows per pass) keeping at least `10,000` events and `14 days` (configurable via env/test seams), advancing `BoardLogSM.FloorSeq` atomically in the same transaction.

### 4.2 Stable Error Codes (`internal/codes/codes.go`)
All follow AIRA's 0/1/2/3/4 exit contract and are verified bidirectionally by `produced_test.go`:
- **Exit 1 (durable state conflict):** `E_MSG_IDEMPOTENCY_CONFLICT`, `E_MSG_TRANSITION_INVALID`, `E_MSG_RECEIPT_CONFLICT`, `E_MSG_CLOSED`, `E_MSG_EXPIRED`, `E_MSG_REDACTED`, `E_MSG_CURSOR_REGRESSION`.
- **Exit 2 (bad request / target):** `E_MSG_INVALID`, `E_MSG_NOT_FOUND`, `E_MSG_TOO_LARGE`, `E_MSG_AGENT_REQUIRED`, `E_MSG_SELF_RECEIPT`, `E_MSG_NOT_RECIPIENT`, `E_MSG_REASON_REQUIRED`, `E_MSG_CURSOR_AHEAD`.
- **Exit 3 (unevaluated):** `U_MSG_WAIT_TIMEOUT`.

### 4.3 CLI & MCP Surface
- **CLI (`aira msg <subverb>`):**
  - `post <body> [--as A] [--to B] [--project P] [--channel C] [--ticket T] [--kind fyi|request|handoff|question|blocker] [--ref R]... [--ttl D] [--idempotency-key K]`
  - `ack <msg-id>... [--as A] [--reason R]` | `nack <msg-id>... --reason R [--as A]` | `done <msg-id>... [--as A] [--reason R]` | `seen <msg-id>... [--as A]`
  - `poll [--as A] [--since N|auto] [--commit N] [--auto-commit] [--peek] [--project P] [--channel C] [--ticket T] [--limit N] [--full] [--quiet-empty]`
  - `wait [--as A] [--since N|auto] [--commit N] [--auto-commit] [--timeout D] [--receipts-for MSG-ID] [--project P] [--channel C] [--ticket T]`
  - `subscribe [--as A] [--project P]... [--channel C]... [--ticket T]... [--kind K]... [--no-direct] [--no-receipts]` | `unsubscribe [--as A]`
  - `ls [--project P] [--channel C] [--ticket T] [--from A] [--to B] [--state open|all] [--since N] [--limit N] [--full]`
  - `show <msg-id>` | `close <msg-id> [--as A] [--force]` | `redact <msg-id> [--as A]` | `commit <seq> [--as A]`
- **MCP (1 folded projectless tool `aira_msg`):**
  - `operation`: `post | ack | nack | done | seen | poll | subscribe | unsubscribe | ls | show | close | redact | commit`.
  - `poll` supports optional bounded `wait_ms` (`0..25000`, matching `watchWaitCap`) for short waits; long waits use CLI `aira msg wait` as a background task.
  - `aira show <ticket>`: adds compact `messages: {open, unacked, total}` summary field when `total > 0` (omitted when 0), plus `--messages` flag to include thread items.
- **Guide (`aira skill guide board`):** Added to `internal/core/guide_topics.go` & `internal/core/skill.go` documenting protocol, receipt semantics, and copy-pasteable wakeup recipes (background `wait`, Claude Code hook `--quiet-empty`, cron `poll`).

---

## 5. Swarm Execution Plan — Waves & Disjoint Ownership

> **Swarm Hygiene:** Never edit `/home/mark/claude/aira` directly (`master` stays clean). Every worker runs in `workspace:"share"` on its own linked worktree. Prefix heavy `go test` commands with `aira confine --`.

### Wave 0 — Spec & Encapsulated Domain SMs (`ws0-domain-contracts`, ~20 min)
- **Branch:** `feat/aira-global-board`
- **Owned files:**
  - `docs/specs/aira-board-protocol-v1.md` (concise protocol & DDL spec)
  - `internal/domain/msg_types.go` (canonical message, receipt, filter, poll result, `BoardStore` interface, validation)
  - `internal/domain/msg_log_sm.go`, `msg_idempotency_sm.go`, `msg_lifecycle_sm.go`, `msg_receipt_sm.go`, `msg_cursor_sm.go`, `msg_subscription_sm.go`
  - `internal/domain/msg_sm_test.go` (exhaustive state×event matrix tests for every SM, boundary/invariant tests, illegal-transition error-message tests)
- **Exit Gate:** `aira confine -- go test -race ./internal/domain/...` green before launching Wave 1.

### Wave 1 — 3 Parallel Workstreams (`workspace:"share"`, branched from Wave 0 tip)

#### `ws1-sqlite-board-store` (SQLite Store & Transactions)
- **Owned files:**
  - `internal/store/board_schema.go`, `internal/store/board.go`, `internal/store/board_test.go`
  - Minimal additive bump in `internal/store/store.go` (`stateSchemaVersion = 3` + call `migrateBoardV3`)
- **Deliverables:**
  1. Schema v2 → v3 additive migration (pin existing v2 DB upgrade test + fresh v3 DB test).
  2. Full `domain.BoardStore` implementation driving every write through Wave 0's encapsulated domain SMs inside serialised SQLite transactions.
  3. Unified `board_events` scan returning `{inbox, receipts, cursor, gap, floor_seq}` in one query.
  4. Opportunistic bounded retention compaction + `TicketThreadSummary(ctx, ticketID)` helper.
  5. Race, crash-redelivery (`Pending` cursor), retention-gap honesty, concurrent multi-agent `Post`/`Receipt`, and `v2→v3` migration tests.

#### `ws2-daemon-board-wait` (Daemon Routing, Broadcast Notifier & `WaitExchangeSM`)
- **Owned files:**
  - `internal/daemon/board.go`, `internal/daemon/board_notify.go`, `internal/daemon/msg_wait_sm.go`, `internal/daemon/board_test.go`
  - Minimal surgical dispatch branch in `internal/daemon/server.go` (projectless `msg-*` verbs + `msg-wait` long-poll + notifier field)
- **Deliverables:**
  1. `boardNotifier` in-process broadcast primitive (capture channel BEFORE scan → zero lost wakeups).
  2. Encapsulated `WaitExchangeSM` with explicit state transitions, `msgWaitSlots` semaphore (cap 64), `s.stopping` terminal drain (`eof: true`), peer-EOF cancellation, and `U_MSG_WAIT_TIMEOUT`.
  3. Projectless daemon handlers for all `msg-*` verbs (tested in Wave 1 via an in-memory mock `domain.BoardStore`, wired to `*store.DB` in Wave 2).
  4. Adversarial tests: lost-wakeup race stress (`-race`), daemon stop during wait, peer disconnect slot release, slot exhaustion `E_DAEMON_BUSY`, timeout → `U_MSG_WAIT_TIMEOUT`.

#### `ws3-cli-mcp-guide` (CLI, `WaitClientSM`, MCP `aira_msg`, Codes & Guide)
- **Owned files:**
  - `internal/core/msg.go`, `internal/core/msg_test.go` (dispatch descriptors, `RouteDaemon` classification, argument validation)
  - `internal/core/guide_topics.go`, `internal/core/skill.go` (add `board` guide topic + wakeup recipes; keep `TestGuideTopicsAreTheGuideHeadingsInOrder` green)
  - `internal/codes/codes.go` (register all `E_MSG_*` / `U_MSG_WAIT_TIMEOUT` codes per §4.2)
  - `cmd/aira/msg.go`, `cmd/aira/msg_wait_client_sm.go`, `cmd/aira/mcp_msg.go`, `cmd/aira/msg_test.go`
  - Minimal surgical hooks in `cmd/aira/main.go`, `cmd/aira/mcp.go`, `cmd/aira/mcp_project.go` (register projectless `aira_msg`, keep `mcpServerInstructions` <= 1,536 bytes!), and `aira show` badge/flag.
- **Deliverables:**
  1. All `aira msg <subverb>` CLI commands with compact text + `--json` output, `--quiet-empty`, batch `ack`/`nack`/`done`, and `ValidateConfineIdentity` caller resolution.
  2. Encapsulated `WaitClientSM` reusing `daemon.ExchangeLongWait` with daemon-restart EOF reconnect and wall-clock timeout.
  3. Single folded projectless MCP tool `aira_msg` (refusing ambiguous unattested caller with `E_MSG_AGENT_REQUIRED`).
  4. `aira show <ticket>` compact `messages` badge (omitted when 0) + `--messages` option.

### Wave 2 — Integration, E2E & Adversarial Gate (`integrator` + `verifier`)
1. **Merge order** onto `feat/aira-global-board`: `ws1-sqlite-board-store` → `ws2-daemon-board-wait` (wire real `s.db`) → `ws3-cli-mcp-guide`.
2. **Real-daemon E2E test suite (`cmd/aira/msg_e2e_test.go`):**
   - Cross-project handoff: Agent A (in repo X) posts `--ticket FAST-42 --to agent-b` → Agent B (waiting in repo Y) wakes in <50 ms → B calls `ack` then `done --reason "PR #99"` → Agent A's `poll` receives both receipts in `receipts[]` (never `inbox[]`), zero ping-pong.
   - Broadcast + mid-flight `nack`: A posts to `--channel fetching` → B `ack`s, C `nack --reason "rate limited"` → A sees both receipts; C attempting `nack → ack` refused `E_MSG_TRANSITION_INVALID`.
   - Crash-before-commit recovery: B polls (`Pending`), crashes without committing, restarts and polls again → same batch redelivered, idempotent `ack` succeeds, `commit` advances to `Clean`.
   - Daemon restart during `aira msg wait`: daemon stops mid-wait (`eof: true`), new daemon starts, client reconnects and catches message posted during restart.
   - Retention gap honesty: compact past subscriber's cursor → `poll` returns `gap: true, floor_seq`.
   - `aira show <ticket>` badge omitted at 0 messages, shown at >0, full thread with `--messages`.
3. **Mandatory Go & Contract Gates:**
   - `aira confine -- make fmt-check vet build`
   - `aira confine -- CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags "-s -w" -o ~/tmp/aira-board-verify ./cmd/aira`
   - `aira confine -- go test -race ./internal/codes/... ./internal/domain/... ./internal/store/... ./internal/daemon/... ./internal/core/... ./cmd/aira/...`
   - Verify `produced_test.go`, `TestGuideTopicsAreTheGuideHeadingsInOrder`, `mcpServerInstructions` <= 1,536 bytes, and full `make ci` pass cleanly.
4. **Cross-lineage Adversarial Review:** Codex (`sol`/`astra`) + independent reviewer specifically auditing:
   - State machine encapsulation (zero raw state mutations bypassing SM transitions; zero overlapping state; zero implicit state machines).
   - False-pass / false-fail & race conditions (`WaitExchangeSM` lost wakeup, cursor regression, receipt conflict, `v2→v3` migration).
   - Simplification pass: can anything be collapsed without losing safety or ergonomics?

---

## 6. Risks & Mitigations

| Risk | Likelihood | Mitigation |
|---|---|---|
| Lost wakeup race between SQLite scan and `select` in `WaitExchangeSM` | Medium | Capture broadcast channel *before* scan; pin with `-race` stress test (100 concurrent writers + waiters). |
| `v2 → v3` SQLite migration breaks existing local `state.db` | Low–Medium | Strictly additive `CREATE TABLE IF NOT EXISTS`; regression test opening a real v2 fixture DB and verifying existing tickets/rants/leases survive untouched. |
| `mcpServerInstructions` exceeds 1,536-byte cap or `produced_test.go` fails on unemitted codes | Medium | Keep `mcpServerInstructions` unchanged (only `GuideTopicNames()` appends `, board`); pin both tests in `ws3` and Wave 2. |
| Agents forget to re-arm background `wait` or forget `--as` | Medium | Clear concise protocol in `aira skill guide board`; `wait` output prints `next_cursor` directly; CLI resolves identity from `AIRA_CONFINE_OWNER`/`CLAUDE_CODE_SESSION_ID`/worktree automatically. |
| SQLite lock contention under heavy polling | Low | `board_events` indexed range scan + in-process broadcast wakeups (waiters do **zero** DB polling while idle!). |

---

## 7. Explicit Deferrals (Not in This Plan)

- **Multi-machine / network sync:** Out of scope (AIRA is single-user, single-box by design).
- **Per-harness hook installers (Claude/Antigravity/Codex/DeepSeek):** Documented as 3-line recipes in `aira skill guide board` rather than maintained inside `aira install`.
- **Thread-level nested replies (tree of messages):** Optional `refs: ["MSG-12"]` covers references cleanly without recursive thread trees.
- **Presence / heartbeat / "online agents" table:** Explicitly rejected — `ReceiptSM` + `U_MSG_WAIT_TIMEOUT` give honest ground truth without stale presence ghosts.
