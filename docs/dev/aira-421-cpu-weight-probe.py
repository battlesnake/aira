#!/usr/bin/env python3
"""AIRA-421: a small server-like load that measures how late it gets a CPU.

  handler  sleep 10 ms, then 2 ms of work (E2, E3, S5a). Starved, it asks for less.
  fixed    2 ms of work due every 10 ms on a fixed timetable, whether or not the last piece has
           finished (S5b). Starved, it falls behind and catches up.

Run it only under `aira confine`: it reads its own scope's counters. It writes no cgroup file;
its weight comes from the environment of its own launch (docs/plans/2026-12-26-cpu-weight-from-
measurement.md, section 8). With 350 standing for ten times the ambient weight and 35 for the
ambient weight on the day:

  S5a  AIRA_CONFINE_CPUWEIGHT_START=350 AIRA_CONFINE_CPUWEIGHT_FLOOR=350 \\
         aira confine --name cpuw-s5a -- python3 -I docs/dev/aira-421-cpu-weight-probe.py handler --seconds 1260
       and once more with `aira confine --service`
  S5b  AIRA_CONFINE_CPUWEIGHT_START=350 AIRA_CONFINE_CPUWEIGHT_FLOOR=35 AIRA_CONFINE_CPUWEIGHT_SCHEDULE=60s:35 \\
         aira confine --name cpuw-s5b -- python3 -I docs/dev/aira-421-cpu-weight-probe.py fixed --spin 20 --seconds 600

One JSON line per window: own weight, use and wait (cores and share of wall time, as in the
daemon's lines), pieces of work done, and lateness in ms: from when a piece was due to when it
started. For the handler, a piece is due when its sleep ends.
"""

import argparse
import json
import sys
import time

PERIOD, WORK = 0.010, 0.002


def own_scope():
    with open("/proc/self/cgroup") as f:
        path = f.read().strip().rsplit("::", 1)[1]
    if "/.aira-CONFINE-" not in path:
        sys.exit("refused: not running in an aira confine scope")
    return "/sys/fs/cgroup" + path


def counters(scope):
    """usage_usec, some total (None without PSI), weight."""
    with open(scope + "/cpu.stat") as f:
        used = next(int(line.split()[1]) for line in f if line.startswith("usage_usec "))
    try:
        with open(scope + "/cpu.pressure") as f:
            waited = next(int(line.rsplit("total=", 1)[1]) for line in f if line.startswith("some "))
    except OSError:
        waited = None
    with open(scope + "/cpu.weight") as f:
        return used, waited, int(f.read())


def burn(cpu_seconds):
    start = time.thread_time()
    while time.thread_time() - start < cpu_seconds:
        pass


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("mode", choices=("handler", "fixed"))
    parser.add_argument("--seconds", type=float, default=120, help="run time after the spin")
    parser.add_argument("--window", type=float, default=30)
    parser.add_argument("--spin", type=float, default=0, help="seconds of flat-out CPU first")
    args = parser.parse_args()

    scope, begin = own_scope(), time.monotonic()
    while time.monotonic() - begin < args.spin:
        pass
    end = time.monotonic() + args.seconds
    due = time.monotonic()
    while (window := time.monotonic()) < end:
        used, waited, _ = counters(scope)
        late = []
        while time.monotonic() - window < args.window:
            due = due + PERIOD if args.mode == "fixed" else time.monotonic() + PERIOD
            time.sleep(max(0, due - time.monotonic()))
            late.append((time.monotonic() - due) * 1e3)
            burn(WORK)
        seconds = time.monotonic() - window
        used_now, waited_now, weight = counters(scope)
        late.sort()
        print(json.dumps({
            "at_s": round(window - begin, 1),
            "weight": weight,
            "use": round((used_now - used) / 1e6 / seconds, 3),
            "wait": None if waited is None or waited_now is None else round((waited_now - waited) / 1e6 / seconds, 3),
            "pieces": len(late),
            "late_mean_ms": round(sum(late) / len(late), 2),
            "late_p50_p95_p99_ms": [round(late[int(q * len(late))], 2) for q in (0.5, 0.95, 0.99)],
        }), flush=True)


if __name__ == "__main__":
    main()
