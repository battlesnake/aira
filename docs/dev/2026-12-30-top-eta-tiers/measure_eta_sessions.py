#!/usr/bin/env python3
"""AIRA-434 premise measurement: run-time estimate coverage by display band, and
who the tiers screen would list. Reads confine.db and state.db READ-ONLY and
prints aggregates only (never an owner, a path or a command line).

usage: measure_eta_sessions.py <confine.db> <state.db> [<list.json>]
<list.json> is the output of `aira confine --list --json` (optional).
"""
import collections
import json
import sqlite3
import sys
import time

GENERIC = {"bash", "sh", "zsh", "dash", "python", "python3", "node", "env", "perl", "ruby", ""}
N, MIN_N = 20, 5


def ro(path):
    return sqlite3.connect(f"file:{path}?mode=ro", uri=True)


def rank(sorted_values, pct):
    n = len(sorted_values)
    return sorted_values[min(n - 1, max(0, (pct * n + 99) // 100 - 1))]


def band(history):
    if len(history) < MIN_N:
        return "none", None
    s = sorted(history)
    p10, p50, p90 = rank(s, 10), rank(s, 50), rank(s, 90)
    spread = p90 / max(p10, 1)
    name = "tight" if spread <= 2 else "range" if spread <= 4 else "wide" if spread <= 10 else "varies"
    return name, (p10, p50, p90)


def duration(conn):
    rows = conn.execute(
        """SELECT repo, argv_preview, command_key, started_at_ms, ended_at_ms, wall_ms, exit_code,
                  terminated_by, parent_scope_id FROM confine_runs WHERE wall_ms > 0 AND started_at_ms > 0"""
    )
    events = []
    for repo, argv, key, start, end, wall, code, term, parent in rows:
        clean = code == 0 and term == "normal"
        events.append((start, 1, repo, argv, key, wall, clean, parent == ""))
        if clean:
            events.append((end, 0, repo, argv, key, wall, clean, parent == ""))
    events.sort(key=lambda e: (e[0], e[1]))
    exact = collections.defaultdict(lambda: collections.deque(maxlen=N))
    family = collections.defaultdict(lambda: collections.deque(maxlen=N))
    stats = collections.defaultdict(collections.Counter)
    for _, kind, repo, argv, key, wall, clean, top in events:
        if kind == 0:
            exact[(repo, argv)].append(wall)
            if key not in GENERIC:
                family[(repo, key)].append(wall)
            continue
        if not top:
            continue
        name, q = band(exact[(repo, argv)])
        source = "exact"
        if len(exact[(repo, argv)]) < MIN_N and key not in GENERIC:
            fname, fq = band(family[(repo, key)])
            if fname in ("tight", "range"):
                name, q, source = fname, fq, "family"
        for population, member in (("all", True), ("ran>=30s", wall >= 30000), ("ran>=120s", wall >= 120000)):
            if not member:
                continue
            c = stats[population]
            c["n"] += 1
            c[name] += 1
            if q is None:
                continue
            c[name + ":" + source] += 1
            p10, p50, p90 = q
            if wall > p90:
                c[name + ":over_p90"] += 1
            elif wall < p10:
                c[name + ":under_p10"] += 1
            if p50 / 2 <= wall <= p50 * 2:
                c[name + ":within2x_p50"] += 1
            if clean:
                c[name + ":clean"] += 1
                if wall > p90:
                    c[name + ":clean_over_p90"] += 1
    for population, c in stats.items():
        print(f"== duration, top-level launched runs, population {population}: n={c['n']}")
        for name in ("tight", "range", "wide", "varies", "none"):
            k = c[name]
            line = f"  {name:6s} {k:6d} {100 * k / max(c['n'], 1):5.1f}%"
            if name != "none" and k:
                line += (
                    f"  from exact {c[name + ':exact']} family {c[name + ':family']}"
                    f"  within p10..p90 {100 * (k - c[name + ':over_p90'] - c[name + ':under_p10']) / k:4.1f}%"
                    f"  over p90 {100 * c[name + ':over_p90'] / k:4.1f}%"
                    f"  (clean runs only: {100 * c[name + ':clean_over_p90'] / max(c[name + ':clean'], 1):4.1f}%)"
                    f"  within 2x of p50 {100 * c[name + ':within2x_p50'] / k:4.1f}%"
                )
            print(line)


def harness(owner):
    for prefix, name in (("cc-", "claude"), ("agy-", "agy"), ("codex-", "codex"), ("oc-", "opencode")):
        if owner.startswith(prefix):
            return name
    return "none"


def sessions(conn, state, list_path):
    now_ms = int(time.time() * 1000)
    since = now_ms - 24 * 3600 * 1000
    per_owner = collections.defaultdict(set)
    for owner, repo in conn.execute("SELECT owner, repo FROM confine_runs WHERE ended_at_ms >= ? GROUP BY owner, repo", (since,)):
        per_owner[owner].add(repo)
    print(f"== sessions with a finished confine run in the last 24h: {len(per_owner)}")
    print("  by harness prefix:", dict(collections.Counter(harness(o) for o in per_owner)))
    print("  repos per session:", dict(sorted(collections.Counter(min(len(r), 4) for r in per_owner.values()).items())), "(4 = 4 or more)")
    since_iso = time.strftime("%Y-%m-%dT%H:%M:%S", time.gmtime(since / 1000))
    board = collections.defaultdict(set)
    for agent, project in state.execute("SELECT agent, project FROM board_contacts WHERE last_seen >= ?", (since_iso,)):
        board[agent].add(project)
    with_prefix = {a for a in board if harness(a) != "none"}
    print(f"== board contacts in the last 24h: {len(board)} agents, {len(with_prefix)} with a harness prefix")
    print(f"  also in the 24h run history: {len(set(board) & set(per_owner))}; board only: {len(set(board) - set(per_owner))}"
          f" (of which harness-prefixed: {len(with_prefix - set(per_owner))})")
    print(f"  board contacts naming a project: {sum(1 for a in board if any(board[a]))}")
    if list_path:
        with open(list_path, encoding="utf-8") as handle:
            data = json.load(handle)
        data = data.get("data", data)
        marks = {m["owner"]: m["tier"] for m in (data.get("session_tiers") or [])}
        live = set()
        for row in (data.get("scopes") or []) + (data.get("queued") or []):
            owner = row.get("owner") or ""
            if owner:
                live.add(owner)
        seen14 = {o for (o,) in conn.execute("SELECT DISTINCT owner FROM confine_runs")}
        print(f"== marks: {len(marks)} ({dict(collections.Counter(marks.values()))}); with a job now: {len(set(marks) & live)};"
              f" no job now but seen in 24h: {len((set(marks) - live) & (set(per_owner) | set(board)))};"
              f" neither (stale): {len(set(marks) - live - set(per_owner) - set(board))},"
              f" of which absent from the whole run history: {len(set(marks) - live - seen14 - set(board))}")
        print(f"  owners with a job now: {len(live)}; listed by the tiers screen (job now, or seen 24h, or marked): "
              f"{len(live | set(per_owner) | with_prefix | set(marks))}")


def timings(conn):
    now_ms = int(time.time() * 1000)
    for label, hours in (("1h", 1), ("24h", 24), ("7d", 168)):
        since = now_ms - hours * 3600 * 1000
        t0 = time.time()
        samples = conn.execute(
            "SELECT COUNT(*), AVG(booked_bytes), MAX(queued) FROM confine_memory_samples WHERE at_ms >= ?", (since,)).fetchone()
        t1 = time.time()
        waits = [w for (w,) in conn.execute("SELECT wait_ms FROM confine_runs WHERE ended_at_ms >= ? AND wall_ms > 0", (since,))]
        t2 = time.time()
        waits.sort()
        p50 = rank(waits, 50) if waits else None
        p90 = rank(waits, 90) if waits else None
        print(f"== statistics window {label}: {samples[0]} samples read in {1000 * (t1 - t0):.0f} ms;"
              f" {len(waits)} launched runs read in {1000 * (t2 - t1):.0f} ms; wait p50 {p50} ms p90 {p90} ms; max queued {samples[2]}")


def main():
    conn, state = ro(sys.argv[1]), ro(sys.argv[2])
    duration(conn)
    sessions(conn, state, sys.argv[3] if len(sys.argv) > 3 else None)
    timings(conn)


if __name__ == "__main__":
    main()
