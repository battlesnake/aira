# Unified `aira confine` Telemetry, Anon-Aware Sizing, Elastic Fast Cushion, and CPU Shaping

**Date:** 2026-11-28  
**Tickets:** `AIRA-383` (v0.49), `AIRA-384` (v0.50), `AIRA-385` (v0.50), `AIRA-386` (v0.51)  
**Prerequisite:** `AIRA-382` (retires `aira gate`, `aira run`, `aira time`, `commands`, and `whale-run`; moves `NormaliseCommandKey` to `internal/runner`).  
**Status:** Plan-fixed after Fable + Sol adversarial plan-gate review (all P1-1..P1-14 & P2-1..P2-3 findings incorporated).

---

## 1. Premise & Measurements (`state.db` Audit, 2026-11-28)

Live measurements from `/home/mark/.local/state/aira/state.db` (`341 MB`, 10 projects):

1. **Page-cache ratchet & 3× booking inflation (`AIRA-318`):** `confine_peak_history` holds `725,529` rows across `399,073` signatures (`86.2%` singletons). Because `readCgroupUsage` feeds `memory.peak` (which includes reclaimable file cache) into `EstimateMemoryReserve` and `AIRA-314`'s `own.MaxCleanPeak` floor (`1.15×`), `1,996` clean (`oom=0`) runs that touched their cap ratcheted reserves upward by `+15%` per run. Live slice snapshot showed `24.3 GiB` booked against `8.3 GiB` actual anonymous RAM (`~3×` over-booking).
2. **Cross-repo signature collisions (`AIRA-321`):** Generic invocations (`pytest`, `./runall.sh`, `cargo test`) share one `(kind, signature)` bucket across unrelated repositories despite `confine-report` already sending `RepoIdentity(cwd)`.
3. **Shell-task telemetry blind spots:** `confine_peak_history` omits non-zero non-OOM exits (`AIRA-264`), timeouts, signals, escaped scopes (`AIRA-225` is checked *after* `reportPeak` at `confine_linux.go:1538-1569`), `ci-shim` runs, queue rejections, and session/ticket attribution.
4. **Small/short job waits & multi-job session monopolisation:** `small_lane.go` (`AIRA-350`) withholds zero floor against main-walk saturation (`admit.go:2751` lets large jobs book 100% of `effectiveMaximum`), has no duration bound (a 25-minute `512 MiB` job counts as "small"), excludes all `--delegate-ram` (`aitest-parent`) runs, and orders within each session tier by raw arrival FIFO (`admit.go:485-508`).
5. **Uniform `cpu = 1` fiction & `ci-shim` gaps:** Every confined job books `cpu = 1` (`admission_linux.go:455`) whether it is a zero-CPU `codex exec` relay or a 16-core `cargo build`, child build tools spawn host-wide thread pools (`NumCPU`), and `ci-shim` (`shim.go:126`, `confine_shim_linux.go:66`) ignores container cgroup `cpu.max` quotas and refuses `--timeout`.

### Challenge & Plan-Gate Simplifications Adopted
1. **Single estimator query on `confine_peak_history`; `confine_runs` is 100% write-behind observability:** Adding `anon_peak INTEGER` and `cpu_us INTEGER` to `confine_peak_history` lets one 20-row indexed lookup in `admitConnection` resolve RAM (Slice 3) + `p80_wall_ms` (Slice 4) + `p80_avg_cores` (Slice 5). `confine_runs` is never read on the admission hot path and cannot lose estimator baselines during noisy shell loops.
2. **No automatic `memory.high` on swap-disabled scopes (`AIRA-35`):** `worker_scope_convergence_linux_test.go:21-80` proved empirically that with `memory.swap.max = 0`, percentage `memory.high` livelocks or stalls anonymous leaks for minutes in kernel reclaim throttling. Sampling `anon_peak` solves `AIRA-318` cleanly without default `memory.high`.
3. **Drop foreground `--capture`, `maxConcurrentIOJobs`, and `PR_SET_CHILD_SUBREAPER`:** Callers already have shell `| tee` and `--detach` (avoiding `ConfineDetachDir` bloat and `--status` pollution); `cpu = 0` jobs are already bounded by `admitGlobalMax` + RAM + supervisor headroom (whereas `maxConcurrentIOJobs` would promote the 33rd I/O job to `head` and freeze compute jobs machine-wide); and `PR_SET_CHILD_SUBREAPER` is process-wide across OS threads (`t.Parallel()` unsafe), whereas `-pgid` + `ConfineDeadlineFiredKillUnconfirmed` matches `AIRA-138` cleanly.

---

## 2. Slice 2 (`AIRA-383`): `confine_runs` Ledger, `anon_peak`, Attribution Flags & `--stats`

### 2.1 Live `anon_peak` Sampling & `AIRA-225` Teardown Ordering (`internal/runner/`)
- **Cgroup v2 exit physics (`P1-1`):** `memory.stat` (`anon`) drops to `0` during `exit_mm()` *before* `wait4()` returns, whereas `memory.peak` stays latched. Therefore:
  - Spawn a lightweight `memory.stat` sampler on an open fd with fast initial backoff (`5ms → 20ms → 100ms → 250ms` steady state) stopped before `scope.Remove()`. Compute non-reclaimable usage `anon + shmem + slab_unreclaimable` via `parseCgroupKeyValues` (`usage_linux.go:231`) and track high-water mark `maxAnonBytes` (ignoring post-exit `0` readings).
  - Sub-5ms fallback: if `maxAnonBytes == 0` at teardown, fall back to `min(*usage.MemoryPeak, *status.MaxRSSBytes)` **only** when `!monitorSummary.HadDescendants` (single-process run; respects `C10`); otherwise leave `AnonPeakBytes = nil` (`SQL NULL`, **never `0`**).
  - Also expose `CPUUserUsec *int64` and `CPUSystemUsec *int64` from `cpu.stat` (`user_usec`, `system_usec`).
- **Escape-before-report fix (`AIRA-225`, `confine_linux.go:1538-1578`):** Move `close(monitorStop)`, `attestScopeTeardown`, `classifyLaunchScopeIntegrity`, `classifyConfineTermination`, and `applyConfineRusage` **above** `reportPeak`. Require `result.Status.ScopeIntegrity == ScopeIntact` inside `shouldRecordConfinePeak` so `ScopeMigrated` / `ScopeDescendantEscaped` scopes never write to `confine_peak_history`.

### 2.2 Dedicated `"confine-run"` Wire Verb & `confine_runs` Table (`P1-3`, `P1-4`)
- **Separate `"confine-run"` RPC (`internal/daemon/confine_runs.go`, `deps.reportRun`):** Keep `"confine-report"` strictly for `confine_peak_history` (`shimUnitDeps()` keeps `reportPeak` untouched; `deps.reportRun` defaults to nil/no-op in unit fakes). Client (`Confine` and `confineShim`) sends `"confine-run"` once at exit when `scopeID != ""` (250ms best-effort timeout) for enforced runs, `ci-shim` runs (`containment = 'advisory'`), and `ran=no` queue exits (`containment = 'none'`). Never read `.blocked` / `.laneWait` outside `admitSliceSnapshotFor` (`small_lane_guard_test.go`).
- **Schema (`ensureSchema` in `internal/store/store.go`):** Machine-wide table using `repo TEXT NOT NULL DEFAULT 'none'` (**no `project_id` column**, satisfying `TestEveryProjectTableCascadesToProjects`), upserted via `INSERT OR REPLACE INTO confine_runs`:
  - `scope_id TEXT PRIMARY KEY`, `parent_scope_id TEXT NOT NULL DEFAULT ''`, `owner TEXT NOT NULL DEFAULT ''`, `repo TEXT NOT NULL DEFAULT 'none'`, `worktree_id TEXT NOT NULL DEFAULT ''`, `ticket_id TEXT NOT NULL DEFAULT ''`, `phase TEXT NOT NULL DEFAULT ''`, `label TEXT NOT NULL DEFAULT ''`, `command_key TEXT NOT NULL DEFAULT ''`, `argv_preview TEXT NOT NULL DEFAULT ''`.
  - `enqueued_at_ms INTEGER NOT NULL`, `started_at_ms INTEGER NOT NULL DEFAULT 0`, `ended_at_ms INTEGER NOT NULL`, `wait_ms INTEGER NOT NULL DEFAULT 0`, `wall_ms INTEGER NOT NULL DEFAULT 0`, `admit_outcome TEXT NOT NULL`, `wait_reason TEXT NOT NULL DEFAULT ''`.
  - `containment TEXT NOT NULL`, `scope_integrity TEXT NOT NULL DEFAULT ''`, `exit_code INTEGER NOT NULL`, `oom_killed INTEGER NOT NULL DEFAULT 0`, `timed_out INTEGER NOT NULL DEFAULT 0`, `terminated_by TEXT NOT NULL DEFAULT ''`, `booked_bytes INTEGER NOT NULL DEFAULT 0`, `cap_bytes INTEGER NOT NULL DEFAULT 0`, `cpu_reserved INTEGER NOT NULL DEFAULT 0`, `reserve_basis TEXT NOT NULL DEFAULT ''`, `anon_peak_bytes INTEGER`, `cgroup_peak_bytes INTEGER`, `cpu_user_us INTEGER`, `cpu_sys_us INTEGER`, `rusage_maxrss_bytes INTEGER`.
  - Indexes: `(ended_at_ms DESC)`, `(repo, command_key, ended_at_ms DESC)`, `(owner, ended_at_ms DESC)`.
- **Retention (`P1-3`):** Call `s.db.PruneConfineTables(ctx, now)` **once per reaper tick directly on `s.db`** in `(*Server).runReaper` (`server.go:738`, outside the per-project loop so it runs once in both normal and `ci-shim` modes): prune `confine_runs` older than `14 days` or beyond newest `100,000` rows.

### 2.3 Attribution Flags, `--quiet`, `--stats`, and `command-latency` (`P1-2`, `P2-2`, `P2-3`)
- **Launch flags (`option_suggest.go`, `main.go`):**
  - `--label <s>` (recorded in `confine_runs.label` only; since AIRA-447 it never feeds `NormaliseCommandKey`, which keys admission history from the command line alone), `--ticket <ID>`, `--phase <P>` (fallback to `AIRA_TICKET` / `AIRA_PHASE` env; if still empty, daemon `"confine-run"` resolves `ticket_id` post-run when `(repo, worktree_id)` has unambiguously 1 row in `worktree_bindings`, adding zero launch latency).
  - `--quiet`: suppresses clean stderr wait/status trailers (`exit == 0 && !OOMKilled && Timeout != fired && CPUTimeout != fired && ScopeIntegrity == ScopeIntact`); **never** suppresses `ran=no` launch refusals, non-zero exits, OOM/deadline/signal advisories, loud `AIRA-225` scope-escape diagnostics, or `--summary-file`.
- **Query verb `aira confine --stats` (`confine-stats`):** Supports `--repo` / `--all`, `--session`, `--command`, `--ticket`, `--since`, `--by command|session|outcome|slowest|wasted|oom|failed`, `--limit`, text + `--json` (registered in `confineManagementFlags`, `confineHelpVerbs`, `parseArgsAllowedOptions`, `optionBaseArgvs`, and `RouteDaemon`).
- **Re-point `insights` `command-latency` (`P1-2`):** Query `s.db` directly (`s.owner == nil` safe in daemon scopes). Derive 16-hex `repo` from `s.projectID[:16]` **only** when `len(s.projectID) == 64` lowercase hex (otherwise hash `s.commonDir` if non-empty, else return `unevaluatedGauge`).

---

## 3. Slice 3 (`AIRA-384`): Anon-Aware RAM Sizing, Repo Keying & `aitest` Auto-Sizing

### 3.1 Schema & Wire Keying by `(kind, COALESCE(repo,''), signature)` (`AIRA-321`, `P1-6`)
- Add nullable `anon_peak INTEGER` and `cpu_us INTEGER` to `confine_peak_history` via `ensureColumnAdded` (`BEGIN IMMEDIATE` + `tableHasColumn` re-check per `migration_guard_test.go`).
- Create expression index `confine_peak_history_subject_repo ON confine_peak_history(kind, COALESCE(repo, ''), signature, at DESC)`.
- Pass `"repo": RepoIdentity(request.Cwd)` in `AcquireAdmission` (`admission_linux.go:445`) to `admitRequest.repo` (`""` when omitted by unit tests/legacy callers, matching `NULL`/`""` rows via `COALESCE(repo, '') = ?`).
- `RecordConfinePeak` retains newest 20 rows per `(kind, COALESCE(repo, ''), signature)`, and `PruneConfineTables` deletes `confine_peak_history` rows with `at < cutoffRFC3339` (`30 days`, fixed-width UTC `2006-01-02T15:04:05Z`). Also scope `ResourceBudgetSubjects` / `ClassifyResourceBudget` by `repo` when present (`AIRA-321`).

### 3.2 Estimator Physics: Anon-Peak + Per-Row `cap:` Clamp (`AIRA-318`, `P1-6`)
- **Backward-compatible per-row effective clean demand:** For each clean (`oom = 0`) row in the 20-row window:
  - If `anon_peak != nil && *anon_peak > 0`: `rowEst = max(growPct(*anon_peak, 120), 64 MiB)` (`f=120`); if `ResourceBudgetFamily(budget_basis) == ResourceBudgetFamilyCap && budget > 0 && *anon_peak <= budget*80/100 && rowEst > budget`, clamp `rowEst = budget`.
  - If `anon_peak == nil`: `rowEst = GrowByEstimatorMargin(peak_rss)` (`1.15×`, `f=115`, preserving exact byte parity with `TestOwnPeakFloorTable` and `TestConfineEstimatorAndOOMEscalationClamp`!); if `ResourceBudgetFamily(budget_basis) == ResourceBudgetFamilyCap && budget > 0 && peak_rss >= budget*90/100 && rowEst > budget`, clamp `rowEst = budget` (closing `AIRA-318` even on legacy/fallback rows!).
- Both `EstimateMemoryReserve` (`n >= 3`) and `AIRA-314`'s `own` floor (`n >= 1`) take `MAX(rowEst)` across clean rows, so page-cache fill to `cap:` **never** ratchets reserves upward.

### 3.3 `aitest` Unannotated Worker Auto-Sizing & 2× OOM Retry (`P1-7`)
- **Live worker anon sampling:** In `internal/pylib/aitest/worker.py`, sample `_private_memory_bytes()` (`/proc/self/smaps_rollup` `Private_Clean + Private_Dirty`) after each *unannotated* test and return `unannotated_anon_peak` in the worker result payload; `supervisor.py` reports the suite's max unannotated worker anon peak via `confine-report --kind pytest-worker --signature <rootdir> --anon-peak <bytes>` (without CLI filter args in the key so `-k` runs share the rootdir baseline).
- **Zero-latency injection before `collect()`:** When `request.DelegateRAM` is true, `AcquireAdmission` receives `learned_worker_overhead_bytes` (`clamp(1.25 * max_clean_anon_peak, 256 MiB, 2 GiB)` when `pytest-worker` history exists for `(repo, cwd)`) and passes `AIRA_AITEST_LEARNED_OVERHEAD_BYTES` via `AppendAitestChildEnvironment`. `Supervisor.__init__` (`_resolve_worker_overhead_bytes`) reads it *before* `collect()` whenever `AIRA_AITEST_WORKER_OVERHEAD_BYTES` is unset.
- **Pre-retire 2× OOM retry:** In `_handle_worker_exit` (`supervisor.py:3711`), read `was_oom = bool(scope and _scope_oom_group_killed(scope))` and `failed_cap` **before** `self._retire_worker(pid, state)` (`rmdir`), then replace `self.reservation_need = {**self.reservation_need, nodeid: max(2 * failed_cap, self._worker_overhead_bytes)}` (new dict object so `_ReadyQueue` invalidates its cached reference) before `self.requeue_once(nodeid)`.

---

## 4. Slice 4 (`AIRA-385`): Elastic Fast Cushion & Per-Session Fair-Share

### 4.1 Config Seam & Fast-Job Classification (`P1-8`)
- **Unit-test safe default (`P1-8`):** Keep `NewServer(Paths{})` and `&Server{}` zero-value `smallLaneCap = 0` (`s.smallLaneOn() == false`). Change `smallLaneConfigFromEnv()` (and `runner.SmallLaneInstallDefault`) so unset `AIRA_DAEMON_SMALL_LANE` (`""`) defaults to `4 GiB` (`jobMax = 1 GiB`), while `"off"` sets `0`. Both the fast pre-pass and the standing floor run **only** when `s.smallLaneOn()` is true.
- **Duration-bounded eligibility & 60s aging:**
  - `laneKindOf` allows short `aitest-parent` jobs (only excluding empty signatures).
  - Queued eligibility requires `ledgerCharge() <= smallLaneJobMax`, `cpu <= 2`, `vram == 0`, `!exclusive`, `!isSubReservation()`, and either `provenShort` (`timeoutMS in 1..60_000` **or** `historyTotal >= 1 && p80WallMS <= 60_000`) or `provisionalShort` (`historyTotal == 0 && timeoutMS == 0`).
  - `smallLease(waiter, jobMax, now)` counts a granted job-level lease as fast occupancy only while `elapsedMilliseconds(waiter.grantedAt, now) <= 60_000` (`runEvaluator` already polls every `250ms` while `len(q.waiters) != 0`, `admit.go:2548`).

### 4.2 Unclaimed Standing Floor + Bounded Elastic Slack Expansion (`P1-9`, `P1-10`)
- **Unclaimed Standing Floor (no double-subtraction, no sub-reservation/head deadlock):**
  - `fastRAMFloor = min(s.smallLaneCap, effectiveMaximum/8)` (`4 GiB` on `>= 32 GiB` slices); `fastCPUFloor = min(4, s.cpuCeiling()/4)`.
  - `unclaimedFastRAM = subtractFloor(fastRAMFloor, fastOccupancy.booked)` and `unclaimedFastCPU = subtractFloor(fastCPUFloor, fastOccupancy.cpu)`.
  - Non-fast job-level waiters in the main walk check fit against `effectiveMaximum - unclaimedFastRAM` and `cpuCeiling - unclaimedFastCPU`, **exempting**:
    1. All sub-reservations (`waiter.isSubReservation()`), and
    2. The first ungated job-level waiter when **non-fast occupancy is zero** (`queue.outstanding == fastOccupancy.booked && queue.cpuOutstanding == fastOccupancy.cpu`) and it needs part of `unclaimedFastRAM`/`unclaimedFastCPU` to fit `effectiveMaximum`/`cpuCeiling`.
- **Bounded Elastic Expansion into `physicalFree` (`P1-10`):**
  - Compute `discountSpent = subtractFloor(queue.pinnedTotal, queue.outstanding)` (from `rederiveLedgerLocked` so `AIRA-324` pin discounts are never double-spent and no un-allowlisted `.reserve` reads are added, keeping `TestPinChargeReserveReadsAreAllowListed` green!).
  - `unclaimedPhysical = subtractFloor(physicalFree, discountSpent)` and `safetyFloor = max(8 GiB, effectiveMaximum/5)`.
  - `slackBorrow = min(12 GiB, subtractFloor(unclaimedPhysical, safetyFloor) / 2)` (`0` in `ci-shim` mode).
  - `provisionalShort` jobs face standard `admitFitLocked` (`slackBorrow = 0`, cap `s.smallLaneCap`).
  - `provenShort` jobs may use `fastCap = addClamp(s.smallLaneCap, slackBorrow)` and `admitFitWithSlackLocked(..., slackBorrow)` where **total ledger overcommit** is bounded by `queue.outstanding + waiter.ledgerCharge() <= effectiveMaximum - headroom + slackBorrow` AND full pin `<= unclaimedPhysical - safetyFloor` (preventing 60s aging wave compounding!).
  - **Dynamic Guard `G`:** While a reference head waiter `ref` would still not fit even if `fastOccupancy` were `0` (`nonFastBooked + ref.ledgerCharge() > effectiveMaximum - headroom`), `provenShort` jobs may expand up to `fastCap`; once `ref` waits **solely** on fast occupancy, Guard `G` engages and `slackBorrow` drops to `0` so fast jobs drain within seconds and `ref` launches.

### 4.3 Attested Per-Session Fair-Share Ordering (`admitOrderLocked`, `P1-11`)
- Extract `fairShareOwner(w)` **exclusively** via attested `runner.ParseConfineScopeID(w.scopeID)` (`""` when `!ok` or `w.scopeID == ""`, **never** unattested `w.owner`, preserving `AIRA-381 I6`).
- Exempt `w.isSubReservation()` (`worker-admit` workers keep `round = 0` ahead of new job-level launches in their bucket so admitted `--delegate-ram` suites finish promptly).
- Within each of the 6 `(session_tier, job_priority)` buckets, count `activeJobs[owner]` over `admitGranted && accounted && !isSubReservation()` leases with `owner != ""`. Order job-level waiters in the bucket by `(round, firstOwnerSeq, waiter.seq)` where `round = activeJobs[owner] + k` for `owner != ""` (`k` = 0-indexed queued count for `owner` in this bucket) and `round = 0, firstOwnerSeq = waiter.seq` for unattested `owner == ""` (keeping all unowned legacy queue-order tests byte-identical, and updating `session_tiers_test.go` `T1`/`T3` to the fair-share oracle).

---

## 5. Slice 5 (`AIRA-386`): CPU Slot Reality, Env Shaping & `ci-shim` Hardening

1. **`--cpus N`, `"cpu_pinned"`, `newLeaseKeeper`, and `resolveAdmitCPU` (`P1-14`):**
   - Add `--cpus <0..N>` and `--no-cpu-env` on `aira confine`. Send `"cpu": N` and `"cpu_pinned": true` when `--cpus` was explicitly passed (with old-daemon re-ask fallback in `admission_linux.go`).
   - Pass `uint32(grant.CPU)` (from `AdmitResponse.Cpu`) into `newLeaseKeeper` (`lease_keeper_linux.go:99`) so post-restart `re-declare` preserves `cpu = 0` and `cpu = N`.
   - When `!request.cpuPinned`, `resolveAdmitCPU` uses the single `confine_peak_history` stats lookup: if `SampleCount >= 3 && p80WallMS >= 5000 && p80AvgCores < 0.10`, return `cpu = 0` (`cpu:io-wait`); else if `SampleCount >= 3`, return `clamp(round(p80AvgCores), 1, cpuCores)`; else `1`. Check `request.cpu > s.cpuCeiling()` *after* `resolveAdmitCPU`.
2. **Marker-Aware Parallelism Env Shaping (`internal/runner/env.go`, `P1-14`):**
   - Skip automatic CPU env shaping when `--no-cpu-env` is passed or when `request.DelegateRAM && !request.CPUSet` (so `pytest --aitest-workers=auto` workers are not throttled to the parent's `cpu=1`).
   - Otherwise `AppendConfineCPUEnvironment(env, max(1, grantedCPU))` sets `GOMAXPROCS`, `CARGO_BUILD_JOBS`, `RAYON_NUM_THREADS`, `CMAKE_BUILD_PARALLEL_LEVEL`, and `NUMEXPR_MAX_THREADS` for any key that is either unset **or** listed in an inherited `AIRA_CONFINE_CPU_ENV_SHAPED` marker (updating the marker to the keys AIRA shaped), so nested `aira confine --cpus 8` overrides outer AIRA-shaped `1` while genuine user-set env vars are never touched.
3. **`ci-shim` Container CPU Cores & `-pgid` `--timeout` (`P1-12`, `P2-1`):**
   - `readShimCPUCores()` in `internal/daemon/shim.go`: walk ancestor cgroup `cpu.max` files from the container's cgroup path to root taking min finite `max(1, ceil(quota/period))` (with cgroup v1 `cpu.cfs_quota_us` fallback), combined via `min` with `unix.SchedGetaffinity` count and `runtime.NumCPU()`, returning physical container **cores** `C` to `s.cpuCoreCounter()` (which `s.cpuCeiling()` multiplies by `cpuSlotsPerCore`).
   - Support `--timeout` in `confine_shim_linux.go` (continuing to refuse `--cpu-timeout` with `E_CONFINE_ARGUMENT_INVALID`): arm `time.NewTimer(request.Timeout)` after child start, deliver `SIGTERM` → `shimTeardownGrace` (`2s`) → `SIGKILL` to `-pgid` (`command.signal`), pass through child `exitCode` (`AIRA-138`), and record `TimeoutBudget = request.Timeout`, `Timeout = ConfineDeadlineFiredKillUnconfirmed`, `TerminatedBy = "deadline:wall"`.
