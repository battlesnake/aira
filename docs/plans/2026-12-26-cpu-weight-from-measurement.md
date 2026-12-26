# CPU weight from measurement: light jobs first, heavy jobs last

Status: PROPOSED, 2026-12-26, revised after the challenge review (section 11 maps each finding to its fix). Ticket:
AIRA-421 covers stage 1 only. Read against `origin/master` at `ed17f200`.

**What this spec fixes and what it does not.** It fixes stage 1: an observer in the daemon that measures and logs and
writes nothing. It does NOT fix the rule that stage 2 will enforce. The review showed that the rule first proposed has
two failure modes stage 1 data must judge (sections 8 and 9), so stage 2 gets its own spec, written from the stage 1
logs.

## 1. Problem

AIRA runs heavy compute (test suites, gates, training) and a few long-lived servers in the same capped slice. When the
heavy work takes every core, the servers should stay responsive. Today the opposite happens. Each job's CPU share
(`cpu.weight`) is lowered by a timer in the job's own supervisor, on age alone: 100, then 70 at 30 s, 50 at 1 min, 30
at 5 min, 20 at 10 min, 10 at 30 min. A server that has been up for an hour sits at 10, below every freshly started
test run.

Owner's constraint (2026-12-26): the fix must not depend on a job declaring what it is. Agents forget flags or misuse
them. The priority must follow from what AIRA measures. A declaration may exist as an optional override.

## 2. Evidence

"Measured" means taken on this box on 2026-12-26 (16 CPUs, kernel 6.18 WSL2, 0.2% idle, about 113 runnable tasks, CPU
pressure 65-78%). "Replay" means a rule applied afterwards to the recorded census; the weights in that record never
responded to the rule. Census: 41 snapshots at 15 s over 10 minutes, 115 job scopes. `use` is CPU used in cores;
`wait` is the share of wall time in which at least one task of the job was ready to run but had no CPU; demand is
their sum.

| # | Finding | Status |
|---|---|---|
| E1 | Age puts servers last: `labelq-serve` and 4 of 8 `codex-app-server` jobs sat at weight 10. 78% of jobs using under 0.05 core were below weight 100 | measured |
| E2 | A light job's own weight, relative to the rest, is the lever. Handler probe (2 ms of work, then a 10 ms sleep): weight 10 to 100 cut 99th-percentile lateness from 28-36 ms to 8.0-8.5 ms and the mean from 3.9-5.2 ms to 0.70-0.82 ms, in both passes | measured |
| E3 | Parity is not enough, but it is most of the gain. Same probe, p99 lateness: 44 and 84 ms at weight 10 against today's mix; 15.8-21.3 ms at the average weight of its neighbours; 5.2-7.1 ms at ten times that | measured, three 30 s windows per condition |
| E4 | Demoting one heavy job did not help the light one (p99 8.0 against 8.1 ms). `cpu.idle` nearly starved the demoted job (3.2 cores down to 0.25-0.61) and wiped its weight setting | measured |
| E5 | Heavy CPU is mostly not in test-worker scopes. Mean cores over the census: other jobs at 0.2 core or more 7.76, other jobs below 0.2 core 0.38, aitest workers 1.85 | measured |
| E6 | By actual weight, the CPU used by non-worker jobs split 43.4% at weight 10, 37.0% at 20, 8.3% at 30, 7.5% at 50, 3.8% at 70 or above. By age since launch, 75% went to jobs older than 30 minutes, but 43.3% of that was still above weight 10 (probably because launch age includes queue time and the timer starts at the grant; inferred). Jobs under 1 minute old used 2.9%, under 5 minutes 10.9% | measured |
| E7 | CPU used is a poor test of "heavy" on a full box. Nothing used more than 1.40 cores. Busy non-worker jobs at weight 10 used 0.18 core at the 10th percentile; aitest workers, busy by construction, used under 0.20 core in 53% of 30 s intervals | measured |
| E8 | Demand separates servers from busy jobs, but it moves with the job's own weight. Servers: at most 0.046 at weight 100 (80 intervals), at most 0.27 at weight 10. Busy non-worker jobs: 0.42-0.94 at weight 70-100 (7 intervals, thin), 10th percentile 0.50 at weight 10 and 0.57 at weight 20-50 | measured |
| E9 | Handler probe demand by condition: 0.22-0.26 at ten times its neighbours' weight; 0.32-0.35 at weight 100 against today's mix; 0.36-0.42 at parity; 0.40-0.68 at weight 10 | estimated from wake counts (1 - 10 ms x wakes / window) |
| E10 | Handler probe CPU used: 0.147-0.152 core at weight 100, 0.117-0.128 at parity, 0.102-0.110 at weight 10. It uses less when starved only because it sleeps after each completion, which lowers its own request rate | measured |
| E11 | Replay of the two candidate signals, same hold, 54 non-worker jobs, every job starting light: demand at 0.40 gives 26 changes (per job: median 0, 90th percentile 1, maximum 3) and 2.3% of non-worker CPU classed light; CPU used alone at 0.20 gives 26, the same per-job figures and 2.4%. Class sequences differ in 3 of 54 jobs, all starved at weight 10. The 9 servers were light in 180 of 180 passes under both | replay |
| E12 | Servers at weight 100 waited 1.96 s per CPU-second, so their demand reaches 0.40 at 0.135 core of use | measured |
| E13 | Heavy-class jobs with `use` between 0.15 and 0.30: 86 of 365 scope-passes, in 14 jobs. Of 5 jobs first judged under 90 s old, 3 were demoted at that judgement (small sample) | replay |
| E14 | Equal share when every heavy job sits at 10: 0.27-0.39 core per heavy scope (median 0.34) on a day the slice got 10.6 of 16 cores. aitest workers at weight 10 already read under 0.15 core in 16.5% of 4-pass windows | replay and measured |
| E15 | A busy non-worker job at weight 10 used under 0.15 core in 4% of 30 s intervals, and never twice running (0 of 156 pairs) | measured |
| E16 | The `--service` mark: 0 of 62 listed scopes carried it, `labelq-serve` included. `use` reached 1.0 in 3 of 987 non-worker intervals; 25 of 27 busy jobs never exceeded 0.8 | measured |

Not established:

- Anything with a rule live. The replay cannot show how jobs behave once their weights follow it.
- The cost to heavy jobs' throughput.
- A busy web server, or any job above 2 cores. None was running.
- Whether a fresh test run that drops to weight 10 after 30-60 s suffers at start-up (D3).
- The best ratio. 100 to 1 gave p99 5 ms against 8 ms at 10 to 1 (E2 data).

Raw data and scripts are under `~/tmp/aira-cpu/`. `list_after.json` there holds full command lines and must never be
shared or committed. Stage 1 commits the scripts, without data (section 6).

## 3. Decision

**Build the observer now; choose the rule from its logs.** Age stops being the input in stage 2, whichever rule is
chosen. Nothing is declared.

What the evidence settles: age fails (E1); a light job's relative weight is the lever (E2, E3); sorting by structure
fails because most heavy CPU is in ordinary jobs (E5); a rule that reads only CPU received chases its own tail on a
full box (E7).

What it does not settle, and why stage 2 is left open:

- **Which signal demotes.** Demand (`use + wait`) and CPU used alone give the same replay (E11). Demand has more
  margin for the handler probe at ten to one (0.22-0.26 of a 0.40 bar, against 0.15-0.17 of a 0.20 bar), but it lowers
  the bar for servers (E12) and needs a second file read and parser. Stage 1 logs both.
- **Whether a threshold means the same thing at every weight.** It does not. Demand is not independent of our own
  action, as the first draft claimed: a server reads 0.046 at weight 100 and up to 0.27 at weight 10 (E8), and the
  probe 0.22 to 0.68 (E9). Every threshold here was calibrated at one weight and would be applied at another. That is
  the shared cause of the two failure modes in section 9 (G2, G3).
- **Whether a rule is worth it over deleting ageing alone** (D4).

No candidate is a controller in the control-engineering sense: each is a comparator with a hold or a timer. The
from-scratch minimum for stage 1 alone is "every 30 s, log what each job used, how long it waited and what weight it
had". This spec is that, plus the class each candidate signal would assign, so that the criteria in section 8 can be
counted from the daemon log.

### Alternatives

| Alternative | Verdict |
|---|---|
| Delete ageing, everything at 100 | Not rejected: open decision D4. Reaches parity (p99 16-21 ms) but not ten to one (5-7 ms). It lifts the 43% of non-worker CPU now at weight 10 (E6) to the same weight as everything else |
| Delete ageing, workers 10, the rest 100 | Rejected: 7.76 of about 10 cores are heavy non-worker jobs (E5), so servers still sit at parity with most of the load |
| Judge only at weight 100; re-try heavy jobs at 100 with back-off | Not rejected: the leading alternative for stage 2 (section 8, R1). Untested |
| Classify once at launch | Rejected: jobs change. One fell from 0.46 core to 0, another rose from idle to 0.5 during the census |
| Teach each job's own timer to skip quiet jobs | Rejected: one controller per job in place of one pass; keeps the schedule, the three environment variables and the parser; supervisors already running never get it |
| CPU used alone, no hold | Rejected for the missing hold: 56 changes and up to 9 per job, against 26 and 3. With the hold, CPU used alone matches demand (E11) and is a live candidate |
| CPU-debt integrator with a relative threshold | Rejected: most state of all. The relative term never applied in the census (the 0.2 floor always won) |
| `cpu.idle` | Rejected (E4): no gain for the light job, near-starvation, lost weight |
| New `--cpu-class` flag; pins stored as weights 101 and 9 | Rejected: a new surface for agents to misuse, and a number carrying two meanings. `--service` already exists |
| A separate 15 s loop over the slice directory | Rejected: a second sampler beside the existing 30 s pass, touching scopes AIRA has no record of |
| Promotion judged on demand | Rejected: a starved light job at weight 10 reads 0.40-0.68 (E9), the same as a test worker (median 0.47). It could never recover |

## 4. What stage 1 computes

It runs in the daemon's existing 30 s pass, for each job scope that is a direct child of `aira.slice` and has a
granted entry in the daemon's ledger. Per scope and pass it reads three files and takes two rates from the difference
between consecutive passes:

- `use` = change in `cpu.stat` `usage_usec` / elapsed time. Cores.
- `wait` = change in `cpu.pressure` `some` `total` / elapsed time. Share of wall time.
- `weight` = `cpu.weight` as read. Logged, never used as an input.

A rate exists only when its counter was read in this pass and in the previous one, time advanced and the counter did
not go backwards. Otherwise it is unevaluated, never zero.

Two candidate signals are simulated side by side. Each keeps its own class (light or heavy) and its own count of quiet
passes. The rule has the same shape for both:

| Situation | Signal "use" | Signal "demand" |
|---|---|---|
| First sight of a scope | Light. No judgement, no change line | Same |
| Light, one pass at or over the bar | Heavy when `use >= 0.20` | Heavy when `use + wait >= 0.40` |
| Light, launched with `--service` | Bar doubled: `use >= 0.40` | Bar doubled: `use + wait >= 0.80` |
| Heavy | Light on the 4th consecutive judged pass with `use < 0.15`. A pass at 0.15 or more, or an unevaluated pass, sets the count back to zero. The count is zero at the demotion, and the demoting pass does not count | Same |
| A rate the signal needs is unevaluated (after first sight) | Class kept, quiet count zeroed, counted as unevaluated | Same; a missing `cpu.pressure` touches only this signal |
| aitest worker scope | Never judged. Sample line only | Same |
| The scope directory has gone | Skipped: the job ended. No line, not counted | Same |

Nothing is written, in any mode; `cpu.idle` is never touched. Notes on the numbers:

- **0.40 and 0.20** sit in gaps measured at mixed, age-set weights (E8, E11). The probe's margin under 0.40 is
  comfortable only at ten to one; at weight 100 against today's mix it reads 0.32-0.35 (E9). Moving the demand bar
  between 0.30 and 0.50 changes the replay little (23-28 changes; 1.9-3.2% of CPU classed light).
- **0.15** is above what the starved handler probe used (0.10-0.13 core, E10), but the first draft's "so it recovers"
  is wrong in general. That probe uses less when starved because it sleeps after each completion. A server whose
  requests arrive from outside does the same work late, stays near 0.15 and never reads quiet (G2). The line cannot
  simply be raised (E13).
- **4 passes** is a count, not a clock: about 2 minutes at the 30 s interval. The existing idle-slot release measures
  elapsed time from its first quiet pass (`autoResizeCPUIdleWindow`) and so needs 5 quiet passes; the two are
  deliberately not shared. One pass of hold gave 38 changes in replay; two or four gave 26.
- **The doubled bar for `--service`** has no data behind it (E16). Both values are strictly below one core, so a
  single-threaded job can reach them (its `use` is 1 minus its waiting).
- **First sight is light whatever the weight file says.** In stage 1 that weight belongs to the age timer, not to this
  rule, and "every job starts light" is what the replay assumed (E11).

## 5. State ownership

| State | Owner now | Stage 1 | After stage 2 |
|---|---|---|---|
| `cpu.weight` of a job scope | Timer in the job's supervisor (`startCPUWeightDecay`) | Unchanged | The daemon pass alone, apart from the old-client window below |
| `cpu.weight` of an aitest worker scope | Daemon, one write at creation (`CreateWorkerScope`) | Unchanged | Unchanged in ownership |
| `cpu.idle` | Nobody | Nobody | Nobody |
| Per-scope rule state: previous counters and their time; class and quiet count per signal | Does not exist | Daemon memory, in its own map, separate from the auto-resize sample map (`autoResizeCPUSample`). Pruned when the scope leaves the ledger. Lost on restart by design | Decided in the stage 2 spec |
| Auto-resize's per-scope sample and idle clock | The pass (`autoResizeState`) | Unchanged, and never read or written by the new code | Unchanged |
| The `--service` mark | Daemon ledger (`admitWaiter.service`). Not carried across a daemon restart: `serveReDeclare` does not set it | Unchanged | Decided in the stage 2 spec (section 7) |
| `aira.slice`'s own weight (50, against 100 for `app.slice`) | Install | Unchanged | Unchanged, out of scope |

**The old-client window (stage 2).** Stage 1 adds no writer of any cgroup file; this concerns stage 2 only. The age
timer lives in the client binary, not the daemon. After stage 2 deletes it, any older `aira` binary still on a PATH
arms the timer on every job it launches: five conflicting writes over 30 minutes per job, each standing for up to half
a minute, and a daemon restart inside that window would see the decayed weight. This lasts as long as an old binary
exists, not only for supervisors alive at the switch. Stage 2 must either bump the protocol version so old clients are
refused, or log each correction once per scope so the window can be counted. Before choosing the bump, check what it
does to re-declares from supervisors already running (not checked here).

## 6. Stage 1: observe only (one builder, one session)

The daemon logs each job's inputs and the class each signal would give it. It writes nothing. The age timer is
untouched. No change to the CLI, the MCP tools, the skill text, the guides or the wire protocol. No existing behaviour
changes in any mode, auto-resize included.

### Files

| File | Change |
|---|---|
| `internal/daemon/cpu_weight.go` (new, about 250 lines) | Mode from `AIRA_DAEMON_CPU_WEIGHT`: `off` or `observe`; unset means `observe`; `enforce` and anything else is refused with `E_CONFIG_INVALID`. The constants of section 4. `readScopeCPUWaitUsec(dir)` (the `some` line's `total=` in `cpu.pressure`) and `readScopeCPUWeight(dir)`. The per-scope state map. One pure step function (class, quiet count, signal value, bar, `use`) to (class, quiet count, changed), called once per signal. The three log lines and the summary counters |
| `internal/daemon/auto_resize.go` | Add `service` to `autoResizeCandidate` (from `waiter.service`). In phase 2 (off `queue.mu`), hand each candidate and the `usage_usec` value already read to the new code. Add the two readers to `autoResizeDeps`. Nothing is added to `autoResizeCPUSample`, and the new code neither reads nor writes `cpuSamples` |
| `internal/daemon/server.go` | Parse the mode beside `autoResizeModeFromEnv`; build the dependencies and run the pass when either mode is not `off` |
| `internal/daemon/cpu_weight_test.go` (new), `internal/daemon/auto_resize_test.go` (helper update), `internal/daemon/testdata/cpu.pressure` (new) | Tests below |
| `docs/dev/aira-421-cpu-weight-census.py` | The census collector behind E1 and E5-E16. Job names only in its output; no command lines |
| `docs/dev/aira-421-cpu-weight-replay.py` | Reads the census file or the daemon's sample lines; prints, per signal, the figures for S1-S3 and S6 and the waiting of light jobs below weight 100 (section 8) |
| `docs/dev/aira-421-cpu-weight-probe.py` | The handler probe (E2, E3) and the fixed-arrival probe (S5). It takes its weight from its own launch environment and writes no cgroup file; it records its own `cpu.stat` and `cpu.pressure` |
| `docs/plans/2026-12-26-cpu-weight-from-measurement.md`, `docs/plans/2026-12-24-README.md`, `.aira/tickets/AIRA-421.md` | This spec, its index row and the ticket (already committed with this spec) |

Three traps, all checked in the current code:

1. `evaluateAutoResize` and `runAutoResize` return at once when the auto-resize mode is `off`, and `server.go` builds
   the dependencies only when it is not `off`. The pass must now run when either mode is on.
2. `applyAutoResizeUpdates` treats every mode other than `enforce` as observe and logs "would ..." lines. Phase 3 must
   be skipped when the auto-resize mode is `off`, or turning the observer on would switch on auto-resize's own observe
   logging.
3. The pass deletes a scope's auto-resize sample when `cpu.stat` is unreadable, and that sample holds the idle clock
   for releasing CPU slots (`idleSince`). The new code must not add a reason to delete or reset it: a missing
   `cpu.pressure` (PSI off, or `cgroup.pressure=0`) touches only the new map.

### Log lines (daemon log; scope id only, never a command line)

For every candidate scope on every pass, workers included:

    aira daemon: cpu-weight (observe): sample scope=<id> worker=0 service=0 age=45s actual=70 use=0.52 wait=0.31 by_use=heavy by_demand=heavy

`actual` is the weight read from the kernel. `use`, `wait` and `actual` print `unevaluated` when not established in
this pass. `by_use` and `by_demand` are the class after this pass; a worker prints `-` for both. A class is kept, not
judged, on a pass that lacks a rate its signal needs, so `by_demand=light` beside `wait=unevaluated` is not a
judgement; the replay script leaves such passes out of the demand figures.

On each class change, one line per signal that changed:

    aira daemon: cpu-weight (observe): would set scope=<id> signal=demand to=heavy weight=10 actual=70 use=0.52 wait=0.31 age=45s service=0

Every 20 passes (10 minutes), the observer's own health, over non-worker scopes:

    aira daemon: cpu-weight (observe): summary passes=20 scope_passes=N first_sight=N unevaluated=N max_pass_ms=N

`unevaluated` counts scope-passes after first sight in which either signal lacked a rate. `max_pass_ms` is the longest
read phase. Everything about classes is counted from the sample and change lines by the replay script, so no class
counter lives in the daemon.

Volume, estimated: about 237 bytes x 68 live scopes x 2880 passes is 46 MB a day of text, before the journal's own
overhead, against 2.8 MB a day from the daemon now. (Line length for scope ids averaging 82 characters, counted by the
build review.) The sample line exists for the stage 2 decision only; it is removed, or the mode set to
`off`, when that decision is written.

### Acceptance tests

Each names the wrong implementation it must fail against. Tests 2 to 4, 6 and 7 run under both signals.

1. The signals differ. Light, `use` 0.16, `wait` 0.30: heavy by demand, still light by use. Light, `use` 0.21, `wait`
   0.05: heavy by use, still light by demand. Fails one class printed twice.
2. Heavy, `use` 0.10, `wait` 0.40: still heavy after 3 judged passes, light on the 4th. Fails promotion on demand,
   promotion without a hold, and an elapsed-time window that needs 5.
3. Heavy: 3 quiet passes, one at `use` 0.20, 3 quiet passes: still heavy. A light scope with 3 quiet passes that is
   then demoted is still heavy 3 quiet passes later. Fails a count that does not restart, and a count kept while
   light.
4. Granted 10 days ago, `use` 0.01: stays light, no change line. Granted 40 s ago, `use` 0.7: heavy. Swapping the two
   ages changes nothing. Granted 1 s before its first sight, `use` 0.7: heavy at its first judged pass, at age 31 s.
   Fails any age input, including a grace that delays only the first judgement.
5. Boundaries: light at demand 0.399 stays, at 0.400 goes heavy; light at `use` 0.199 stays, at 0.200 goes heavy by
   use; heavy at `use` 0.150 is not quiet, at 0.149 is. With `--service` the same steps fall at demand 0.799 and 0.800
   and at `use` 0.399 and 0.400.
6. First sight: no judgement, no change line, class light whether the weight file reads 10, 70 or 100; the second pass
   is the first judged. Fails charging lifetime CPU as one interval, reading a missing rate as zero, and taking the
   class from a weight the age timer set.
7. Unevaluated, per signal. `cpu.pressure` missing or unparsable while `cpu.stat` is fine: the demand signal keeps its
   class, zeroes its quiet count and is counted; the use signal is judged as normal. `usage_usec` lower than before:
   both unevaluated. Over the sequence good, unreadable, good, good, passes 2 and 3 are unevaluated and pass 4 is
   judged. A pass at the same clock reading as the last one is unevaluated. A scope whose directory is gone prints
   nothing and is not counted. Fails a missing counter read as zero, and a dropped class.
8. An aitest worker scope over 10 passes: one sample line a pass with `worker=1` and `-` for both classes, no change
   line, in no summary counter.
9. `--service`, light, `use` 0.30 and `wait` 0.40: stays light under both signals. The same input without the mark:
   heavy under both. A single thread with the mark, `use` 0.55 and `wait` 0.45: heavy under both. Fails a bar that one
   thread cannot reach.
10. No writes: over a temporary tree of fake scope files, 10 passes with several would-be changes leave every file's
    content and modification time unchanged. `AIRA_DAEMON_CPU_WEIGHT=enforce` and `=bogus` are refused; unset reads as
    `observe`.
11. Modes are independent. Auto-resize `off` with the observer on: lines are logged, `applyUpdates` is not called, no
    "would ram-decay" or "would cpu-downgrade" line appears. Auto-resize `enforce` with the observer `off`: the two
    new readers are never called and the existing auto-resize tests pass unchanged. A daemon in CI shim mode logs no
    cpu-weight line, even for a job whose scope directory exists.
12. Auto-resize is undisturbed. Auto-resize `enforce`, observer on, no `cpu.pressure` file: the idle CPU-slot release
    (cpu-downgrade) fires on the same pass as with the observer `off`, and the auto-resize sample map is equal between
    the two runs after every pass. Fails rule state kept in `autoResizeCPUSample`, and a pressure failure that drops
    the shared sample.
13. The new reads run while `queue.mu` is free (extend `TestAutoResizeTwoPhaseLockDisciplineAndSignalOffLock`). Fails
    file I/O under the lock.
14. A scripted 20-pass sequence yields exactly one sample line per scope per pass with the hand-computed fields, one
    change line per class change per signal, and a summary whose every counter equals the hand-computed value; the
    next window starts from zero. Fails a change line that disagrees with the sample lines.
15. A scope that leaves the ledger loses its state; the same id seen again is a first sight. With no candidate left,
    the map is empty.
16. The parser reads `total=` from a `cpu.pressure` sample captured on this kernel (two lines, `some` and `full`), and
    refuses a file with no `some` line.
17. A late pass. Counters that grew by 0.30 and 0.20 of 30 s, read 60 s after the last pass, log `use=0.15 wait=0.10`
    and stay light. Fails a rate divided by the nominal interval.

Gate: `aira confine --name <unique> --memory-reserve 2G -- make ci` exits 0, read from the full log. Before the install,
confirm the user journal can hold 48 hours at the volume above (`journalctl --user --disk-usage` and its size limit).
After the install and a daemon restart (check `aira confine --list` and warn other sessions first), the daemon log shows
sample lines on the first pass (with `use=unevaluated`), rates on the second and a summary line within 11 minutes, and
the replay script run over the first hour prints its table for both signals. Stage 1 writes no kernel state and takes
the standard build review.

## 7. Override

No new flag. `aira confine --service` already exists and already means "a long-lived background service" (no CPU slot
by default, allowed to coexist with exclusive runs). In the simulated rule it doubles the demotion bar (section 4).
Nothing depends on anyone setting it: an unmarked server is still light while it stays under the ordinary bar.

Limits, stated so that nobody relies on the mark:

- **It is lost at every daemon restart.** The mark lives only in the daemon's ledger and the re-declare after a
  restart does not carry it. The job is then judged like any other, with no message. Stage 2 decides whether to carry
  the mark through the re-declare (a protocol field, which would ride on the bump of section 5) or to keep the loss as
  an accepted gap.
- **It is hardly used.** 0 of 62 listed scopes carried it (E16). Stage 1's `service=1` lines will be close to empty
  apart from the S5 probe, and an empty log is not a reason to drop the override: the owner allows one, and dropping
  it is the owner's call.
- **It can be misused.** `--service` already skips the CPU-slot queue, with 32 of 32 slots booked on the day measured,
  so the incentive to claim it exists. The doubled bar limits the gain to under one core of demand but does not remove
  it: at weight 10 the median busy job had demand 0.79, so about half of them would sit under a 0.80 bar. Where the
  bar goes is a stage 2 choice, and the sample lines let any bar be replayed.

## 8. Stage 2: enforce (rule NOT fixed here)

### Candidate rules

- **R1, the leading alternative: judge only at weight 100.** A heavy job is put back to 100 on a timer with back-off,
  judged there for one pass against the demotion bar, and demoted again if it crosses. Every threshold is then applied
  at the weight it was calibrated at, which removes the shared cause of G2 and G3, and the 0.15 line and the quiet
  count are deleted. Untested. Known costs: each heavy job holds top weight for one pass per re-try (bounded by the
  back-off), and a re-try time and back-off step per scope replace the quiet count.
- **R2, the two-threshold rule of section 4**, with the signal the logs favour. It carries G2 and G3.
- **R0, no rule: delete ageing alone** (D4).

The choice is made from the stage 1 logs and the probes below, written as a short memo, and followed by a stage 2
spec. Stage 1 data bears on R1 through the sample lines with `actual>=100` (new jobs and probes): they give each kind
of job's demand at the weight R1 would judge at.

### Entry criteria, from at least 48 hours of stage 1 logs

The window must cover at least 300 non-worker jobs and at least 2 hours (240 passes) in which the jobs classed heavy
used 5 cores or more between them. All figures are per signal, from the replay script.

| # | Criterion | Basis |
|---|---|---|
| S1 | The known servers (`codex-app-server`, `labelq-serve`, and any the owner names) have no `to=heavy` line with `actual>=100`. Lines with `actual` below 100 are reported but advisory: waiting is inflated at a low weight | E8 |
| S2 | CPU used by jobs classed light is at most 10% of non-worker CPU | Replay: 2.3-2.4% |
| S3 | Changes per job-hour: 90th percentile at most 6, maximum at most 20 | Replay: 1 and 3 per 10 minutes |
| S4 | `unevaluated` is under 1% of `scope_passes - first_sight`; `max_pass_ms` under 50 | - |
| S5a | Handler probe held at about ten times the CPU-weighted mean weight of the other jobs (300-400 on the day measured), by `AIRA_CONFINE_CPUWEIGHT_START` and `_FLOOR` on its own launch only, for at least 40 passes in a busy period; once plain and once with `--service`. No `to=heavy` line. Its use and demand are reported as numbers | Turns E9 into a measurement at the weight ratio a light job would have under enforce |
| S5b | Fixed-arrival probe: 2 ms of work due every 10 ms on a fixed timetable, whether or not the last piece finished, after a 20 s spin. Started at ten times the ambient weight with one schedule step down to ambient at 60 s, where a demoted job would sit. Its class is light again within 10 passes (5 minutes) of the spin ending | G2. Expected to fail under R2 |
| S6 | Exposure to G3, from the sample lines: slice CPU used divided by the number of heavy-class and worker scopes, per pass. Its 10th percentile is at least 0.20 core. Also reported: the share of `to=light` lines followed by `to=heavy` for the same scope within 2 passes | E14. The 0.20 is a first guess: the 0.15 line plus a third |

How to read failures. S1 or S5a failing under a signal means that signal's bar is wrong for the case the rule exists
for: do not tune it; drop the signal or the rule. S5b or S6 failing rules out R2's promotion, not the project: stage 2
then takes R1 or another promotion signal. S1 cannot clear a rule on its own, because servers that never leave weight
10 produce only advisory lines.

The size of today's problem is reported, not gated: the waiting, in seconds, of jobs classed light while they sat
below weight 100. A count of such jobs could not fail (29 of 37 light jobs are below 100 merely for being older than
30 s, and most are idle test parents); their waiting is the harm.

### Scope, whichever rule is chosen

The daemon writes `cpu.weight`, off the ledger lock; a failed write on one scope does not stop the others; the default
mode becomes `enforce`. The age timer is deleted in the same change (list below), unless D4 has already removed it.
The old-client window is closed or logged (section 5). `aira confine --list` gains the live weight and the class,
replacing the trailer facet. A source guard allows `cpu.weight` writes only in the daemon pass and in worker creation.
Tests that start a daemon switch the mode off, since a test daemon resolves the machine's real slice. A real-cgroup
test reads a spinner's and a sleeper's weights back from the kernel. The stage writes kernel state for every job, so
it takes the full two-round review.

### What is deleted with the age timer

In `internal/runner/confine_linux.go`: `defaultCPUWeightStart`, `defaultCPUWeightFloor`, `cpuWeightStep`,
`cpuWeightConfig` and `curve()`, `defaultCPUWeightSteps`, `confineCPUWeightConfig`, `parseCPUWeightEnv`,
`parseCPUWeightSchedule`, `clampCPUWeight`, `startCPUWeightDecay`, the `writeScopeCPUWeight` dependency, and the
launch block that writes the start weight and arms the timer. In `internal/runner/confine.go`: `ConfineCPUWeight` and
its constants, the `CPUWeight` and `CPUWeightCurve` status fields, and the `cpu-weight=` trailer facet. Also the three
`AIRA_CONFINE_CPUWEIGHT_*` variables, the "cpu-weight facet" paragraph and topic title in `internal/core/skill.go` and
`guide_topics.go`, and the ageing bullet in `docs/guide/confine-and-aitest.md`.

Tests that go or change with it: `internal/runner/cpuweight_curve_linux_test.go` (160 lines); the ageing tests in
`confine_linux_test.go`; `TestSkillDocumentsTheArmedCPUWeightCurve` in `internal/core/enum_args_test.go`; the
`cpu-weight=aging(...)` expectations in `internal/runner/container_confine_linux_test.go`; and the
`writeScopeCPUWeight` stub in `internal/runner/confine_deadline_linux_test.go`. The first draft omitted the last
three. About 220 production lines go (counted by block). Kept: turning on the `cpu` controller for the slice at
launch. The S5 probes use the `AIRA_CONFINE_CPUWEIGHT_*` variables, so they run before the deletion.

### Keep enforcing only if (checked within 24 hours of the switch)

With the committed probes, no manual weights, each older than 2 minutes, host CPU pressure at least 65%, two passes:

- handler probe: p99 lateness at most 12 ms and mean at most 1.5 ms (E2 and E3 give 5-8.5 ms and 0.5-0.8 ms at ten to
  one; 16-21 ms and 2.2-3.0 ms at parity);
- the handler's scope reads weight 100 in at least 95% of passes;
- an 8-process spinner reads weight 10 within 90 s of starting;
- G2: the fixed-arrival probe, after its 20 s spin, reads weight 100 again within 5 minutes;
- G3: at most 10% of `to=light` lines are followed by `to=heavy` for the same scope within 2 passes (a first guess);
- S3 still holds, and the number of old-client corrections logged is reported.

Otherwise set `AIRA_DAEMON_CPU_WEIGHT=observe` on the daemon unit and restart it. Weights then stay as last written
and new jobs sit at 100: equal shares, which E3 shows is already better for servers than today.

## 9. Accepted gaps

Of stage 1:

- G1. The simulated classes are judged at age-set weights, so waiting is inflated for old jobs (E8) and deflated for
  new ones. This is why S1 is advisory below weight 100.
- Scopes with no ledger entry, other slices and CI shim mode are not observed. A box without `cpu.pressure` gets the
  use signal only; its demand signal is unevaluated.
- Daemon down: nothing is logged. After a restart the first pass only takes a baseline, every job starts light again,
  and the `--service` mark is forgotten.
- `age` is the time since the daemon's grant record, and the re-declare after a daemon restart starts that record
  afresh. Every job that survives a restart therefore reads as young again. Nothing judges on `age`, but a count of
  early demotions must leave out scopes first seen in the first pass after a restart (D3).

Of rule R2, if stage 2 chooses it:

- G2. **A demoted server with 0.15 core or more of its own load never gets back to 100.** One busy pass demotes it: a
  start-up or a rebuild whose CPU plus waiting comes to 12 s within the 30 s. At weight 10 its requests still arrive,
  so it does the same work late and never reads quiet. The handler probe sits on this line (E10). Checked by S5b and
  the keep-enforcing list.
- G3. **Promotion on CPU received can oscillate.** With every heavy job at 10, each gets roughly the slice's CPU
  divided by the head-count: 0.27-0.39 core on the day measured (E14). If `app.slice` takes its two-thirds entitlement
  that falls to about 0.17-0.18, at the 0.15 line; heavy jobs are then promoted, demoted a pass later and promoted
  again after 2 minutes. Stage 1 cannot see this, because its weights do not respond. Checked by S6 and the
  keep-enforcing list.

Of any rule:

- A server with sustained demand over the bar is heavy by measurement; `--service` doubles the bar.
- A server and a heavy build in one scope share one weight.
- One workload split over many small scopes, each under the bar, escapes.
- Jobs living under 30-60 s always run at 100 (2.9% of non-worker CPU, E6).
- Idle `make test-*` parents sit at 100. Harmless: every non-worker job below 0.2 core together used 0.38 core (E5).
- N aitest workers still weigh 10 x N, as today.
- If someone else sets `cpu.idle` on a scope, weight writes fail (measured: EINVAL). Counted as unevaluated, not
  fought.
- Weights act only inside `aira.slice`, which itself has half the weight of `app.slice`.

## 10. Open owner decisions

**D1. Form of the optional override.** Reuse `--service` with a doubled bar (section 7), or add a dedicated flag?
Recommendation: reuse `--service`. It adds no surface, and the bar caps what misuse can gain. Its loss at a daemon
restart is a stage 2 question.

**D2. Relief now, before any code.** `labelq-serve` and four `codex-app-server` jobs are at weight 10 and their timers
finished at the 30-minute step, so a one-off write of 100 to those five `cpu.weight` files would stick (the timer
goroutine exits after its last step). For that step the handler probe's p99 went from about 32 ms to 8 ms (E2); the
sleep-only probe, closer to an idle server, went from 12-23 ms to 9 ms. It writes to other sessions' scopes, so it is
the owner's call. Recommendation: yes; it is undone by writing 10 back.

**D3. Fresh heavy jobs lose most of their head start.** Today a new job holds at least weight 50 for 5 minutes; under
R1 or R2 a busy one drops to 10 after 30-60 s. The boost for young jobs exists so that a fresh test run's start-up is
not starved (ticket AIRA-14). Whether start-up suffers at weight 10 among other jobs at 10 is not established.
Recommendation: no grace; it would bring age back as an input. The sample lines carry `age`, so the number of early
demotions is known before the switch, once the jobs that lived through a daemon restart are left out (section 9).

**D4. Delete ageing alone, first?** Measured handler p99: 44-84 ms at weight 10, which is where an aged server sits
today; 16-21 ms at parity; 5-7 ms at ten to one. Deleting the age timer (about 220 lines out, the worker constant
raised to 100, no new state) reaches the parity figure and needs no rule. Against: the owner asked for priority that
follows measured use, and parity does not protect a server that needs sustained CPU while about 30 heavy and worker
scopes compete with it. Options: (a) ship the deletion as its own reviewed change, then decide from the logs whether
16-21 ms down to 5-7 ms is worth a rule; (b) keep ageing until a rule is enforced. Recommendation: (a), once stage 1
has a day of logs at today's weights. Stage 1 then goes on logging with every job at 100, which is the weight R1 would
judge at and removes G1. The deletion changes behaviour for every job, so it is not part of stage 1, and the
old-client window of section 5 applies to it.

## 11. Challenge findings and where they are resolved

| Finding | Resolution |
|---|---|
| 1. A demoted server with its own load never recovers | Section 4 note on 0.15 corrected; G2; S5b; keep-enforcing; R1 recorded as the leading alternative |
| 2. Stage 1 cannot supply S1 and S5; one gate cannot fail | Raw inputs logged per scope per pass; S1 counts only `actual>=100`; S5a at ten times ambient; the gate that could not fail is deleted and replaced by the reported waiting of light jobs below 100 |
| 3. The `--service` bar is unreachable; the mark is unreliable | Bar doubled and strictly below one core; single-thread case in test 9; restart loss stated in sections 5 and 7 |
| 4. Stage 1 could change auto-resize | Rule state in its own map; trap 3; test 12 |
| 5. Promotion on CPU received can oscillate | G3; S6; keep-enforcing; R1 |
| 6. The replay does not justify the waiting term | Both signals simulated and logged; alternatives row corrected; E11, E12 |
| 7. E6 wrong about weight 10 | E6 and the alternatives row corrected to 43% |
| 8. Two writers persist with old clients | Section 5, old-client window; required of stage 2 |
| 9. Deleting ageing alone gets most of the gain | D4 |
| 10. Passes; three omitted tests | 4 judged passes, a count; the three tests listed in section 8 |
