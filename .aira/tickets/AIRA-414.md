---
{"schema":1,"id":"AIRA-414","project":"aira","title":"Stop the AIRA-installed systemd-oomd policy from killing agent sessions","status":"in-review","kind":"bug","severity":"P1","assignee":null,"milestone":null,"labels":[],"hold":false,"relations":[]}
---
WP-02 of docs/plans/2026-12-24-state-machine-architecture-plan.md (findings watchdog-killers/oomd-kills-agent-sessions, install-release/etc-policy-not-portable-status-lumped).

`sudo aira install` writes a systemd-oomd drop-in that sets ManagedOOMMemoryPressure=kill on user-<uid>.slice, with a 40% / 10 s threshold. Pressure is stall time, which per-job caps create by design, so oomd killed 15 cgroups, 9 of them whole agent sessions, with 25-43 GiB available.

Change: install stops writing the pressure policy, a root install retires the AIRA-written files of an earlier version, and --status reports the retired policy, the live systemd policy, delegation, sysctl and oomd settings separately. Spec: docs/superpowers/specs/2026-12-24-oomd-policy-removal-design.md.
