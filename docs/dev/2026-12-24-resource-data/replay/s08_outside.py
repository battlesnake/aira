#!/usr/bin/env python3
"""Room outside the slice, from the daemon's own ceiling log lines (about 1/min, 2026-12-16 15:08 -> 12-24 11:42 UTC).
outside(t) = MemTotal - MemAvailable(t) - sliceAnon(t): RAM that is neither reclaimable nor the slice's anonymous memory
(agent harnesses, services, kernel). Swapped-out pages are NOT in it (swap hides part of the outside demand)."""
import sys, os, time, collections
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from common import *
cs = []
for i, line in enumerate(open(os.path.join(HERE, "ceiling.tsv"))):
    if i == 0: continue
    a = line.split("\t")
    cs.append((float(a[0]), int(a[3]) / GiB, int(a[4]) / GiB, int(a[5]) / GiB, int(a[6]) / GiB, int(a[10]) / GiB))
wts = [min(cs[i + 1][0] - cs[i][0], 180.0) for i in range(len(cs) - 1)] + [60.0]
tot = sum(wts)
MT = cs[0][5]
print("MemTotal %.2f GiB; samples %d; sampled time %.1f h (gaps over 180 s are not counted)" % (MT, len(cs), tot / 3600))
out = [(MT - c[4] - c[3], w) for c, w in zip(cs, wts)]
sa = [(c[3], w) for c, w in zip(cs, wts)]
ma = [(c[4], w) for c, w in zip(cs, wts)]
used = [(MT - c[4], w) for c, w in zip(cs, wts)]
qs = [.01, .1, .25, .5, .75, .9, .95, .99, .999]
def show(name, pairs):
    ps = wpct(pairs, qs)
    print("  %-46s p1 %.1f p10 %.1f p25 %.1f p50 %.1f p75 %.1f p90 %.1f p95 %.1f p99 %.1f p99.9 %.1f max %.1f" % ((name,) + tuple(ps) + (max(v for v, w in pairs),)))
print("time-weighted distributions, GiB:")
show("outside the slice, non-reclaimable", out)
show("slice anonymous (real, live)", sa)
show("MemAvailable", ma)
show("total non-reclaimable (MemTotal - MemAvailable)", used)
# correlation
n = len(cs); mx = sum(o[0] for o in out) / n; my = sum(s[0] for s in sa) / n
cov = sum((o[0] - mx) * (s[0] - my) for o, s in zip(out, sa)) / n
vx = sum((o[0] - mx) ** 2 for o in out) / n; vy = sum((s[0] - my) ** 2 for s in sa) / n
print("correlation(outside, slice anon) = %.2f" % (cov / (vx * vy) ** .5))
# excluding the watchdog episode day
print("outside by day (UTC): p50 / p90 / max")
byd = collections.defaultdict(list)
for c, w in zip(cs, wts): byd[time.strftime("%m-%d", time.gmtime(c[0]))].append((MT - c[4] - c[3], w))
for d in sorted(byd):
    ps = wpct(byd[d], [.5, .9]); print("   %s  %.1f / %.1f / %.1f   (slice anon p50 %.1f p99 %.1f)" % (d, ps[0], ps[1], max(v for v, w in byd[d]),
        wpct([(c[3], w) for c, w in zip(cs, wts) if time.strftime("%m-%d", time.gmtime(c[0])) == d], [.5])[0],
        wpct([(c[3], w) for c, w in zip(cs, wts) if time.strftime("%m-%d", time.gmtime(c[0])) == d], [.99])[0]))
print("\nFor a VM whose MemTotal is M, share of time the same outside load leaves room for a slice of anonymous size L plus a 4 GiB kernel/free margin")
print("(M = 78.55 is today's 80 GB VM; 70.55 is inferred for memory=72GB, 62.55 for 64GB: MemTotal = setting - 1.45 GiB as measured today)")
print("  %-8s" % "L GiB" + "".join("%9s" % ("M=%.1f" % M) for M in (78.55, 70.55, 62.55)))
for L in (24, 28, 32, 36, 40, 44, 48, 50, 56):
    print("  %-8d" % L + "".join("%8.1f%%" % (100.0 * sum(w for v, w in out if v + L + 4 <= M) / tot) for M in (78.55, 70.55, 62.55)))
print("\nSame workload on a smaller VM: share of time MemAvailable would have been below a level (MemAvailable shifted down by the RAM removed; ignores extra swapping)")
for M in (78.55, 70.55, 62.55):
    d = MT - M
    print("  M=%.2f: <16 GiB %.2f%%  <8 GiB %.2f%%  <4 GiB %.2f%%  <0 %.2f%%   (p1 %.1f, min %.1f GiB)" % (M,
        100.0 * sum(w for v, w in ma if v - d < 16) / tot, 100.0 * sum(w for v, w in ma if v - d < 8) / tot,
        100.0 * sum(w for v, w in ma if v - d < 4) / tot, 100.0 * sum(w for v, w in ma if v - d < 0) / tot,
        wpct(ma, [.01])[0] - d, min(v for v, w in ma) - d))
print("\nPressure-term ceiling the current controller would publish = M - outside - freeMin(8 GiB), time-weighted GiB:")
for M in (78.55, 70.55):
    ps = wpct([(M - v - 8, w) for v, w in out], [.01, .1, .5, .9])
    print("  M=%.2f: p1 %.1f p10 %.1f p50 %.1f p90 %.1f" % (M, ps[0], ps[1], ps[2], ps[3]))
