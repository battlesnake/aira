---
{"schema":1,"id":"AIRA-391","project":"aira","title":"Flaky: TestRestartMergeGateAitestPoolReanchorsAcrossRestart (internal/pylib)","status":"planned","kind":"bug","severity":"P3","assignee":null,"milestone":null,"labels":[],"hold":true,"relations":[]}
---
internal/pylib/restart_merge_gate_worker_e2e_test.go: TestRestartMergeGateAitestPoolReanchorsAcrossRestart was seen to fail intermittently during aira work around 2026-12-12 (reported from the harness session; not reproduced or root-caused when this was filed). First step: run it repeatedly under load and record the failing output.
