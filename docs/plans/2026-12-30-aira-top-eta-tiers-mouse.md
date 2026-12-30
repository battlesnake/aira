# aira top: typical run time, five session tiers, tiers screen, mouse, allocation and statistics

Status: PROPOSED, 2026-12-30. Ticket: AIRA-434. Read against `origin/master` at `022645dd`. No code yet.
Measurement record and its script: [`docs/dev/2026-12-30-top-eta-tiers/`](../dev/2026-12-30-top-eta-tiers/results.md).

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

"Read" means the code was opened at the commit above. "Measured" means taken on this machine on 2026-12-30.

| # | Finding | Status |
|---|---|---|
| E1 | The tier vocabulary is written out by hand at each site that uses it (over a dozen by the reader's list): a daemon enum with three switches (`internal/daemon/session_tiers.go:34-73`), `var buckets [6]` (`admit.go:558`), the validator text, the core enum and usage, a SQL `CHECK (tier IN ('high','low'))` (`store.go:1600`), and a list renderer that loops over `{High, Low}` only (`cmd/aira/main.go:3946`), so a new level would be stored and ordered but never printed | read |
| E2 | Queue order has one comparison site, `admitOrderLocked` (`admit.go:556-600`): `--front` pushes, then bucket = 2 x tier rank, plus 1 for a normal-priority job, minus one tier per 20 minutes waited, then fair share inside a bucket. The small-job lane, the head rule and the listing all walk that order | read |
| E3 | `initConfineDB` re-runs `CREATE TABLE IF NOT EXISTS` when the schema version differs and has no per-version step, so the existing table keeps its two-value CHECK and would refuse a new name | read |
| E4 | 24 marks are stored (17 high, 7 low). 7 have a job now, 2 more were seen in the last 24 h (run history or board), 15 are stale, and 4 of those appear nowhere in 14 days of run history. A mark never expires and counts toward the cap of 64 | measured |
| E5 | The daemon already reads each job's last 20 recorded runs at admission (`readAdmitPeakStats`, `admit.go:1799`), keyed by repository and exact redacted command line, with the command family as fallback. Each row has `wall_ms`, which runs from the grant to the exit and excludes queue wait. Only an 80th percentile is computed today | read |
| E6 | AGE counts from launch, so it includes queue wait. The list record carries no run-start time; the daemon holds one (`grantedAt`), except for a lease re-declared after a daemon restart | read |
| E7 | Replay over 97,982 top-level runs, at least 5 clean past runs required: 17.1% have a tight history (90th over 10th percentile at most 2), 9.9% a moderate one (at most 4), 11.6% a wider one, 61.4% too little. Tight: 95.7% of runs within 2x of the median. Moderate: 81.9%. Wider: 42-57% | measured (proxy key) |
| E8 | Runs that outlast the history's 90th percentile: 19.1% (tight) and 16.9% (moderate) overall, about 24% among runs of 30 s or more, and 34-59% in the wider bands for long runs. A past range is not an upper bound | measured |
| E9 | The family fallback is poor for duration unless its own spread is small: runs only the family can serve have 85% median error (reader's replay). Limited to spread at most 4 it supplied 4,613 of 26,500 estimates | measured |
| E10 | 39 sessions finished a confined run in the last 24 h (25 Claude, 10 Antigravity, 2 Codex, 2 without a harness prefix); 21 of them used two or more repositories. 19 owners have a job now | measured |
| E11 | The message board saw 102 agents in 24 h, all with a harness prefix; 72 of them ran no confined job. Adding them would nearly triple the list | measured |
| E12 | A session's name is the tmux window name, read live from the supervisor's environment for running jobs and never stored. A repository is stored as a 16-digit hash with no name. The harness is the owner prefix (`cc-`, `agy-`, `codex-`, `oc-`; `runner/session_owner.go:35`) | read |
| E13 | The list reply carries at most 64 queued rows (`confine_queued.go:28`), so the session roll-up (`S`) undercounts: it summed to 64 with 172 queued, and a session queued beyond row 64 cannot be tiered from `aira top` | reader, live |
| E14 | No product code calls `EnableMouse`. tview 0.42 gives click-to-select and wheel scrolling in tables once it is on, and `Application.SetMouseCapture` sees every down, move, up, click and wheel action before any widget | read |
| E15 | `render()` refills the table of every view on every tick and keypress, not only the active one (`cmd/aira/tui.go:525-541`) | read |
| E16 | After a refresh the highlight stays on the same row number while the remembered job id (`SelectedID`) stays on the old job, so `f`, `t` and `e` can act on a job other than the highlighted one (`tui.go:759`, `tui_controller.go:783`) | read, not provoked |
| E17 | Recorded once a minute for 30 days and read by nothing: memory available, slice use, booked bytes, booked CPU, queue depth (`confine_memory_samples`, 8,101 rows since 2026-12-25). Per run for 14 days or 100,000 rows: wait, run time, wait reason, outcome, booked against peak (`confine_runs`) | measured |
| E18 | Not recorded anywhere: the tier or `--priority` of a run, small-lane grants, `--front` uses, CPU actually used over time, any VRAM figure over time, memory-watchdog actions (they go to project journals or the log) | read, measured |
| E19 | Reading a 7-day window took 151 ms for the samples and 173 ms for 62,775 runs; 24 h took 30 and 11 ms. Wait time, median and 90th percentile: last hour 35 and 48 min, 24 h 6.6 and 29 min, 7 days 26 s and 21 min | measured |

Not established: accuracy with the real stored signature (the replay used the redacted, truncated preview in
`confine_runs`; the reader's cross-check on true signatures gave 70% within 2x); mouse behaviour in Windows Terminal
(general knowledge only); how often a tmux window is renamed during a session.

## 3. Shape of the build

**Shared pieces, each built once.** (1) One tier table in `internal/runner`, from which every other site derives.
(2) `aira top` becomes four views of the existing tab framework (`1` Jobs, `2` Tiers, `3` Alloc, `4` Stats); only the
active view is rebuilt and drawn. The project TUI (`aira tui`) keeps its single Top tab, which is the Jobs view.
(3) One mouse entry point, `onTUIMouse`, a pure function beside `onTUIKey`, fed by a hit map built at render time; no
widget gets its own mouse code. (4) One small stored directory, `confine_sessions`, that remembers what `aira top`
can otherwise only see while a job runs: a session's name and a repository's name.

**Deleted.** The daemon's `sessionTier` type and its three switches; the `[6]` literal; the two-name loop in the list
renderer; hand-written three-name strings; the `S` session roll-up mode in the Jobs view (14 references to
`SessionRollup`), replaced by the Alloc view grouped by session, which shows the same columns plus VRAM and repository
and counts every queued job; the palette (`:`) and execute (`x`) keys in project-less `aira top`, which open things that
cannot work there; drawing of inactive views (E15). Design item D3 of the 2026-11-27 tier spec ("LOW waits, no
promotion") is struck: the code ages waiters.

**Stages.** One ticket, three pull requests, each shippable alone. Stage 1 is part B (admission order and stored state:
the correctness-critical process class). Stage 2 is the view framework, D, A, C and the included items of E. Stage 3 is
F and G, and with F the removal of the `S` roll-up (E-3). Estimated agent time: stage 1 one session, stage 2 two,
stage 3 one to two.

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
bucket count `2*len(SessionTiers())`, the validator and its message, the core enum and usage strings, the SQL CHECK,
the `confine --list` line (iterates every non-default tier), the TUI picker and lanes, and the generated guide text.

**4.3 Queue order and aging.** Unchanged in form: `--front` pushes first, then bucket = 2 x `Rank()` + (1 for a
normal-priority job), ten buckets. Aging is unchanged: one tier per 20 minutes waited, floor at the top bucket, never
above a push. A job that has waited long enough is level with a FRESH normal-priority job of a better tier after:

| Waiting job's session tier | highest | high | medium | low | lowest |
|---|---|---|---|---|---|
| level with fresh `high` work after | - | - | 20 min | 40 min | 60 min |
| level with fresh `highest` work after | - | 20 min | 40 min | 60 min | 80 min |

So `high`, `medium` and `low` behave towards each other exactly as today (low passes fresh medium work after 20 min and
fresh high work after 40). The new levels add one step at each end: the longest climb to the very top bucket goes from
60 to 100 minutes. Every waiter still reaches the top; no tier can starve another.

The per-job `--priority` stays `high|normal`. Reasons: nobody asked for more; it is set by agents, the guide tells
them to leave it unset, and more values means more misuse; five tiers times two already give ten steps.

**4.4 Stored form, and what happens to an old value.**
- Same table, `confine_session_tiers(owner PRIMARY KEY, tier)`, with the CHECK generated from the four non-default
  names. Cap stays 64. `confineSchemaVersion` goes 3 to 4, and `initConfineDB` gets its first explicit step, in the
  same transaction as the version bump: rename the old table aside, create the new one, copy the rows, drop the old.
  The step is safe to run twice (an older binary that opens the database sets the version number back).
- **Old values are mapped on purpose, by identity:** a stored `high` stays `high` and a stored `low` stays `low`.
  Their meaning (above or below the default) and their order are unchanged. Nothing is promoted to `highest` or
  `lowest` silently; the owner moves sessions there.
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
| Aging table of 4.3 at 0, 20, ..., 100 min with a fake clock | a changed quantum or floor; a tier that never reaches the top |
| Store: a version 3 database with `high` and `low` rows opens as version 4 with the same rows; `highest` inserts; `medium` and an unknown word are refused; the DDL's CHECK equals the non-default names | a lost or altered mark; a CHECK that drifts from the list |
| Load: one unknown stored value makes the whole table unevaluated | a value silently read as medium |
| `confine --list` text shows all four non-default tiers; help and usage name five | the `{High, Low}` loop; hand-written strings |
| Small lane and head rule with a `highest`-tier large job as the reference waiter | a consumer with its own idea of the order |
| Dispatch metadata: no MCP tool, no Skill action | the verb leaking to agents |

The existing three-tier tests stay, changed only in strings: they catch a changed relation between high, medium and
low. Mutation checks for the build review: swap two names in the list; restore `[6]`; restore the two-name loop.
Risk: this is admission order, so it runs the full two-loop with an external review. Deferrals: expiry of marks (an
owner policy, E-P8); recording the tier with each run (stage 3, R1).

## 5. Part A: typical run time next to AGE

**From-scratch minimum.** At admission the daemon already reads the job's last 20 recorded runs to size its memory
(E5). Take the run times from that same read, keep three numbers on the job, send them with the list. No new table,
query, verb or per-refresh work; nothing existing is deleted.

**Key.** The same exact key the memory estimate uses: (repository, redacted command line). The command family is used
only when the exact history has fewer than 5 runs AND admission already read the family AND the family's spread is
at most 4 (E9). A wide exact history is never replaced by the family. A bare shell or interpreter has no family key.
**Statistic.** Over the non-OOM runs in the window: nearest-rank 10th, 50th and 90th percentile of `wall_ms`, added
to `PeakRSSStats` beside `WallSampleCount` and `P80WallMS`. Spread is 90th over 10th; one function in `runner` turns
it into the band (two constants: 2 and 4).

**What is shown.** A new column `EST` directly right of AGE. For a running job it is the estimated TOTAL, comparable
with AGE: time already spent queued (grant time minus launch time, fixed once the job runs) plus the run-time figure.

| Case | Running job | Queued job | Meaning |
|---|---|---|---|
| 5+ runs, spread at most 2 | `~17m` | `+~8m` | about this long (95.7% of such runs landed within 2x, E7) |
| 5+ runs, spread at most 4 | `14-25m` | `+5-16m` | past runs' 10th to 90th percentile |
| job has passed the 90th percentile | `>25m` (yellow) | - | it has outrun its history |
| 5+ runs, spread above 4 | `varies` | `varies` | history exists and is too scattered to state (E8) |
| under 5 runs, no key, history not read, or a re-declared lease | `?` | `?` | unknown, with the reason in the inspector |

- A queued job shows `+`: run time once it starts. Its remaining wait is unknown and is never estimated.
- The lower end of a figure is never below AGE: `~17m` becomes `17-19m` once the job passes its median and `>19m`
  once it passes the 90th percentile. The cell never states a total the job has already exceeded.
- The inspector states the basis: `typical run 8m (6m to 11m) from 14 past runs of this exact command in this
  repository; queued 9m before starting. Says nothing about a run that fails or is killed.`
- Coverage: about one job in four gets a figure, one in nine says `varies`, the rest `?` (E7). About one watched job
  in four outruns the top of its range (E8), so the word is "typical", never "finishes at".

**Where it is computed.** In the daemon, once, when the job is enqueued, from statistics it has already loaded. The
waiter keeps `{basis, n, p10, p50, p90}`. The list reply stamps `run_estimate` (or null with `run_estimate_unknown`:
`no-key`, `too-few-runs`, `not-read`, `redeclared`) on live and queued rows and `run_started_ms` on live rows, from
the same locked snapshot that stamps reserves. The client formats one cell of at most 12 characters. Admission's
decision about when to read history is not touched; a job whose history admission did not read shows `?`.

Invariants: (I-A1) unknown is never a number, a zero or a blank; (I-A2) the estimate takes part in no admission
decision; (I-A3) the list reply does no history read.

| Test | What it would catch |
|---|---|
| Percentiles from a fixed 20-row window; OOM rows excluded; 4 rows give no estimate | an off-by-one rank; an estimate from too little history |
| Daemon: a wide exact history is sent as it is (shown `varies`) although a tight family exists; family used only with under 5 exact runs | substituting the family for a wide exact history |
| Daemon: re-declared lease gives null and `redeclared`; queued row has an estimate and no start time | a fabricated start time after a daemon restart |
| Cell goldens for every row of the table, plus a property test: the shown lower bound is never below AGE | `0s` for unknown; a total already exceeded shown without `>` |
| List handler with a store that fails every read still returns estimates | a per-refresh history read |

Risks: the thresholds come from a proxy key (section 2); they are two constants, re-checked against a week of live
figures. Deferrals: conditioning on elapsed time (the median of only the longer past runs cut the median error by 7
points in the reader's replay; it needs the raw samples on the wire, E-P10); a column in `confine --list` text; a
start time that survives a daemon restart.

## 6. Part C: the Tiers screen (view 2)

**From-scratch minimum.** One table grouped into five bands, a key to move the selected session up or down a band,
and a remembered name for sessions that have no job now.

```text
 SESSION           HARNESS  REPOSITORY       RUN  QUEUED  LAST SEEN   OWNER
 -- HIGHEST (1) ---------------------------------------------------------------------
   deploy-main      claude   fastest-ee         3      12  now         cc-1a2b3c4d
 -- HIGH (16) -----------------------------------------------------------------------
   speed-sweep      agy      clops +1           0       0  3h ago      agy-77aa01bc
   -                claude   -                  0       0  stale >14d  cc-9f8e7d6c
 -- MEDIUM (default; 31 seen in 24h, 12 with work) ----------------------------------
 -- LOW (7) --   -- LOWEST (0) --        + up  - down  m medium  t pick  u undo  X clear stale  / filter  Enter jobs
```

**Rows.** Every marked session, in its band. In the medium band: every session with a job now, and every session
that finished a confined run in the last 24 hours; nothing older. Order inside a band: sessions with work first
(running, then queued), then most recently seen. A stale mark (no job now and not seen for 24 h) stays in its band,
last and dimmed, with `stale 6d` or `stale >14d`.

**What each cell can truthfully show (E12).**

| Cell | Session with a job now | Session with no job now |
|---|---|---|
| SESSION | the live tmux window name | the name stored at its most recent job; `-` if none was ever stored |
| HARNESS | from the owner prefix; `-` for a hand-set name, a worktree id or `@cwd-` | the same |
| REPOSITORY | name of the repository of its jobs, `+N` for more | names from the last 24 h, latest first; the hash as `repo 3fa9c1d2` until a name is known |
| RUN, QUEUED | counted by the daemon over the whole queue (not the 64 listed rows) | 0 |
| OWNER | the short owner id, always, so no row is anonymous; the full string is in the inspector | the same |

**Stored to make that possible: `confine_sessions(owner, repo, repo_name, session_name, last_seen_ms, PRIMARY KEY
(owner, repo))`.** Written by the daemon when a run's report arrives, from two new optional report fields:
`repo_name` (the directory name of the repository whose path the runner already hashes) and `session_name` (the tmux
window name, resolved by the supervisor from its own `TMUX` and `TMUX_PANE` with the existing label function, in the
background, never delaying launch or exit; empty when not in tmux or not resolved). An empty field never overwrites a
stored name. Rows older than 30 days are pruned with the other confine tables. No names exist from before this build:
for the first day a session with no job shows its id, harness and `repo <hash>`.

**Read by a new verb `confine-sessions [--since 24h]`** (CLI `aira confine --sessions`, also the snapshot form of this
screen; no MCP tool, no Skill action). It returns the sessions seen in the window plus the latest row of every marked
owner, and the repository name table. The screen fetches it on entry, every 30 s and on `r`; job counts and marks come
from the list reply it already has every second, which gains `queued_by_owner` (E13). The message board's contacts
are not used: they would add 72 sessions that have run nothing, without a name (E11; proposal E-P6).

**Moving.** `+` and `-` move the selected session one tier; `m` sets medium (this is also the one key that clears a
stale mark); `t` opens the five-name picker; the mouse drags a row onto a band (part D). A move is sent at once, as
`t` is today, with the FULL owner string. The footer then reads `deploy-main: medium -> high · u to undo`; `u` sends
back the `previous` tier the daemon returned (the last 10 moves are kept). `X` clears every stale mark after one
confirmation that states the count; it sends one set per mark and reports how many succeeded. At the cap of 64 the
daemon's refusal is shown with a hint to press `X`.

Invariants: (I-C1) a move names the full owner, never the short id or the window name; (I-C2) `X` never touches a
mark with a job now or seen in the last 24 h; (I-C3) a name or repository that is not known is `-` or the hash, never
a guess; (I-C4) the medium band holds nobody older than 24 h without a job.

| Test | What it would catch |
|---|---|
| View-model goldens: band order, counts, sort, stale last, the 24 h cut | noise from old sessions; work not listed first |
| Truth table of the cells above | a stored name shown over a live one; a guessed harness |
| `+`, `-`, `m`, `u`, `X` each produce the exact requests, with a full owner | a mark set on a string that is no session; `X` clearing live marks |
| 200 queued jobs over 5 owners, 64 rows listed: counts are exact | the roll-up's undercount (E13) |
| Private daemon (socket and state directory under `~/tmp`): report with names, restart, `confine-sessions`; a report without the name fields | names lost on restart; an empty field blanking a name; a report refused for lacking optional fields |

Risks: the tmux window name is whatever the window was called at the session's last job; the LAST SEEN column dates it.
`@cwd-` owners are shared by every launch from a directory of that name, as today. Deferrals: board-only sessions
(E-P6); expiry (E-P8); a start-of-session record for sessions that have run nothing.

## 7. Part D: mouse

**From-scratch minimum.** `EnableMouse(true)`: tview then gives row selection by click, wheel scrolling and clickable
dialog buttons with no further code (E14). Added on top: one `SetMouseCapture` handler that maps a position to a
target through a hit map the renderer fills, and calls the pure `onTUIMouse(state, target, action)`.

| Where | Action | Effect | Keyboard equivalent |
|---|---|---|---|
| Any table row | click; wheel; double-click | select; scroll; same as Enter | arrows; PgUp/PgDn; Enter |
| Tab line: a view name | click | switch view | `1`-`4`, Tab |
| Key bar: a key hint | click | exactly that key press (kill still needs `K` twice and its dialog) | the key |
| Jobs: a sortable column header | click | sort by it (`s` cycles the same modes) | `s` |
| Tiers: a session row | press, move to another band, release | set that tier; the band under the pointer is highlighted and the footer names the pending move; release elsewhere or Esc cancels | `+`, `-`, `m`, `t` |
| Alloc: a group row | click; double-click | select and show its figures; open its jobs | arrows; Enter |
| Anywhere | `M` | turn mouse reporting off or on | - |

- Drag exists only in Tiers; it starts only once the pointer leaves the pressed row, so a click stays a click.
  Every mouse action has a key. Pointer motion with no button held is ignored and redraws nothing; there is no hover.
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
| Click a tab, a key hint, a header | a hit map that is stale after a resize |
| Drag a row to a band: exactly one `confine-session-tier` with the right owner and tier; release outside: none; Esc mid-drag: none and no leftover drag state | a drop on the wrong band; a move sent twice |
| `M` off: injected events change nothing | a half-disabled mouse |

## 8. Part F: the Alloc screen (view 3)

**From-scratch minimum.** A grouped table with one bar per group. Chosen form: a nested stacked list, not a treemap. A
terminal cell is coarse and twice as tall as wide, small boxes cannot hold a label, and three resources would need
three maps; a list keeps exact figures beside every bar. The treemap is not built (proposal E-P9).

```text
 group: repository > session (g)   bar: RAM (b)   scale: log (L): lengths compare by order, figures are exact
 GROUP             RUN  QUEUED  RAM reserved (solid = used)  of 41.0G     RSVD    USED   CPU rsvd/used   VRAM declared
 fastest-ee         12      40  ████████████▒▒▒▒▒▒                       21.3G   14.0G     14 / 9.2          6.0G
   deploy-main       8      30  █████████▒▒▒▒                            15.0G   10.1G     10 / 7.0          6.0G
   cc-1a2b3c4d       4      10  ██████▒▒▒                                 6.3G    3.9G      4 / 2.2             -
 (repository unknown) 1     0   ██                                        0.5G    0.4G      ? / 0.1             ?
```

- **Grouping** (`g`): repository, session, repository then session, session then repository.
- **Bar** (`b`): RAM, CPU or VRAM gets the bar; the others stay as numbers. Each bar is one group's reservation; the
  solid part is what is in use and the light part is reserved and unused.
- **Scale** (`L`). Linear: length is reserved over the slice cap. Log: length is log(reserved) between 16 MB and the
  cap, so a 200 MB session stays visible beside an 80 GB one. In both, the solid share INSIDE a bar is linear (used
  over reserved). Log lengths do not add, so a parent's bar is never drawn as its children end to end: children are
  listed beneath with their own bars. The header says which scale is on and that only the figures are exact.
- **Enter** or double-click opens the Jobs view limited to that group (a badge shows the limit; Esc clears it).

| Figure | Source | When not known |
|---|---|---|
| RAM reserved | the admission ledger's charge per job (`reserve_bytes`) | job counted under `unevaluated`, never as 0 |
| RAM used | the job's cgroup `memory.current` (`rss_bytes`) | `?` |
| CPU reserved | the ledger's cores per job: new list field `cpu_reserved` | `?` |
| CPU used | rate from two `cpu.stat` samples (existing client code) | blank on the first frame |
| VRAM | the declared `--vram` (`vram_bytes`); use per job is not tracked by anything, so the column is headed `declared` | `?` |
| Repository | new list field `repo`: the hash the daemon received at admission; name from `confine-sessions` | `(repository unknown)` after a daemon restart; `repo <hash>` until named |
| Cap | slice ceiling, CPU capacity and VRAM budget from the list reply | as the bars say today |

Invariants: (I-F1) the groups' reserved RAM sums to the ledger total in the same reply; (I-F2) an unknown figure is
`?` and is left out of sums that then say `at least`; (I-F3) a non-zero value never gets a zero-length bar; (I-F4)
order by bar length equals order by value in both scales. Deferrals: finished-job allocations by repository (Stats
has the totals); per-job VRAM use. The view's benchmark is in section 12.

| Test | What it would catch |
|---|---|
| Group sums equal `scope_bytes`; a job with no reserve is counted as unevaluated | summing caps instead of charges (the AIRA-192 defect); unknown as zero |
| Property test on the scale function: monotone, non-zero stays visible, linear within one cell | a log bar that reorders or hides a small group |
| Nested: children sum to the parent's figures in every grouping | double counting worker sub-scopes |
| VRAM use column never prints a number | a declared figure passed off as use |

## 9. Part G: the Stats screen (view 4)

**From-scratch minimum.** One read of what is already recorded (E17), for a window chosen with `h` (hour), `d` (day)
or `w` (week), drawn as numbers and one-line sparklines. Nothing is estimated; what is not recorded is listed as such.

**One new read verb, `confine-trends <1h|24h|7d>`** (CLI `aira confine --trends`). It returns up to 60 time buckets
from `confine_memory_samples` and the aggregates below from `confine_runs`. The daemon caches a reply per window (10 s,
60 s and 5 min; a 7-day read costs about 0.3 s, E19) under the existing history timeout; on a timeout the reply is
`unevaluated`. The screen fetches on entry, on a window change, on `r` and when the cache period has passed.

| Panel | Shows | From |
|---|---|---|
| RAM | reserved, used (slice anonymous memory), machine memory available: sparkline, mean and maximum; cap as of now | samples |
| CPU | cores reserved against capacity: sparkline, mean, maximum | samples |
| Queue | depth over time as a sparkline, mean and maximum; jobs running | samples |
| Admission | jobs started, started at once against after a wait, never ran; wait median, 90th percentile and maximum; waits by reason (`cpu`, `ram`, `head`, `ceiling-cut`, `exclusive`) | runs |
| Over-reservation | reserved byte-hours against peak byte-hours, and the share unused, over runs with a known peak (count stated) | runs |
| Ends | normal, failed, out of memory, wall timeout, signalled, unattributed kill | runs |
| Top 10 | command keys by total run time, and by reserved byte-hours | runs |

**No command lines:** only the command key (`make test-engine`, `go test`, or a label) appears, and the reply does
not carry `argv_preview` at all. A bucket with no sample is a gap in the sparkline, not a low bar; a window reaching
back before the first sample says `recorded since 2026-12-25`.

**Not recorded today (E18), each shown on the screen as "not recorded", never estimated:**

| Figure | Proposal to record | In this build |
|---|---|---|
| Wait by session tier; share of `--priority high`; `--front` uses; small-lane grants | R1: four columns on the grant row of `confine_admit_observations` (`tier`, `job_priority`, `pushed`, `lane`); the daemon knows all four at the grant | yes, stage 3; figures appear from the day it ships |
| RAM cap over time; CPU actually used; CPU pressure; VRAM reserved and free | R2: five columns on `confine_memory_samples`, from values the list reply already computes | yes, stage 3 |
| Memory-watchdog kills; CPU-weight changes | R3: a machine-wide event table | no: proposal |

Invariants: (I-G1) every number on the screen is a recorded value or a plain aggregate of recorded values; (I-G2) no
argument of any command appears; (I-G3) the tick does no history read. Risk: R1 touches the admission recorder
(write-only telemetry, AIRA-413); it adds values to a row already written, and no query. Deferrals: per-repository
utilisation over time; R3.

| Test | What it would catch |
|---|---|
| Seeded database: buckets, nearest-rank percentiles, byte-hours | arithmetic errors |
| Empty window and NULL samples render as gaps and `no data` | zeros standing in for missing data |
| A canary string seeded into `argv_preview` appears in neither reply nor screen | command arguments leaking |
| Second call inside the cache period does no query; a slow query gives `unevaluated` | load on the daemon; a hung screen |
| R1: a granted `lowest`-tier, pushed, lane job writes exactly those four values | wrong attribution |

## 10. Part E: other improvements

Ranked by value (how often the problem bites and how badly) against cost (agent time).

**Included in this build** (cheap, and on code this build already rewrites):

| # | Change | What it fixes | Cost |
|---|---|---|---|
| E-1 | The highlight follows the JOB across refreshes; if the job has gone the selection is cleared, and an action is refused unless the highlighted row is the remembered job | E16: `f`, `t` or `e` could act on a job other than the highlighted one | small |
| E-2 | Only the active view is rebuilt and drawn | E15; makes three more views affordable | small |
| E-3 | Remove the `S` roll-up; `S` opens Alloc grouped by session | E13: undercount, missing sessions, no names | deletion |
| E-4 | Open at the top row, not scrolled to the end of the queue | first frame showed only queued rows | small |
| E-5 | Bars shrink to one line each when the terminal is under 40 rows, and the VRAM panel is hidden when no job declares VRAM; `B` cycles full, compact, hidden | at 100 x 24 the job table is invisible (bars take 20 rows) | medium |
| E-6 | Queued rows show their place (`q12`) in the SLOT column; the footer says `showing 64 of 172 queued` first, before the explanation | queue position was only in a confirm dialog; the explanation was cut off | small |
| E-7 | `?` opens a help overlay with every key of the current view; `aira top --help` prints the views and keys instead of `E_SELECTOR_INVALID` | `t tier` drops off the key bar when narrow; undocumented keys | small |
| E-8 | Remove `:` and `x` from project-less `aira top` | they open a palette of ticket verbs and an overlay that says it cannot run | deletion |
| E-9 | CPU panel legend shows cores outstanding, the ceiling and its reason | three fields the daemon sends and nothing draws | small |

**Proposals for the owner** (not built here):

| # | Proposal | What it would show | Data behind it | Cost |
|---|---|---|---|---|
| E-P1 | Finished jobs view | the last few hundred finished jobs: outcome, wait, run time, peak against reserve; filter by session or repository | `confine_runs` (14 days) | medium |
| E-P2 | "Why is it waiting" view | the queue grouped by blocking gate, the head job, what each gate needs to clear | list reply fields shown only in the inspector today (`blocked_by`, `lane_wait`, `held_by_head`) | medium |
| E-P3 | Text snapshot: `aira top --once [--view tiers] [--json]` | any view printed once, for agents and scripts | the same view models | small |
| E-P4 | Per-job RSS and CPU sparkline in the inspector | the last few minutes of the selected job | the one-second samples the client already has (memory only) | small |
| E-P5 | Health line | daemon version and uptime, tiers loaded, recorder on, intel service state, last watchdog action | `confine-dump`, service state; watchdog needs R3 | medium |
| E-P6 | Board-only sessions in the Tiers screen, behind a key | the 72 sessions that polled the board and ran no job (id, harness, board project, last seen) | `board_contacts`; no name exists for them | small |
| E-P7 | More than 64 queued rows | paging of the queue in the list reply | the daemon has every waiter | medium |
| E-P8 | Expiry of stale marks | marks not seen for N days cleared by the daemon | `confine_sessions.last_seen_ms`; N is an owner decision | small |
| E-P9 | Treemap of allocations | area per session inside repository | the Alloc data | large for what it adds |
| E-P10 | Estimate conditioned on elapsed time | a figure that tightens as the job runs | the raw run times of section 5 on the wire | small |

Tests for the included items: E-1 a reorder between two ticks keeps the highlight on the same job id, and an action
after the job vanished is refused (catches acting on the wrong job); E-2 a tick with view 1 active fills no other
table (counts `SetCell` calls); E-4 and E-5 screen goldens at 100 x 24 and 200 x 50; E-6 a 172-job queue footer; E-7
every key the controller handles appears in the overlay (catches undocumented keys); E-8 the keys do nothing.

## 11. Wire and store changes in one place

No admit or re-declare frame changes, so no protocol version bump and no refused launches at any stage.

| Change | Stage | During a client and daemon mismatch |
|---|---|---|
| Tier names in `confine-session-tier` and `session_tiers` | 1 | old daemon refuses a new name; old client's text list omits new tiers (JSON complete) |
| Confine database 3 to 4: tier table rebuilt, rows copied | 1 | an older binary refuses the table (unevaluated), never misreads it |
| List rows: `run_estimate`, `run_estimate_unknown`, `run_started_ms`; reply: `queued_by_owner` | 2 | additive; an old client ignores them |
| Run report: optional `repo_name`, `session_name`; table `confine_sessions` (version 5) | 2 | an old daemon refuses a report that carries them: run rows of jobs ending between installing the binary and restarting the daemon are lost. No re-send code is added |
| Verbs `confine-sessions` (stage 2) and `confine-trends` (stage 3) | 2, 3 | an old daemon refuses the verb; the client adds its existing restart hint |
| List rows: `repo`, `cpu_reserved`; R1 and R2 columns (version 6, `ALTER TABLE ADD COLUMN`) | 3 | additive |

## 12. Refresh cost, risks, and decisions the owner may want to overrule

The one-second tick fetches the list as today and rebuilds only the active view (E-2). Jobs gains one cell per row of
at most 12 characters, and `TestTopLastColumnIsBoundedForADrawPerKeypress` is extended to bound every new cell. Tiers
reads its directory every 30 s, Stats per cache period, Alloc nothing extra. `BenchmarkTopTick` and
`BenchmarkTopKeypress` are run before and after on the same machine and the figures go in the pull request; each new
view gets the same two benchmarks at 200 x 50 with 60 running and 170 queued jobs. Acceptance: no view's tick or
keypress costs more than the Jobs view's does today.

Scope: seven parts, staged so that stopping after any stage leaves a working `aira top`. Estimates will mostly say
`?` (E7): that is the honest state of the history. Testing never touches live tiers: tier, report and directory tests
run against a private daemon with its socket and state directory under `~/tmp`, or as unit tests.

Defaults chosen here, each cheap to change before the build: the five names (4.1); old `high` and `low` kept as they
are (4.4); aging left at one tier per 20 minutes (4.3); mouse on by default with `M` to switch it off (7); a nested list
and no treemap (8); board-only sessions left out of the Tiers screen (6); R1 and R2 recorded from stage 3 (9).
