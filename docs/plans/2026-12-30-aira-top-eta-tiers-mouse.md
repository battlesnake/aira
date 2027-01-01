# aira top: typical run time, five session tiers, tiers screen, mouse, allocation and statistics

Status: BUILT, IN REVIEW, revision 2 of 2026-12-30 (after plan review round 1). Ticket: AIRA-434. Read against
`origin/master` at `022645dd`. Built on `feat/top-eta-tiers-mouse`: stages 1, 2a, 2b and 2c together; stage R (part 2)
is not built. Measurement record and its script:
[`docs/dev/2026-12-30-top-eta-tiers/`](../dev/2026-12-30-top-eta-tiers/results.md). This is part 1: tiers, run-time
estimates, the Tiers screen, mouse and small improvements. Recording, the Alloc screen and the Stats screen (requests
F and G) are [part 2](2026-12-30-aira-top-alloc-stats.md), split off at revision 2 to keep each file within the cap.

## 1. What the owner asked for

**A.** `aira top` shows an estimated total duration next to AGE, from history for the same project and command.
**B.** Five session priority levels instead of three. **C.** A screen showing what is marked at each level, so marks
are easy to see and move; it also lists sessions seen in the last 24 hours that have no work now, and shows session
name, repository and harness. **D.** Mouse support, drag and drop included. **E.** Other improvements to `aira top`.
**F.** CPU, RAM and VRAM allocations by repository and session, linear or log scale. **G.** A statistics screen:
utilisation, admission, queue depth, delays.

Two settings exist and stay separate: the SESSION TIER (the owner's, per session, stored by the daemon) and the per-job
`--priority high|normal` (the agent's, per launch). Tiers stay the owner's: no MCP tool and no Skill action.

## 2. Evidence

"Read": the code was opened at the commit above. "Measured": taken on this machine on 2026-12-30. "Reviewer": taken
read-only on the live database by the plan reviewer and reported here, not re-run.

| # | Finding | Status |
|---|---|---|
| E1 | The tier vocabulary is written out by hand at each site that uses it (over a dozen): a daemon enum with three switches (`internal/daemon/session_tiers.go:34-73`), `var buckets [6]` (`admit.go:558`), the validator text, the core enum and usage, a SQL `CHECK (tier IN ('high','low'))` (`store.go:1601`), and a list renderer that loops over `{High, Low}` only (`cmd/aira/main.go:3946`), so a new level would be stored and ordered but never printed | read |
| E2 | Queue order has one comparison site, `admitOrderLocked` (`admit.go:556-600`): `--front` pushes, then bucket = 2 x tier rank, plus 1 for a normal-priority job, minus one tier per 20 minutes waited with a floor at bucket 0, then fair share inside a bucket. The small-job lane, the head rule, the listing and the observer all walk that order; `waiterTier(...).rank()` has one caller | read; reviewer agrees |
| E3 | `initConfineDB` re-runs `CREATE TABLE IF NOT EXISTS` whenever the stored version differs and has no per-version step (`store.go:1288`), so the existing table keeps its two-value CHECK. An older binary that opens the database sets the version back. Inserts name their columns, so an added nullable column does not disturb an older binary | read |
| E4 | 24 marks are stored (17 high, 7 low). 7 have a job now, 2 more were seen in the last 24 h (run history or board), 15 were not, and 4 of those appear nowhere in the run history. A mark never expires and counts toward the cap of 64 | measured |
| E5 | The daemon already reads each job's last 20 recorded runs at admission (`readAdmitPeakStats`, `admit.go:1799`), keyed by repository and exact redacted command line. It reads the command family only when the exact history has under 3 runs and no OOM (`admit.go:1822`). Each row has `wall_ms` (grant to exit, no queue wait). The history holds successful runs, OOM kills, and failed runs whose peak passed 1 GiB (`shouldRecordConfinePeak`, `confine_linux.go:3451`), with no exit code to tell a failure from a success. Only an 80th percentile is computed today | read |
| E6 | AGE counts from launch, so it includes queue wait. The list record carries no run-start time; the daemon holds one (`grantedAt`), except for a lease re-declared after a daemon restart | read |
| E7 | Replay over 97,982 top-level runs, at least 5 clean past runs required: 17.1% have a tight history (90th over 10th percentile at most 2), 9.9% a moderate one (at most 4), 11.6% a wider one, 61.4% too little. Within 2x of the median: 95.7% (tight), 81.9% (moderate), 42-57% (wider). Inside the 10th-90th percentile range: 66.6%, 70.0%, 71-76% | measured (proxy key) |
| E8 | Runs that outlast the history's 90th percentile: 19.1% (tight) and 16.9% (moderate) overall, about 24% among runs of 30 s or more. In the wider bands, for runs of 120 s or more, 52-59% outlast it and only 40-48% land inside the range. A past range is not an upper bound | measured |
| E9 | The family fallback is poor for duration unless its own spread is small: runs only the family can serve have 85% median error (reader's replay). Limited to spread at most 4 it supplied 4,613 of 26,500 estimates, under a rule looser than admission's (family whenever the exact key had under 5 runs), so that is an upper bound | measured |
| E10 | 39 sessions finished a confined run in the last 24 h (25 Claude, 10 Antigravity, 2 Codex, 2 without a harness prefix); 21 of them used two or more repositories. 19 owners have a job now | measured |
| E11 | The message board saw 102 agents in 24 h, all with a harness prefix; 72 of them ran no confined job. Adding them would nearly triple the list | measured |
| E12 | A session's name is the tmux window name, read live from the supervisor's environment for running and listed queued jobs and never stored. A repository is stored as a 16-digit hash with no name. The harness is the owner prefix (`cc-`, `agy-`, `codex-`, `oc-`; `runner/session_owner.go:35`) | read |
| E13 | The list reply carries at most 64 queued rows (`confine_queued.go:28`), so the session roll-up (`S`) undercounts: it summed to 64 with 172 queued, and a session queued beyond row 64 cannot be tiered from `aira top` | reader, live |
| E14 | No product code calls `EnableMouse`. tview 0.42 gives click-to-select and wheel scrolling in tables once it is on, and `Application.SetMouseCapture` sees every down, move, up, click and wheel action before any widget | read |
| E15 | `render()` refills the table of every view on every tick and keypress, not only the active one (`cmd/aira/tui.go:525-541`) | read |
| E16 | After a refresh the highlight stays on the same row number while the remembered job id (`SelectedID`) stays on the old job, so `f`, `t` and `e` can act on a job other than the highlighted one (`tui.go:759`, `tui_controller.go:783`) | read, not provoked |
| E17 | Recorded once a minute for 30 days and read by nothing: memory available, slice use, booked bytes, booked CPU, queue depth (`confine_memory_samples`, 8,101 rows since 2026-12-25). Per run: wait, run time, wait reason, outcome, booked against peak (`confine_runs`) | measured |
| E18 | Not recorded anywhere: the tier or `--priority` of a run, small-lane grants, `--front` uses, CPU actually used over time, any VRAM figure over time, memory-watchdog actions (they go to project journals or the log) | read, measured |
| E19 | Reading a 7-day window took 151 ms for the samples and 173 ms for 62,775 runs; 24 h took 30 and 11 ms. Wait time, median and 90th percentile: last hour 35 and 48 min, 24 h 6.6 and 29 min, 7 days 26 s and 21 min | measured |
| E20 | `confine_runs` already stores `owner`, `repo` and `ended_at_ms` for every run, with the index `confine_runs_owner_ended` (`store.go:1560-1599`). It keeps 14 days or 100,000 rows (`confine_runs.go:16-17`); at the rate of E19 the row limit comes first, after about 11 days. On the live database: 39 owners in 24 h, 71 owner and repository pairs in 0.07 s; the latest row of all 256 owners in 0.5 s, unoptimised | read; timings: reviewer |
| E21 | The daemon builds the list (`daemon/confine_manage.go:215`). Every running row and every listed queued row carries `cwd`, read from the supervisor's `/proc` entry; the launcher hashes that same directory with `runner.RepoIdentity` (one git call, capped at 3 s). `ConfineRecord` has no repository field. A run report is sent when a job ENDS, and the daemon refuses a report field it does not know (`daemon/confine_runs.go:47`) | read |
| E22 | `dispatchTopAction` silently drops a request while another is in flight (`tui_inline.go:123-126`). The list is re-polled only while `state.Active == viewTop` (`tui_controller.go:633` and the end of `onTUIFetchResult`). The keys of `aira top` are arms of one `switch key` in `onTUIKey`, which nothing can enumerate | read |

Not established: accuracy with the real stored signature (the replay used the redacted, truncated preview in
`confine_runs`; the reader's cross-check on true signatures gave 70% within 2x); accuracy over the history as
admission stores it, which includes failed runs that peaked above 1 GiB while the replay used clean runs only (the
reviewer's replay with them: 2,172 such runs; 381 of 4,551 estimates for runs of 120 s or more had one in the window;
94% still within 2x); coverage under admission's real family rule (E9); mouse behaviour in Windows Terminal (general
knowledge only); how often a tmux window is renamed during a session.

## 3. Shape of the build

**Shared pieces, each built once.** (1) One tier table in `internal/runner`, from which every other site derives.
(2) `aira top` becomes views of the existing tab framework: `1` Jobs and `2` Tiers here, `3` Alloc and `4` Stats in
part 2. Only the active view is rebuilt and drawn; the one-second list poll runs while ANY top view is active (today
only in Jobs, E22) and `p` pauses it in all. The project TUI (`aira tui`) keeps its single Top tab, the Jobs view.
(3) One key table per top view, `[]topKey{Key, Label, Action}`: `onTUIKey` looks the key up there, and the key bar
and the mouse hit map are drawn from it. (4) One mouse entry point, `onTUIMouse`, a pure function beside `onTUIKey`,
fed by a hit map built at render time; no widget gets its own mouse code. (5) No new table: a session's name and a
repository's name are two nullable columns on the run history the daemon already keeps (E20).

**Deleted.** The daemon's `sessionTier` type and its three switches; the `[6]` literal; the two-name loop in the list
renderer; hand-written three-name strings; the top-view arms of the `switch key`; the palette (`:`) and execute (`x`)
keys in project-less `aira top`, which open things that cannot work there; drawing of inactive views (E15); in part
2, the `S` session roll-up. Against revision 1: the `confine_sessions` table with its upsert, overwrite rule and
prune; the bulk clear key `X`; the `varies` display case; three improvements moved to a later ticket (E-5, E-7, E-9).
Design item D3 of the 2026-11-27 tier spec ("LOW waits, no promotion") is struck: the code ages waiters.

**Stages.** One ticket, six pull requests, each shippable alone and each one reviewed change.

| Stage | Contents | Review class | Agent time |
|---|---|---|---|
| 1 | Part B: tier vocabulary, queue order, stored marks | admission order and stored state: full two-loop, external review | one session |
| R | Part 2: values recorded for the Stats screen, straight after stage 1 so they accumulate before it ships | write-only telemetry from the admission recorder: its own small review | under one |
| 2a | E-1 as the first commit (it fixes a wrong-target action), E-2, E-4, E-6, E-8, then part A | daemon waiter and list reply; no admission decision | one |
| 2b | View framework and key table; the Tiers screen with its list fields, report fields, columns and verb | store and wire | one to two |
| 2c | Part D: mouse, including drag | TUI only | one |
| 3 | Part 2: the Alloc and Stats screens, and with Alloc the removal of the `S` roll-up (E-3) | read verbs | one to two |

## 4. Part B: five session tiers

**From-scratch minimum.** An ordered list of five names with `medium` as the unmarked default, one function from a
name to its place, and a queue that sorts by that place. Everything below derives from the list.

**4.1 Names: `highest`, `high`, `medium`, `low`, `lowest`.**
- The three existing words keep their meaning and their order relative to each other, so the 24 stored marks, the
  documentation and habits stay true. The two new words order themselves: nobody needs a legend to know that
  `highest` is above `high`.
- Rejected: numbers 1-5 (is 1 the top? and they would collide with the number keys that switch views); `urgent` and
  `background` (they promise behaviour a tier does not have: a tier only orders the queue, it never pre-empts and
  never waits for an idle machine); `critical` and `bulk` (same objection).
- `medium` is never stored: a session with no mark is medium. Setting a session to `medium` removes its mark.

**4.2 One type, one ordering function.**

```go
// internal/runner/session_tier.go: the ONE definition. The value is the offset from the default.
type SessionTier int8 // zero value = medium, so a missing map key reads as medium
const (SessionTierHighest SessionTier = iota - 2; SessionTierHigh; SessionTierMedium; SessionTierLow; SessionTierLowest)
var sessionTierNames = [...]string{"highest", "high", "medium", "low", "lowest"} // index = Rank()
func SessionTiers() []SessionTier                  // best first
func (t SessionTier) Rank() int                    // 0 for highest .. 4 for lowest; String() is the name
func ParseSessionTier(text string) (SessionTier, bool)
func (t SessionTier) Step(delta int) SessionTier   // clamped; the move keys of the tiers screen
```

Derived from it, with no second list anywhere: the daemon's table and order (`daemon.sessionTier` is deleted), the
bucket count `2*len(SessionTiers())`, the validator and its message (`confine_manage.go:698`), the core enum and usage
strings (`core.go:1873-1875`, `cmd/aira/main.go:2823`), the SQL CHECK, the `confine --list` line (every non-default
tier), the TUI picker and bands, and the generated guide text (`skill.go:363`). Three more sites would go stale
without failing a test today, and the build changes them: the load error "is not a valid high or low mark"
(`session_tiers.go:119`), the order comment at `admit.go:551`, and the literal `"medium"` at `tui_top.go:1400` and
`:1631`, which becomes the default tier's name taken from the list.

**4.3 Queue order and aging.** Unchanged in form: `--front` pushes first, then bucket = 2 x `Rank()` + (1 for a
normal-priority job), ten buckets instead of six. Aging keeps its rule: one tier (two buckets) per 20 minutes waited,
floor at bucket 0, never above a push. Every waiter still reaches the top bucket, so no tier can starve another; the
longest climb goes from 60 to 100 minutes.

Against FRESH work `high`, `medium` and `low` behave as today. A waiting normal-priority job is level with a fresh
normal-priority job of a better tier after:

| Waiting job's session tier | highest | high | medium | low | lowest |
|---|---|---|---|---|---|
| level with fresh `high` work after | - | - | 20 min | 40 min | 60 min |
| level with fresh `highest` work after | - | 20 min | 40 min | 60 min | 80 min |

Against work that has ALSO waited the order does change. Two equally old jobs stay in tier order until the lower one
reaches the floor, and the floor is now one tier further away, so every existing pair draws level 20 minutes later:

| Both have waited the same time | Level today after | Level with five tiers after |
|---|---|---|
| high against medium, both normal priority | 40 min | 60 min |
| high against low, or medium against low, both normal priority | 60 min | 80 min |
| high tier: a normal job against a `--priority high` job | 20 min | 40 min |
| medium tier: a normal job against a `--priority high` job | 40 min | 60 min |

Waits are 35 and 48 minutes (median and 90th percentile over the last hour, E19), so this is live behaviour: a
high-tier job keeps its lead over an equally old medium job for 60 minutes, not 40. It is taken to be what five
levels are for, and section 10 lists it for the owner to overrule.

The per-job `--priority` stays `high|normal`. Reasons: nobody asked for more; it is set by agents, the guide tells
them to leave it unset, and more values means more misuse; five tiers times two already give ten steps.

**4.4 Stored form, and what happens to an old value.**
- Same table, `confine_session_tiers(owner PRIMARY KEY, tier)`, with the CHECK generated from the four non-default
  names. Cap stays 64. `confineSchemaVersion` goes 3 to 4, and `initConfineDB` gets its first explicit step, in the
  same transaction as the version bump and before the create list: if the table exists, rename it aside, create the
  new one, copy every row, drop the old; if it does not (a new database, version 0), the create list makes it.
- The step is safe to run again. An older binary that opens the database sets the version back to 3 and leaves the
  table alone (E3); the next run of the step copies the rows, `highest` and `lowest` included, through the same CHECK.
- **Old values are mapped on purpose, by identity:** a stored `high` stays `high` and a stored `low` stays `low`.
  Their meaning (above or below the default) is unchanged. Nothing is promoted to `highest` or `lowest` silently; the
  owner moves sessions there.
- A stored value outside the list still fails the whole load, as today: tiers become unevaluated, every set is
  refused, the queue orders as unmarked, and the daemon log names the row. An older binary that opens a database
  holding `highest` gets exactly that refusal; it never reads it as something else.

**4.5 CLI, JSON, documentation.**
- `aira confine-session-tier <owner> <highest|high|medium|low|lowest>`; usage and help generated from the list.
  JSON keeps its shape: `session_tiers: [{owner, tier}]`, and the reply `{session, tier, previous}`.
- No protocol version bump (as AIRA-381). A new client asking an old daemon for a new name is refused with
  `E_CONFINE_ARGUMENT_INVALID`.
- Fix while here: `topSessionTierMarks` returns nil for a loaded, empty table, so the inspector says `tier:
  unevaluated` while the roll-up says `medium` (`tui_top.go:892`). A loaded empty table becomes an empty map.
- Docs: `aira skill guide priority` (adding the 20-minute aging rule, which it omits), lines 54 and 121 of
  `docs/guide/confine-and-aitest.md`, and a superseding note at the top of the 2026-11-27 spec.

**4.6 Invariants, tests, risks, deferrals.** Invariants: (I-B1) the list in `runner` is the only place a tier name or
its order is written; (I-B2) for fresh waiters the order is exactly (pushes, tier rank, job priority, fair share,
sequence); (I-B3) an unmarked, scope-less or sub-reservation waiter is medium; (I-B4) no stored value is read as a
different tier; (I-B5) the verb is absent from MCP and Skill.

| Test | What it would catch |
|---|---|
| Vocabulary table: every name parses, round-trips, ranks strictly increase, zero value is medium | a level added in one place only; medium no longer the default |
| Order over all 10 x 10 pairs of (tier, job priority) for fresh waiters | a leftover `[6]` (index panic), a wrong rank, tier and priority swapped |
| Aging against fresh work: the first table of 4.3 at 0, 20, ..., 100 min with a fake clock | a changed quantum or floor; a tier that never reaches the top |
| Aging with BOTH jobs aged: every row of the second table one minute before and at the stated time, and all five tiers at equal waits from 0 to 100 min | a floor placed elsewhere; tier order lost too early or kept too long between two old jobs |
| Store: a version 3 database with `high` and `low` rows opens as version 4 with the same rows; `highest` inserts; `medium` and an unknown word are refused; the DDL's CHECK equals the non-default names | a lost or altered mark; a CHECK that drifts from the list |
| Store: a version 4 database holding `highest`, its version set back to 3 as an older binary does, is opened again and every row survives; a new, empty database (version 0) opens with an empty tier table | a second run of the step that drops or refuses rows; a rename of a table that does not exist |
| Load: one unknown stored value makes the whole table unevaluated, and the error names the valid marks from the list | a value silently read as medium; the stale "high or low" text |
| `confine --list` text shows all four non-default tiers; help and usage name five; a source scan finds no quoted tier name outside the list in the files named in 4.2 | the `{High, Low}` loop; hand-written strings (I-B1) |
| Small lane and head rule with a `highest`-tier large job as the reference waiter | a consumer with its own idea of the order |
| Dispatch metadata: no MCP tool, no Skill action | the verb leaking to agents |

The existing three-tier tests stay, changed only in strings and in the equal-wait times of 4.3. Mutation checks for
the build review: swap two names in the list; restore `[6]`; restore the two-name loop; move the floor to bucket 2.
Risk: this is admission order, so it runs the full two-loop with an external review. Deferrals: expiry of marks (an
owner policy, E-P8); recording the tier with each run (stage R, R1).

## 5. Part A: typical run time next to AGE

**From-scratch minimum.** At admission the daemon already reads the job's last 20 recorded runs to size its memory
(E5). Take the run times from that same read, keep three numbers on the job, send them with the list. No new table,
query, verb or per-refresh work; nothing existing is deleted.

**Key.** The same exact key the memory estimate uses: (repository, redacted command line). The command family serves
only when admission already read it, which it does only when the exact history has under 3 runs and no OOM (E5), AND
the family has 5 or more runs with a spread of at most 4 (E9). So a job with 3 or 4 exact runs shows `?` whatever its
family holds; this build adds no read to close that gap. A wide exact history is never replaced by the family. A bare
shell or interpreter has no family key.
**Statistic.** Over the non-OOM runs in the window, which are successful runs plus failed runs that peaked above
1 GiB (E5): nearest-rank 10th, 50th and 90th percentile of `wall_ms`, added to `PeakRSSStats` beside
`WallSampleCount` and `P80WallMS`. Spread is 90th over 10th; one function in `runner` holds the two constants, 2 and 4.

**What is shown.** A new column `EST` directly right of AGE. For a running job it is the estimated TOTAL, comparable
with AGE: time already spent queued (grant time minus launch time, fixed once the job runs) plus the run-time figure.

| Case | Running job | Queued job | Meaning |
|---|---|---|---|
| 5+ runs, spread at most 2 | `~17m` | `+~8m` | about this long (95.7% of such runs landed within 2x, E7) |
| 5+ runs, wider | `14-25m`, dimmed when the spread is above 4 | `+5-16m`, dimmed likewise | past runs' 10th to 90th percentile; dimmed means loose (for long runs under half land inside it, E8) |
| job has passed the 90th percentile | `>25m` (yellow) | - | it has outrun its history |
| under 5 runs, no key, no known repository, history not read, or a re-declared lease | `?` | `?` | unknown, with the reason in the inspector |

- A queued job shows `+`: run time once it starts. Its remaining wait is unknown and is never estimated.
- The lower end of a figure is never below AGE: `~17m` becomes `17-19m` once the job passes its median and `>19m`
  once it passes the 90th percentile. The cell never states a total the job has already exceeded.
- The inspector states the basis: `typical run 8m (6m to 11m) from 14 recorded runs of this exact command in this
  repository (successes, and failures that used over 1 GiB); queued 9m before starting. Says nothing about a run
  that fails early or is killed.`
- Coverage, as upper bounds (E7, E9): about 17% of jobs get one figure, 10% a range, 12% a dimmed range, the rest
  `?`. About one watched job in four outruns the top of its range (E8), so the word is "typical", never "finishes at".

**Where it is computed.** In the daemon, once, when the job is enqueued, from statistics it has already loaded. The
waiter keeps `{basis, n, p10, p50, p90}`. The list reply stamps `run_estimate` (or null with `run_estimate_unknown`:
`no-key`, `no-repository`, `too-few-runs`, `not-read`, `redeclared`) on live and queued rows and `run_started_ms` on live rows, from
the same locked snapshot that stamps reserves. The client formats one cell of at most 12 characters. Admission's
decision about when to read history is not touched; a job whose history admission did not read shows `?`.

A job outside any repository, or whose repository git did not name in time, gets `no-repository`: all such directories
share one history key, so its runs may belong to unrelated projects.

Invariants: (I-A1) unknown is never a number, a zero or a blank; (I-A2) the estimate takes part in no admission
decision; (I-A3) the list reply does no history read.

| Test | What it would catch |
|---|---|
| Percentiles from a fixed 20-row window; OOM rows excluded; 4 rows give no estimate | an off-by-one rank; an estimate from too little history |
| Daemon: a wide exact history is sent as it is although a tight family exists; 3 exact runs with a tight family of 20 give `too-few-runs` | substituting the family for an exact history; a new history read |
| Daemon: re-declared lease gives null and `redeclared`; queued row has an estimate and no start time | a fabricated start time after a daemon restart |
| Cell goldens for every row of the table, plus a property test: the shown lower bound is never below AGE | `0s` for unknown; a total already exceeded shown without `>` |
| List handler with a store that fails every read still returns estimates | a per-refresh history read |

Risks: the thresholds come from a proxy key and from clean runs only (section 2); they are two constants, re-checked
against a week of live figures. Deferrals: conditioning on elapsed time (the median of only the longer past runs cut
the median error by 7 points in the reader's replay; it needs the raw samples on the wire, E-P10); a column in
`confine --list` text; a start time that survives a daemon restart.

## 6. Part C: the Tiers screen (view 2)

**From-scratch minimum.** One table in five bands, keys to move the selected session between bands, and the run
history the daemon already keeps as the memory of sessions that have no job now.

```text
 SESSION           HARNESS  REPOSITORY       RUN  QUEUED  LAST JOB       OWNER
 -- HIGHEST (1) ---------------------------------------------------------------------
   deploy-main      claude   fastest-ee         3      12  now            cc-1a2b3c4d
 -- HIGH (16) -----------------------------------------------------------------------
   speed-sweep      agy      clops +1           0       0  3h ago         agy-77aa01bc
   -                claude   repo 3fa9c1d2      0       0  6d ago         cc-9f8e7d6c
 -- MEDIUM (default; 31 with a job in 24h, 12 with work now; board-only sessions not shown) --
 -- LOW (7) --   -- LOWEST (0) --           + up  - down  m medium  t pick  u undo  / filter  Enter jobs
```

**Rows; "seen" means a confined job.** Every marked session, in its band. In the medium band: every session with a
job now (running or queued) and every session that finished a confined run in the last 24 hours; nothing older.
Sessions that only polled the message board are left out (72 of them, E11), and the band header says so, so the
omission is visible. Inside a band: sessions with work first (running, then queued), then most recent job. A marked
session with no job in 24 h stays in its band, last and dimmed; LAST JOB dates it, or reads `not on record` when the
run history (about 11 days, E20) holds none.

| Cell | Has a listed job (running, or among the 64 listed queued rows) | Queued only beyond row 64 | No job now |
|---|---|---|---|
| SESSION | the live tmux window name | the stored name, else `-` | the stored name, else `-` |
| HARNESS | from the owner prefix; `-` for a hand-set name, a worktree id or `@cwd-` | the same | the same |
| REPOSITORY | each job's repository, resolved from its directory: name, `+N` for more | the hashes in `queued_by_owner`, by name when one is known | from the run history: the last 24 h, latest first; for an older mark, its latest run |
| RUN, QUEUED | running rows counted from the list; queued from the daemon's count over the whole queue | the same | 0 |
| LAST JOB | `now` | `now` | time since its latest run ended; `not on record` |
| OWNER | the short owner id, always, so no row is anonymous; the full string is in the inspector | the same | the same |

A repository is shown by name when either route below knows one, and as `repo 3fa9c1d2` until then; two repositories
in view with the same name get the short hash appended. What is not known is `-`, never a guess.

**Live route: new list fields.** Every running row and every listed queued row gains `repo` and `repo_name`, resolved
by the daemon from the row's `cwd` with one function beside `runner.RepoIdentity` that returns the hash and the name
from the same git call, so the two cannot disagree. The name is the main checkout's directory name (a linked worktree
gives its repository's name; a bare repository or a submodule gives its own git directory's name). Results are cached
per directory. A directory not yet cached goes to one background worker and the row carries null, named among its
unevaluated fields, until a later reply: the list reply never waits on git. No admit frame changes, and the answer
survives a daemon restart because it comes from the directory. The reply also gains `queued_by_owner: [{owner, repo,
queued}]`: the daemon's count over the WHOLE queue, per session and repository hash received at admission (E13).

**Stored route: no new table.** `confine_runs` gains two nullable columns, `repo_name` and `session_name`, from two
optional run-report fields: the same repository name, and the tmux window name, resolved by the supervisor from its
own `TMUX` and `TMUX_PANE` with the existing label function, in the background, never delaying launch or exit (empty
when not in tmux or not resolved). The reader takes the latest non-empty value: per owner for the session name, and
per repository hash over every session's rows for the repository name, however old, each one probe of an index over the
rows that hold a name. A column is added only when
`pragma_table_info` lacks it, so the step is safe to run again (E3). On the day this ships, owner, harness, repository
hash and LAST JOB come from rows that already exist, and a repository has its name as soon as any session has a job in
it; only the window name of a session that has run nothing since the build is `-`.

**Read by a new verb `confine-sessions [--since 24h]`** (CLI `aira confine --sessions`, the snapshot form of this
screen; no MCP tool, no Skill action). From `confine_runs` only: each owner with a run that ended in the window, its
repositories and their latest end times; the latest run of each MARKED owner not among them (at most 64 index probes,
E20); the stored names. It runs under the existing history timeout; on a timeout it answers `unevaluated`, and the
screen shows live rows and says the history was not read. Fetched on entry, every 30 s and on `r`; job counts and
marks come from the list reply every second.

**Moving and the keyboard.** Every action has a key, so the screen works without a mouse. `+` and `-` move the
selected session one tier; `m` sets medium, which is also how an old mark is cleared; `t` opens the five-name picker;
the mouse drags a row onto a band (part D); `Enter` opens the Jobs view limited to that session (a badge shows the
limit; Esc clears it). A move is sent at once, as `t` is today, with the FULL owner string.
- The highlight belongs to the OWNER, not to a row number. After a move it follows the session into its new band, so
  `+ +` moves the same session twice, and a refresh that reorders rows keeps it. If the session is no longer listed
  (`m` on a session with no job in 24 h) it takes the row that followed, so `m m m` clears three old marks.
- Band headers cannot be selected: the arrow keys skip them and a click on one selects nothing. An empty band is its
  header alone and is still a drop target.
- One request at a time. The reply `{session, tier, previous}` updates the screen's marks at once, so the next `+`
  steps from the new tier. A move pressed or dropped while a request is in flight is NOT sent, and the footer says so
  (`still sending deploy-main -> high; press again`); nothing is dropped silently (E22).
- The footer reads `deploy-main: medium -> high · u to undo`; `u` sends back the `previous` tier of the last move. At
  the cap of 64 the daemon's refusal is shown with the hint that `m` on a dimmed row frees a mark.
- No bulk clear. Revision 1's `X` ("clear every stale mark") is removed, not redefined: the sessions it would clear
  (marked, idle for a day) are the ones the owner asked to be able to mark, and some are active on the message board.
  Bulk clear or expiry is proposal E-P8.

Invariants: (I-C1) a move names the full owner, never the short id or the window name; (I-C2) the highlight, a drag
and every action hold an owner string, never a row number; (I-C3) a name or repository that is not known is `-` or
the hash, never a guess; (I-C4) the medium band holds nobody without a job now or in the last 24 h; (I-C5) no
request is dropped without a message.

| Test | What it would catch |
|---|---|
| View-model goldens: band order, counts, sort, old marks last, the 24 h cut, the header's board-only note | noise from old sessions; work not listed first |
| Truth table of the cells above, including a session queued only beyond row 64 | a stored name shown over a live one; a guessed harness or repository |
| A session whose ONLY job is still queued shows its repository name; one that moves to a second repository shows both | a name that exists only after a job has ended |
| Private daemon (socket and state directory under `~/tmp`) over run rows written by the previous schema: `confine-sessions` lists the idle session, and a marked owner's latest run with its hash | a history that starts empty; a marked session read as having none |
| Same daemon: report with names, restart, read; a report without the name fields; the column step run twice | names lost on restart; an empty field hiding an older name; a duplicate-column failure |
| `+`, `-`, `m`, `u` each produce the exact request with a full owner; after `+` the highlight is on the same owner and a second `+` asks for the next tier; `m` on a row that then leaves the list moves the highlight to the next row | a mark set on a string that is no session; `+ +` moving two sessions |
| A second `+` while the first is in flight sends nothing and sets the footer notice | a silently lost move |
| The arrow keys never rest on a band header | an action on a header row |
| 200 queued jobs over 5 owners, 64 rows listed: counts are exact | the roll-up's undercount (E13) |
| Benchmark: `confine-sessions` on a seeded database of 100,000 runs, 256 owners and 64 marks | a scan that makes the screen wait |

Risks: the tmux window name is whatever the window was called at the session's last job; LAST JOB dates it. `@cwd-`
owners are shared by every launch from a directory of that name, as today. Deferrals: board-only sessions (E-P6);
bulk clear and expiry (E-P8); a start-of-session record for sessions that have run nothing.

## 7. Part D: mouse

**From-scratch minimum.** `EnableMouse(true)`: tview then gives row selection by click, wheel scrolling and clickable
dialog buttons with no further code (E14). Added on top: one `SetMouseCapture` handler that maps a position to a
target through a hit map the renderer fills, and calls the pure `onTUIMouse(state, target, action)`.

| Where | Action | Effect | Keyboard equivalent |
|---|---|---|---|
| Any table row | click; wheel; double-click | select; scroll; same as Enter | arrows; PgUp/PgDn; Enter |
| Tab line: a view name | click | switch view | the number keys, Tab |
| Key bar: a key hint | click | exactly that entry of the key table (kill still needs `K` twice and its dialog) | the key |
| Jobs: a sortable column header | click | sort by it (`s` cycles the same modes) | `s` |
| Tiers: a session row | press, move to another band, release | set that tier; the band under the pointer is highlighted and the footer names the pending move; Esc, or a release at any cell but the last one the pointer was held on, cancels | `+`, `-`, `m`, `t` |
| Anywhere (the key bar names it in the `aira top` views and the Top tab only) | `M` | turn mouse reporting off or on | - |

- Drag exists only in Tiers; it starts only once the pointer leaves the pressed row, so a click stays a click.
  Every mouse action has a key. Pointer motion with no button held is ignored and redraws nothing; there is no hover.
- **A drag holds the owner string captured at the press, never a row index:** the one-second refresh can reorder rows
  while the button is down. The hit map is rebuilt on every draw. **A release sets the tier the footer names**, the band
  under the pointer at its last motion, even if a refresh has since shifted the rows. A resize, a view change or the dragged session leaving the list cancels the drag.
- **The report's own buttons end a drag, not tview's actions.** A report without the left button is the release: at the
  cell of the last button-held motion it sets the tier; at any other cell, inside the same band too, or with the wheel
  or another button in it, it cancels with a notice. tmux never delivers a release made outside the pane; the next
  motion inside it, with no button, is then such a report.
- **A drag with no report for 3 seconds is cancelled** (at the next refresh, or by the next report). When tmux kept the
  release and the next report is a new press, tcell gives the same event as for a button still held, and only the time
  between them differs. Two things remain: a new press on a tier within 3 seconds of the lost release sets that tier for
  the session dragged (`u` undoes it), and so does a pointer that returns within that time to exactly the cell where
  it was last seen held. The cost: holding the pointer still for over 3 seconds ends the drag, with a notice.
- tmux passes mouse events through when its `mouse` option is on (it is, here); with it off the keyboard works as
  before. Windows Terminal is expected to deliver clicks, drags and wheel; that is untested here and is an acceptance
  step for the owner. With reporting on, selecting text needs Shift-drag; the legend says so, and `M` switches it off.

**Tests on the simulation screen.** `SimulationScreen.InjectMouse(x, y, buttons, mod)` is followed by the existing
sentinel key, which travels the same event queue, so the test continues only after the mouse event was handled
(`keyTracker` gains `mouse`). Positions come from a helper that finds a text on the simulated screen. Most logic is
covered without a screen, by a table test of `onTUIMouse` over every target and action. Nothing is deleted; the
dialogs' mouse handler, unreachable today, starts working. Deferral: hover figures.

| Test | What it would catch |
|---|---|
| Click a row: the selected JOB id changes to that row's | off-by-one between screen row and model row (header, scroll offset) |
| Wheel in a long table changes the offset and keeps the selected job | a wheel that moves the selection onto another job |
| Click a tab, a key hint, a header, before and after a resize | a hit map that is stale after a resize |
| Drag a row to a band: exactly one `confine-session-tier` with the right owner and tier; release outside: none; Esc mid-drag: none and no leftover drag state | a drop on the wrong band; a move sent twice |
| Drag with a list refresh between press and release that puts another session on the pressed row: the request names the session that was pressed | a drag that remembers a row number |
| After a held motion onto band A: no button at a cell of band B, one cell on in A, or the wheel: no request, no drag state, a notice, and a later click on a band sends nothing | a release lost with the motion of its report |
| No report at all after the held motion, then a press on a band after the 3 seconds: no request | a drag that only a report can end |
| Resize between press and release: no request, no drag state | a release resolved against the old layout |
| `M` off: injected events change nothing | a half-disabled mouse |

## 8. Part E: other improvements

Ranked by value (how often the problem bites and how badly) against cost (agent time).

**Included in this build**, with the stage that carries each:

| # | Stage | Change | What it fixes | Cost |
|---|---|---|---|---|
| E-1 | 2a, first | The highlight follows the JOB across refreshes; if the job has gone the selection is cleared, and an action is refused unless the highlighted row is the remembered job | E16: `f`, `t` or `e` could act on a job other than the highlighted one | small |
| E-2 | 2a | Only the active view is rebuilt and drawn | E15; makes three more views affordable | small |
| E-4 | 2a | Open at the top row, not scrolled to the end of the queue | first frame showed only queued rows | small |
| E-6 | 2a | Queued rows show their place (`q12`) in the SLOT column; the footer says `showing 64 of 172 queued` first, before the explanation | queue position was only in a confirm dialog; the explanation was cut off | small |
| E-8 | 2a | Remove `:` and `x` from project-less `aira top` | they open a palette of ticket verbs and an overlay that says it cannot run | deletion |
| E-3 | 3 (part 2) | Remove the `S` roll-up; `S` opens Alloc grouped by session | E13: undercount, missing sessions, no names | deletion |

**A later small change, its own ticket after stage 3** (none was asked for; E-5 is the costliest of the nine):

| # | Change | What it fixes | Cost |
|---|---|---|---|
| E-5 | Bars shrink to one line each when the terminal is under 40 rows, and the VRAM panel is hidden when no job declares VRAM; `B` cycles full, compact, hidden | at 100 x 24 the job table is invisible (bars take 20 rows) | medium |
| E-7 | `?` opens a help overlay drawn from the key table of the current view; `aira top --help` prints the views and keys instead of `E_SELECTOR_INVALID` | `t tier` drops off the key bar when narrow; undocumented keys | small |
| E-9 | CPU panel legend shows cores outstanding, the ceiling and its reason | three fields the daemon sends and nothing draws | small |

**Proposals for the owner** (not built here):

| # | Proposal | What it would show | Data behind it | Cost |
|---|---|---|---|---|
| E-P1 | Finished jobs view | the last few hundred finished jobs: outcome, wait, run time, peak against reserve; filter by session or repository | `confine_runs` | medium |
| E-P2 | "Why is it waiting" view | the queue grouped by blocking gate, the head job, what each gate needs to clear | list reply fields shown only in the inspector today (`blocked_by`, `lane_wait`, `held_by_head`) | medium |
| E-P3 | Text snapshot: `aira top --once [--view tiers] [--json]` | any view printed once, for agents and scripts | the same view models | small |
| E-P4 | Per-job RSS and CPU sparkline in the inspector | the last few minutes of the selected job | the one-second samples the client already has (memory only) | small |
| E-P5 | Health line | daemon version and uptime, tiers loaded, recorder on, intel service state, last watchdog action | `confine-dump`, service state; watchdog needs R3 of part 2 | medium |
| E-P6 | Board-only sessions in the Tiers screen, behind a key, with their count in the band header | the 72 sessions that polled the board and ran no job (id, harness, board project, last seen) | `board_contacts`; no name exists for them | small |
| E-P7 | More than 64 queued rows | paging of the queue in the list reply | the daemon has every waiter | medium |
| E-P8 | Bulk clear, or expiry, of old marks | marks with no job for N days cleared by a key or by the daemon; it must spare a session that is active on the board | the latest run per marked owner, and `board_contacts` for marked owners; N is an owner decision | small |
| E-P9 | Treemap of allocations | area per session inside repository | the Alloc data of part 2 | large for what it adds |
| E-P10 | Estimate conditioned on elapsed time | a figure that tightens as the job runs | the raw run times of section 5 on the wire | small |

Tests for the included items. E-1: a reorder between two ticks keeps the highlight on the same job id, and an action
after the job vanished is refused (catches acting on the wrong job). E-2: a tick with view 1 active fills no other
table (counts `SetCell` calls). E-4: screen goldens at 100 x 24 and 200 x 50. E-6: a 172-job queue footer. E-8: the
keys do nothing. **Key table (stage 2b):** for every key a terminal can send (printable ASCII and the named keys),
pressing it in each top view either matches an entry of that view's table or leaves the state unchanged. This fails
when a key is handled outside the table; a comparison of an overlay with a hand-written key list could not fail. With
it, the later E-7 needs only: the overlay shows every entry of the table.

## 9. Wire and store changes in one place

No admit or re-declare frame changes, so no protocol version bump and no refused launches at any stage. Every added
column is nullable and added only when absent; each stage that touches the confine database raises its version by one.
Stages R and 3 are listed in part 2.

| Change | Stage | During a client and daemon mismatch |
|---|---|---|
| Tier names in `confine-session-tier` and `session_tiers` | 1 | old daemon refuses a new name; old client's text list omits new tiers (JSON complete) |
| Confine database 3 to 4: tier table rebuilt, rows copied | 1 | an older binary refuses the table (unevaluated), never misreads it |
| List rows: `run_estimate`, `run_estimate_unknown`, `run_started_ms` | 2a | additive; an old client ignores them |
| List rows: `repo`, `repo_name`; reply: `queued_by_owner` | 2b | an old daemon sends no counts, so until it is restarted Tiers leaves out sessions with queued jobs only. No fallback code is added |
| Run report: optional `repo_name`, `session_name`; the same two columns on `confine_runs` | 2b | an old daemon refuses a report that carries them (E21): run rows of jobs ending between installing the binary and restarting the daemon are lost. No re-send code is added |
| Verb `confine-sessions` | 2b | an old daemon refuses the verb; the client adds its existing restart hint |

## 10. Refresh cost, risks, and decisions the owner may want to overrule

The one-second tick fetches the list as today, in every top view (section 3), and rebuilds only the active one (E-2).
The list reply gains no blocking work: estimates come from the waiter and repository names from a cache (I-A3, section
6). Jobs gains one cell per row of at most 12 characters, and `TestTopLastColumnIsBoundedForADrawPerKeypress` is
extended to bound every new cell. Tiers reads its history every 30 s. `BenchmarkTopTick` and `BenchmarkTopKeypress`
are run before and after on the same machine and the figures go in the pull request; each new view gets the same two
benchmarks at 200 x 50 with 60 running and 170 queued jobs. Acceptance: no view's tick or keypress costs more than the
Jobs view's does today.

Scope: seven parts in six stages over two spec files, so that stopping after any stage leaves a working `aira top`.
Estimates will mostly say `?` (E7): that is the honest state of the history. Testing never touches live tiers: tier,
report and history tests run against a private daemon with its socket and state directory under `~/tmp`, or as unit
tests.

Defaults chosen here, each cheap to change before the build: the five names (4.1); old `high` and `low` kept as they
are (4.4); aging left at one tier per 20 minutes, so equally old jobs of different tiers draw level 20 minutes later
than today (4.3); a loose history shown as a dimmed range, not withheld (5); "seen" meaning a confined job, with
board-only sessions left out and said to be (6); no bulk clear of old marks (6, E-P8); a move made while another is
being sent is refused with a message, not queued (6); mouse on by default with `M` to switch it off (7); E-5, E-7 and
E-9 left to a later ticket (8). Part 2 lists the defaults of the Alloc and Stats screens.
