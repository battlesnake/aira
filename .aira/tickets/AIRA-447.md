---
{"schema":1,"id":"AIRA-447","project":"aira","title":"A --label never keys an admission decision (memory, CPU slots, lane class, overbook)","status":"planned","kind":"feature","severity":"P2","assignee":null,"milestone":null,"labels":[],"hold":false,"relations":[]}
---

Problem (round-5 review of AIRA-438, reproduced on the real store): `--label` set the command key, and the
command key names the history "family" that stands in for a command line with fewer than 3 runs of its own. So
three idle runs labelled `idle` let a never-run `make -j16 all --label idle` book 0 CPU slots and start at 32 of 32,
with a 256M reserve instead of the 1G cold default, a 50M booking and the lane's proven-short class. Owner rule
2026-12-26: never classify a job from a flag an agent passes; measure.

From-scratch minimum: the command key comes from the command line only. Deleted: the label branch of
`NormaliseCommandKey`, its `explicitLabel` parameter (and `NormalizedResourceCommandKey`'s), and
`CommandKeyLabel`. The two copies of the signature/command-key derivation (real and ci-shim paths) collapse into
`runner.ConfineHistoryKeys`, which takes only the command line and --delegate-ram (its dead preset-key branches
are deleted), so by type no label reaches a history key. A label is now a tag for reports and `--wait`: recorded in
`confine_runs.label`, shown in the JSON run rows of `--stats --by slowest|wasted|oom|failed`, and a `--wait`
selector for a recently finished run.

What a family may still inform (memory reserve, pin booking, CPU slots, lane class, run estimate): runs of other
command lines of the same program and subcommand in the same repository. That key is derived from the command line
itself, so it is measurement of that program, not a declaration. Exception, not closed here: a launcher program
(`nice`, `stdbuf`, `uv run`, `go run`, a wrapper script) is its own family, so the wrapper choice acts as a
declaration; held as AIRA-448 for an owner decision. Overbooking still reads the command line's own
runs only.

Measured 2027-01-01 (live confine.db, read-only): 0 of 100000 retained confine_runs rows carry a label (0 of 65048
in the last 7 days), so no live booking changes.
