---
{"schema":1,"id":"AIRA-432","project":"aira","title":"aitest: rank a batch by the sum of its members' time costs, and bound a batch by time cost","status":"planned","kind":"feature","severity":"P2","assignee":null,"milestone":null,"labels":[],"hold":false,"relations":[]}
---

Asked by the fastest-ee gate session: a batch took the time cost of its first member, so a batch that holds
one worker for the sum of its members was ranked as one test.

Built: a batch's time cost is the sum of its members' `aira_time` marks (`_chunk_time_cost`), and the rest of a
recycled batch counts what is left. The cost is read only for the pick order and for the order in which new
workers are asked for; no summary, trace or report shows it.

Not summed: a batch of unmarked tests keeps the default cost 1. The first build summed it as asked. Then an
unmarked fail-fast test, which always runs alone, started after every unmarked batch
(`test_marked_test_crashing_twice_trips_and_aborts` failed), and in a replay of five of their gates the full sum
was slower than this rule in 19 of 20 cases and equal in one. So the third shape of the request (23 unmarked
cases, about 70 s together) needs marks on those cases: a mark of 2 or more counts, and the batch adds it up.

Not built: a bound on a batch by time cost. In the same replay (64 workers, committed marks and marks refreshed
from a run, count cap 20 and 8) every bound tried made the pool up to 42 s longer in all but one of the ten
gate and cap pairs; there it helped one under-marked batch (three tests marked 50 that took 429 s). The reason: a split batch costs one more
hand-out and one more set-up of each module fixture, and a long batch that starts first does not hold the end.
A share of the queue's total per worker never cuts anything there.

The traces and the replay belong to the consuming project and are not in this repository.
