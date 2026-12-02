# AIRA Simplification, Robustness & Concurrent Workflow Efficiency — Swarm Execution Plan

**Date:** 2026-12-02  
**Base Commit (`HEAD`):** `19262a2e` (`AIRA-382..386`)  
**Target Integration Branch:** `refactor/aira-simplify-efficiency` (in a dedicated `workspace:"share"` integration worktree — **never** the dirty root checkout)  
**Primary Objectives:**
1. Keep AIRA as **one single static Go binary (`CGO_ENABLED=0`)** (`./cmd/aira`).
2. Make heavily concurrent multi-session agentic workflows (multiple `aira confine`, `pytest --aitest-workers=auto`, MCP, and coordination CLI sessions sharing one machine) dramatically faster and fairer.
3. Make the codebase **materially smaller, simpler, and more robust** — actively deleting dead, duplicated, and over-layered code so net LOC drops substantially.

---

## 1. Baseline Scorecard (`HEAD` `19262a2e`)

Measured directly against git `HEAD` (excluding the 12 uncommitted staged files on `feat/aira-test-telemetry` in the root checkout):

| Metric | Baseline (`HEAD` `19262a2e`) | Target |
|---|---:|---|
| Go non-test LOC (`cmd/` + `internal/`, 215 files) | **90,921** | Net **-4,000 to -8,000+ LOC** across Go + Python |
| Go test LOC (`cmd/` + `internal/`, 475 files) | **150,765** | Pruned alongside deleted dead subsystems; all active invariants covered |
| TUI non-test LOC (`cmd/aira/tui*.go`, 19 files) | **10,889** | **-1,500 to -3,000 LOC** via deduplication |
| Python `aitest` non-test LOC (`__init__.py`, `supervisor.py`, `worker.py`, `conftest.py`, 4 files) | **5,527** (`supervisor.py` = 4,155) | **< 2,200 LOC** total across decomposed modules |
| Python `aitest` test LOC (`test_*.py`, 21 files) | **10,862** | Updated cleanly for new modules + new throughput/crash tests |
| Stripped static release binary (`dist/aira-linux-amd64`, `-trimpath -ldflags "-s -w"`) | **16,097,464 B (15.35 MiB)** | Smaller single static binary |
| Unstripped `bin/aira` | **22,522,859 B (21.48 MiB)** | Smaller single static binary |

> **Rule for every worker:** Report `(+added / -deleted / net)` LOC in your final board message using `git diff --numstat` against the base commit. Do not layer new abstractions on top of obsolete ones — collapse and delete.

---

## 2. Non-Negotiable Constraints & Git Hygiene

1. **Single static binary (`CGO_ENABLED=0`)**: Everything compiles into `./cmd/aira` (`go build ./cmd/aira` and `CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags "-s -w"`). Do **not** split out `aira-ui`, `aira-setup`, or external daemon/helper binaries.
2. **Preserve staged `feat/aira-test-telemetry` work in `/home/mark/claude/aira` (CRITICAL)**:
   - The primary checkout `/home/mark/claude/aira` holds 12 staged uncommitted files in its index (`cmd/aira/confine_telemetry_cli_test.go`, `cmd/aira/confine_test.go`, `cmd/aira/main.go`, `cmd/aira/option_suggest.go`, `internal/core/core.go`, `internal/pylib/aitest/__init__.py`, `supervisor.py`, `test_telemetry.py`, `worker.py`, `internal/runner/confine.go`, `confine_telemetry.go`, `confine_telemetry_test.go`).
   - **Neither the coordinator nor any worker may discard, reset, unstage, commit, or edit inside `/home/mark/claude/aira` directly.**
   - Every Wave 1 worker and the Wave 2 integrator MUST run in `workspace:"share"` (each gets its own clean linked worktree branched from `HEAD`, containing this plan and none of the dirty root index).
   - Land the integrated result on branch `refactor/aira-simplify-efficiency` (pushed or left ready in the integration worktree/branch for the owner to inspect/merge/rebase alongside `feat/aira-test-telemetry`).
3. **Honesty & fail-closed contracts**:
   - Never fake a pass: preserve `pass` / `fail` / `unevaluated` tri-state semantics (`AIRA-5`).
   - Never fall open on cgroup containment: keep `memory.swap.max=0`, `memory.oom.group=1`, fail-closed admission, and `ScopeIntegrity` reporting.
   - No backwards-compatibility tax (`CLAUDE.md`): AIRA has no external compat obligation; delete obsolete migration ladders, vestigial protocol fallback chains, and dead stubs rather than maintaining them.
4. **Confinement & verification rule**:
   - Prefix heavy Go/pytest commands (`go test`, `make ci`, `pytest`) with `aira confine --` when running on the host.
   - Always capture exact exit codes and full test counts; never report truncated runs as passing.

---

## 3. Why Concurrent Sessions Are Slow & Complex Today (Measured Root Causes)

1. **Overlapping admission machinery & 35% RAM utilization**: Live measurements showed `sliceAnon` peaking at `23.7 GiB` (median `9.3–12.2 GiB`) against `38–51 GiB` booked, while `32.7%` of visible jobs waited `> 60s` (`p90 = 298s`). Four overlapping mechanisms (`pin-charge`, `slackBorrow`, `fastRAMFloor`/`fastCPUFloor`, `--resize`) plus Dynamic Guard G and a 5-minute HoL freeze accrued inside `admit.go` (4,238 LOC) + `small_lane.go` + `pin_charge.go` without fixing the core issue: `booking == memory.max` forces every job to reserve its transient spike for its entire lifetime.
2. **Multi-session scheduling pathologies in `internal/daemon/`**:
   - Fair-share (`admitOrderLocked`) excludes `isSubReservation()`, so an incumbent `aitest` session holding 30 workers looks like `activeJobs == 1`.
   - `fastRAMFloor` / `fastCPUFloor` permanently carve out up to `4 GiB` RAM + `4` CPU slots even when 0 fast jobs are queued, causing false `head` freezes.
   - `admitBypassBudget` freezes the slice for 5 minutes over RAM even when `head` is blocked solely on VRAM or CPU.
   - `vramAdmitAvailable` subtracts `vramOutstanding` from `nvidia-smi` `free` (which already excludes running jobs' VRAM), halving GPU concurrency.
   - `CodeAdmitTooLarge` rejects against `headroom(outstandingJobs + 1)` instead of empty-slice `headroom(1)`, terminally failing valid jobs/workers under concurrency; each COW `aitest` worker adds a `64 MiB` headroom tax; `admitMaxWaiters = 256` mixes granted leases and queued waiters.
   - `runEvaluator` polls 4x/sec whenever *any* lease is granted (even with 0 queued), runs `O(Q * W)` scans + cgroupfs reads + uncached `readShimCPUCores()` walks under `queue.mu`, and `oomsteer` locks `admitRegistryMu + queue.mu` 4x/sec on idle slices.
3. **`aitest` multi-session throughput & crash bugs (`supervisor.py`, 4,155 LOC)**:
   - Idle workers remain parked holding RAM/CPU during drain tails (`not self.queue` with running stragglers).
   - Oversized workers (`4.5 GiB / 8 CPU`) squat on tiny unannotated tests for up to 200 tests / 600s.
   - Each worker growth spawns 2 full 21 MiB Go subprocesses sequentially on the dispatch loop (and each live worker keeps a Go relay inside the parent scope), stalling for **5.0s** whenever a concurrent session wins the race between probe and claim.
   - Pool growth is capped at 1 worker/sec; fixture batching is OFF by default (`cap = 1`); `/proc/self/smaps_rollup` runs per test; `select.select()` crashes at FD >= 1024; `spawn_worker` leaks leases on `OSError`; unread `stderr` pipes can deadlock; transient daemon-restart `ECONNREFUSED` permanently disables containment.
4. **Launch, Store & Dispatch friction**:
   - `aira confine` boots the 21 MiB binary twice (`__confine-setup`), runs 3 `git rev-parse` forks (sleeping `75ms` outside git repos due to `gitValue` retries), probes daemon status redundantly, and holds its admission lease across post-exit teardown attestation + telemetry RPCs.
   - `state.db` (`MaxOpenConns(1)`, `synchronous=FULL`, `secure_delete=ON`) mixes coordination with high-churn confine telemetry, runs ~85+ DDL/PRAGMA probes on every `OpenDB`, performs O(N) full-file JSONL scans on every write, scans every `.aira/tickets/*.md` file inside `Store.Get` (and 8x per `aira board` refresh), appends `registry.jsonl` on cache hits (`ensureScope`), and holds `Server.mu` across `store.NewScope` disk I/O.
   - Dead code (`estimate_actual.go` + `admission_insight.go` reading nonexistent `runs.db` forces `aira insights` to return `UNEVALUATED` exit 3) and duplicated dispatch/option tables bloat `core`/`cmd/aira`.

---

## 4. Wave 1 — 6 Parallel Workstreams (`workspace:"share"`)

All 6 Wave 1 workers run in parallel in `workspace:"share"` with **strictly disjoint file ownership**. Any cross-stream protocol contract (notably `ws4 <-> ws5` for `worker-admit-broker`, and `ws2 <-> ws3 <-> ws4` for `confine.db` + booking-vs-cap) is posted on the swarm board first and agreed explicitly before coding.

### Workstream 1 (`ws1-deadcode-core-cli`): Dead Code, Core Dispatch, CLI Startup & MCP
- **Owned files:**
  - `internal/core/**`
  - `cmd/aira/**` (**excluding** `cmd/aira/tui*.go`)
  - `internal/app/project.go` (+ tests in `internal/app/`)
  - `internal/runner/estimate_actual.go` (+ `estimate_actual_test.go`)
  - `internal/store/admission_insight.go` (+ `admission_insight_test.go`)
  - `internal/store/insights.go` (only removing `admission-reserve-adequacy` from `insightRegistry`)
  - `internal/daemon/storeops.go` (+ `storeops_test.go` / relay tests)
- **Concrete changes:**
  1. **Delete dead `runs.db` gauge & `database/sql` edge**: Delete `internal/runner/estimate_actual.go` (+ test) and `internal/store/admission_insight.go` (+ test); remove `admission-reserve-adequacy` from `internal/store/insights.go`. Verify `internal/runner` no longer imports `database/sql` and `aira insights` no longer exits `3` (`UNEVALUATED`) on new projects.
  2. **Fix `RouteClient` misrouting & dead relay paths**: Move `reconcile` and `check` from `RouteClient` to `RouteDaemon` in `internal/core/routing.go`; delete dead `AddTestReport` and `AddComputeEvent` methods in `cmd/aira/write_relay_store.go` and dead `"add-command-event"` handling in `internal/daemon/storeops.go`.
  3. **Cache static verb metadata & collapse CLI registry duplication**: Cache `DispatchDescriptors()` and `RequiresGitContext()` once via `sync.Once` instead of allocating a full `core.New(nil)` 40-verb closure table per CLI/daemon call (`internal/core/routing.go`, `cmd/aira/main.go`). Derive `parseArgsAllowedOptions`, boolean flags, and `scope_dir` routing from single-source descriptors wherever possible, cutting boilerplate in `cmd/aira/main.go` and `internal/core/core.go`.
  4. **Fix `displayIDVerbs` bug**: Update `internal/core/display_id.go` (`"worktree-register"`, `"worktree-audit"` instead of `"worktree"`).
  5. **Fix `gitValue` non-git 75ms sleep & remove dead config fields**: In `internal/app/project.go`, do not retry/sleep on deterministic git exit-128 ("not a git repository"); inspect and prune dead `Config.Run` / `ProjectConfig.Commands` if no active config test requires preserving unknown fields (keep strict config error behavior intact).
  6. **Trim `aira confine` CLI startup latency**: Fast-path `__confine-setup` at the very top of `main()` before flag/dispatcher/init work; avoid running `app.Discover` (3 git forks) when `--owner` / session owner is already known or avoidable, and remove the redundant `daemon.Status` pre-flight probe before `runner.Confine` dials the socket.
  7. **Speed up MCP (`cmd/aira/mcp.go`, `mcp_project.go`)**: Cache `scopeForCWD` per CWD/config mtime so MCP calls don't fork 3 `git rev-parse` processes every time; avoid redundant double JSON encoding where MCP clients/tests allow, and handle slow read-only/status requests concurrently or cleanly without stalling unrelated quick calls if safe for protocol tests.

### Workstream 2 (`ws2-store-sqlite`): SQLite Split (`confine.db`), Schema Version, O(1) Store & Daemon Scope Locks
- **Owned files:**
  - `internal/store/**` (**excluding** `admission_insight.go` and `insights.go` registry entry owned by `ws1`)
  - `internal/daemon/server.go` (`ensureScope`, `storeForScope`, `confineDB` open/close/reaper wiring — coordinate with `ws3` on `server.go` lines!)
  - `internal/daemon/paths.go`
  - `internal/daemon/confine_runs.go`
  - `internal/daemon/store_*` / store-opening tests in `internal/daemon/`
- **Concrete changes:**
  1. **Decouple `confine.db` from `state.db`**: Move `confine_peak_history`, `confine_runs`, and `confine_session_tiers` into their own SQLite database `confine.db` (configured with `journal_mode=WAL`, `synchronous=NORMAL`, `secure_delete=OFF`), keeping `state.db` (`synchronous=FULL`, `secure_delete=ON`) strictly for project coordination. Define neutral types in `internal/store` (or `internal/domain`) so `internal/store` no longer imports `internal/runner`. Ensure admission reads never stall behind `Rebuild`/`Check` on `state.db`.
  2. **Add `PRAGMA user_version` fast path & prune dead migrations**: Replace the ~85+ per-open `CREATE IF NOT EXISTS` / `PRAGMA table_info` / `foreign_key_list` probes in `internal/store/store.go` with a versioned `user_version` check, deleting obsolete pre-v0.47 migration blocks (`gate_baselines`, `search_fts`, old M5/M9 column backfills) and vestigial `'run'`/`'gate'` CHECK references, while updating schema tests accordingly.
  3. **Unify confine telemetry & fix `confine --stats`**: Consolidate overlapping columns/queries between `confine_peak_history` and `confine_runs` (keep admission lookup single-query and fast); drop redundant indexes (`confine_runs_ended_at`, duplicate `confine_peak_history_at`, superseded `confine_peak_history_signature`). Rewrite `queryConfineRunsStatsConn` in `internal/store/confine_runs.go` to use SQL `GROUP BY` / `ORDER BY ... LIMIT` instead of loading up to 100k rows into Go RAM.
  4. **Eliminate full-directory `.aira/tickets/*.md` scans in `Store.Get`**: Separate lightweight single-ticket lookup (`Get` using indexed SQLite or single-file read for `claim`, `release`, `heartbeat`, `touch`, `set`, `mv`, `link`, `worktree-audit`) from full-graph `scanRelationSnapshotAt` so single-ticket verbs stop parsing every ticket file on disk.
  5. **Eliminate O(N) full-file JSONL scans on mutations**: Replace full-file decode from byte 0 in `appendEventIfMissingLocked` and `appendReceiptIfMissing` (`internal/store/store.go`) with O(1) tail/last-seq verification.
  6. **Fix `Server.ensureScope` & `Server.storeForScope`**: In `internal/daemon/server.go`, stop calling `view.Register(ctx)` (appending/fsyncing `registry.jsonl`) on cache hit, and release `s.mu` around blocking `store.NewScope` disk/SQLite I/O.
  7. **Collapse redundant `*_counter` helpers** (`rant_counter`, `test_report_counter`, `compute_event_counter`, `quota_snapshot_counter`) into a shared helper/table if clean.

### Workstream 3 (`ws3-daemon-scheduler`): Unified Booking-vs-Cap Admission, Fair-Share, OOM Steer & Lock-Free Hot Path
- **Owned files:**
  - `internal/daemon/admit.go`, `admit_diagnosis.go`, `admit_history_log.go`, `small_lane.go`, `pin_charge.go`, `confine_resize.go`, `sliceceiling.go`, `session_tiers.go`, `vram.go`, `oomsteer.go`, `worker_admit.go`, `confine_manage.go`, `confine_reaper.go`, `confine_front.go`, `confine_budget.go`, `confine_kill_queued.go`, `shim.go`, `redeclare_frame.go`, `protocol.go`, `scope.go` (+ `runVRAMSampler` waitgroup tracking in `internal/daemon/server.go` — coordinate exact lines with `ws2`).
- **Concrete changes:**
  1. **Unified booking-vs-cap + live-anon/ramp overcommit model** (replacing 4 overlapping mechanisms):
     - Collapse `pin-charge` (`pin_charge.go`), elastic `slackBorrow` + Dynamic Guard G (`small_lane.go`), permanent `fastRAMFloor`/`fastCPUFloor` carve-out (`admit.go`), and ad-hoc discount cross-terms into ONE clean admission model:
       - **Booking (`expected_working_set`)** vs. **Hard containment cap (`memory.max`)**: size booking from historical `p80` anon peak (or conservative fraction of unverified cap), while keeping `memory.max` at `max_anon * 1.25` (or operator `--memory-reserve` / `--memory-max`) so transient spikes don't OOM-kill jobs.
       - **Two-horizon ledger check**: admit when `max(live_slice_anon + ramp_bookings, alpha * total_bookings) <= effectiveMaximum - headroom` (where `ramp_bookings` covers leases within their initial ramp window, e.g. 20s, and `alpha` bounds total overcommit cleanly). Keep short-job fast priority ordering without locking idle RAM/CPU behind an empty fast lane.
       - **Anon-aware `oomsteer.go`**: switch `oomsteer` to read `memory.stat` (`anon + shmem + slab_unreclaimable`) instead of cache-inclusive `memory.current`, enable `enforce` by default when slice pressure approaches `MemoryHigh`, delete the stale S2a `children` fold (`oomsteer.go:476-497`), and short-circuit **before** locking `admitRegistryMu + queue.mu` when `!state.full && len(state.applied) == 0`.
  2. **Fix the 6 multi-session scheduling pathologies**:
     - **Worker-aware fair-share (`admitOrderLocked`)**: count `isSubReservation()` workers (and/or booked cores) in per-owner occupancy so incumbent `aitest` sessions cannot starve newcomer sessions.
     - **Resource-specific HoL protection (`admit.go`)**: a `head` blocked solely on VRAM only holds VRAM waiters (never CPU/RAM jobs); a `head` blocked solely on CPU does not hold `cpu=0` I/O jobs.
     - **Fix VRAM double-counting (`vram.go`)**: check `waiter.vram <= min(effBudget - outstanding, free - headroom)` (with short ramp buffer for newly granted GPU jobs) instead of subtracting `outstanding` from `nvidia-smi` `free`.
     - **Fix `CodeAdmitTooLarge` & 64 MiB worker headroom tax (`admit.go`)**: check terminal `CodeAdmitTooLarge` / `SliceFittedReserve` against empty-slice `headroom(1)` instead of `headroom(outstandingJobs + 1)`, and exempt COW worker sub-reservations from the `64 MiB` per-supervisor headroom multiplier.
     - **Decouple `admitMaxWaiters` & `admitSlots`**: enforce `admitMaxWaiters` on **queued** waiters rather than `granted + queued`, and release `admitSlots` upon grant in `admitConnection` (matching `workerAdmitConnection`).
     - **Fix ARDR bugs**: set `fastClass = fastNone` in `newEstablishedWaiter` (`admit.go`), add `vram` to `redeclare.Record` (`redeclare_frame.go` + `internal/redeclare/redeclare.go` — coordinate with `ws4` if `internal/redeclare` is shared!), and track `runVRAMSampler` in `Serve()` shutdown waitgroup.
  3. **Eliminate 4 Hz empty-queue polling, `O(Q * W)` scans & lock-held syscalls**:
     - Park `runEvaluator` ticker when `queuedCount == 0`; evaluate directly on `<-tick` without `q.signal()` double-bounce; kick the queue immediately when `sliceceiling`, `vram`, or `session_tiers` changes.
     - Move `readMemory(queue.path)` before `queue.mu.Lock()` in `evaluateAdmitQueue`; cache `readShimCPUCores()` once at startup; sort `admitOrderLocked` once per pass via `slices.SortFunc` with cached parsed `(owner, name)`; maintain fast occupancy incrementally.
     - Remove double-locking in `admitQueueForLocked`, double `memoryReader` reads in `confine-list`, synchronous `nvidia-smi` fork when `vramSnap` is fresh, and per-dir `activeConfines` allocations in `confine_reaper.go` (add `hasLiveLease`).

### Workstream 4 (`ws4-runner-confine`): Runner Execution, Lease Release Timing, Cold-Start Keys & Multiplexed Worker Broker
- **Owned files:**
  - `internal/runner/**` (**excluding** `estimate_actual.go` owned by `ws1`)
  - `internal/redeclare/**` (coordinate `vram` field addition with `ws3`)
- **Concrete changes:**
  1. **Release admission lease *before* post-exit telemetry RPCs** (`internal/runner/confine_linux.go`): release the daemon admission lease as soon as `cleanup()` kills/empties the scope, *before* `attestScopeTeardown` (up to 2s), `reportPeak`, and `reportConfineRun` (up to 500ms combined), cutting turnaround latency for queued peers.
  2. **Normalized cold-start signature fallback** (`internal/runner/resource_estimate.go`, `command_key.go`, `admission_linux.go`): send normalized command key (worktree paths / `env` prefixes stripped) alongside exact argv so fresh worktrees / flag variants inherit same-repo history instead of hitting 1 GiB cold-start OOMs.
  3. **Reduce per-job `/proc` polling overhead** (`internal/runner/scope_monitor_linux.go`): rely on `cgroup.events` inotify + coarser liveness interval (e.g. 500ms instead of 50ms / 20 Hz polling) + teardown attestation.
  4. **Prune stale compat ladders & duplicate helpers**: delete obsolete pre-proto-15 error-string re-ask branches in `internal/runner/admission_linux.go` (`545-567`), and collapse duplicated cgroup/env parsing helpers.
  5. **Implement multiplexed `worker-admit-broker` verb (inside the single `aira` binary)**:
     - Accepts NDJSON commands on `stdin` (`probe`, `claim`, `release`, `cancel`, `shutdown`) and emits NDJSON responses on `stdout`.
     - Reuses a single Go process + `leaseKeeper` ARDR reconnect machinery per `aitest` supervisor to hold `N` concurrent worker leases (releasing each immediately on `release` or broker EOF).
     - Publish the exact wire schema on the swarm board for `ws5-aitest` (keeping `worker-admit` CLI working or cleanly superseded).

### Workstream 5 (`ws5-aitest`): `aitest` Throughput, Crash Fixes & `supervisor.py` Decomposition
- **Owned files:**
  - `internal/pylib/aitest/**`
  - `internal/pylib/env.go`, `internal/pylib/extract.go` (+ `internal/pylib/*_test.go`)
- **Concrete changes:**
  1. **Multi-session throughput**:
     - Retire idle workers immediately whenever `len(idle) > len(queue)` (and immediately when `queue` empties during drain tails) instead of holding RAM/CPU until the slowest straggler finishes.
     - Downsize/retire oversized workers (`reservation > overhead` or `cpu > 1`) when remaining queued tests need `< 50%` of their RAM or fewer cores.
     - Batch-grow pools (`min(needed, floor(avail_ram/need), floor(avail_cpu/cpu))`) from one probe instead of 1 worker/sec.
     - Default `AIRA_AITEST_BATCH_MAX_TESTS = 8` (configurable; overridable to `1`), and sample `/proc/self/smaps_rollup` periodically or at worker retirement instead of after every unannotated test (`worker.py`).
     - Reap retiring workers asynchronously via `pidfd` on `selectors.DefaultSelector` instead of synchronous `10ms` `sleep` polling in `_reap_child`.
     - Replace per-worker `aira worker-admit` Go subprocesses with `ws4`'s single multiplexed `worker-admit-broker` process per supervisor (eliminating `2*N` Go execs, 150–400 MiB parent-scope relay RAM, and the 5-second lost-race freeze).
  2. **Crash & robustness fixes**:
     - Replace `select.select()` with `selectors.DefaultSelector` (fixes `FD_SETSIZE = 1024` crash).
     - Wrap post-acquire `pipe()`/`fork()` in `spawn_worker` in `try/except` cleanup so `EMFILE`/`EAGAIN` never leaks leases/FDs.
     - Close/redirect unused relay `stderr` (fixes 64 KiB pipe deadlock) and retry transient `ECONNREFUSED` briefly (3–5s) during empty-pool bootstrap before calling `_disable_daemon()`.
  3. **Decomposition & LOC cut**:
     - Split `supervisor.py` (4,155 LOC) into clean, small modules (`protocol.py`, `admit.py`, `queue.py`, `telemetry.py`, `supervisor.py`) targeting **< 2,200 total non-test Python LOC** (stripping the ~2,020 lines of inline historical prose, unifying `spawn_worker` + `_spawn_fallback_worker`, deduplicating the 3 raw-FD line readers, and consolidating the 4 overlapping telemetry paths so cgroup files are read once per retirement).

### Workstream 6 (`ws6-tui-trim`): TUI Refresh Storm Fix & Boilerplate Reduction
- **Owned files:**
  - `cmd/aira/tui*.go`
- **Concrete changes:**
  1. Fix `aira board` refresh storm (`cmd/aira/tui_data.go`): replace 7 per-status `list` RPCs (8 full disk scans per tick) with 1 unfiltered `list` grouped in memory + `ready` + `lease ls` + `confine-list`.
  2. Consolidate duplicated viewmodel/controller/dialog/table boilerplate across `cmd/aira/tui*.go` (10,889 non-test LOC -> target **-1,500 to -3,000 LOC**) while keeping `aira tui`, `aira board`, and `aira top` building inside the single binary and passing all TUI tests.

---

## 5. Wave 2 — Integration, Cross-Workstream Wiring & Verification

1. **Integration (`integrator`, `workspace:"share"`, branch `refactor/aira-simplify-efficiency`)**:
   - Merge Wave 1 branches in order: `ws2-store-sqlite` → `ws1-deadcode-core-cli` → `ws3-daemon-scheduler` → `ws4-runner-confine` → `ws5-aitest` → `ws6-tui-trim`.
   - Wire `ws4`/`ws5` `worker-admit-broker` schema + `ws2`/`ws3`/`ws4` `confine.db` and booking-vs-cap contract end-to-end.
   - Verify `cmd/aira` still compiles as **one single static Go binary** (`CGO_ENABLED=0`).
2. **Adversarial Review & Verification (`verifier` + `codex` MCP cross-lineage review if available)**:
   - Run `make fmt-check vet build` and `CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags "-s -w" -o /tmp/aira-verify ./cmd/aira`.
   - Run full Go suite (`aira confine -- go test ./...`), race detector on concurrency-critical packages (`aira confine -- go test -race ./internal/daemon/... ./internal/runner/... ./internal/store/... ./internal/core/...`), and Python `aitest` suite (`aira confine -- pytest internal/pylib/aitest/`).
   - Verify the root checkout `/home/mark/claude/aira` still has its 12 staged `feat/aira-test-telemetry` files completely untouched.
   - Measure final LOC delta vs. the Section 1 baseline (`Go non-test`, `Go test`, `TUI non-test`, `Python non-test`, `Python test`, stripped binary size) and post the **Before / After Scorecard** on the swarm board and in a final summary commit on `refactor/aira-simplify-efficiency`.
