#!/usr/bin/env python3
"""How fast does REAL slice anonymous memory rise? (daemon journal samples, about 1/min). The safety band of a rule
that admits on measured memory has to cover the rise that can follow an admission decision."""
import os, sys, bisect
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from common import *
cs = []
for i, line in enumerate(open(os.path.join(HERE, "ceiling.tsv"))):
    if i == 0: continue
    a = line.split("\t"); cs.append((float(a[0]), int(a[5]) / GiB, int(a[6]) / GiB, int(a[10]) / GiB))
ts = [c[0] for c in cs]
print("samples %d; median spacing %.0f s" % (len(cs), sorted(ts[i + 1] - ts[i] for i in range(len(ts) - 1))[len(ts) // 2]))
print("%-34s %8s %8s %8s %8s %8s" % ("rise of real slice anon within", "p90", "p99", "p99.9", "max", "GiB"))
for win in (90, 180, 300, 600, 900):
    rises = []
    for i, c in enumerate(cs):
        j = bisect.bisect_right(ts, c[0] + win)
        if j <= i + 1: continue
        if ts[j - 1] - c[0] < win * 0.5: continue
        rises.append(max(x[1] for x in cs[i + 1:j]) - c[1])
    r = sorted(rises)
    print("%-34s %8.1f %8.1f %8.1f %8.1f" % ("%d s (n=%d)" % (win, len(r)), pct(r, .9), pct(r, .99), pct(r, .999), r[-1]))
print("same, only from samples where slice anon was already >= 20 GiB:")
for win in (180, 300, 600):
    rises = []
    for i, c in enumerate(cs):
        if c[1] < 20: continue
        j = bisect.bisect_right(ts, c[0] + win)
        if j <= i + 1 or ts[j - 1] - c[0] < win * 0.5: continue
        rises.append(max(x[1] for x in cs[i + 1:j]) - c[1])
    r = sorted(rises)
    print("%-34s %8.1f %8.1f %8.1f %8.1f" % ("%d s (n=%d)" % (win, len(r)), pct(r, .9), pct(r, .99), pct(r, .999), r[-1]))
print("fall of MemAvailable within (machine-level analogue; includes outside-the-slice growth):")
for win in (180, 300, 600):
    falls = []
    for i, c in enumerate(cs):
        j = bisect.bisect_right(ts, c[0] + win)
        if j <= i + 1 or ts[j - 1] - c[0] < win * 0.5: continue
        falls.append(c[2] - min(x[2] for x in cs[i + 1:j]))
    r = sorted(falls)
    print("%-34s %8.1f %8.1f %8.1f %8.1f" % ("%d s (n=%d)" % (win, len(r)), pct(r, .9), pct(r, .99), pct(r, .999), r[-1]))
print("rise of OUTSIDE-the-slice non-reclaimable memory within:")
for win in (300, 600, 3600):
    rr = []
    for i, c in enumerate(cs):
        j = bisect.bisect_right(ts, c[0] + win)
        if j <= i + 1 or ts[j - 1] - c[0] < win * 0.5: continue
        o0 = c[3] - c[2] - c[1]
        rr.append(max(x[3] - x[2] - x[1] for x in cs[i + 1:j]) - o0)
    r = sorted(rr)
    print("%-34s %8.1f %8.1f %8.1f %8.1f" % ("%d s (n=%d)" % (win, len(r)), pct(r, .9), pct(r, .99), pct(r, .999), r[-1]))
