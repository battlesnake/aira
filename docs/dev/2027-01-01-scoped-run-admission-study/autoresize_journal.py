#!/usr/bin/env python3
"""Scoped-run admission study (2027-01-01): what auto-resize already does to idle CPU slots,
from the daemon journal, joined to aitest parents in aira's own confine.db (read-only).
Prints aggregates only.

usage:
  journalctl --user -u aira-daemon -o short-unix --since "7 days ago" --grep 'auto-resize: cpu-' > ~/tmp/ar.log
  python3 -I autoresize_journal.py ~/tmp/ar.log

Parents are linked to their workers as in slot_move.py (supervisor pid plus time span).
"""
import collections
import os
import re
import sqlite3
import sys

LINE = re.compile(r"^(\d+\.\d+) .*auto-resize: cpu-(downgrade|rebound) scope=(\S+) old_cpu=(\d+) new_cpu=(\d+) cpu_rate=([0-9.]+)")


def q(xs, p):
    if not xs:
        return float("nan")
    xs = sorted(xs)
    return xs[min(len(xs) - 1, max(0, int(round(p / 100.0 * (len(xs) - 1)))))]


def pid_of(scope_id):
    if not scope_id.startswith("CONFINE-"):
        return None
    parts = scope_id[8:].split("@", 1)[0].rsplit("-", 2)
    try:
        return int(parts[1])
    except (IndexError, ValueError):
        return None


def main():
    down, rebound, rates = {}, collections.defaultdict(list), []
    for line in open(sys.argv[1]):
        m = LINE.match(line)
        if not m:
            continue
        at, scope = float(m.group(1)) * 1000, m.group(3)
        if m.group(2) == "downgrade":
            down.setdefault(scope, at)
        else:
            rebound[scope].append(at)
            rates.append(float(m.group(6)))
    if not down:
        print("no cpu-downgrade lines: unevaluated")
        return
    print("scopes cpu-downgraded=%d, of them rebounded=%d (%.1f%%); rebound cpu_rate p10=%.2f p50=%.2f p90=%.2f" % (
        len(down), sum(1 for s in down if s in rebound), 100.0 * sum(1 for s in down if s in rebound) / len(down),
        q(rates, 10), q(rates, 50), q(rates, 90)))
    workers = [s for s in down if "aitest-w" in s]
    print("of them aitest workers=%d, rebounded=%d" % (len(workers), sum(1 for s in workers if s in rebound)))
    # Admitted at 0 slots: the first rebound comes before any downgrade (a later
    # downgrade, the job idle again, does not make it a downgraded scope).
    admitted_zero = [s for s in rebound if s not in down or min(rebound[s]) < down[s]]
    print("scopes whose first cpu line is a rebound (admitted at 0 slots, AIRA-449): %d" % len(admitted_zero))

    first = min(down.values())
    db = sqlite3.connect("file:%s?mode=ro" % os.path.expanduser("~/.local/state/aira/confine.db"), uri=True)
    runs = db.execute("SELECT scope_id, started_at_ms, ended_at_ms, cpu_reserved, wall_ms FROM confine_runs "
                      "WHERE ended_at_ms > ? AND started_at_ms > ?", (first, first)).fetchall()
    by_pid = collections.defaultdict(list)
    for run in runs:
        pid = pid_of(run[0])
        if pid is not None and "aitest-w" not in run[0]:
            by_pid[pid].append(run)
    parents = {}
    for scope_id, at, waited in db.execute(
            "SELECT scope_id, decided_at_ms, waited_ms FROM confine_admit_observations "
            "WHERE is_worker = 1 AND decision = 'granted' AND decided_at_ms > ?", (first,)):
        enqueued = at - waited
        for run in by_pid.get(pid_of(scope_id), ()):
            if run[1] - 2000 <= enqueued <= run[2] + 2000:
                parents[run[0]] = run
                break
    holding = [r for r in parents.values() if r[3] >= 1]
    downgraded = [r for r in holding if r[0] in down]
    long_lived = [r for r in holding if r[4] >= 330000]
    delay = [down[r[0]] - r[1] for r in downgraded]
    print("slot-holding parents=%d, cpu-downgraded=%d (%.0f%%); living >=330 s=%d, of them downgraded=%d" % (
        len(holding), len(downgraded), 100.0 * len(downgraded) / max(1, len(holding)),
        len(long_lived), sum(1 for r in long_lived if r[0] in down)))
    print("downgrade after the parent's grant (s): p10=%.0f p50=%.0f p90=%.0f; downgraded parents that rebounded=%d" % (
        q(delay, 10) / 1e3, q(delay, 50) / 1e3, q(delay, 90) / 1e3, sum(1 for r in downgraded if r[0] in rebound)))
    print("0-slot parents=%d" % sum(1 for r in parents.values() if r[3] == 0))


if __name__ == "__main__":
    main()
