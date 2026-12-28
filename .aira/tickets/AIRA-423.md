---
{"schema":1,"id":"AIRA-423","project":"aira","title":"intel: checker run time must not include the admission wait; doctor must say when the base index is behind the default branch","status":"in-review","kind":"bug","severity":"P3","assignee":null,"milestone":null,"labels":["intel"],"hold":false,"relations":[]}
---
Two follow-ups to v0.59 (docs/plans/2026-12-25-intel-v3-review-notes.md, OPS-4). (1) diff_diagnostics bounded each checker at 15 s from spawn, but the checker runs under aira confine, so the admission wait counted: on this box 46% of jobs booking at most 1G waited over 15 s in the last 3 days (11100 of 23872). (2) aira intel doctor printed a base_sha behind origin/master as plain ready: doctor and status never start a sync, so after a restart they show the last synced base.

## Findings

1. The stale base was an index that had not been synced since the restart, not a wrong base rule. The service was
   restarted on 2026-12-26 at 12:45; local master stood at 65d69b5f until 13:47 and origin/master was already at
   ed17f200. `doctor` and `status` print the last synced base and never start a sync; sync, and the first index query,
   do. The sync recorded at 19:45 that day landed on origin/master (d2f24b6a) while local master was ed17f200, and a
   sync from a linked worktree gives the same base. So the base rule is unchanged.
2. A checker ran under `aira confine` with one 15 s clock that started at spawn. The Go client also gave up at 15 s.

## Built

1. `doctor` says when the index is behind the default branch, and names the commit. Its status stays `ready`.
2. The 15 s bound is now `aira confine --timeout`, whose clock starts when the job is released to run. One request has
   a 240 s bound on all its checker runs, admission waits included. A checker still queued then, or refused, has the
   outcome `unevaluated`. The clients wait up to 5 minutes for `diff_diagnostics`, and it runs on the sync pool so that
   queued checkers cannot block the fast queries.
3. At the 240 s bound the service sends SIGTERM to the `aira confine` launcher it started and reads the trailer. This
   is the one exception to "stop a confined job with `aira confine --kill`": the service is the launcher's parent. It
   does not use `aira confine --kill`: that is refused from the service, whose inferred owner differs from the job's.
4. A `diff_diagnostics` request that waited over 45 s for a worker starts no checkers, as its client would be gone.
5. The output of a checker that confine reports as killed (its bound fired, or `terminated-by=` is not `normal`, as
   for `oom`) is never parsed: partial output can parse and would read as a result.

Accepted: a wait longer than 240 s still gives no diagnostics (about one in five small jobs waited over 120 s in the
last 3 days). The head and base runs of every checker queue one after another in that bound, so an answer is often
partial here; one confine job per request would need one wait, and is left for a later ticket. Up to four queued
`diff_diagnostics` requests can hold up an explicit `aira intel sync`.
