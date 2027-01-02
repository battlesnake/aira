# A lease admitted at 0 CPU slots can book again

Status: BUILT, 2027-01-01. Ticket: AIRA-449. Read against `origin/master` at `e8344afb`. The study behind it, with
what was proposed and not built: [`docs/dev/2027-01-01-scoped-run-admission-study.md`](../dev/2027-01-01-scoped-run-admission-study.md).

## 1. Problem

Admission books a job at 0 CPU slots when its history says it is idle: at least 3 runs, 80th percentile wall of 5 s
or more and 80th percentile use under 0.10 cores (`resolveAdmitCPU`). Auto-resize books a 0-slot lease back to its
`baseCPU` when a 30-second reading shows 0.25 cores or more. But `baseCPU` was set in one place only, the idle
downgrade, so a lease admitted at 0 had base 0 and could never book again: the 0 was permanent. From 2026-12-25 to
2027-01-01, 4,322 aitest parents were admitted at 0, and 3.2% of them averaged 0.25 cores or more over their life. Of
all 5,526 jobs admitted at 0 in the 7 days to 2027-01-01 (services and `--cpus 0` included), 11.5% did.

## 2. Change

- `resolveAdmitCPU` returns a base beside the slots. Only its idle-history branch gives one: 1, or the larger count
  a client sent unpinned, never above the ceiling. `--cpus N` always pins, so from the real client the base is 1.
  A pin (`--cpus 0` included), a service and a request with no cores and no key keep base 0 and stay at 0.
- The enqueue path copies the base into the waiter.
- `newEstablishedWaiter` (the re-declare after a daemon restart) gives base 1 to any lease re-declared at 0 slots.
  The frame carries the slots the lease was granted and not why they were 0.
- Nothing else changes: the rebound, its 0.25-core threshold and its 30 s pass are auto-resize's own.

It only tightens. A lease at 0 always fits the CPU check, so admission decides nothing differently; later, a busy one
books slots it did not hold.

## 3. Invariants

| # | Invariant | Test |
|---|---|---|
| I1 | A lease never books more slots than its base: the rebound sets `cpu = baseCPU`, whatever the measured rate, and the base is fixed at admission (or at the first idle downgrade) | `TestIdleAdmittedLeaseRebooksOnAMeasuredReading` (8 cores measured, 1 booked), `TestIdleAdmitBaseFollowsTheRequest` |
| I2 | A 0-slot lease books again only on a measured reading: a rate from two `cpu.stat` reads of at least 0.25 cores. A single read, or 0.10 cores, books nothing | `TestIdleAdmittedLeaseRebooksOnAMeasuredReading` |
| I3 | A restart returns the admission state: a lease admitted at 0 re-declares the 0 it was granted and comes back at 0 with base 1, and books again on a reading; a re-anchor to a live daemon keeps its base; a lease granted 1 slot comes back at 1 with no base, as before | `TestZeroSlotLeaseSurvivesARestartRebookable` |

A rebound that happened before a restart is not carried over: the lease comes back at 0 and books again at the next
reading of 0.25 cores.

## 4. Worst case: the small-lane pool

A rebound books without the ceiling check (auto-resize). The AIRA-438 lane pool lets a measured-short job start beyond
the ceiling C while `cpu <= N - max(P, T - C)` (T every booked slot, P the overbooked part, N = 4 here). So a rebound
above C takes one place from the pool until the ledger drains, and the ledger reaches **T = C + N + R**, where R is
the summed base of the 0-slot leases that rebound. Before this change R counted only leases the idle downgrade had
moved to 0; now it also counts every lease admitted at 0.

- Bound: R is at most the summed base of the 0-slot leases live at once. A lease admitted at 0 has base 1 unless
  `--cpus` asks more (at most C); a lease the idle downgrade moved to 0 keeps its earlier slots as its base, which can
  exceed 1. In the 7 days to 2027-01-01 at most 65 jobs admitted at 0 were live at once (`zero_slot_jobs.py`); that
  count leaves out leases downgraded to 0 during their life, so it is not a bound on R in slots.
- Expected: at most 2 jobs admitted at 0 that averaged 0.25 cores or more ran at once in those 7 days. A 30 s reading
  can pass 0.25 where the life average does not, so this is a floor, not a bound.
- `TestRebookTakesFromTheLanePool` states it: with the pool full (T = 36, P = 4), three rebounds give T = 39, and no
  short job starts beyond C until T - C is under N again; with the pool empty, two rebounds leave it 2 places.

The cost is slower short jobs while a busy 0-slot job holds a slot it uses. Memory booking is unchanged.

## 5. Known gap

A `--service` or `--cpus 0` lease re-declared after a restart gets base 1 too, and books 1 slot if measured busy. The
frame has no field that tells it apart, and a re-declared lease already loses its service mark. It only tightens.

## 6. Not in this change

The parent-to-worker slot move, charging a parent and its first worker once, and the memory-sizing changes: see the
study, "What is not being built".
