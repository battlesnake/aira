---
{"schema":1,"id":"AIRA-437","project":"aira","title":"CLI: --tsv, --filter and --rows on listing commands","status":"in-progress","kind":"feature","severity":"P2","assignee":null,"milestone":null,"labels":["cli"],"hold":false,"relations":[]}
---
Owner request: listing commands should have a TSV output option and --filter name=value arguments, so that bash scripts need no jq.

One post-processing step at the CLI face over the reply envelope: it finds the list, filters its rows and prints TSV or the filtered envelope. No per-verb code. See `aira skill guide about` and docs/guide/coordination.md, "Lists in Shell Scripts".
