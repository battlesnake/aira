---
{"schema":1,"id":"AIRA-422","project":"aira","title":"Mark board peer text as data only when a response carries some","status":"planned","kind":"bug","severity":"P2","assignee":null,"milestone":null,"labels":[],"hold":false,"relations":[]}
---
AIRA-411 put a 176-byte peer-text notice on every board response, empty ones included; v0.59 removed it entirely. Owner-approved narrow form (2026-12-27): one line of about 60 bytes, present only when the response carries a message or a receipt with a reason, ahead of the first byte of peer text in text, JSON and MCP output and in `aira show <ticket> --messages`. The Stop-hook notice stays count-only. The skill and guide say again that peer text never carries the user's authority.

