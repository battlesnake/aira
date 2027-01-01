# Intel re-test, 2027-01-01: intel first against grep and reads

**Result.** Answers written with `aira intel` first scored the same as answers written with grep and file reads alone (80.1 % against 80.8 % of key points) and cost more (6.8 against 5.7 tool calls and 2,259 against 1,974 output tokens per answer). On this evidence the guidance that told agents to prefer intel over grep was removed (owner decision, 2027-01-01). Intel stays installed and documented as one more tool.

This is the re-test named in section 5 of [the intel usage plan](../plans/2026-12-29-intel-usage-trial-and-plan.md#5-the-re-test).

## Method

- **Questions:** 16 code questions about three repositories at a fixed commit each: 4 on aira, 6 on fastest-ee and 6 on stoner ([questions](2027-01-01-intel-retest-questions.json)). Each question has 7 to 9 key points.
- **Arms:** `intel` was told to use aira intel first; `grep` used grep and file reads only. Both arms ran on Claude Sonnet 5.5, two runs per question and arm: 64 answers.
- **Judging:** a judge scored every answer against the key points (a half point for a point that is partly right) and counted wrong claims, seeing the answers under letters, not arm names.
- **Figures:** key points are the mean over answers of points hit / key points. Tool calls, output tokens and words are per answer. Intel calls are the total over the arm.

Rows: [2027-01-01-intel-retest-rows.json](2027-01-01-intel-retest-rows.json). Reproduce the tables with `python3 docs/dev/2027-01-01-intel-retest-table.py`.

## Results

| Arm | Answers | Key points | Wrong claims | Tool calls | Intel calls | Output tokens | Words |
|---|---:|---:|---:|---:|---:|---:|---:|
| intel | 32 | 80.1 % | 7 | 6.8 | 42 | 2,259 | 419 |
| grep | 32 | 80.8 % | 11 | 5.7 | 1 | 1,974 | 403 |

| Question | Key points | intel | grep |
|---|---:|---:|---:|
| Q1 | 9 | 8.5 / 7 | 9 / 8 |
| Q2 | 8 | 6.5 / 7 | 7 / 7 |
| Q3 | 7 | 7 / 7 | 6 / 6.5 |
| Q4 | 8 | 6.5 / 7 | 8 / 6.5 |
| Q5 | 8 | 6 / 5 | 6.5 / 7 |
| Q6 | 8 | 7 / 7.5 | 6.5 / 7 |
| Q7 | 9 | 6.5 / 7.5 | 7 / 7 |
| Q8 | 9 | 6.5 / 7.5 | 7 / 8 |
| N1 | 9 | 8 / 7 | 6.5 / 6 |
| N2 | 8 | 6.5 / 6.5 | 6.5 / 6 |
| N3 | 8 | 7.5 / 8 | 7.5 / 7 |
| N4 | 9 | 8 / 7.5 | 8 / 7 |
| N5 | 8 | 5 / 7 | 7.5 / 7 |
| N6 | 9 | 6 / 6.5 | 6.5 / 6 |
| N7 | 9 | 6.5 / 6.5 | 7 / 7 |
| N8 | 9 | 3.5 / 5 | 4 / 3.5 |

Per question, the two runs of each arm are shown as points hit, run 1 / run 2.

## Caveats

- **Two runs per question and arm.** That separates neither arm from the other on one question; only the totals carry weight, and they differ by less than one key point in a hundred.
- **One grep-side answer used intel once** (Q2, run 2). It is counted in the grep arm as it ran.
- **Only understanding questions were asked.** Blast radius (`aira_impact --op preflight`), diff diagnostics (`diff_diagnostics`), failure-log diagnosis (`aira_diagnose`) and `scout` were not compared, so this result says nothing about them.
- **Wrong claims** (7 intel, 11 grep) are few, from one judge, and were not rechecked.
