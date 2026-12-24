#!/usr/bin/env python3
"""Calibrate the risk measure: REAL slice anon (daemon journal) against the sum of anon peaks of the top-level jobs
running at the same instant (journal_vs_sweep.tsv written by s05_sweep.py)."""
import os, sys
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from common import *
rows = []
for i, line in enumerate(open(os.path.join(HERE, "journal_vs_sweep.tsv"))):
    if i == 0: continue
    a = [float(x) for x in line.split("\t")]; rows.append(a)
print("samples", len(rows))
print("%-22s %6s | real anon GiB p50 %6s %6s %6s | real/sum p50 %6s %6s | real - sum, GiB: p50 %6s %6s" % ("sum of peaks bin GiB", "n", "p90", "p99", "max", "p90", "max", "p99", "max"))
for lo, hi in ((0, 10), (10, 20), (20, 30), (30, 36), (36, 40), (40, 44), (44, 50), (50, 99)):
    s = [r for r in rows if lo <= r[1] < hi]
    if not s: continue
    real = sorted(r[0] for r in s); ratio = sorted(r[0] / r[1] for r in s if r[1] > 0.5); diff = sorted(r[0] - r[1] for r in s)
    print("%-22s %6d | %19.1f %6.1f %6.1f %6.1f | %12.2f %6.2f %6.2f | %17.1f %6.1f %6.1f" % ("%d-%d" % (lo, hi), len(s), pct(real, .5), pct(real, .9), pct(real, .99), real[-1],
          pct(ratio, .5) if ratio else 0, pct(ratio, .9) if ratio else 0, ratio[-1] if ratio else 0, pct(diff, .5), pct(diff, .99), diff[-1]))
hi = [r for r in rows if r[1] >= 36]
print("when the sum of peaks was >= 36 GiB (%d samples): real anon max %.1f, real/sum max %.2f" % (len(hi), max(r[0] for r in hi), max(r[0] / r[1] for r in hi)))
ex = sorted(r[0] - r[1] for r in rows)
print("real minus sum-of-recorded-peaks (positive = memory the run table does not account for: aitest workers, jobs with no row, kernel memory): p90 %.1f p99 %.1f p99.9 %.1f max %.1f GiB; share of samples > 0: %.1f%%" % (
    pct(ex, .9), pct(ex, .99), pct(ex, .999), ex[-1], 100.0 * sum(1 for x in ex if x > 0) / len(ex)))
