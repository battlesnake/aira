#!/usr/bin/env python3
"""Read-only grouped queries on state.db: what identifies the caller on coordination verbs today.
events.actor by verb family; compute_events by source/provider; rants count; board tables row counts."""
import os, sqlite3, collections, re
con = sqlite3.connect(f"file:{os.path.expanduser('~/.local/state/aira/state.db')}?mode=ro", uri=True)
print("events: rows by verb (top 25) with distinct actors")
for verb, c, a, lo, hi in con.execute("select verb, count(*), count(distinct actor), min(at_wall), max(at_wall) from events group by verb order by 2 desc limit 25"):
    print(f"  {c:7d} actors={a:4d} {lo[:10]}..{hi[:10]} {verb}")
def acls(a):
    if re.match(r"^cc-[0-9a-f-]{36}$", a): return "cc-<uuid>"
    for p in ("codex", "agy", "gemini", "opencode", "claude", "fable", "opus", "sonnet", "sol", "terra", "luna"):
        if p in a.lower(): return "names:" + p
    if a.startswith("@cwd-"): return "@cwd-*"
    if re.match(r"^[0-9a-f]{64}$", a): return "worktree-id"
    return "other:" + (a if len(a) <= 16 else a[:16] + "~")
print("events: actor class totals (all verbs), then lease.* only")
tot = collections.Counter(); lease = collections.Counter()
for actor, verb, c in con.execute("select actor, verb, count(*) from events group by actor, verb"):
    tot[acls(actor)] += c
    if verb.startswith("lease."): lease[acls(actor)] += c
for k, c in tot.most_common(15): print(f"  all   {c:7d} {k}")
for k, c in lease.most_common(15): print(f"  lease {c:7d} {k}")
cols = [r[1] for r in con.execute("pragma table_info(compute_events)")]
print("compute_events columns:", cols)
if "source" in cols and "provider" in cols:
    for s, p, c in con.execute("select source, provider, count(*) from compute_events group by source, provider order by 3 desc limit 12"):
        print(f"  compute {c:7d} source={s!r} provider={p!r}")
for t in ("board_messages", "board_events", "board_cursors", "board_receipts", "board_subscriptions", "leases", "worktree_bindings", "rants", "findings", "test_reports", "quota_snapshots", "area_hints"):
    print(f"  rows {t}: {con.execute(f'select count(*) from {t}').fetchone()[0]}")
cols = [r[1] for r in con.execute("pragma table_info(rants)")]
print("rants columns:", cols)
cols = [r[1] for r in con.execute("pragma table_info(board_cursors)")]
print("board_cursors columns:", cols)
if "agent" in cols:
    for (a,) in con.execute("select agent from board_cursors limit 20"): print("  cursor agent class:", acls(a))
