#!/usr/bin/env python3
"""Q1 reservation accuracy: peak/cap, peak/booked, byte-hours, per-command predictability."""
import sys, os, collections
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from common import *
rows = [r for r in load() if r["started_at_ms"] > 0]
def q(vals, qs=(.1, .25, .5, .75, .9, .95, .99)):
    v = sorted(vals)
    return " ".join("%.3f" % pct(v, x) for x in qs) + " max=%.3f" % v[-1] if v else "n/a"
def block(title, src):
    n = len(src)
    if not n: return
    wall = sum(r["wall_ms"] for r in src) / 3.6e6
    cap_h = sum(r["cap_bytes"] * r["wall_ms"] for r in src) / GiB / 3.6e6
    bk_h = sum(r["booked_bytes"] * r["wall_ms"] for r in src) / GiB / 3.6e6
    an_h = sum(r["anon_peak_bytes"] * r["wall_ms"] for r in src) / GiB / 3.6e6
    cg_h = sum((r["cgroup_peak_bytes"] or r["anon_peak_bytes"]) * r["wall_ms"] for r in src) / GiB / 3.6e6
    print("%-30s n=%6d wall_h=%8.1f | GiB-h cap=%9.1f booked=%9.1f anonpeak=%8.1f cgpeak=%8.1f | anon/cap=%.3f anon/booked=%.3f" % (
        title[:30], n, wall, cap_h, bk_h, an_h, cg_h, an_h / cap_h if cap_h else 0, an_h / bk_h if bk_h else 0))
    print("    per-job anon/cap    p10 p25 p50 p75 p90 p95 p99: " + q([r["anon_peak_bytes"] / r["cap_bytes"] for r in src]))
    print("    per-job anon/booked p10 p25 p50 p75 p90 p95 p99: " + q([r["anon_peak_bytes"] / r["booked_bytes"] for r in src]))
    over = sum(1 for r in src if r["anon_peak_bytes"] > r["booked_bytes"])
    print("    jobs with anon_peak > booked: %d (%.2f%%); anon<=25%% of cap: %.1f%%; anon<=50%% of cap: %.1f%%" % (
        over, 100.0 * over / n, 100.0 * sum(1 for r in src if r["anon_peak_bytes"] <= 0.25 * r["cap_bytes"]) / n,
        100.0 * sum(1 for r in src if r["anon_peak_bytes"] <= 0.5 * r["cap_bytes"]) / n))
print("== byte-hours are integral over RUNNING time of each job's cap / booked-at-grant / anon peak (peak held flat = upper bound on use)")
block("ALL (ran)", rows)
top = [r for r in rows if not r["parent_scope_id"]]
block("top-level", top)
block("nested", [r for r in rows if r["parent_scope_id"]])
print("\n== by reserve_basis class (top-level)")
by = collections.defaultdict(list)
for r in top: by[basis_class(r["reserve_basis"])].append(r)
for k in sorted(by, key=lambda k: -len(by[k])): block(k, by[k])
print("\n== excluding the 19 jobs enqueued before the retention cut (long-running services)")
ends0 = min(r["ended_at_ms"] for r in rows)
block("top-level, in-window", [r for r in top if r["enqueued_at_ms"] >= ends0])
block("top-level, wall<1h", [r for r in top if r["wall_ms"] < 3600e3])
block("top-level, wall>=1h", [r for r in top if r["wall_ms"] >= 3600e3])
print("\n== 15 command_keys with most reserved (cap) GiB-hours, top-level")
bc = collections.defaultdict(list)
for r in top: bc[r["command_key"]].append(r)
order = sorted(bc, key=lambda k: -sum(r["cap_bytes"] * r["wall_ms"] for r in bc[k]))
tot_cap = sum(r["cap_bytes"] * r["wall_ms"] for r in top)
cum = 0
for k in order[:15]:
    cum += sum(r["cap_bytes"] * r["wall_ms"] for r in bc[k])
    pin = sum(1 for r in bc[k] if r["reserve_basis"].startswith("pinned")) / len(bc[k])
    block("%s [pin %.0f%%]" % (k, 100 * pin), bc[k])
print("top-15 share of cap GiB-hours: %.1f%%" % (100.0 * cum / tot_cap))
print("\n== cap size classes (top-level)")
def capc(r):
    c = r["cap_bytes"] / GiB
    return "a:<=0.5G" if c <= 0.5 else "b:<=1G" if c <= 1 else "c:<=2G" if c <= 2 else "d:<=4G" if c <= 4 else "e:<=8G" if c <= 8 else "f:<=16G" if c <= 16 else "g:>16G"
bs = collections.defaultdict(list)
for r in top: bs[capc(r)].append(r)
for k in sorted(bs): block(k, bs[k])
print("\n== predictability from own history (top-level, key = repo|command_key, chronological by start; clean=non-OOM prior runs)")
hist = collections.defaultdict(list)
rel95 = []; relmax = []; n5 = 0; under95 = under95m = undermax = undermaxm = 0; keys5 = set()
rel_last = []
abs_excess_max = []
for r in sorted(top, key=lambda r: r["started_at_ms"]):
    k = r["repo"] + "|" + r["command_key"]
    h = hist[k]
    if len(h) >= 5:
        hs = sorted(h)
        p95 = pct(hs, .95); mx = hs[-1]
        a = r["anon_peak_bytes"]
        rel95.append(a / p95); relmax.append(a / mx); rel_last.append(a / h[-1]); n5 += 1; keys5.add(k)
        if a > p95: under95 += 1
        if a > 1.25 * p95: under95m += 1
        if a > mx: undermax += 1
        if a > 1.25 * mx: undermaxm += 1
        if a > mx: abs_excess_max.append((a - mx) / MiB)
    h.append(r["anon_peak_bytes"])
print("runs with >=5 prior runs of the same repo|command_key: %d (%.1f%% of top-level), over %d keys" % (n5, 100.0 * n5 / len(top), len(keys5)))
print("  peak / p95(prior)  p10 p25 p50 p75 p90 p95 p99: " + q(rel95))
print("  peak / max(prior)  p10 p25 p50 p75 p90 p95 p99: " + q(relmax))
print("  peak / last(prior) p10 p25 p50 p75 p90 p95 p99: " + q(rel_last))
print("  exceed p95(prior): %.2f%%; exceed 1.25*p95: %.2f%%; exceed max(prior): %.2f%%; exceed 1.25*max: %.2f%%" % (
    100.0 * under95 / n5, 100.0 * under95m / n5, 100.0 * undermax / n5, 100.0 * undermaxm / n5))
ae = sorted(abs_excess_max)
print("  when max(prior) is exceeded, excess MiB p50 %.0f p90 %.0f p99 %.0f max %.0f" % (pct(ae, .5), pct(ae, .9), pct(ae, .99), ae[-1]))
print("  runs with 0 prior runs of key: %d (%.1f%%); 1-4 prior: %d" % (
    sum(1 for k, h in hist.items()), 100.0 * len(hist) / len(top), sum(min(len(h), 5) - 1 for h in hist.values() if len(h) > 1)))
cold = collections.defaultdict(int)
first = []
seen = set()
for r in sorted(top, key=lambda r: r["started_at_ms"]):
    k = r["repo"] + "|" + r["command_key"]
    if k not in seen:
        seen.add(k); first.append(r["anon_peak_bytes"] / MiB)
first.sort()
print("  first-seen runs' anon peak MiB: p50 %.0f p75 %.0f p90 %.0f p95 %.0f p99 %.0f max %.0f" % tuple([pct(first, x) for x in (.5, .75, .9, .95, .99)] + [first[-1]]))
allp = sorted(r["anon_peak_bytes"] / MiB for r in top)
print("  all top-level runs' anon peak MiB: p50 %.0f p75 %.0f p90 %.0f p95 %.0f p99 %.0f p99.9 %.0f max %.0f" % tuple([pct(allp, x) for x in (.5, .75, .9, .95, .99, .999)] + [allp[-1]]))
