---
{"schema":1,"id":"AIRA-421","project":"aira","title":"CPU weight from measured demand: stage 1 observe","status":"planned","kind":"feature","severity":"P2","assignee":null,"milestone":null,"labels":["confine","daemon"],"hold":false,"relations":[]}
---
Long-lived servers end up at the lowest CPU weight because each job's supervisor lowers cpu.weight on age alone (100 down to 10 over 30 minutes), so a server that has been up for an hour sits below every freshly started test run. The owner's constraint (2026-12-26): CPU priority must follow from what aira measures and never depend on a job declaring itself; an optional override is allowed.

Stage 1 is observe only. The daemon's existing 30 s pass reads each job scope's CPU used, CPU waiting and cpu.weight, logs those raw inputs for every scope on every pass, and logs the class (light or heavy) each of two candidate signals would give it: CPU used alone, and CPU used plus waiting. It writes no cgroup file and changes no existing behaviour, auto-resize included, in any mode. The age timer is untouched.

Spec: docs/plans/2026-12-26-cpu-weight-from-measurement.md. It carries the stage 1 file list and acceptance tests, and the entry criteria the logs must meet before a stage 2 (enforce) is designed. Stage 2 is not part of this ticket and its rule is not fixed by the spec.
