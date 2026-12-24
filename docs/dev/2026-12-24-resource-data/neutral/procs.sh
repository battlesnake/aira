#!/bin/bash
# Read-only: count harness processes by comm, and attribute `aira mcp` servers and
# `aira confine` supervisors to the nearest harness ancestor. Prints names and counts only.
set -euo pipefail
echo "## date $(date -u +%FT%TZ)"
echo "## process counts by comm (harness-like names only)"
ps -eo comm= | sort | uniq -c | sort -rn | grep -i -E 'claude|codex|opencode|gemini|agy|antigravity|cursor|aider|node|tmux|aira|ollama' || true
echo "## cmdline-level harness count (argv0 basename / first script arg), names only"
ps -eo pid=,args= | awk '{a=$2; n=split(a,p,"/"); b=p[n]; c=""; if (b=="node"||b=="bun"||b=="python3") {m=split($3,q,"/"); c=q[m]} print b, c}' | grep -i -E 'claude|codex|opencode|gemini|agy|antigravity|cursor' | sort | uniq -c | sort -rn | head -30 || true
anc() { # nearest ancestor comm matching a harness name
  local pid=$1 c
  while [ "$pid" -gt 1 ]; do
    pid=$(ps -o ppid= -p "$pid" 2>/dev/null | tr -d ' ') || { echo none; return; }
    [ -z "$pid" ] && { echo none; return; }
    c=$(ps -o comm= -p "$pid" 2>/dev/null || true)
    case "$c" in claude|codex*|opencode*|gemini*|agy*|antigravity*|language_server*) echo "$c"; return;; esac
  done
  echo none
}
echo "## aira mcp servers by nearest harness ancestor"
for p in $(pgrep -x aira); do
  a=$(tr '\0' ' ' < /proc/$p/cmdline 2>/dev/null | awk '{print $2}') || continue
  if [ "$a" = "mcp" ]; then echo "mcp $(anc "$p")"; fi
  if [ "$a" = "confine" ]; then echo "confine $(anc "$p")"; fi
done | sort | uniq -c | sort -rn
