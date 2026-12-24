#!/usr/bin/env python3
"""Small-job lane occupancy (from the daemon journal 'small-lane grant' lines, stdin) and waits by session tier."""
import sys, os, re, json, collections
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from common import *
rx = re.compile(r"small-lane grant seq=(\d+) reserve=(\d+) booking=(\d+) waited=(\d+) lane=(\d+)/(\d+) jobs=(\d+)")
occ = []; waited = []; jobs = []; res = []; bk = []
for line in sys.stdin:
    m = rx.search(line)
    if m:
        res.append(int(m.group(2)) / GiB); bk.append(int(m.group(3)) / GiB); waited.append(int(m.group(4)) / 1000.0)
        occ.append(int(m.group(5)) / GiB); jobs.append(int(m.group(7))); cap = int(m.group(6)) / GiB
o = sorted(occ); w = sorted(waited)
print("small-lane grants in journal (2026-12-16 15:08 -> 12-24 11:42 UTC): %d ; lane capacity %.0f GiB" % (len(occ), cap))
print("  lane occupancy AFTER the grant, GiB: p50 %.2f p90 %.2f p99 %.2f p99.9 %.2f max %.2f ; grants leaving the lane above 6 GiB: %d (%.2f%%), above 7 GiB: %d" % (
    pct(o, .5), pct(o, .9), pct(o, .99), pct(o, .999), o[-1], sum(1 for x in o if x > 6), 100.0 * sum(1 for x in o if x > 6) / len(o), sum(1 for x in o if x > 7)))
print("  small jobs in the lane at a grant: p50 %d p90 %d max %d" % (pct(sorted(jobs), .5), pct(sorted(jobs), .9), max(jobs)))
print("  wait of lane-granted jobs s: p50 %.1f p90 %.1f p99 %.0f max %.0f ; total %.1f h ; lane grants that had waited >= 60 s: %d (%.1f%%)" % (
    pct(w, .5), pct(w, .9), pct(w, .99), w[-1], sum(w) / 3600, sum(1 for x in w if x >= 60), 100.0 * sum(1 for x in w if x >= 60) / len(w)))
print("  booking/reserve of lane grants: p50 %.2f ; reserve GiB p50 %.2f p90 %.2f" % (pct(sorted(b / r for b, r in zip(bk, res)), .5), pct(sorted(res), .5), pct(sorted(res), .9)))
# tiers (current table only; tiers changed 22 times in the journal window, so this is indicative)
d = json.load(open(os.path.join(HERE, "confine_list_now.txt")))["data"]
tiers = {t["owner"]: t["tier"] for t in d.get("session_tiers", [])}
rows = load()
agg = collections.defaultdict(lambda: [0, 0.0, 0.0, []])
for r in rows:
    t = tiers.get(r["owner"], "medium(default)")
    a = agg[t]; a[0] += 1; a[1] += r["wait_ms"]; a[2] += r["wall_ms"]; a[3].append(r["wait_ms"])
print("\nwaits by CURRENT session tier of the job's owner (%d owners marked; all others are the default):" % len(tiers))
for t, a in sorted(agg.items()):
    ws = sorted(a[3])
    print("  %-16s jobs %6d wait_h %8.1f run_h %8.1f wait/run %.2f mean wait %.0f s p90 %.0f s p99 %.0f s" % (t, a[0], a[1] / 3.6e6, a[2] / 3.6e6, a[1] / max(1, a[2]), a[1] / a[0] / 1000, pct(ws, .9) / 1000, pct(ws, .99) / 1000))
# small jobs (booked <= 1 GiB) vs larger: wait, to see what the lane achieves
for name, sel in (("booked <= 1 GiB", lambda r: r["booked_bytes"] <= GiB), ("booked > 1 GiB", lambda r: r["booked_bytes"] > GiB)):
    src = [r for r in rows if sel(r)]; ws = sorted(r["wait_ms"] for r in src)
    print("  %-16s jobs %6d wait_h %8.1f mean wait %.0f s p50 %.1f p90 %.0f p99 %.0f s; by reason: %s" % (name, len(src), sum(ws) / 3.6e6, sum(ws) / len(ws) / 1000, pct(ws, .5) / 1000, pct(ws, .9) / 1000, pct(ws, .99) / 1000,
          ", ".join("%s %.0fh" % kv for kv in collections.Counter({k: v for k, v in [(rr, sum(x["wait_ms"] for x in src if x["wait_reason"] == rr) / 3.6e6) for rr in set(x["wait_reason"] for x in src)]}).most_common(5))))
