---
{"schema":1,"id":"AIRA-406","project":"aira","title":"VRAM sampler: launch nvidia-smi only where sysmon has no state at all, and back off 10 min after a failed or slow launch","status":"planned","kind":"bug","severity":"P2","assignee":null,"milestone":null,"labels":[],"hold":false,"relations":[]}
---
Owner request 2026-12-23. On WSL2 every nvidia-smi launch leaks about 17 allocations (6 KB) of Windows NVRM nonpaged pool (measured: 10 launches, +170, never freed), and nvidia-smi can block for minutes in uninterruptible dxgvmb_send_sync_msg (measured 280 s), which also blocks the sampler goroutine despite the 5 s context timeout. Owner decision 2026-12-24: any sysmon state file, even a stale one, suppresses nvidia-smi, and GPU jobs are blocked without an up-to-date reading.
