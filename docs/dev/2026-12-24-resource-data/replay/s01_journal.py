#!/usr/bin/env python3
"""Parse the aira-daemon journal (streamed from stdin) into a slice-ceiling time series and event counts.
Input: journalctl --user -u aira-daemon.service --no-pager -o short-unix
Outputs ceiling.tsv (ts, state, effective, configured, sliceAnon, memAvailable, bound, reserveMax, freeMin, memTotal)."""
import sys, re, os, collections
out = os.path.dirname(os.path.abspath(__file__))
rx = re.compile(r"slice ceiling (throttled|unthrottled) \((\w+)\): (\d+) effective / (\d+) configured, sliceAnon=(\d+) MemAvailable=(\d+)(?: bound-by=(\S+))?(?: reserveMax=(\d+))?(?: freeMin=(\d+))?(?: memTotal=(\d+))?")
counts = collections.Counter()
first = last = None
n = 0
with open(os.path.join(out, "ceiling.tsv"), "w") as f:
    f.write("ts\tstate\tmode\teffective\tconfigured\tslice_anon\tmem_available\tbound\treserve_max\tfree_min\tmem_total\n")
    for line in sys.stdin:
        sp = line.find(" ")
        try: ts = float(line[:sp])
        except ValueError: continue
        if first is None: first = ts
        last = ts
        if "small-lane grant" in line: counts["small-lane grant"] += 1
        elif "auto-resize: ram-decay" in line: counts["auto-resize ram-decay"] += 1
        elif "auto-resize: ram-rebound" in line: counts["auto-resize ram-rebound"] += 1
        elif "auto-resize: cpu-downgrade" in line: counts["auto-resize cpu-downgrade"] += 1
        elif "auto-resize: cpu-rebound" in line: counts["auto-resize cpu-rebound"] += 1
        elif "auto-resize:" in line: counts["auto-resize other"] += 1
        elif "watchdog trip" in line: counts["watchdog trip"] += 1
        elif "fairness-freeze hold" in line: counts["freeze hold"] += 1
        elif "confine history read failed" in line: counts["history read timeout"] += 1
        elif "pinned-job charge discount" in line: counts["start: " + line.split("aira daemon: ")[-1].strip()] += 1
        elif "CPU admission ceiling" in line: counts["start: " + line.split("aira daemon: ")[-1].strip()] += 1
        elif "small-job lane" in line: counts["start: " + line.split("aira daemon: ")[-1].strip()] += 1
        m = rx.search(line)
        if m:
            f.write("%.3f\t%s\n" % (ts, "\t".join(x or "" for x in m.groups())))
            n += 1
import time
print("journal span", time.strftime("%Y-%m-%d %H:%M", time.gmtime(first)), "->", time.strftime("%Y-%m-%d %H:%M", time.gmtime(last)), "UTC; ceiling lines", n)
for k, v in sorted(counts.items()): print("%8d  %s" % (v, k))
