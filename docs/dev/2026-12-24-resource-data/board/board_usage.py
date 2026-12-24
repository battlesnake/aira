#!/usr/bin/env python3
"""Read-only counts of message-board use. state.db opened mode=ro. Prints no message bodies."""
import os, sqlite3, glob, time, collections
home = os.path.expanduser("~")
db = sqlite3.connect(f"file:{home}/.local/state/aira/state.db?mode=ro", uri=True)
cur = db.cursor()
tabs = [r[0] for r in cur.execute("select name from sqlite_master where type='table' and name like 'board_%' order by 1")]
print("board tables:", tabs)
for t in tabs:
    print(f"rows {t}: {cur.execute(f'select count(*) from {t}').fetchone()[0]}")
print("board_meta:", cur.execute("select key,int_val from board_meta order by 1").fetchall())
def prefix(a):
    for p in ("cc-", "agy-", "codex-", "oc-"):
        if a.startswith(p): return p
    return "other"
for t, col in (("board_messages", "from_agent"), ("board_messages", "to_agent"), ("board_receipts", "by_agent"), ("board_cursors", "agent"), ("board_subscriptions", "agent")):
    c = collections.Counter()
    for (a,) in cur.execute(f"select {col} from {t}"):
        c[prefix(a)] += 1
    print(f"{t}.{col} by identity prefix: {dict(c)}")
print("cursor rows (state, committed, delivered, updated) by prefix:")
for a, s, c, d, u in cur.execute("select agent,state,committed_seq,delivered_seq,updated_at from board_cursors order by updated_at"):
    print("  ", prefix(a), s, c, d, u[:19])
# schema version
try: print("user_version:", cur.execute("pragma user_version").fetchone())
except Exception as e: print("uv err", e)
# hook watermark dir
rt = os.environ.get("XDG_RUNTIME_DIR", f"/run/user/{os.getuid()}")
wd = os.path.join(rt, "aira", "board-hook-watermarks")
locks = glob.glob(os.path.join(wd, "*.json.lock")); js = glob.glob(os.path.join(wd, "*.json"))
print(f"watermark dir {wd.replace(home,'~')}: lock files={len(locks)} json files={len(js)}")
if locks:
    m = sorted(os.path.getmtime(p) for p in locks)
    f = lambda x: time.strftime("%Y-%m-%d %H:%M", time.localtime(x))
    print("lock mtime first/last:", f(m[0]), f(m[-1]))
    byday = collections.Counter(time.strftime("%Y-%m-%d", time.localtime(x)) for x in m)
    print("lock files by mtime day:", dict(sorted(byday.items())))
