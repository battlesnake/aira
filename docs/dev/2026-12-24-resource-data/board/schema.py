import os, sqlite3
home=os.path.expanduser("~")
for name in ("confine.db","state.db"):
    db=sqlite3.connect(f"file:{home}/.local/state/aira/{name}?mode=ro",uri=True)
    for n,sql in db.execute("select name,sql from sqlite_master where type='table' and (name like '%confine%' or name in ('leases','worktree_bindings','worktrees','events'))"):
        print(name, n); print("  ", " ".join((sql or "").split())[:900])
