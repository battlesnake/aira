#!/usr/bin/env python3
"""Read-only: share of confined jobs, run hours and wait hours by owner class.
One grouped query over confine_runs; rows streamed; classification in Python.
Owner classes: cc-<uuid> (Claude Code session id), @cwd-* (inferred from launch dir),
unknown/empty, other (explicit AIRA_CONFINE_OWNER label or aira worktree id)."""
import os, re, sqlite3, collections, datetime
db = os.path.expanduser("~/.local/state/aira/confine.db")
con = sqlite3.connect(f"file:{db}?mode=ro", uri=True)
UUID = re.compile(r"^cc-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")
def cls(o):
    if UUID.match(o): return "cc-<uuid> (Claude Code session)"
    if o.startswith("@cwd-"): return "@cwd-* (inferred, unattested)"
    if o in ("", "unknown"): return "empty/unknown"
    for p in ("agy-", "codex-", "oc-", "gemini", "opencode"):
        if o.lower().startswith(p): return f"label:{p}*"
    return "other label / worktree id"
lo, hi, n = con.execute("select min(enqueued_at_ms), max(ended_at_ms), count(*) from confine_runs").fetchone()
f = lambda ms: datetime.datetime.utcfromtimestamp(ms/1000).strftime("%F %T")
print(f"rows={n} first_enqueued={f(lo)}Z last_ended={f(hi)}Z span_days={(hi-lo)/86400000:.1f}")
agg = collections.defaultdict(lambda: [0, 0, 0, 0, set()])  # jobs, wall_ms, wait_ms, oom, owners
top = collections.Counter(); topwall = collections.Counter()
cur = con.execute("""select owner, (parent_scope_id!='') as sub, count(*), sum(wall_ms), sum(wait_ms), sum(oom_killed)
                     from confine_runs group by owner, sub""")
tot = [0, 0, 0]
for owner, sub, c, wall, wait, oom in cur:
    k = (cls(owner), "sub-reservation" if sub else "job")
    a = agg[k]; a[0] += c; a[1] += wall or 0; a[2] += wait or 0; a[3] += oom or 0; a[4].add(owner)
    tot[0] += c; tot[1] += wall or 0; tot[2] += wait or 0
    if not UUID.match(owner): top[owner] += c; topwall[owner] += wall or 0
print(f"total jobs={tot[0]} run_h={tot[1]/3.6e6:.0f} wait_h={tot[2]/3.6e6:.0f}")
print(f"{'class':38} {'kind':16} {'owners':>6} {'jobs':>7} {'jobs%':>6} {'run_h':>8} {'run%':>6} {'wait_h':>8} {'wait%':>6} {'oom':>5}")
for k in sorted(agg, key=lambda k: -agg[k][0]):
    a = agg[k]
    print(f"{k[0]:38} {k[1]:16} {len(a[4]):6d} {a[0]:7d} {100*a[0]/tot[0]:6.1f} {a[1]/3.6e6:8.0f} {100*a[1]/max(tot[1],1):6.1f} {a[2]/3.6e6:8.0f} {100*a[2]/max(tot[2],1):6.1f} {a[3]:5d}")
print("\ntop 25 non-cc owners by jobs (owner strings are labels/dir names):")
for o, c in top.most_common(25):
    print(f"  {c:7d} jobs {topwall[o]/3.6e6:8.1f} run_h  {o!r}")
# which launch commands the non-cc owners run that name a harness (argv_preview first token only)
print("\nargv first token for runs whose argv_preview names a harness binary, by owner class:")
cur = con.execute("""select owner, substr(argv_preview,1,40), count(*), sum(wall_ms) from confine_runs
   where argv_preview like 'codex %' or argv_preview like 'claude %' or argv_preview like 'opencode %' or argv_preview like 'agy %' or argv_preview like 'gemini %'
   group by owner, substr(argv_preview,1,40)""")
h = collections.defaultdict(lambda: [0, 0])
for owner, pre, c, wall in cur:
    k = (cls(owner), pre.split()[0] + " " + (pre.split()[1] if len(pre.split()) > 1 else ""))
    h[k][0] += c; h[k][1] += wall or 0
for k in sorted(h, key=lambda k: -h[k][0])[:20]:
    print(f"  {h[k][0]:6d} runs {h[k][1]/3.6e6:8.1f} run_h  {k[0]} :: {k[1]}")
