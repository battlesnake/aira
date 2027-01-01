#!/usr/bin/env python3
"""Scoped-run admission study (2027-01-01): the one-week re-measure on the new baseline
(AIRA-438's extra lane slots plus AIRA-449) and its decision rule. Reads aira's own
confine.db read-only; prints aggregates only and, last, one `decision:` line.

usage:
  journalctl --user -u aira-daemon -o short-unix --since "7 days ago" --grep 'auto-resize: cpu-' > ~/tmp/ar.log
  python3 -I remeasure.py [--days 7] [--journal ~/tmp/ar.log] [--db PATH]

The baseline starts at the first recorded worker lease (confine_worker_runs exists from
AIRA-449). Workers are linked to parents exactly: an admission record's worker scope id ->
confine_worker_runs.parent_scope_id -> confine_runs.scope_id.

Decision rule (docs/dev/2027-01-01-scoped-run-admission-study.md, "Re-measure"):
  unevaluated  fewer than 6.5 days on the baseline; or fewer than 90% of granted workers
               have an ended-lease row, or fewer than 90% of those rows carry CPU; or
               the slice's CPU and the recorded run plus worker CPU differ by more than 5%.
  revisit-idle-rule
               more than 25% of the runs admitted at 0 CPU slots re-booked (the history that
               called them idle is wrong for them; before AIRA-449, 11.5% of them averaged
               0.25 cores or more over their life), or more than 50% of aitest parents now
               hold a slot (the idle rule flipped as their walls shrank; 37% before).
  build-charge-once
               first-worker wait behind parents that hold a slot is at least 10 h/day AND
               the single-worker parents' first-worker wait p50 is at least 30 s.
  do-not-build otherwise.
"""
import argparse
import collections
import os
import re
import sqlite3
import time

DAY = 86400 * 1000
REBOUND = re.compile(r"^(\d+\.\d+) .*auto-resize: cpu-(downgrade|rebound) scope=(\S+) old_cpu=(\d+) new_cpu=(\d+)")


def q(xs, p):
    if not xs:
        return float("nan")
    xs = sorted(xs)
    return xs[min(len(xs) - 1, max(0, int(round(p / 100.0 * (len(xs) - 1)))))]


def rebooked_scopes(zero, journal_lines, t0):
    """The runs admitted at 0 slots that booked again: every one with a cpu-rebound line
    after t0. A lease admitted at 0 can be downgraded only after it has rebounded, so a
    later downgrade (the job went idle again) does not undo the re-book."""
    up = set()
    for line in journal_lines:
        m = REBOUND.match(line)
        if m and m.group(2) == "rebound" and float(m.group(1)) * 1000 >= t0:
            up.add(m.group(3))
    return [s for s in zero if s in up]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--days", type=float, default=7.0)
    ap.add_argument("--journal")
    ap.add_argument("--db", default="~/.local/state/aira/confine.db")
    args = ap.parse_args()
    db = sqlite3.connect("file:%s?mode=ro" % os.path.expanduser(args.db), uri=True)
    now = int(time.time() * 1000)
    try:
        (baseline,) = db.execute("SELECT MIN(ended_at_ms) FROM confine_worker_runs").fetchone()
    except sqlite3.OperationalError:
        baseline = None
    if baseline is None:
        print("decision: unevaluated: no worker lease recorded yet (AIRA-449 not installed)")
        return
    t0 = max(now - int(args.days * DAY), baseline)
    days = (now - t0) / DAY
    print("window %.2f d from %s" % (days, time.strftime("%Y-%m-%d %H:%M", time.localtime(t0 / 1000))))
    reasons = []
    if days < 6.5:
        reasons.append("only %.1f days on the baseline" % days)

    # Worker leases: coverage and CPU.
    granted, enqueued = {}, {}
    for s, at, waited in db.execute("SELECT scope_id, decided_at_ms, waited_ms FROM confine_admit_observations "
                                    "WHERE is_worker = 1 AND decision = 'granted' AND decided_at_ms >= ?", (t0,)):
        granted[s], enqueued[s] = waited, at - waited
    workers = {row[0]: row for row in db.execute(
        "SELECT scope_id, parent_scope_id, ended_at_ms, wall_ms, cpu_usec FROM confine_worker_runs WHERE ended_at_ms >= ?", (t0,))}
    matched = [s for s in granted if s in workers]
    with_cpu = [s for s in matched if workers[s][4] is not None]
    coverage = len(matched) / max(1, len(granted))
    cpu_share = len(with_cpu) / max(1, len(matched))
    print("worker grants=%d with an ended-lease row=%d (%.1f%%), of them with CPU=%d (%.1f%%)" % (
        len(granted), len(matched), 100 * coverage, len(with_cpu), 100 * cpu_share))
    if coverage < 0.9 or cpu_share < 0.9:
        reasons.append("worker CPU is recorded for too few workers")

    # CPU closure: slice against runs plus workers.
    samples = db.execute("SELECT at_ms, slice_cpu_usage_usec FROM confine_memory_samples "
                         "WHERE slice_cpu_usage_usec IS NOT NULL AND at_ms >= ? ORDER BY at_ms", (t0,)).fetchall()
    if len(samples) >= 2:
        s0, s1 = samples[0][0], samples[-1][0]
        slice_us = sum(b[1] - a[1] for a, b in zip(samples, samples[1:]) if b[1] >= a[1])
        runs_us = 0.0
        for start, end, user, system in db.execute(
                "SELECT started_at_ms, ended_at_ms, cpu_user_us, cpu_sys_us FROM confine_runs WHERE started_at_ms > 0 "
                "AND ended_at_ms > ? AND started_at_ms < ? AND cpu_user_us IS NOT NULL AND cpu_sys_us IS NOT NULL", (s0, s1)):
            runs_us += (user + system) * (1.0 if end <= start else max(0, min(end, s1) - max(start, s0)) / (end - start))
        workers_us = 0.0
        for _, _, end, wall, cpu in workers.values():
            if cpu is None or end > s1:
                continue
            start = end - wall if wall else end
            workers_us += cpu * (1.0 if end <= start else max(0, end - max(start, s0)) / (end - start))
        gap = (slice_us - runs_us - workers_us) / slice_us
        print("slice %.1f CPU-h, runs %.1f, workers %.1f, no owner %.1f%%" % (
            slice_us / 3.6e9, runs_us / 3.6e9, workers_us / 3.6e9, 100 * gap))
        if abs(gap) > 0.05:
            reasons.append("slice CPU and recorded CPU differ by %.1f%%" % (100 * gap))
    else:
        reasons.append("no slice CPU samples")

    # First-worker wait by the parent's CPU booking.
    parents = {row[0]: row for row in db.execute(
        "SELECT scope_id, cpu_reserved FROM confine_runs WHERE started_at_ms > 0 AND ended_at_ms >= ?", (t0,))}
    by_parent = collections.defaultdict(list)
    for s in matched:
        parent = workers[s][1]
        if parent in parents:
            by_parent[parent].append((enqueued[s], granted[s]))
    first = {p: min(ws)[1] for p, ws in by_parent.items()}
    holding = [p for p in first if parents[p][1] >= 1]
    hold_h = sum(first[p] for p in holding) / 3600e3 / days
    all_h = sum(first.values()) / 3600e3 / days
    single = [first[p] / 1000.0 for p, ws in by_parent.items() if len(ws) == 1]
    hold_share = len(holding) / max(1, len(first))
    print("parents with workers=%d, holding a slot=%d (%.1f%%); first-worker wait h/day all=%.1f behind slot-holding=%.1f; single-worker p50=%.1f s p80=%.1f s" % (
        len(first), len(holding), 100 * hold_share, all_h, hold_h, q(single, 50), q(single, 80)))

    # Leases admitted at 0 slots that re-booked (needs the journal).
    rebook = None
    if args.journal:
        zero = [s for (s,) in db.execute("SELECT scope_id FROM confine_runs WHERE started_at_ms >= ? AND cpu_reserved = 0 "
                                         "AND parent_scope_id = ''", (t0,))]
        with open(os.path.expanduser(args.journal)) as journal:
            rebooked = rebooked_scopes(zero, journal, t0)
        rebook = len(rebooked) / max(1, len(zero))
        print("runs admitted at 0 slots=%d, re-booked=%d (%.1f%%)" % (len(zero), len(rebooked), 100 * rebook))
    else:
        print("runs admitted at 0 slots that re-booked: unevaluated (no --journal)")

    if reasons:
        print("decision: unevaluated: " + "; ".join(reasons))
    elif (rebook is not None and rebook > 0.25) or hold_share > 0.50:
        print("decision: revisit-idle-rule")
    elif hold_h >= 10 and q(single, 50) >= 30:
        print("decision: build-charge-once")
    else:
        print("decision: do-not-build")


if __name__ == "__main__":
    main()
