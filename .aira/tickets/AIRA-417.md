---
{"schema":1,"id":"AIRA-417","project":"aira","title":"Bind ARDR re-declare to the lease's own holder (WP-05)","status":"in-review","kind":"bug","severity":"P2","assignee":null,"milestone":null,"labels":["security"],"hold":false,"relations":[]}
---
WP-05 of docs/plans/2026-12-24-state-machine-architecture-plan.md. Findings: security/ardr-redeclare-takeover, security/ownership-controls-are-advisory. A re-declare frame from any same-user process re-anchors, re-prices and (with a non-empty parent) kills another session's job on EOF. Bind the live lease to its stored pid and start tick, an absent lease to the pid in the scope id (job) or membership of the parent job's cgroup (worker); take the EOF kill from the stored lease; log every re-anchor. No wire change.
