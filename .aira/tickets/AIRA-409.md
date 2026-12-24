---
{"schema":1,"id":"AIRA-409","project":"aira","title":"Flaky under load: TestAIRA386ShimConfineWallTimeoutFiringEscalationAndCleanRun needs a 10 ms timer to beat a 50 ms sleep","status":"planned","kind":"bug","severity":"P3","assignee":null,"milestone":null,"labels":[],"hold":true,"relations":[]}
---
aira386_env_shim_timeout_linux_test.go:470. The race case expects the 10 ms --timeout to fire before /bin/sleep 0.05 ends, which a loaded machine does not guarantee. It failed one full make ci run on 2026-12-24 at load average about 79 on 16 cores (AIRA-406 branch, which does not touch the runner), then passed 15 of 15 on both that branch and master.
