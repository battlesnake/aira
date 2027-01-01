# Scoped-run admission study (2027-01-01)

**Outcome.** Short test runs launched under `aira confine` wait in admission longer than they run, mostly for CPU
slots. The study proposed moving an idle aitest parent's CPU slot to its first worker. An independent challenge
showed that most of the gain figures were taken before AIRA-438 changed the baseline, and that the move reaches only
the 37% of parents that hold a slot. So only three small things are built (AIRA-449), and the rest waits for one
week of measurement on the new baseline:

1. A lease admitted at 0 CPU slots can book again when it is measured busy. Before, its 0 was permanent
   ([spec](../plans/2027-01-01-zero-slot-rebook.md)).
2. The daemon records each aitest worker's CPU time and wall when the worker's lease ends. 16% of the slice's CPU
   had no recorded owner.
3. `aira confine --stats` shows CPU time per command family, the CPU of each family's workers, and worker
   admissions with their waits.

Scripts, their outputs and the re-measure script are in
[`2027-01-01-scoped-run-admission-study/`](2027-01-01-scoped-run-admission-study/). Each reads aira's own
`confine.db` read-only (one also reads the daemon journal) and prints aggregates only.

## 1. What was claimed, and what was found

"Confirmed" means an independent re-derivation agreed within a few percent. The scripts re-run the figures over a
sliding 7-day window, so their outputs differ slightly from the table. Source "challenge" marks a figure the
challenger computed with one-off queries (some need the daemon journal's lane-grant lines): it is reported as the
challenge gave it, and no committed script prints it.

| Claim in the proposal | Finding | Source |
|---|---|---|
| In 24 h, 3,664 runs waited on CPU against 1,026 on RAM | Confirmed: 3,657 against 999 | challenge |
| All 32 slots booked in 83% of minutes | Confirmed (83.2%). But in the same 24 h the ledger was above 32 in 43.9% of minutes, because AIRA-438 lets measured-short jobs start beyond the ceiling; over 7 days, 7.0%. The slice used 0.36 cores per booked slot | challenge |
| An idle parent (0.025 cores at p50) waits p50 61 s for its first worker | Confirmed over 7 days (60.5 s), but it blends two regimes: 77.2 s in the 5.9 days before the first AIRA-438 grant, 40.1 s in the 1.1 days after. Runs with a CPU wait fell from 56.9% to 31.2%. Uncontrolled: holiday mix, 8,941 against 11,750 runs a day | challenge |
| A lease admitted at 0 slots is never booked again | Confirmed: `baseCPU` had one assignment, in the idle downgrade | code, challenge |
| The move cuts first-worker wait by 12.2 of 29.3 h/day | 12.1 h/day reproduced (challenge), but 29.3 h/day is the wait behind slot-holding parents only. All first-worker wait is 77.4 h/day and all worker wait 168.5 h/day; 62% of first-worker wait is behind parents that already hold 0 slots, which have nothing to pass | challenge (12.1); `slot_move.py` (the rest) |
| Up to 124.5 of 768 slot-h/day freed | About 9 times too high. Auto-resize already downgrades these parents: 64% of slot-holding parents, and all but a handful of those that live 330 s or more, at p50 196 s after their grant (p10 182, p90 209). Capped there, 12.5 to 14.4 slot-h/day remain (1.6 to 1.9% of 768) | `slot_move.py`, `autoresize_journal.py` |
| 84% of slot-holding parents have missing or short history | A misreading: the 84% was "measured under 0.10 cores in that run". Rebuilding the CPU rule, 69% of slot-holding parents had a history whose p80 is at or above the 0.10 threshold; 25% had fewer than 3 samples | challenge |
| A parent that works hard runs unbooked for at most one 30 s interval | Unsupported: a rate needs two readings, so the first comes 30 to 60 s after a lease appears, and a CPU-bound scope aged to weight 10 measured under 0.25 cores in 41% of 30 s windows | challenge |
| 99 such parents at once with 0.97 cores summed | Joins two instants: 99 at once (64 of them already past 330 s, so already at 0 slots today) and, separately, 0.97 cores with 6 live | `slot_move.py` (99, 64); challenge (0.97 cores, 6 live) |
| Every worker books 1 core with no measurement to correct it | Wrong for the live path: auto-resize reads worker scopes and downgraded 137 workers in 7 days. What was missing is recorded worker history | `autoresize_journal.py` |
| 57 of 356 CPU-h (16%) over 31 h has no owner | Confirmed: 16.4% over 32.6 h | `worker_cpu_share.py` |
| A family percentile cuts 311 GiB-h a week but adds about 267 OOM kills | Confirmed: at p90, 312 GiB-h less booked and 264 more kills (open-loop replay) | `memory_replay.py` |
| Stripping the worktree root saves about 15 GiB-h a week, about 2% of over-booking | Confirmed with a list of each repository's checkout paths: 15.0 GiB-h, 1.9%. That list names private checkouts and is not committed (`memory_replay.py REPO_PATHS`). Without it the script rewrites only paths whose checkout still exists: 3.4 GiB-h, 0.4% (2027-01-02). Either way at most about 2% | `memory_replay.py` |

## 2. The proposal

"Start at 0, re-book on measurement": admit or move a lease to 0 CPU slots with `baseCPU = 1`, so the existing
auto-resize rebound (0.25 cores measured in a 30 s pass) books it again. Two cases:

1. A worker claim that names its parent takes the parent's slot in the same ledger step; the parent drops to 0 and
   keeps its base.
2. A job whose own history already says idle is admitted at 0 with a base, instead of a permanent 0.

It also proposed recording aitest worker CPU and showing CPU in `--stats`, and recommended not building a family
percentile, repo-relative signatures, flatter CPU ageing or a preflight-only mechanism.

## 3. The challenge's corrections

Beyond the figures in section 1:

- **The code base was stale.** The proposal was read against a checkout 126 commits behind the installed daemon. That
  daemon already had AIRA-438 (a measured-short job may start beyond the CPU ceiling, in a bounded pool of 4 slots) and
  AIRA-447 (the label never keys history). The proposal's "possible third case" was already built, with a bound.
- **The refutation test could not fail.** "First-worker p50 below about 40 s" was already met without the change.
- **The freed slot goes to the queue, not to the worker.** A slot freed by the parent is granted to the first waiter
  that fits in queue order, and the worker is the youngest. Realising the gain needs a queue jump past other CPU waiters.
- **Closed-loop flip.** A delegating parent's wall includes its workers' wait. As recorded, 16.9% of 0-slot
  single-worker parents average 0.10 cores or more; without the first-worker wait in the wall, 48.6% would (both
  reported by the challenge). Shorter
  worker waits raise parents' measured cores and push today's 0-slot parents to 1 slot.
- **Rebounds eat the lane pool.** A rebound books without the ceiling check, and AIRA-438's bound counts every slot
  above the ceiling. More 0-slot leases with a base means more of that. AIRA-449 states the worst case (spec, section 4).
- **Restarts undo a move.** 22 daemon starts in 7 days (reported by the challenge). A re-declare carries the client's grant-time slots, so a
  parent that gave its slot away would come back at 1 beside its worker at 1.
- **The trigger is an unverified client field.** The parent scope id a worker claim carries is checked for shape only.
  Used to zero a lease's CPU, any same-user process could zero another session's job.
- **The slot leaves with the first worker.** A pool that respawns workers pays the wait again, and a parent that works
  after its pool runs at 0 slots until a rebound.
- **The two cases pull against each other.** The better a parent's idleness is known, the more likely it is already at
  0, and then case 1 has nothing to pass.

## 4. What is not being built, and why

| Not built | Why |
|---|---|
| Parent-to-worker slot move | It reaches only parents that hold a slot: 37% of parents. 62% of first-worker wait is behind parents already at 0 slots. Auto-resize already frees idle slot-holding parents near 196 s after their grant, so the freed slot-hours are 12.5 to 14.4 a day, not 124. It needs a queue jump, is undone by restarts and is triggered by an unverified field |
| Family memory estimate at a percentile instead of the maximum | At p90, about 267 more OOM kills a week in the replay (264 re-derived) for 311 GiB-h less booked: bounded over-admission turned into kills |
| Stripping the worktree root from signature paths | About 2% of over-booking (15 GiB-h a week). Most signature uniqueness comes from the test selection itself, and RAM is not the binding resource |
| Flatter CPU ageing | Owner-approved design; its net effect is not measured, and `AIRA_CONFINE_CPUWEIGHT_FLOOR` can test it without code |
| A preflight-only mechanism, or short jobs at 0 slots | AIRA-438 already covers measured-short jobs, with a bound |
| Pinned-memory over-booking (about 2,949 GiB-h a week) | Why so much remains is not established: measure first |

## 5. Re-measure for one week on the new baseline

The gain figures above are 7-day blends taken mostly before AIRA-438. The next decision is taken after one week on the
installed AIRA-449 (which also gives the worker CPU the decision classifies on), with
[`remeasure.py`](2027-01-01-scoped-run-admission-study/remeasure.py). It links workers to parents exactly, through
the parent scope id the daemon now records. Its last line is the decision:

| Decision | When |
|---|---|
| `unevaluated` | Fewer than 6.5 days on the baseline; fewer than 90% of granted workers have an ended-lease row, or fewer than 90% of those carry CPU; or slice CPU and recorded run plus worker CPU differ by more than 5% |
| `revisit-idle-rule` | More than 25% of jobs admitted at 0 slots booked again (11.5% averaged 0.25 cores or more before), or more than 50% of aitest parents hold a slot (37% before): the idle rule is wrong for them, or flipped as parents' walls shrank |
| `build-charge-once` | First-worker wait behind slot-holding parents is at least 10 h/day and the single-worker parents' first-worker wait p50 is at least 30 s |
| `do-not-build` | Otherwise |

The worker CPU read races the supervisor's own removal of the worker scope, which follows the release of the lease;
a lost read is recorded as unevaluated, and the first rule says whether that happens too often.

## 6. Follow-up option: charge a parent and its first worker once

If the re-measure says `build-charge-once`: a worker claim whose parent holds a slot, and has no other 0-slot worker
live, is enqueued at 0 slots; the parent keeps its slot, and the idle downgrade skips a parent while such a worker is
live. The parent's booking is the worker's.

- Against the slot move it needs no fit bypass (0 slots always fits), never leaves the pair booked under 1 while the
  worker runs, comes back the same after a restart (parent 1, worker 0), and lets a later sequential worker ride too,
  with no stored state.
- Cost: one parent lookup at worker enqueue and one condition in the idle downgrade.
- **Condition:** the claiming peer must be inside the named parent scope (the re-declare holder gate's check), so no
  process can zero another session's booking by naming it. It helps only parents that hold a slot; for the others the
  lever is who goes first, a priority decision for the owner.

Not evaluated: running a one-worker selection inside the parent's scope with no second admission.

## 7. Scripts

| Script | Figures |
|---|---|
| `slot_move.py` | Parents holding a slot, first-worker wait split, freed slot-hours, parents' average cores, parents at once |
| `autoresize_journal.py` | Downgrades, rebounds and their delay after the grant (needs a journal extract) |
| `memory_replay.py` | Over-booking by basis, signature collapse, the root-stripping and family-percentile replays |
| `worker_cpu_share.py` | Share of slice CPU no recorded run owns |
| `zero_slot_jobs.py` | Jobs admitted at 0 slots, at once and busy (spec section 4) |
| `remeasure.py` | The one-week re-measure and its decision |

`outputs-2027-01-01.txt` holds their outputs when this was written. `test_remeasure.py` checks the re-book count
of `remeasure.py` (`python3 -I test_remeasure.py`).

`memory_replay.py` models the sizing code at ed17f200, 126 commits behind the e8344afb base this change is built on
(the same kind of lag section 3 faults the proposal for; whether those commits change the sizing is not checked).
The replay prints its own fidelity: in the committed output, 17,420 of 21,675 unpinned bookings are within 1% of the
recorded booking.

Reported by the challenge and not printed by any committed script: 3,657 against 999 runs waiting (section 1); 83.2%,
43.9%, 7.0% and 0.36 cores per slot; the before/after AIRA-438 split of first-worker wait (60.5, 77.2 and 40.1 s;
56.9% and 31.2%; 8,941 and 11,750 runs a day); the rebuild of the CPU rule (69%, 25%); 41% of 30 s windows; 12.1
h/day; 0.97 cores with 6 live; 16.9% and 48.6% (section 3); and the 22 daemon starts.
