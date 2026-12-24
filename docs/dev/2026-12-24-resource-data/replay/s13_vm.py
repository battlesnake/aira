#!/usr/bin/env python3
"""Slice limit x VM size, using the REAL outside-the-slice load recorded by the daemon minute by minute
(2026-12-16 15:08 -> 12-24 11:42 UTC). room(t) = M - outside(t) is what the slice's anonymous memory plus the free
reserve can use at time t on a VM whose MemTotal is M.
T = today's rule: bookings with the 0.75 floor and auto-resize decay, 32 CPU slots, ceiling = min(L, M - 16, room(t) - 8)
    applied to the bookings (as the ceiling controller does).
R = recommended rule (measured memory): a running job counts as its prediction for its first 60 s and afterwards as
    k x its anon peak (k = 0.66 is the measured mean ratio of real slice anon to the sum of peaks; this stands in for
    the live reading the daemon would take). Admit iff sum + prediction <= L - band AND
    room(t) - k*sum(peaks) - ramp - prediction >= floor. No CPU gate. FIFO; a job charged <= 1 GiB may pass a blocked head.
Rc = conservative variant: after 60 s a job counts as its own full peak (k = 1).
Machine risk columns: hours the modelled MemAvailable = room(t) - k*sum(anon peaks) is below 8 / 4 / 0 GiB, for
k = 0.66 (the measured mean ratio of real slice anon to the sum of peaks) and k = 1 (all peaks coincide)."""
import sys, os, time
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from common import *
import simlib
log = open(os.path.join(HERE, "s13_vm.out"), "w")
def P(s):
    print(s, flush=True); log.write(s + "\n"); log.flush()
jobs = simlib.build_jobs(load())
simlib.link_triggers(jobs)
cs = []
for i, line in enumerate(open(os.path.join(HERE, "ceiling.tsv"))):
    if i == 0: continue
    a = line.split("\t"); cs.append((float(a[0]) * 1000, int(a[5]) / GiB, int(a[6]) / GiB, int(a[10]) / GiB))
J0 = cs[0][0]; J1 = cs[-1][0]
MT = cs[0][3]
ts = [c[0] for c in cs]; outside = [c[3] - c[2] - c[1] for c in cs]
win = [j for j in jobs if J0 <= j.arr <= J1]
pre = [j for j in jobs if j.arr < J0 and j.rec_start + j.svc > J0]
rec = sum(j.rec_wait for j in win) / 3.6e6
P("journal window %.2f days; %d jobs; RECORDED wait %.1f h (on the 80 GB VM, MemTotal %.2f GiB, slice max 64 then 50 GiB)" % ((J1 - J0) / 86400e3, len(win), rec, MT))
out = open(os.path.join(HERE, "s13_vm.tsv"), "w")
out.write("M\tL\tloop\tpolicy\twait_h\tp90_s\tp99_s\tmax_s\tshort_mean_s\tpk_p999\tpk_max\thours_over_L\tavail66_lt8_h\tavail66_lt4_h\tavail66_lt0_h\tavail66_min\tavail100_lt8_h\tavail100_lt4_h\tavail100_lt0_h\tavail100_min\tcores_p99\n")
HD = "%-40s %5s %3s %-6s | %8s %6s %6s %6s %7s | %6s %6s %6s | k=0.66: <8G %6s <4G %6s <0 %6s min %6s | k=1: <8G %6s <4G %6s <0 %6s min %6s" % (
    "policy", "M", "L", "loop", "wait_h", "p90_s", "p99_s", "max_s", "sh_mean", "pk999", "pkmax", "h>L", "h", "h", "h", "GiB", "h", "h", "h", "GiB")
pred = lambda j: simlib.predict(j, "max", 1.0, 1.0, 0.125)
def setc(f0, f1=None):
    for j in jobs:
        j.c0 = f0(j); j.c1 = f1(j) if f1 else j.c0
def run(name, M, L, loop, **kw):
    r = simlib.simulate(win, L=L, t0=J0, t1=J1, pre=pre, closed_loop=(loop == "closed"), diverge=20000, **kw)
    m = r["mrisk"]; h = 3.6e6
    P("%-40s %5.1f %3d %-6s | %8.1f %6.0f %6.0f %6.0f %7.1f | %6.1f %6.1f %6.2f | k=0.66: <8G %6.2f <4G %6.2f <0 %6.2f min %6.1f | k=1: <8G %6.2f <4G %6.2f <0 %6.2f min %6.1f%s" % (
        name, M, L, loop, r["wait_h"], r["p90"], r["p99"], r["wmax"], r["short_mean"], r["pk_p999"], r["pk_max"], r["over_h"],
        m["a66_8"] / h, m["a66_4"] / h, m["a66_0"] / h, m["min66"], m["a100_8"] / h, m["a100_4"] / h, m["a100_0"] / h, m["min100"], "  DIVERGED" if r["diverged"] else ""))
    out.write("\t".join(str(x) for x in [M, L, loop, name, round(r["wait_h"], 1), r["p90"], r["p99"], r["wmax"], round(r["short_mean"], 1), r["pk_p999"], round(r["pk_max"], 1), round(r["over_h"], 2),
              round(m["a66_8"] / h, 2), round(m["a66_4"] / h, 2), round(m["a66_0"] / h, 2), round(m["min66"], 1), round(m["a100_8"] / h, 2), round(m["a100_4"] / h, 2), round(m["a100_0"] / h, 2), round(m["min100"], 1), r["cores_p99"]]) + "\n")
    out.flush()
LIMS = [36, 40, 44, 48, 50, 56]
if len(sys.argv) > 1: LIMS = [int(x) for x in sys.argv[1].split(",")]
for M in (78.55, 70.55):
    room = (ts, [M - o for o in outside])
    for L in LIMS:
        today_lim = (ts, [min(L, M - 16.0, M - o - 8.0) for o in outside])
        for loop in ("open", "closed"):
            P("---- VM MemTotal %.2f GiB, slice limit %d GiB, %s loop" % (M, L, loop)); P(HD)
            run("T  today's rule (ceiling cut, cpu32)", M, L, loop, mode="today", cpu_slots=32, decay=True, lim_steps=today_lim, mach_steps=room)
            run("T' today's rule, no cpu gate", M, L, loop, mode="today", decay=True, lim_steps=today_lim, mach_steps=room)
            for f, band, F in ((0.66, 8.0, 8.0), (0.66, 6.0, 6.0), (0.66, 4.0, 4.0), (0.75, 8.0, 8.0)):
                setc(pred, lambda j: f * j.peak_adj)
                run("R  measured(k=%.2f), band %dG, floor %dG" % (f, band, F), M, L, loop, mode="ledger", band=band, tau=60000, generous_caps=True, order="smallpass", mach_steps=room, mach_F=F, live_factor=f)
            setc(pred, lambda j: 0.66 * j.peak_adj)
            run("R  measured(0.66) b8 f8 + cpu32 gate", M, L, loop, mode="ledger", band=8.0, tau=60000, generous_caps=True, order="smallpass", mach_steps=room, mach_F=8.0, cpu_slots=32)
            run("R  measured(0.66) b8, NO machine guard", M, L, loop, mode="ledger", band=8.0, tau=60000, generous_caps=True, order="smallpass", mach_steps=room)
            setc(pred, lambda j: j.peak_adj)
            run("Rc own-peak charge, band 4G, floor 8G", M, L, loop, mode="ledger", band=4.0, tau=60000, generous_caps=True, order="smallpass", mach_steps=room, mach_F=8.0, live_factor=1.0)
out.close(); log.close()
