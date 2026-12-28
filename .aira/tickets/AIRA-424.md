---
{"schema":1,"id":"AIRA-424","project":"aira","title":"Override the distribution's systemd-oomd kill policy on user@.service","status":"planned","kind":"bug","severity":"P1","assignee":null,"milestone":null,"labels":[],"hold":false,"relations":[]}
---
Follow-up to AIRA-414 (owner approved 2026-12-27). Ubuntu's systemd-oomd package sets `ManagedOOMMemoryPressure=kill` on `user@.service`, which holds every agent session, so systemd-oomd can still kill a whole session on memory pressure.

Change: when systemd reports `kill` for the invoking user's `user@<uid>.service` and the setting comes from a file AIRA did not write, the root leg of `aira install` writes `/etc/systemd/system/user@.service.d/90-aira-no-oomd-kill.conf` with `ManagedOOMMemoryPressure=auto`. `--status` shows the override, the live value and the file that sets it. Spec: docs/superpowers/specs/2026-12-24-oomd-policy-removal-design.md, section "The distribution's policy".
