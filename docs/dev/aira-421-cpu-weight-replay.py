#!/usr/bin/env python3
"""AIRA-421: the stage 2 entry figures of docs/plans/2026-12-26-cpu-weight-from-measurement.md
(section 8), per candidate signal, from either input:

  the daemon's log lines (classes are the ones the daemon logged)
    journalctl --user -u aira-daemon -o cat --since '48 hours ago' | grep cpu-weight > lines.txt
  a census file from aira-421-cpu-weight-census.py (the rule of section 4 is replayed here,
    every job starting light; the weights in the record never responded to it)

  aira confine --name cpuw-replay -- python3 -I docs/dev/aira-421-cpu-weight-replay.py FILE

Figures are printed beside their criterion; no verdict is drawn. Conventions:
  - CPU used in an interval is charged to the class the job had after that pass.
  - S3 divides by the time a job was observed, at least 10 minutes, so that one change in a
    short job does not read as dozens per hour (its basis is counts per 10 minutes).
  - The log prints rates to 0.01, so sums over many idle jobs carry that rounding.
  - An interval without a CPU rate is left out of every sum and counted below the table.
    One without a waiting rate is also left out of S2 and the 5-core window for "demand",
    which did not judge it: the class it carries is an old one, or the "light" of first sight.
"""

import argparse
import collections
import datetime
import json
import re
import sys

SIGNALS = ("use", "demand")
PASS_SECONDS = 30
Row = collections.namedtuple("Row", "seconds use wait weight worker cls")  # rates and weight: None = unevaluated
Change = collections.namedtuple("Change", "index scope signal to weight")
Data = collections.namedtuple("Data", "passes changes summaries")

LINE = re.compile(r"(\d{4}/\d\d/\d\d \d\d:\d\d:\d\d) aira daemon: cpu-weight \(observe\): (sample|would set|summary) (.*)")
WORKER = re.compile(r"CONFINE-aitest-w\d+-")


def number(text):
    return None if text == "unevaluated" else float(text)


def from_log(lines):
    passes, changes, summaries, last = [], [], [], {}
    pass_at = None
    for line in lines:
        match = LINE.search(line)
        if not match:
            continue
        at = datetime.datetime.strptime(match[1], "%Y/%m/%d %H:%M:%S")
        f = dict(field.split("=", 1) for field in match[3].split())
        if match[2] == "summary":
            summaries.append({k: int(v) for k, v in f.items()})
        elif match[2] == "would set":
            if passes:  # else the file starts in the middle of a pass
                changes.append(Change(len(passes) - 1, f["scope"], f["signal"], f["to"], number(f["actual"])))
        else:
            # A scope has one sample line a pass; a pass is logged in one burst.
            if pass_at is None or (at - pass_at).total_seconds() > 10 or f["scope"] in passes[-1]:
                passes.append({})
                pass_at = at
            worker = f["worker"] == "1"
            seconds = (at - last[f["scope"]]).total_seconds() if f["scope"] in last else PASS_SECONDS
            last[f["scope"]] = at
            passes[-1][f["scope"]] = Row(
                seconds, number(f["use"]), number(f["wait"]), number(f["actual"]), worker,
                None if worker else {"use": f["by_use"], "demand": f["by_demand"]},
            )
    return Data(passes, changes, summaries)


def step(cls, quiet, signal, bar, use):
    """The daemon's rule for one judged pass (cpuWeightClass.step)."""
    if cls == "light":
        return ("heavy" if signal >= bar else "light"), 0
    if use >= 0.15:
        return "heavy", 0
    return ("heavy", quiet + 1) if quiet + 1 < 4 else ("light", 0)


def from_census(lines):
    snaps = [json.loads(line) for line in lines if line.strip()]
    spacing = (snaps[-1]["t"] - snaps[0]["t"]) / max(1, len(snaps) - 1)
    snaps = snaps[:: max(1, round(PASS_SECONDS / spacing))]
    passes, changes, state = [], [], {}
    for before, after in zip(snaps, snaps[1:]):
        rows = {}
        for scope, y in after["scopes"].items():
            x = before["scopes"].get(scope)
            if "CONFINE" not in scope or not x or y["m"] <= x["m"] or y["u"] < x["u"]:
                continue
            seconds = y["m"] - x["m"]
            use, wait = (y["u"] - x["u"]) / 1e6 / seconds, None
            if x["p"] and y["p"]:
                wait = (y["p"]["some"]["total"] - x["p"]["some"]["total"]) / 1e6 / seconds
            worker, classes = bool(WORKER.search(scope)), None
            if not worker:
                classes = {}
                for signal, value, bar in (("use", use, 0.20), ("demand", None if wait is None else use + wait, 0.40)):
                    cls, quiet = state.get((scope, signal), ("light", 0))
                    new, quiet = (cls, 0) if value is None else step(cls, quiet, value, bar, use)
                    state[scope, signal] = new, quiet
                    classes[signal] = new
                    if new != cls:
                        changes.append(Change(len(passes), scope, signal, new, y["w"]))
            rows[scope] = Row(seconds, use, wait, y["w"], worker, classes)
        passes.append(rows)
    return Data(passes, changes, [])


def quantile(values, q):
    values = sorted(values)
    return values[min(len(values) - 1, int(q * len(values)))] if values else None


def show(value, spec=".2f"):
    return "-" if value is None else format(value, spec)


def figures(data, signal, servers):
    changes = [c for c in data.changes if c.signal == signal]
    observed, light_cpu, all_cpu, light_wait = collections.Counter(), 0.0, 0.0, 0.0
    busy_passes, shares = 0, []
    for rows in data.passes:
        used = heavy_used = 0.0
        demoted = 0  # heavy jobs plus workers: the scopes that would share at weight 10
        for scope, row in rows.items():
            if row.worker:
                demoted += 1
            else:
                observed[scope] += row.seconds
                demoted += row.cls[signal] == "heavy"
            if row.use is None:
                continue
            used += row.use
            if row.worker or (signal == "demand" and row.wait is None):
                continue
            all_cpu += row.use * row.seconds
            if row.cls[signal] == "heavy":
                heavy_used += row.use
                continue
            light_cpu += row.use * row.seconds
            if row.wait is not None and row.weight is not None and row.weight < 100:
                light_wait += row.wait * row.seconds
        busy_passes += heavy_used >= 5
        if demoted and used:
            shares.append(used / demoted)
    per_job = collections.Counter(c.scope for c in changes)
    rates = [per_job[s] / (max(seconds, 600) / 3600) for s, seconds in observed.items()]
    server = [c for c in changes if c.to == "heavy" and servers.search(c.scope)]
    promoted = [c for c in changes if c.to == "light"]
    heavy_at = {(c.scope, c.index) for c in changes if c.to == "heavy"}
    back = sum(any((c.scope, c.index + n) in heavy_at for n in (1, 2)) for c in promoted)
    return [
        ("window: passes with heavy jobs at >= 5 cores", ">= 240", str(busy_passes)),
        ("S1 server to=heavy at weight >= 100", "0", str(sum(c.weight is not None and c.weight >= 100 for c in server))),
        ("S1 server to=heavy below 100", "advisory", str(sum(c.weight is not None and c.weight < 100 for c in server))),
        ("S1 server to=heavy, weight unread", "advisory", str(sum(c.weight is None for c in server))),
        ("S2 CPU of light jobs, % of non-worker CPU", "<= 10", show(100 * light_cpu / all_cpu if all_cpu else None, ".1f")),
        ("S3 changes per job-hour, 90th percentile", "<= 6", show(quantile(rates, 0.9))),
        ("S3 changes per job-hour, maximum", "<= 20", show(max(rates, default=None))),
        ("S6 cores per heavy or worker scope, 10th pct", ">= 0.20", show(quantile(shares, 0.1))),
        ("S6 to=light then to=heavy within 2 passes, %", "reported", show(100 * back / len(promoted) if promoted else None, ".1f")),
        ("changes, total", "-", str(len(changes))),
        ("waiting of light jobs below weight 100, s", "reported", show(light_wait, ".0f")),
    ]


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("file")
    parser.add_argument("--servers", type=re.compile, default="codex-app-server|labelq-serve",
                        help="regular expression on the scope id: the known servers of S1 (or a probe, for S5)")
    args = parser.parse_args()
    with open(args.file) as f:
        first = f.read(1)
        f.seek(0)
        data = (from_census if first == "{" else from_log)(f)
    rows = [row for rows in data.passes for row in rows.values()]
    if not rows:
        sys.exit("no cpu-weight sample lines or census snapshots in the input")

    jobs = {scope for rows in data.passes for scope, row in rows.items() if not row.worker}
    print(f"passes {len(data.passes)}, non-worker jobs {len(jobs)} (window needs >= 300), "
          f"servers matched {sum(bool(args.servers.search(j)) for j in jobs)}")
    print(f"{'figure':46} {'criterion':>9} " + " ".join(f"{s:>9}" for s in SIGNALS))
    for lines in zip(*(figures(data, signal, args.servers) for signal in SIGNALS)):
        print(f"{lines[0][0]:46} {lines[0][1]:>9} " + " ".join(f"{line[2]:>9}" for line in lines))
    print(f"scope-passes without a CPU rate (first sight or unevaluated): {sum(r.use is None for r in rows)} of {len(rows)}")
    print(f"scope-passes with a CPU rate but no waiting rate, not judged by demand: "
          f"{sum(r.use is not None and r.wait is None and not r.worker for r in rows)}")
    if data.summaries:
        total = {k: sum(s[k] for s in data.summaries) for k in ("scope_passes", "first_sight", "unevaluated")}
        judged = total["scope_passes"] - total["first_sight"]
        print(f"S4 unevaluated {total['unevaluated']} of {judged} ({show(100 * total['unevaluated'] / judged if judged else None)}%, criterion < 1), "
              f"max_pass_ms {max(s['max_pass_ms'] for s in data.summaries)} (criterion < 50)")
    else:
        print("S4 -: no summary lines in the input")


if __name__ == "__main__":
    main()
