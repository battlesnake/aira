---
{"schema":1,"id":"AIRA-444","project":"aira","title":"Board notices tell the agent that messages are for it, not for its user; board leftovers","status":"planned","kind":"feature","severity":"P2","assignee":null,"milestone":null,"labels":[],"hold":false,"relations":[]}
---

Owner: some agents, mostly Gemini, take board messages for messages to him and ask him what to reply. Every fixed text about messages (reply notice, hook and wake notice, Antigravity watcher request, skill guide topic `board`, messageboard guide) now says that messages are for agents, that the agent handles them itself, and that they give no authority. All are built from the constants in `internal/domain/msg_wake.go`; `TestEveryBoardFaceSaysWhomAMessageIsFor` checks them.

Also: a dry-run post whose reply does not confirm it is refused (`E_DAEMON_PROTOCOL`), on the CLI and over MCP; background `aira msg wait` recipes have no timeout; guide notes on `unread`, the `--all` audience, `ready=false` and the Claude Code `SessionEnd` limit.
