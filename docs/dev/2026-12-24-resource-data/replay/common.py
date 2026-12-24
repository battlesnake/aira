"""Shared loader for runs.tsv (snapshot of confine_runs without argv_preview)."""
import csv, os, re, sys
HERE = os.path.dirname(os.path.abspath(__file__))
GiB = float(1 << 30)
MiB = float(1 << 20)
INT = ["enqueued_at_ms","started_at_ms","ended_at_ms","wait_ms","wall_ms","exit_code","oom_killed","timed_out",
       "booked_bytes","cap_bytes","cpu_reserved","anon_peak_bytes","cgroup_peak_bytes","cpu_user_us","cpu_sys_us",
       "rusage_maxrss_bytes"]
def basis_class(b):
    if b.startswith("pinned:"): return "pinned"
    if b.startswith("reject:"): return "reject"
    if b.startswith("fallback:"):
        return "fallback+oom-on-record" if "oom-on-record" in b else "fallback(default)"
    if b.startswith("estimate:oom-escalated"): return "est:oom-escalated"
    if b.startswith("estimate:family:oom"): return "est:family+oom"
    if b.startswith("estimate:family"): return "est:family"
    if b.startswith("estimate:own"): return "est:own" + ("+oom" if "oom-on-record" in b else "")
    if b.startswith("estimate:"):
        return "est:own-signature" + ("+oom" if "oom" in b else "")
    if b == "": return "(empty)"
    return "other:" + re.sub(r"[0-9]+", "N", b)[:30]
def owner_class(o):
    if re.fullmatch(r"cc-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}", o): return "claude-code-session(cc-)"
    if o.startswith("@cwd-") or o.startswith("@"): return "inferred-cwd(@cwd-)"
    if re.fullmatch(r"[0-9a-f]{64}", o): return "worktree-id(hex64)"
    if o == "" or o == "unknown": return "unknown"
    return "named(AIRA_CONFINE_OWNER)"
def dur_class(wall_ms):
    if wall_ms < 5000: return "a:<5s"
    if wall_ms < 60000: return "b:5-60s"
    if wall_ms < 600000: return "c:1-10min"
    return "d:>10min"
def load(path=None):
    path = path or os.path.join(HERE, "runs.tsv")
    rows = []
    with open(path, newline="") as f:
        r = csv.reader(f, delimiter="\t")
        hdr = next(r)
        idx = {h: i for i, h in enumerate(hdr)}
        for rec in r:
            d = {}
            for h in hdr:
                v = rec[idx[h]]
                if h in INT:
                    d[h] = int(v) if v != "" else None
                else:
                    d[h] = v
            rows.append(d)
    ah = os.path.join(HERE, "argvhash.tsv")
    if os.path.exists(ah):
        m = {}
        with open(ah) as f:
            for line in f:
                a = line.rstrip("\n").split("\t")
                m[a[0]] = a[1]
        for d in rows: d["argv_hash"] = m.get(d["scope_id"], "")
    return rows
def pct(sorted_vals, q):
    if not sorted_vals: return float("nan")
    i = min(len(sorted_vals) - 1, max(0, int(round(q * (len(sorted_vals) - 1)))))
    return sorted_vals[i]
def wpct(pairs, qs):
    """time-weighted percentiles; pairs = [(value, weight)]."""
    pairs = sorted(p for p in pairs if p[1] > 0)
    tot = sum(w for _, w in pairs)
    out = []
    if tot <= 0: return [float("nan")] * len(qs)
    acc = 0.0; j = 0
    qs2 = sorted(qs); res = {}
    for v, w in pairs:
        acc += w
        while j < len(qs2) and acc >= qs2[j] * tot:
            res[qs2[j]] = v; j += 1
    for q in qs2[j:]: res[q] = pairs[-1][0]
    return [res[q] for q in qs]
