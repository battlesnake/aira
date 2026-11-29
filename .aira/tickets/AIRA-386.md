---
{"schema":1,"id":"AIRA-386","project":"aira","title":"confine: CPU slot reality (--cpus N, cpu=0 I/O class, parallelism env shaping) and ci-shim cgroup CPU + subreaper --timeout","status":"done","kind":"feature","severity":"P2","assignee":null,"milestone":"v0.51","labels":["admission","confine"],"hold":false,"relations":[]}
---
Owner decision 2026-11-28: make CPU slot accounting reflect real CPU demand instead of booking cpu = 1 for every job (admit_linux.go:793), bound child build/test thread pools to reserved cores, and fix ci-shim container CPU over-admission and --timeout refusal on CI workers.

Scope (Slice 5 of confine unification, DESIGN FIRST, admission-class):
1. Add --cpus N (0..NumCPU) on aira confine / admitRequest.
2. Book cpu = 0 for explicit --cpus 0 and for auto-classified I/O-bound network waiters whose historical avg_cores = (cpu_user_us + cpu_sys_us) / wall_us < 0.10 over wall > 5s in confine_runs (e.g. codex exec relays, gh/curl waits), bounded only by connection slots.
3. Auto-size multi-core compute jobs without explicit --cpus from confine_runs history: clamp(round(p80_avg_cores), 1, NumCPU).
4. Parallelism env shaping (--no-cpu-env opt-out): when cpu >= 1, inject GOMAXPROCS=N, CARGO_BUILD_JOBS=N, RAYON_NUM_THREADS=N, CMAKE_BUILD_PARALLEL_LEVEL=N, and NUMEXPR_MAX_THREADS=N into the child environment ONLY for variables not already set by the caller.
5. ci-shim container CPU awareness (internal/daemon/shim.go:126): derive cpuCeiling from cgroup v2 cpu.max (quota / period) -> cgroup v1 cpu.cfs_quota_us -> sched_getaffinity -> runtime.NumCPU() so 4-vCPU CI containers on 64-core Batch hosts book 4 slots instead of 64.
6. ci-shim --timeout enforcement: use PR_SET_CHILD_SUBREAPER + process-group Setpgid + -pgid kill + subreaped child sweep (containment=advisory) instead of refusing --timeout with exit 69.
