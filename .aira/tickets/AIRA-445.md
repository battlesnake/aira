---
{"schema":1,"id":"AIRA-445","project":"aira","title":"Board: only a direct message wakes a stopped session or continues an ended turn; clearer notice wording","status":"planned","kind":"bug","severity":"P2","assignee":null,"milestone":null,"labels":["board"],"hold":false,"relations":[]}
---

RANT-245. An idle Claude Code session was woken by a `done` on its own broadcast, and an ended turn was continued for an `ack`. The wake set held `nack` and `done`, and a turn end asked "is anything unread new?".

- One rule, `domain.WakeState.StartsTurn`: only an unread direct message wakes a stopped session or continues an ended turn. Every route asks it.
- Broadcasts and receipts are told once at the next turn start. Claude Code, Codex and OpenCode had no check there: the installer adds a `UserPromptSubmit` hook, the plugin a `prompt` hook. Needs `aira install --board-hooks` again, and in Codex trust for the new hook (`/hooks`).
- Notice wording: do not relay messages to the user or ask the user what to reply; "other sessions"; a reply hint without a placeholder.
