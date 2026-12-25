# Re-declare is bound to the lease's own holder

**Date:** 2026-12-25. **Ticket:** AIRA-417 (WP-05 of the
[state-machine plan](../../plans/2026-12-24-state-machine-architecture-plan.md)).
Closes `security/ardr-redeclare-takeover`; documents `security/ownership-controls-are-advisory`.
Supersedes "same-uid only, no cgroup check" (gate P2-C) of the re-declare design.

## Problem

A re-declare frame names a scope id, sizes and a parent. The daemon asked only that the
peer have the same uid, which every process that can open the socket has. So a frame for
another job's scope re-anchored that job's lease to the sender, replaced its booking, and,
if the frame named any parent, had the job killed when the sender disconnected. Both
halves are reproduced by tests that failed before this change.

## Decision

The frame is unchanged and so is the protocol version. A re-declare is accepted only from
the lease's holder; the frame's word is never taken for who that is.

| Ledger state | Accepted from |
|---|---|
| Lease is live | the pid and start tick recorded at its last anchor |
| No lease, job scope | the pid embedded in the scope id |
| No lease, worker scope | a process inside the parent job's cgroup |

- The peer is SO_PEERCRED's pid plus its `/proc` start tick. An unreadable or zero value is
  a refusal.
- A worker id embeds its suite supervisor's pid, but the socket is held by the broker. The
  frame's parent field says only which scope to look in: it must be a job scope embedding
  the same supervisor pid, and `/proc/<peer>/cgroup` must pass through it. A worker's own
  scope embeds that pid too and is not accepted as the parent.
- Lease kind is a function of the scope id the lease is stored under: `aitest-w<n>` is a
  worker. It decides the kill on disconnect and whether a parent is stored. No kind field
  is added: a second copy could disagree.
- A worker-shaped id therefore enters the ledger in two ways only: worker-admit, which mints
  it, and an absent-lease re-declare that passed the cgroup check. The daemon refuses it in
  a plain admit (`E_DAEMON_PROTOCOL`); the client's own reservation of the name does not
  bind other senders, whose disconnect would then kill another job's worker.
- A duplicate-scope plain admit re-anchors through the same code, so it takes the same gate.
- Every decision writes one line, `re-declare: result=<established|re-anchored|refused>
  code=<OK|E_...>`, with the scope, kind, peer pid and start tick. The new code is
  `E_REDECLARE_NOT_HOLDER` (exit 1, the shape of `E_LEASE_HELD`).

Deleted: the frame-shape kill decision, and the parent-mismatch log (that value now
decides nothing on a re-anchor).

## Observed, not inferred

On 2026-12-25 all 18 `worker-admit-broker` processes on this machine sat directly in
their parent job's `.aira-<scope id>` cgroup, and each had one connection to the daemon.
Both suites with a live worker had the same supervisor pid in the worker id and in the
broker's cgroup. The launch path agrees: a plain `Popen` from the suite, no cgroup move,
and the Go broker dials the daemon in its own process.

## Accepted gaps

- After a restart, a dead supervisor's pid reused by another process that re-declares
  exactly that scope is accepted. The scope id carries a wall-clock stamp, not a start
  tick. This needs a deliberate sender, which is out of scope (`docs/security-model.md`).
- A plain admit of a job scope is not checked against the pid in its scope id. After a
  restart, a process that plain-admits another job's scope id before that job's supervisor
  re-declares becomes the recorded holder; the supervisor is refused and its job runs
  unbooked. Nothing is killed. Closing it means changing fresh admission (outside WP-05).
- A supervisor in a different pid namespace from the daemon embeds a pid the daemon does
  not see, so its re-declare is refused after a restart. The orphan reaper and kill by pid
  already need the shared namespace.
- A suite started inside a worker (nested pytest under the same parent id) has its broker
  in the worker's scope, so its re-declare is refused after a restart.
- A refused holder keeps running under its cgroup cap; its booking is missing from the
  ledger until it ends. The client gives up after 10 refusals, as before.

## Tests

`redeclare_holder_test.go`: takeover refused with lease and job untouched; reused pid
refused; job and worker accepted after a restart, with the refusals beside each; the kill
decision for each kind under a frame that lies; a plain admit of a worker id refused; an
outsider refused by the real cgroup reader; one log line per decision.
The real-cgroup restart gates (`internal/daemon`, `internal/pylib`) cover both kinds end to
end; the worker harness now places its relays in the parent scope, as production does.
