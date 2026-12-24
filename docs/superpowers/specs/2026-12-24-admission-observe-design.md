# Admission record: what the measured-memory rule would decide (AIRA-413, WP-30)

Status: record only; stage 1 of "Admission: the model of record" in the
[plan addendum](../../plans/2026-12-24-plan-addendum-resources-board-harnesses.md). Code: `internal/daemon/admit_observe.go`, `internal/store/admit_observe.go`.

## Scope

The run history cannot say what a rule that reads real memory would have admitted, how much of the
queue test-worker leases cause, or whether the CPU slots or the memory band bind. This records it:

1. **One row per admission decision**: every grant, and the head of the queue when a pass leaves it
   queued (the first waiter in evaluation order still queued; at most one row per waiter and reason
   per 30 s). The row holds today's decision beside the measured rule's two verdicts and inputs.
2. **One memory sample per minute.**

Switch: `AIRA_DAEMON_MEASURED_ADMIT_MODE` = `observe` (default) or `off`. `enforce` is refused with
`E_CONFIG_INVALID` until stage 3 builds it. Always off in ci-shim mode, which has no slice to read.

## The rule being judged

- `slice_verdict`: slice memory + predictions of live leases granted in the last 60 s + this job's
  prediction <= slice limit - 8 GiB (band).
- `free_verdict`: MemAvailable - the same recent predictions - this prediction >= 8 GiB (floor).
- Prediction: highest clean anonymous peak in the last 20 runs of the same repository and command,
  else of its command family, else 1 GiB; never above the job's cap.

The constants are one block in `admit_observe.go`. Every input is stored, so other values can be
judged from the same rows. "Slice memory" is current minus reclaimable cache and slab, the slice
ceiling's measure, which is also the series the replay used.

## Invariants

1. **No admission decision, limit, kill or queue order changes.** The evaluator makes one call, after
   the pass has decided everything; it reads the queue. `TestRecordingChangesNoAdmissionDecision`
   drives one random load through three daemons (off, recording, recording with a full buffer) and
   compares the whole decision state after every step.
2. No file or database access under the admission lock. The pass is copied to a buffered channel with
   a non-blocking send; one goroutine measures, predicts and writes.
3. A failure never reaches admission. An unreadable input is `NULL` with an `unevaluated` verdict,
   never zero. A decision that could not be stored is counted in `lost_observations`.

## Schema (`confine.db`, schema version 2)

`confine_admit_observations`: `decided_at_ms`, `measured_at_ms`, `waiter_seq` (unique within one
daemon run), `scope_id` (joins `confine_runs`), `is_worker`, `decision` (`granted` or `queued`),
`reason` (the `confine_runs.wait_reason` tokens, or `unevaluated` when the pass could not read the
slice), `waited_ms`, `booked_bytes`, `cap_bytes`, `booked_cpu`; `slice_anon_bytes`,
`slice_limit_bytes`, `mem_available_bytes`, `swap_used_bytes`; `predicted_bytes`, `predicted_basis`
(`command`, `family`, `default`, `unevaluated`), `recent_predicted_bytes`, `slice_verdict`,
`free_verdict` (`fits`, `refuses`, `unevaluated`); `worker_*` and `all_*` (`leases`, `booked_bytes`,
`booked_cpu`) as they stood before this decision.

`confine_memory_samples`: `at_ms`, `mem_available_bytes`, `mem_total_bytes`, `swap_used_bytes`,
`slice_anon_bytes`, `slice_file_bytes`, `outside_anon` (JSON, cgroup name to bytes: the 8 largest and
`other`), `leases`, `booked_bytes`, `cpu_booked`, `cpu_total`, `queued`, `lost_observations` (since start).

`outside_anon` lists the slice's siblings under the user manager, a sibling slice by its children
(`app.slice` alone holds nearly everything), as anon + shmem + unreclaimable slab. Retention is 30
days, on the existing prune. An older daemon ignores the two tables, so rolling back is safe.

## Cost

- A pass that records: about 4 us under the admission lock with 40 leases. Others only walk the queue.
- Per recorded pass, off the lock: about 3 ms (4 file reads, 1-2 history queries per decision, one insert).
- Per minute: about 20 ms (each named cgroup's `memory.stat`, one insert). No `/proc/<pid>` scan.
- Disk: about 250 bytes a row; 10,000 jobs a day is 2.5 MB/day, workers and queued rows come on top.

## Risks

- The writer reads memory just after the decision, not at it; `measured_at_ms` shows the gap.
- It shares the one `confine.db` write connection with run records; a pass is one short transaction.
- For 60 s after a daemon restart re-declared leases have no prediction: verdicts are `unevaluated`.
- The verdicts judge the rule under today's admissions, not the state it would itself produce.

## Deferrals

- **Worker predictions.** Test workers claim without a signature, so each is predicted at 1 GiB or
  its cap. Stage 2 (book workers from measurement) must supply one.
- Refusals before the queue (too large, failfast), a query verb and any enforcement.
- Memory outside the user manager (for example `system.slice`).
