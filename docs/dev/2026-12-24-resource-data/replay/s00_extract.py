#!/usr/bin/env python3
"""Snapshot confine_runs (minus argv_preview) and confine_peak_history to TSV, streaming, read-only.
All later scripts read the snapshot so numbers are reproducible against one fixed cut."""
import sqlite3, os, sys, csv
db = "file:%s?mode=ro" % os.path.expanduser("~/.local/state/aira/confine.db")
con = sqlite3.connect(db, uri=True)
con.execute("pragma query_only=1")
out = os.path.dirname(os.path.abspath(__file__))
cols = ["scope_id","parent_scope_id","owner","repo","command_key","enqueued_at_ms","started_at_ms","ended_at_ms",
        "wait_ms","wall_ms","admit_outcome","wait_reason","containment","scope_integrity","exit_code","oom_killed",
        "timed_out","terminated_by","booked_bytes","cap_bytes","cpu_reserved","reserve_basis","anon_peak_bytes",
        "cgroup_peak_bytes","cpu_user_us","cpu_sys_us","rusage_maxrss_bytes"]
n = 0
with open(os.path.join(out, "runs.tsv"), "w", newline="") as f:
    w = csv.writer(f, delimiter="\t", lineterminator="\n")
    w.writerow(cols)
    cur = con.execute("select %s from confine_runs order by enqueued_at_ms, scope_id" % ",".join(cols))
    while True:
        rows = cur.fetchmany(5000)
        if not rows: break
        for r in rows:
            w.writerow(["" if v is None else str(v).replace("\t", " ").replace("\n", " ") for v in r])
            n += 1
print("runs rows", n)
hcols = ["signature","peak_rss","oom","at","kind","budget","budget_basis","wall_ms","wait_ms","started_at_ms","repo","anon_peak","cpu_us","command_key"]
m = 0
with open(os.path.join(out, "peak_history.tsv"), "w", newline="") as f:
    w = csv.writer(f, delimiter="\t", lineterminator="\n")
    w.writerow(hcols)
    cur = con.execute("select %s from confine_peak_history order by at" % ",".join(hcols))
    while True:
        rows = cur.fetchmany(5000)
        if not rows: break
        for r in rows:
            w.writerow(["" if v is None else str(v).replace("\t", " ").replace("\n", " ") for v in r])
            m += 1
print("peak_history rows", m)
