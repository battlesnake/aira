#!/usr/bin/env python3
"""Print the tables of docs/dev/2027-01-01-intel-retest-results.md.

Reads docs/dev/2027-01-01-intel-retest-rows.json (one row per judged answer)
and prints, as Markdown, the totals per arm and the key-point share per
question. Key points are the mean over answers of points_hit / kp.

    python3 docs/dev/2027-01-01-intel-retest-table.py
"""
import json
import pathlib
import sys

ROWS = pathlib.Path(__file__).with_name("2027-01-01-intel-retest-rows.json")
ARMS = ("intel", "grep")


def share(rows):
    return 100 * sum(r["points_hit"] / r["kp"] for r in rows) / len(rows)


def mean(rows, key):
    return sum(r[key] for r in rows) / len(rows)


def main():
    rows = json.loads(ROWS.read_text())
    by_arm = {a: [r for r in rows if r["arm"] == a] for a in ARMS}
    if sorted(by_arm) != sorted({r["arm"] for r in rows}):
        sys.exit("unexpected arm in rows")

    print("| Arm | Answers | Key points | Wrong claims | Tool calls | Intel calls | Output tokens | Words |")
    print("|---|---:|---:|---:|---:|---:|---:|---:|")
    for a in ARMS:
        r = by_arm[a]
        print(f"| {a} | {len(r)} | {share(r):.1f} % | {sum(x['wrong_claims'] for x in r)} "
              f"| {mean(r, 'calls'):.1f} | {sum(x['intel'] for x in r)} "
              f"| {mean(r, 'out'):,.0f} | {mean(r, 'words'):.0f} |")

    print()
    print("| Question | Key points | intel | grep |")
    print("|---|---:|---:|---:|")
    for qid in sorted({r["id"] for r in rows}, key=lambda s: (s[0] != "Q", int(s[1:]))):
        cells = []
        for a in ARMS:
            r = sorted((x for x in by_arm[a] if x["id"] == qid), key=lambda x: x["run"])
            cells.append(" / ".join(f"{x['points_hit']:g}" for x in r))
        kp = next(r["kp"] for r in rows if r["id"] == qid)
        print(f"| {qid} | {kp} | {cells[0]} | {cells[1]} |")


if __name__ == "__main__":
    main()
