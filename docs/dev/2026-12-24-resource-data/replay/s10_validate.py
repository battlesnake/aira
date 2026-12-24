#!/usr/bin/env python3
"""Validate the simulator: reproduce recorded waiting with a policy approximating today's, in the window where the
daemon journal gives the effective (pressure-cut) ceiling minute by minute (2026-12-16 15:08 -> 12-24 11:42 UTC)."""
import sys, os, time
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from common import *
import simlib
jobs = simlib.build_jobs(load())
cs = []
for i, line in enumerate(open(os.path.join(HERE, "ceiling.tsv"))):
    if i == 0: continue
    a = line.split("\t"); cs.append((float(a[0]) * 1000, int(a[3]) / GiB, int(a[4]) / GiB, int(a[5]) / GiB, int(a[6]) / GiB, int(a[10]) / GiB))
J0 = cs[0][0]; J1 = cs[-1][0]
win = [j for j in jobs if J0 <= j.arr <= J1]
pre = [j for j in jobs if j.arr < J0 and j.rec_start + j.svc > J0]
rec = sum(j.rec_wait for j in win) / 3.6e6
rw = sorted(j.rec_wait for j in win); rs = sorted(j.rec_wait for j in win if j.short)
pc = lambda v, q: v[min(len(v) - 1, int(round(q * (len(v) - 1))))] / 1000.0
print("journal window: %d top-level jobs enqueued, %d already running at its start" % (len(win), len(pre)))
print("RECORDED: wait_h %.1f  p50 %.1f s p90 %.0f s p99 %.0f s max %.0f s ; short jobs (<60 s wall) mean %.1f s p90 %.0f p99 %.0f ; waited>=1min %d" % (
    rec, pc(rw, .5), pc(rw, .9), pc(rw, .99), pc(rw, 1), sum(rs) / len(rs) / 1000.0, pc(rs, .9), pc(rs, .99), sum(1 for w in rw if w >= 60000)))
eff = ([c[0] for c in cs], [c[1] for c in cs])
conf = ([c[0] for c in cs], [c[2] for c in cs])
print(simlib.HDR)
def run(name, **kw):
    r = simlib.simulate(win, t0=J0, t1=J1, pre=pre, **kw)
    print(simlib.fmt(name, "eff" if kw.get("lim_steps") is eff else "conf", r) + "   sim/recorded wait = %.2f" % (r["wait_h"] / rec))
    return r
nl = simlib.link_triggers(jobs)
print("closed-loop links: %d of %d jobs have a same-owner trigger job that ended <= 30 min before they were enqueued" % (nl, len(jobs)))
run("today+decay: eff, cpu32", mode="today", L=999, lim_steps=eff, cpu_slots=32, decay=True)
run("today+decay: eff, no cpu gate", mode="today", L=999, lim_steps=eff, decay=True)
run("today+decay: eff, cpu32, closed-loop", mode="today", L=999, lim_steps=eff, cpu_slots=32, decay=True, closed_loop=True)
run("today+decay: eff, nocpu, closed-loop", mode="today", L=999, lim_steps=eff, decay=True, closed_loop=True)
run("today nodecay: eff, cpu32, closed-loop", mode="today", L=999, lim_steps=eff, cpu_slots=32, closed_loop=True)
run("today+decay: CONFIGURED, cpu32", mode="today", L=999, lim_steps=conf, cpu_slots=32, decay=True)
run("today+decay: CONF, cpu32, closed-loop", mode="today", L=999, lim_steps=conf, cpu_slots=32, decay=True, closed_loop=True)
for W, C in ((4, 4), (8, 8), (12, 10)):
    e2 = (eff[0], [v - W for v in eff[1]])
    r = simlib.simulate(win, t0=J0, t1=J1, pre=pre, mode="today", L=999, lim_steps=e2, cpu_slots=32 - C, decay=True, closed_loop=True)
    print(simlib.fmt("today+decay CL: eff-%dG, cpu %d" % (W, 32 - C), "eff", r) + "   sim/recorded wait = %.2f" % (r["wait_h"] / rec))
run("today: eff ceiling, 32 cpu slots", mode="today", L=999, lim_steps=eff, cpu_slots=32)
run("today: eff ceiling, no cpu gate", mode="today", L=999, lim_steps=eff)
run("today: eff ceiling, cpu, live=1.0", mode="today", L=999, lim_steps=eff, cpu_slots=32, live_factor=1.0)
run("today: CONFIGURED max, 32 cpu slots", mode="today", L=999, lim_steps=conf, cpu_slots=32)
run("today: CONFIGURED max, no cpu gate", mode="today", L=999, lim_steps=conf)
# crude stand-in for the unseen aitest worker leases: a constant extra ledger load W GiB and C cpu slots
# per-day comparison for the main variant
print("\nper day (UTC) recorded vs simulated wait hours, variant 'today+decay: eff, cpu32, closed-loop'")
import collections
dayrec = collections.Counter()
for j in win: dayrec[time.strftime("%m-%d", time.gmtime(j.arr / 1000))] += j.rec_wait / 3.6e6
for d in sorted(dayrec):
    a = time.mktime(time.strptime("2026-" + d + " 00:00", "%Y-%m-%d %H:%M")) - time.timezone
    sub = [j for j in win if a * 1000 <= j.arr < (a + 86400) * 1000]
    pr = [j for j in jobs if j.arr < max(a * 1000, J0) and j.rec_start + j.svc > max(a * 1000, J0)]
    r = simlib.simulate(sub, t0=max(a * 1000, J0), pre=pr, mode="today", L=999, lim_steps=eff, cpu_slots=32, decay=True, closed_loop=True)
    print("  %s recorded %7.1f  simulated %7.1f" % (d, dayrec[d], r["wait_h"]))
