# Small-job lane: proven-short jobs may overbook CPU slots

Status: BUILT, 2026-12-31; build review rounds 1 to 4 folded in (round 3: a command is judged by its own runs only; round 4: which runs those are, and none that a redacted value may mix; section 4.1). Ticket: AIRA-438. Read against `origin/master` at `a36787e5`. The
plan review's points are folded in: E9, E12 and E15, sections 4.2 to 4.4, 6, 7, 9 and 10. Owner decision (2026-12-31, verbatim): "Ok, small jobs should be able to overbook CPU too."

## 1. Problem

Short automated steps (commit hooks, quick checks) wait minutes for a CPU slot behind long jobs, although each uses a
few core-seconds. Admission books CPU in slots: R x NumCPU of them (2 x 16 = 32 on this box), one per plain job. The
small-job lane (AIRA-350) lets jobs booking at most 1G go ahead of larger queued jobs, but it only reorders the queue:
a lane job still needs one of the 32 slots, and those are held by long jobs. On 2026-12-31 the box had 32 of 32 slots
booked, 64 jobs queued, all blocked on CPU and none on memory, 53 of them booking at most 1G; the lane held 2 jobs.

## 2. Evidence

Window: 7 days to 2026-12-31 01:15 local, 62,196 finished runs, 52,860 of them small (booked at most 1G). "Measured"
is read from the confine history database and the daemon journal. "Replay" applies a rule afterwards to the recorded
queue: every recorded normal grant keeps its time, overbooked jobs start early in a separate pool, nobody is slowed.
Scripts and their outputs are in `docs/dev/aira-438-lane-cpu-overbook/` (read-only, aggregates only; `lib.py` has the
run order). The replays and E5, E6 and E16 were re-run on 2026-12-31 over the same frozen window with the rule of review
round 3 (a command's own runs only). The unchanged scripts, run just before, gave the earlier figures to within 1% of the jobs.
The history keeps 240 characters of a command line, so 2.7% of the jobs counted as short by their own runs may owe that
to another long command that starts the same way. The scripts count every earlier run as history; the daemon has a time
only for runs it records (section 4.1). E17 gives the main figures with the daemon's rule; the other rows do not have it.

| # | Finding | Source |
|---|---|---|
| E1 | Small jobs waited p50 24 s, p80 745 s, p90 1,272 s. 51% waited longer than they ran. Of their wait hours (waits of 15 s or more, 5,290 h), 79% were on CPU slots, 13.5% behind the protected head, under 8% on memory | measured, `05_wait`, `08_binding2` |
| E2 | The CPU slot ceiling alone refused the head job (its memory fitted) in 57% of all minutes; all 32 slots were booked with a queue in 78% of minutes. In those CPU-only minutes measured memory use was at least 22 GiB under the 50 GiB slice limit 90% of the time | measured, `07_binding`, `08_binding2` |
| E3 | Slots are a poor measure of load: a mean of 30.9 slots were held while 9.9 cores were used (596 core-seconds a minute). But the CPU is contended (pressure read live at 68-72% on 2026-12-31): of the 5.7 slots using under 0.2 core, 3.0 were waiting for a CPU and only 2.75 were quiet | measured, 4.2 days, `06_slots` |
| E4 | "Small" does not mean short: 57% of small jobs finish within 30 s, 69% within 60 s; p90 is 609 s | measured, `03_dist` |
| E5 | History predicts. A command line's own runs (P80 wall of the recent ones at most 60 s; one run is enough) cover 36% of small jobs, and 94.3% of those finish within 60 s. Their wall time: p50 9 s, p80 33 s, p95 62 s. The 5.7% that miss run long: median 118 s, p90 1,578 s, worst 21,100 s. The lane's own test falls back to the command key and covers 51%; the one-slot jobs it adds that way ran past 60 s 9.4% of the time (728 of 7,783) against 4.6% (850 of 18,502) for those with their own short runs | measured, `04_predict`, `05_wait`, `10_checks` |
| E6 | Jobs short by their own runs still waited p50 25 s, p80 573 s, p90 1,251 s: the lane reorders but cannot create a slot. They hold 33% of the small jobs' wait hours; those short by their command key only hold 8% | measured, `05_wait`, `10_checks` |
| E7 | Replay, jobs short by their own runs only, at most N running beyond the ceiling, each keeping its place until it ends. N=2: total small-job wait down 26%. **N=4: down 30%** (1,546 of 5,201 hours), 30% of small jobs overbooked. N=8: down 30%. With the command-key fallback, which review round 3 removed, N=4 saved 36% (1,847 hours) and overbooked 38%: the accepted cost is 301 hours of waiting in the week | replay of 47,500 one-slot small jobs, `09_replay` |
| E8 | Same replay, the eligible jobs that had to wait (14,324): recorded p50 / p80 / p90 / p95 = 51 / 970 / 1,305 / 1,722 s. N=2: 4 / 34 / 74 / 204 s. **N=4: 0 / 3 / 11 / 25 s.** N=8: 0 / 0 / 0 / 1 s | replay, `10_checks` |
| E9 | Load added at N=4, at the runs' recorded rates (a job that runs faster has a higher peak): mean 23 core-seconds a minute (4% of the 596 in E3), p95 81 (14%), worst minute 180 (30%). It is work moved earlier, not new work | replay, `09_replay` |
| E10 | At N=4, 5% of overbooked jobs (685 of 14,050) ran past 60 s, and 58% of the pool's time was spent past that mark; mean pool occupancy 0.9 of 4. Letting a job leave the pool count at 60 s saves 1,584 hours instead of 1,546 (both 30%). In the worst hour for misses (12-26 13:00) N=4 saved 13% without that and 28% with it | replay, `09_replay`, `10_checks` |
| E11 | Jobs with no runs of their own (whatever their command key says): adding them at N=4 lowers the saving from 30% to 24% and raises the slot-hours spent past 60 s from 89 to 469, because they fill the pool | replay, `09_replay` |
| E12 | Any small job, no history test, N=4. Each keeping its place until it ends: saving 13%, added load 58 core-seconds a minute, because the pool fills with long jobs. Each leaving the count at 60 s: **saving 89%**, 70% of small jobs overbooked, wait p90 57 s, but added load mean 193 and worst 568 core-seconds a minute (E3's whole slice: 596), and 1,833 slot-hours past 60 s | replay, `09_replay` |
| E13 | If overbooked runs take longer under the extra contention, N=4 still saves 29% at 1.5 times, 28% at 2 times and 26% at 3 times their recorded length | replay, `10_checks` |
| E14 | The slot ledger already sits over its ceiling in about 0.5% of minutes (41 of 8,515; mostly 1 over, at worst more than 7), which today's rules allow after a restart or when an idle job resumes | measured, `07_binding` |
| E15 | Same replay as E7 and E8 with one live rule it left out: the lane grants nothing while its reference waiter is over 10 minutes old and RAM-blocked (section 5). That held in 17% of the minutes, and 12% of the N=4 grants fell in them. Saving / eligible jobs' p80 / p90 / p95 wait: N=2 23% / 51 / 174 / 607 s; **N=4 27% / 10 / 46 / 216 s**; N=8 28% / 0 / 16 / 140 s (re-run 2027-01-01 with the round 4 rule) | replay, `13_aged_head` |
| E16 | Cores used by an eligible one-slot job, averaged over its run: p50 0.51, p99 0.98, worst 6.06 (15 of 15,953 above 1.5). The ones that ran past 60 s: p50 0.38, p99 1.02, worst 6.06 | measured, `13_aged_head` |
| E17 | E5, E7 and E10 again, counting only the runs the daemon records. 17,606 jobs are short by their own runs (not 18,502) and 4.4% of them (768) ran past 60 s; 102 of those 768 left no recorded time (failed, killed or out of memory). N=4 saves 1,521 hours (29%, not 30%) and overbooks 13,443 jobs (28%), 629 of them past 60 s | replay, `09_replay`, `10_checks` |

E7, E8 and E13 are optimistic by the difference to E15; the decisions below use E15.
`13_aged_head` reads the live `confine.db`, so a later re-run counts a few jobs more or fewer as rows arrive and age
out: a second run on 2027-01-01 counted 2 fewer (15,951 eligible), with every percentile, saving and share unchanged.

Not established: the effect on larger jobs' wait or throughput (the replay neither slows anyone nor hands on the 153
slot-hours the overbooked jobs no longer need); what agents do once short steps return sooner; whether the lane's
memory capacity (8G within 60 s here) would have refused some of the replay's grants; how many jobs carry a
`--timeout` of 60 s or less. The replay covers one-slot jobs only. Median small-job wait rose daily over the window
(2, 5, 20, 15, 299, 70, 455 s), so a before/after comparison of raw waits will not isolate this change.

## 3. The from-scratch minimum

Solving only this problem, with nothing to reuse: let a job that measurement says is short start when the slot count
alone refuses it, at most N such jobs at a time, and count those apart so that nobody else's admission changes. That
is one flag on a lease, one extra sum, and one extra condition at the place where the lane already grants. The plan
below is that minimum plus reporting and an off switch. What it deliberately does not add: a second queue or pool
structure, a timer, a new classifier, an install flag, persisted state, or a change to the re-declare frame.

Alternatives weighed and rejected: raising R (32 to 36) hands the extra slots to whoever is first, which is long jobs
(E12). "Any small job, leaving the count at 60 s" (E12's second row) is the literal reading of the owner's words and
the largest saving by far, but it is not a bound: 1,833 slot-hours in 168 hours is about 11 long jobs running at any
moment beyond the ceiling and counted nowhere, which raises the ceiling for long jobs, not short ones. The build
therefore takes the 36% of small jobs whose own history is short (E5). Counting every job's slot by measured use is a much larger change with a smaller sure gain (section 12, D1).

## 4. The rule

**A queued small-job-lane job whose own measured history says it is short may be granted when the CPU slot ceiling is the
only thing refusing it, on a slot that is not charged to the ceiling, as long as that grant leaves at most N slots
booked beyond the ceiling (4 on this box). It keeps that overbooked slot until it ends. Every other admission decision sees the
ceiling exactly as today.**

Terms, all in slots: C = the ceiling (`cpuCeiling()`), T = the sum of `cpu` over granted leases
(`queue.cpuOutstanding`, unchanged meaning), P = the part of T held by overbooked leases, N = the bound.

- **Ordinary fit** (every waiter, suite workers and the lane's normal path included):
  `cpu == 0 || cpu <= C - (T - P)`. Overbooked leases are invisible to it, so a released ordinary slot is offered to
  the queue as today and a released overbooked slot frees nothing ordinary.
- **Overbook fit** (tried only inside the lane pass, only for a waiter the lane would grant but for CPU, and only at the
  grant: a lease that comes back later is accepted on top, section 5):
  `cpu <= N - max(P, T - C)`. The first term bounds the pool. The second stops the pool stacking on any other excess:
  after a daemon restart the flag is lost and formerly overbooked leases count as ordinary, so T - C already holds them.

### 4.1 Who is eligible

A waiter is overbooked only if all of these hold:

1. It is lane-eligible exactly as today (`laneEligibleLocked`): job-level, not exclusive, no VRAM, booking at most the
   lane's job maximum (1G), `cpu` at most 2, the lane on.
2. **Its own history is measured short**: P80 wall of its recent non-OOM runs at most 60 s, over the runs of its exact
   signature (this command line in this repository) and nothing else, and only if no value in that signature is
   redacted. The expression is the wall-time half of today's
   `classifyFastWaiter` test, so no new classifier is built, but the lane's fallback to the command key does not apply
   here. `--label` set that key, so with the fallback one run of `--label quick -- true` made any new command
   labelled `quick` count as measured, and `--label "git status"` borrowed a family with no run at all (review round
   3). Reading only own runs removes that class, for derived keys too. (Since AIRA-447 a label sets no key at all.) Cost: E7. The signature is the stored command
   line, in which secret-looking values are redacted (AIRA-418), so command lines that differ only there share one
   history: a run of `make test TEST_KEYS=fast` made `TEST_KEYS=slow` count as measured (review round 4). Such a
   signature never qualifies (`runner.SignatureHidesAValue`): 261 of the window's 62,196 runs. A `--timeout` of 60 s or less
   keeps its lane meaning but does not qualify on its own: it is a declaration, the replay did not include it, and the
   owner's rule is that a flag never classifies.
3. It has `cpu >= 1`. A `cpu == 0` job needs no slot (see I3).
4. The lane pass reached it: not gated by an exclusive drain or hold, not behind a `--front` job, the lane's memory
   capacity has room, and its RAM and VRAM fit. Only `cpuFits` may be false.
5. Guard G still holds for the reference waiter, unchanged.

What "its own runs" are, exactly: the newest 20 recorded jobs with the same repository identity and the same signature.

- **Recorded** (`shouldRecordConfinePeak`): a run that exited 0, or one that exited with an error and used over 1 GiB. A
  killed run is not recorded; an out-of-memory run is, but its time does not count. So a small check that always
  exits 1 is never overbooked, however often it runs.
- **Not compared**: the working directory, the environment, the content of a script, and the confine flags `--cpus` and
  `--no-cpu-env`, which are not part of the command line. `--delegate-ram` is compared: a suite parent's history is its
  own, apart from the same command run without it. `make test` in two directories of one repository, or a rewritten
  `./run.sh`, share a history: the same program with the same arguments. The harm is a long job on one of N extra
  slots, which the bound holds.
- **Outside a repository**, and where git did not answer, every directory has the same identity, so a command line has
  one history for all of them (about 5% of eligible jobs, by the round 4 review; D11).

A job with **no history is not overbooked** (E11: less saved, for five times the slot-hours past 60 s), and neither is
one whose command family has history but which has no recorded runs of its own. It uses the lane as today, and its
first recorded run gives it a history. A history read that fails leaves the job unmeasured, so it is not overbooked either: unevaluated
is never a pass.

### 4.2 The bound: N = C / 8, at least 1 (4 slots here)

Counted in slots (a lane job can charge 2), not jobs. Why 4 here: with the aged-head rule in the replay (E15) N=4
takes nearly all the benefit (27% of 28%) and brings the eligible jobs' p90 wait to 46 s, against 175 s at N=2; N=8
adds one point and 15% more worst-case load (207 against 180 core-seconds a minute). No N brings p95 under a minute.
The default ships to every install, so it is derived from the ceiling rather than fixed: 4 of 32 here, 1 of 8 on a
4-core box, where a fixed 4 would be half the ceiling again. A bound in summed measured cores gave the same saving
within a point, with a lower peak (125 against 180 core-seconds a minute), but needs a second input per job: deferred
(D6).

### 4.3 When an overbooked job turns out long

It is never killed and never moved. It keeps its overbooked slot until it ends and so blocks one place of further
overbooking. This is the fail-safe choice: a misclassified job can only switch the feature off for a while, which is
today's behaviour. It takes no ordinary slot while the daemon runs; after a daemon restart it holds one until it ends
(section 5). E10 prices it: 38 hours of waiting over the week, and a bad hour when several long ones coincide. History
corrects itself: P80 over the newest 20 runs stops calling a command short once 5 of them ran long (2 of 5, or 1 of 1,
for a command with less history). That holds only for long runs that are recorded: one that fails, is killed or runs out
of memory leaves no time (102 of the 768 in E17). Moving a long job onto the ordinary ledger at 60 s is deferred (D2), because it
needs a time-dependent ledger and lets a long job consume an ordinary slot ahead of the queue.

Auto-resize must not undo the bound: an overbooked lease is exempt from the idle CPU downgrade. Its slot is not on
the ordinary ledger, so downgrading it frees nothing for others; it would only open a pool place that the rebound
(which checks no ceiling) then takes back, leaving N + 1.

### 4.4 Owner switch

One daemon environment value, read once at start like the lane's own:
`AIRA_DAEMON_SMALL_LANE_CPU_OVERBOOK` = `off`, or a whole number of slots from 1 to 64. Unset means C / 8, at least 1
(the owner decided default on). A number is kept, not only `off`, because section 10 may set N to 2; 64 only catches a
mistyped value and is not tied to C, so a box that loses cores still starts. Anything else refuses to start with `E_CONFIG_INVALID`; nothing is clamped. It is inert when the
lane is off or in CI mode. Set it with a systemd drop-in and a daemon restart, as `AIRA_DAEMON_AUTO_RESIZE` is; the
startup line and `aira confine --list` (while the lane's ledger is established) print the live value. No install flag
yet (D5), and no `aira install --status` line: with the variable unset, which is the normal case, that line could only
say `unevaluated`. Two corrections in this
change are not behind the switch, because they repair today's behaviour: the `cpu == 0` fit (I3) and the wait line's
reason for a ledger over its ceiling (section 6).

## 5. How it composes

| With | Behaviour |
|---|---|
| Queue order | The lane walks the slice produced by the one ordering function (`admitOrderLocked` today), whatever tiers it holds. Overbook places go to eligible waiters in that order. This change does not touch ordering code |
| `--front` | Absolute, as today: a pushed reference marks every other lane candidate `pushed`, so nothing is overbooked past it. The pushed job itself may be overbooked if it is eligible |
| `--priority`, session tiers | Order only. A LOW session's proven-short job may still be overbooked, as it may use the lane |
| Lane memory limits | Unchanged and still required: capacity x, job maximum, 60 s lease age, Guard G. Overbooking relaxes no RAM or VRAM rule; the two-horizon ceiling holds |
| Aged reference | The lane still shuts when a 10-minute-old reference is RAM-blocked or fits. No lane pass means no overbooking |
| aitest workers | Never overbooked (a sub-reservation is not a lane job). They see the ordinary fit, so they neither gain nor lose slots. A fitting worker still makes the lane yield the whole pass, judged against the ordinary ceiling |
| Suite parent | An ordinary job: a measured-short `--delegate-ram` parent may be overbooked; its workers still need ordinary slots. So the pool can fill with parents that only wait for their workers. At most N, and section 10 measures it |
| Exclusive drain or hold, restart freeze | Gate overbooked grants as they gate every lane grant |
| CI (ci-shim) mode | Off, because the lane is off there. Only the two corrections of section 4.4 reach it |
| Up-front refusal | A request above C is still refused with `E_ADMIT_TOO_LARGE`. N never widens it |
| Fair share | Owner weights count an overbooked job's `cpu` like any granted job's. Unchanged |
| Daemon restart | Clients re-declare the same frame. The lease returns as an ordinary lease with its `cpu`; the flag is not in the frame and is lost. T may then sit up to N over C until those jobs end (94% within 60 s), new overbooking is held back by the same amount (section 4), and ordinary admissions wait, which is today's rule for a ledger over its ceiling. The bound holds against the ledger as the new daemon knows it. Survivors re-dial every 500 ms and new admissions are frozen for 2 s, so they are normally counted before the first grant. One that returns later is accepted unconditionally, as today: N new grants plus N late, formerly overbooked leases make an excess of up to 2N, and late ordinary survivors add to it as they did before this change. Nothing more is overbooked until the excess is back under N |
| Live re-declare (connection lost, daemon still up) | The lease keeps its mark and its granted `cpu`, whatever `cpu` the frame carries: nothing checks the frame, and a larger value would lift P over N |

## 6. Truthfulness

A job on an overbooked slot says so on every face, and a slot total above the ceiling always carries its reason.

- `aira confine --list`: the row's reserve cell gains `overbook` beside `small`; JSON row `cpu_overbooked: true`. The
  lane line gains `; 2 of 4 extra CPU slots in use by short jobs`.
  The reply keeps `cpu_outstanding_cores` as T (everything booked) and gains `cpu_overbooked_cores` (P) and
  `lane_cpu_overbook_limit` (N; absent when off).
- `aira confine --dump`: a queue row keeps `cpu_outstanding_cores` as T and gains `cpu_overbooked_cores` (P); a waiter
  row gains `cpu_overbooked`.
- Recorded history: `confine_memory_samples.cpu_booked` and `confine_admit_observations.all_booked_cpu` stay T. So
  `cpu_booked >= cpu_total`, the test in `07_binding.py`, no longer means the ordinary slots are full: that is
  T - P >= C. No column is added; `12_live_check.py` rebuilds P from the journal lines and the run history.
- Wait line: `CPU slots: 36 of 32 booked, 4 of them by short jobs on extra slots (limit 4)`. When T - P is itself
  above C (restart, idle resume, a lowered R; E14) it says so: `... over the ceiling: a job kept across a daemon
  restart or resumed from idle is never refused its slots`. That case prints no reason today.
- Trailer: `slot=overbooked` after `admission=`, only for such a job. The grant payload gains one `omitempty` boolean
  for it. The re-declare frame does not change.
- `aira top`: `overbook` in the reservation cell, after `lane`. It stays when `lane` goes after 60 s. The Alloc view's
  footer adds `; 4 of the CPU slots are extra ones beyond the ceiling, held by short jobs`. The trends chart is the
  exception (D10).
- `--tsv` and `--filter` (AIRA-437) read `cpu_overbooked` like any other field. A row whose CPU time is unreadable
  carries the marker `cpu`, which names `cpu_usage_usec` only: `runner.ConfineMarkerFields` (AIRA-442) lists each
  marker's fields, so a marker never reaches a field that only starts with the same word.
- Blocked token: a proven-short waiter refused because the pool is full is named `cpu` by the main walk, which is
  true: the ceiling and the pool both refused it. No new token.
- Daemon journal: the lane grant line gains `overbook=<0|1> pool=<P>/<N> cpu=<T>/<C> scope=<id>`. The startup line
  gains `cpu overbook <N>|off`.
- aitest's probe (`AvailableCPU`) reports C - (T - P), the figure its workers will be judged against.
- Guidance (`ConfineSmallLaneGuidance`, the limits guide, `docs/guide/confine-and-aitest.md`): say that a job whose
  own runs were short may start on one of a few extra slots, which runs count (section 4.1), and that nothing can be
  passed to ask for it. The same
  edit removes the stale sentence "Proven-short jobs may expand into unclaimed free RAM under a safety floor" (no such
  code exists) and corrects "a job still needs room under the ceiling and a CPU slot", which this change makes untrue.

## 7. Code shape

All in `internal/daemon` unless stated; identifiers must avoid the strings `cpuslots_removed_test.go` bans.

1. `admitWaiter`: `shortMeasured bool`, set at enqueue from the exact-signature statistics only, by a helper
   extracted from `classifyFastWaiter` (the same expression; the lane passes it the family's when there are no own rows), and false when the signature hides a redacted value; `cpuOverbooked bool`, set in the lane pass before `grantWaiterLocked`, never cleared.
2. `rederiveLedgerLocked` also sets `queue.cpuOverbooked` (as it sets `queue.supervisorJobs`): no call site changes,
   the single writer stays single.
3. The one fit (`admitFitWithRampLocked`) and the probe (`AvailableCPU` in worker_admit.go) use T - P; the fit gains
   `cpu == 0 ||`.
4. `smallLanePassLocked`: where `!fit.all()` continues today, try the overbook fit when RAM and VRAM fit; Guard G
   and the grant bookkeeping below it are shared. The sub-reservation yield and reference checks above are untouched.
5. Not built: `populateAdmitPeakStats` keeps skipping its lane history read for a `--timeout` of 60 s or less. The
   history is read anyway for every job that leaves `--cpus` out and is not a service, so the skip reaches only a job
   that pins `--cpus` and its reserve and declares a short timeout. It stays unmeasured, so it is not overbooked.
6. `applyAutoResizeCPULocked`: return early for an overbooked lease. The live re-declare leaves its `cpu` alone.
7. Config parse beside `smallLaneConfigFromEnv`.
8. Reporting per section 6 (`internal/runner` reply and trailer, `cmd/aira/main.go`, guidance in `internal/core`).

`feat/top-eta-tiers-mouse` also edits `admitWaiter`, `newEstablishedWaiter`, the waiter literal in
`enqueueAdmitInternal`, `admitSliceSnapshotFor` and `confine_manage.go`: expect textual conflicts there, none in meaning.

No schema, no persisted state, no frame change, no change to `admitOrderLocked`, `admitCouldFitBesideLocked`, the
up-front refusal or the worker claim refusal. Expected size: about 120 lines of Go outside tests.

## 8. Invariants and the tests that pin them

Each test names what it would catch, and cites the invariant (I1 to I11) it pins in its `verifies:` line. Existing lane tests build waiters with no measured history, so they stay as
they are; that T1b (32 of 32, nothing granted) still passes unchanged is itself the pin for "unmeasured is never
overbooked". `TestLaneOverbookDerivedProperty` is a random walk of its own, with CPU as the binding resource, that
asserts I1, I2, I6 and I11; T19 (where RAM binds) is untouched. The tests are in
`internal/daemon/small_lane_overbook_test.go`. `laneServer` ships the switch on, so every existing lane test runs with
it on, and `TestSmallLaneTestsHoldWithOverbookOff` runs them again with it off. The bound is also tested over real
connections with 40 concurrent arrivals, and a pool place is shown to come back on every way out.

| # | Invariant | Test (new unless named) | Catches |
|---|---|---|---|
| I1 | P <= N, and an overbook grant never leaves T above C + N | O2: N=4, six eligible waiters at 32 of 32: four granted, then one more per overbooked release; with `cpu` 2 jobs, two | a count of jobs instead of slots; off-by-one |
| I1 | After a restart the leases that are back count against the bound, and late ones hold further grants back (section 5) | O6: a fresh server with established leases at 34 of 32 grants at most 2 overbooked; at 36, none; a re-declared overbooked lease is accepted, unflagged, and counted in T; four that return after the pool refilled give 40 of 32, and the next grant waits for 35 | a gate on P alone (N more on top of an excess already known) |
| I1 | No client can lift P over N | a live re-declare of an overbooked lease with `cpu` 9 leaves P as it was | the unchecked frame value |
| I1 | The bound survives auto-resize | O7: an idle overbooked lease keeps its `cpu` through the downgrade pass; an ordinary lease's rebound that lifts T - C shrinks the overbook room | downgrade, refill, rebound giving N + 1 |
| I2 | Ordinary waiters and workers see only the ordinary ledger | O4: pool full (36 of 32); one ordinary lease ends; the queued head and a queued suite worker are granted in that pass; probe `AvailableCPU` reads 0, not -4 | the fit using T: small arrivals refill the excess and long jobs starve |
| I2 | An overbooked release frees no ordinary slot | O5: pool full; an overbooked lease ends; the ordinary head stays blocked on `cpu` | P counted on one side only |
| I3 | A `cpu == 0` job is never blocked by CPU | O11: ordinary ledger 2 over C; a 0-slot waiter with RAM room is granted and not named `cpu` | `0 <= negative` refusing services after a restart |
| I4 | Eligibility is measured history only | O3: at 32 of 32, not granted: no history; `--timeout 30s` alone; P80 61 s; a short command key and no runs of its own. `TestLaneOverbookReadsItsOwnRunsOnly`, through the real history store: a derived family does not count (labels: `TestALabelDecidesNothingAtAdmission`, AIRA-447); the same command line with one short run of its own is granted. `TestLaneOverbookIgnoresAHistoryOthersShare`, same path: a run that differs only in a redacted value (option, assignment, shell string, URL login), three runs of one redacted signature, a redaction past rune 512 of the signature (read from the request, not the waiter's bounded copy), one in another repository and one that ended in OOM do not count. `TestSignatureHidesAValueWheneverRedactionChangesIt`: no redaction goes unnoticed. Granted: P80 60 s; a measured-short job that also has `--timeout 30s` | provisional, declared or family-judged jobs overbooked; the skipped history read |
| I5 | Order, `--front`, gates | O9: pushed reference, exclusive drain, hold, restart freeze, a fitting sub-reservation, an aged RAM-blocked reference: no overbook grant in each. O10: one place left, two eligible waiters: it goes to the first in the ordering function's own output (expected order taken from that function, not a tier list) | the lane walking its own order; a gate bypassed |
| I6 | No RAM or VRAM relaxation | O8: eligible job at 32 of 32 whose RAM does not fit: not granted, named `ram`; lane capacity full: `full`; Guard G refuses: `kept`. T19: the two-horizon ceiling at every grant | overbooking past a memory rule |
| I7 | A sub-reservation is never overbooked | O9: a worker at 32 of 32 with pool room waits. T26 unchanged | workers gaining the extra slots |
| I8 | The switch reaches the daemon: Serve applies the parsed value to the field the lane reads | the AIRA-116 table row, and its guard, which now also sees a field assigned straight from a two-result call | a rollback switch that does nothing |
| I8 | Off is today, and so is CI mode (both but for section 4.4's two corrections) | O12: with `off`, with the lane off and in ci-shim nothing is granted at O1's state and P stays 0; the existing lane tests pass with it off; parse table (unset at four ceilings, `off`, 1, 64, 0, 65, -1, `4G`, padded) | a leak when off; a silent clamp |
| I9 | Hard ceiling keeps its meaning | `TestS5CPUOverCeilingRefusedNeverEnqueues` and worker_admit_test.go unchanged: a request for C + 1 is refused with pool room | N widening the refusal |
| I10 | Every face tells the truth | O13: flag on exactly the overbooked rows; `cpu_overbooked_cores` equals P; wait line text for both cases in section 6; trailer facet only when granted so, read from the status a whole launch returns; journal line. Alloc footer clause. Guidance keyword test on every face, and the own-runs wording on the skill and the docs guide | a job overbooked without saying so; T above C with no reason |
| I11 | Single writer, signed ledger | the random walk: after every step T and P equal an independent walk | a second writer of the sums |

A committed mutation check (`docs/dev/aira-438-mutation-check.py`, on the AIRA-350 model) applies at least: fit uses
T; gate drops `T - C`; gate drops P; eligibility accepts provisional; eligibility accepts a bare timeout; eligibility accepts the command key; eligibility accepts a redacted history; auto-resize
exemption removed; flag set after the grant's re-derive; overbook when RAM does not fit; the switch parsed and dropped,
or replaced by the default; the trailer's status field dropped; a re-declare that sets `cpu`. Each must fail a named test.

## 9. Risks

| Risk | Assessment |
|---|---|
| Long jobs starve | In slots: excluded by I2, since overbooked leases are outside the ledger long jobs fit against. In real CPU: at most N more short jobs run, each new job starting at `cpu.weight` 100 against 10 for old jobs. E9 puts the load at 4% mean and 14% at p95; the true cost to long jobs is not measured (section 10 reports it) |
| Worst case in cores | N bounds slots, not cores: no `cpu.max` is set. Four misclassified jobs use about 1.5 cores typically and about 4.1 with each at its p99 (E16). Four at the worst ever seen (6.06) would want 24 of the box's 16, held back only by `cpu.weight` ageing from 100 to 10 over 30 minutes. The replay's worst minute is 3.0 cores |
| Oscillation | None by construction: no timer, and a lease's flag never changes after its grant. The pool is a counter |
| A misclassified long job | Holds one of N places until it ends; four at once suspend overbooking, which is today's behaviour (E10: 5% of grants, 58% of pool time, already inside the 30%). It takes an ordinary slot only if the daemon restarts under it (section 5). History corrects within 5 long runs that are recorded (section 4.3) |
| After a restart | The ordinary ledger is up to N over C until formerly overbooked jobs end (the total up to 2N with late survivors, section 5); ordinary admissions wait. Bounded, self-clearing, and reported (section 6) |
| Splitting work into short commands to ride the pool | Bounded by N and by the lane's memory capacity; each piece still needs a short measured run of its own |
| Earlier starts raise memory pressure | No memory rule is relaxed (I6) |
| The saving is smaller live | E15 already takes E7's 30% to 27%. The replay also ignores slowdown (E13: still 26% at 3 times) and the lane's memory capacity. Section 10 decides |

## 10. First week: check and decision rule

The class minimum asks for observe-then-enforce. The owner decided default on, so the replay (section 2) stands in
for the observe stage; this is a recorded deviation for the plan gate to accept or refuse. The build commits
`docs/dev/aira-438-lane-cpu-overbook/12_live_check.py` (journal grant lines and run history; aggregates only) and it
is run after 7 days live. The rule, written before the data. Read the first two rows with the share of queued minutes
in which the lane is shut by an aged RAM-blocked head, which the script prints: 17% over the window, but 36% over the
last day before the build. A high wait there is not N's doing.

| Reading | Expected | Action if not |
|---|---|---|
| Eligible waiters' p80 wait | about 10 s (E15: 10 s); more as the lane is shut more | above 300 s: find what refuses them (lane shut, pool full, lane capacity, Guard G) before touching N |
| Share of queued minutes with the pool full, and share of pool time held by leases older than 60 s | under 25% full | above 25% and long leases hold over half: build D2; do not raise N |
| Share of pool time held by `--delegate-ram` suite parents | not known; no threshold alone | pool full above 25% and parents hold over half: exclude them (their signature marks them); do not raise N |
| CPU-seconds used by overbooked runs against the slice total | about 4% | above 10% over the week: set N to 2 |
| Wait of jobs booking over 1G | reported with its daily trend; no threshold (section 2: the trend confounds it) | owner judgement |

## 11. Rollback

Set `AIRA_DAEMON_SMALL_LANE_CPU_OVERBOOK=off` in a drop-in and restart the daemon. Running jobs are not touched:
they re-declare and return as ordinary leases, and I8 pins that `off` is today's behaviour (the two corrections in
section 4.4 stay). Reverting the commit is
equally clean: nothing is persisted, no schema or frame changed, and an older client ignores the grant's extra field.

## 12. Deferrals

| # | Not built | Evidence and trigger |
|---|---|---|
| D1 | Counting slots by measured use for all jobs | E3: 30.9 slots held for 9.9 cores used. But half the low-use slots are starved, not idle, so reclaiming quiet ones yields under 3 slots on average, and the daemon already frees slots idle for 2 minutes. A separate owner decision |
| D2 | Moving an overbooked job to the ordinary ledger at 60 s | E10: 1,584 against 1,546 hours, and 28% against 13% in the worst hour. Trigger: section 10, pool-full reading |
| D3 | A small allowance for jobs with no history | E11. Trigger: none planned |
| D4 | `--timeout` of 60 s or less as a qualifying override | Not measured: the history has no count of such jobs. Needs that count first |
| D5 | An `aira install` flag for the bound | Trigger: the owner changes the value a second time |
| D6 | The bound as summed measured cores | Section 4.2. Trigger: the CPU-share reading in section 10 above 10% while N=2 loses the benefit |
| D7 | A stricter classifier | Stricter tests miss less and cover less: "at least 3 runs, all under 30 CPU-seconds" stays under its threshold 99.0-99.5% of the time (`04_predict`) but saves 24% at N=4 (`09_replay`). Trigger: misses dominate after D2 |
| D8 | The lane's existing head starvation on CPU (a reference blocked only on CPU never shuts the lane) | Unchanged here. Overbooking should reduce it, since proven-short jobs stop taking freed ordinary slots; not measured |
| D9 | The lane's own proven-short class can still be reached through a label-keyed family (`--label` sets the command key, and the lane falls back to that key's history): a separate owner decision | Closed by AIRA-447: the command key always comes from the command line, so a label keys no history and moves no admission decision. The lane's proven-short class may still read the family of the same program and subcommand, a measurement of that command line's program, except where the program is a launcher (`nice`, `uv run`, a wrapper script): AIRA-448, held |
| D10 | The trends chart (`CPU slots reserved` against `CPU slots in all`) does not say that the excess may be extra slots | Its samples hold T only (section 6, no column added). Trigger: the owner asks why the line passes the ceiling |
| D11 | Not judging a job by the history that directories without an established repository share: one outside any repository (`repo` "none") or one git did not answer for (`repo` ""). The run-time estimate already refuses both (`estimateRunFor`) | A separate owner decision; one condition beside the redaction one. Until then the guide says it |

## 13. Process

Admission class: plan review by Sol or Astra plus one independent Claude lineage, with the standing questions "what
can be removed while still solving the problem?" and "is `T - P` the right ledger for every reader?"; Fable as plan
gate; Opus build, TDD, embedded mutation self-review; external build review rounds 1 to 4; green `make ci` including
race. Expected yield: section 2, E7 to E9. Reviewers work in a throwaway detached worktree.
