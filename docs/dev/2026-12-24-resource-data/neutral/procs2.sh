#!/bin/bash
# Read-only. (1) harness processes: standalone vs child of another harness.
# (2) env var NAMES ONLY (never values) matching harness/aira prefixes, in direct children of each harness kind.
set -uo pipefail
echo "## date $(date -u +%FT%TZ)"
anc() { local pid=$1 c
  while [ "${pid:-1}" -gt 1 ]; do
    pid=$(ps -o ppid= -p "$pid" 2>/dev/null | tr -d ' '); [ -z "$pid" ] && break
    c=$(ps -o comm= -p "$pid" 2>/dev/null)
    case "$c" in claude|codex|opencode*|agy|tmux*) echo "$c"; return;; esac
  done; echo none; }
echo "## harness process -> nearest harness/tmux ancestor"
for k in claude codex agy opencode; do
  for p in $(pgrep -x "$k"); do echo "$k under $(anc "$p")"; done
done | sort | uniq -c | sort -rn
echo "## env var NAMES in descendants (children) of each harness kind; count of child processes carrying each name"
for k in claude codex agy opencode; do
  for p in $(pgrep -x "$k"); do
    for c in $(pgrep -P "$p"); do
      tr '\0' '\n' < /proc/$c/environ 2>/dev/null | cut -d= -f1 | grep -E '^(CLAUDE|CLAUDECODE|CODEX|ANTIGRAVITY|AGY|GEMINI|OPENCODE|AIRA|TMUX)' | sort -u | sed "s/^/$k-child /"
    done
  done
done | sort | uniq -c | sort -rn
echo "## env var NAMES in the harness processes themselves"
for k in claude codex agy opencode; do
  for p in $(pgrep -x "$k"); do
    tr '\0' '\n' < /proc/$p/environ 2>/dev/null | cut -d= -f1 | grep -E '^(CLAUDE|CLAUDECODE|CODEX|ANTIGRAVITY|AGY|GEMINI|OPENCODE|AIRA|TMUX)' | sort -u | sed "s/^/$k-self /"
  done
done | sort | uniq -c | sort -rn
echo "## child process counts per kind"
for k in claude codex agy opencode; do n=0; for p in $(pgrep -x "$k"); do n=$((n+$(pgrep -P "$p" | wc -l))); done; echo "$k children=$n"; done
