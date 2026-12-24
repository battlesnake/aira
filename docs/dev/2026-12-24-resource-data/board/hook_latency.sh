#!/usr/bin/env bash
# Times the idle hook path (peek poll, no cursor write; watermark lock goes to the scratch dir).
set -euo pipefail
wm="$HOME/tmp/aira-review/data/board/wm"; mkdir -p "$wm"
for h in plain claude; do
  s=$(date +%s%N)
  for i in $(seq 1 30); do echo '{}' | aira msg hook-check --harness "$h" --as review-probe-board --watermark-dir "$wm" >/dev/null; done
  e=$(date +%s%N)
  echo "harness=$h runs=30 mean_ms=$(( (e-s)/30/1000000 ))"
done
out=$(echo '{}' | aira msg hook-check --harness plain --as review-probe-board --watermark-dir "$wm" | wc -c)
echo "idle stdout bytes (plain)=$out"
out=$(aira msg poll --as review-probe-board --peek --quiet-empty | wc -c)
echo "poll --peek --quiet-empty stdout bytes=$out"
