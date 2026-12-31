# aira top, part 2: recording, the Alloc screen and the Stats screen

Status: BUILT, IN REVIEW, 2026-12-31. Tickets: AIRA-434 (spec), AIRA-442 (build). This is part 2 of
[the aira top spec](2026-12-30-aira-top-eta-tiers-mouse.md), split from it at revision 2: its stages ship and are
reviewed separately, and one file would have passed the 450-line cap. Evidence numbers (E3, E13, E17 to E21),
improvement numbers (E-3) and proposal numbers (E-P9) are part 1's and are not restated. Section 6 holds three owner
requests of 2026-12-30 that came after the plan (sort, filter, session names); they are built in the same pull request.

## 1. Scope and stages

Owner requests **F** (CPU, RAM and VRAM allocations by repository and session, linear or log scale) and **G** (a
statistics screen: utilisation, admission, queue depth, delays).

| Stage | Contents | Needs | Review class | Agent time |
|---|---|---|---|---|
| R | R1 and R2 of section 2: values recorded for the Stats screen | stage 1 of part 1 (the tier vocabulary) | write-only telemetry from the admission recorder: its own small review | under one session |
| 3 | The Alloc screen (view 3 of `aira top`; `aira tui` keeps its one Top tab), the Stats screen (view 4), and with Alloc the removal of the `S` roll-up (E-3) | stage 2b of part 1 (view framework, key table, list fields `repo` and `repo_name`) | read verbs | one to two |

Stage R lands straight after stage 1, so its figures accumulate before the Stats screen ships. The Stats screen does
not depend on it: it prints "not recorded" for a window that has no values.

## 2. Stage R: what is recorded

Not recorded today (E18). Each such figure is shown on the Stats screen as "not recorded", never estimated.

| Figure | Recorded by | In this build |
|---|---|---|
| Wait by session tier; share of `--priority high`; `--front` uses; small-lane grants | R1: four columns on the grant row of `confine_admit_observations` (`tier`, `job_priority`, `pushed`, `lane`); the daemon knows all four at the grant | yes, stage R; figures appear from the day it ships |
| RAM cap over time; CPU actually used; CPU pressure; VRAM reserved and free | R2: five columns on `confine_memory_samples`, from values the list reply already computes | yes, stage R |
| Memory-watchdog kills; CPU-weight changes | R3: a machine-wide event table | no: proposal |

R1 writes from the admission recorder (write-only telemetry, AIRA-413): it adds values to a row already written and
adds no query. That is why it gets a pull request and a review of its own. Every column is nullable and is added only
when `pragma_table_info` lacks it, so the step is safe to run again (E3); the confine database version rises by one.
An older binary writes rows without the new values, and they read as "not recorded".

| Test | What it would catch |
|---|---|
| A granted `lowest`-tier, pushed, lane job writes exactly those four values | wrong attribution |
| With the recorder failing, the grants and their order are unchanged | telemetry that can affect admission |
| A sample row carries the five R2 values the list reply showed at that moment; an unknown value is NULL | a zero standing in for "not known" |
| The column step run twice, and on a new empty database | a duplicate-column failure |

## 3. Part F: the Alloc screen (view 3)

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

- **Grouping** (`g`): repository then session, or session then repository. Those are the owner's two words; a flat
  list by either is the same rows with the children left out, and is not built.
- **Bar** (`b`): RAM, CPU or VRAM gets the bar; the others stay as numbers. Each bar is one group's reservation; the
  solid part is what is in use and the light part is reserved and unused.
- **Scale** (`L`). Linear: length is reserved over the slice cap. Log: length is log(reserved) between 16 MB and the
  cap, so a 200 MB session stays visible beside an 80 GB one. In both, the solid share INSIDE a bar is linear (used
  over reserved). Log lengths do not add, so a parent's bar is never drawn as its children end to end: children are
  listed beneath with their own bars. The header says which scale is on and that only the figures are exact.
- **Enter** or a double-click opens the Jobs view limited to that group: a repository, a session, or a session in one
  repository (a badge shows the limit; Esc clears it). Row
  selection by click and the wheel come from part 1's mouse entry point; this view adds no mouse code.
- **E-3.** The `S` roll-up mode of the Jobs view (14 references to `SessionRollup`) is deleted; `S` opens this view
  grouped by session, which shows the same columns plus VRAM and repository and counts every queued job (E13).

| Figure | Source | When not known |
|---|---|---|
| RAM reserved | the admission ledger's charge per job (`reserve_bytes`) | job counted under `unevaluated`, never as 0 |
| RAM used | the job's cgroup `memory.current` (`rss_bytes`) | `?` |
| CPU reserved | the ledger's cores per job: new list field `cpu_reserved` | `?` |
| CPU used | rate from two `cpu.stat` samples (existing client code) | blank on the first frame |
| VRAM | the declared `--vram` (`vram_bytes`); use per job is not tracked by anything, so the column is headed `declared` | `?` |
| Repository | the list fields `repo` and `repo_name` (part 1, section 6); they come from the job's directory, so a daemon restart loses nothing | the label the Tiers view uses: `(repository unknown)` while a directory is unread or unresolved, `(none known)` for the stored "none", which also stands for a git that did not answer |
| QUEUED | `queued_by_owner` (part 1, section 6): the daemon's count per session and repository hash over the whole queue, not the 64 listed rows | a waiter with no hash counts under `(repository unknown)` |
| Cap | slice ceiling, CPU capacity and VRAM budget from the list reply | as the bars say today |

Invariants: (I-F1) the groups' reserved RAM sums to the ledger total in the same reply; (I-F2) an
unknown figure is `?` and is left out of sums that then say `at least`; (I-F3) a non-zero value never gets a
zero-length bar; (I-F4) order by bar length equals order by value in both scales. Deferrals: finished-job allocations
by repository; per-job VRAM use.

| Test | What it would catch |
|---|---|
| Group sums equal `scope_bytes`; a job with no reserve is counted as unevaluated | summing caps instead of charges (the AIRA-192 defect); unknown as zero |
| Property test on the scale function: monotone, non-zero stays visible, linear within one cell | a log bar that reorders or hides a small group |
| Nested: children sum to the parent's figures in both groupings | double counting worker sub-scopes |
| VRAM use column never prints a number | a declared figure passed off as use |
| 200 queued jobs over 5 owners and 3 repositories, 64 listed: every group's QUEUED count is exact in both groupings | the roll-up's undercount returning in a new view |
| `S` in the Jobs view opens Alloc grouped by session; no `SessionRollup` reference remains | a half-removed mode |

## 4. Part G: the Stats screen (view 4)

**From-scratch minimum.** One read of what is already recorded (E17), for a window chosen with `h` (hour), `d` (day)
or `w` (week), drawn as numbers and one-line sparklines. Nothing is estimated; what is not recorded is listed as such.

**One new read verb, `confine-trends <1h|24h|7d>`** (CLI `aira confine --trends`). It returns up to 60 time buckets
from `confine_memory_samples` (at least two samples wide, so that a sample a second late leaves no gap) and the
aggregates below from `confine_runs`, over jobs only: a suite's workers and a job's own nested jobs are left out. The daemon caches a reply per window (10 s,
60 s and 5 min; on a copy of the live history, 62,282 jobs in 7 days, the first read took 1.8 s and the next 0.7 s) under the existing history timeout; on a timeout the reply is
`unevaluated`. The screen fetches on entry, on a window change, on `r` and when the cache period has passed.

| Panel | Shows | From |
|---|---|---|
| RAM | reserved, used (slice anonymous memory), machine memory available: sparkline, mean and maximum; cap as of now | samples |
| CPU | cores reserved against capacity: sparkline, mean, maximum | samples |
| Queue | depth over time as a sparkline, mean and maximum; jobs running | samples |
| Admission | jobs started, started at once against after a wait, never ran; wait median, 90th percentile and maximum; waits by reason (`cpu`, `ram`, `head`, `ceiling-cut`, `exclusive`); from stage R on, wait by session tier and the counts of section 2 | runs; grant rows |
| Ends | normal, failed, out of memory, wall timeout, signalled, unattributed kill | runs |

Revision 1's "Over-reservation" and "Top 10 commands" panels are dropped: `aira confine --budget` and `aira confine
--stats --by slowest|wasted` already answer both, and the screen's footer names those commands. With them gone the
reply carries no command text of any kind: no key, no label, no `argv_preview`. A bucket with no sample is a gap in
the sparkline, not a low bar; a window reaching back before the first sample says `recorded since 2026-12-25`, and one
reaching back before the first job kept says `jobs recorded since ...`. A job whose admission outcome is neither "at
once" nor "after a wait" is counted as `not recorded`, so the parts add up to the jobs that ended.

Invariants: (I-G1) every number on the screen is a recorded value or a plain aggregate of recorded values; (I-G2) no
command text appears; (I-G3) the tick does no history read. Deferrals: per-repository utilisation over time; R3.

| Test | What it would catch |
|---|---|
| Seeded database: buckets, nearest-rank percentiles | arithmetic errors |
| Empty window and NULL samples render as gaps and `no data`; rows from before stage R render `not recorded` | zeros standing in for missing data |
| A canary string seeded into `argv_preview`, `command_key` and `label` appears in neither reply nor screen | command text leaking |
| Second call inside the cache period does no query; a slow query gives `unevaluated` | load on the daemon; a hung screen |

## 5. Wire, cost and defaults

No admit or re-declare frame changes, so no protocol version bump and no refused launches.

| Change | Stage | During a client and daemon mismatch |
|---|---|---|
| R1 and R2 columns; confine database version raised by one | R | additive; an older binary writes rows without them, read as "not recorded" |
| List rows: `cpu_reserved` | 3 | additive; an old client ignores it |
| Verb `confine-trends` | 3 | an old daemon refuses the verb; the client adds its existing restart hint |

Cost: Alloc is built from the list reply the tick already fetches and reads nothing else; Stats reads once per cache
period. Each view gets part 1's two benchmarks (`BenchmarkTopTick`, `BenchmarkTopKeypress`) at 200 x 50 with 60
running and 170 queued jobs, with the same acceptance: no more than the Jobs view costs today.

Defaults chosen here, each cheap to change before the build: a nested list with two groupings and no treemap (3); the
log scale floor of 16 MB (3); no per-command panels in Stats (4); R1 and R2 recorded from stage R, R3 not (2).

## 6. Sort, filter and session names (owner requests, 2026-12-30)

**From-scratch minimum for this part.** One table of columns, each giving a cell its text and its sort value; one
filter text for each view; one name for a session, with where it came from. The rest is drawing.

**Deleted.** The `s` key, its six-value mode list, its cycling function, the five comparison helpers and the
header-to-mode map of the mouse; the header list and the two cell lists that had to agree with it; the per-column
style fields of a row; the `[sort:..]` title and footer badges; the `S` roll-up (section 3).

### 6.1 Sort

Owner: "I pressed "s" hoping to be able to sort by name or session or pid. couldn't sort by any of those", and
"Perhaps "<" and ">" should just change sort column, and the default should be a leftmost with "slot" or "queue
position"?"

- The columns of the Jobs view are one table, `topColumns`: header, first direction, and one function that returns the
  cell's text, style and sort value together. A new column therefore sorts without further code.
- `<` and `>` move the sort one column left or right over every column. At the left end `<` reverses the direction, at
  the right end `>` does. A click on a header sorts by it; a click on the current one reverses. The header carries the
  marker: `SLOT ▲`.
- The default is SLOT ascending: running jobs by slot, then queued jobs by queue position. A move to another column
  starts in its first direction: text A to Z, quantities largest first.
- Running and queued jobs sort together. A cell with no value (unevaluated, or `-` for a queued job's RAM) sorts last
  in both directions. Ties keep slot order. A pool's workers stay under their pool and are sorted among themselves.
- The old `waste` mode had no column and goes; the Alloc screen shows reserved against used.

### 6.2 Filter

Owner: ""/" filter command didn't work." What the real runtime shows:

| Fault | Where | State |
|---|---|---|
| A refresh while typing gave the table the keyboard. The filter line stayed open, and Enter, Esc and `q` all did nothing: the program could only be killed | v0.60, any pause of a second while typing | reproduced on v0.60; part 1 fixed it, with a test (`TestFilterLineKeepsTheKeyboardOverARefresh`) |
| A dialog that opened while typing (the answer to an earlier key) and was closed gave the table the keyboard, with the same result | after part 1, both views | fixed at the one place that gives the focus back |
| The window name shown under SESSION did not match, nor did the repository or the tier | Jobs | the filter matches what the row shows: name, PID, session, tier, repository, command, directory |
| Two or three hex digits matched the random part of ids nobody sees | Jobs, Tiers | a full session or scope id matches from its start only |
| Esc did not clear a filter once it was applied | both views | Esc clears the filter first, then the session limit |
| The Tiers view had no count, and in Jobs a message pushed the filter off the footer | both | the footer starts with `filter "x": 3 of 10 shown (Esc clears)` |

### 6.3 Session names

On 2026-12-30 the tmux socket was unreachable and every session showed as `cc-<hex>`.

- A listed job whose tmux server could not be asked carries `pane_error`: the socket is missing, tmux is not
  installed, or the command failed (with its error). The top views show the first one on a line of its own under the
  view names; the line is there only while the fault is.
- The name shown instead is the session's last recorded one (`confine_runs.session_name`), dimmed. It comes from the
  history read the Tiers screen makes already; the other views ask for it only while a name is missing. With no
  recorded name the short id is shown as before.

| Test | What it would catch |
|---|---|
| Every column of the table: both directions, a missing value last in both; the same through the keys and the clicks | a column that does not sort; missing values first when reversed |
| `<` at the left end and `>` at the right end reverse; a header click sorts, a second one reverses | a wrap-around; a click that cannot reverse |
| The highlight is on the same job after each sort | acting on another job |
| Filter on a real runtime, Jobs and Tiers, mouse on and off, a refresh in mid-typing; then Esc | a lost keyboard; a filter that cannot be cleared |
| A dialog opened and closed while the line is open | the keyboard given to the table |
| A listing with `pane_error`: the notice, the stored name dimmed, the live names plain; both gone when tmux answers | a stored name shown as live; a notice that stays |
