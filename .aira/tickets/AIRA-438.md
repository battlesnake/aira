---
{"schema":1,"id":"AIRA-438","project":"aira","title":"Small-job lane: proven-short jobs may overbook CPU slots","status":"in-review","kind":"feature","severity":"P2","assignee":null,"milestone":null,"labels":["confine"],"hold":false,"relations":[]}
---
Owner decision (2026-12-31): "small jobs should be able to overbook CPU too."

Short automated steps (hooks, quick checks) wait minutes for a CPU slot behind long jobs although they use a few core-seconds. Measured over 7 days to 2026-12-31: 62,196 finished runs, 52,860 of them booking at most 1G; small jobs waited p50 24 s and p80 745 s, and 79% of their wait hours were on CPU slots. The small-job lane (AIRA-350) reorders them but cannot create a slot: every lane job still needs one of the R x NumCPU slots.

Change: a small-job-lane job whose own measured history says it is short (P80 wall at most 60 s over the recent runs of that command line; its command family, which `--label` can choose, does not count) may be granted when only the CPU slot ceiling refuses it, on up to an eighth of the ceiling more (4 slots of 32). Those slots are counted apart, so ordinary jobs and suite workers see the ceiling exactly as today. A job with no history is not overbooked. An overbooked job that runs long is never killed: it keeps its place until it ends and so blocks further overbooking. Off in CI mode, as the lane is. One daemon environment value turns it off or sets the bound; default on.

Spec: docs/plans/2026-12-31-lane-cpu-overbook.md (rule, invariants, tests, first-week check, rollback, deferrals). Measurement scripts and their outputs: docs/dev/aira-438-lane-cpu-overbook/.

This ticket covers the spec and the build; the build follows after plan review (admission class: two-loop review is mandatory).
