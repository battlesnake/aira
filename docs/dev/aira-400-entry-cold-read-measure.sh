#!/usr/bin/env bash
# AIRA-400 (W10) + AIRA-401 (W6) + AIRA-403 (A1): entry-v1 cold-read, edit,
# and create benchmark (5,644 entries, ~13 MB bodies; create timed with 125
# linked worktrees & 4,173 refs).
#
# covers: AIRA-400, AIRA-401, AIRA-403
# verifies: AIRA-400, AIRA-401, AIRA-403
#
# Usage:
#   bash docs/dev/aira-400-entry-cold-read-measure.sh <aira-binary>
#
# Recommended confined invocation from the repository root:
#   aira confine --name aira-entry-bench-build -- go build -o "$HOME/tmp/aira-entry-bench-bin" ./cmd/aira
#   aira confine --name aira-entry-bench --memory-reserve 1G -- \
#     bash docs/dev/aira-400-entry-cold-read-measure.sh "$HOME/tmp/aira-entry-bench-bin"
#
# Steps (Section 4, W10 "How measured"):
#   1. Take the aira binary to time as $1 (refuse if missing or not executable).
#   2. Generate 5,644 entries with a fixed seed in fastest.ee's exact prefix mix
#      and ~13 MB of realistic bodies in a scratch repo under ~/tmp, commit, and
#      `git clone` to a fresh directory.
#   3. Point XDG_STATE_HOME and XDG_RUNTIME_DIR at fresh empty directories under ~/tmp.
#   4. Time each command 5 times with `date +%s.%N` and print a table with one line
#      per command: exact command text, median, and first run, each as `<seconds> s`.
#   5. Check after every run that no state.db and no daemon socket/lock appeared
#      under XDG_STATE_HOME or XDG_RUNTIME_DIR; exit 1 if any appeared.
#   6. Remove the scratch tree on exit.

set -euo pipefail

if [[ $# -lt 1 || -z "${1:-}" ]]; then
  echo "usage: $0 <aira-binary>" >&2
  exit 2
fi

BIN_ARG="$1"
if [[ ! -f "$BIN_ARG" || ! -x "$BIN_ARG" ]]; then
  echo "error: aira binary missing or not executable: $BIN_ARG" >&2
  exit 2
fi

AIRA_BIN="$(cd "$(dirname "$BIN_ARG")" && pwd)/$(basename "$BIN_ARG")"

if ! command -v python3 >/dev/null 2>&1; then
  echo "error: python3 is required to generate the deterministic 5,644-entry fixture" >&2
  exit 1
fi

# Never use /tmp (reboot-volatile per CLAUDE.md); keep all scratch under $HOME/tmp.
mkdir -p "$HOME/tmp"
SCRATCH="$(mktemp -d "$HOME/tmp/aira-400-cold-read.XXXXXX")"
cleanup() {
  rm -rf "$SCRATCH"
}
trap cleanup EXIT

ORIGIN_DIR="$SCRATCH/origin"
CLONE_DIR="$SCRATCH/clone"
XDG_STATE_DIR="$SCRATCH/xdg-state"
XDG_RUNTIME_DIR_BENCH="$SCRATCH/xdg-runtime"
mkdir -p "$ORIGIN_DIR/.aira" "$ORIGIN_DIR/docs/ledger" "$XDG_STATE_DIR" "$XDG_RUNTIME_DIR_BENCH"

# Scrub git hook variables so git commands operate strictly on our scratch repos.
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_OBJECT_DIRECTORY GIT_ALTERNATE_OBJECT_DIRECTORIES GIT_COMMON_DIR

SEED=400

# Generate schema-2 config (fastest.ee class & prefix layout, Section 2.14) and
# 5,644 valid entries with ~13 MB of realistic markdown bodies.
FIXTURE_STATS="$(python3 - "$ORIGIN_DIR" "$SEED" <<'PY'
import json
import os
import random
import sys

origin_dir = sys.argv[1]
seed = int(sys.argv[2])
rng = random.Random(seed)

# Exact fastest.ee prefix mix (sum = 5,644).
PREFIX_COUNTS = [
    ("BL", 4520),
    ("VR", 285),
    ("IN", 161),
    ("UX", 152),
    ("KB", 102),
    ("PW", 80),
    ("NF", 65),
    ("DC", 51),
    ("OPS", 42),
    ("LT", 29),
    ("ADM", 25),
    ("TB", 24),
    ("SIM", 24),
    ("TR", 21),
    ("EM", 17),
    ("UP", 11),
    ("FD", 10),
    ("GN", 9),
    ("FE", 8),
    ("FX", 6),
    ("NS", 2),
]

assert sum(c for _, c in PREFIX_COUNTS) == 5644

config = {
    "schema": 2,
    "project": {
        "slug": "aira-400-bench",
        "id_prefix": "FEE",
        "test_reports": {},
        "compute": {},
        "commands": {},
    },
    "store": {
        "format": "entry-v1",
        "dir": "docs/ledger",
        "classes": [
            {
                "name": "backlog",
                "prefixes": ["BL", "FEESPEND"],
                "statuses": [
                    "queued",
                    "in-progress",
                    "blocked",
                    "deferred",
                    "built",
                    "partial",
                    "done",
                    "superseded",
                    "dropped",
                ],
                "dead": ["superseded", "dropped"],
                "default_status": "queued",
                "keys": [
                    {"name": "sev", "type": "enum", "values": ["P0", "P1", "P2", "P3", "P4"]},
                    {"name": "superseded_by", "type": "id"},
                ],
            },
            {
                "name": "requirement",
                "prefixes": [
                    "ADM", "DC", "EM", "FD", "FE", "FX", "GN", "IN", "KB", "LT",
                    "NF", "NS", "OPS", "PW", "SIM", "TB", "TR", "UP", "UX", "VR",
                ],
                "statuses": [
                    "built",
                    "partial",
                    "designed",
                    "planned",
                    "boundary",
                    "retired",
                    "superseded",
                ],
                "dead": ["superseded", "retired"],
                "keys": [
                    {"name": "superseded_by", "type": "id"},
                    {"name": "implemented_by", "type": "list"},
                ],
            },
        ],
    },
    "lease": {"ttl_seconds": 900, "heartbeat_seconds": 30},
    "run": {},
    "git": {},
}

with open(os.path.join(origin_dir, ".aira", "config"), "w", encoding="utf-8", newline="\n") as f:
    json.dump(config, f, indent=2)
    f.write("\n")

BL_LIVE_STATUSES = ["queued", "in-progress", "blocked", "deferred", "built", "partial", "done"]
REQ_LIVE_STATUSES = ["built", "partial", "designed", "planned", "boundary"]
SEVS = ["P0", "P1", "P2", "P3", "P4"]

SUBSYSTEMS = [
    "netlist parser", "rail integrity checker", "thermal solver", "placement engine",
    "report renderer", "decoupling verifier", "impedance calculator", "BOM exporter",
    "ERC pipeline", "stackup validator", "diff-pair router", "power tree analyzer",
    "footprint matcher", "schematic ingest", "copper pour checker", "via fence auditor",
]

SENTENCES = [
    "Measured across the full board corpus with deterministic fixture inputs and reproducible tolerances.",
    "The check inspects pad-to-pad geometry along each copper layer before emitting structured findings.",
    "Edge cases with split ground planes, stitched vias, and blind microvias must preserve exact coordinates.",
    "When multiple supply nets converge on a single regulator package, each pin group is evaluated independently.",
    "Callers depend on stable ordering of emitted rows so downstream diffs remain minimal between revisions.",
    "Regression coverage exercises both the nominal path and malformed vendor exports without silent fallback.",
    "Any unverified constraint must report an explicit diagnostic rather than synthesizing a passing score.",
    "Throughput stays bounded on large multi-sheet schematics by streaming each net table once in memory.",
    "Cross-references to earlier ledger entries document why the tolerance band was tightened in revision four.",
    "Verification captures wall-clock latency, peak RSS, and deterministic SHA-256 digests of rendered artifacts.",
]

FILES = [
    "fastest_ee/libs/engine/rail_check.py",
    "fastest_ee/libs/engine/netlist_ingest.py",
    "fastest_ee/libs/engine/thermal_model.py",
    "fastest_ee/libs/engine/report_render.py",
    "fastest_ee/libs/engine/placement_rules.py",
    "fastest_ee/libs/engine/test_rail_check.py",
    "fastest_ee/libs/engine/test_netlist_ingest.py",
    "fastest_ee/libs/engine/test_report_render.py",
]

ledger_dir = os.path.join(origin_dir, "docs", "ledger")
total_entries = 0
total_body_bytes = 0
total_file_bytes = 0

for prefix, count in PREFIX_COUNTS:
    is_backlog = (prefix == "BL")
    for idx in range(1, count + 1):
        entry_id = f"{prefix}-{idx}"
        # Keep idx == 1 (successor anchor) and BL-123 (show target) always live.
        force_live = (idx == 1) or (entry_id == "BL-123")

        fm_lines = ["---"]
        if is_backlog:
            if force_live:
                status = "queued"
                sev = "P1" if entry_id == "BL-123" else rng.choice(SEVS)
                fm_lines.append(f"status: {status}")
                fm_lines.append(f"sev: {sev}")
            else:
                roll = rng.random()
                if roll < 0.08:
                    fm_lines.append("status: superseded")
                    fm_lines.append("superseded_by: BL-1")
                elif roll < 0.13:
                    fm_lines.append("status: dropped")
                else:
                    fm_lines.append(f"status: {rng.choice(BL_LIVE_STATUSES)}")
                    fm_lines.append(f"sev: {rng.choice(SEVS)}")
        else:
            if force_live:
                status = "built"
                fm_lines.append(f"status: {status}")
                fm_lines.append(f"implemented_by: {FILES[0]}, {FILES[5]}")
            else:
                roll = rng.random()
                if roll < 0.06:
                    fm_lines.append("status: superseded")
                    fm_lines.append(f"superseded_by: {prefix}-1")
                elif roll < 0.10:
                    fm_lines.append("status: retired")
                else:
                    status = rng.choice(REQ_LIVE_STATUSES)
                    fm_lines.append(f"status: {status}")
                    if status in ("built", "partial"):
                        chosen = rng.sample(FILES, k=rng.randint(1, 3))
                        fm_lines.append("implemented_by: " + ", ".join(chosen))
        fm_lines.append("---")

        sub = rng.choice(SUBSYSTEMS)
        ref_bl = f"BL-{rng.randint(1, 4520)}"
        ref_vr = f"VR-{rng.randint(1, 285)}"
        title_line = (
            f"**Validate {sub} behavior for {entry_id}.** "
            f"Tracks correctness and cold-read performance bounds alongside {ref_bl} and {ref_vr}."
        )

        # Vary body size across entries so total body bytes across 5,644 entries is ~13 MB (~2.3 KB avg).
        num_paragraphs = rng.randint(2, 6)
        paragraphs = [title_line]
        for p in range(num_paragraphs):
            sent_count = rng.randint(3, 6)
            chosen_sents = [rng.choice(SENTENCES) for _ in range(sent_count)]
            paragraphs.append(" ".join(chosen_sents))

        if is_backlog:
            paragraphs.append("## Notes")
            paragraphs.append(
                f"Logged during {sub} audit for {entry_id} (related: {ref_bl}, {ref_vr}). "
                + " ".join(rng.choice(SENTENCES) for _ in range(rng.randint(2, 4)))
            )
        else:
            paragraphs.append("## Source")
            paragraphs.append(
                f"Architecture review checklist item for {sub} ({entry_id}, see {ref_bl}). "
                + " ".join(rng.choice(SENTENCES) for _ in range(rng.randint(2, 4)))
            )

        body = "\n\n".join(paragraphs) + "\n"
        content = "\n".join(fm_lines) + "\n" + body

        out_path = os.path.join(ledger_dir, f"{entry_id}.md")
        raw = content.encode("utf-8")
        with open(out_path, "wb") as f:
            f.write(raw)

        total_entries += 1
        total_body_bytes += len(body.encode("utf-8"))
        total_file_bytes += len(raw)

print(f"{total_entries} {total_body_bytes} {total_file_bytes}")
PY
)"

read -r ENTRY_COUNT BODY_BYTES FILE_BYTES <<<"$FIXTURE_STATS"
if [[ "$ENTRY_COUNT" -ne 5644 ]]; then
  echo "error: expected 5644 generated entries, got $ENTRY_COUNT" >&2
  exit 1
fi

git -C "$ORIGIN_DIR" \
  -c user.name=bench \
  -c user.email=bench@invalid \
  -c commit.gpgsign=false \
  -c init.defaultBranch=master \
  init -q .
git -C "$ORIGIN_DIR" add -A
git -C "$ORIGIN_DIR" \
  -c user.name=bench \
  -c user.email=bench@invalid \
  -c commit.gpgsign=false \
  commit -q -m "seed 5644 entry-v1 fixture"

git clone -q "$ORIGIN_DIR" "$CLONE_DIR"

export XDG_STATE_HOME="$XDG_STATE_DIR"
export XDG_RUNTIME_DIR="$XDG_RUNTIME_DIR_BENCH"

check_no_state_or_daemon() {
  local found
  found="$(find "$XDG_STATE_HOME" "$XDG_RUNTIME_DIR" -mindepth 1 2>/dev/null || true)"
  if [[ -n "$found" ]]; then
    echo "error: state.db or daemon artifact appeared under XDG_STATE_HOME/XDG_RUNTIME_DIR:" >&2
    echo "$found" >&2
    exit 1
  fi
}

RUNS=5

# bench_cmd <display-command> <target> -- <aira-args...>
# Runs <aira-args...> RUNS times in $CLONE_DIR, verifies exit 0 and zero state/daemon
# artifacts after every run, and prints one markdown table row with median and first run.
bench_cmd() {
  local display_cmd="$1"
  local target="$2"
  shift 2
  if [[ "${1:-}" == "--" ]]; then
    shift
  fi

  local -a durations=()
  local i start_ts end_ts elapsed err_file rc
  err_file="$SCRATCH/last.stderr"

  for ((i = 1; i <= RUNS; i++)); do
    start_ts="$(date +%s.%N)"
    set +e
    (cd "$CLONE_DIR" && "$AIRA_BIN" "$@" >/dev/null 2>"$err_file")
    rc=$?
    set -e
    end_ts="$(date +%s.%N)"

    if [[ "$rc" -ne 0 ]]; then
      echo "error: command failed (rc=$rc) on run $i: $display_cmd" >&2
      cat "$err_file" >&2
      exit 1
    fi

    check_no_state_or_daemon

    elapsed="$(awk -v s="$start_ts" -v e="$end_ts" 'BEGIN { printf "%.6f", e - s }')"
    durations+=("$elapsed")
  done

  local first_raw="${durations[0]}"
  local median_raw
  median_raw="$(printf '%s\n' "${durations[@]}" | sort -g | sed -n '3p')"

  local first_fmt median_fmt runs_fmt
  first_fmt="$(awk -v v="$first_raw" 'BEGIN { printf "%.3f s", v }')"
  median_fmt="$(awk -v v="$median_raw" 'BEGIN { printf "%.3f s", v }')"
  runs_fmt="$(printf '%s\n' "${durations[@]}" | awk '{ printf "%s%.3f", (NR>1?", ":""), $1 }')"

  printf '| `%s` | %s | %s | %s | %s |\n' "$display_cmd" "$median_fmt" "$first_fmt" "$target" "$runs_fmt"
}

BODY_MB="$(awk -v b="$BODY_BYTES" 'BEGIN { printf "%.2f", b / 1000000 }')"
FILE_MB="$(awk -v b="$FILE_BYTES" 'BEGIN { printf "%.2f", b / 1000000 }')"

echo "# AIRA-400 (W10) entry-v1 cold-read benchmark"
echo "entries: ${ENTRY_COUNT}"
echo "body_bytes: ${BODY_BYTES} (${BODY_MB} MB)"
echo "total_bytes: ${FILE_BYTES} (${FILE_MB} MB)"
echo "seed: ${SEED}"
echo "runs_per_command: ${RUNS}"
echo ""
echo "| Command | Median | First run | Target | Runs (s) |"
echo "|---|---|---|---|---|"

bench_cmd "aira show BL-123" "0.3 s" -- show BL-123
bench_cmd "aira list prefix:BL --all" "2 s" -- list prefix:BL --all
bench_cmd "aira check --store" "2 s" -- check --store
bench_cmd "aira list --all --fields class,path,fields,title,body,problems" "2 s" -- list --all --fields class,path,fields,title,body,problems
bench_cmd "aira set BL-123 sev=P3" "—" -- set BL-123 sev=P3

# W6 (AIRA-401): before timing the create row, add 125 linked worktrees
# (git worktree add --detach) and 4,173 refs (git update-ref --stdin on branches
# pointing at the seed commit), matching fastest.ee's clone shape.
WT_ROOT="$SCRATCH/worktrees"
mkdir -p "$WT_ROOT"
SEED_SHA="$(git -C "$CLONE_DIR" rev-parse HEAD)"
for ((r = 1; r <= 4173; r++)); do
  printf 'create refs/heads/bench-ref-%04d %s\n' "$r" "$SEED_SHA"
done | git -C "$CLONE_DIR" update-ref --stdin
for ((w = 1; w <= 125; w++)); do
  git -C "$CLONE_DIR" worktree add -q --detach "$WT_ROOT/wt-$w" HEAD
done

CREATE_BODY="$SCRATCH/create-body.md"
printf '**Benchmark entry created under 125 linked worktrees and 4173 refs.**\n' > "$CREATE_BODY"

bench_cmd "aira create BL (125 worktrees, 4173 refs)" "5 s" -- create BL sev=P2 --body-file "$CREATE_BODY"

echo ""
echo "create_setup: 125 linked worktrees, 4173 refs"
echo "state_and_daemon_artifacts: none (verified after every run)"
