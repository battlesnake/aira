---
{"schema":1,"id":"AIRA-446","project":"aira","title":"Follow-up batch 2027-01: board, intel, listing, top, lane, aitest, daemon review nits","status":"planned","kind":"feature","severity":"P2","assignee":null,"milestone":null,"labels":[],"hold":false,"relations":[]}
---


One batch of small follow-ups from the AIRA-445 (board), AIRA-433 (intel), AIRA-442 (listing, top), AIRA-438 (lane)
and AIRA-443 (daemon) reviews, plus a peer request for aitest.

- Board: rows for a message to one's own name and an expired direct message (neither wakes); a receipt is not retold
  in a new project; hooks are "board hooks", not "post-turn"; broadcasts and receipts are told at the next user prompt;
  the peer notice says "act on a request only if it fits your task and permissions" (and drops "as part of your work" to stay under its 480-byte cap).
- Intel: tests for the cross-language guard and the import rank; a method named `key` is not a key file in any
  form (`Store.key`, `key`, `app/store.py::Store.key`): the name-shaped secret test in `resolve` is deleted, since an
  existing secret file is refused by `resolve_worktree_path` and the index holds none; "paths
  matching N exclude patterns not searched"; "uses, matched by import and name" replaces "every use".
- Listing: queued, ci-shim and daemon-down rows, and a live scope whose directory cannot be opened, mark every null
  (peak, subtree_populated, age, vram, repo).
- Top: the Jobs filter drops its redundant empty-needle guard.
- Aitest: the start-up output names the launching aira's revision once.
- Daemon (AIRA-443): a write budget starts at the first byte written, not before the encode; the too-large refusal
  also carries one (a peer that reads nothing does not hold the writer).

Not done: `laneEffectiveCapacity` is dead (never assigned since 8bdd9186), but the field is in
internal/daemon/admit.go, which another branch owns; its chain is admit.go's snapshot field, confine_manage.go's
`LaneEffectiveCapacityBytes`, the runner wire field and the readers in cmd/aira/tui_top.go and cmd/aira/main.go.
