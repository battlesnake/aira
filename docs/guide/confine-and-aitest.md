# Resource Confinement & `aitest`

> Back to [README.md](../../README.md) · Related: [Code Intelligence](code-intel.md) · [Global Messageboard](messageboard.md)

`aira confine` is AIRA's machine-wide resource referee. It runs memory-heavy commands inside kernel-enforced cgroup v2 scopes under a shared `aira.slice` so concurrent builds, datasets, and test suites cannot OOM-kill your desktop or each other. It works in any directory with no `aira init`.

## Contents

- [Basic Usage and Resource Flags](#basic-usage-and-resource-flags)
- [What Waits in the Queue](#what-waits-in-the-queue)
- [Detached Jobs, Logs, and Event-Driven Waits](#detached-jobs-logs-and-event-driven-waits)
- [Monitoring, Stopping, and Tuning Live Jobs](#monitoring-stopping-and-tuning-live-jobs)
- [Running `pytest` Suites with `aitest`](#running-pytest-suites-with-aitest)
- [Reading Outcomes Honestly](#reading-outcomes-honestly)
- [What Can Kill a Process for Memory](#what-can-kill-a-process-for-memory)
- [Containers, Benchmarks, and Deploys](#containers-benchmarks-and-deploys)
- [Resizing the Slice](#resizing-the-slice)
- [CI and Systemd-Less Hosts](#ci-and-systemd-less-hosts)

---

## Basic Usage and Resource Flags

Wrap the outermost heavy command once (nested `aira confine` calls open a separate admission request on the same slice):

```sh
aira confine -- make test
aira confine --name build-ui --memory-reserve 4G -- npm run build
```

Every confined scope runs with:
- **`memory.oom.group=1`** — a runaway group-kills its own scope rather than taking down neighbours.
- **`memory.swap.max=0`** — a memory cap is a real bound, not a threshold the job quietly pages past.
- **Deprioritised scheduling** — nice/ionice/`oom_score_adj`, plus `cpu.weight` aging (`100 -> 10` over 30 minutes) so long jobs yield CPU to newer ones.
- **Admission gating** — RAM (learned from the command's own peak-RSS history; with fewer than 3 runs, from other command lines of the same program in this repository, and the same subcommand for tools such as `make`, `go` and `git`: `make test` runs count for `make -j8 test`; else a 1 GiB default prior), CPU slots (`R × NumCPU`, configured once at install via `aira install --cpu-slots-per-core=R`, default `R=2`), and optional `--vram`.
- **CPU slots follow measured use** — a job whose history (at least 3 runs, 80th percentile of 5 s or more) shows under 0.10 cores starts on 0 CPU slots, and a job older than 3 minutes that used under 0.05 cores for 2 minutes drops to 0. Either books again (1 slot for the first, its earlier slots for the second) once a 30-second reading of its scope shows 0.25 cores or more. A `--service` or `--cpus 0` job stays at 0, except after a daemon restart, which does not know why a job was at 0.

### Naming sessions vs. tasks

- **Session owner** (`AIRA_CONFINE_OWNER=<name>` or `--owner <name>`): attributes jobs to your session in `aira top` and controls ownership checks for `--kill`/`--front`/`--resize`. Set it inline on a launch command (`AIRA_CONFINE_OWNER=backend make test`) so nested calls inherit it; avoid putting `export AIRA_CONFINE_OWNER=...` in a shared `~/.bashrc`. When unset, AIRA uses your agent session, from the harness's session variable (`cc-`, `agy-`, `codex-` or `oc-<id>`, the same identity the [message board](messageboard.md) uses), else the git worktree, else an inferred `@cwd-...` label (inferred owners never grant kill permission without `--steal`).
- **Task name** (`--name <label>`): identifies a specific job so you can target it by name in `--wait`, `--status`, `--kill`, and `confine-log`.

### Key launch flags

| Flag | Purpose |
|---|---|
| `--name N` | Per-job label (shown in `aira top` and `--list`; usable as a selector) |
| `--owner ID` | Explicit session owner override |
| `--label L` | Tag stored with the run: it appears in the JSON run rows of `--stats --by slowest\|wasted\|oom\|failed` (not in the terminal table) and selects a recently finished run for `--wait`. It never keys run history, so it changes no reserve, CPU slot, lane or overbook decision |
| `--memory-reserve S` | Pin RAM reservation (e.g. `512M`, `4G`). Omit by default so AIRA estimates from history |
| `--memory-max S` / `--memory-high S` | Explicit scope hard/soft cap (`--memory-max` also up-charges the admission reserve to `S`) |
| `--cpus N` | Declare CPU slots needed (admission accounting only; does not pin CPUs) |
| `--vram S` | Gate admission against GPU VRAM budget |
| `--timeout D` | Wall-clock deadline starting once admitted (excludes queue wait) |
| `--cpu-timeout D` | Cumulative subtree CPU-time deadline (`user+sys`), ideal on contended boxes |
| `--retry-on-oom` | Auto-retry once if attempt 1 is OOM-killed under an auto-estimated cap (`cap-source=auto:daemon-reserve`) |
| `--priority high\|normal` | Queue order within your session's tier (`highest` to `lowest`, set by the owner; a waiting job moves up one tier every 20 minutes). For short automated hooks/Makefiles; never for long builds/suites |
| `--delegate-ram` | Reserve only the parent scope's footprint and wire `aitest` per-worker sibling scopes |
| `--exclusive` | Drain the slice and run alone (fail-closed; ideal for benchmarks) |
| `--service` | Long-lived background service (0 CPU slots unless `--cpus` is set; opt into coexistence via `--exclusive --allow-services`) |
| `--require-admission` | Refuse launch (`E_CONFINE_UNAVAILABLE`) if admission is `unevaluated` rather than running ungoverned |
| `--summary-file PATH` | Append one schema-1 JSON outcome line per job for CI consumers (optional `--summary-tree-hash H`) |

---

## What Waits in the Queue

Admission (a wait for RAM, CPU slots or VRAM) applies to jobs, not to aira's own commands.

| Command | Waits for admission? | Can it block? |
|---|---|---|
| `aira confine -- <cmd>` | yes | until admitted, then until the job ends. With `--detach` the job waits, not your command |
| `aira drain wait` | yes | until the slice is empty, then for as long as it holds it |
| `aira confine-reserve`, `aira worker-admit`, `aira worker-admit-broker` | yes | helpers that test runners such as `aitest` call for each test or worker |
| `aira intel impact --op diff_diagnostics` | yes, its checkers do | up to 5 minutes; a checker not admitted in time is `unevaluated: queued` |
| other `aira intel` calls, and the same calls through MCP | no | reads up to 15 s; `sync` and `embed` up to 5 minutes |
| `aira confine --wait`, `aira confine-log --follow`, `aira msg wait`, `aira watch` | no | yes, on purpose: until what they watch for happens (MCP `aira_msg` `poll` with `wait_ms`: at most 25 s) |
| `aira git push` | no | while it runs, bounded by `git.op_timeout_seconds` (default 120 s). It runs the repository's pre-push hook, and a hook that calls `aira confine` waits for admission |
| tickets, message board, `aira confine --list`, `--status`, `--kill` | no | no; while the daemon restarts, a call can take a few seconds longer |
| every other aira command | no | only for its own work, such as the network in `aira git fetch` |

---

## Detached Jobs, Logs, and Event-Driven Waits

Use `--detach` for long runs (gates, corpus runs, sims) so the supervisor runs session-independently and captures stdout/stderr to durable files. It is the default for an agent session whose harness does not report the end of a long command: start detached, follow the log, then take the exit status from `--wait`. If the harness cuts the wait off, the job keeps running; repeat the wait.

```sh
aira confine --detach --name ci-gate -- make ci
aira confine-log ci-gate --follow   # returns when the job ends
aira confine --wait ci-gate         # exits with the job's status
```

`--detach` exits `0` once the supervisor launches — **not** when the job finishes. Use AIRA's event-driven waiter and log reader instead of polling `pgrep` (polling `pgrep -f` routinely matches its own shell loop and deadlocks):

```sh
# Block event-driven on scope exit; on non-zero exit, --diagnose runs aira-intel failure clustering
aira confine --wait ci-gate --timeout 30m --diagnose

# Point-in-time status (starting | admitting | running | finished | outcome-unknown)
aira confine --status ci-gate

# Read captured output by job handle (defaults to stdout; stderr is separate)
aira confine-log ci-gate --tail 100
aira confine-log ci-gate --stream err --grep FAIL
aira confine-log ci-gate --follow
```

`aira confine --wait` exits with the **job's own status**, as a foreground `aira confine -- <cmd>` does, so `aira confine --wait ci-gate && git merge ...` stops on a failed gate. `--status` and `confine-log` (with or without `--follow`) are reads: their exit status reports the query, never the job.

| `--wait` exit status | Meaning |
|---|---|
| the job's exit code | established: `0` passed, anything else failed |
| `3` | no exit code established (outcome unknown, cancelled or refused before the command ran), or `--timeout` expired with the job still going |
| `2` | bad arguments, no such job, or an ambiguous selector |
| `4` | the daemon could not be reached, or stopped during the wait |

A job can itself exit with `2`, `3` or `4`; read the printed `exit=` (JSON: `exit_code`, absent when not established) to tell them apart.

If a detached job needs stdin (default is `/dev/null`), launch with `--detach --stdin-connect` and feed bytes with `aira confine-input <selector>` (send EOF with `aira confine-input <selector> --close`).

---

## Monitoring, Stopping, and Tuning Live Jobs

- **Live TUI:** `aira top` shows slice RAM/CPU bars, running scopes, greyed queued jobs with the exact blocking gate (`ram`, `cpu slots`, `vram`, `behind head`, `exclusive`, `lane full`, `kept back`), and interactive hotkeys (`K` twice to kill, `f` to push to front, `e` to lower reserve, `t` to set session tier). Queued jobs are numbered `q1`, `q2`, ... in queue order.
  - **Sort:** `<` and `>` move the sort one column left or right; at the first or last column the same key reverses the direction. The marked header (`SLOT ▲`) is the current one. A click on a header sorts by it, a second click reverses. A job with no value in that column comes last either way.
  - **Filter:** `/`, some text, Enter. It matches what the row shows: name, PID, session, tier, repository, command and directory. The footer counts `3 of 10 shown`; Esc clears it.
  - **EST** (next to AGE) is the job's typical total, on the same clock as AGE: the time it queued plus what past runs of this command in this repository took. `~8m` when those agree within a factor of 2, else a range such as `3-16m`; `>25m` when the job has outlasted nine past runs in ten; `?` with fewer than 5 runs to go by, or outside a git repository. On a queued job, `+~8m` is the run time once it starts. It says nothing about a run that fails early or is killed. `i` shows what it is based on.
  - **`2` opens the Tiers view:** every session with a tier, a job now, or a job in the last 24 hours, with its name, harness and repositories. `+` / `-` move the highlighted session one tier, `m` puts it back to medium, `u` undoes the last move, Enter shows only its jobs.
  - **`3` (or `S`) opens the Alloc view:** RAM, CPU slots and VRAM held now by each repository and session. `g` swaps the grouping, `b` picks the resource the bar shows, `L` switches the bars to a log scale, Enter shows the group's jobs. The solid part of a bar is in use. VRAM is what jobs declared: nothing records use per job.
  - **`4` opens the Stats view:** utilisation, queue depth, waits and how jobs ended, over the last hour (`h`), day (`d`) or week (`w`). A figure this machine never stored reads `not recorded`.
  - **Session names** come from tmux. When tmux cannot be asked, a line at the top says why, and each session shows its last recorded name, dimmed.
  - **Mouse:** click a row, a key hint, a view name or a column header; double-click is Enter; drag a session to another tier (releasing elsewhere, Esc or 3 seconds without moving cancels). `M` switches the mouse off; while it is on, Shift-drag selects text. In tmux it needs `set -g mouse on`.
- **Inspect running & queued jobs:**
  ```sh
  aira confine --list
  aira confine --list --json
  ```
- **Stop a running job or cancel a queued one** (ownership-checked; prefer this over `kill`/`pkill`/`killall`, and never stop `aira.slice`):
  ```sh
  aira confine --kill ci-gate              # accepts <name|supervisor-pid|scope-id>
  aira confine --kill ci-gate --steal      # override foreign or inferred @cwd ownership
  ```
  Over MCP, `aira_confine_kill` exposes the same ownership-checked kill.
- **Queue control & live resize:**
  ```sh
  aira confine --front <selector>                            # operator tool: push queued job to front
  aira confine --resize <selector> --memory-reserve 2G       # lower running job's ledger reserve (never below live RSS)
  aira confine-session-tier <session-owner> highest|high|medium|low|lowest   # owner-set session queue tier (medium = no mark)
  ```
- **Small-job lane:** Enabled by default (`aira install --small-lane SIZE|off`, `--small-lane-job-max SIZE`). Jobs booking `<= 1G` bypass larger queued jobs while the lane holds `< 4G`, keeping short checks snappy.
  - **Extra CPU slots:** when only the CPU slot ceiling refuses a lane job, and its own run history shows it is short (80th percentile of its recent run times at most 60 s), it starts anyway on one of a few extra slots: an eighth of the ceiling, at least 1 (4 on a 16-core box). It keeps that slot until it ends. No flag asks for it.
  - **Which runs count:** only recorded runs of this exact command line in this repository; neither similar commands nor `--label` stand in for them. A run is recorded when it exits 0, and one that exits with an error only if it used over 1 GiB, so a small check that always fails never gets an extra slot. A command line in which aira redacts a value (an option or assignment named like a key, token or password, or a login in a URL) never gets one either, because every value shares one history. The working directory and the environment are not compared, and all directories outside a repository share one history: `make test` in two directories of one repository counts as the same command.
  - Other jobs see the ordinary ceiling only, so an extra slot costs them none while the daemon runs. After a daemon restart a job still on one counts as an ordinary job until it ends, and new ordinary jobs may wait for it. A job on an extra slot shows `overbook` in `aira confine --list` and `aira top`, and `slot=overbooked` in its trailer. The trailer says how the job started, so it still says so after such a restart; the list then does not.
  - To turn it off or set the number (1 to 64), set `AIRA_DAEMON_SMALL_LANE_CPU_OVERBOOK=off|N` in a systemd drop-in for `aira-daemon.service` and restart the daemon. It is always off with the lane off and in CI mode.
- **Right-sizing & history:**
  ```sh
  aira confine --budget                                      # worst 50 under/over-provisioned subjects (never auto-applies)
  aira confine --budget --direction all --grep "pytest"
  aira confine --stats --by command --since 7d               # machine-wide execution history summary
  aira confine --sessions --since 7d                         # sessions that ran a job, with repository and last job
  aira confine --trends --since 24h                          # utilisation, queue depth, waits and job ends (1h, 24h or 7d)
  aira confine --dump confine-records.jsonl                  # archival dump for CI
  ```
  `--stats` shows CPU time (user + system) for all runs and for each group (`cpu=`, JSON `total_cpu_ms`), leaving out runs that recorded none and counting them in `cpu_unevaluated_runs`. On every text line a sum that leaves rows out is followed by `(unevaluated for N runs)` (or `workers`, `ended`), and a sum with no reading at all prints `-`, never `0.0s`. A group's `workers=` and `worker-cpu=` are the `aitest` workers of its runs, whose CPU the daemon reads from each worker's scope when the worker ends. The `workers:` line counts worker admissions and their waits, and the ended workers with their CPU. Those records name no repository, session, ticket or command, so the line reads `unevaluated` unless the query has `--all` and no `--session`, `--ticket` or `--command`. `--tsv` and `--filter` take the JSON names of the group columns.

---

## Running `pytest` Suites with `aitest`

Plain `aira confine -- pytest` reserves the peak of the entire suite in one lump, causing unnecessary queue contention. For Python projects, pair `--delegate-ram` with AIRA's `aitest` pytest plugin instead of `pytest-xdist`:

1. **Register the plugin (guarded)** in the project's `conftest.py` so plain `pytest` outside AIRA keeps working:

   ```python
   import importlib, os, sys

   _aitest_lib = os.environ.get("AIRA_AITEST_LIB")
   if _aitest_lib:
       sys.path.insert(0, _aitest_lib)
       importlib.import_module("aitest")
       pytest_plugins = ("aitest",)
   ```

2. **Launch under `--delegate-ram`:**

   ```sh
   aira confine --delegate-ram -- pytest --aitest-workers=auto
   ```

How it works:
- The parent scope reserves only the supervisor/framework footprint.
- Each forked worker is admitted individually via the daemon (`worker-admit`) into its own **sibling** cgroup scope directly under `aira.slice`, sized per test (worker overhead floor + test increment). Order is longest first (`aira_time`), then largest memory need, then collection order.
- Neighbouring tests with the same markers are dispatched as one batch (up to `AIRA_AITEST_BATCH_MAX_TESTS`) so they share fixtures. A batch ranks by the sum of its members' `aira_time` marks; a batch of unmarked tests ranks as one unmarked test.
- A worker exceeding its reservation is OOM-killed alone without taking down the suite. Its test is retried once; a second OOM reports the test `unevaluated` rather than passed or failed.
- `--delegate-ram` is mandatory: without it, `AIRA_AITEST_*` coordinates are stripped by design.
- The pool's start-up output names the aira that launched it once, as `aitest: aira <revision>`, or `aitest: aira unevaluated (not launched by aira confine --delegate-ram)` when no revision reached it, so a gate log states which build ran it.

### Per-test markers & environment knobs

- `@pytest.mark.aira_mem("4G")` — declares memory increment above the worker overhead (supports byte counts or 1024-based suffixes like `512M`, `4G`, `1GiB`). Unannotated tests get the overhead floor alone.
- `@pytest.mark.aira_cpu(N)` — reserves `N` CPU admission slots while the test runs (for tests that fork internal pools; admission accounting only, no CPU pinning).
- `@pytest.mark.aira_time(N)` — relative time cost, a positive integer (default `1`), used only to start long work first. Use one scale for the whole suite, for example seconds. For a parametrised test, mark the time of one case: a batch adds its cases up.
- `@pytest.mark.aira_failfast` — aborts the whole worker pool on failure/error/double-crash and exits pytest with code `42`.
- `AIRA_AITEST_WORKER_OVERHEAD_BYTES` — raises the per-worker base overhead floor (default `512M`).
- `AIRA_AITEST_BATCH_MAX_TESTS` — the most tests in one batch (default `8`, less when the suite is small for its worker count); `1` turns batching off.
- `AIRA_AITEST_MEASURE_DIR` — opts into per-worker timing and peak-memory traces.

---

## Reading Outcomes Honestly

Always read the `confine:` stderr trailer before trusting a job's output or exit code (exit codes pass the child's status through verbatim, from a foreground run and from `--wait` alike):

- **`confine: ran=no code=<CODE> ... admission=<STATE>`** — your command never executed (`saturated` = retry later; `too_large` = lower reserve; `cancelled` = cancelled before launch via `--kill`, Ctrl-C or SIGTERM; `unevaluated` = host/slice issue).
- **`terminated-by=oom`** — the kernel group-killed the scope (exit `137`). Any test tally or coverage report printed beforehand is truncated and **not a real result**.
  - `cap-source=auto:daemon-reserve`: AIRA picked the cap and recorded the OOM peak; re-run the identical command (or pass `--retry-on-oom`) and AIRA admits it higher.
  - `cap-source=operator:--memory-max` / `operator:--memory-reserve`: you pinned the cap; raise the flag.
- **`terminated-by=deadline:wall` / `deadline:cpu`** — `--timeout` or `--cpu-timeout` killed the scope.
- **`scope-integrity=contained`** (or `descendant-killed`) — no process was observed escaping the scope. `migrated` or `descendant-escaped` means a child left the scope (common with `/snap/bin` tools or Chromium via D-Bus); for Playwright/Chromium, use bundled non-snap Chromium and unset `DBUS_SESSION_BUS_ADDRESS`.
- **Over-reserve hint:** If a pinned `--memory-reserve` (`>= 2 GiB`) uses `< 60%` of its pin on a clean run, AIRA prints one stderr recommendation with a right-sized value (silence with `AIRA_CONFINE_NO_HINTS=1`).

---

## What Can Kill a Process for Memory

Three things, in this order. This is the one description of the kill model.

1. **The job's own cap.** Every confined job has a `memory.max`. A job that exceeds it is killed whole and alone, and its trailer says `terminated-by=oom`.
2. **The daemon's memory watchdog.** When available memory stays below about a tenth of the machine's RAM (10.2%, at most 8 GiB), it stops the largest *unconfined* process tree of at least a quarter of that (at most 2 GiB): SIGTERM, then SIGKILL if memory is still low. It acts only in `enforce` mode; `aira install --status` prints the mode, and the default is `observe`. It never signals a confined job, a job's supervisor or a system service. A confined job can still end with it if the process it does stop passes the signal on, as `make` does to an `aira confine` it started.
   Which tree it picks is changing. Today it is the largest process started under an agent named `claude`, so a runaway from another agent is left to step 3. The replacement, which finds a runaway under any agent, only logs its choice for now (`watchdog choice:` lines in the daemon's log). `AIRA_DAEMON_WATCHDOG_SELECT_MODE=enforce` in the daemon's environment makes it the one that acts.
3. **The kernel.** When memory is exhausted, the kernel's out-of-memory killer picks a process. Confined jobs are marked as preferred victims. If the confined jobs together reach the limit of `aira.slice`, the kernel does the same among those jobs only.

**AIRA does not use systemd-oomd to kill.** Earlier versions installed a policy that killed on memory *pressure*. Pressure measures time spent stalled, which a job working at its own cap produces by design, so that policy killed whole agent sessions while tens of GiB were free. `sudo aira install` removes it, and `aira install --status` reports whether it is gone.

**Your distribution may have such a policy; AIRA overrides it.** Ubuntu's `systemd-oomd` package sets one on `user@.service`, which contains every agent session. When systemd reports `kill` there and AIRA is not the reason, `sudo aira install` writes `/etc/systemd/system/user@.service.d/90-aira-no-oomd-kill.conf` with `ManagedOOMMemoryPressure=auto`, then runs `systemctl daemon-reload` and restarts `systemd-oomd`. It never restarts the user manager. The file applies to every user of the machine. `aira install --status` prints one line, `oomd kill override ...`, with what that file declares, the live value, and the file that sets it. AIRA has no uninstall command: to undo it, delete the file and run `sudo systemctl daemon-reload`; the next `sudo aira install` writes it again.

---

## Containers, Benchmarks, and Deploys

- **Podman (contained):** `aira confine -- podman run ...` automatically detects `podman run`, injects `--cgroups=split` (nesting the container inside your scope), and injects `--memory=<declared>` if you pinned a confine limit without passing `--memory` to podman.
- **Docker (not contained):** `docker run` spawns containers under `/system.slice/docker-*.scope` outside `aira.slice`. Confine warns (`container=docker:not-contained`) and accounts a declared `--memory` against the ledger, but cannot enforce containment. Use `podman run` when containment matters. Note: detection matches literal `podman run` / `docker run` only (not `docker compose` or `sh -c "..."`).
- **Benchmarks (`--exclusive`):** Drains the slice (waiting for running jobs to finish naturally without killing them) and runs your benchmark alone. Fails closed if exclusivity cannot be guaranteed. Check `exclusive=granted` on the exit trailer (`lost` means the lease broke mid-run).
- **Deploys (`aira drain wait`):** Holds the slice empty while you deploy in another pane:
  ```sh
  aira drain wait --timeout 15m --reason "deploying daemon config"
  ```
  `--timeout` bounds the **held** window after the slice clears (Ctrl-C releases early).

---

## Resizing the Slice

```sh
aira install --memory-max 44G --memory-high 40G   # declare new limits
aira install                                      # upgrade aira; keeps the declared limits
aira install --status                             # declared beside live, for each limit
```

You can resize in steps. If a live limit differs from the declared one, `aira install` still upgrades and restarts the daemon, and exits `0`. It reports each limit as one of:

- `applied`: live equals declared.
- `pending`: they differ. The line names the drop-in that sets the live value, if one does.
- `unevaluated`: a value could not be read or compared.

`--status` also lists every drop-in on `aira.slice` that aira did not write, by path, and says when `MemoryHigh` is inert (not below `MemoryMax`). `aira install` never removes an override.

If you give `--memory-max` without `--memory-high`, the soft limit is derived from the new maximum and the change is printed.

---

## CI and Systemd-Less Hosts

On containers or CI runners without a systemd user session, choose an explicit CI mode:

```sh
aira install --ci=direct          # real cgroup v2 enforcement when a writable aira.slice is delegated
aira install --ci=shim            # advisory in-daemon RAM/CPU ledger (no cgroup scopes, no kill backstop)
aira install --ci=auto            # probes: systemd user manager > direct cgroup v2 > ci-shim
```

Split container image builds from container startup:

```sh
# In Dockerfile RUN layer (writes bytes only, no daemon):
aira install --ci=shim --stage=build --memory-max 16G
# In container entrypoint (starts daemon detached):
aira install --ci=shim --stage=start
```

In CI pipelines, add `--require-admission` (refuse rather than run ungoverned), `--summary-file <path>` (parse one JSON line per job; reusable pass requires `ran == true && exit == 0 && terminated_by == "normal"`), and optionally `--fail-fast` (CI-shim only: cancels sibling cohort jobs on the first failure). Check the resolved mode on any host with `aira install --status`.
