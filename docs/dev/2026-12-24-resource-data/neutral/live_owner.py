#!/usr/bin/env python3
"""Read-only: for each live confined job (list.json from `aira confine --list --json`), the owner class,
whether a tmux pane label resolved, and the nearest harness ancestor of its supervisor pid (from /proc).
Prints classes and counts only."""
import json, re, collections, os
UUID = re.compile(r"^cc-[0-9a-f-]{36}$")
def cls(o):
    return "cc-<uuid>" if UUID.match(o or "") else "@cwd-*" if (o or "").startswith("@cwd-") else "empty/unknown" if o in ("", None, "unknown") else "label/worktree-id"
def stat(pid):
    try:
        s = open(f"/proc/{pid}/stat").read()
        comm = s[s.index("(")+1:s.rindex(")")]; ppid = int(s[s.rindex(")")+2:].split()[1]); return comm, ppid
    except Exception: return None, 0
def anc(pid):
    seen = 0
    while pid > 1 and seen < 64:
        comm, ppid = stat(pid)
        if comm is None: return "gone"
        if comm in ("claude", "codex", "agy", "opencode") or comm.startswith("tmux"): return comm
        pid = ppid; seen += 1
    return "none(init/systemd)"
d = json.load(open(os.path.join(os.path.dirname(__file__), "list.json")))["data"]
rows = collections.Counter(); sup = {}
for s in d["scopes"]:
    if s.get("worker"): continue
    k = (cls(s.get("owner")), anc(int(s.get("supervisor_pid") or 0)), "pane" if s.get("pane") else "no-pane")
    rows[k] += 1
print("live non-worker jobs: owner class | nearest harness ancestor of supervisor | tmux pane label")
for k, c in rows.most_common(): print(f"  {c:3d}  {k[0]:18} {k[1]:20} {k[2]}")
print("workers:", sum(1 for s in d["scopes"] if s.get("worker")), "total scopes:", len(d["scopes"]))
print("other top-level keys:", [k for k in d if k != "scopes"])
print("session_tiers:", json.dumps(d.get("session_tiers"))[:600])
