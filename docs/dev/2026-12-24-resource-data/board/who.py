#!/usr/bin/env python3
"""Read-only: what discovery/identity data AIRA already holds. Streams confine_runs; prints counts only."""
import os, sqlite3, time, collections
home=os.path.expanduser("~")
now_ms=int(time.time()*1000)
def prefix(a):
    if not a: return "(empty)"
    for p in ("cc-","agy-","codex-","oc-","@"):
        if a.startswith(p): return p
    return "named"
db=sqlite3.connect(f"file:{home}/.local/state/aira/confine.db?mode=ro",uri=True)
for days in (1,7,30):
    lo=now_ms-days*86400*1000
    runs=collections.Counter(); owners=collections.defaultdict(set); repos=collections.defaultdict(set)
    wt=tk=n=0; long60=long600=0; named=collections.Counter()
    for owner,repo,w,t,wall in db.execute("select owner,repo,worktree_id,ticket_id,wall_ms from confine_runs where ended_at_ms>=? and parent_scope_id=''",(lo,)):
        p=prefix(owner); runs[p]+=1; owners[p].add(owner); repos[owner].add(repo); n+=1
        if w: wt+=1
        if t: tk+=1
        if wall>=60000: long60+=1
        if wall>=600000: long600+=1
        if p=="named": named[owner]+=1
    print(f"--- last {days} d: top-level runs={n}")
    print("   runs by owner-prefix:", dict(runs))
    print("   distinct owners by prefix:", {k:len(v) for k,v in owners.items()})
    print(f"   runs with worktree_id set={wt} ({100*wt/max(n,1):.1f}%), ticket_id set={tk} ({100*tk/max(n,1):.1f}%)")
    print(f"   runs with wall>=60s: {long60}; wall>=600s: {long600}")
    multi=sum(1 for o,r in repos.items() if len(r)>1)
    print(f"   owners seen in >1 repo: {multi} of {len(repos)}")
    if days==7: print("   'named' owner labels (count of distinct):", len(named), "top5 run counts:", [c for _,c in named.most_common(5)])
sdb=sqlite3.connect(f"file:{home}/.local/state/aira/state.db?mode=ro",uri=True)
print("leases held:", sdb.execute("select count(*) from leases where state='held'").fetchone()[0], "of", sdb.execute("select count(*) from leases").fetchone()[0])
c=collections.Counter(prefix(a or "") for (a,) in sdb.execute("select actor from leases where state='held'"))
print("held lease actor prefixes:", dict(c))
print("worktree_bindings rows:", sdb.execute("select count(*) from worktree_bindings").fetchone()[0], "attested:", sdb.execute("select count(*) from worktree_bindings where owner_attested=1").fetchone()[0])
print("worktrees active:", sdb.execute("select count(*) from worktrees where active=1").fetchone()[0], "projects:", sdb.execute("select count(distinct project_id) from worktrees").fetchone()[0])
ev=collections.Counter()
for (v,) in sdb.execute("select verb from events where at_wall>=?", (time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(time.time()-30*86400)),)):
    ev[v]+=1
print("state.db events last 30 d by verb (top 12):", ev.most_common(12))
