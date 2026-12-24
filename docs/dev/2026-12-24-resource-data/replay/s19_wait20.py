#!/usr/bin/env python3
"""Histogram of recorded admission waits around 20 minutes (the aging-promotion period: admitAgeStep 10 min x 2)."""
import csv, os, sys
csv.field_size_limit(1 << 30)
HERE = os.path.dirname(os.path.abspath(__file__))
rd = csv.DictReader(open(os.path.join(HERE, "runs.tsv")), delimiter="\t")
wcol = [c for c in rd.fieldnames if c in ("wait_ms", "admit_wait_ms", "queue_wait_ms")]
if not wcol: sys.exit("no wait column: %s" % rd.fieldnames)
wcol = wcol[0]
bins = {}; tot = 0.0; band = 0.0; n = 0; nband = 0; band2 = 0.0; nband2 = 0
for r in rd:
    v = r[wcol]
    if not v: continue
    w = float(v) / 1000.0
    if w <= 0: continue
    n += 1; tot += w
    if 1100 <= w < 1400: bins[int(w // 10) * 10] = bins.get(int(w // 10) * 10, 0) + 1
    if 1200 <= w < 1340: band += w; nband += 1
    if 600 <= w < 640: band2 += w; nband2 += 1
print("wait column", wcol, "; jobs with wait > 0:", n, "; total wait %.1f h" % (tot / 3600))
print("waits per 10 s bin, 1100-1400 s:")
for b in sorted(bins): print("  [%d,%d) s: %d" % (b, b + 10, bins[b]))
print("waits in [1200,1340) s: %d jobs, %.1f wait-hours (%.1f%% of all wait)" % (nband, band / 3600, 100 * band / tot))
print("waits in [600,640) s: %d jobs, %.1f wait-hours" % (nband2, band2 / 3600))
