---
{"schema":1,"id":"AIRA-425","project":"aira","title":"Message board: a project broadcast reaches sessions working in that project, and post says who is told","status":"planned","kind":"bug","severity":"P2","assignee":null,"milestone":null,"labels":[],"hold":false,"relations":[]}
---
2026-12-28: a handoff posted with --project clops and no --to reached nobody: the receiver worked in that checkout but had never run msg subscribe, and post gave the sender no sign of it. Receivers now get the broadcasts of the project they work in by default, post reports its audience and warns when it is empty, an unaddressed post is refused, and aira msg agents lists identities. Design: docs/plans/2026-12-28-board-default-audience.md
