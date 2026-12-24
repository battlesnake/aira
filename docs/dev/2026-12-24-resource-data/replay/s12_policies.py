#!/usr/bin/env python3
"""Q6 counterfactual replay: candidate admission policies at fixed slice limits over the whole 13-day window.
Each policy is replayed twice: OPEN loop (every job arrives at its recorded enqueue time) and CLOSED loop (a job
arrives no earlier than its recorded time and no earlier than the simulated end of the same-owner job that preceded
it plus the recorded gap; this is how agent sessions behave, and total wait is then the total session delay).
Columns: wait_h total wait hours; p50/p90/p99/max wait s; sh_* = wait of jobs whose wall time is < 60 s;
pk_* = time-weighted p99 / p99.9 / max of the SUM OF ANON PEAKS of jobs running together (GiB; upper bound on real use);
h>L = hours that sum exceeds the slice limit; adm>L = admissions after which it exceeds the limit;
un_999/un_max = time-weighted p99.9 / max of (sum of anon peaks - sum of charges), i.e. how far the charge under-counts;
c_p99 = p99 of summed cores used; c>16% = share of time that sum exceeds 16 cores; qmax = longest queue.
Usage: s12_policies.py [limits] [outfile-stem]"""
import sys, os, time
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from common import *
import simlib
LIMITS = [36, 40, 44, 48, 50, 56]
if len(sys.argv) > 1: LIMITS = [int(x) for x in sys.argv[1].split(",")]
stem = sys.argv[2] if len(sys.argv) > 2 else "s12_policies"
log = open(os.path.join(HERE, stem + ".out"), "w")
def P(s):
    print(s, flush=True); log.write(s + "\n"); log.flush()
jobs = simlib.build_jobs(load())
nl = simlib.link_triggers(jobs)
rec = sum(j.rec_wait for j in jobs) / 3.6e6
rs = sorted(j.rec_wait for j in jobs if j.short); rw = sorted(j.rec_wait for j in jobs)
pc = lambda v, q: v[min(len(v) - 1, int(round(q * (len(v) - 1))))] / 1000.0
P("jobs %d (top-level, ran); closed-loop links %d" % (len(jobs), nl))
P("RECORDED: wait %.1f h; p50 %.1f p90 %.0f p99 %.0f max %.0f s; short jobs mean %.1f s p90 %.0f p99 %.0f" % (rec, pc(rw, .5), pc(rw, .9), pc(rw, .99), pc(rw, 1), sum(rs) / len(rs) / 1000.0, pc(rs, .9), pc(rs, .99)))
out = open(os.path.join(HERE, stem + ".tsv"), "w")
out.write("loop\tpolicy\tL\tdiverged\twait_h\tp50_s\tp90_s\tp99_s\tmax_s\tshort_mean_s\tshort_p90_s\tshort_p99_s\tpk_p99\tpk_p999\tpk_max\thours_over_L\tadmits_over_L\tunder_p999\tunder_max\tcores_p99\tcores_over16_pct\tqmax\n")
def run(name, L, loop, **kw):
    r = simlib.simulate(jobs, L=L, closed_loop=(loop == "closed"), **kw)
    P(simlib.fmt(name, L, r))
    out.write("\t".join(str(x) for x in [loop, name, L, int(bool(r["diverged"])), round(r["wait_h"], 1), r["p50"], r["p90"], r["p99"], r["wmax"], round(r["short_mean"], 1), r["short_p90"], r["short_p99"],
              r["pk_p99"], r["pk_p999"], round(r["pk_max"], 1), round(r["over_h"], 2), r["over_admits"], r["under_p999"], round(r["under_max"], 1), r["cores_p99"], round(r["cores_over16_pct"], 2), r["qmax"]]) + "\n")
    out.flush()
    return r
def setc(f0, f1=None):
    for j in jobs:
        j.c0 = f0(j); j.c1 = f1(j) if f1 else j.c0
pred = lambda j: simlib.predict(j, "max", 1.0, 1.0, 0.125)
for L in LIMITS:
    for loop in ("open", "closed"):
        P("---- slice limit %d GiB, %s loop" % (L, loop))
        P(simlib.HDR)
        run("T  today's rule +decay, cpu32", L, loop, mode="today", cpu_slots=32, decay=True)
        run("T' today's rule +decay, no cpu", L, loop, mode="today", decay=True)
        run("T  no auto-resize decay, cpu32", L, loop, mode="today", cpu_slots=32, decay=False)
        run("T  pin-charge off, cpu32", L, loop, mode="today", cpu_slots=32, decay=True, pin_charge=False)
        run("T  full backfill order, cpu32", L, loop, mode="today", cpu_slots=32, decay=True, order="backfill")
        setc(lambda j: j.cap);            run("A  book cap", L, loop, mode="ledger", band=2.0)
        for a in (0.75, 0.6, 0.5):
            setc(lambda j: a * j.cap);    run("B  book %.2f x cap" % a, L, loop, mode="ledger", band=2.0)
        for stat in ("p95", "max"):
            for m in (1.1, 1.25, 1.5):
                setc(lambda j: simlib.predict(j, stat, m, 1.0, 0.125))
                run("C  book %s x %.2f (D=1G)" % (stat, m), L, loop, mode="ledger", band=2.0, generous_caps=True)
        setc(pred)
        for band in (2.0, 4.0, 6.0, 8.0):
            run("D  sum(max-hist) <= L - %dG" % band, L, loop, mode="ledger", band=band, generous_caps=True)
        setc(pred, lambda j: j.peak_adj)
        for band in (2.0, 4.0, 8.0):
            run("E1 live(=peak) after 60s, band %dG" % band, L, loop, mode="ledger", band=band, tau=60000, generous_caps=True)
        run("E1 band 4G + cpu32 gate", L, loop, mode="ledger", band=4.0, tau=60000, generous_caps=True, cpu_slots=32)
        run("E1 band 4G, ramp 20s", L, loop, mode="ledger", band=4.0, tau=20000, generous_caps=True)
        run("E1 band 4G, ramp 180s", L, loop, mode="ledger", band=4.0, tau=180000, generous_caps=True)
        run("E1 band 4G, strict FIFO", L, loop, mode="ledger", band=4.0, tau=60000, generous_caps=True, order="strict")
        run("E1 band 4G, full backfill", L, loop, mode="ledger", band=4.0, tau=60000, generous_caps=True, order="backfill")
        run("E1 band 4G, backfill<=10min head", L, loop, mode="ledger", band=4.0, tau=60000, generous_caps=True, order="backfill-aged")
        run("E1 band 6G, backfill<=10min head", L, loop, mode="ledger", band=6.0, tau=60000, generous_caps=True, order="backfill-aged")
        setc(pred, lambda j: 0.66 * j.peak_adj)
        for band in (4.0, 8.0):
            run("E2 live(=0.66 peak) 60s, band %dG" % band, L, loop, mode="ledger", band=band, tau=60000, generous_caps=True)
out.close(); log.close()
