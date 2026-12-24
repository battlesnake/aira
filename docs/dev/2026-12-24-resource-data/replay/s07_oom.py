#!/usr/bin/env python3
"""Q4: failures of the current strategy: OOM kills, reruns, never-ran."""
import sys, os, collections, bisect, time
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from common import *
rows = load()
ran = [r for r in rows if r["started_at_ms"] > 0]
H = 3.6e6
ooms = [r for r in ran if r["oom_killed"]]
print("OOM-killed jobs: %d of %d that ran (%.2f%%); wall hours spent in OOM-killed jobs %.1f; wait hours before them %.1f" % (
    len(ooms), len(ran), 100.0 * len(ooms) / len(ran), sum(r["wall_ms"] for r in ooms) / H, sum(r["wait_ms"] for r in ooms) / H))
print("  top-level %d, nested %d" % (sum(1 for r in ooms if not r["parent_scope_id"]), sum(1 for r in ooms if r["parent_scope_id"])))
# index for rerun lookup: same owner + repo + argv_hash
idx = collections.defaultdict(list)
for r in sorted(ran, key=lambda r: r["started_at_ms"]):
    idx[(r["owner"], r["repo"], r["argv_hash"])].append(r)
idx2 = collections.defaultdict(list)
for r in sorted(ran, key=lambda r: r["started_at_ms"]):
    idx2[(r["repo"], r["command_key"])].append(r)
def rerun(r, window_ms):
    """next run of the same owner+repo+argv started after this one ended, within window"""
    L = idx[(r["owner"], r["repo"], r["argv_hash"])]
    out = []
    for x in L:
        if x["started_at_ms"] >= r["ended_at_ms"] and x["enqueued_at_ms"] <= r["ended_at_ms"] + window_ms: out.append(x)
    return out
print("\n== by reserve basis class: OOM count, OOM rate, and outcome of reruns (same owner+repo+argv hash enqueued within 1 h after the kill)")
print("  %-26s %6s %7s %7s | %9s %9s %9s %9s | %s" % ("basis", "oom", "runs", "rate", "rerun-ok", "rerun-oom", "rerun-fail", "no-rerun", "cap GiB p50/p90 ; anon/cap p50 ; cgroup/cap p50"))
by = collections.defaultdict(list); tot = collections.Counter()
for r in ran: tot[basis_class(r["reserve_basis"])] += 1
for r in ooms: by[basis_class(r["reserve_basis"])].append(r)
gl = collections.Counter(); ratio_need = []; need_by = collections.defaultdict(list)
for k in sorted(by, key=lambda k: -len(by[k])) + ["ALL"]:
    src = ooms if k == "ALL" else by[k]
    c = collections.Counter()
    for r in src:
        rr = rerun(r, 3600e3)
        if not rr: c["none"] += 1; continue
        if any(x["exit_code"] == 0 and not x["oom_killed"] for x in rr):
            c["ok"] += 1
            if k != "ALL":
                ok = [x for x in rr if x["exit_code"] == 0 and not x["oom_killed"]][0]
                ratio_need.append(ok["anon_peak_bytes"] / r["cap_bytes"]); need_by[k].append((ok["anon_peak_bytes"] / r["cap_bytes"], ok["cap_bytes"] / r["cap_bytes"], (ok["cgroup_peak_bytes"] or 0) / r["cap_bytes"]))
        elif all(x["oom_killed"] for x in rr): c["oom"] += 1
        else: c["fail"] += 1
    caps = sorted(r["cap_bytes"] / GiB for r in src)
    ac = sorted(r["anon_peak_bytes"] / r["cap_bytes"] for r in src)
    cc = sorted((r["cgroup_peak_bytes"] or 0) / r["cap_bytes"] for r in src)
    n = len(src)
    print("  %-26s %6d %7d %6.2f%% | %9d %9d %9d %9d | %.2f/%.2f ; %.2f ; %.2f" % (k, n, (len(ran) if k == "ALL" else tot[k]), 100.0 * n / (len(ran) if k == "ALL" else tot[k]),
          c["ok"], c["oom"], c["fail"], c["none"], pct(caps, .5), pct(caps, .9), pct(ac, .5), pct(cc, .5)))
print("\n== how far the real need exceeded the cap, measured from the first successful rerun (anon peak of rerun / cap of the killed run)")
rn = sorted(ratio_need)
print("  n=%d  p10 %.2f p25 %.2f p50 %.2f p75 %.2f p90 %.2f p99 %.2f max %.2f ; rerun peak <= killed cap in %.1f%% of cases" % (
    len(rn), pct(rn, .1), pct(rn, .25), pct(rn, .5), pct(rn, .75), pct(rn, .9), pct(rn, .99), rn[-1], 100.0 * sum(1 for x in rn if x <= 1.0) / len(rn)))
for k, v in sorted(need_by.items(), key=lambda kv: -len(kv[1])):
    a = sorted(x[0] for x in v); b = sorted(x[1] for x in v); c2 = sorted(x[2] for x in v)
    print("  %-26s n=%4d rerun anon/killed cap p50 %.2f p90 %.2f ; rerun cgroup-peak/killed cap p50 %.2f p90 %.2f ; rerun cap/killed cap p50 %.2f p90 %.2f ; rerun anon <= killed cap: %.0f%%" % (
        k, len(v), pct(a, .5), pct(a, .9), pct(c2, .5), pct(c2, .9), pct(b, .5), pct(b, .9), 100.0 * sum(1 for x in a if x <= 1) / len(a)))
print("\n== anon peak / cap at the kill (the kernel stops a job at its cap, so the true need is censored at 1.0)")
ac = [r["anon_peak_bytes"] / r["cap_bytes"] for r in ooms]
for lo, hi in ((0, .25), (.25, .5), (.5, .75), (.75, .9), (.9, .97), (.97, 1.01)):
    n = sum(1 for x in ac if lo <= x < hi)
    print("  anon/cap in [%.2f,%.2f): %5d (%.1f%%)" % (lo, hi, n, 100.0 * n / len(ac)))
print("  -> kills with anon < 75%% of cap (page cache, tmpfs, kernel memory or a spike between 250 ms samples filled the rest): %d" % sum(1 for x in ac if x < .75))
capc = collections.Counter()
for r in ooms:
    c = r["cap_bytes"] / GiB
    capc["<=0.25G" if c <= .25 else "<=0.5G" if c <= .5 else "<=1G" if c <= 1 else "<=2G" if c <= 2 else "<=4G" if c <= 4 else "<=8G" if c <= 8 else ">8G"] += 1
print("  OOM kills by cap size: " + ", ".join("%s:%d" % kv for kv in sorted(capc.items(), key=lambda kv: -kv[1])))
wall = sorted(r["wall_ms"] / 1e3 for r in ooms)
print("  wall seconds of killed runs p50 %.0f p90 %.0f p99 %.0f; top 10 killed runs carry %.1f wall-hours" % (pct(wall, .5), pct(wall, .9), pct(wall, .99), sum(wall[-10:]) / 3600))
# pinned OOM: was there history that would have predicted it?
pin = [r for r in ooms if r["reserve_basis"].startswith("pinned")]
pred_ok = 0; had = 0
hist = collections.defaultdict(list)
events = sorted(ran, key=lambda r: r["started_at_ms"])
prior_max = {}
for r in events:
    k = (r["repo"], r["argv_hash"])
    if r["oom_killed"] and r["reserve_basis"].startswith("pinned"):
        h = hist[k]
        if len(h) >= 3:
            had += 1
            if max(h) > r["cap_bytes"]: pred_ok += 1
    hist[k].append(r["anon_peak_bytes"])
print("\n== pinned-cap OOM kills: %d; of these %d had >=3 earlier runs of the same repo+argv, and in %d the earlier max anon peak already exceeded the pinned cap" % (len(pin), had, pred_ok))
oc = collections.Counter(owner_class(r["owner"]) for r in ooms)
print("  OOM kills by owner class: " + ", ".join("%s:%d" % kv for kv in oc.most_common()))
kc = collections.Counter(r["command_key"] for r in ooms)
print("  top command_keys by OOM kills: " + ", ".join("%s:%d" % kv for kv in kc.most_common(12)))
days = collections.Counter(time.strftime("%m-%d", time.gmtime(r["ended_at_ms"] / 1000)) for r in ooms)
print("  OOM kills per day: " + ", ".join("%s:%d" % kv for kv in sorted(days.items())))
print("\n== unattributed-sigkill: %d runs, %.1f wall-h; anon/cap p50 %.2f p90 %.2f" % (
    sum(1 for r in ran if r["terminated_by"] == "unattributed-sigkill"), sum(r["wall_ms"] for r in ran if r["terminated_by"] == "unattributed-sigkill") / H,
    pct(sorted(r["anon_peak_bytes"] / r["cap_bytes"] for r in ran if r["terminated_by"] == "unattributed-sigkill"), .5),
    pct(sorted(r["anon_peak_bytes"] / r["cap_bytes"] for r in ran if r["terminated_by"] == "unattributed-sigkill"), .9)))
nv = [r for r in rows if r["started_at_ms"] == 0]
print("\n== never ran: %d (%.2f%% of rows); admit_outcome %s; wait before giving up %.1f h" % (len(nv), 100.0 * len(nv) / len(rows),
      dict(collections.Counter(r["admit_outcome"] for r in nv)), sum(r["wait_ms"] for r in nv) / H))
ws = sorted(r["wait_ms"] / 1e3 for r in nv)
print("  wait s p10 %.0f p25 %.0f p50 %.0f p75 %.0f p90 %.0f max %.0f" % (pct(ws, .1), pct(ws, .25), pct(ws, .5), pct(ws, .75), pct(ws, .9), ws[-1]))
hb = collections.Counter()
for x in ws:
    hb["<30s" if x < 30 else "30-110s" if x < 110 else "110-130s (2 min tool timeout)" if x < 130 else "130-590s" if x < 590 else "590-640s (10 min tool timeout)" if x < 640 else "640-1190s" if x < 1190 else "1190-1320s (20 min)" if x < 1320 else ">1320s"] += 1
print("  wait histogram: " + ", ".join("%s:%d" % kv for kv in hb.most_common()))
print("  booked GiB p50 %.2f p90 %.2f; owner class %s" % (pct(sorted(r["booked_bytes"] / GiB for r in nv), .5), pct(sorted(r["booked_bytes"] / GiB for r in nv), .9),
      dict(collections.Counter(owner_class(r["owner"]) for r in nv))))
# waits that end near harness tool timeouts among jobs that ran: peaks at 600s/1200s?
wb = collections.Counter()
for r in ran:
    x = r["wait_ms"] / 1e3
    if x >= 60: wb[int(x // 60)] += 1
print("  ran jobs: waits by whole minute (top 8 minutes): " + ", ".join("%dm:%d" % kv for kv in wb.most_common(8)))
