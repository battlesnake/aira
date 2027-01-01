#!/usr/bin/env python3
"""Scoped-run admission study (2027-01-01): what moving an idle aitest parent's CPU slot
to its first worker could free. Reads aira's own confine.db read-only and prints
aggregates only (no command line, path or session).

usage: python3 -I slot_move.py [DAYS]   (default 7)

Before AIRA-449 a worker lease names its parent nowhere in the store, so a worker is linked
to the parent run whose supervisor pid its scope id carries and whose run spans the worker's
enqueue (2 s slack). From AIRA-449 confine_worker_runs records the parent exactly
(remeasure.py uses that).
"""
import collections
import os
import sqlite3
import sys
import time

DAY = 86400 * 1000


def q(xs, p):
    if not xs:
        return float("nan")
    xs = sorted(xs)
    return xs[min(len(xs) - 1, max(0, int(round(p / 100.0 * (len(xs) - 1)))))]


def pq(xs, scale=1.0):
    if not xs:
        return "n=0"
    return "n=%d p50=%.1f p80=%.1f p95=%.1f sum=%.1f" % (len(xs), q(xs, 50) / scale, q(xs, 80) / scale, q(xs, 95) / scale, sum(xs) / scale)


def pid_of(scope_id):
    if not scope_id.startswith("CONFINE-"):
        return None
    parts = scope_id[8:].split("@", 1)[0].rsplit("-", 2)
    try:
        return int(parts[1])
    except (IndexError, ValueError):
        return None


def main():
    days = float(sys.argv[1]) if len(sys.argv) > 1 else 7.0
    db = sqlite3.connect("file:%s?mode=ro" % os.path.expanduser("~/.local/state/aira/confine.db"), uri=True)
    now = int(time.time() * 1000)
    t0 = now - int(days * DAY)
    runs = db.execute(
        "SELECT scope_id, started_at_ms, ended_at_ms, wall_ms, cpu_reserved, cpu_user_us, cpu_sys_us "
        "FROM confine_runs WHERE ended_at_ms > ? AND started_at_ms > 0", (t0 - DAY,)).fetchall()
    by_pid = collections.defaultdict(list)
    for run in runs:
        pid = pid_of(run[0])
        if pid is not None and "aitest-w" not in run[0]:
            by_pid[pid].append(run)
    links = collections.defaultdict(list)
    for scope_id, at, waited in db.execute(
            "SELECT scope_id, decided_at_ms, waited_ms FROM confine_admit_observations "
            "WHERE is_worker = 1 AND decision = 'granted' AND decided_at_ms > ?", (t0,)):
        enqueued = at - waited
        for run in by_pid.get(pid_of(scope_id), ()):
            if run[1] - 2000 <= enqueued <= run[2] + 2000:
                links[run[0]].append((enqueued, at, waited))
                break
    parent = {run[0]: run for run in runs}
    parents = [(parent[s], sorted(ws)) for s, ws in links.items()]
    holding = [(r, ws) for r, ws in parents if r[4] >= 1]
    print("window %.1f d: parents with workers=%d, holding a CPU slot=%d (%.1f%%)" % (
        days, len(parents), len(holding), 100.0 * len(holding) / max(1, len(parents))))

    first = lambda group: sum(ws[0][2] for _, ws in group) / 3600e3 / days
    zero = [(r, ws) for r, ws in parents if r[4] == 0]
    total = first(parents)
    print("first-worker wait h/day: all=%.1f behind 0-slot parents=%.1f (%.1f%%) behind slot-holding parents=%.1f" % (
        total, first(zero), 100.0 * first(zero) / max(total, 1e-9), first(holding)))
    all_workers = sum(w[2] for _, ws in parents for w in ws) / 3600e3 / days
    print("all worker wait h/day=%.1f (first workers %.0f%%)" % (all_workers, 100.0 * total / max(all_workers, 1e-9)))
    single = [(r, ws) for r, ws in parents if len(ws) == 1]
    print("single-worker parents first-worker wait (s):", pq([ws[0][2] for _, ws in single], 1000.0))

    for cap in (None, 180, 210, 330):
        freed = 0.0
        for r, ws in holding:
            end = r[2] if cap is None else min(r[2], r[1] + cap * 1000)
            freed += max(0, end - ws[0][0])
        print("slot-h/day idle in slot-holding parents from first-worker enqueue to %s: %.1f" % (
            "parent end" if cap is None else "min(end, grant+%ds)" % cap, freed / 3600e3 / days))

    for label, group in (("slot-holding", holding), ("0-slot", zero)):
        cores = [(r[5] + r[6]) / 1000.0 / r[3] for r, _ in group if r[5] is not None and r[6] is not None and r[3] > 0]
        print("%s parents n=%d: average cores >=0.10 %.1f%%, >=0.25 %.1f%%" % (
            label, len(cores), 100.0 * sum(c >= 0.10 for c in cores) / max(1, len(cores)),
            100.0 * sum(c >= 0.25 for c in cores) / max(1, len(cores))))

    events = sorted([(ws[0][0], 1, r[1]) for r, ws in holding] + [(r[2], -1, r[1]) for r, ws in holding])
    live, most, most_old = [], 0, 0
    for t, d, granted in events:
        if d == 1:
            live.append(granted)
        elif granted in live:
            live.remove(granted)
        if len(live) > most:
            most, most_old = len(live), sum(1 for g in live if t - g >= 330000)
    print("most slot-holding parents at once after their first worker asked: %d (%d already older than 330 s)" % (most, most_old))


if __name__ == "__main__":
    main()
