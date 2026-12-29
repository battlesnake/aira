---
{"schema":1,"id":"AIRA-428","project":"aira","title":"Message board: agy and OpenCode sessions register and get their notices; hook outcomes are visible per harness","status":"planned","kind":"bug","severity":"P2","assignee":null,"milestone":null,"labels":[],"hold":false,"relations":[]}
---
2026-12-28: OpenCode sessions never registered on the board, and Antigravity (agy) swarm coordinators and idle sessions missed a project broadcast. Two shared causes, plus one that hid them.

Measured on agy 1.6.4 (payloads captured from throwaway sessions: cmd/aira/testdata/agy-1.6.4-hook-payloads.json) and OpenCode 2.6.7 (isolated server, internal/install/testdata/opencode-2.6.7-events.json).

1. aira decided which harness event is a check from an assumed list. OpenCode 2 never loaded the V1 plugin, and does not send the events it waited for. The agy guard accepted only NO_TOOL_CALL, but a session parked in swarm_wait ends with TERMINAL_CUSTOM_HOOK. An agy session that is resumed or prompted was checked only after its turn. Rule now: check at the start of an agy turn (PreInvocation, invocationNum 0: fires on a new session, a resume and every later prompt; SessionStart does not fire on a resume, so it is not used) and at every turn end the harness will continue from. Skip only ends that a notice must not override (error, cancel, a limit) and an active continuation.
2. A subagent was treated as a session of its own: it registered, was nudged, and raised the sender's audience count. agy names the top-level session in rootConversationId; OpenCode in parentID. Subagents are now skipped.
3. Nothing showed that a hook was installed but never ran, or ran and gave up. hook-check now counts one outcome per check in the existing verb_use table, and `aira install --status` prints them per harness.

Also: the agy notice says that the read command needs BypassSandbox (its shell sandbox has a read-only ~/.local/state), and the payload cap is 1 MiB because the payload carries the user's last prompt.

Not solved: no harness hook wakes a session that is idle when a message arrives. It is told at its next turn. The guide says so.
