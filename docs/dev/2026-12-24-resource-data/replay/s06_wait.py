#!/usr/bin/env python3
"""Q3 waiting + Q5 CPU-tagged waits. wait_reason is the LAST 15 s-sampled diagnosis of a wait, so a whole wait is
attributed to its last sampled reason (waits shorter than the first probe have an empty reason)."""
import sys, os, bisect, time, collections
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from common import *
allrows = load()
rows = [r for r in allrows]
W0 = min(r["ended_at_ms"] for r in rows); W1 = max(r["ended_at_ms"] for r in rows)
H = 3.6e6
tw = sum(r["wait_ms"] for r in rows) / H; tr = sum(r["wall_ms"] for r in rows) / H
print("total wait %.1f h, run %.1f h, wait/run %.3f ; excluding 19 pre-window long jobs: run %.1f h, wait/run %.3f" % (
    tw, tr, tw / tr, sum(r["wall_ms"] for r in rows if r["enqueued_at_ms"] >= W0) / H, tw / (sum(r["wall_ms"] for r in rows if r["enqueued_at_ms"] >= W0) / H)))
def table(title, key, src=rows, sortkey=None):
    agg = collections.defaultdict(lambda: [0, 0, 0, 0, []])
    for r in src:
        a = agg[key(r)]
        a[0] += 1; a[1] += r["wait_ms"]; a[2] += r["wall_ms"]; a[3] += (r["wait_ms"] >= 1000); a[4].append(r["wait_ms"])
    print("\n" + title)
    print("  %-34s %7s %9s %7s %9s %8s | wait s p50 %7s %7s %7s %8s" % ("class", "n", "wait_h", "share", "run_h", "n>=1s", "p90", "p99", "max", "mean"))
    tot = sum(a[1] for a in agg.values()) or 1
    ks = sorted(agg, key=sortkey or (lambda k: -agg[k][1]))
    for k in ks:
        a = agg[k]; w = sorted(a[4])
        print("  %-34s %7d %9.1f %6.1f%% %9.1f %8d | %10.1f %7.0f %7.0f %7.0f %8.1f" % (k, a[0], a[1] / H, 100.0 * a[1] / tot, a[2] / H, a[3],
              pct(w, .5) / 1e3, pct(w, .9) / 1e3, pct(w, .99) / 1e3, w[-1] / 1e3, a[1] / a[0] / 1e3))
table("by wait_reason (last sampled)", lambda r: r["wait_reason"] or "(none sampled)")
tag = collections.Counter()
for r in rows:
    for t in (r["wait_reason"].split(",") if r["wait_reason"] else ["(none)"]): tag[t] += r["wait_ms"]
print("\nwait hours by tag (a job with several tags counts under each): " + ", ".join("%s=%.1f" % (k, v / H) for k, v in tag.most_common()))
table("by day (UTC, of enqueue)", lambda r: time.strftime("%Y-%m-%d", time.gmtime(r["enqueued_at_ms"] / 1000)), sortkey=lambda k: k)
table("by job duration class (ran only)", lambda r: dur_class(r["wall_ms"]), [r for r in rows if r["started_at_ms"] > 0], sortkey=lambda k: k)
table("by top-level vs nested", lambda r: "nested" if r["parent_scope_id"] else "top-level")
table("by owner class (harness is NOT recorded; cc- = Claude Code session id, others = any other caller)", lambda r: owner_class(r["owner"]))
table("by reserve basis class", lambda r: basis_class(r["reserve_basis"]))
table("by booked size class", lambda r: "a:<=1G" if r["booked_bytes"] <= GiB else "b:1-4G" if r["booked_bytes"] <= 4 * GiB else "c:4-8G" if r["booked_bytes"] <= 8 * GiB else "d:>8G", sortkey=lambda k: k)
table("never-ran (cancelled in queue) by reason", lambda r: r["wait_reason"] or "(none sampled)", [r for r in rows if r["started_at_ms"] == 0])
table("2026-12-23 by hour UTC (slice max cut 64->50 GiB at 09:56 UTC)", lambda r: time.strftime("%H", time.gmtime(r["enqueued_at_ms"] / 1000)),
      [r for r in rows if time.strftime("%Y-%m-%d", time.gmtime(r["enqueued_at_ms"] / 1000)) == "2026-12-23"], sortkey=lambda k: k)
# concentration
w = sorted((r["wait_ms"] for r in rows), reverse=True)
cum = 0; tot = sum(w)
for i, x in enumerate(w):
    cum += x
    if cum >= 0.5 * tot:
        print("\nconcentration: the %d longest waits (%.2f%% of jobs) carry 50%% of wait hours; " % (i + 1, 100.0 * (i + 1) / len(w)), end=""); break
cum = 0
for i, x in enumerate(w):
    cum += x
    if cum >= 0.9 * tot:
        print("%d (%.1f%%) carry 90%%" % (i + 1, 100.0 * (i + 1) / len(w))); break
print("jobs waiting >= 1 min: %d, >= 10 min: %d, >= 1 h: %d" % (sum(1 for x in w if x >= 60e3), sum(1 for x in w if x >= 600e3), sum(1 for x in w if x >= 3600e3)))
# ---- step functions over running top-level jobs
top = [r for r in rows if r["started_at_ms"] > 0 and not r["parent_scope_id"]]
def stepfn(valf):
    ev = []
    for r in top:
        v = valf(r)
        ev.append((r["started_at_ms"], v)); ev.append((r["ended_at_ms"], -v))
    ev.sort()
    ts = []; vs = []; c = 0.0
    for t, v in ev:
        c += v
        if ts and ts[-1] == t: vs[-1] = c
        else: ts.append(t); vs.append(c)
    return ts, vs
def below_prefix(ts, vs, thf):
    """prefix[i] = ms in [ts[0], ts[i]) during which value < thf(t)"""
    pre = [0.0]
    for i in range(len(ts) - 1):
        pre.append(pre[-1] + ((ts[i + 1] - ts[i]) if vs[i] < thf(ts[i]) else 0.0))
    return pre
def frac_below(ts, vs, pre, a, b, thf):
    if b <= a: return 0.0
    i = bisect.bisect_right(ts, a) - 1; j = bisect.bisect_right(ts, b) - 1
    if i < 0: i = 0
    if i == j: return (b - a) if vs[i] < thf(ts[i]) else 0.0
    tot = pre[j] - pre[i + 1] if j >= i + 1 else 0.0
    tot += (ts[i + 1] - a) if vs[i] < thf(ts[i]) else 0.0
    tot += (b - ts[j]) if vs[j] < thf(ts[j]) else 0.0
    return tot
CUT = 1798019760000  # 2026-12-23 09:56 UTC: configured slice max 64 -> 50 GiB (from ceiling.tsv)
conf = lambda t: 64.0 if t < CUT else 50.0
ts_a, vs_a = stepfn(lambda r: r["anon_peak_bytes"] / GiB)
ts_c, vs_c = stepfn(lambda r: ((r["cpu_user_us"] or 0) + (r["cpu_sys_us"] or 0)) / 1000.0 / r["wall_ms"])
print("\n== share of wait time spent while the SUM OF ANON PEAKS of running top-level jobs was below a threshold")
for name, thf in (("half the configured slice max (32 GiB, 25 GiB after the cut)", lambda t: conf(t) / 2), ("20 GiB", lambda t: 20.0), ("30 GiB", lambda t: 30.0), ("40 GiB", lambda t: 40.0)):
    pre = below_prefix(ts_a, vs_a, thf)
    by = collections.defaultdict(lambda: [0.0, 0.0])
    for r in rows:
        if r["wait_ms"] < 1000: continue
        a = r["enqueued_at_ms"]; b = a + r["wait_ms"]
        fb = frac_below(ts_a, vs_a, pre, a, b, thf)
        for k in ("ALL", "reason:" + (r["wait_reason"] or "(none)")):
            by[k][0] += fb; by[k][1] += (b - a)
    print("  threshold = %s" % name)
    for k in sorted(by, key=lambda k: -by[k][1]):
        if by[k][1] / H < 5: continue
        print("    %-28s wait_h %8.1f  below-threshold %8.1f h  (%.1f%%)" % (k, by[k][1] / H, by[k][0] / H, 100.0 * by[k][0] / by[k][1]))
print("\n== CPU-tagged waits vs measured cores in use (sum of cpu_seconds/wall of running top-level jobs; 16 logical cores)")
for th in (8.0, 12.0, 14.0, 16.0):
    pre = below_prefix(ts_c, vs_c, lambda t: th)
    by = collections.defaultdict(lambda: [0.0, 0.0])
    for r in rows:
        if r["wait_ms"] < 1000: continue
        a = r["enqueued_at_ms"]; b = a + r["wait_ms"]
        fb = frac_below(ts_c, vs_c, pre, a, b, lambda t: th)
        rs = r["wait_reason"]
        ks = ["ALL"]
        if "cpu" in rs.split(","): ks.append("tagged cpu (any)")
        if rs == "cpu": ks.append("tagged cpu only")
        if rs == "head": ks.append("tagged head")
        for k in ks:
            by[k][0] += fb; by[k][1] += (b - a)
    print("  cores in use < %.0f:  " % th + " | ".join("%s: %.1f of %.1f h (%.1f%%)" % (k, by[k][0] / H, by[k][1] / H, 100.0 * by[k][0] / by[k][1]) for k in ("tagged cpu only", "tagged cpu (any)", "tagged head", "ALL")))
# ---- journal-based: real slice anon and effective ceiling during waits
cs = []
for i, line in enumerate(open(os.path.join(HERE, "ceiling.tsv"))):
    if i == 0: continue
    a = line.split("\t"); cs.append((float(a[0]) * 1000, a[1], int(a[3]) / GiB, int(a[4]) / GiB, int(a[5]) / GiB, int(a[6]) / GiB))
J0 = cs[0][0]; J1 = cs[-1][0]
print("\n== journal window %s -> %s UTC, %d ceiling samples" % (time.strftime("%m-%d %H:%M", time.gmtime(J0 / 1000)), time.strftime("%m-%d %H:%M", time.gmtime(J1 / 1000)), len(cs)))
# time-weight each sample by the gap to the next (cap 180 s)
wts = [min(cs[i + 1][0] - cs[i][0], 180e3) for i in range(len(cs) - 1)] + [60e3]
tot = sum(wts)
thr = sum(w for c, w in zip(cs, wts) if c[1] == "throttled")
print("  time ceiling throttled below configured: %.1f%% of sampled time" % (100.0 * thr / tot))
for lab, sel in (("configured 64 GiB period", lambda c: c[3] > 60), ("configured 50 GiB period", lambda c: c[3] < 60)):
    pairs = [(c[2], w) for c, w in zip(cs, wts) if sel(c)]
    if not pairs: continue
    ps = wpct(pairs, [.01, .1, .5, .9, .99])
    print("  %s: effective ceiling GiB p1 %.1f p10 %.1f p50 %.1f p90 %.1f p99 %.1f min %.1f (hours sampled %.1f); throttled %.1f%%" % (
        lab, ps[0], ps[1], ps[2], ps[3], ps[4], min(v for v, w in pairs), sum(w for v, w in pairs) / H,
        100.0 * sum(w for c, w in zip(cs, wts) if sel(c) and c[1] == "throttled") / sum(w for v, w in pairs)))
# per-sample queue composition
ts_b, vs_b = stepfn(lambda r: r["booked_bytes"] / GiB)
ts_j, vs_j = stepfn(lambda r: 1)
waiters = sorted(((r["enqueued_at_ms"], r["enqueued_at_ms"] + r["wait_ms"], r["booked_bytes"] / GiB, r["wait_reason"]) for r in rows if r["wait_ms"] >= 1000 and not r["parent_scope_id"]))
wstart = [x[0] for x in waiters]
cat = collections.defaultdict(float); cat_reason = collections.defaultdict(lambda: collections.defaultdict(float))
realhalf = collections.defaultdict(lambda: [0.0, 0.0])
import heapq
for (t, state, eff, cf, sa, ma), wt in zip(cs, wts):
    jb = bisect.bisect_right(ts_b, t) - 1
    B = vs_b[jb] if jb >= 0 else 0.0
    nj = vs_j[bisect.bisect_right(ts_j, t) - 1] if jb >= 0 else 0
    Hd = 2.0 + 0.0625 * nj
    used = max(sa, 0.75 * B)
    av_eff = eff - Hd - used; av_conf = cf - Hd - used
    hi = bisect.bisect_right(wstart, t)
    lo = bisect.bisect_left(wstart, t - 6 * 3600e3)   # waits longer than 6 h are rare; bounded scan
    for k in range(lo, hi):
        a, b, c, rs = waiters[k]
        if b <= t: continue
        if c <= av_eff: kk = "fits under the EFFECTIVE (cut) ceiling by the top-level ledger"
        elif c <= av_conf: kk = "fits only under the CONFIGURED max (ceiling cut is the blocker)"
        else: kk = "does not fit under the configured max either"
        cat[kk] += wt; cat_reason[rs or "(none)"][kk] += wt
        for name, thv in (("real slice anon < half configured max", cf / 2), ("real slice anon < half effective ceiling", eff / 2), ("real slice anon < 20 GiB", 20.0)):
            realhalf[name][1] += wt
            if sa < thv: realhalf[name][0] += wt
totc = sum(cat.values())
print("  queued top-level job-hours sampled at journal instants: %.1f h" % (totc / H))
print("  approximate ledger test per queued job at each sample: available = ceiling - (2 GiB + 64 MiB*jobs) - max(real slice anon, 0.75 * sum booked of running TOP-LEVEL jobs)")
print("  (ignores aitest worker bookings, the 20 s ramp charge, auto-resize decay, CPU slots and queue order)")
for k, v in sorted(cat.items(), key=lambda kv: -kv[1]): print("    %-70s %8.1f h (%.1f%%)" % (k, v / H, 100.0 * v / totc))
for rs in sorted(cat_reason, key=lambda r: -sum(cat_reason[r].values()))[:6]:
    d = cat_reason[rs]; s = sum(d.values())
    print("    reason %-22s %8.1f h: " % (rs, s / H) + "; ".join("%s %.0f%%" % (k.split(" (")[0][:34], 100.0 * v / s) for k, v in sorted(d.items(), key=lambda kv: -kv[1])))
for k, (a, b) in realhalf.items(): print("  queued job-hours while %-42s: %.1f of %.1f h (%.1f%%)" % (k, a / H, b / H, 100.0 * a / b))
