#!/usr/bin/env python3
"""Q5 CPU: cores actually used per job (cpu seconds / wall seconds) against cpu_reserved (admission slots; ceiling 32 = 2 x 16 cores)."""
import sys, os, collections
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from common import *
rows = [r for r in load() if r["started_at_ms"] > 0 and not r["parent_scope_id"] and r["cpu_user_us"] is not None]
H = 3.6e6
def cores(r): return (r["cpu_user_us"] + r["cpu_sys_us"]) / 1000.0 / r["wall_ms"]
print("jobs with cpu data:", len(rows))
tot_core_h = sum((r["cpu_user_us"] + r["cpu_sys_us"]) for r in rows) / 3.6e9
tot_slot_h = sum(r["cpu_reserved"] * r["wall_ms"] for r in rows) / H
tot_wall_h = sum(r["wall_ms"] for r in rows) / H
print("core-hours used %.0f ; slot-hours reserved (at grant) %.0f ; run-hours %.0f ; cores used per reserved slot %.2f ; cores used per running job %.2f" % (
    tot_core_h, tot_slot_h, tot_wall_h, tot_core_h / tot_slot_h, tot_core_h / tot_wall_h))
print("window is 13.02 days = 312.6 h -> mean %.2f cores busy from recorded top-level jobs (16 logical cores)" % (tot_core_h / 312.6))
print("\nper-job cores used, by reserved slots:")
print("  %-8s %7s %9s %9s | cores p10 %6s %6s %6s %6s %6s | %s" % ("reserved", "n", "run_h", "core_h", "p50", "p90", "p99", "max", "", "share using > reserved+0.5 ; share using < 0.25 core"))
by = collections.defaultdict(list)
for r in rows: by[min(r["cpu_reserved"], 5)].append(r)
for k in sorted(by):
    c = sorted(cores(r) for r in by[k]); n = len(c)
    print("  %-8s %7d %9.1f %9.1f | %9.2f %6.2f %6.2f %6.2f %6.2f %6s | %.1f%% ; %.1f%%" % (("%d%s" % (k, "+" if k == 5 else "")), n, sum(r["wall_ms"] for r in by[k]) / H,
          sum((r["cpu_user_us"] + r["cpu_sys_us"]) for r in by[k]) / 3.6e9, pct(c, .1), pct(c, .5), pct(c, .9), pct(c, .99), c[-1], "",
          100.0 * sum(1 for x in c if x > k + 0.5) / n, 100.0 * sum(1 for x in c if x < 0.25) / n))
print("\ntime-weighted (by run time) share of slot-hours held by jobs whose lifetime average use is:")
for lo, hi in ((0, .05), (.05, .25), (.25, .75), (.75, 1.5), (1.5, 4), (4, 99)):
    sh = sum(r["cpu_reserved"] * r["wall_ms"] for r in rows if lo <= cores(r) < hi) / H
    ch = sum((r["cpu_user_us"] + r["cpu_sys_us"]) for r in rows if lo <= cores(r) < hi) / 3.6e9
    print("  %4.2f-%-5.2f cores: %7.0f slot-h (%.1f%%), %7.0f core-h (%.1f%%), jobs %d" % (lo, hi, sh, 100.0 * sh / tot_slot_h, ch, 100.0 * ch / tot_core_h, sum(1 for r in rows if lo <= cores(r) < hi)))
print("\nlong jobs (>= 1 h) hold %.0f of %.0f slot-hours; their mean use %.2f cores per slot" % (
    sum(r["cpu_reserved"] * r["wall_ms"] for r in rows if r["wall_ms"] >= 3600e3) / H, tot_slot_h,
    sum((r["cpu_user_us"] + r["cpu_sys_us"]) for r in rows if r["wall_ms"] >= 3600e3) / 3.6e9 / max(1e-9, sum(r["cpu_reserved"] * r["wall_ms"] for r in rows if r["wall_ms"] >= 3600e3) / H)))
kc = collections.defaultdict(lambda: [0.0, 0.0, 0])
for r in rows:
    a = kc[r["command_key"]]; a[0] += (r["cpu_user_us"] + r["cpu_sys_us"]) / 3.6e9; a[1] += r["cpu_reserved"] * r["wall_ms"] / H; a[2] += 1
print("\ntop command_keys by core-hours: " + "; ".join("%s %.0f core-h / %.0f slot-h (n=%d)" % (k, v[0], v[1], v[2]) for k, v in sorted(kc.items(), key=lambda kv: -kv[1][0])[:10]))
