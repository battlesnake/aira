#!/usr/bin/env python3
"""AIRA-421: census of the job scopes in aira.slice, one JSON line per snapshot.

The collector behind E1 and E5-E16 of docs/plans/2026-12-26-cpu-weight-from-measurement.md.
Read-only: it opens cgroup files for reading and nothing else. A scope is identified by its
directory name (the job name plus its launch id); no command line is read or written.

  aira confine --name cpuw-census -- python3 -I docs/dev/aira-421-cpu-weight-census.py > census.jsonl

Replay the result with aira-421-cpu-weight-replay.py. Per scope: m = monotonic time of the
read (s), u = cpu.stat usage_usec, w = cpu.weight, p.some.total = CPU waiting (us); w or p is
null when unreadable.
"""

import argparse
import json
import os
import time


def read(path):
    try:
        with open(path) as f:
            return f.read()
    except OSError:
        return None


def usage(directory):
    for line in (read(directory + "/cpu.stat") or "").splitlines():
        if line.startswith("usage_usec "):
            return int(line.split()[1])
    return None


def pressure(path):
    for line in (read(path) or "").splitlines():
        if line.startswith("some "):
            return {"some": {"total": int(line.rsplit("total=", 1)[1])}}
    return None


def snapshot(slice_dir):
    scopes = {}
    for entry in os.scandir(slice_dir):
        if not entry.name.startswith(".aira-CONFINE-") or not entry.is_dir(follow_symlinks=False):
            continue
        now, used, weight = time.monotonic(), usage(entry.path), read(entry.path + "/cpu.weight")
        if used is None:
            continue  # the job ended between the listing and the read
        scopes[entry.name] = {
            "m": now,
            "u": used,
            "w": int(weight) if weight else None,
            "p": pressure(entry.path + "/cpu.pressure"),
        }
    return scopes


def main():
    uid = os.getuid()
    default = f"/sys/fs/cgroup/user.slice/user-{uid}.slice/user@{uid}.service/aira.slice"
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--slice", default=default)
    parser.add_argument("--interval", type=float, default=15)
    parser.add_argument("--count", type=int, default=41)
    args = parser.parse_args()
    start = time.monotonic()
    for i in range(args.count):
        time.sleep(max(0, start + i * args.interval - time.monotonic()))
        row = {
            "i": i,
            "t": time.time(),
            "load": os.getloadavg()[0],
            "host": pressure("/proc/pressure/cpu"),
            "slice": {"u": usage(args.slice), "p": pressure(args.slice + "/cpu.pressure")},
            "scopes": snapshot(args.slice),
        }
        print(json.dumps(row), flush=True)


if __name__ == "__main__":
    main()
