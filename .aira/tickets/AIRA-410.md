---
{"schema":1,"id":"AIRA-410","project":"aira","title":"Harness-neutral confine job owner: use the board's session table (WP-31 interim)","status":"in-progress","kind":"feature","severity":"P2","assignee":null,"milestone":null,"labels":["harness"],"hold":false,"relations":[]}
---
WP-31 interim (docs/plans/2026-12-24-plan-addendum-resources-board-harnesses.md). Confine job ownership reads only CLAUDE_CODE_SESSION_ID, so Codex, Antigravity and OpenCode sessions get an inferred @cwd owner shared by every session in a directory of that name. Use the board's four-harness table from one shared place; existing cc- owners unchanged; AIRA_CONFINE_OWNER still wins. Daemon-attested identity (full WP-31) is out of scope.
