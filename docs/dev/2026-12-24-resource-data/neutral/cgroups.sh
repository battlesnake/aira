#!/bin/bash
# Read-only: which cgroup each harness process lives in (distinct cgroup paths per harness kind, counts only),
# and whether TMUX_PANE (name only -> distinct value COUNT) distinguishes sessions.
set -uo pipefail
for k in claude codex agy opencode; do
  for p in $(pgrep -x "$k"); do
    cg=$(cut -d: -f3 /proc/$p/cgroup 2>/dev/null | sed -E 's/[0-9a-f]{8,}/<id>/g; s/[0-9]{3,}/<n>/g')
    echo "$k $cg"
  done
done | sort | uniq -c | sort -rn
echo "## distinct raw cgroup paths per kind / process count"
for k in claude codex agy opencode; do
  n=$(pgrep -x "$k" | wc -l); d=$(for p in $(pgrep -x "$k"); do cut -d: -f3 /proc/$p/cgroup 2>/dev/null; done | sort -u | wc -l)
  panes=$(for p in $(pgrep -x "$k"); do tr '\0' '\n' < /proc/$p/environ 2>/dev/null | grep '^TMUX_PANE=' ; done | sort -u | wc -l)
  echo "$k procs=$n distinct_cgroups=$d distinct_tmux_panes=$panes"
done
