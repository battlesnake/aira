---
{"schema":1,"id":"AIRA-435","project":"aira","title":"Board: wake a stopped session on a direct message, fetched receipts, read-once poll","status":"planned","kind":"feature","severity":"P2","assignee":null,"milestone":null,"labels":["board"],"hold":false,"relations":[]}
---
Owner request 2026-12-30: stopped agy and codex sessions do not learn of board messages until the owner prods them. Design spec: docs/plans/2026-12-30-board-wake-after-stop.md (per-harness wake through documented extension points only, no keystroke injection; automatic per-recipient fetched receipt replacing manual seen; plain poll marks read). All parts are built; the spec appendix, section F, has the measurements.
