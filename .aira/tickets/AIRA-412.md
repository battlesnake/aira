---
{"schema":1,"id":"AIRA-412","project":"aira","title":"aira install: a slice limit that differs from its declaration must not block the daemon upgrade; status shows declared and live","status":"in-review","kind":"bug","severity":"P1","assignee":null,"milestone":null,"labels":[],"hold":false,"relations":[]}
---

WP-01 of `docs/plans/2026-12-24-state-machine-architecture-plan.md`, the part that needs no owner decision. Findings: `install-release/live-limit-verify-blocks-daemon-upgrade`, `admission-core/slice-high-above-max`.

## Problem

`aira install` compared the slice's live limits with the declared ones before it published and restarted the daemon, and failed on any difference. A half-applied resize (a `set-property` drop-in holding the soft limit at 60 GiB over a 50 GiB hard limit) therefore left a new client talking to an old daemon, and `aira install --status` showed nothing wrong. A flag-less reinstall also re-derived MemoryHigh from MemoryMax.

## Change

- The comparison runs after the daemon is upgraded and never fails the install. Each limit is `applied`, `pending` (naming the drop-in that sets the live value, if one does) or `unevaluated`.
- `--status` shows declared beside live for MemoryMax, MemoryHigh and MemorySwapMax, lists drop-ins aira did not write by path, and reports a soft limit at or above the hard limit as inert.
- A flag-less reinstall keeps the declared MemoryHigh. A new maximum without `--memory-high` still derives it, and says so.
- The delegation check no longer compares limits, so a resize is not reported as "pending re-login".

## Not done here

- The template's values, and whether MemoryHigh stays in it: owner decision.
- The daemon's list and `aira top` still show the soft limit as `set` when it is inert.
