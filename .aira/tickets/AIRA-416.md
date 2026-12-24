---
{"schema":1,"id":"AIRA-416","project":"aira","title":"confine --wait exits with the waited job's own status (WP-03)","status":"in-review","kind":"bug","severity":"P1","assignee":null,"milestone":null,"labels":[],"hold":false,"relations":[]}
---
WP-03 of docs/plans/2026-12-24-state-machine-architecture-plan.md. Finding honesty-errors/wait-exit-zero-on-failed-job: aira confine --wait exits 0 when the waited job failed, was cancelled or never ran, so '--wait gate && merge' merges on a failed gate. Required: exit with the job's exit code when established, 3 (U_CONFINE_OUTCOME_UNKNOWN) when not, --wait timeout and not-found codes unchanged.
