#!/usr/bin/env python3
"""Population profile: window, NULL rates, classes."""
import sys, os, collections, time
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from common import *
rows = load()
print("rows", len(rows))
ran = [r for r in rows if r["started_at_ms"] > 0]
print("ran", len(ran), "never-ran", len(rows) - len(ran))
f = lambda ms: time.strftime("%Y-%m-%d %H:%M", time.gmtime(ms / 1000))
print("min enqueued", f(min(r["enqueued_at_ms"] for r in rows)), "min ended", f(min(r["ended_at_ms"] for r in rows)),
      "max ended", f(max(r["ended_at_ms"] for r in rows)), "UTC")
ends = sorted(r["ended_at_ms"] for r in rows)
print("ended span days", (ends[-1] - ends[0]) / 86400e3)
early = [r for r in rows if r["enqueued_at_ms"] < ends[0]]
print("rows enqueued before the first retained end (long jobs straddling the retention cut):", len(early),
      "wall_h", round(sum(r["wall_ms"] for r in early) / 3.6e6, 1))
print("total wait_h %.1f wall_h %.1f (ran only: wait %.1f)" % (sum(r["wait_ms"] for r in rows) / 3.6e6,
      sum(r["wall_ms"] for r in rows) / 3.6e6, sum(r["wait_ms"] for r in ran) / 3.6e6))
print("\nNULL / zero rates among jobs that ran (n=%d):" % len(ran))
for c in ["anon_peak_bytes", "cgroup_peak_bytes", "cpu_user_us", "cpu_sys_us", "rusage_maxrss_bytes"]:
    print("  %-22s NULL %d" % (c, sum(1 for r in ran if r[c] is None)))
for c in ["booked_bytes", "cap_bytes", "cpu_reserved", "wall_ms", "wait_ms"]:
    print("  %-22s zero %d" % (c, sum(1 for r in ran if r[c] == 0)))
print("  booked<cap %d  booked==cap %d  booked>cap %d" % (sum(1 for r in ran if r["booked_bytes"] < r["cap_bytes"]),
      sum(1 for r in ran if r["booked_bytes"] == r["cap_bytes"]), sum(1 for r in ran if r["booked_bytes"] > r["cap_bytes"])))
print("  anon_peak > cap: %d ; anon_peak > cgroup_peak: %d ; cgroup_peak > cap*1.01: %d" % (
      sum(1 for r in ran if r["anon_peak_bytes"] and r["anon_peak_bytes"] > r["cap_bytes"]),
      sum(1 for r in ran if r["anon_peak_bytes"] and r["cgroup_peak_bytes"] and r["anon_peak_bytes"] > r["cgroup_peak_bytes"]),
      sum(1 for r in ran if r["cgroup_peak_bytes"] and r["cgroup_peak_bytes"] > r["cap_bytes"] * 1.01)))
def table(title, key, src=rows):
    agg = collections.defaultdict(lambda: [0, 0, 0, 0, 0])
    for r in src:
        a = agg[key(r)]
        a[0] += 1; a[1] += r["wait_ms"]; a[2] += r["wall_ms"]; a[3] += r["oom_killed"]; a[4] += (r["started_at_ms"] == 0)
    print("\n" + title)
    print("  %-34s %8s %9s %9s %6s %6s" % ("class", "n", "wait_h", "wall_h", "oom", "never"))
    for k, a in sorted(agg.items(), key=lambda kv: -kv[1][0]):
        print("  %-34s %8d %9.1f %9.1f %6d %6d" % (k, a[0], a[1] / 3.6e6, a[2] / 3.6e6, a[3], a[4]))
table("by reserve_basis class", lambda r: basis_class(r["reserve_basis"]))
table("by top-level vs nested", lambda r: "nested" if r["parent_scope_id"] else "top-level")
table("by owner class", lambda r: owner_class(r["owner"]))
table("by admit_outcome", lambda r: r["admit_outcome"])
table("by terminated_by", lambda r: r["terminated_by"])
table("by cpu_reserved", lambda r: "cpu=%d" % r["cpu_reserved"])
table("by day (UTC, of enqueue)", lambda r: time.strftime("%Y-%m-%d", time.gmtime(r["enqueued_at_ms"] / 1000)))
print("\ndistinct owners %d, distinct command_key %d, distinct repo %d" % (len({r["owner"] for r in rows}),
      len({r["command_key"] for r in rows}), len({r["repo"] for r in rows})))
print("booked-distinct cap values (top 12 caps, GiB: count):")
c = collections.Counter(round(r["cap_bytes"] / GiB, 3) for r in ran)
print("  ", ", ".join("%.3g:%d" % kv for kv in c.most_common(12)))
