#!/usr/bin/env python3
"""Add a finer command identity without exposing argv: sha1(argv_preview)[:12] per scope_id (values never printed)."""
import sqlite3, os, hashlib
db = "file:%s?mode=ro" % os.path.expanduser("~/.local/state/aira/confine.db")
con = sqlite3.connect(db, uri=True)
out = os.path.dirname(os.path.abspath(__file__))
n = 0; ln = []
with open(os.path.join(out, "argvhash.tsv"), "w") as f:
    cur = con.execute("select scope_id, argv_preview from confine_runs")
    while True:
        rows = cur.fetchmany(5000)
        if not rows: break
        for sid, argv in rows:
            f.write("%s\t%s\t%d\n" % (sid.replace("\t", " "), hashlib.sha1(argv.encode("utf-8", "replace")).hexdigest()[:12], len(argv)))
            n += 1; ln.append(len(argv))
ln.sort()
print("rows", n, "argv_preview length p50 %d p90 %d max %d" % (ln[len(ln)//2], ln[int(len(ln)*.9)], ln[-1]))
