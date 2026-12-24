#!/usr/bin/env python3
"""Q2/Q5: event sweep over start/end of top-level jobs. Time-weighted distributions of concurrency and sums.
Sum of anon peaks is an UPPER BOUND on simultaneous anonymous use (each job is held at its lifetime peak for its
whole run; peaks need not coincide). Also compares against the true slice anon from the daemon journal (ceiling.tsv)."""
import sys, os, bisect, time
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from common import *
rows = [r for r in load() if r["started_at_ms"] > 0 and not r["parent_scope_id"]]
W0 = min(r["ended_at_ms"] for r in rows); W1 = max(r["ended_at_ms"] for r in rows)
print("window %s -> %s UTC = %.2f days; top-level jobs %d" % (time.strftime("%Y-%m-%d %H:%M", time.gmtime(W0/1000)),
      time.strftime("%Y-%m-%d %H:%M", time.gmtime(W1/1000)), (W1 - W0) / 86400e3, len(rows)))
METRICS = ["jobs", "cap", "booked", "anon", "cgroup", "cpu_res", "cores"]
def vec(r):
    cu = (r["cpu_user_us"] or 0) + (r["cpu_sys_us"] or 0)
    cores = cu / 1000.0 / r["wall_ms"] if r["wall_ms"] > 0 else 0.0
    return (1, r["cap_bytes"] / GiB, r["booked_bytes"] / GiB, r["anon_peak_bytes"] / GiB,
            (r["cgroup_peak_bytes"] or r["anon_peak_bytes"]) / GiB, r["cpu_reserved"], cores)
def sweep(src, label, a=W0, b=W1):
    ev = []
    for r in src:
        v = vec(r)
        s = max(r["started_at_ms"], a); e = min(r["ended_at_ms"], b)
        if e <= s: continue
        ev.append((s, 1, v)); ev.append((e, -1, v))
    ev.sort(key=lambda x: (x[0], x[1]))
    cur = [0.0] * len(METRICS); t = a
    samples = [[] for _ in METRICS]
    for ts, sg, v in ev:
        dt = ts - t
        if dt > 0:
            for i in range(len(METRICS)): samples[i].append((round(cur[i], 4), dt))
            t = ts
        for i in range(len(METRICS)): cur[i] += sg * v[i]
    if b > t:
        for i in range(len(METRICS)): samples[i].append((round(cur[i], 4), b - t))
    tot = float(b - a)
    print("\n== %s  (time-weighted over %.2f days)" % (label, tot / 86400e3))
    print("  %-8s %8s %8s %8s %8s %8s %8s %8s" % ("metric", "mean", "p50", "p90", "p99", "p99.9", "max", "unit"))
    for i, m in enumerate(METRICS):
        ps = wpct(samples[i], [.5, .9, .99, .999])
        mean = sum(v * w for v, w in samples[i]) / tot
        mx = max(v for v, w in samples[i])
        print("  %-8s %8.2f %8.2f %8.2f %8.2f %8.2f %8.2f %8s" % (m, mean, ps[0], ps[1], ps[2], ps[3], mx, "GiB" if m in ("cap","booked","anon","cgroup") else ""))
    for name, i in (("sum anon peaks", 3), ("sum cgroup peaks", 4), ("sum booked", 2), ("sum caps", 1)):
        out = []
        for th in (30, 40, 44, 48, 50, 56, 64):
            h = sum(w for v, w in samples[i] if v > th) / 3.6e6
            out.append("%d:%.2fh(%.3f%%)" % (th, h, 100.0 * h * 3.6e6 / tot))
        print("  time with %-16s > GiB  %s" % (name, " ".join(out)))
    out = []
    for th in (8, 12, 16, 24, 32):
        h = sum(w for v, w in samples[6] if v > th) / 3.6e6
        out.append("%d:%.1fh(%.2f%%)" % (th, h, 100.0 * h * 3.6e6 / tot))
    print("  time with cores actually used >        %s" % " ".join(out))
    out = []
    for th in (16, 24, 30, 31):
        h = sum(w for v, w in samples[5] if v > th) / 3.6e6
        out.append("%d:%.1fh(%.2f%%)" % (th, h, 100.0 * h * 3.6e6 / tot))
    print("  time with cpu slots reserved >         %s" % " ".join(out))
    return samples
sweep(rows, "all top-level jobs")
sweep([r for r in rows if r["wall_ms"] < 24 * 3600e3], "top-level, excluding jobs that ran >= 24 h")
day = 86400e3
print("\n== per day (UTC): max / p99 of sum anon peaks, sum booked, sum caps, jobs")
d = (W0 // int(day)) * int(day)
while d < W1:
    a = max(d, W0); b = min(d + day, W1)
    ev = []
    for r in rows:
        s = max(r["started_at_ms"], a); e = min(r["ended_at_ms"], b)
        if e > s:
            v = vec(r); ev.append((s, 1, v)); ev.append((e, -1, v))
    ev.sort(key=lambda x: (x[0], x[1]))
    cur = [0.0] * 7; t = a; sm = [[] for _ in range(7)]
    for ts, sg, v in ev:
        if ts > t:
            for i in range(7): sm[i].append((cur[i], ts - t))
            t = ts
        for i in range(7): cur[i] += sg * v[i]
    if not sm[0]:
        d += day; continue
    f = lambda i: (wpct(sm[i], [.5, .99])[0], wpct(sm[i], [.5, .99])[1], max(v for v, w in sm[i]))
    print("  %s jobs p50/p99/max %3d/%3d/%3d | anon %5.1f/%5.1f/%5.1f | booked %5.1f/%5.1f/%5.1f | caps %5.1f/%5.1f/%5.1f | cores %4.1f/%4.1f/%4.1f" % (
        (time.strftime("%m-%d", time.gmtime(d / 1000)),) + f(0) + f(3) + f(2) + f(1) + f(6)))
    d += day
# compare with real slice anon from journal
cs = []
for i, line in enumerate(open(os.path.join(HERE, "ceiling.tsv"))):
    if i == 0: continue
    a = line.split("\t"); cs.append((float(a[0]) * 1000, int(a[5]) / GiB, int(a[6]) / GiB, int(a[3]) / GiB, int(a[4]) / GiB, int(a[10] or 0) / GiB))
ev = []
for r in rows:
    v = r["anon_peak_bytes"] / GiB
    ev.append((r["started_at_ms"], v)); ev.append((r["ended_at_ms"], -v))
ev.sort()
ts = [e[0] for e in ev]; acc = []; c = 0.0
for e in ev:
    c += e[1]; acc.append(c)
ratios = []; real = []; sums = []; outside = []; memav = []
for t, sa, ma, eff, conf, mt in cs:
    if t < W0 or t > W1: continue
    j = bisect.bisect_right(ts, t) - 1
    s = acc[j] if j >= 0 else 0.0
    real.append(sa); sums.append(s); memav.append(ma); outside.append(mt - ma - sa)
    if s > 1.0: ratios.append(sa / s)
def qq(v, qs=(.01, .1, .5, .9, .99, .999)):
    v = sorted(v); return " ".join("%.2f" % pct(v, x) for x in qs) + " max=%.2f min=%.2f" % (v[-1], v[0])
print("\n== journal samples (about 1/min, %d samples, 2026-12-16 15:08 -> 12-24 11:42 UTC) vs sweep at the same instants" % len(real))
print("  REAL slice anon GiB (memory.current - reclaimable)  p1 p10 p50 p90 p99 p99.9: " + qq(real))
print("  sum of anon peaks of running top-level jobs GiB     p1 p10 p50 p90 p99 p99.9: " + qq(sums))
print("  ratio real / sum-of-peaks (where sum>1GiB)          p1 p10 p50 p90 p99 p99.9: " + qq(ratios))
print("  MemAvailable GiB                                    p1 p10 p50 p90 p99 p99.9: " + qq(memav))
print("  outside-slice non-reclaimable = MemTotal - MemAvailable - sliceAnon, GiB: " + qq(outside))
for th in (30, 36, 40, 44, 48, 50):
    print("  samples with REAL slice anon > %d GiB: %d of %d (%.2f%%)" % (th, sum(1 for x in real if x > th), len(real), 100.0 * sum(1 for x in real if x > th) / len(real)))
n = len(real)
print("  mean real %.2f, mean sum-of-peaks %.2f, mean(real)/mean(sum) %.3f" % (sum(real) / n, sum(sums) / n, sum(real) / sum(sums)))
with open(os.path.join(HERE, "journal_vs_sweep.tsv"), "w") as f:
    f.write("real_slice_anon_gib\tsum_anon_peaks_gib\tmem_available_gib\toutside_nonreclaimable_gib\n")
    for a, b, c2, d2 in zip(real, sums, memav, outside): f.write("%.3f\t%.3f\t%.3f\t%.3f\n" % (a, b, c2, d2))
