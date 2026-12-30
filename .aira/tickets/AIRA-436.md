---
{"schema":1,"id":"AIRA-436","project":"aira","title":"aira msg post --all: one board message to every session, with a dry run","status":"planned","kind":"feature","severity":"P2","assignee":null,"milestone":null,"labels":["board"],"hold":false,"relations":[]}
---
Owner, 2026-12-30: is there an easy way to message all sessions, e.g. to say that disk space is low. Today a post without --to reaches one project, so reaching everyone needs a loop over projects and a session in two projects gets two copies. Add post --all (one message, every session, once), post --dry-run (print the audience, write nothing), and harness and unread count in aira msg agents. Audience decisions stay in domain.BoardReader (AIRA-425).
