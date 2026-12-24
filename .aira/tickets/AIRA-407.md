---
{"schema":1,"id":"AIRA-407","project":"aira","title":"Flaky under load: TestWatchMinimumDurationAndCoincidentShutdownPriority returns a normal response instead of EOF","status":"planned","kind":"bug","severity":"P3","assignee":null,"milestone":null,"labels":[],"hold":true,"relations":[]}
---
watch_test.go:372, 'iteration N returned normal response'. Measured 2026-12-23 at load average about 88 on 16 cores: 5 of 50 runs failed on origin/master 26c391b3, 2 of 50 on the AIRA-406 branch, which does not touch watch code. It also failed one of four full 'make ci' runs of that branch. Cause not established: decide whether the test's 50 ms poll interval is too short under load, or watch can return without checking for shutdown.
