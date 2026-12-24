#!/usr/bin/env python3
"""Pivot of s13_vm.tsv (journal window, 7.86 days, real outside load; recorded wait 1992.7 h)."""
import csv, os
HERE = os.path.dirname(os.path.abspath(__file__))
rows = list(csv.DictReader(open(os.path.join(HERE, "s13_vm.tsv")), delimiter="\t"))
Ls = sorted({int(r["L"]) for r in rows}); Ms = sorted({r["M"] for r in rows}, reverse=True)
pol = []
for r in rows:
    if r["policy"] not in pol: pol.append(r["policy"])
d = {(r["M"], r["loop"], r["policy"], int(r["L"])): r for r in rows}
def c(M, loop, p, L, k, f="%.0f"):
    r = d.get((M, loop, p, L)); return f % float(r[k]) if r else "-"
for M in Ms:
    print("==== VM MemTotal %s GiB (%s)" % (M, "today's 80 GB VM" if M.startswith("78") else "inferred for memory=72GB"))
    print("WAIT HOURS in 7.86 days, open / closed loop")
    print("%-40s" % "policy" + "".join("%14s" % ("L=%d" % L) for L in Ls))
    for p in pol: print("%-40s" % p + "".join("%14s" % (c(M, "open", p, L, "wait_h") + " / " + c(M, "closed", p, L, "wait_h")) for L in Ls))
    print("MEAN WAIT OF SHORT JOBS s, open / closed")
    for p in pol: print("%-40s" % p + "".join("%14s" % (c(M, "open", p, L, "short_mean_s", "%.1f") + " / " + c(M, "closed", p, L, "short_mean_s", "%.1f")) for L in Ls))
    print("SLICE RISK (closed): hours sum-of-peaks > L  |  p99.9 / max of sum of peaks GiB")
    for p in pol: print("%-40s" % p + "".join("%20s" % (c(M, "closed", p, L, "hours_over_L", "%.1f") + " | " + c(M, "closed", p, L, "pk_p999", "%.0f") + "/" + c(M, "closed", p, L, "pk_max", "%.0f")) for L in Ls))
    print("MACHINE RISK (closed), k=0.66 (measured mean real/peaks): hours modelled MemAvailable < 8 GiB / < 4 GiB ; minimum GiB")
    for p in pol: print("%-40s" % p + "".join("%20s" % (c(M, "closed", p, L, "avail66_lt8_h", "%.2f") + "/" + c(M, "closed", p, L, "avail66_lt4_h", "%.2f") + " ; " + c(M, "closed", p, L, "avail66_min", "%.1f")) for L in Ls))
    print("MACHINE RISK (closed), k=1 (every job at its peak at once): hours modelled MemAvailable < 4 GiB / < 0 ; minimum GiB")
    for p in pol: print("%-40s" % p + "".join("%20s" % (c(M, "closed", p, L, "avail100_lt4_h", "%.2f") + "/" + c(M, "closed", p, L, "avail100_lt0_h", "%.2f") + " ; " + c(M, "closed", p, L, "avail100_min", "%.1f")) for L in Ls))
    print()
