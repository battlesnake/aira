---
{"schema":1,"id":"AIRA-406","project":"aira","title":"VRAM sampler: never launch nvidia-smi while sysmon has a reading under 5 min old, and back off 10 min after a failed or slow launch","status":"planned","kind":"bug","severity":"P2","assignee":null,"milestone":null,"labels":[],"hold":false,"relations":[]}
---
Owner request 2026-12-23. On WSL2 every nvidia-smi launch leaks about 17 allocations (6 KB) of Windows NVRM nonpaged pool (measured: 10 launches, +170, never freed), and nvidia-smi can block for minutes in uninterruptible dxgvmb_send_sync_msg (measured 280 s), which also blocks the sampler goroutine despite the 5 s context timeout.
