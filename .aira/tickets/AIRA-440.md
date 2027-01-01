---
{"schema":1,"id":"AIRA-440","project":"aira","title":"aira git push has a 120 s default limit, but a pre-push hook that runs aira confine can queue for longer","status":"planned","kind":"bug","severity":"P3","assignee":null,"milestone":null,"labels":[],"hold":true,"relations":[]}
---
aira git push runs the repository's pre-push hook under git.op_timeout_seconds (default 120 s). In this repository the hook execs 'aira confine ... make ci' (.githooks/common.sh:102), which waits for admission and then runs for minutes, so the push can be cut off before the hook ends. Found by reading the code in AIRA-439; not reproduced.
