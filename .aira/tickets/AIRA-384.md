---
{"schema":1,"id":"AIRA-384","project":"aira","title":"confine: anon-aware RAM estimator, no-clean-cap-ratchet (AIRA-318), scope memory.high, repo-keyed signatures (AIRA-321), and aitest worker auto-sizing","status":"done","kind":"feature","severity":"P2","assignee":null,"milestone":"v0.50","labels":["admission","confine"],"hold":false,"relations":[]}
---
Live state.db evidence (2026-11-28, 725,529 rows in confine_peak_history): cgroup memory.peak counts reclaimable page cache, causing 1,996 clean at-cap runs to ratchet estimates +15%/run (AIRA-318) and inflating live booked_bytes (24.3 GiB) to ~3x actual anonymous RAM (8.3 GiB); generic invocations (./runall.sh, pytest) collide across repos (AIRA-321); 86.2% of the 399,073 signatures are singletons bloating state.db to 341 MB; and aitest unannotated pytest workers book static 1-4 GiB per worker when real worker RSS is often 80-250 MiB.

Scope (Slice 3 of confine unification, DESIGN FIRST):
1. Estimator physics (internal/daemon/peak_history.go, admit_linux.go): never grow an unpinned signature's estimate above cap_bytes on a clean (oom == 0) run (AIRA-318); size unpinned RAM estimates from 1.20 * max_anon_peak_bytes (with a modest page-cache working floor) using anon_peak_bytes from Slice 2.
2. Write memory.high = 0.85 * memory.max on confined scopes so the kernel reclaims clean file cache smoothly before hitting hard memory.max OOM.
3. Key confine_peak_history by (kind, repo, signature) (AIRA-321) and expire cold/singleton signatures older than 30 days in the background reaper so state.db stays compact and cold-cache queries never trip the 250ms admitHistoryTimeout.
4. Auto-size unannotated aitest pytest worker overhead per (repo, rootdir) from 1.25 * max_clean_worker_anon_peak (floor 256 MiB) instead of static 1-4 GiB env floors, retrying any single OOM'd worker once at max(2 * failed_cap, env_floor).
