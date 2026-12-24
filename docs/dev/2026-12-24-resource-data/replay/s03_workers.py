#!/usr/bin/env python3
"""Profile confine_peak_history, esp. kind=pytest-worker (aitest workers are NOT in confine_runs)."""
import csv, os, sys, collections, time
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from common import *
csv.field_size_limit(1 << 30)
kinds = collections.Counter(); nn = collections.defaultdict(collections.Counter)
basis = collections.Counter()
w = []
with open(os.path.join(HERE, "peak_history.tsv"), newline="") as f:
    r = csv.DictReader(f, delimiter="\t")
    for d in r:
        k = d["kind"]; kinds[k] += 1
        for c in ("peak_rss", "budget", "wall_ms", "wait_ms", "started_at_ms", "anon_peak", "cpu_us", "repo", "command_key"):
            if d[c] == "": nn[k][c] += 1
        if k == "pytest-worker":
            basis[d["budget_basis"][:40]] += 1
            w.append((d["at"], int(d["budget"] or 0), int(d["peak_rss"] or 0), int(d["anon_peak"] or 0), int(d["wall_ms"] or 0),
                      int(d["wait_ms"] or 0), int(d["started_at_ms"] or 0), int(d["oom"]), int(d["cpu_us"] or 0)))
print("kinds", dict(kinds))
for k in nn: print("empty-count", k, dict(nn[k]))
print("worker budget_basis", basis.most_common(8))
print("worker rows", len(w), "at range", min(x[0] for x in w), max(x[0] for x in w))
def dist(name, vals, scale=1.0, unit=""):
    vals = sorted(vals)
    if not vals:
        print("  %-28s n=0 (column never populated)" % name); return
    print("  %-28s n=%d p10=%.3g p50=%.3g p90=%.3g p99=%.3g max=%.3g %s" % (name, len(vals), pct(vals,.1)/scale, pct(vals,.5)/scale, pct(vals,.9)/scale, pct(vals,.99)/scale, vals[-1]/scale, unit))
dist("budget", [x[1] for x in w if x[1]], MiB, "MiB")
dist("peak_rss", [x[2] for x in w if x[2]], MiB, "MiB")
dist("anon_peak", [x[3] for x in w if x[3]], MiB, "MiB")
dist("wall", [x[4] for x in w if x[4]], 1000, "s")
dist("wait", [x[5] for x in w if x[5]], 1000, "s")
dist("peak/budget", [x[2] / x[1] for x in w if x[1] and x[2]])
dist("anon/budget", [x[3] / x[1] for x in w if x[1] and x[3]])
dist("peak/budget where both", [x[2] / x[1] for x in w if x[1] and x[2]])
print("  workers with peak<=25%% of budget: %.1f%%; <=50%%: %.1f%%" % (100.0 * sum(1 for x in w if x[1] and x[2] and x[2] <= 0.25 * x[1]) / max(1, sum(1 for x in w if x[1] and x[2])), 100.0 * sum(1 for x in w if x[1] and x[2] and x[2] <= 0.5 * x[1]) / max(1, sum(1 for x in w if x[1] and x[2]))))
print("  sum budget / sum peak (rows with both, unweighted by time): %.2f" % (sum(x[1] for x in w if x[1] and x[2]) / max(1, sum(x[2] for x in w if x[1] and x[2]))))
print("  sum budget / sum max(peak_rss,anon) all rows: budget %.1f GiB-rows, used %.1f GiB-rows" % (sum(x[1] for x in w) / GiB, sum(max(x[2], x[3]) for x in w) / GiB))
print("  worker oom rows", sum(x[7] for x in w))
tw = [x for x in w if x[4] and x[1]]
print("  rows with wall and budget", len(tw), "budget GiB-h %.1f  peak GiB-h %.1f  anon GiB-h %.1f wall_h %.1f wait_h %.1f oom %d" % (
    sum(x[1] * x[4] for x in tw) / GiB / 3.6e6, sum(x[2] * x[4] for x in tw) / GiB / 3.6e6, sum(x[3] * x[4] for x in tw) / GiB / 3.6e6,
    sum(x[4] for x in tw) / 3.6e6, sum(x[5] for x in tw) / 3.6e6, sum(x[7] for x in w)))
byday = collections.Counter(x[0][:10] for x in w)
print("  rows by day", sorted(byday.items()))
