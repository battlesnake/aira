#!/usr/bin/env python3
"""Scoped-run admission study (2027-01-01): the share of aira.slice CPU that no recorded run
owns. The daemon samples the slice's cumulative CPU once a minute (confine_memory_samples,
AIRA-442); each run records its own CPU (confine_runs). Before AIRA-449 an aitest worker's
scope recorded none, so its CPU is in the slice figure and in no run. Reads aira's own
confine.db read-only; prints aggregates only.

usage: python3 -I worker_cpu_share.py

A run that overlaps the sampled window counts in proportion to the overlap of its wall.
"""
import os
import sqlite3


def main():
    db = sqlite3.connect("file:%s?mode=ro" % os.path.expanduser("~/.local/state/aira/confine.db"), uri=True)
    samples = db.execute("SELECT at_ms, slice_cpu_usage_usec FROM confine_memory_samples "
                         "WHERE slice_cpu_usage_usec IS NOT NULL ORDER BY at_ms").fetchall()
    if len(samples) < 2:
        print("unevaluated: fewer than two slice CPU samples")
        return
    t0, t1 = samples[0][0], samples[-1][0]
    slice_us = sum(b[1] - a[1] for a, b in zip(samples, samples[1:]) if b[1] >= a[1])
    owned = 0.0
    unknown = 0
    for start, end, user, system in db.execute(
            "SELECT started_at_ms, ended_at_ms, cpu_user_us, cpu_sys_us FROM confine_runs "
            "WHERE started_at_ms > 0 AND ended_at_ms > ? AND started_at_ms < ?", (t0, t1)):
        if user is None or system is None:
            unknown += 1
            continue
        share = 1.0 if end <= start else max(0, min(end, t1) - max(start, t0)) / (end - start)
        owned += (user + system) * share
    print("window %.1f h: slice %.1f CPU-h, recorded runs %.1f CPU-h (%d runs without CPU), no owner %.1f CPU-h (%.1f%%)" % (
        (t1 - t0) / 3.6e6, slice_us / 3.6e9, owned / 3.6e9, unknown, (slice_us - owned) / 3.6e9,
        100.0 * (slice_us - owned) / slice_us))


if __name__ == "__main__":
    main()
