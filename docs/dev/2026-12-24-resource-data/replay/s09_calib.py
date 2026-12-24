#!/usr/bin/env python3
"""Prediction calibration for the replay: how well does history predict a job's anon peak, by tier, statistic and margin.
No peeking: only runs that ended before the job was enqueued."""
import sys, os, collections
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from common import *
import simlib
jobs = simlib.build_jobs(load())
print("jobs", len(jobs))
tiers = collections.Counter(j.tier for j in jobs)
print("history tier at enqueue: own = >=3 finished runs of the same repo+argv; family = >=3 of the same repo+command_key; unseen = neither")
for k, v in tiers.most_common():
    src = [j for j in jobs if j.tier == k]
    print("  %-7s n=%6d (%.1f%%) run_h=%7.1f  anon peak GiB p50 %.2f p90 %.2f p95 %.2f p99 %.2f max %.1f ; pinned %.0f%%" % (k, v, 100.0 * v / len(jobs), sum(j.svc for j in src) / 3.6e6,
          pct(sorted(j.peak for j in src), .5), pct(sorted(j.peak for j in src), .9), pct(sorted(j.peak for j in src), .95), pct(sorted(j.peak for j in src), .99), max(j.peak for j in src),
          100.0 * sum(1 for j in src if j.pinned) / v))
un = [j for j in jobs if j.tier == "unseen"]
for D in (0.25, 0.5, 1.0, 2.0, 4.0):
    print("  unseen: default %.2f GiB -> exceeded by %.2f%% of unseen jobs (pinned-unseen: %.2f%%, unpinned-unseen: %.2f%%)" % (D, 100.0 * sum(1 for j in un if j.peak > D) / len(un),
          100.0 * sum(1 for j in un if j.pinned and j.peak > D) / max(1, sum(1 for j in un if j.pinned)), 100.0 * sum(1 for j in un if not j.pinned and j.peak > D) / max(1, sum(1 for j in un if not j.pinned))))
pu = sorted(j.peak / j.cap for j in un if j.pinned)
print("  unseen+pinned: peak/pin p50 %.2f p90 %.2f p99 %.2f ; pins GiB p50 %.2f p90 %.2f" % (pct(pu, .5), pct(pu, .9), pct(pu, .99), pct(sorted(j.cap for j in un if j.pinned), .5), pct(sorted(j.cap for j in un if j.pinned), .9)))
print("\ncalibration: booking b = clamp(m * stat(last<=20 samples), floor 0.125 GiB, pin if pinned); unseen -> default D (min(D, pin) if pinned)")
print("  %-22s %-7s | %9s %12s %12s | %10s %10s | %s" % ("rule", "tier", "exceed%", "excess p99", "excess max", "GiB-h b", "GiB-h peak", "b/peak (byte-hours)"))
for stat in ("p95", "max"):
    for m in (1.0, 1.1, 1.25, 1.5):
        for tier in ("own", "family", "unseen", "ALL"):
            src = jobs if tier == "ALL" else [j for j in jobs if j.tier == tier]
            ex = 0; exs = []; bh = 0.0; ph = 0.0
            for j in src:
                b = simlib.predict(j, stat, m, 1.0, 0.125)
                if j.peak > b: ex += 1; exs.append(j.peak - b)
                bh += b * j.svc; ph += j.peak * j.svc
            exs.sort()
            print("  %-22s %-7s | %8.2f%% %10.2f G %10.2f G | %10.1f %10.1f | %.2f" % ("%s x %.2f, D=1" % (stat, m), tier, 100.0 * ex / len(src),
                  pct(exs, .99) if exs else 0, exs[-1] if exs else 0, bh / 3.6e6, ph / 3.6e6, bh / ph))
print("\nreference: recorded bookings and caps on the same jobs")
for name, f in (("recorded booked", lambda j: j.booked), ("recorded cap", lambda j: j.cap), ("0.5 x cap", lambda j: 0.5 * j.cap), ("0.6 x cap", lambda j: 0.6 * j.cap), ("0.75 x cap", lambda j: 0.75 * j.cap)):
    ex = sum(1 for j in jobs if j.peak > f(j)); bh = sum(f(j) * j.svc for j in jobs); ph = sum(j.peak * j.svc for j in jobs)
    exs = sorted(j.peak - f(j) for j in jobs if j.peak > f(j))
    print("  %-22s %-7s | %8.2f%% %10.2f G %10.2f G | %10.1f %10.1f | %.2f" % (name, "ALL", 100.0 * ex / len(jobs), pct(exs, .99) if exs else 0, exs[-1] if exs else 0, bh / 3.6e6, ph / 3.6e6, bh / ph))
print("\ncap rule candidates: new cap = max(Cmin, k * max(history), pin if pinned); would-be per-job OOM kills")
print("  (a job that was not killed is killed iff its recorded peak > new cap; a job that WAS killed is counted 'still killed' if new cap < 1.5 x its old cap,")
print("   'uncertain' if new cap is 1.5-3 x the old cap, 'likely survives' above 3 x: reruns needed p50 1.18 x, p90 2.97 x the killed cap)")
print("  %-28s %10s %12s %10s %14s | %s" % ("rule", "new kills", "still killed", "uncertain", "likely survive", "sum of caps GiB-h (recorded: %.0f)" % (sum(j.cap * j.svc for j in jobs) / 3.6e6)))
for cmin in (2.0, 4.0, 8.0):
    for k in (1.5, 2.0, 3.0):
        nk = sk = un2 = ls = 0; ch = 0.0
        for j in jobs:
            c = max(cmin, k * j.p_max if j.p_max is not None else 0.0, j.cap if j.pinned else 0.0)
            ch += c * j.svc
            if j.oom:
                if c < 1.5 * j.cap: sk += 1
                elif c < 3 * j.cap: un2 += 1
                else: ls += 1
            elif j.peak > c: nk += 1
        print("  %-28s %10d %12d %10d %14d | %.0f" % ("max(%.0fG, %.1f x max, pin)" % (cmin, k), nk, sk, un2, ls, ch / 3.6e6))
