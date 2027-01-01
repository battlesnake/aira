#!/usr/bin/env python3
"""Scoped-run admission study (2027-01-01): open-loop replay of two memory-sizing changes
over every unpinned admitted run on the box in the last 7 days, against aira's own
confine.db (read-only). Prints aggregates only: no command line, signature or path.

  (a) strip the worktree root from absolute paths in the signature (so one test selection
      in two checkouts shares a history);
  (b) size a job from a percentile of its command family instead of the family's maximum.

usage: python3 -I memory_replay.py [REPO_PATHS]

REPO_PATHS, optional, has one "<16-hex repo id> <absolute checkout path>" per line. It lets
(a) recognise a root from the repository's top-level names when the path no longer exists;
without it only paths whose checkout still exists are rewritten.

The model re-implements, at ed17f200: store scanPeakRSSStats (20-row window, OOM decay,
the per-row auto cap and its budget clamp), runner EstimateMemoryReserve, daemon
resolveAdmitReserve (family only when the command's own history has fewer than 3 samples
and no OOM; own-OOM escalation x1.5; own-estimate floor) and admitBookingFor. Open loop:
the history is what happened, so a kill under a variant does not feed later estimates.
"A clean run killed" is one whose measured anonymous peak exceeds the variant's cap.
"""
import bisect
import collections
import os
import re
import sqlite3
import subprocess
import sys

MiB = 1 << 20
GiB = 1 << 30
PFX = "aitest-parent\x00"
HOME = os.path.expanduser("~")
PATH_RE = re.compile(r"(?<![^\s=:'\",\x00])(/[^\s'\"=:,;\x00]+)")


def pct(xs, p):
    if not xs:
        return 0
    xs = sorted(xs)
    return xs[max(0, min(len(xs) - 1, (p * len(xs) + 99) // 100 - 1))]


# ---------------------------------------------------------------- estimator model
def auto_cap(anon, peak):
    if anon <= 0:
        return 0
    cap = max(anon + anon * 20 // 100, 64 * MiB, 256 * MiB)
    if peak and peak > 0:
        cap = max(cap, min(peak, max(anon + 512 * MiB, 2 * anon)))
    return cap


def row_est(h):
    anon, peak, budget = h["anon"], h["peak"], h["budget"]
    if anon:
        e = auto_cap(anon, peak or 0)
        if budget and anon <= budget * 80 // 100 and (not peak or peak < budget * 95 // 100) and e > budget:
            e = budget
        return e
    if peak:
        e = peak + peak * 15 // 100
        if budget and peak >= budget * 90 // 100 and e > budget:
            e = budget
        return e
    return 0


def stats(rows, agg="max"):
    """rows newest first (at most 20); agg is "max" or a percentile of the clean estimates and anon peaks."""
    s = dict(n=0, total=0, oom=0, peakmax=0, maxoom=0, ecr=0, anon_n=0, maxanon=0)
    lead, seen_oom, ests, anons = 0, False, [], []
    for h in rows:
        rp = h["peak"] or h["anon"] or 0
        if h["oom"]:
            seen_oom = True
            if lead >= 3:
                continue
            s["total"] += 1
            if rp:
                s["n"] += 1
                s["peakmax"] = max(s["peakmax"], rp)
            s["oom"] += 1
            s["maxoom"] = max(s["maxoom"], rp)
            continue
        s["total"] += 1
        if rp:
            if not seen_oom:
                lead += 1
            s["n"] += 1
            s["peakmax"] = max(s["peakmax"], rp)
        if h["anon"]:
            s["anon_n"] += 1
            anons.append(h["anon"])
        e = row_est(h)
        if e:
            ests.append(e)
    if agg == "max":
        s["ecr"], s["maxanon"] = max(ests, default=0), max(anons, default=0)
    else:
        s["ecr"], s["maxanon"] = pct(ests, agg), pct(anons, agg)
    return s


def estimate(s):
    if s["n"] < 3:
        return None
    if s["ecr"] > 0 and s["anon_n"] > 0:
        r = s["ecr"]
        if s["oom"]:
            r = max(r, s["maxoom"] + s["maxoom"] * 15 // 100)
        return r
    if s["peakmax"] <= 0:
        return None
    return s["peakmax"] + s["peakmax"] * 15 // 100


def decide(own, fam, hint):
    """(cap, booked, basis) as resolveAdmitReserve and admitBookingFor give an unpinned request."""
    r = estimate(dict(own, oom=0))
    basis = "own"
    if r is None and own["n"] < 3 and own["oom"] == 0 and fam is not None:
        r, basis = estimate(fam), "family"
    if r is None:
        r, basis = hint, "fallback"
    if own["oom"] and own["maxoom"]:
        esc = own["maxoom"] + own["maxoom"] // 2
        if esc > r:
            return esc, esc, "oom-escalated"
    if own["ecr"] > r and own["anon_n"] > 0:
        r, basis = own["ecr"], "own-floor"
    booked = r
    if own["oom"] == 0:
        b = own["maxanon"] if own["anon_n"] else 0
        if own["n"] < 3 and fam is not None and fam["n"] >= 3 and fam["oom"] == 0 and fam["anon_n"] and fam["maxanon"] > b:
            b = fam["maxanon"]
        if b > 0:
            b = max(b, MiB)
            if b < r:
                booked = b
    return r, booked, basis


# ---------------------------------------------------------------- worktree roots
_roots = {}


def fs_root(path):
    """Nearest ancestor holding a .git entry, while the path's ancestors still exist."""
    d, seen, root = os.path.normpath(path), [], None
    while d and d != "/" and len(seen) < 64:
        if d in _roots:
            root = _roots[d]
            break
        seen.append(d)
        if os.path.lexists(os.path.join(d, ".git")):
            root = d
            break
        d = os.path.dirname(d)
    for s in seen:
        _roots[s] = root
    return root


_tops = {}


def top_names(checkout):
    if checkout not in _tops:
        out = subprocess.run(["git", "-C", checkout, "ls-tree", "--name-only", "HEAD"], capture_output=True, text=True)
        _tops[checkout] = set(out.stdout.split())
    return _tops[checkout]


def strip_roots(sig, tops):
    def repl(m):
        p = m.group(1)
        root = fs_root(p)
        if root and root not in (HOME, os.path.join(HOME, "tmp")) and p.startswith(root + "/"):
            return p[len(root) + 1:]
        if root == p:
            return "."
        parts = p.split("/")
        for i in range(3, len(parts)):
            if parts[i] in tops:
                return "/".join(parts[i:])
        return p
    return PATH_RE.sub(repl, sig)


# ---------------------------------------------------------------- data
def load(db):
    db.row_factory = sqlite3.Row
    runs = [dict(r) for r in db.execute(
        "SELECT scope_id, repo, command_key, argv_preview, enqueued_at_ms, started_at_ms, ended_at_ms, wall_ms,"
        " oom_killed, terminated_by, booked_bytes, cap_bytes, reserve_basis, anon_peak_bytes, cgroup_peak_bytes FROM confine_runs")]
    ph = [dict(r) for r in db.execute(
        "SELECT signature, budget, started_at_ms, wall_ms, repo, command_key FROM confine_peak_history WHERE kind = 'confine'")]
    return runs, ph


def preview(sig):
    if sig.startswith(PFX):
        sig = sig[len(PFX):]
    out = []
    for ch in sig.replace("\x00", " "):
        if len(out) >= 240:
            out.append("...")
            break
        if ch in "\n\r\t":
            ch = " "
        elif ord(ch) < 32 or ord(ch) == 127:
            continue
        out.append(ch)
    return "".join(out).strip()


def bkind(basis):
    for prefix, name in (("pinned", "pinned"), ("estimate:family:oom", "family-oom"), ("estimate:family:", "family"),
                         ("estimate:oom-escalated", "own-oom-escalated"), ("estimate:", "own"), ("fallback", "fallback")):
        if basis.startswith(prefix):
            return name
    return basis.split(":")[0] or "?"


def main():
    db = sqlite3.connect("file:%s?mode=ro" % os.path.expanduser("~/.local/state/aira/confine.db"), uri=True)
    runs, ph = load(db)
    checkout = {}
    if len(sys.argv) > 1:
        for line in open(sys.argv[1]):
            rid, path = line.split()
            checkout.setdefault(rid, path.rstrip("/"))
    end = max(r["ended_at_ms"] for r in runs)
    since = end - 7 * 86400 * 1000

    # A run joins its peak-history row on (repo, start, wall); else the most common
    # signature recorded for its argv preview in its repo.
    exact, by_preview = {}, collections.defaultdict(list)
    for p in ph:
        key = (p["repo"] or "", p["started_at_ms"], p["wall_ms"])
        exact[key] = None if key in exact else p
        by_preview[(p["repo"] or "", preview(p["signature"]))].append(p)
    events = []
    for r in runs:
        if not r["started_at_ms"]:
            continue
        p = exact.get((r["repo"] or "", r["started_at_ms"], r["wall_ms"]))
        if p is not None:
            sig, key, budget = p["signature"], p["command_key"], p["budget"]
        else:
            cands = by_preview.get((r["repo"] or "", r["argv_preview"]), [])
            if not cands:
                continue
            sig = collections.Counter(c["signature"] for c in cands).most_common(1)[0][0]
            key = next(c["command_key"] for c in cands if c["signature"] == sig)
            budget = r["cap_bytes"] or None
        tops = top_names(checkout[r["repo"]]) if r["repo"] in checkout else set()
        norm = strip_roots(sig, tops) if len(sig) < 20000 else sig
        events.append(dict(run=r, sig=hash(sig), nsig=hash(norm), ck=key, repo=r["repo"] or "",
                           anon=r["anon_peak_bytes"] or 0, peak=r["cgroup_peak_bytes"] or 0,
                           oom=1 if (r["terminated_by"] == "oom" or r["oom_killed"]) else 0,
                           budget=budget, t_end=r["ended_at_ms"], t_adm=r["enqueued_at_ms"]))
    del exact, by_preview, ph

    def index(keyf):
        d = collections.defaultdict(list)
        for e in events:
            d[keyf(e)].append(e)
        for k in d:
            d[k].sort(key=lambda x: x["t_end"])
        return d, {k: [x["t_end"] for x in v] for k, v in d.items()}

    indexes = {name: index(f) for name, f in (("sig", lambda e: (e["repo"], e["sig"])),
                                              ("nsig", lambda e: (e["repo"], e["nsig"])),
                                              ("ck", lambda e: (e["repo"], e["ck"])))}

    def window(name, key, t):
        lst, ts = indexes[name][0].get(key, []), indexes[name][1].get(key, [])
        i = bisect.bisect_left(ts, t)
        return list(reversed(lst[max(0, i - 20):i]))

    week = [e for e in events if e["t_end"] >= since]
    gibh = lambda over, e: over * e["run"]["wall_ms"] / GiB / 3.6e6
    print("7 d runs replayed: %d" % len(week))
    table = collections.defaultdict(list)
    for e in week:
        table[bkind(e["run"]["reserve_basis"])].append(e)
    print("as recorded, by basis: n, OOM kills, GiB-h booked over the measured anon peak (clean runs)")
    for k, v in sorted(table.items(), key=lambda kv: -len(kv[1])):
        over = sum(gibh(e["run"]["booked_bytes"] - e["anon"], e) for e in v if e["anon"] and not e["oom"])
        print("  %-18s n=%6d oom=%4d over=%8.1f" % (k, len(v), sum(e["oom"] for e in v), over))

    raw = collections.Counter((e["repo"], e["sig"]) for e in week)
    norm = collections.Counter((e["repo"], e["nsig"]) for e in week)
    print("signatures: raw=%d normalised=%d; raw with >=3 runs=%d, normalised with >=3 runs=%d" % (
        len(raw), len(norm), sum(v >= 3 for v in raw.values()), sum(v >= 3 for v in norm.values())))

    def simulate(variant, agg="max"):
        out = []
        for e in week:
            r = e["run"]
            if r["reserve_basis"].startswith(("pinned", "reject")):
                continue
            own = stats(window("nsig" if variant == "a" else "sig", (e["repo"], e["nsig" if variant == "a" else "sig"]), e["t_adm"]))
            fam = stats(window("ck", (e["repo"], e["ck"]), e["t_adm"]), agg) if e["ck"] else None
            hint = r["cap_bytes"] if r["reserve_basis"].startswith("fallback") else GiB
            out.append((e,) + decide(own, fam, hint))
        return out

    def summarise(name, res):
        killed = sum(1 for e, c, b, _ in res if not e["oom"] and e["anon"] and e["anon"] > c)
        still = sum(1 for e, c, b, _ in res if e["oom"] and c <= e["run"]["cap_bytes"])
        over = sum(gibh(b - e["anon"], e) for e, c, b, _ in res if not e["oom"] and e["anon"])
        calibrated = sum(abs(b - e["run"]["booked_bytes"]) <= max(e["run"]["booked_bytes"] // 100, MiB) for e, c, b, _ in res)
        print("  %-24s n=%d booked-over=%7.1f GiB-h; clean runs killed=%4d; recorded OOMs still killed=%4d; booking as recorded within 1%%: %d" % (
            name, len(res), over, killed, still, calibrated))
        return over, killed + still

    print("replay, unpinned admitted runs:")
    base = summarise("current (family max)", simulate("cur"))
    for name, res in [("(a) strip worktree root", simulate("a"))] + [("(b) family p%d" % p, simulate("cur", p)) for p in (80, 90, 95)]:
        over, kills = summarise(name, res)
        print("      vs current: %+.1f GiB-h booked-over (%+.1f%%), %+d kills" % (over - base[0], 100.0 * (over - base[0]) / base[0], kills - base[1]))


if __name__ == "__main__":
    main()
