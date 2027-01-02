#!/usr/bin/env python3
"""Scoped-run admission study (2027-01-01), for docs/plans/2027-01-01-zero-slot-rebook.md
section 4: jobs admitted at 0 CPU slots in the last 7 days, how many ran at once, and how
many averaged 0.25 cores or more over their life (auto-resize's rebound threshold). Reads
aira's own confine.db read-only; prints aggregates only.

usage: python3 -I zero_slot_jobs.py
"""
import os
import sqlite3
import time


def most_at_once(runs):
    events = sorted([(r[0], 1) for r in runs] + [(r[1], -1) for r in runs])
    live = most = 0
    for _, d in events:
        live += d
        most = max(most, live)
    return most


def main():
    db = sqlite3.connect("file:%s?mode=ro" % os.path.expanduser("~/.local/state/aira/confine.db"), uri=True)
    since = int(time.time() * 1000) - 7 * 86400 * 1000
    runs = db.execute("SELECT started_at_ms, ended_at_ms, wall_ms, cpu_user_us, cpu_sys_us FROM confine_runs "
                      "WHERE started_at_ms > 0 AND ended_at_ms > ? AND cpu_reserved = 0 AND parent_scope_id = ''",
                      (since,)).fetchall()
    busy = [r for r in runs if r[3] is not None and r[4] is not None and r[2] > 0 and (r[3] + r[4]) / 1000.0 / r[2] >= 0.25]
    print("jobs admitted at 0 slots in 7 d: %d (%.0f a day), at most %d at once; averaging >=0.25 cores: %d (%.1f%%), at most %d at once" % (
        len(runs), len(runs) / 7.0, most_at_once(runs), len(busy), 100.0 * len(busy) / max(1, len(runs)), most_at_once(busy)))


if __name__ == "__main__":
    main()
