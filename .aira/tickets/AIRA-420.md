---
{"schema":1,"id":"AIRA-420","project":"aira","title":"Memory-killer helpers: by-cgroup narrowing, queued supervisor verb case, oom-steer restart restore","status":"planned","kind":"bug","severity":"P2","assignee":null,"milestone":null,"labels":["daemon","watchdog"],"hold":false,"relations":[]}
---
Three small defects in the two memory-killer helpers, from `docs/plans/2026-12-24-review-findings.md` and the AIRA-419 review.

1. `chooseByCgroup` narrowed against the current subtree, not the winning tree, so repeated halving could end on a victim far below half of the tree and below the minimum victim size.
2. `isConfineSupervisorCmdline` matched `confine` case-sensitively while the CLI lowercases the verb, so a queued `aira CONFINE -- x` was not spared.
3. oom-steer (finding `watchdog-killers/oomsteer-never-exercised`; owner decision: keep it, enforcing by default):
   comments still said default-off; a scope left raised by a previous daemon was never restored after a restart;
   the `admitScopeBudgets` comment claimed worker scopes are included.

Not in scope: deleting oom-steer, changing its default, or changing the watchdog's enforce path, thresholds or modes.

## Built

1. Narrowing compares with half of the whole winning tree and stops above the minimum victim size.
2. The verb is lowercased before matching, as `cmd/aira/main.go` does.
3. The first enforce pass on a slice writes the class baseline to every job scope found in the slice directory.
   The ledger cannot supply the list: it is empty after a restart until the supervisors re-declare. Aitest worker
   scopes are left out, because oom-steer never raises them. Comments corrected; the default is still enforce.

Tests that start a daemon now switch oom-steer off, because a test daemon resolves the machine's real `aira.slice`
and its first pass would write to other sessions' jobs.

Accepted: the baseline write also resets a job that chose a higher `oom_score_adj` for itself, as every restore
already does; and a second daemon with its own state directory on the same slice writes the baseline too.
