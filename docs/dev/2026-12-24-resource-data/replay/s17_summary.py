#!/usr/bin/env python3
"""Compact pivot of s12_policies.tsv: wait hours (open / closed loop) and risk per policy and slice limit."""
import csv, os, collections
HERE = os.path.dirname(os.path.abspath(__file__))
rows = list(csv.DictReader(open(os.path.join(HERE, "s12_policies.tsv")), delimiter="\t"))
Ls = sorted({int(r["L"]) for r in rows})
pol = []
for r in rows:
    if r["policy"] not in pol: pol.append(r["policy"])
d = {(r["loop"], r["policy"], int(r["L"])): r for r in rows}
def cell(loop, p, L, key, fmt="%.0f"):
    r = d.get((loop, p, L))
    if r is None: return "-"
    if r["diverged"] == "1": return "div"
    return fmt % float(r[key])
print("TOTAL WAIT HOURS over the 13-day replay, open loop / closed loop  (recorded: 2651 h; 'div' = queue grows without bound)")
print("%-34s" % "policy" + "".join("%16s" % ("L=%d" % L) for L in Ls))
for p in pol:
    print("%-34s" % p + "".join("%16s" % (cell("open", p, L, "wait_h") + " / " + cell("closed", p, L, "wait_h")) for L in Ls))
print("\nMEAN WAIT OF SHORT JOBS (<60 s wall), seconds, open / closed  (recorded: 57 s)")
for p in pol:
    print("%-34s" % p + "".join("%16s" % (cell("open", p, L, "short_mean_s") + " / " + cell("closed", p, L, "short_mean_s")) for L in Ls))
print("\np99 WAIT, seconds, open / closed  (recorded: 1438 s)")
for p in pol:
    print("%-34s" % p + "".join("%16s" % (cell("open", p, L, "p99_s") + " / " + cell("closed", p, L, "p99_s")) for L in Ls))
print("\nRISK, closed loop: p99.9 / max of the sum of anon peaks running together, GiB")
for p in pol:
    print("%-34s" % p + "".join("%16s" % (cell("closed", p, L, "pk_p999", "%.1f") + " / " + cell("closed", p, L, "pk_max", "%.1f")) for L in Ls))
print("\nRISK, closed loop: hours the sum of anon peaks exceeds L / admissions made that leave it above L")
for p in pol:
    print("%-34s" % p + "".join("%16s" % (cell("closed", p, L, "hours_over_L", "%.1f") + " / " + cell("closed", p, L, "admits_over_L", "%.0f")) for L in Ls))
print("\nCPU, closed loop: p99 of summed cores used / % of time above 16 cores")
for p in pol:
    print("%-34s" % p + "".join("%16s" % (cell("closed", p, L, "cores_p99", "%.1f") + " / " + cell("closed", p, L, "cores_over16_pct", "%.2f")) for L in Ls))
