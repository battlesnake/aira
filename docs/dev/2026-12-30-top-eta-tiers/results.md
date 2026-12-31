# AIRA-434 premise measurement: results

Taken 2026-12-30 on the owner's machine against the live `confine.db` and `state.db`, opened read-only.
Aggregates only. Reproduce (the list snapshot is optional and must not be committed: it holds command lines):

```bash
aira confine --list --json > ~/tmp/list.json
aira confine --name eta-measure -- python3 -I docs/dev/2026-12-30-top-eta-tiers/measure_eta_sessions.py \
    ~/.local/state/aira/confine.db ~/.local/state/aira/state.db ~/tmp/list.json
```

Method: each top-level launched run is predicted from the last 20 clean runs (exit 0, normal end) of the same key
that had ended before it started, at least 5 required. The exact key is (repo, redacted argv preview), a proxy for
the stored signature; the family key is (repo, command key) with bare shells and interpreters excluded, used only
when the exact key has fewer than 5 runs and the family spread is at most 4. Bands by spread p90/p10: tight up to 2,
range up to 4, wide up to 10, varies above.

```text
== duration, top-level launched runs, population all: n=97982
  tight   16797  17.1%  from exact 15110 family 1687  within p10..p90 66.6%  over p90 19.1%  (clean runs only: 18.6%)  within 2x of p50 95.7%
  range    9703   9.9%  from exact 6777 family 2926  within p10..p90 70.0%  over p90 16.9%  (clean runs only: 15.7%)  within 2x of p50 81.9%
  wide     5379   5.5%  from exact 5379 family 0  within p10..p90 71.0%  over p90 18.5%  (clean runs only: 16.7%)  within 2x of p50 57.3%
  varies   5967   6.1%  from exact 5967 family 0  within p10..p90 75.5%  over p90 15.8%  (clean runs only: 15.3%)  within 2x of p50 41.9%
  none    60136  61.4%
== duration, top-level launched runs, population ran>=30s: n=43709
  tight    8330  19.1%  from exact 7970 family 360  within p10..p90 63.9%  over p90 24.2%  (clean runs only: 23.2%)  within 2x of p50 95.8%
  range    3541   8.1%  from exact 2727 family 814  within p10..p90 66.7%  over p90 24.7%  (clean runs only: 22.4%)  within 2x of p50 79.1%
  wide     1601   3.7%  from exact 1601 family 0  within p10..p90 58.0%  over p90 40.2%  (clean runs only: 36.1%)  within 2x of p50 43.3%
  varies   2026   4.6%  from exact 2026 family 0  within p10..p90 65.2%  over p90 34.2%  (clean runs only: 34.3%)  within 2x of p50 32.0%
  none    28211  64.5%
== duration, top-level launched runs, population ran>=120s: n=25215
  tight    3911  15.5%  from exact 3715 family 196  within p10..p90 61.5%  over p90 23.0%  (clean runs only: 21.9%)  within 2x of p50 95.4%
  range    1984   7.9%  from exact 1461 family 523  within p10..p90 65.1%  over p90 26.0%  (clean runs only: 23.5%)  within 2x of p50 77.9%
  wide      592   2.3%  from exact 592 family 0  within p10..p90 40.0%  over p90 59.0%  (clean runs only: 49.0%)  within 2x of p50 32.3%
  varies    958   3.8%  from exact 958 family 0  within p10..p90 47.8%  over p90 51.9%  (clean runs only: 50.5%)  within 2x of p50 20.1%
  none    17770  70.5%
== sessions with a finished confine run in the last 24h: 39
  by harness prefix: {'none': 2, 'agy': 10, 'claude': 25, 'codex': 2}
  repos per session: {1: 18, 2: 13, 3: 7, 4: 1} (4 = 4 or more)
== board contacts in the last 24h: 102 agents, 102 with a harness prefix
  also in the 24h run history: 30; board only: 72 (of which harness-prefixed: 72)
  board contacts naming a project: 86
== marks: 24 ({'high': 17, 'low': 7}); with a job now: 7; no job now but seen in 24h: 2; neither (stale): 15, of which absent from the whole run history: 4
  owners with a job now: 19; listed by the tiers screen (job now, or seen 24h, or marked): 126
== statistics window 1h: 60 samples read in 0 ms; 287 launched runs read in 1 ms; wait p50 2111089 ms p90 2901929 ms; max queued 200
== statistics window 24h: 1439 samples read in 30 ms; 8149 launched runs read in 11 ms; wait p50 395252 ms p90 1754625 ms; max queued 215
== statistics window 7d: 8121 samples read in 151 ms; 62775 launched runs read in 173 ms; wait p50 26429 ms p90 1267606 ms; max queued 215
```
