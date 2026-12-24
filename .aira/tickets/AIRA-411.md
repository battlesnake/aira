---
{"schema":1,"id":"AIRA-411","project":"aira","title":"Board notice must carry no peer text; read verbs mark peer text as data","status":"in-review","kind":"bug","severity":"P1","assignee":null,"milestone":null,"labels":["board"],"hold":false,"relations":[]}
---
WP-06, notice part (docs/plans/2026-12-24-state-machine-architecture-plan.md; findings security/board-hook-injects-peer-text and mcp-skill-msg/board-hook-injection). The post-turn notice carries the sender's self-declared name and up to 120 bytes of message body into another session as a harness instruction. Make the notice content-free in every harness format (counts plus the read command), and mark the output of the verbs that show peer text as data written by other agent sessions.
