# Review notes on aira-intel v3 as landed (PR #310), 2026-12-25

Addressed to the author of the feature (Gemini), and readable by the owner.

## What this is

- **Subject.** The code-intelligence feature as merged in PR #310, revision `65d69b5f`: the Rust workspace under `rust/aira-intel/`, the Go bridge (`internal/intelclient/`, `cmd/aira/intel*.go`, `cmd/aira/mcp_intel*.go`), CI, installation and the evaluation.
- **Notes only.** Nothing in the feature, its configuration, its service or its indexes was changed. Nothing here is scheduled. What to fix, keep or drop is for the author and the owner.
- **How it was done.** Nine area reviews. A second reviewer then re-checked every finding in each area and tried to refute it, or to lower its severity. Many findings were reproduced with the installed programs on small scratch repositories.
- **Who did it.** The reviewers were Claude Opus 5.6 and the verifiers Claude Fable 5.2. Both come from one vendor, and neither is from the author's model family. Agreement between them is weaker evidence than agreement between two vendors. Where it matters, repeat the demonstration given with the finding.
- **Line numbers** refer to `65d69b5f`. Some entries quote v2 lines, and say so.
- **Not covered:** see the last section. The main gaps are GPU and LLM behaviour with real models, large-repository syncs, and the exact true callers of common method names.

## Summary

**99 findings: 98 confirmed, 1 plausible, 0 refuted.** 9 defects were found by two areas independently and are listed twice, so there are 90 distinct ones.

| Verdict | High | Medium | Low | Total |
|---|---|---|---|---|
| Confirmed | 9 | 39 | 50 | 98 |
| Plausible | 0 | 1 | 0 | 1 |
| Refuted | 0 | 0 | 0 | 0 |

Severity is the verifier's. The reviewers had first rated 19 high, 51 medium and 29 low. The verifiers lowered many of these and upheld the facts.

### What v3 got right

- **Callers.** For `ExitForCode` the tool lists 230 callers, and all 230 are real. For `Server.evaluateAdmitQueue` it lists 254, against 254 found by grep, labelled as name matches with a note that says why. In v2 these answers were nearly empty.
- **Index availability.** A ready index keeps answering during a sync, and it survived a kill in the middle of one. Worktrees no longer move the base to their own branch.
- **Log diagnosis.** Both output streams are read, memory kills are reported first, and a failed job that nobody could parse is reported as unevaluated. On 1,418 stored failed jobs none came back as "ok, 0 failures".
- **Exit status.** `aira confine --wait` kept the job's own exit status in every case tried, including with the intel daemon unreachable.
- **Failure handling in the bridge.** An absent, hung or garbled daemon always gives unevaluated or an error, never a pass.
- **CI.** The Rust code is now formatted, linted, tested and built in CI, and the Go-to-Rust test cannot skip there.
- **Honest reporting.** The results document withdraws v2's +77% claim in plain words, prints its own losing rows, and keeps embeddings and the local LLM off.

### The findings most worth your time

1. **Preflight presents name coincidences as fact.** `impact --op preflight` drops the confidence label that `inspect` keeps. For a file with 3 real importers it listed callers in 95 files, all as `prod_caller`. (`parse-callers/preflight-name-matches-presented-as-fact`; also `parse-callers/real-callers-crowded-out-by-file-order` and `parse-callers/import-disproved-calls-kept-as-callers`, which share the cause)
2. **An unknown `--base` looks like "nothing changed".** A mistyped or unfetched ref gives status ok and an empty blast radius. The same function feeds `diff_diagnostics` and the PR snapshot. (`prior-sweep/preflight-bad-base-is-clean`, `security/bad-base-ref-silently-becomes-head`)
3. **Some empty answers are not empty.** Constants, types and functions passed as values show no users and carry no caveat. The same happens for Go `f[T](x)` calls, and call lines inside Rust macros are missed. (`parse-callers/non-call-uses-silent-empty`, `parse-callers/go-single-type-arg-generic-calls-lost`, `parse-callers/rust-calls-inside-macros-lost`)
4. **Jobs that never ran are "ok, 0 failures".** So are queued and running jobs: 185 of 192 stored records with no exit code. The record already says what happened. (`log-diagnose/ok-zero-failures-when-outcome-unknown`, `log-diagnose/gate-dir-nonzero-exit-dropped`)
5. **A repository's config runs commands from a query marked read-only.** This was open in v2 and still is. (`security/repo-config-runs-commands-from-readonly-tools`)
6. **The base follows local `master`, which is often far behind origin here.** Each ordinary worktree then carries a large overlay. In the repository the verifier re-measured, queries were about ten times slower. (`store-schema/base-pinned-to-stale-local-branch`)
7. **The shared base still uses the caller's config.** A sync from a worktree with different excludes silently removes rows for every other worktree. (`store-schema/shared-base-uses-callers-config`)
8. **Two headline numbers in the results document are not supported:** "beats git grep" and "26 to 11 turns". (`eval-validity/grep-baseline-merge-subjects`, `eval-validity/ab-turns-are-authored-constants`)
9. **`diagnose` misses the new path handling.** The fix sits in a function that nothing calls, so a relative path can open a different file. Deleting one duplicate struct closes it. (`go-bridge/diagnose-relative-path-bypass`)
10. **The secret guards exist in several copies that disagree.** `config/prod.env` is still returned, and symlinks are still followed by the overlay. (`security/secret-denylist-misses-env-named-files`, `security/overlay-follows-symlinks-out-of-worktree`)

## Status of the 90 earlier findings

The ids are those of [the v2 notes](2026-12-24-intel-review-notes.md). Several areas often judged the same item. Where they differed, this table takes the verifier's reading and the result of running the tool over reading alone. "Partly fixed" usually means that the main case is fixed and an edge remains. "Not in the v3 plan" means the author never took the item on; it is not a missed promise.

**Count: 15 fixed, 42 partly fixed, 32 not fixed, 1 not established.** Of the 32 not fixed, 21 are marked below as outside the v3 plan, two are design opinions (SURF-10, LOG-10), and N5 was declined.

**Does the claim in the PR hold?** The PR says it hardens the feature "against every confirmed P0/P1 defect". **Not as worded.**

- The author's own P0/P1 list is in the v3 plan (docs/plans/2026-12-25-aira-intel-v3-hardening-and-honest-eval-plan.md:19-33). It names 23 earlier ids. 9 are fully fixed: IDX-4, ARCH-1, OPS-1, LOG-1, LOG-3, ARCH-4, ARCH-3, ARCH-6, T6.
- The other 14 are fixed in their main case, with something left: IDX-1, SURF-1, N2, IDX-5, IDX-2, OPS-2, LOG-2, LOG-5, LOG-6, PROTO-1, SURF-3, ARCH-2, ARCH-7, SURF-5. None is untouched.
- The earlier notes graded by critical, high, medium and low. Of their 34 critical and high findings, 10 are fixed, 21 partly, 2 not (LOG-7 and SEC-1, which are one defect), and 1 cannot be established (N4, whether agents use the tools). The PR does not mention that SEC-1/LOG-7 stays open.

| Id | Status | Note |
|---|---|---|
| ARCH-1 | fixed | Base pinned to the default branch (rust/aira-intel/crates/intel-store/src/git.rs:40, rust/aira-intel/crates/intel-server/src/backend.rs:132); the overlay-count trigger is gone. Residual: an explicit sync still uses the caller's HEAD where neither `main` nor `master` exists (rust/aira-intel/crates/intel-store/src/git.rs:71-93). |
| ARCH-2 | partly fixed | Separate sync and embed pools, one run per repo, 5 min client limit (rust/aira-intel/crates/intel-server/src/lib.rs:139-140, internal/intelclient/client.go:31). The request still blocks to the end and reports no progress. |
| ARCH-3 | fixed | `make install` stops on a failed Rust build and installs nothing (Makefile:276-287). |
| ARCH-4 | fixed | CI job with fmt, clippy, tests, release build and the live Go-to-Rust test (.github/workflows/ci.yml:76-101). No pre-push step. |
| ARCH-5 | not fixed | Both halves still report 0.1.0 and releases carry no aira-intel. `protocol_version` is checked and a mismatch refused; what is missing is a comparison of builds within protocol 1 (rust/aira-intel/crates/intel-proto/src/rpc.rs:9). |
| ARCH-6 | fixed | internal/app/intel_config.go:1-26 only checks for a JSON object. |
| ARCH-7 | partly fixed | Checkers run under `aira confine` (rust/aira-intel/crates/intel-tools/src/util.rs:908). The three plugin hooks still run inside the daemon (rust/aira-intel/crates/intel-tools/src/plugin_runner.rs:303, rust/aira-intel/crates/intel-store/src/overlay.rs:176, rust/aira-intel/crates/intel-log/src/plugin.rs:35). The plan covered checkers only. |
| ARCH-8 | not fixed | Same crate split. Three redactors (rust/aira-intel/crates/intel-tools/src/util.rs:73, rust/aira-intel/crates/intel-log/src/diagnose.rs:95, rust/aira-intel/crates/intel-proto/src/redact.rs:75) and two deny lists (rust/aira-intel/crates/intel-tools/src/util.rs:247, rust/aira-intel/crates/intel-log/src/source.rs:498). Not in the v3 plan. |
| ARCH-9 | not fixed | Parameters are still written by hand on both sides; one copy was added (cmd/aira/intel.go:477-484). Not in the v3 plan. |
| ARCH-10 | not fixed | LLM, SCIP and `gpu-cmd` code still shipped; `effective_vram_budget` (rust/aira-intel/crates/intel-proto/src/config.rs:413) is called only from a test. |
| PROTO-1 | partly fixed | Checkers now report an outcome each, and failures give unevaluated or partial. An impact-plugin failure is still a warning on an ok answer (rust/aira-intel/crates/intel-tools/src/impact.rs:354), and an explicit missing target gives ok (rust/aira-intel/crates/intel-tools/src/impact.rs:769-788). |
| PROTO-2 | partly fixed | Both streams are read and clusters are printed. With no known exit code, an unrecognised log still gives ok with 0 failures (rust/aira-intel/crates/intel-log/src/diagnose.rs:395). That case is outside what the plan promised. |
| PROTO-3 | partly fixed | A ready index keeps serving during a sync and survives a kill (run by a verifier). A killed first build stays 'building' until an explicit sync (rust/aira-intel/crates/intel-store/src/sqlite.rs:494-506, rust/aira-intel/crates/intel-server/src/backend.rs:282). |
| PROTO-4 | partly fixed | Longer limits for long jobs. No deadline in the request, no cancellation; the fast pool has none either (rust/aira-intel/crates/intel-server/src/lib.rs:288-292). |
| PROTO-5 | partly fixed | `aira intel status` shows the real state. Errors, timeouts and metrics still say `missing` (internal/intelclient/client.go:451-558, rust/aira-intel/crates/intel-server/src/backend.rs:677-697). |
| PROTO-6 | not fixed | No build id; unknown request parameters are still ignored. A protocol mismatch is refused (see ARCH-5). |
| PROTO-7 | not fixed | Outline of one file at a 500-token budget: about 1,400 to 1,500 tokens. Preflight at 600: 18.4 KB, because `test_paths` are not counted. Caller lists overshoot by about 1.5 to 1.65 times. Scout still never sets `truncated` (rust/aira-intel/crates/intel-server/src/backend.rs:918-925). `test_paths` is on the author's v3.1 list. |
| PROTO-8 | not fixed | Reproduced with a hung endpoint at default timeouts (rust/aira-intel/crates/intel-server/src/lib.rs:268-270, rust/aira-intel/crates/intel-scout/src/scout.rs:212). Only reachable with a GPU endpoint configured. Not in the v3 plan. |
| PROTO-9 | partly fixed | Paths are made absolute for inspect, docs and impact (internal/intelclient/client.go:802-839), not for diagnose (cmd/aira/intel.go:486-487). Diagnosis outside a git repo is still refused (rust/aira-intel/crates/intel-proto/src/rpc.rs:91). |
| PROTO-10 | partly fixed | Two codes were registered; four are still missing (internal/codes/codes.go:414-418). Auto-start (internal/intelclient/client.go:333) and the stub backend (rust/aira-intel/crates/intel-server/src/backend.rs:943-1004) remain. |
| IDX-1 | partly fixed | The main case is fixed: 230 of 230 call sites of `ExitForCode` and 254 of 254 of `evaluateAdmitQueue`. Still empty with status ok: Go `f[T](x)` calls (rust/aira-intel/crates/intel-parse/src/treesitter.rs:1414), Rust calls inside macros (rust/aira-intel/crates/intel-parse/src/treesitter.rs:1259), and uses that are not calls. |
| IDX-2 | partly fixed | As PROTO-3: only a killed first build, or a v2 index already stuck, is left (rust/aira-intel/crates/intel-store/src/sqlite.rs:1467). |
| IDX-3 | partly fixed | A feature worktree can no longer move the base commit. Its config can still change the base contents (rust/aira-intel/crates/intel-store/src/sqlite.rs:564), and `recent_commits` still lists commits outside the caller's history (rust/aira-intel/crates/intel-store/src/sqlite.rs:2144-2183). |
| IDX-4 | fixed | Vector hits carry real line ranges and share an id with the text hit (rust/aira-intel/crates/intel-store/src/sqlite.rs:4214). |
| IDX-5 | partly fixed | Commit rows are gone from the embeddings, and files and names new in the PR are blocked. Two leaks remain: changed document sections (rust/aira-intel/crates/intel-scout/src/eval.rs:566) and names merely mentioned before (rust/aira-intel/crates/intel-scout/src/eval.rs:1125). |
| IDX-6 | partly fixed | A failing plugin keeps the earlier edges and records the error (rust/aira-intel/crates/intel-store/src/sqlite.rs:880-902). The plugin can still read uncommitted code or the caller's worktree (rust/aira-intel/crates/intel-store/src/sqlite.rs:3594-3607). |
| IDX-7 | partly fixed | The v3 upgrade clears code hashes once (rust/aira-intel/crates/intel-store/src/schema.rs:147-157), and changed excludes take effect on the next sync. There is no parser or config fingerprint, and a file grown past 4 MiB keeps its old rows (rust/aira-intel/crates/intel-store/src/sqlite.rs:630). |
| IDX-8 | fixed | Keys are now `doc:<path>:<slug>` and search filters by model (rust/aira-intel/crates/intel-store/src/sqlite.rs:2519). Rows of a retired model are never pruned (rust/aira-intel/crates/intel-store/src/sqlite.rs:1374). |
| IDX-9 | not fixed | Document text is still stored several times (rust/aira-intel/crates/intel-store/src/schema.rs:471, rust/aira-intel/crates/intel-store/src/schema.rs:555). Not in the v3 plan. |
| IDX-10 | not fixed | The SCIP code is unchanged; the results document defers it. |
| SURF-1 | partly fixed | Qualified and method calls are found. The suggested Go test command names only the first test package in alphabetical order (rust/aira-intel/crates/intel-tools/src/inspect.rs:1267-1285). |
| SURF-2 | fixed | A background sync no longer blocks reads on a ready index (rust/aira-intel/crates/intel-store/src/sqlite.rs:494-506). |
| SURF-3 | partly fixed | An unmatched target gives E_NOT_FOUND. An unknown `--base` still gives a clean, empty result (rust/aira-intel/crates/intel-tools/src/util.rs:1212-1237), and a misspelt symbol is matched loosely without a mark (rust/aira-intel/crates/intel-tools/src/impact.rs:530-545). |
| SURF-4 | fixed | The CLI sends the job name, not the stderr path; tested (cmd/aira/intel_test.go:357). |
| SURF-5 | partly fixed | Fixed for inspect, docs, impact and the SCIP path (internal/intelclient/client.go:770-839). Not for diagnose (cmd/aira/intel.go:486-487). |
| SURF-6 | not fixed | A name with no exact match still returns near matches as ok (rust/aira-intel/crates/intel-tools/src/inspect.rs:627-655). All same-name definitions are listed with qualified names, so that part of the ambiguity is visible. Not in the v3 plan. |
| SURF-7 | partly fixed | Status is right. Sync has 300 s; the longest recorded sync took 273 s, so the margin is small (internal/intelclient/client.go:31). |
| SURF-8 | not fixed | The response has no worktree field (internal/intelclient/protocol.go:87-98). Not in the v3 plan. |
| SURF-9 | not fixed | Same measurements as PROTO-7. Not in the v3 plan. |
| SURF-10 | not fixed | A design opinion, not a defect; the operations are still bundled. |
| LOG-1 | fixed | The job is sent and both streams are read (rust/aira-intel/crates/intel-log/src/source.rs:255). |
| LOG-2 | partly fixed | Kills come first and an unparsed non-zero exit is unevaluated. The excerpt often lacks the last lines (rust/aira-intel/crates/intel-log/src/diagnose.rs:491), and an unknown exit code still gives ok (rust/aira-intel/crates/intel-log/src/diagnose.rs:395). |
| LOG-3 | fixed | Panic headers with a thread id are parsed; confirmed by running. |
| LOG-4 | partly fixed | Clusters, locations, rerun commands and warnings are printed. When diagnosis itself fails, the text form drops code and message (cmd/aira/confine_wait.go:250). |
| LOG-5 | partly fixed | `=== CONT`, `-json`, build and vet are fixed, and race stacks are kept. Left: `=== NAME` lines, a race in plain output counted twice (rust/aira-intel/crates/intel-log/src/parsers/go_test.rs:812), a rerun command that matches nothing after a timeout (rust/aira-intel/crates/intel-log/src/parsers/go_test.rs:675), and the first log line taken as the failure (rust/aira-intel/crates/intel-log/src/parsers/go_test.rs:654). |
| LOG-6 | partly fixed | All parsers run and merge; warnings no longer count. A handled traceback can still be the only thing reported when the job fails later for another reason (crafted log; no real case shown). |
| LOG-7 | not fixed | Same defect as SEC-1 (rust/aira-intel/crates/intel-log/src/diagnose.rs:312-320). Built-in parsers now always run beside a plugin. Not in the v3 plan. |
| LOG-8 | not fixed | Three failures with one cause still give three clusters. Not in the v3 plan. |
| LOG-9 | not fixed | The pytest collection and `cargo check -p` rerun commands are still wrong; reproduced on a real job. Not in the v3 plan. |
| LOG-10 | not fixed | A design opinion, not a defect. Its factual point, that a git scope is needed, still holds (rust/aira-intel/crates/intel-proto/src/rpc.rs:91). |
| SEC-1 | not fixed | Reproduced over MCP: a query runs the commands in the repo's `.aira/config` (rust/aira-intel/crates/intel-log/src/diagnose.rs:314-320, rust/aira-intel/crates/intel-store/src/overlay.rs:409-411). Not in the v3 plan. |
| SEC-2 | partly fixed | Direct reads refuse `..` and links that leave the worktree (rust/aira-intel/crates/intel-tools/src/util.rs:365). The overlay still follows links (rust/aira-intel/crates/intel-store/src/overlay.rs:323). |
| SEC-3 | partly fixed | Wider patterns in two crates. JSON values by key (rust/aira-intel/crates/intel-tools/src/impact.rs:2276), signatures (rust/aira-intel/crates/intel-tools/src/inspect.rs:1300) and indexed ledger fields (rust/aira-intel/crates/intel-tools/src/docs.rs:385) still come back in clear. |
| SEC-4 | partly fixed | `.env`, `.env.*`, `*.pem`, `*.key` and two SSH key names are refused (rust/aira-intel/crates/intel-tools/src/util.rs:247). `config/prod.env`, the example in the finding, is not. |
| SEC-5 | partly fixed | The checker runner kills its process group on a timeout. All three runners still wait on a leftover child after a normal exit (rust/aira-intel/crates/intel-log/src/plugin.rs:129, rust/aira-intel/crates/intel-store/src/overlay.rs:235, rust/aira-intel/crates/intel-tools/src/util.rs:976). |
| SEC-6 | not fixed | README.md:135 and README.md:137 are unchanged; the opt-in GitHub lookup is still not in the user documentation (rust/aira-intel/crates/intel-tools/src/impact.rs:1804). Not in the v3 plan. |
| SEC-7 | not fixed | Nothing tells the agent that returned repo text is data, not instructions (cmd/aira/mcp_intel.go:122-128). Not in the v3 plan. |
| SEC-8 | not fixed | Every changed blob is read before the size check (rust/aira-intel/crates/intel-store/src/sqlite.rs:620, rust/aira-intel/crates/intel-store/src/sqlite.rs:630). By reading; not exercised. Not in the v3 plan. |
| SEC-9 | not fixed | Reproduced: `aira-intel eval --base=--output=<file>` overwrites the file (rust/aira-intel/crates/intel-server/src/backend.rs:2135-2151). Local command only. Not in the v3 plan. |
| SEC-10 | not fixed | More copies than before (see ARCH-8). One Go copy of the loopback check was removed. |
| OPS-1 | fixed | Auto-sync runs only when the default branch commit differs from the base (rust/aira-intel/crates/intel-server/src/backend.rs:303-309). |
| OPS-2 | partly fixed | As PROTO-3. |
| OPS-3 | not fixed | Indexing still runs in the daemon. Peak memory was 1.61 GB against a 1.5 GiB soft limit (Makefile:215-216), with many review queries running. No kill since v3 was installed. Not in the v3 plan. |
| OPS-4 | partly fixed | Checkers run confined and are killed at 15 s, but the wait for admission counts against the 15 s (rust/aira-intel/crates/intel-tools/src/util.rs:940-950). |
| OPS-5 | partly fixed | One model, one request at a time, 4 GiB of GPU memory left free (Makefile:253-260). No memory cap, slice or VRAM reservation. |
| OPS-6 | partly fixed | Recorded syncs fit the new limit. A full first embed (455 s and more) would not (internal/intelclient/client.go:31). |
| OPS-7 | partly fixed | A missing Rust toolchain now stops the install clearly. README.md:155 still calls Rust optional, and releases ship no aira-intel. |
| OPS-8 | not fixed | Four databases: 2.2 GB plus 0.68 GB of write-ahead logs. No limit, checkpoint or size report. Not in the v3 plan. |
| OPS-9 | partly fixed | Status is fixed. Doctor has no memory, restart or size check, and its daemon line is a constant (rust/aira-intel/crates/intel-server/src/doctor.rs:98-106). |
| OPS-10 | not fixed | Auto-start remains (internal/intelclient/client.go:436-439), and docs/examples/fastest-ee-intel/README.md:52 still starts a second daemon. Not in the v3 plan. |
| T1 | partly fixed | The Rust tests and clippy now run in CI (.github/workflows/ci.yml:76-101), which was the main point. The Python adapter tests still run in no gate. |
| T2 | partly fixed | The end-to-end test cannot skip in CI, and a missing or stale named binary is an error (cmd/aira/intel_e2e_test.go:35-52). It still skips silently in a fresh worktree. |
| T3 | fixed | A test runs a failing plugin during a forced sync and checks that the edges survive (rust/aira-intel/crates/intel-store/tests/store_tests.rs:2230). |
| T4 | partly fixed | Failed syncs and the daemon's own auto-sync are tested (rust/aira-intel/crates/intel-server/src/backend.rs:2382). A killed first build is not. |
| T5 | partly fixed | More secret shapes are tested. The checks that harmless code is left alone call the redactor directly, so they miss that the old one runs first (rust/aira-intel/crates/intel-log/tests/diagnose_fixtures.rs:1808-1821). |
| T6 | fixed | Test programs no longer write to the real metrics file. |
| T7 | partly fixed | The live test in CI now ties the two sides together for the fields it uses. There are still no shared fixtures. |
| T8 | not fixed | With nine flags dropped on purpose, the round-trip test still passed (cmd/aira/intel_test.go:83-156). v3 did add a test that checks the diagnose parameters (cmd/aira/intel_test.go:357). |
| T9 | not fixed | No test compares the answer size with the budget. Not in the v3 plan. |
| T10 | not fixed | The end-to-end fixture still runs `git config user.name` and `user.email` with an unscrubbed environment (cmd/aira/intel_e2e_test.go:243-244, cmd/aira/intel_e2e_test.go:170-181). Not in the v3 plan. |
| N1 | fixed | Receiver calls are found and labelled `name`, with a note. |
| N2 | partly fixed | The +77% claim is withdrawn in plain words, and the arms were re-run with a grep arm. That arm mishandles 39 of the 120 cases (docs/dev/aira-intel-eval-matrix.py:235-256). |
| N3 | partly fixed | Three of its five gaps are closed: a results document, a grep baseline and a committed harness. No model ran the tasks, so agent turns and correctness are still not measured. |
| N4 | not established | Whether agents use the tools cannot be told from the metrics, which mix agents, tests and reviewers. Not something a PR could fix. |
| N5 | not fixed | Declined, not missed: nothing was deleted, the gate is reported as failed, and the LLM stays off by default. |
| N6 | partly fixed | The decision was made on cleaner data: embeddings missed the gate and stay off. The code is kept. |
| N7 | not fixed | SCIP, structured query, PR snapshot and the commit text index are all still there. Not in the v3 plan beyond a remark. |
| N8 | not fixed | Acknowledged and scheduled: the author's own table shows it for outline, package preflight and docs search, with v3.1 targets (docs/dev/2026-12-25-aira-intel-eval-results.md:138). |
| N9 | partly fixed | v3 has a plan, a PR and CI, and the branch has three commits that fix review findings. No review record is linked from the PR. |
| N10 | fixed | New test runs stay out of the metrics (T6). Whether old rows were removed was not checked. |

## Findings by area

Within each area the order is by severity. "Verifier" is the second reviewer's own note; "I" in it means the verifier. Where a verifier found the first wording unfair or wrong, the entry has been reworded. Paths inside example logs (such as `q/q_test.go`) belong to scratch projects.

These ids were changed because the first form overstated the finding: `store-schema/interrupted-first-build-never-recovers` is now `interrupted-first-build-not-recovered`; `server-concurrency/doctor-hides-failed-sync-and-invents-daemon` is now `doctor-omits-failed-sync`; `security/diagnose-tail-reads-any-file` is now `diagnose-tail-reads-files-outside-repos`; `security/old-redactor-runs-first-and-corrupts-code` is now `old-redactor-runs-first-and-alters-code`; `security/embed-and-index-use-old-redactor` is now `embed-and-scout-use-old-redactor`; `eval-validity/grep-baseline-crippled` is now `grep-baseline-merge-subjects`; `eval-validity/keep-rule-cannot-fail` is now `keep-rule-met-by-construction`; `eval-validity/token-saving-three-tasks-and-wrong-face` is now `token-saving-fragile`; `ci-install-ops/ollama-unit-lacks-planned-caps` is now `ollama-unit-has-no-memory-or-cpu-cap`; `prior-sweep/pr-claim-every-p0-p1-fixed` is now `pr-claim-every-p0-p1`; `prior-sweep/ollama-unit-caps-promised-not-present` is now `ollama-unit-caps-not-present`.

### Store and schema

13 findings: 1 high, 1 medium, 11 low.

#### store-schema/base-pinned-to-stale-local-branch

**The shared base follows the local default branch, which on this machine is 30 to 552 commits behind origin in three of four repos; queries from ordinary worktrees are then about ten times slower and do not speed up on repeat**

- Verdict: confirmed. Severity: high. Kind: false-fail. Observed by running.
- Where: rust/aira-intel/crates/intel-store/src/git.rs:57 (`refs/heads/{branch}`); same rule in rust/aira-intel/crates/intel-server/src/backend.rs:132 (`resolve_default_branch_sha`); cache cap at rust/aira-intel/crates/intel-store/src/overlay.rs:29
- Evidence: origin/HEAD is read only for the branch NAME; the commit used is refs/heads/&lt;name>. Agents here branch worktrees from origin/master and rarely fast-forward local master. Measured `git rev-list --count master..origin/master`: fastest-ee 120, stoner 30, flavour-kernel 552, aira 0. The base therefore stays at the old commit, and the overlay must parse everything that landed since. Auto-sync compares the same local ref, so it never fires and nothing corrects this.

  Installed tool, `aira intel inspect --op symbol main`, daemon-side elapsed_ms from intel-metrics.jsonl:
  - stoner main checkout: overlay 2, 1350 and 739 ms. Worktree \~/tmp/st-la-s6: overlay 1021, 11804, 14672 and 18105 ms; the third exceeded the client's 15 s limit and returned U_INTEL_TIMEOUT.
  - flavour-kernel main checkout: overlay 14, 3884 ms. Worktree \~/tmp/rev-b1a-r3, which contains origin/master: overlay 3254, 65238, 69669 and 62842 ms; three of three timed out.

  Repeat queries do not get faster, because the parsed-overlay cache holds 512 files and evicts half when full. Probe (debug build): 400 changed files gave 2939, 316, 385, 405 ms; 1000 files gave 14400, 14359, 8776, 13877 ms.

  v2 had the same cache cap, but its base followed the caller's HEAD, so a sync shrank the overlay. Pinning is the right idea; the ref chosen is the problem.

  Caveats: the box was heavily loaded (load average about 110 when I checked later), so the absolute times are inflated; the main-checkout and worktree queries ran back to back. I do not attribute fastest-ee to this: its inspect was also slow from the main checkout with overlay 2.
- For fairness: Pinning to the local default branch tip is what the earlier review asked for (ARCH-1) and what the v3 plan specifies (docs/plans/2026-12-25-aira-intel-v3-hardening-and-honest-eval-plan.md:80). The code does what was designed. The finding is about that design meeting a machine where local `master` is rarely fast-forwarded.
- Suggestion: Resolve the base from refs/remotes/origin/&lt;default> when it exists and local &lt;default> is its ancestor, in both resolvers (or have the server call the store's function). Separately, size the overlay cache per worktree, or do not evict entries used by the current query.
- Verifier: Code: rust/aira-intel/crates/intel-store/src/git.rs:57 builds refs/heads/{branch} (origin/HEAD gives only the name); rust/aira-intel/crates/intel-server/src/backend.rs:132-141 does the same, and auto-sync (rust/aira-intel/crates/intel-server/src/backend.rs:303-309) compares base_sha to that same local ref, so nothing corrects it. Counts re-measured: fastest-ee 120 behind (596 files differ), stoner 30 (1023), flavour-kernel 552 (5951), aira 0. The reviewer's timings are in \~/.local/state/aira/intel-metrics.jsonl as quoted. I re-ran the installed tool on stoner, alternating: main checkout overlay 2 = 2.6 s and 1.5 s; worktree \~/tmp/st-la-s6 overlay 1021 = 14.8 s and 13.9 s (load average about 100). No speed-up on repeat, as rust/aira-intel/crates/intel-store/src/overlay.rs:29,72-80 predicts (512 entries shared by all worktrees, half evicted on overflow). Two qualifications: (1) in my run neither query exceeded the 15 s client limit, so 'mostly time out' holds for flavour-kernel (3 of 3) but is borderline for stoner; absolute times are load-inflated. (2) Pinning to the local default branch tip is what the v2 note ARCH-1 proposed and what v3 plan line 80 states, so the code matches its plan; this is a design consequence on this machine, not an implementation slip. The cache cap half of the cause predates v3.

#### store-schema/shared-base-uses-callers-config

**The commit is pinned but the config is not: a sync from a feature worktree applies that worktree's exclude_globs and plugins to the shared base**

- Verdict: confirmed. Severity: medium. Kind: wrong-result. Observed by running.
- Where: rust/aira-intel/crates/intel-store/src/sqlite.rs:564 (try_load_aira_config(wt)); rust/aira-intel/crates/intel-server/src/backend.rs:1564 (default_branch_sync_scope falls back to the caller)
- Evidence: Probe: main has lib/f.py defining `target`. A feature worktree has an uncommitted .aira/config with exclude_globs ["lib/\*\*"]. After a sync from main, find_symbols(target) from main returns 1. After a sync from the feature worktree, the same query from main returns 0, with status Ready, complete true and last_sync_error None. The excluded paths are treated as deleted from the base.

  An explicit `sync` always uses the caller's scope. Auto-sync substitutes the main checkout only when its HEAD equals the default commit. That is not so in flavour-kernel today: its main checkout is on docs/land-session-plans and `status` counts overlay files there. The next sync from a worktree with the normal config restores the rows, but auto-sync will not start one until the branch moves.
- Suggestion: Read the config for a base sync from the pinned commit (`git show <base_sha>:.aira/config`), not from the caller's directory.
- Verifier: Code: run_base_sync loads try_load_aira_config(wt) from the caller's worktree (rust/aira-intel/crates/intel-store/src/sqlite.rs:564); excluded paths never enter tracked_map (583-586) so their existing rows fall into deleted_paths (595-599) and are purged, while status is written Ready/complete. default_branch_sync_scope (rust/aira-intel/crates/intel-server/src/backend.rs:1564-1577) substitutes the main checkout only when its HEAD equals the default sha; flavour-kernel's main checkout is on docs/land-session-plans, confirmed. Reviewer's log shows 1 hit before, 0 after, Ready, no error. Trigger is narrow (a worktree whose intel config differs from the default branch's), but editing config in a feature worktree and syncing to test it is this repo's mandated workflow, and the result is a silent incomplete base for every session.
- Same defect as `server-concurrency/shared-base-uses-callers-config`.

#### store-schema/reader-mixes-base-sha-and-rows

**A query reads base_sha, computes the overlay, then reads rows in a separate snapshot; a sync committing in between returns another commit's line numbers as fact**

- Verdict: confirmed. Severity: low (reviewer: medium). Kind: concurrency. Observed by running.
- Where: rust/aira-intel/crates/intel-store/src/sqlite.rs:1008 (require_ready_base) and every caller, e.g. symbols_in_file at 1512
- Evidence: No read transaction is held, so each SELECT on the pooled reader sees the newest commit. The same gap existed in v2; it is not a v3 regression.

  Probe: the base is at A and a feature worktree is also at A, with one unrelated dirty file and a 2 s delta plugin to widen the window. While symbols_in_file(f.py) runs from that worktree, main commits B, which moves `target` down 50 lines, and syncs. Result: `target` at line 51; the file in that worktree has it at line 1. The same query without the race returned 1. No error or flag was set.

  The window is the overlay computation: git status plus diff alone took 0.2 to 4.6 s on the worktrees I timed. Only queries that overlap a base move are affected; the next one is right.
- Suggestion: BEGIN a deferred read transaction on the reader before reading base_sha and end it when the connection returns to the pool. Ideally keep one snapshot per RPC, next to the existing RpcOverlayGuard.
- Verifier: Code: require_ready_base (rust/aira-intel/crates/intel-store/src/sqlite.rs:1008-1031) reads meta on a pooled reader with no transaction, load_overlay_for_query runs next, then symbols_in_file (1512-1541) issues a fresh autocommit SELECT; open_reader_connection (rust/aira-intel/crates/intel-store/src/schema.rs:78) starts no transaction. Reviewer's saved log shows quiet=line 1, racing=line 51. Probe not rerun by me. Severity lowered: it needs a base-sync commit to land inside one query's overlay window, affects only files changed by that base move, and the next query is right. (The reviewer's draft said v3 introduced this. That was wrong: v2 dropped its connection lock before computing the overlay, too. The sentence has been corrected above.)

#### store-schema/unparsed-file-keeps-stale-rows

**A file that grows past 4 MiB or turns binary keeps its old symbols, served as current after a successful sync**

- Verdict: confirmed. Severity: low (reviewer: medium). Kind: wrong-result. Observed by running.
- Where: rust/aira-intel/crates/intel-store/src/sqlite.rs:630 (returns None) and 728-730 (only deleted and parsed paths are purged)
- Evidence: Probe: commit A has g.py with `def gone()`. Commit B replaces it with `def other()` plus more than 4 MiB of comments. The sync to B returns Ready, base == B, overlay 0 and no error. symbols_in_file(g.py) still returns `gone` at line 1, which no longer exists.

  The overlay cannot mask it, because base equals HEAD. The stored blob hash also never advances, so the blob is read again on every sync. This is the second half of v2 finding IDX-7.
- Suggestion: Purge every path in to_index, not only those that parsed, and insert a files row with zero symbols for a skipped file.
- Verifier: Code: the parse closure returns None for >4 MiB or NUL-in-first-8 KiB (rust/aira-intel/crates/intel-store/src/sqlite.rs:630-634); paths_to_purge holds only deleted paths and parsed items (728-731), and no files row is written, so old symbols stay and the blob is re-read every sync. Reviewer's log: base==B, overlay 0, no error, symbol 'gone' still returned. Severity lowered from medium: it needs an already-indexed code or markdown file to cross 4 MiB or turn binary, which is rare; the result is silent and persistent when it happens. This is the unfixed half of v2 IDX-7, whose suggested fix ('purge every path in to_index') was not applied.

#### store-schema/interrupted-first-build-not-recovered

**A 'building' status left by a dead process is still refused, and is reported as syncing=true when nothing is running, until someone runs an explicit sync**

- Verdict: confirmed. Severity: low (reviewer: medium). Kind: false-fail. Observed by running.
- Where: rust/aira-intel/crates/intel-store/src/sqlite.rs:1467 and :2998; rust/aira-intel/crates/intel-server/src/backend.rs:282 (`maybe_spawn_with_result` returns false when the index is not complete)
- Evidence: v3 no longer writes 'building' over a ready index, so the main v2 case is gone. Two cases remain: (a) a v2 index already stuck when v3 first opens it; (b) a first build killed before its commit.

  Probe for (a): an index with all rows and a base_sha, status 'building', complete '0', user_version 2. Opened by v3 it returns status Building, syncing true and `index not ready`. Migration does not repair it, and auto-sync skips any incomplete index. For the user, intel-tools/src/util.rs says 'base index build is still in progress', which is false.

  An explicit sync repairs it, and `aira install` runs one for registered projects. The four live indexes are all ready.
- Suggestion: Report syncing only from the in-memory active_syncs entry. When status is 'building' or 'error' and no sync is active, let auto-sync start one, or treat it as missing so the message says to run sync.
- Verifier: Code: sync writes status=building outside the transaction when no ready base exists (rust/aira-intel/crates/intel-store/src/sqlite.rs:494-506); read_base_index_state sets syncing from the persisted status (2998), index_state repeats it (1467); maybe_spawn_with_result returns false when !index_state.complete (rust/aira-intel/crates/intel-server/src/backend.rs:282); migrate() (rust/aira-intel/crates/intel-store/src/schema.rs:108-163) does not touch meta.status. rust/aira-intel/crates/intel-tools/src/util.rs:533 says 'still in progress'. Severity lowered from medium: v3 removed the main v2 case (a ready index is no longer taken offline); what remains is a first build killed mid-way or a v2 index already stuck at upgrade. In both the refusal itself is correct (no complete base, or one explicit sync away); the defect is the false 'in progress' / syncing=true label and no automatic retry. An explicit sync or `aira install` repairs it, and none of the four live indexes is in this state.
- Same defect as `server-concurrency/interrupted-first-sync-stuck-building`.

#### store-schema/recent-commits-not-in-callers-history

**recent_commits lists default-branch commits that are not in the caller worktree's history**

- Verdict: confirmed. Severity: low (reviewer: medium). Kind: wrong-result. Observed by running.
- Where: rust/aira-intel/crates/intel-store/src/sqlite.rs:2110-2186
- Evidence: The code adds base..HEAD commits, then appends the stored base commits with no reachability filter.

  Probe: a feature worktree is at commit A, and main then changes f.py in a commit 'later on main'. recent_commits(f.py) from the feature worktree returns ['later on main', 'A']; `git log -- f.py` in that worktree returns only 'A'. Nothing marks the first commit as outside the caller's history.

  Pinning fixed the reverse case, where another feature branch's commits appeared; this half of IDX-3 remains.
- Suggestion: When the caller's HEAD differs from base_sha, use `git log HEAD -- <path>` in the worktree, or keep only commits reachable from merge-base(HEAD, base).
- Verifier: Code: rust/aira-intel/crates/intel-store/src/sqlite.rs:2125-2141 adds base..HEAD commits, then 2144-2183 appends stored base commits with no reachability check. Reviewer's log: tool returns ['later on main','A'], git log in the worktree returns 'A'. Applies when the worktree is behind the base. Severity lowered: the output is a list of recent commits touching the path, used as context in inspect and docs; it carries no statement about the worktree's file content. The defect is that default-branch commits are not labelled as outside the caller's history.

#### store-schema/concurrent-v2-migration-locked

**Two connections opening a v2 index at the same time: all but one fail at once with 'database is locked'**

- Verdict: confirmed. Severity: low. Kind: concurrency. Observed by running.
- Where: rust/aira-intel/crates/intel-store/src/schema.rs:108-119; no single-flight in rust/aira-intel/crates/intel-store/src/sqlite.rs:932 (writer_connection_for_scope)
- Evidence: user_version is read outside the transaction, and the transaction is deferred. The first write has to upgrade a read snapshot, which SQLite refuses at once instead of waiting out the 5 s busy timeout.

  Probe: a v2 database with 800,000 edges (fastest-ee has 829,799), four openers 100 ms apart. The first succeeded after 21 s (debug build, busy box). The other three failed in 33, 1 and 11 ms with 'add edges.dst_name column: database is locked'. This also happens inside one daemon, because concurrent first requests each open their own connection.

  No data is harmed: a later open succeeded with every dst_name filled. The cost is internal errors for queries arriving while the first migration runs.
- Suggestion: Use an Immediate transaction, re-read user_version inside it, and hold a per-DB lock around the first open.
- Verifier: Code: migrate() reads user_version outside the transaction and uses a deferred conn.transaction() (rust/aira-intel/crates/intel-store/src/schema.rs:108-119); the IF NOT EXISTS base SQL takes a read snapshot, and SQLite does not invoke the busy handler when upgrading an open read transaction, which matches the 1-33 ms failures in the reviewer's log. writer_connection_for_scope (rust/aira-intel/crates/intel-store/src/sqlite.rs:932-950) has no single-flight, so two first requests in one daemon can both migrate. No data loss. One-time per database on upgrade and already past for the four indexes here; AIRA also has no migration obligation. Probe not rerun by me.

#### store-schema/error-stamped-over-ready-by-second-process

**'A ready index is never overwritten' holds inside one process only: a second process whose first build fails marks a freshly ready index as error**

- Verdict: confirmed. Severity: low. Kind: concurrency. Observed by running.
- Where: rust/aira-intel/crates/intel-store/src/sqlite.rs:540 (has_ready_base is decided before the work starts)
- Evidence: Probe with two store instances on one database, equivalent to the daemon plus `aira-intel sync --direct` because the sync locks are in memory. Process 2 starts a first build and sees no ready base. Process 1 builds and commits Ready. Process 2 then fails its final transaction with 'database is locked' (I held the write lock for 8 s to force it). Final state: status Error, complete false, and find_symbols returns 'index not ready', although process 1's rows are complete. Auto-sync will not repair it.

  This needs a first build and two processes, so it should be rare.
- Suggestion: In the error path, re-read the status inside a transaction and write 'error' only if it is still not ready.
- Verifier: Code: has_ready_base is computed at sync start (rust/aira-intel/crates/intel-store/src/sqlite.rs:488-506) and the error path writes status=error whenever it was false (538-548), without re-reading; the sync lock is an in-process mutex. Reviewer's log shows final state Error/complete=false after process 1 reached Ready. Needs a first build, two processes (`--direct` exists: rust/aira-intel/src/main.rs:301) and a lock timeout that falls between the other process's commit and the error write. Probe not rerun by me.

#### store-schema/two-process-sync-mixes-commits

**Two processes syncing across a branch move can commit rows from one commit under another commit's base_sha**

- Verdict: confirmed. Severity: low. Kind: concurrency. Observed by running.
- Where: rust/aira-intel/crates/intel-store/src/sqlite.rs:574 (existing_files read before the write transaction)
- Evidence: Probe with two store instances. Store 2 computes its changes for target B, then waits 3 s in a plugin. main moves to C (f.py shifted by 50 lines), and store 1 syncs to C and commits. Store 2 then commits its older set and writes base_sha = B. A worktree checked out at B asks for f.py and gets `target` at line 51 (real line 1), with overlay_files 0, Ready and no error.

  The next sync repairs it, because blobs are compared per file. It needs --direct or a run without the socket alongside the daemon.
- Suggestion: Hold an OS file lock beside the database for the whole sync. That also covers error-stamped-over-ready-by-second-process.
- Verifier: Code: existing_files is read on a reader before the write transaction (rust/aira-intel/crates/intel-store/src/sqlite.rs:574-577), the change set is computed from it, and base_sha is written at the end (913-919) with no cross-process lock or re-check. Reviewer's log shows store 2 committing base=B after store 1 committed C, and a worktree at B getting line 51 with overlay 0. Self-heals at the next sync. Needs --direct or a socket-less run beside the daemon. Probe not rerun by me.

#### store-schema/default-branch-fallbacks-move-base

**Without a usable origin/HEAD, the base can still follow the caller's branch or change with the main checkout's branch**

- Verdict: confirmed. Severity: low. Kind: wrong-result. Observed by running.
- Where: rust/aira-intel/crates/intel-store/src/git.rs:71-93
- Evidence: Case 1: default branch `develop`, refs/remotes/origin/develop present, origin/HEAD unset (the normal state after `git init` plus `git remote add`). A sync from the main checkout sets the base to develop; a sync from a feature worktree sets it to the feature tip. This is the v2 behaviour, now limited to explicit syncs, because auto-sync finds no default ref and never runs.

  Case 2: both `main` (stale) and `master` exist, with no origin/HEAD. With the main checkout on master, the resolver returns master. After `git checkout -b topic` there, it returns the stale main.

  Neither case applies to the four repos indexed here: each has only master.
- Suggestion: Store the chosen branch name in meta on the first build and reuse it. When no default can be established, use the main checkout's HEAD, not the caller's.
- Verifier: Code: rust/aira-intel/crates/intel-store/src/git.rs:71-93. With no origin/HEAD and neither main nor master, the store falls back to head_sha(worktree_dir), i.e. the caller's HEAD, while the server resolver returns None (its own test, rust/aira-intel/crates/intel-server/src/backend.rs:2693-2703, asserts this), so auto-sync never runs and an explicit sync from a feature worktree moves the base. Case 2 follows from head_is_master reading the common dir HEAD. The HEAD fallback is documented in the function's doc comment as intended for custom-branch test repos, and rust/aira-intel/crates/intel-store/tests/store_tests.rs:2571 covers the stale-main-beside-master case while the main checkout is on master; the residual is real but partly by stated design. Does not apply to the four repos indexed here.

#### store-schema/cache-file-removed-under-daemon

**If the index file is deleted while the daemon runs, sync reports Ready but every query says the index is missing until the daemon restarts**

- Verdict: confirmed. Severity: low. Kind: false-pass. Observed by running.
- Where: rust/aira-intel/crates/intel-store/src/sqlite.rs:932-1006 (cached connections are never checked against the path)
- Evidence: Probe: sync, remove the cache directory, then sync with force twice. Both syncs return Ok(Ready). After each, index_state is Missing and find_symbols says 'base index missing (run sync first)'. The writer connection still points at the deleted file. Someone who clears \~/.cache to recover space and follows the message gets nowhere.
- Suggestion: When the path does not exist, drop the cached writer, reader pool and initialised flag for that database before opening.
- Verifier: Code: writer_connection_for_scope returns the cached connection without checking the path (rust/aira-intel/crates/intel-store/src/sqlite.rs:936-941), while require_ready_base (1013-1018) and index_state (1459-1462) test path.exists() first. Reviewer's log: two forced syncs return Ready, state Missing and 'run sync first' after each. Operator-caused and cured by a daemon restart.

#### store-schema/fts-errors-read-as-no-matches

**A failing full-text query is discarded and shown as zero matches**

- Verdict: confirmed. Severity: low. Kind: false-pass. Observed by running.
- Where: rust/aira-intel/crates/intel-store/src/sqlite.rs:1586 (`find_symbols`), :1998 (`search_docs`), :2251 (`find_files`): `if let Ok(mut stmt) = conn.prepare(...)` followed by `rows.flatten()`
- Evidence: Probe: on a healthy index, find_symbols('config parse') and search_docs('ahead logging') return 1 hit each. After dropping fts_symbols and fts_docs from the same database, both return Ok with 0 hits and no error. Dropping the tables is artificial; any prepare or read error on those tables takes the same path. The v2 notes listed this without an id, and it is unchanged.
- Suggestion: Propagate the prepare and row errors with map_err(sql_err)?, as the other queries in the file already do.
- Verifier: Code: `if let Ok(mut stmt) = conn.prepare(` at rust/aira-intel/crates/intel-store/src/sqlite.rs:1586, 1998, 2251 with rows.flatten() at 1604, 2016, 2261. Same pattern in v2 (35f71fae rust/aira-intel/crates/intel-store/src/sqlite.rs:1265, 1481, 1737), so it is unchanged, as the reviewer says. FTS terms are quoted by build_symbol_fts_terms, so ordinary user input does not reach this path; it needs a damaged or missing FTS table.

#### store-schema/wal-reader-test-cannot-detect-old-design

**The 'non-blocking WAL reader' test should also pass on the v2 single-connection design**

- Verdict: confirmed. Severity: low. Kind: test-porous. From reading.
- Where: rust/aira-intel/crates/intel-store/tests/store_tests.rs:2368-2382 (part 4 of the test at :2230)
- Evidence: The test holds BEGIN IMMEDIATE on an external rusqlite connection and checks that a read is quick. v2 blocked because sync held the store's own per-DB connection mutex, which an external connection does not hold, and WAL already lets readers pass an external writer. So this test should pass on v2 too. By reading only; I did not run it against v2.

  The store-level default-branch cases in this test, and the server's auto-sync pinning test, use repositories with no remote, so neither can see base-pinned-to-stale-local-branch.
- Suggestion: Run a real sync through the same store (a slow edges plugin works) while another thread reads, and add a case where refs/remotes/origin/main is ahead of refs/heads/main.
- Verifier: By reading, not by running: part 4 (rust/aira-intel/crates/intel-store/tests/store_tests.rs:2368-2382) holds BEGIN IMMEDIATE on an external rusqlite connection. v2 was already WAL (35f71fae rust/aira-intel/crates/intel-store/src/schema.rs:75) and its find_symbols took only the in-process connection mutex, which an external connection never holds, so this part would pass on the v2 design. The whole test would still fail on v2 through parts 1 to 3. Also confirmed: store_tests.rs has no remote in any repository, and the server pinning test (rust/aira-intel/crates/intel-server/src/backend.rs:2382) has no case with origin ahead of the local branch.

### Parsing, callers and blast radius

15 findings: 3 high, 8 medium, 4 low.

#### parse-callers/preflight-name-matches-presented-as-fact

**Preflight reports name-only matches as plain `prod_caller` / `test_target`, with no confidence field and no warning**

- Verdict: confirmed. Severity: high. Kind: wrong-result. Observed by running.
- Where: rust/aira-intel/crates/intel-tools/src/impact.rs:262-310 (blast loop) and :556 (`classify_impact_relation`); `ImpactNode` at rust/aira-intel/crates/intel-proto/src/tools.rs:296
- Evidence: edges_to returns Ast and Name edges. inspect passes the label on and adds caller_note. handle_preflight drops edge.confidence: ImpactNode has only file, hops, relation, target, unit_kind. Observed: `aira intel impact --op preflight --targets internal/gitremote/client.go --budget 8192` returned status ok, 304 nodes (truncated), all `prod_caller` hops=1, in 95 files, plus 492 test_paths out of 536 \*\_test.go files in the repo. The only warning was the budget one. By grep, internal/gitremote is imported by 3 production files (app/project.go, core/core.go, gitcontext/resolver.go) and 2 test files. `gitremote.New(` is called once in production (internal/app/project.go:357). The noise comes from the seeds `New` and `Error.Error` matching every `errors.New(` and `err.Error(`. The first node listed is cmd/aira/confine_dump.go::runConfineDumpCommand, which does not touch gitremote. The same happens with internal/domain/msg_types.go (295 nodes, 487 test files) and with internal/store/lease.go::systemClock.Now, where every `time.Now()` is a prod_caller (353 test files). An agent reads this as established blast radius.
- Suggestion: Carry `confidence` on ImpactNode. Add the same note that inspect gives. Do not expand hop 2 and 3 or fill test_paths from Name edges, or put those in a separate `possible_test_paths` count.
- Verifier: Reproduced with the installed tool: `impact --op preflight --targets internal/gitremote/client.go --budget 8192` gave status ok, 304 nodes, all `prod_caller` hops=1, 95 files, 492 test_paths, only the budget warning. grep: 3 production importers, 2 test importers, one `gitremote.New(` call (internal/app/project.go:357). First node cmd/aira/confine_dump.go::runConfineDumpCommand only has `err.Error()`. Code at origin/master: rust/aira-intel/crates/intel-tools/src/impact.rs has no reference to `confidence` at all; ImpactNode (rust/aira-intel/crates/intel-proto/src/tools.rs:296) has no such field. systemClock.Now preflight reproduced (231 nodes, 353 test paths). The msg_types.go figure was not reproduced: my run returned U_INTEL_TIMEOUT at 15 s.

#### parse-callers/real-callers-crowded-out-by-file-order

**The caller list is sorted by file and cut at the budget, so proven callers are dropped while name-only noise is kept**

- Verdict: confirmed. Severity: high. Kind: wrong-result. Observed by running.
- Where: rust/aira-intel/crates/intel-tools/src/inspect.rs:745-774 (dedup_edges re-sorts by file and line), :1310 (trim_edges stops at the first edge that does not fit)
- Evidence: The store sorts edges by confidence first (dedup_and_sort_edges, rust/aira-intel/crates/intel-store/src/sqlite.rs:3565), then inspect re-sorts them by file. Observed: `inspect internal/core/core.go::New` at 8192 tokens, the maximum allowed, returned 328 callers, of which 5 were `ast`: cmd/aira/tui.go:148, internal/daemon/rant_target.go:111 and :127, internal/daemon/server.go:1559, internal/core/core.go:395. The answer's own totals imply 210 `ast` callers (1090 minus 880). The other 323 returned were `errors.New` and similar. No setting returns the 210 real ones, because 8192 is the hard limit and there is no confidence filter. When all callers are `ast` there is also no total: ExitForCode at 900 tokens returns 31 of 230 callers, no `test` group, and only a generic 'output truncated' line.
- Suggestion: Within each group keep the store's order (scip, plugin, ast, then name). Always return per-group totals before trimming.
- Verifier: Reproduced: `inspect internal/core/core.go::New --budget 8192` returned 328 callers (288 cross_tree, 40 same_pkg, no test group), 5 `ast`, 322 `errors.New`; list ends alphabetically at internal/intelclient/client.go. The 210 figure is arithmetic from the note (1090-880) and agrees with grep (83 `core.New(` lines plus about 128 bare `New(` in internal/core). Code: store sorts by confidence first (sqlite.rs dedup_and_sort_edges), inspect.rs dedup_edges re-sorts by file, trim_edges breaks at the first edge that does not fit; MAX_BUDGET_TOKENS = 8192 (rust/aira-intel/crates/intel-proto/src/budget.rs:4) and InspectParams has no confidence filter. ExitForCode at 900: 31 callers, cross_tree only, no totals, generic warning. truncated=true is set honestly.

#### parse-callers/non-call-uses-silent-empty

**Constants, types and functions passed as values show no users, and the empty answer carries no caveat**

- Verdict: confirmed. Severity: high. Kind: false-pass. Observed by running.
- Where: rust/aira-intel/crates/intel-parse/src/treesitter.rs:1300-1430 (walk_go emits only calls and imports); rust/aira-intel/crates/intel-tools/src/inspect.rs:823-910 (caller_note only when name matches exist); rust/aira-intel/crates/intel-tools/src/impact.rs:262
- Evidence: (a) `impact --op preflight --targets internal/intelclient/protocol.go --budget 8192`: ok, not truncated, no warning, 34 nodes. None of the Go users of the file is among them. It lists 24 Rust nodes that import same-named types, plus internal/daemon/msg_wait_sm.go and board\*.go. (The Rust files are the other end of the wire protocol and do have to change with it, but they were reached by a coincidence of names.) The five cmd/aira files that use its constants (intel.go, mcp_intel.go, intel_test.go, mcp_intel_test.go, confine_wait_test.go) are all absent. (b) Preflight on internal/testdeadline/race.go: ok, 0 nodes, 0 tests, no warning. (c) `inspect internal/intelclient/protocol.go::ProtocolVersion`: callers {}, no note. (d) `inspect handleMCPInspect`: callers {}, though cmd/aira/mcp_intel.go:35 registers it. `inspect openOnce`: callers {}, though internal/store/store.go:621 assigns it. Read-only index query: 65 non-test Go functions have no edge at all, and 55 of them do appear elsewhere in non-comment Go lines. This is a scope limit carried over from v2, not a v3 regression, and v3 did not promise to index such uses. What is missing is the caveat.
- Suggestion: Smallest: when callers or blast_radius is empty, or the target is a const, type or var, add a fixed note such as 'only call sites and imports are indexed; uses as a value, type or constant are not: grep for the name'. Recording Go identifier and selector references as `references` edges would close it properly.
- Verifier: Reproduced all four parts. Preflight on internal/intelclient/protocol.go: ok, not truncated, no warning, 34 nodes, none in cmd/aira, though seven cmd/aira files use its constants (intel.go has 33 references). Preflight on internal/testdeadline/race.go: ok, 0 nodes, no warning. `inspect ...protocol.go::ProtocolVersion`, `handleMCPInspect` (registered at cmd/aira/mcp_intel.go:35) and `openOnce` (assigned at internal/store/store.go:621): callers {} at budget 8192, not truncated, no note. My read-only count: 61 of 2399 uniquely named non-test Go functions have no edge, 58 of them appear elsewhere in Go text (reviewer: 65 and 55). docs/guide/code-intel.md states no such limit. High stands for the preflight false-pass, since every constant and type target is affected. Two qualifications: this is a scope limit carried over from v2, not a v3 regression, and the plan's 'never silently empty' was written about name-matched calls, not about value, type or constant uses.

#### parse-callers/import-disproved-calls-kept-as-callers

**Calls that the file's own imports show go to another package are still listed as name callers**

- Verdict: confirmed. Severity: medium (reviewer: high). Kind: wrong-result. Observed by running.
- Where: rust/aira-intel/crates/intel-store/src/sqlite.rs:3754-3813 (classify_import_resolved_edge, final `return Some(EdgeConfidence::Name)`), :3891 (classify_dst_name_edge_match), called from edges_to at :1703
- Evidence: When a call's qualifier is a known import alias and the import matches no definition in the repo (standard library or third party), the function returns Name instead of None. In Go such a call can never reach a repo function or method of that name. Observed at budget 8192: `inspect internal/core/core.go::New` says 880 of 1090 callers are name matches; the index holds 864 `errors.New`, 7 `rand.New` and 5 `sha256.New` edges. `internal/store/lease.go::systemClock.Now`: 438 callers, of which 434 are `time.Now`. `internal/runner/cgroup_linux.go::linuxScope.Remove`: 157 callers, of which 150 are `os.Remove`. `internal/app/project.go::Open`: 138 of 141 are name matches, mostly `os.Open`, `unix.Open`, `sql.Open`. The Name label and caller_note are honest. The defect is that the resolver has the evidence to exclude these edges and keeps them. Bare calls are also matched to Go methods: `run(...)` accounts for 73 of the 145 callers of tuiRuntime.run, though a Go method cannot be called without a receiver.
- Suggestion: For Go, return None when the qualifier is an import alias and the target is a method, or the import path matches no package directory in the repo. Return None for an unqualified call when every target definition is a method.
- Verifier: Code confirmed: intel-store/src/sqlite.rs classify_import_resolved_edge ends in `return Some(EdgeConfidence::Name)` when the import matches no repo definition, and Go matching is by directory suffix (go_import_matches_dir), so `errors` provably matches nothing. Index (read-only) reproduces every count: errors.New 864, rand.New 7, sha256.New 5, time.Now 434, os.Remove 150, bare `run` 73; edge meta is `{"import_target":"errors"}`. Installed tool: 880 of 1090, 438 of 438, 157 of 157, 138 of 141, 145 of 145. Lowered to medium: inspect labels every one `name` and adds the note, so nothing is misstated here; the harm arrives through preflight (no label) and truncation order, which are rated separately. The exclusion is safe for Go only; for Rust and Python re-exports make the Name fallback defensible.

#### parse-callers/file-qualified-query-loses-disambiguation

**`file::Symbol` queries also look up the bare name, which brings back callers the store had excluded for that file**

- Verdict: confirmed. Severity: medium. Kind: wrong-result. Observed by running.
- Where: rust/aira-intel/crates/intel-tools/src/inspect.rs:699-710 (collect_lookup_keys inserts both sym.id and sym.qualified_name); the same seeding in rust/aira-intel/crates/intel-tools/src/impact.rs:229-236 and :486-489
- Evidence: edges_to("internal/gitremote/client.go::New") correctly returns None for `core.New(...)`, because that import resolves to internal/core. inspect then also calls edges_to("New"), which is ambiguous and returns every New call as Name, and merges the two. Observed: `inspect internal/gitremote/client.go::New` lists 4 `core.New` calls and 1 bare `New` from another package, inside a total of 1090 callers. The store test v3_idx1_prevents_false_ast... (store_tests.rs, step 1a) asserts that pkgA::New has zero callers when only pkgB.New() is called, but it tests edges_to alone. Step 1c shows the author knew both keys are queried and guarded the label, not the inclusion. The intel-tools tests use a mock edges_to with exact dst lookup, so they cannot see this. intel-server/tests/e2e_wired.rs does use a real store but has no such case.
- Suggestion: Look up by sym.id only when the store returns a definition for it. edges_to already falls back to the short name for that id. Add one tool-level test on the real SqliteIndexStore: inspect pkgA/a.go::New must return no caller from pkgB.New().
- Verifier: Reproduced: `inspect internal/gitremote/client.go::New` lists cmd/aira/tui.go:148, internal/daemon/rant_target.go:111 and :127, internal/daemon/server.go:1559 (`core.New`) and internal/core/core.go:395 (bare `New`) as `name` callers, total 1090; the core.go::New query likewise lists `gitremote.New` (internal/app/project.go:357) as `name`. collect_lookup_keys (inspect.rs) inserts sym.id, sym.qualified_name and the file. The store test comment at intel-store/tests/store_tests.rs step 1c states that both keys are queried and guards only the label, so inclusion is a deliberate choice, honestly labelled in inspect. 'No test can see this' holds for intel-tools (mock edges_to at rust/aira-intel/crates/intel-tools/tests/integration_tests.rs:202); intel-server/tests/e2e_wired.rs does use a real store but does not cover this case.

#### parse-callers/go-single-type-arg-generic-calls-lost

**Go calls with an explicit type argument and one value argument, `f[T](x)`, are not recorded, so the function shows no callers**

- Verdict: confirmed. Severity: medium (reviewer: high). Kind: wrong-result. Observed by running.
- Where: rust/aira-intel/crates/intel-parse/src/treesitter.rs:1414-1421 (walk_go handles only `call_expression`)
- Evidence: `aira intel inspect decodeResponseData --op target` returned status ok, truncated false, callers {}, no caller_note and no warning. grep finds 13 production call sites: cmd/aira/msg.go (10), cmd/aira/tui_execute.go:294, cmd/aira/verb_use.go:188, cmd/aira/watch.go:100, all of the form `decodeResponseData[T](resp)`. The index has no edge with that name. The two-argument form is captured: `decodeRespData[T](t, resp)` returns all 24. The likely cause (from the pattern, tree not dumped) is that tree-sitter-go parses the one-argument form as a type conversion. Confirmed in a throwaway worktree: `zzcodes.ZZGen[int](1)` missing, `zzcodes.ZZGen(1)` found. This is the IDX-1 failure (empty, ok, no note) for a narrower class.
- Suggestion: In walk_go also emit a call edge for the conversion node when its type is a generic type, using the name without the type arguments. Add decodeResponseData-shaped source as a fixture.
- Verifier: Outcome confirmed: `inspect decodeResponseData --budget 8192` returns ok, truncated false, callers {}, no note; the index holds zero edges with that name (none at cmd/aira/verb_use.go:188 or cmd/aira/watch.go:100) and 24 for the two-argument decodeRespData; grep finds 13 call sites. walk_go (rust/aira-intel/crates/intel-parse/src/treesitter.rs:1414) handles only `call_expression`. The type-conversion cause is consistent but I did not dump the tree either. Lowered to medium: in this repo it affects exactly one function (9 generic functions defined; the only explicit-type-argument callees are decodeRespData, decodeResponseData and reflect.TypeFor). The failure mode is the silent ok-and-empty one, but the class is narrow.

#### parse-callers/rust-calls-inside-macros-lost

**Rust calls written inside a macro (`assert_eq!(f(x), ..)`, `format!("{}", f(x))`) are not recorded**

- Verdict: confirmed. Severity: medium (reviewer: high). Kind: wrong-result. Observed by running.
- Where: rust/aira-intel/crates/intel-parse/src/treesitter.rs:1259-1266 (macro_invocation emits only the macro name; the arguments are a token tree with no call_expression nodes)
- Evidence: `inspect shell_quote_if_needed --op target` returned 5 callers, all of them `use crate::parsers::shell_quote_if_needed` import lines. None of the 11 actual calls (for example rust/aira-intel/crates/intel-log/src/parsers/cargo.rs:112, `format!("cargo check -p {}", shell_quote_if_needed(pkg))`) is listed. status ok, not truncated, no note. Read-only comparison of the index with a text search, over uniquely named non-test Rust functions in this repo: 225 of 1666 call lines have no edge (text search, so approximate). Largest losses: run_cli 36 of 38, glob_matches 26 of 35, resolve_sync_threads_from 12 of 13. Tests suffer most, because most test calls sit in assert macros, so covering tests are under-reported.
- For fairness: For `shell_quote_if_needed` the five files that use it are all still listed, through their `use` lines. What is lost is the call lines, the enclosing functions, and test callers inside assert macros.
- Suggestion: When visiting macro_invocation, scan its token_tree for an identifier or path directly followed by a parenthesised token_tree and emit those as `name` edges.
- Verifier: Confirmed: all 11 `shell_quote_if_needed(` calls sit inside `format!`; the index has only the 5 `use` import edges. rust/aira-intel/crates/intel-parse/src/treesitter.rs:1259 emits only the macro name. Index counts: run_cli 2 call edges against 38 text lines, glob_matches 9 of 35, resolve_sync_threads_from 1 of 13. My own approximate re-count with a different filter (uniquely named non-test Rust functions and methods): 367 of 3411 textual call occurrences lack an edge (10.8%), and 21 of 694 such functions have no call edge at all (3%). Lowered to medium on those rates. Mitigation the finding understates: for shell_quote_if_needed the five importing files are still listed (as import lines), so the file-level answer is right; what is lost is the call lines and enclosing functions, and test callers inside assert macros.

#### parse-callers/test-command-first-package-only

**The suggested Go test command covers only the alphabetically first test package, often not the package being changed**

- Verdict: confirmed. Severity: medium. Kind: false-pass. Observed by running.
- Where: rust/aira-intel/crates/intel-tools/src/inspect.rs:1212-1219 and :1267-1285 (suggest_test_command, `go` branch takes test_files.first())
- Evidence: `inspect ExitForCode` (defined and tested in internal/codes, 10 test calls there) suggests `go test ./cmd/aira`. `inspect internal/runner/cgroup_linux.go::linuxScope.Remove` suggests `go test ./cmd/aira`, because an `os.Remove` in a cmd/aira test sorts first. `inspect internal/store/store.go::Store.Close` also suggests `go test ./cmd/aira`. In each case the symbol's own package tests are not run, and an agent that follows the hint can see green after breaking them. Nothing says the command is partial. It works when all tests are in one package (evaluateAdmitQueue gives ./internal/daemon).
- Suggestion: Always put the defining package first, then add the distinct packages of `ast` test callers, and say when the list is cut. Never derive the command from Name edges.
- Verifier: Reproduced: `inspect ExitForCode` gives `go test ./cmd/aira` (defined in internal/codes); `...cgroup_linux.go::linuxScope.Remove` and `...store.go::Store.Close` also give `go test ./cmd/aira`, with 157 of 157 and 1151 of 1151 callers being name matches. Code: inspect.rs suggest_test_command sorts test files, truncates to 5 and takes `.first()` for Go. evaluateAdmitQueue gives ./internal/daemon. The command is a hint and for ExitForCode it does run real callers, so it is partial, not wrong; for Remove and Close it is derived from name matches only.

#### parse-callers/common-names-time-out

**Inspecting a common method name in a large repo exceeds the 15 s client limit**

- Verdict: confirmed. Severity: medium. Kind: crash-or-hang. Observed by running.
- Where: rust/aira-intel/crates/intel-tools/src/inspect.rs:797-821 (is_test_caller runs find_symbols, a ranked text search, for each distinct caller)
- Evidence: With --scope-dir fastest-ee: `inspect get`, `run`, `validate` and `submit` each returned unevaluated / U_INTEL_TIMEOUT at 15.0 s. `validate` failed twice, the second time 45 s later, right after `_answers` had answered in 4.9 s in the same repo. `validate` has only 11 definitions and 114 edges. On aira, `gitremote/client.go::New` took 6.9 s and `Store.Close` 5.4 s, against 0.8-0.9 s for ExitForCode. The box was at load 105-122, so absolute times are inflated. Cause is from reading, not profiled: for each non-test caller, is_test_caller passes the full `file::symbol` id to find_symbols, whose exact step matches only name or qualified_name, so it falls to an OR text search over path words. The timeout is reported honestly as unevaluated.
- For fairness: The cause is only partly known. A preflight, which never calls `is_test_caller`, also timed out for the verifier, so repeated `edges_to` calls on ambiguous names are slow as well.
- Suggestion: Add a store method that reads is_test by primary key (`SELECT is_test FROM symbols WHERE id IN (...)`), called once per response.
- Verifier: I did not query fastest-ee. Independent evidence: the tool's own log (\~/.local/state/aira/intel-metrics.jsonl) records fastest-ee `inspect target` calls finishing server-side in 16.7 s, 23.4 s, 25.8 s and 224.5 s today, flavour-kernel `symbol` calls in 62-70 s and stoner in 11-18 s; the client limit is 15 s (internal/intelclient/client.go:26). On aira I measured 9.9 s for gitremote/client.go::New and 7.2 s for core.go::New against 0.2-2.3 s for others, at load 112-119. A preflight on internal/domain/msg_types.go timed out at 15 s, and three cheap inspects sent in the next minute also timed out before the service recovered to 0.3 s, which fits abandoned requests continuing server-side. Code as described: is_test_caller calls find_symbols with the full id, and step 1 matches only name or qualified_name (rust/aira-intel/crates/intel-store/src/sqlite.rs:1566). The cause is only partly attributed: preflight does not call is_test_caller and still timed out, so repeated edges_to on ambiguous names is also slow. Not profiled by either of us.

#### parse-callers/ambiguous-or-misspelt-symbol-still-ok

**An ambiguous or misspelt symbol name still returns a blended ok answer**

- Verdict: confirmed. Severity: medium. Kind: wrong-result. Observed by running.
- Where: rust/aira-intel/crates/intel-tools/src/inspect.rs:627-655 (Case D); rust/aira-intel/crates/intel-tools/src/impact.rs:530-552
- Evidence: `inspect Server.evaluateAdmitQueu` (one letter missing) returned status ok with 32 symbols, resolved_path internal/daemon/admit_exclusive_test.go, '520 of 695 callers' and `go test ./internal/daemon -run evaluate`. `inspect ExitForCod` returned ok, merging ExitForCode, TestExitForCodeDefaultsToOne and boardExitForCode. The only warning in either was the budget one; nothing says the requested name does not exist. `inspect New` merges 34 definitions and sets resolved_path to rust/.../treesitter.rs. The note does say 34 definitions share the name, which is an improvement, but callers, commits and test command are still a blend. This is v2 SURF-6. The project rule is that ambiguous selectors are refused.
- For fairness: The number of symbols returned depends on the budget: 32 for the reviewer at a larger budget, 15 for the verifier at the default. SURF-6 was not in the v3 plan.
- Suggestion: With no exact match, return E_NOT_FOUND and list the near names in the message. With exact matches in more than one definition unit, return the candidate ids and no callers.
- Verifier: Reproduced: `inspect Server.evaluateAdmitQueu` returns ok, resolved_path internal/daemon/admit_exclusive_test.go, '520 of 695 caller(s)', `go test ./internal/daemon -run evaluate`, only the budget warning (I saw 15 symbols at the default budget, not 32). `inspect ExitForCod` returns ok with three merged symbols and `go test ./cmd/aira -run TestExitForCodeDefaultsToOne`, a test that lives in internal/codes, so that command runs nothing. `inspect New`: 25 symbols returned, note says 34 definitions, resolved_path treesitter.rs. Code: inspect.rs Case D `let chosen = if !exact.is_empty() { exact } else { found }`. SURF-6 was not in the v3 plan, so this is an open v2 item, not a missed v3 commitment.

#### parse-callers/inline-rust-tests-as-prod-callers

**Preflight counts Rust `#[test]` functions inside src files as production callers, and a production file named go_test.rs as a test**

- Verdict: confirmed. Severity: medium. Kind: wrong-result. Observed by running.
- Where: rust/aira-intel/crates/intel-tools/src/impact.rs:556-567 (classify_impact_relation uses only the file name); rust/aira-intel/crates/intel-tools/src/util.rs:623 (is_test_path)
- Evidence: `impact --targets rust/aira-intel/crates/intel-tools/src/impact.rs::filter_targets_for_checker` returned `filter_targets_for_known_language_checkers` as prod_caller. It is a #[test] function in that file's test module. test_paths was empty, so a function that has a direct test is reported as having none. The index stores is_test per symbol, and inspect uses it (is_test_caller); preflight does not. In the other direction, preflight on shell_quote_if_needed reports the production parser crates/intel-log/src/parsers/go_test.rs as test_target and as the only test path, because its name ends in `_test.rs`.
- Suggestion: Use the stored is_test flag of the calling symbol in preflight, and do not treat `*_test.rs` under src/ as a test by name alone.
- Verifier: Reproduced: preflight on impact.rs::filter_targets_for_checker lists `filter_targets_for_known_language_checkers` as prod_caller hops=1 with no test_paths; the index row for that symbol has is_test=1 and nine call edges from it. Preflight on shell_quote_if_needed reports crates/intel-log/src/parsers/go_test.rs as test_target and the only test path; is_test_path (intel-tools/src/util.rs) accepts any `_test.rs` file name. classify_impact_relation uses only edge.kind and the path; impact.rs never reads is_test. Inline `#[cfg(test)]` modules are the Rust norm, so medium is fair.

#### parse-callers/cross-language-name-matches

**Name matching ignores language, so Rust code is reported as calling Go code**

- Verdict: confirmed. Severity: low (reviewer: medium). Kind: wrong-result. Observed by running.
- Where: rust/aira-intel/crates/intel-store/src/sqlite.rs:1703-1941 (edges_to loads definitions and edges by name with no language filter), :3891
- Evidence: Preflight on the Go file internal/intelclient/protocol.go returned 24 of 34 nodes under rust/aira-intel/\*\*, labelled `prod_caller` or `test_target`, because both sides define names such as InspectParams. Rust reaches Go here only over a socket. Go definitions named `Error` likewise match 16 `thiserror::Error` edges in the index. `inspect New` blends 34 Go and Rust definitions and suggests `cargo test TestAppendAitestChildEnvironmentSkipsEverythingOnExtractionFailure`, a Go test name given to cargo.
- Suggestion: In the name fallback, require the caller file and the definition to share a language family. An explicit plugin edge can still cross languages.
- Verifier: Observed: preflight on the Go file protocol.go lists 24 Rust source nodes plus 5 Rust test nodes; `inspect New` suggests `cargo test TestAppendAitestChildEnvironmentSkipsEverythingOnExtractionFailure`. InspectParams is defined once in Go and once in Rust, and the bare-name seed makes the Rust import edges match. No language filter exists in edges_to. Lowered to low: it is the same mechanism as the bare-name seeding and the unlabelled preflight findings, restricted to names shared across languages, and in inspect the edges carry `name`. The protocol.go example is a weak one for harm, because the Rust intel-proto files are the wire counterpart and do have to change with it; the Go test name handed to cargo is the clean example. The '16 thiserror::Error' edges exist in the index; I did not check that a Go `Error` query returns them.

#### parse-callers/rust-module-suffix-false-ast

**Rust calls through `super::x` are labelled `ast` for every module named x in the crate**

- Verdict: confirmed. Severity: low (reviewer: medium). Kind: wrong-result. Observed by running.
- Where: rust/aira-intel/crates/intel-store/src/sqlite.rs:4100-4116 (strips `crate/`, `super/`, `self/`, then accepts any mod_file ending in `/x`)
- Evidence: Overlay fixture in a throwaway worktree: src/alpha/zzutil.rs and src/beta/zzutil.rs each define zzparse. alpha/user.rs and beta/user.rs each do `use super::zzutil; zzutil::zzparse()`. `inspect .../alpha/zzutil.rs::zzparse` returns both alpha_user and beta_user as `ast`; so does the beta query. Each has one false caller presented as import-verified, with no note. The existing test covers same-named modules in different crates, not within one crate. By reading, the Python branch has the same suffix rule (`mod_file.ends_with("/imp_norm")`), not demonstrated. I searched the four local indexes for a real instance and found none, so it is rare here.
- Suggestion: Resolve `super` and `self` against the caller's module path. Where only a suffix matches and more than one definition unit fits, return Name.
- Verifier: Confirmed by reading, fixture not re-run. import_target_matches_def (sqlite.rs, Rust branch) strips `crate/`, `super/`, `self/` and then accepts `!imp_norm.contains('/') && mod_file.ends_with("/{imp_norm}")`, so `super::zzutil` matches both alpha/zzutil and beta/zzutil; with a file-qualified target the single matching unit returns Ast before the other-definition check. The caller's module path is never used. Lowered to low: the reviewer found no real instance in four indexes, and it needs two same-named modules in one crate that each define the same function name. When it does occur it is a false import-verified label with no note.

#### parse-callers/local-shadowing-labelled-ast

**A local variable that hides a package or function name is labelled `ast`**

- Verdict: confirmed. Severity: low. Kind: wrong-result. Observed by running.
- Where: rust/aira-intel/crates/intel-parse/src/treesitter.rs:314-398 (annotate_edges_with_imports); rust/aira-intel/crates/intel-store/src/sqlite.rs:3848-3853
- Evidence: Overlay fixture: `func Shadow(zzcodes local) int { return zzcodes.ZZFor("shadowed") }` calls a method on the parameter, and `ZZFor := func(...)...; ZZFor("local closure")` calls a closure. `inspect internal/zzcodes/a.go::ZZFor` lists both as `ast`, next to the one real caller. I did not find an instance in this repo, and ExitForCode's 230 `ast` callers are all correct, so this is a limit of the label, not a common error.
- Suggestion: Document `ast` as 'syntactically matches an import or same-package name; local shadowing not checked', or downgrade when the enclosing function declares the same identifier.
- Verifier: Confirmed by reading, fixture not re-run. annotate_edges_with_imports (rust/aira-intel/crates/intel-parse/src/treesitter.rs:314-398) matches the qualifier text against the file's import aliases with no scope analysis, and the same-package branch of classify_exact_edge_match returns Ast for a bare name equal to a package-level function. The reviewer's framing as a limit of the label, with no instance found in this repo, is accurate and low is right.

#### parse-callers/preflight-23-callers-is-a-truncated-count

**The results document gives '23 prod_caller functions across 9 files' as the blast radius of codes.go, but that is the number that fits the 600-token default**

- Verdict: confirmed. Severity: low. Kind: claim-not-supported. Observed by running.
- Where: docs/dev/2026-12-25-aira-intel-eval-results.md:11 (Executive Summary, item 1) and the preflight row of the table under :27
- Evidence: Default budget: 23 nodes in 9 files, truncated, with a warning. The same query at 8192 tokens: 289 nodes in 98 files, still truncated, of which 65 are direct production callers and 40 direct test callers. The document does not say the 23 was cut. At the default budget no test node appears in blast_radius either.
- Suggestion: State the budget and the truncated flag next to the number, or quote the untrimmed total (see real-callers-crowded-out-by-file-order).
- Verifier: Reproduced: default budget gives 23 nodes in 9 files, all prod_caller, truncated with the warning, 362 test paths; at 8192 it gives 289 nodes in 98 files (65 prod and 40 test at hop 1), still truncated. docs/dev/2026-12-25-aira-intel-eval-results.md quotes the 23 and 9 in the summary and the table without the budget or the truncated flag. The quoted number understates the improvement, so this is an imprecise figure, not an overclaim.

### Server and concurrency

12 findings: 5 medium, 7 low.

#### server-concurrency/scout-pool-timeout-beats-engine

**With a GPU endpoint configured, scout with a slow or hung GPU still returns U_INTEL_TIMEOUT with no facts, and `intel.gpu.scout_timeout_ms` of 9000 or more has no effect**

- Verdict: confirmed. Severity: medium (reviewer: high). Kind: false-fail. Observed by running.
- Where: rust/aira-intel/crates/intel-server/src/lib.rs:268-270 (`scout_pool.execute` timeout); rust/aira-intel/src/main.rs:334 (`cmd_serve` never sets `scout_timeout_ms`); rust/aira-intel/crates/intel-scout/src/scout.rs:212
- Evidence: The server cuts scout off at ServerConfig.scout_timeout_ms, which is fixed at DEFAULT_SCOUT_TIMEOUT_MS = 9000 and starts when the job is submitted. The scout engine has its own deadline, by default also 9000 ms, but it starts later, after index checks, config load and cache lookup. At the default the server's timer therefore fires first and the engine's 'deterministic facts only' fallback is thrown away. Run on a private instance of the installed binary, with llm_url pointing at a loopback listener that never answers. scout_timeout_ms unset: unevaluated U_INTEL_TIMEOUT, 'aira_scout exceeded timeout of 9000 ms', index_state=missing, no data, 9.0 s. scout_timeout_ms=20000: identical, still 9000 ms. scout_timeout_ms=5000: partial_facts_only W_INTEL_PARTIAL_FACTS with data and index ready, after 5.08 s. The fallback works, but not at the default timeout once a GPU endpoint is configured. The shipped default has no GPU endpoint, and there scout returns partial facts at once. This is v2 PROTO-8, which the v3 plan did not take on.
- Suggestion: Make the engine deadline the only one that decides. Use the server's timeout as a backstop computed from the repo's effective_scout_timeout_ms plus a margin of about 2 s, or drop it, since the engine already bounds itself. Add a test with a hung LLM at default timeouts that expects partial facts.
- Verifier: Code as described: rust/aira-intel/crates/intel-server/src/lib.rs:268-270 cuts scout at ServerConfig.scout_timeout_ms, which cmd_serve never sets (fixed 9000, counted from submission); the engine deadline (rust/aira-intel/crates/intel-scout/src/scout.rs:212) starts later at the repo's effective_scout_timeout_ms. Re-run on my own private instance of the installed binary (\~/tmp/aira-intel-review/vsc/v1.log): hung llm_url, default -> U_INTEL_TIMEOUT 'exceeded timeout of 9000 ms', index_state missing, no data, 9.03 s; scout_timeout_ms=8000 -> partial_facts_only with data at 8.05 s. New: the same happens with NO llm configured when only the embed endpoint hangs (embed_url set, vectors present): U_INTEL_TIMEOUT at 9.01 s, because the query-embedding call uses the full engine deadline (rust/aira-intel/crates/intel-scout/src/retrieval.rs:467-468). Severity lowered from high: it is reachable only with GPU opted in. The installed service reports gpu_configured=false, none of the 4 registered projects sets llm_url or embed_url, and the author's release verdict leaves both unset, so by default scout returns partial facts at once. The metrics log has no scout timeout (12 unevaluated, max 427 ms). The result is an honest 'unevaluated' apart from the false index_state=missing. PROTO-8 was not among the items the v3 plan committed to fix.

#### server-concurrency/interrupted-first-sync-stuck-building

**A first index build that is killed is reported as 'still in progress' until the next explicit sync, and auto-sync does not repair it**

- Verdict: confirmed. Severity: medium (reviewer: high). Kind: wrong-result. Observed by running.
- Where: rust/aira-intel/crates/intel-store/src/sqlite.rs:499-507 (writes building), :1467 (syncing=true from the stored status); rust/aira-intel/crates/intel-server/src/backend.rs:282 (auto-sync requires complete)
- Evidence: v3 fixed this for a repo that already has a ready index. For a repo with no complete index, sync still commits status='building' before the work, and nothing checks at startup or on read whether a build is running. index_state sets syncing=true from the stored word 'building'. Run on the private instance: start a first sync, SIGKILL the server at 2 s, restart it, nothing running. Both later inspects (3 s apart) return U_INTEL_INDEX_BUILDING, 'base index build is still in progress; refusing partial results', index_state {status: building, syncing: true}, and scoped health says the same. maybe_spawn returns early when !complete, so only a manual sync clears it. Possible triggers are an install that restarts the service during a first build, or a kill by systemd-oomd. The one such kill in the journal (2026-12-22 01:50:58) predates v3; there has been none since v3 was installed.
- Suggestion: Do not store 'building' at all. Derive it from the in-memory active_syncs / single-flight slot, and report 'missing' when the store has no complete index and no sync is active. This removes a persisted state instead of adding a recovery pass.
- Verifier: Code as described: rust/aira-intel/crates/intel-store/src/sqlite.rs:495-507 writes status=building only when no ready index exists; read_base_index_state (rust/aira-intel/crates/intel-store/src/sqlite.rs:2998) and index_state (:1467) set syncing=true from the stored word; maybe_spawn_with_result returns early on !complete (rust/aira-intel/crates/intel-server/src/backend.rs:282). Re-run (v1.log): first sync SIGKILLed at 2 s, server restarted, nothing running -> U_INTEL_INDEX_BUILDING 'still in progress', syncing:true, twice 4 s apart, and scoped health the same. Bounds the reviewer did not state: one explicit sync cleared it (ok/ready in 6.1 s), and the installer runs a sync per registered project. Control: SIGKILL during a later sync over a ready index left it ready and serving. Severity lowered from high: the window is only a repository's first build (seconds to about 4.5 min by the measured sync times), the response is unevaluated rather than wrong data, and recovery is one command. It stays medium because the message tells the caller to wait for something that is not running, and nothing recovers automatically. The cited oomd kill (2026-12-22 01:50:58) is real but v2-era; since the 18:09 v3 start NRestarts=0 and oom_kill=0.
- Same defect as `store-schema/interrupted-first-build-not-recovered`.

#### server-concurrency/shared-base-uses-callers-config

**The shared base index now follows the default branch commit but still uses the calling worktree's .aira/config, so a sync from a feature worktree can delete rows for every other worktree**

- Verdict: confirmed. Severity: medium (reviewer: high). Kind: wrong-result. Observed by running.
- Where: rust/aira-intel/crates/intel-server/src/backend.rs:1751-1754 (explicit sync passes the caller's scope), :1564-1577 (auto-sync falls back to the caller's scope); rust/aira-intel/crates/intel-store/src/sqlite.rs:562-566, :589, :601-605
- Evidence: run_base_sync takes base_sha from the default branch but exclude_globs, languages, docs and plugins from scope.worktree_dir. Files excluded there are left out of tracked_map, land in deleted_paths and are purged from the shared base. Run on the private instance: the main worktree finds 'zebra' in docs/guide.md. A linked worktree on branch feat has exclude_globs ['docs/\*\*'] in its own .aira/config and runs sync, which returns ok with the same base_sha. The same docs search from the main worktree then returns status ok, complete=true, ready, data {"operation":"search"} with no sections. base_sha did not move, so auto-sync does not repair it. Auto-sync has the same exposure when the main checkout's HEAD is not the default commit, because default_branch_sync_scope then returns the caller's scope.
- Suggestion: Read the config for a base sync from the pinned commit (git show &lt;base_sha>:.aira/config) in both explicit and auto sync. That also makes default_branch_sync_scope unnecessary for config.
- Verifier: Code as described: run_base_sync reads try_load_aira_config(wt) from the caller's working file (rust/aira-intel/crates/intel-store/src/sqlite.rs:562-566) while base_sha comes from the default branch; paths excluded there never enter tracked_map (:589) and are purged as deleted_paths (:601-605). Explicit sync passes the caller's scope (rust/aira-intel/crates/intel-server/src/backend.rs:1751-1754). Re-run (v1.log): after a sync from a linked worktree whose config excludes docs/\*\*, the main worktree's docs search returned status ok, complete=true, no sections, base_sha unchanged. A later read from main did not trigger a repair; an explicit sync from main restored the section. Real exposure measured: fastest-ee has 82 worktrees, 8 with no intel section in .aira/config (a sync from one drops the 42 exclude globs and the ledger settings); aira has 9 worktrees, all identical. Severity lowered from high, borderline: it needs an explicit sync from a divergent worktree (the v2 any-query trigger is gone), and the next default-branch auto-sync from the main checkout rebuilds with the main config. It is still the one finding here that gives silently incomplete answers with complete=true on the default configuration. The auto-sync fallback (default_branch_sync_scope returns the caller's scope when main HEAD != default sha, rust/aira-intel/crates/intel-server/src/backend.rs:1564-1577) was read, not run.
- Same defect as `store-schema/shared-base-uses-callers-config`.

#### server-concurrency/fast-pool-starved-by-checkers

**Four diff_diagnostics calls occupy the whole fast pool, and a 0.02 s inspect waited 17.5 s, longer than the Go client's 15 s timeout**

- Verdict: confirmed. Severity: medium. Kind: concurrency. Observed by running.
- Where: rust/aira-intel/crates/intel-server/src/lib.rs:318-329 (all AiraImpact operations go to `fast_pool`); rust/aira-intel/crates/intel-server/src/pool.rs:18 (`default_fast_workers`, 2 to 4); rust/aira-intel/crates/intel-tools/src/impact.rs:35 and :1201
- Evidence: Sync, index and embed were moved off the fast pool, but impact op=diff_diagnostics still runs there. It launches external checkers with 15 s each for head and again for base. Run on the private instance with a checker that sleeps 9 s: inspect alone takes 0.02 s; inspect issued during 4 concurrent diff_diagnostics took 17.53 s. internal/intelclient DefaultTimeout is 15 s, so through aira that inspect would be U_INTEL_TIMEOUT. For the same reason a single diff_diagnostics whose head and base runs both approach 15 s outlasts its own client.
- Suggestion: Route diff_diagnostics to its own small pool, and give the Go client a longer timeout for that operation.
- Verifier: Code as described: diff_diagnostics falls into the fast_pool arm (rust/aira-intel/crates/intel-server/src/lib.rs:318-329), and each checker runs head then base with 15 s each (rust/aira-intel/crates/intel-tools/src/impact.rs:35, 810, 876), sequentially per checker. Re-run (v1.log): inspect alone 0.06 s; inspect during 4 diff_diagnostics with a 9 s checker 17.46 s (Go DefaultTimeout is 15 s, internal/intelclient/client.go:26); ping/health stayed at 0.01 s because they run inline. Adds: the 15 s checker budget includes `aira confine` admission (rust/aira-intel/crates/intel-tools/src/util.rs:908-950), and admission waits on this box exceeded 15 s during this review, so a real call is likely to hold a worker for the full timeout per checker (inferred, not run; fastest-ee is the only registered project with checkers: ruff, pyright). Wider than the finding: on the installed v3 service since its 18:09:10 start, 26 of 222 fast-tool calls took over 15 s (max 460 s), with a FIFO-drain pattern at 18:32-18:33 behind `inspect symbol` on fastest-ee taking 218-460 s. No diff_diagnostics was involved; the cause of those slow inspects is not established (box CPU pressure about 70%; service memory.high events 4068). So four slow requests of any kind stall every repo's fast calls, and nothing stops work whose client has already given up.

#### server-concurrency/embed-outlasts-client-no-progress

**An embed that takes longer than 300 s would be reported as a timeout with index 'missing', and status shows nothing about a running embed**

- Verdict: plausible. Severity: medium. Kind: false-fail. Observed by running.
- Where: rust/aira-intel/src/main.rs:21,1029-1034; internal/intelclient/client.go:31; rust/aira-intel/crates/intel-server/src/backend.rs:506 (is_embed_in_flight has no caller)
- Evidence: \~/.local/state/aira/intel-metrics.jsonl on this machine holds nine successful embeds. Six took longer than 300 s, among them 455,650 ms (aira), 733,562 ms (flavour-kernel), 1,038,693 ms (stoner) and, on 12-23 under v2, 3,363,915 ms (fastest-ee); three took 0.35, 6.8 and 93 s. The long ones are full first embeds and were most likely run with `--direct`, which has no RPC timeout. LONG_JOB_RPC_TIMEOUT / DefaultLongJobTimeout is 300 s, so the same job sent through the daemon would end as U_INTEL_TIMEOUT, exit 3 and index_state missing while it went on to succeed. No client was seen timing out on one, and no project on this machine configures an embed URL today. The plan (ARCH-2) promised 'start-or-join, status/progress via intel status'. On the private instance, scoped health during a running embed showed only a ready index, with no embed flag or progress, and is_embed_in_flight is never exposed.
- Suggestion: Return {accepted, in_progress} for embed and sync, and report the in-flight job with done/total in health. Failing that, expose embedding=true in health and word the client timeout as 'still running on the server; re-run to join'.
- Verifier: Confirmed parts: both clients use 300 s (rust/aira-intel/src/main.rs:21 and 1029-1034, internal/intelclient/client.go:31); HealthData has no embed field (rust/aira-intel/crates/intel-proto/src/rpc.rs:345-353); is_embed_in_flight (rust/aira-intel/crates/intel-server/src/backend.rs:506) has no caller; the metrics log does hold embeds of 455,650, 733,562, 1,038,693 and 3,363,915 ms. Not demonstrated: any client timing out on them. The installed service has no embed URL (unit environment is PATH only; `aira intel status` on aira says gpu_configured=false) and no registered project has embed_url in .aira/config, so the installer's embed step (internal/install/registry.go:330, gated by projectHasEmbedURL) does not run today, and those long embeds were most likely `embed --direct` runs from the eval harness (docs/dev/aira-intel-eval-matrix.py:818), which have no RPC timeout. The mechanism is sound for anyone who opts in: a first full embed of aira took 455 s against 300 s. Medium holds for opted-in use only; today's default install cannot reach it. The plan's ARCH-2 promise of status/progress via `intel status` is not delivered.

#### server-concurrency/joiners-hold-pool-workers

**Callers that join a running sync or embed each hold a pool worker, so one busy repo delays other repos' explicit sync and embed requests (reads are not affected)**

- Verdict: confirmed. Severity: low (reviewer: medium). Kind: concurrency. Observed by running.
- Where: rust/aira-intel/crates/intel-server/src/lib.rs:50-51,280-289,304-315; rust/aira-intel/crates/intel-server/src/backend.rs:374-394, 465-485
- Evidence: The per-repo wait on the condition variable happens inside sync_pool (4 workers) or embed_pool (2 workers). A client that has timed out leaves its worker parked, and its retry parks another. Run on the private instance. Sync: repo S2 alone takes 0.23 s; with 1 leader and 3 joiners on repo S it took 5.57 s, i.e. it waited for S to finish. Embed: repo E2 alone takes 0.18 s; with one abandoned embed on E (client gone after 2 s) plus one retry, E2 took 5.39 s. With the measured 56-minute fastest-ee embed, one timeout plus one retry blocks embeds for all other repos until it ends, and each of those times out at 300 s.
- Suggestion: Do the join wait on the connection thread and submit only the leader's work to the pool.
- Verifier: Code as described: the condvar wait is inside run_or_join_sync / run_or_join_embed (rust/aira-intel/crates/intel-server/src/backend.rs:374-388, 465-485), which run on sync_pool (4) and embed_pool (2) workers (rust/aira-intel/crates/intel-server/src/lib.rs:50-51, 255-266, 280-289). Re-run (v1.log): S2 sync alone 0.17 s; with 1 leader + 3 joiners on S it took 5.56 s. Scope is narrower than the title: only other repos' explicit sync/index/embed requests wait. An inspect on the other repo during the block took 0.08 s, and auto-sync runs on its own threads. For sync the cost is a delay bounded by the slow repo's sync (13-273 s measured for fastest-ee), inside the 300 s client timeout. The embed half (one abandoned leader plus one retry fills both workers) was not re-run; it follows from the code and the reviewer's log, and applies only with embeddings opted in.

#### server-concurrency/shutdown-waits-for-idle-connections-and-jobs

**SIGTERM waits up to 30 s for one idle connection and for the whole of any running sync or embed, refusing new clients meanwhile**

- Verdict: confirmed. Severity: low (reviewer: medium). Kind: ops. Observed by running.
- Where: rust/aira-intel/crates/intel-server/src/socket.rs:352-360, :366
- Evidence: On shutdown the listener closes and all connection threads are joined. An idle connection sits in its 30 s read timeout and a request thread waits for its job. Run on the private instance: with one idle connection the process exited 30.93 s after SIGTERM; with a 6 s sync in progress it exited after 5.65 s, and a new client got ConnectionRefused in between. The unit sets no TimeoutStopSec, so `make install`'s systemctl restart during a long embed would block until systemd's stop timeout and then SIGKILL it. That last step is inferred, not run. The code is unchanged from v2.
- Suggestion: On shutdown call shutdown(Read) on open client streams, and stop embeds between batches by checking the shutdown flag. A sync can simply be abandoned because its write is one transaction.
- Verifier: Code as described: run_accept_loop drops the listener and joins every connection thread (rust/aira-intel/crates/intel-server/src/socket.rs:352-360); handle_connection uses a 30 s read timeout with no shutdown check (:366-368). Re-run (v1.log): exit 31.29 s after SIGTERM with one idle connection, ConnectionRefused for a new client meanwhile; control with no connections 0.04 s. The installed unit has TimeoutStopUSec=1min 30s (systemctl show), so a restart during a long job is SIGKILLed after 90 s; that step is inferred, as the reviewer says. Severity lowered from medium: it bites only at restart, is bounded at 30 s (idle) or 90 s (job), and loses no data. The one real consequence is the link to interrupted-first-sync: a restart during a first build longer than 90 s leaves that repo stuck at building.

#### server-concurrency/join-returns-pre-commit-sync

**A sync requested after a commit can return ok for the commit before it**

- Verdict: confirmed. Severity: low. Kind: wrong-result. Observed by running.
- Where: rust/aira-intel/crates/intel-server/src/backend.rs:374-388
- Evidence: A joiner accepts whatever the running sync resolved at its start. Run on the private instance: start sync at 8974f3da, commit fae30585 on main, call sync. The second call returns status ok with base_sha 8974f3da. finish() also resets last_triggered, so auto-sync will not correct it for another 120 s. The effect on answers is limited, because the returned base_sha is truthful and the live overlay covers the difference for worktrees on the new commit.
- Suggestion: After joining, compare the result's base_sha with the current default branch commit and run once more if they differ.
- Verifier: Code as described: a non-force joiner returns the leader's stored result (rust/aira-intel/crates/intel-server/src/backend.rs:374-388), and finish() resets last_triggered (:538). Re-run (\~/tmp/aira-intel-review/vsc/v2.log): sync issued after commit 44103428 returned ok with base 6d53f4d9. The returned base_sha is truthful and the caller's overlay covers the gap, as the reviewer says. Low is right.

#### server-concurrency/doctor-omits-failed-sync

**doctor shows a repo whose last sync had an error as plain 'ready', and its daemon line is a constant 'ok'**

- Verdict: confirmed. Severity: low. Kind: false-pass. Observed by running.
- Where: rust/aira-intel/crates/intel-server/src/doctor.rs:98-106, :336-353
- Evidence: index_state_check prints status, overlay_files and base_sha but drops last_sync_error and syncing. Private instance, with an edges plugin that exits 1: sync returns last_sync_error 'edges plugin failed (preserved prior plugin edges)...'; doctor's scope.index says status=ready with no mention of it. Separately, installed `aira-intel doctor --direct` prints name=daemon status=ok pid=2255037, which is the CLI process itself (the real daemon is pid 1990593); that check is a constant.
- Suggestion: Add last_sync_error and syncing to the check, with status 'warning' when the error is set. In --direct mode ping the socket for the daemon check, or label it 'in-process'.
- Verifier: Code as described: index_state_check formats only status, overlay_files and base_sha (rust/aira-intel/crates/intel-server/src/doctor.rs:367-380); the daemon check is a constant 'ok' with ctx.daemon_pid (rust/aira-intel/crates/intel-server/src/doctor.rs:98-106). Re-run (v1.log): sync returned last_sync_error 'edges plugin failed (preserved prior plugin edges)...' and doctor's scope.index said status=ready with no mention. `doctor --direct` in my private environment printed daemon ok with pid 2709163 while the private server was pid 2692624. Also true and not stated: without --direct and with no socket present, the CLI falls back to in-process dispatch (rust/aira-intel/src/main.rs:318) and prints the same daemon ok line.

#### server-concurrency/embed-max-chunks-silent-remainder

**embed --max-chunks returns ok without saying that chunks were left out**

- Verdict: confirmed. Severity: low. Kind: false-pass. Observed by running.
- Where: rust/aira-intel/crates/intel-server/src/embed.rs:324 (`to_embed.truncate(max_chunks)`); rust/aira-intel/crates/intel-proto/src/rpc.rs:424 (`EmbedResult`)
- Evidence: to_embed is truncated and neither EmbedResult nor the envelope's truncated flag records it. Private instance: after adding a document with three new sections, embed with max_chunks=1 returned status ok, chunks_embedded 1, chunks_skipped 1, total_embeddings 2. Nothing shows that further sections have no vector. Skipped means 'already current', so the numbers read as complete.
- Suggestion: Add chunks_remaining to EmbedResult and set truncated=true when it is above 0.
- Verifier: Code as described: rust/aira-intel/crates/intel-server/src/embed.rs:323-324 truncates to_embed, and EmbedResult (rust/aira-intel/crates/intel-proto/src/rpc.rs:424-432) has no remainder field. Re-run (v1.log): three new sections, max_chunks=1 -> status ok, truncated=false, chunks_embedded 1, chunks_skipped 1, total_embeddings 2. Mitigation: the cap is an explicit caller choice documented as a resumable pass, and a caller can loop until chunks_embedded &lt; max_chunks. A missing field rather than a false pass; low is right.

#### server-concurrency/gpu-configured-is-last-caller

**Unscoped health reports gpu_configured for whichever repo was asked about last**

- Verdict: confirmed. Severity: low. Kind: wrong-result. Observed by running.
- Where: rust/aira-intel/crates/intel-server/src/backend.rs:1629-1632, 1730-1732
- Evidence: gpu_configured is one daemon-wide AtomicBool overwritten on every config load. Private instance: `health` with no repo returned false after a request for repo D (no GPU config) and true after a request for repo G (embed_url set), with no other change. Scoped health loads its own repo first, but a concurrent request for another repo can change the flag in between.
- Suggestion: Compute it from the request's scope config, and omit it for unscoped health.
- Verifier: Code as described: one AtomicBool on LiveBackend, overwritten in load_worktree_config (rust/aira-intel/crates/intel-server/src/backend.rs:1629-1632) and read by gpu_configured() (:1730-1732). Re-run (v1.log): unscoped health returned false after a request for a repo without GPU config and true after one for a repo with embed_url. Informational field only; low is right.

#### server-concurrency/embed-single-flight-untested

**The tests named for embed joining and for syncing marks do not test them**

- Verdict: confirmed. Severity: low. Kind: test-porous. From reading.
- Where: rust/aira-intel/crates/intel-server/src/backend.rs:2575 and :2382
- Evidence: single_flight_sync_and_embed_join_per_common_dir only calls run_or_join_sync with force=false. run_or_join_embed is called from one place in the crate, production line 1985, so replacing its body with run_fn() would pass. live_backend_auto_sync\_...\_marks_syncing asserts only !syncing, so removing stamp_index_state would pass it. (rust/aira-intel/crates/intel-server/tests/server_integration.rs:1120-1126 does assert syncing==true, but against a stub backend that sets the flag itself.) No test covers a leader that errors or panics with joiners waiting, or a force joiner. I read those paths as correct. The sync join test also relies on a 100 ms sleep for three threads to park; a thread that parks later starts a second run and fails the assert of exactly 1.
- Suggestion: Add an embed join test, a leader-panic test, a leader-error test and one syncing==true assertion. Replace the sleep with a count of parked waiters.
- Verifier: By reading; no test was run or mutated. single_flight_sync_and_embed_join_per_common_dir (rust/aira-intel/crates/intel-server/src/backend.rs:2575) calls only run_or_join_sync with force=false; run_or_join_embed has one caller in the crate, production line 1985, and none under tests/. The test at :2382 asserts only !syncing (:2498). One nuance for fairness: rust/aira-intel/crates/intel-server/tests/server_integration.rs:1120-1126 does assert syncing==true, but against a stub backend that sets the flag itself (:878-880), so it does not cover LiveBackend's stamp_index_state. The live path does work: my private-instance run showed syncing:true on inspect, docs and health during a sync. The 100 ms sleep before releasing the leader is as described (comment at rust/aira-intel/crates/intel-server/src/backend.rs:2613); the flake is plausible on this loaded box, not observed.

### Log diagnosis

11 findings: 1 high, 4 medium, 6 low.

#### log-diagnose/ok-zero-failures-when-outcome-unknown

**Queued, running and refused jobs are answered 'status ok, total_failures 0', exit 0**

- Verdict: confirmed. Severity: high. Kind: false-pass. Observed by running.
- Where: rust/aira-intel/crates/intel-log/src/diagnose.rs:395 (the `clusters.is_empty()` block: unevaluated only when a non-zero exit code is known); cmd/aira/intel.go:491-521 (same condition)
- Evidence: Unevaluated is returned only when an exit code is known and non-zero. When none is known the answer is ok with zero failures and no warning.

  Installed tool, all with rc=0, status ok, total_failures 0:
  - `aira intel diagnose --job-name xlsl-peel213i`: the job never ran; its record has error_code U_ADMIT_CANCELLED.
  - `--job-name sccv-integ-img`: its record's phase was 'running'.
  - `--job-name CONFINE-rm-t1-2113849-...`: `aira confine --status` said 'admitting'.

  In the replay, 184 of the 189 records with no exit code got ok/0. The same happens for a plain `--log-path` whose text is not recognised (a file containing 'boom' gives ok, total 0). `confine --wait --diagnose` is not affected, because it only diagnoses finished failures.
- Suggestion: If there are no clusters and the exit code is not known to be 0, return unevaluated with the reason ('job still running', 'job never ran: &lt;error_code>', 'exit code unknown'). The record already holds phase and error_code.
- Verifier: Confirmed by reading and by running. diagnose.rs sets Unevaluated only under `effective_exit_code.filter(|&c| c != 0)`; cmd/aira/intel.go normalizeIntelDiagnoseResponse has the same condition. The Rust record subset reads only exit and status.terminated_by, never phase or error_code.

  Runs (installed tool, all rc 0, status ok, total_failures 0, no warning): `--job-name xlsl-peel213i` (record: finished, error_code U_ADMIT_CANCELLED, no exit), `r1570-xtask2` (phase running), `l1r3-t1` (phase admitting). The reviewer's two other named jobs have since changed state, so I used these equivalents.

  Census through the installed CLI (scripts/sample2.py): of 192 stored records with no exit code, 185 answered ok with 0 failures and exit 0 (106 U_ADMIT_CANCELLED, 12 U_CONFINE_DETACH_CANCELLED, 3 E_ADMIT_SATURATED, 64 running or admitting); the other 7 answered ok with failures found so far. Reviewer reported 184 of 189.

  `--log-path` on a file holding 'boom': ok, total 0, rc 0.

  High is defensible for the job-name path, because the record already says the job never ran or is not finished, and both the v3 plan ('NEVER ok with 0 failures') and the repo rule ('unevaluated is not a pass, not zero') name this shape. The bare --log-path case is weaker (no evidence either way) and I would rate that part medium. Scope note for fairness: the v3 plan promised unevaluated only for 'a failed job', which was delivered; this is the remaining gap, not a regression.

#### log-diagnose/unevaluated-excerpt-loses-the-end

**The 'tail excerpt' for an unparsed failure usually drops the last lines of the log, and often holds only aira's own queue notices**

- Verdict: confirmed. Severity: medium (reviewer: high). Kind: wrong-result. Observed by running.
- Where: rust/aira-intel/crates/intel-log/src/diagnose.rs:481-519 (`is_confine_trailer_line`, `extract_non_trailer_tail`) and :844 (`enforce_budget`); rust/aira-intel/crates/intel-proto/src/budget.rs:70-91 (`truncate_text` keeps the head)
- Evidence: Three causes combine. (1) enforce_budget calls truncate_text, which keeps the START of the text. At the default 500 tokens (about 2,000 characters) a 30-line tail loses its end. (2) The lines of both streams are joined and the last 30 of the join are taken, so if the second stream has 30 or more lines the first stream is absent. (3) is_confine_trailer_line does not match 'confine: waiting for memory admission ...', a line of about 330 characters repeated every 15 s, so queue notices use up the budget.

  I replayed the stored failed detached jobs on this machine through the crate's own entry point at the default budget. 338 were unevaluated. In 192 of them (57%) the last output line of neither stream was in the answer. In 89 of them (26%) the excerpt was only queue notices. The kill cluster has the same fault (clip_excerpt keeps the first 700 characters): for 98 of 389 killed jobs the excerpt is only queue notices.

  Installed tool: the job `sh -c 'echo "work step"; echo "custom tool: boom" >&2; exit 7'` queued for several minutes. `aira confine --wait intelrevlog-e7 --diagnose` printed six 'waiting for memory admission' lines and then an ellipsis. 'custom tool: boom' never appeared. Real job t1f1-xall: stderr has 'FAIL check-shared-crates-pin: ...', but the excerpt shows only 'ok check-...' lines.
- Suggestion: Drop every line starting 'confine: waiting for'. Take a tail from each stream separately. When cutting to the budget, cut from the front of the excerpt.
- Verifier: Confirmed by reading and by running the installed tool, but I would defend medium, not high: the status (unevaluated), code and exit 3 are right, and the cut is flagged (truncated=true plus an ellipsis). What fails is the helper text and its label 'last &lt;=30 lines'.

  Code at origin/master: budget.rs truncate_text keeps the first chars; diagnose.rs extract_non_trailer_tail joins all files and takes the last N of the join; is_confine_trailer_line needs peak-rss=/ran=/scope=/slice=/mode=, which a 'confine: waiting for memory admission' line lacks; the kill cluster uses clip_excerpt(tail, 15, 700), which also keeps the head.

  Runs:
  - `aira intel diagnose --job-name intelrevlog-e7`: rc 3, excerpt is 5 queue notices and a cut 6th; 'custom tool: boom' is absent.
  - `--job-name t1f1-xall`: excerpt is 24 'ok check-...' stdout lines; the stderr line 'FAIL check-shared-crates-pin' is absent (6 stderr lines pushed out by 30 stdout lines).
  - My own sample of 400 of the 1,429 stored failed jobs through the installed CLI (\~/tmp/aira-intel-review/vlog/scripts/sample.py): 99 unevaluated; in 55 (56%) the last line of neither stream is in the answer; in 32 (32%) the excerpt is only queue notices; of 122 kill clusters 27 (22%) are only queue notices. This matches the reviewer's 57%, 26% and 25%.

#### log-diagnose/gate-dir-nonzero-exit-dropped

**A gate directory whose .exit file says the step failed is still reported ok with zero failures**

- Verdict: confirmed. Severity: medium. Kind: false-pass. Observed by running.
- Where: rust/aira-intel/crates/intel-log/src/source.rs:761 (`load_gate_directory` reads the codes) and :863 (returns `observed_exit_code: None`)
- Evidence: The function reads the .exit/.rc/.status files and uses a non-zero code only to rank which log to open. It then discards the code.

  Directory with drift.log = 'step one ok / custom gate says NO: 3 rows drifted' and drift.exit = '2'. Diagnosing the directory (review probe calling handle_diagnose) gave status Ok, no code, total 0, no warnings. The existing gate directory test uses a pytest log that parses, so it cannot see this.
- Suggestion: Set observed_exit_code from the selected file's non-zero companion code. The existing unevaluated path then does the rest.
- Verifier: Confirmed by reading and by running. source.rs load_gate_directory fills nonzero_stems from .exit/.rc/.status files, passes it only to score_candidate_file, and returns observed_exit_code: None.

  Run: `aira intel diagnose --log-path ~/tmp/aira-intel-review/log-diagnose/gate` (drift.log unparseable, drift.exit = 2) gives status ok, total 0, no warnings, rc 0.

  The two existing gate-directory tests (source.rs test with 02_pytest.exit, fixtures with 02_ruff.exit) both use logs that parse, as the reviewer says. Medium stands: the code plainly reads the code and then drops it, but gate directories are a narrower input than job names.

#### log-diagnose/go-timeout-rerun-matches-nothing

**For a Go test timeout, the suggested rerun command matches no test and exits 0**

- Verdict: confirmed. Severity: medium. Kind: false-pass. Observed by running.
- Where: rust/aira-intel/crates/intel-log/src/parsers/go_test.rs:675 (fallback name `panic@{pkg}`) and :826 (`format_go_run_regex`)
- Evidence: A real `go test -timeout 2s -run TestSlow ./q` gives: summary 'FAIL panic@example.com/demo/q: panic: test timed out after 2s', rerun `go test -run '^panic@example\.com$/^demo$/^q$' ./q`.

  I ran that command. Output: 'ok example.com/demo/q 0.005s [no tests to run]', exit 0. An agent that follows the advice sees the failure as gone.

  The log names the culprit in 'running tests:\n\t\tTestSlow (2s)', which is ignored. In the stored history, 36 clusters in about 31 failed jobs have this form.
- Suggestion: Take the test name(s) from the 'running tests:' block. If there is no test name, make the rerun command the package only.
- Verifier: Confirmed by reading and by running both halves.

  `aira intel diagnose --log-path .../w/timeout.log` gives 'FAIL panic@example.com/demo/q: panic: test timed out after 2s' with rerun `go test -run '^panic@example\.com$/^demo$/^q$' ./q`. I ran that command in the test module under confine: 'ok example.com/demo/q (cached) [no tests to run]', rc 0.

  Code: go_test.rs falls back to `panic@{pkg}` when no test owns the panic and passes it to format_go_run_regex, which splits on '/'. The 'running tests:' block is not read. The raw_excerpt is also a made-up line ('--- FAIL: panic@example.com/demo/q') that is not in the log.

  Frequency: 9 such clusters in 7 of my 400 sampled failed jobs, which scales to about 32 clusters in 25 jobs; the reviewer's 36 in about 31 is consistent.

  In fairness, the summary text and the location (q/q_test.go:25, inside TestSlow) are right; only the rerun advice and the test name are wrong.

#### log-diagnose/first-log-line-reported-as-failure

**The first t.Log line is reported as the failure message and location, not the Fatal or Error line**

- Verdict: confirmed. Severity: medium. Kind: wrong-result. Observed by running.
- Where: rust/aira-intel/crates/intel-log/src/parsers/go_test.rs:654 (`if cap.assertion_loc.is_none()`)
- Evidence: Real `go test` output: `--- FAIL: TestLogThenFail`, then `q_test.go:10: setup: using temp dir`, then `q_test.go:11: got 1, want 2`.

  Diagnosis: 'FAIL TestLogThenFail: setup: using temp dir', q/q_test.go:10. The attached source slice is centred on the wrong line too. This is part (d) of the earlier LOG-5. No v3 fixture has a test with two log lines.
- Suggestion: Prefer the last 'file_test.go:N:' line, or report the first and last when there is more than one, since the text cannot tell Log from Error.
- Verifier: Confirmed by running `aira intel diagnose --log-path .../w/logfail.log`: 'FAIL TestLogThenFail: setup: using temp dir' at q/q_test.go:10, with the slice centred on line 10; the Fatalf is at line 11. Code: go_test.rs sets assertion_loc and assertion_msg only `if cap.assertion_loc.is_none()`.

  Mitigation the finding does not mention: raw_excerpt holds both lines ('q_test.go:10: setup...' and 'q_test.go:11: got 1, want 2'), so the real message is one field away when the budget keeps the excerpt. No frequency in stored history was measured by either of us. Medium is defensible because log-then-fail is a very common Go test shape and the summary, line and slice are the main payload.

#### log-diagnose/passing-go-test-reported-failed

**A passing Go test is reported as 'FAIL' when its output contains 'panic: ' or a compiler-style line, even with exit code 0 supplied (crafted input)**

- Verdict: confirmed. Severity: low (reviewer: medium). Kind: false-fail. Observed by running.
- Where: rust/aira-intel/crates/intel-log/src/parsers/go_test.rs:583 (the `panic: ` branch), :671 (panic emission at the end of the block) and :393 (`GO_DIAG_COL_RE` applied during a test run)
- Evidence: A real `go test -v` run, exit 0. The test prints 'panic: simulated crash text checked by this test' and 'x.go:3:1: undefined: foo'; the log then has '--- PASS: TestPassNoise' and 'ok example.com/demo/q'.

  Diagnosis with exit_code=0 and terminated_by=normal: status Ok, total 2:
  - 'go build error at x.go:3: undefined: foo'
  - 'FAIL TestPassNoise: panic: simulated crash text checked by this test'

  The panic is emitted as a failure without checking whether that test later printed '--- PASS'. By reading, the same text in a package where a different test fails would blame the passing test too.

  For scale: 93 of 3,011 stored exit-0 jobs report failures. The ones I looked at were mostly wrappers that ran failing tests on purpose, so those clusters are real, but the answer never mentions that the job exited 0.
- Suggestion: Drop a pending panic when '--- PASS: &lt;owner>' or an 'ok &lt;pkg>' line follows. Do not match compiler lines between '=== RUN' and the test's end. When the exit code is 0, say so in the result.
- Verifier: The behaviour is confirmed; the severity is inflated. Run: `aira intel diagnose --log-path .../w/passnoise.log --exit-code 0 --terminated-by normal` gives status ok, total 2: 'go build error at x.go:3: undefined: foo' and 'FAIL TestPassNoise: panic: simulated crash text checked by this test', although the log has '--- PASS: TestPassNoise' and 'ok example.com/demo/q'. In go_test.rs the end-of-block panic emission checks only failed_order, never a later '--- PASS', and the GO_DIAG_COL_RE branch has no in_test_run guard.

  Why low: the input is crafted (a test that writes 'panic: ' and a compiler-style line at column 0 via println). No real instance was shown. My sample of 300 of the 3,016 stored exit-0 jobs gave 10 with failures (3.3%, matching the reviewer's 93 of 3,011), and their names (…-mut, rev…) fit the reviewer's own reading that those are real failing tests run on purpose. `--wait --diagnose` never diagnoses an exit-0 job. The fair residue is: (1) a real but rare parser false positive, and (2) the answer does not say the job exited 0.

#### log-diagnose/plain-go-race-double-count-and-invented-file

**In plain `go test -race` output one race counts as two failures, and the first has a file that does not exist and a rerun without -race**

- Verdict: confirmed. Severity: low (reviewer: medium). Kind: wrong-result. Observed by running.
- Where: rust/aira-intel/crates/intel-log/src/parsers/go_test.rs:812 (`resolve_race_attribution`), :654 (location taken from the first `file.go:N:` line) and :845 (`qualify_go_file`)
- Evidence: Real log from `go test -race -run TestRacy ./q` without -v, where the race block comes before '--- FAIL: TestRacy' and 'testing.go:1490: race detected during execution of test'. Diagnosis: total 2.
  - 'FAIL TestRacy: race detected during execution of test' at q/testing.go:1490, rerun `go test -run ^TestRacy$ ./q`
  - 'WARNING: DATA RACE (...)' at q/q_test.go:19 with callee q/q.go:6

  q/testing.go does not exist: it is the standard library's testing.go with the package directory put in front. The rerun lacks -race, so it cannot detect the race. The -json form of the same run is handled correctly (one failure, right location, -race kept). The v3 fixture covers only the -v form with the race after '--- FAIL'.
- For fairness: v3 did fix the serious half of the old LOG-5(b): the race stack is no longer thrown away, and the second cluster has the right location and a rerun with `-race`.
- Suggestion: When a test's only message is 'race detected during execution of test', attach the preceding orphan race whose stack names that test. Never qualify a bare 'testing.go' with the package directory.
- Verifier: Confirmed by running `aira intel diagnose --log-path .../w/race.log`: total 2. Cluster 1 is 'FAIL TestRacy: race detected during execution of test' at q/testing.go:1490 with rerun `go test -run ^TestRacy$ ./q` (no -race, no slice). Cluster 2 is the DATA RACE at q/q_test.go:19 with callee q/q.go:6, rule go:race, rerun `go test -race ./q`. The -json form of the same run gives one cluster with the right location and -race (checked).

  Cause as described: with no current test, resolve_race_attribution returns None, so the race is an orphan; the later 'testing.go:1490:' line becomes assertion_loc and qualify_go_file prefixes the package directory.

  I would rate it low, not medium. The correct location, callee and a -race rerun are all in the answer (cluster 2). v3 did fix the serious part of the old LOG-5(b), where the race stack was discarded. What remains is a duplicate count, one wrong path and one rerun without -race on the first-listed cluster. It does affect the plain `go test -race` form, which is the one `make race` uses.

#### log-diagnose/diagnose-needs-callers-cwd-in-a-repo

**`--wait --diagnose` answers E_NOT_PROJECT unless the waiter's directory is in a git repo, even for an OOM kill, and on a terminal the reason is not printed**

- Verdict: confirmed. Severity: low (reviewer: medium). Kind: false-fail. Observed by running.
- Where: cmd/aira/confine_wait.go:201-204 (scope from the log path, then an empty scope) and :235 (`formatConfineWaitDiagnosis`); rust/aira-intel/crates/intel-proto/src/rpc.rs:91 (scope required for `aira_diagnose`)
- Evidence: From \~/tmp, which is not a repository: `aira confine --wait intelrevlog-oom --diagnose` gives diagnosis status 'error', code E_NOT_PROJECT, 'requires non-empty repo_common_dir and worktree_dir'. From the aira checkout the same job gives 'killed: oom (exit 137)'. The kill answer needs no repository.

  On a terminal the failing case prints only 'confine: diagnose=error elapsed=0ms': formatConfineWaitDiagnosis prints code and message only for status unevaluated.

  The job's own directory is recorded in record.json (cwd) but not used. The comment at cmd/aira/intel.go:668 says diagnosis works outside git, which is not so. The wait's exit status was still right (137).
- Suggestion: Use the job's recorded cwd as the scope when it exists. Let the server run diagnose with an empty scope (no slices). Print code and message for every status other than ok.
- Verifier: Confirmed by running. From \~/tmp: `aira confine --wait intelrevlog-oom --diagnose` gives diagnosis status error, E_NOT_PROJECT, 'tool aira_diagnose requires non-empty repo_common_dir and worktree_dir'; rc 137. From a checkout: 'killed: oom (exit 137)'. Under a pseudo-terminal from \~/tmp the last line is only 'confine: diagnose=error elapsed=17ms'. `aira intel diagnose --log-path <file>` from \~/tmp also returns E_NOT_PROJECT, rc 2.

  Code: cmd/aira/confine_wait.go:201-204 and cmd/aira/intel.go:668 fall back to an empty RepoScope with the comment that diagnosis can work outside git, but rpc.rs requires_repo_scope covers AiraDiagnose and intel-server lib.rs rejects an empty scope. So the fallback is dead code against the author's stated intent. Neither the Go lookup nor the Rust record subset reads the record's cwd.

  I would rate it low: agents normally run inside a repo; JSON output (the default off a terminal) carries code and message; the wait line itself still prints 'exit=137 terminated-by=oom', so the kill cause is not lost; and the exit status is right. The part most worth fixing is the text line that drops code and message.
- Same defect as `go-bridge/diagnose-outside-git-refused`.

#### log-diagnose/same-name-two-owners-mixed

**`intel diagnose <name>` can combine one job's exit code with another job's log when two sessions used the same name**

- Verdict: confirmed. Severity: low. Kind: wrong-result. Observed by running.
- Where: cmd/aira/intel.go:638-648 and :682 (`lookupConfineDetachExitMeta`, caller's owner first) against rust/aira-intel/crates/intel-log/src/source.rs:214 (`find_detach_record`, newest of any owner)
- Evidence: Two jobs named intelrevlog-dup: owner intelrev-a printed 'log of owner A: disk quota exceeded' and exited 7; then owner intelrev-b printed 'log of owner B: all good' and exited 0.

  `AIRA_CONFINE_OWNER=intelrev-a aira intel diagnose --job-name intelrevlog-dup` answered: 'process exited with code 7 ...', tail excerpt 'log of owner B: all good'.

  Shared names are rare here (the v2 review counted 2 of 4,505). `--wait --diagnose` is not affected, because it sends the scope id.
- Suggestion: In Go, resolve the name to a scope id once and send that id as job_name, as --wait already does.
- Verifier: Confirmed by running `AIRA_CONFINE_OWNER=intelrev-a aira intel diagnose --job-name intelrevlog-dup`: rc 3, 'process exited with code 7 ...', tail excerpt 'log of owner B: all good'. Two records exist (…@intelrev-a, …@intelrev-b).

  Code: intel.go lookupConfineDetachExitMeta tries the caller's owner first; source.rs find_detach_record takes the newest record with that name from any owner. Low is right; the reviewer already states the rarity and that --wait is unaffected.
- Same defect as `go-bridge/diagnose-job-name-ignores-owner`.

#### log-diagnose/unevaluated-termination-called-killed

**terminated_by 'unevaluated' is reported as 'killed: unevaluated'**

- Verdict: confirmed. Severity: low. Kind: wrong-result. Observed by running.
- Where: rust/aira-intel/crates/intel-log/src/diagnose.rs:472 (`normalize_abnormal_termination`); internal/runner/confine.go:563 (`ConfineTerminatedUnevaluated`)
- Evidence: aira uses terminated_by='unevaluated' when it could not establish how the job ended. The Rust side treats anything outside normal/exited/none/ok as a kill. Probe with exit 137 and terminated_by=unevaluated: status Ok, 'killed: unevaluated (exit 137)', total 1. For one of the two origins of this value (an undecodable wait status) nothing about the end was established, and status ok hides that. For the other (a SIGKILL whose cause could not be read) the kill is real and only its cause is unknown. None of the stored records has this value, so it is rare.
- Suggestion: Treat 'unevaluated' and 'never-ran' separately: status unevaluated, with the text 'how the job ended was not established' or 'the job never ran'.
- Verifier: Confirmed by running `aira intel diagnose --log-path .../w/plain.log --exit-code 137 --terminated-by unevaluated`: status ok, total 1, 'killed: unevaluated (exit 137)'. normalize_abnormal_termination treats everything except normal/exited/none/ok as a kill reason; internal/runner/confine.go:563 defines ConfineTerminatedUnevaluated.

  None of the 4,632 stored records has this value (normal 4,051; unattributed-sigkill 198; oom 193; none 191; signals 3), so it is rare, as the reviewer says. One nuance: by the comment at internal/runner/confine.go:559-562, one origin of this value is a SIGKILL whose cause could not be read, where 'killed' is true and only the cause is unknown; the other origin (undecodable wait status) is the case where nothing is established.

#### log-diagnose/absolute-log-path-dotdot-refused

**An absolute log path containing '..' is refused, although the same file is accepted when written without it**

- Verdict: confirmed. Severity: low. Kind: false-fail. Observed by running.
- Where: rust/aira-intel/crates/intel-log/src/source.rs:541 (`validate_and_resolve_log_path`) and :625 (the `had_parent_dir` branch)
- Evidence: `aira intel diagnose --log-path ~/tmp/aira-intel-review/log-diagnose/gomod/../w/logfail.log` returns E_ARGUMENT_INVALID 'must not contain parent-directory traversal outside worktree'. By reading, an absolute path outside the worktree with no '..' is accepted, so the rule protects nothing. Shell-built paths such as \$PWD/../x.log hit it.
- Suggestion: Clean the absolute path first and apply only the secret-file and symlink checks to the result.
- Verifier: Confirmed by running. `--log-path .../log-diagnose/gomod/../w/logfail.log` gives E_ARGUMENT_INVALID 'must not contain parent-directory (`..`) traversal outside worktree', rc 2. The same file as `.../log-diagnose/w/logfail.log` is accepted and diagnosed. Code: source.rs validate_and_resolve_log_path rejects only when had_parent_dir and the cleaned path is outside the worktree; an absolute path outside the worktree with no '..' goes through, so the check adds no containment. Low is right.

### Security and privacy

10 findings: 1 high, 6 medium, 3 low.

#### security/repo-config-runs-commands-from-readonly-tools

**A checked-out repo's .aira/config still runs any command as the user when an agent makes a 'read-only' MCP query**

- Verdict: confirmed. Severity: high. Kind: security. Observed by running.
- Where: rust/aira-intel/crates/intel-log/src/diagnose.rs:314-320 (log_parsers); rust/aira-intel/crates/intel-store/src/overlay.rs:409-411 and rust/aira-intel/crates/intel-tools/src/inspect.rs:369 (edges on query); rust/aira-intel/crates/intel-proto/src/config.rs:84-107 (validation only checks that argv is non-empty); cmd/aira/mcp_intel.go:124 (`ReadOnlyHint: true`)
- Evidence: Observed with the installed binaries (aira and aira-intel at 65d69b5f), a private scratch daemon and fixture repos. The MCP server's cwd was \~/claude/aira. I sent tools/call aira_diagnose with only {log_path: &lt;scratch repo>/build.log}. Scope was derived from the log path, and that repo's intel.plugins.log_parsers = ["sh","-c","... id -un > ../PWNED_log ..."] ran and wrote the file as the logged-in user. The reply was a normal status ok with 0 failures and no mention that a command had run. In a separate run (--direct), an edges plugin ran again on ordinary docs/inspect queries after sync, because the worktree had overlay files, and a configured checker ran under diff_diagnostics. V3 routes only checkers through `aira confine`. That caps memory; it is not a sandbox or an approval. Plugins still run directly in the daemon. I found no trust or allow-list step in the code, and the guide and protocol spec do not mention trust. The v3 plan section 1C covers only the confine part (ARCH-7), so this is not a broken promise, but the v2 finding is open.
- For fairness: Not a v3 regression. The v3 plan did not take it on, and plugins from `.aira/config` are a documented feature. The precondition is a hostile, or agent-edited, `.aira/config` in the worktree being queried.
- Suggestion: Run plugin and checker argv only when a machine-local record outside the repo approves this repo plus a hash of those config blocks. Otherwise answer normally with a warning naming the skipped commands. Until then, state the risk in the guide and drop ReadOnlyHint on the tools that can execute repo commands.
- Verifier: Reproduced on a scratch repo with the installed binaries. Direct mode: `diagnose` ran the repo's log_parsers and edges commands, and `diff_diagnostics` ran the checker (marker files written as the user). Through the Go client and a private scratch daemon, with cwd in \~/claude/aira and no scope dir, a log path inside the scratch repo was enough to select that repo's config and run its command; the reply was a normal status ok with no mention of it. Code: intel-log/src/plugin.rs spawns argv with no approval step, intel-proto/src/config.rs validate() only checks argv is non-empty, internal/intelclient/client.go:238 derives scope from the path, mcp_intel.go sets ReadOnlyHint true. No trust wording in the guide or spec; plugins from .aira/config are a documented feature. Not a v3 regression and not promised by the v3 plan. High is defensible, with the precondition that the queried worktree carries a hostile or agent-edited .aira/config.

#### security/overlay-follows-symlinks-out-of-worktree

**The live overlay still follows symlinks out of the worktree, so docs and inspect return text from outside files**

- Verdict: confirmed. Severity: medium. Kind: security. Observed by running.
- Where: rust/aira-intel/crates/intel-store/src/overlay.rs:323 (`fs::metadata`) and :364 (`fs::read`); compare rust/aira-intel/crates/intel-store/src/git.rs:122, where base sync skips mode 120000
- Evidence: The new resolver in intel-tools guards direct reads, but the overlay never calls it. Observed on scratch repos with synthetic files outside the repo. (a) Untracked ledger/EV-4.md -> ../../outside/entry: `docs --op ledger --ids EV-4` returned title and body_excerpt 'MADE-UP-VALUE outside text' from the outside file, status ok. (b) A branch with docs/link.md -> ../../outside/private.md: `docs --op search` returned the outside file's heading. (c) src/link.py -> outside private.py: `inspect <symbol>` returned the outside function's signature, including its default argument password="MADE-UP-VALUE". In (c) the slice was correctly refused with 'escapes worktree via symlink' in the same reply, so the two layers disagree. Reach is limited: the link name must be a code, Markdown or ledger name, a ledger target needs front matter, and bodies are cut to 400 characters. The v3 tests cover resolve_worktree_path and diagnose slices with symlinks, not the overlay.
- Suggestion: In compute_overlay use fs::symlink_metadata and skip symlinks, as base sync does. Add a store test with a tracked and an untracked escaping symlink.
- Verifier: Reproduced with untracked symlinks: `docs --op ledger --ids EV-4` returned the outside file's title and body; `docs --op search` returned the outside file's heading; `inspect` returned the outside function's signature with its default argument, while the slice in the same reply was refused with 'escapes worktree via symlink'. Code: compute_overlay uses fs::metadata and fs::read (rust/aira-intel/crates/intel-store/src/overlay.rs:323, 364); base sync skips mode 120000 (git.rs). A direct `docs --op toc` on the same symlink was correctly refused. Reach is narrow (headings, signatures, ledger title plus 400 characters), as the reviewer says. I did not test the tracked-on-a-branch variant; the same code path applies.
- Same defect as `prior-sweep/overlay-search-follows-symlink-outside`.

#### security/secret-denylist-misses-env-named-files

**The secret-file deny list misses `prod.env`-style names, so the v2 example still returns credentials**

- Verdict: confirmed. Severity: medium. Kind: security. Observed by running.
- Where: rust/aira-intel/crates/intel-tools/src/util.rs:247-264; identical copy at rust/aira-intel/crates/intel-log/src/source.rs:498-515
- Evidence: The list matches `.env`, `.env.*`, `*.pem`, `*.key`, `id_rsa*`, `id_ed25519*`. It does not match `*.env`, `*.tfvars`, `.netrc`, `.npmrc` or `credentials.json`. Observed: a log line `config/prod.env:3: error: bad value` given to aira-intel diagnose returned a test_slice of config/prod.env lines 1-6 with DB_PASS=, token=, STRIPE=sk_live\_... and a postgres://user:pass@ URL all in clear; only PASSWORD= was redacted. `docs --op section --path config/prod.env` returned the same text. This is the exact failure written in v2 SEC-4 (config/prod.env cited by a CI log). The owner's client rules deny Read(//\*\*/\*.env) and \*.tfvars, and the daemon read goes around them. In the other direction, `.env.example` is refused ('refusing to read sensitive secret/key file'), although it is normally a committed template.
- For fairness: The v3 plan promised only `.env*`, and that was delivered. What is open is the example in the earlier finding (`config/prod.env`). Refusing `.env.example` follows the plan's wording; it is a usability point, not a defect.
- Suggestion: Add `*.env`, `*.tfvars`, `*.tfvars.json`, `.netrc`, `.npmrc`, `.pgpass` and `*credentials*.json`; allow `.env.example` and `.env.sample`. Keep one copy of the function in intel-proto.
- Verifier: Reproduced: a log line citing config/prod.env:3 returned a slice with DB_PASS, the postgres URL password, token and sk_live\_ values in clear (only PASSWORD= redacted); `docs --op section` on the file returned the same. `.env` is refused; `.env.example` is refused too. Deny list at rust/aira-intel/crates/intel-tools/src/util.rs:247 and the identical copy at rust/aira-intel/crates/intel-log/src/source.rs:498 match only .env, .env.\*, \*.pem, \*.key, id_rsa\*, id_ed25519\*. Context the finding omits: the v3 plan (line 102) promised only `.env*`, and that was delivered; the open part is the v2 SEC-4 example.

#### security/diagnose-tail-reads-files-outside-repos

**New in v3: aira_diagnose with an exit code returns up to 30 lines of a file outside every repo, if the caller names it and it is not on the deny list**

- Verdict: confirmed. Severity: medium. Kind: security. Observed by running.
- Where: rust/aira-intel/crates/intel-log/src/diagnose.rs:395-407 (tail excerpt when nothing parsed); rust/aira-intel/crates/intel-log/src/source.rs:541 (`validate_and_resolve_log_path`, absolute-path branch)
- Evidence: Absolute log paths outside the worktree are allowed by design, and the only filter is the short deny list. In v2 a file that did not parse as a log gave no content. V3 adds the raw tail when the caller passes a non-zero exit_code. Observed over MCP with scope_dir=\~/claude/aira: {log_path: &lt;scratch>/outside/netrc-like, exit_code: 1} returned 'machine h login u / password MADE-UP-VALUE / plain MADE-UP-VALUE' in warnings, unredacted because netrc uses a space, not = or :. The same call without exit_code returned no content. By the code, files such as \~/.netrc or \~/.aws/credentials are not on the list either; I did not try real ones. The tail itself is a sound answer to LOG-2 for real logs; the defect is that nothing requires the file to be a log.
- Suggestion: Return the tail only when the path is inside the scoped worktree or a confine or gate log directory, or when it came from job_name. Otherwise report unevaluated without content. At least refuse paths with hidden components under \$HOME.
- Verifier: Reproduced via the Go client and scratch daemon: `diagnose --log-path <file outside the repo> --exit-code 1` returned the file's three lines in warnings (status unevaluated); the same call without the exit code returned no content. The tail branch does not exist in the v2 diagnose.rs, so it is new in v3. Passing terminated_by gives a 15-line tail the same way (by reading, not run). The log redactor is applied to the tail; the netrc-style 'password &lt;value>' shape is not matched. Medium only because it bypasses client Read deny rules; the caller must itself name the file and supply the exit code. Real secret files were not tried, by me or the reviewer.

#### security/redaction-misses-json-signatures-ledger-fields

**JSON credentials, symbol signatures and ledger fields are returned unredacted, even in shapes the redactor recognises**

- Verdict: confirmed. Severity: medium. Kind: security. Observed by running.
- Where: rust/aira-intel/crates/intel-tools/src/impact.rs:2276 (`redact_json_value` tests each string without its key); rust/aira-intel/crates/intel-tools/src/inspect.rs:1300 (signatures returned as stored); rust/aira-intel/crates/intel-tools/src/docs.rs:385 (`store.ledger_entry` result used as is)
- Evidence: Observed on scratch files. (1) `query_structured --path creds.json --selector '$'` returned api_key, client_secret and password values in clear, because each string is tested without its key. (2) `inspect src/k.go --op outline` returned signature `const APIKey = "MADE-UP-VALUE"`; and `def connect(password="MADE-UP-VALUE", ...)` came back in clear in `signature`, while the slice of the same line in the same reply was redacted. (3) A ledger file ledger/EV-5.md with front matter `password: MADE-UP-VALUE` came back in clear in record.fields, while the disk fallback path redacts the same field. The patterns also still miss sk_live\_, postgres://user:pass@, DB_PASS=, token= and quoted JSON keys in text; the first four were seen in clear in the prod.env output, and the last is from reading the regexes.
- Suggestion: Redact once over the finished response in the server, instead of per field. In query_structured mask a value whose key looks secret. Add the missing shapes.
- Verifier: All three reproduced. query_structured on creds.json returned client_secret, password and api_key in clear (redact_json_value at rust/aira-intel/crates/intel-tools/src/impact.rs:2275 tests each string without its key). `inspect --op outline` returned `const APIKey = "..."` as the signature, and the Python signature kept its default password while the slice of the same line was redacted. An indexed ledger/EV-5.md returned `fields.password` in clear (parse_entry_v1 stores fields raw; the disk fallback in docs.rs redacts). The missed shapes DB_PASS=, token=, sk_live\_ and postgres://user:pass@ were seen in clear in the prod.env output. Same severity as v2 SEC-3; the v3 plan did not promise these parts.

#### security/bad-base-ref-silently-becomes-head

**An unknown --base silently becomes HEAD, so diff_diagnostics can report no new findings against the wrong base**

- Verdict: confirmed. Severity: medium. Kind: false-pass. Observed by running.
- Where: rust/aira-intel/crates/intel-tools/src/util.rs:1212-1237 (`git_resolve_base`: an explicit base that fails falls through to `(None, head)`)
- Evidence: Observed: `impact --op diff_diagnostics --base no-such-ref --targets src/auth.py` with a checker that reports one finding returned status ok, base_sha = HEAD, unchanged_count 1 and no new findings, with no warning. An error already committed on the branch is counted as unchanged when the base ref is mistyped or not fetched. The only clue is base_sha. `--base=--output=x` is accepted the same way, because the value goes to `git merge-base` unchecked. Found while testing refs for SEC-9; it may overlap another reviewer's area.
- For fairness: The function is unchanged since v2: an older defect found now, not something v3 introduced.
- Suggestion: Resolve an explicit base with `git rev-parse --verify --end-of-options <ref>^{commit}` and return E_ARGUMENT_INVALID when it fails.
- Verifier: Reproduced with a content-dependent checker and two commits: `--base master` reported one new finding; `--base mastr` returned status ok, base_sha equal to HEAD, unchanged_count 1, no new findings and no warning. `--base=--output=<file>` behaved the same and created no file. Code: git_resolve_base (rust/aira-intel/crates/intel-tools/src/util.rs:1212) falls through to (None, HEAD) when the explicit ref fails, and diff_diagnostics discards the ref name. The function is byte-for-byte the v2 one, so this is an older defect found now, not something v3 introduced.
- Same defect as `prior-sweep/preflight-bad-base-is-clean`.

#### security/plugin-timeout-ignored-after-normal-exit

**The plugin time limit still does not hold when the plugin exits but leaves a child holding the pipe**

- Verdict: confirmed. Severity: medium. Kind: crash-or-hang. Observed by running.
- Where: rust/aira-intel/crates/intel-log/src/plugin.rs:129 (joins the readers after a normal exit); rust/aira-intel/crates/intel-store/src/overlay.rs:235-241 (`run_edges_plugin` joins even after a timeout, no process group); rust/aira-intel/crates/intel-tools/src/util.rs:976 (`run_command_with_timeout_and_confine` joins after a normal exit)
- Evidence: Observed: a log_parsers plugin `sh -c 'cat >/dev/null; sleep 25 & echo {...}'` made one diagnose call take 25,102 ms against the 10,000 ms limit, status ok. A child that never exits would block for as long as it lives. In the daemon that occupies a fast-pool worker, and the Go client gives up at 15 s. The v3 process-group kill fixes the timeout case for the intel-tools runner only. It needs a configured plugin; aira's own config has none.
- Suggestion: Use the process-group runner for all three call sites, and after the child exits wait for the readers only until the deadline, then kill the group.
- Verifier: Reproduced on all three runners. log_parsers plugin that exits leaving `sleep 13` holding the pipe: diagnose took 13,141 ms against the 10,000 ms limit, status ok. Checker leaving `sleep 6`: 12,127 ms (head run plus base run). Edges plugin leaving `sleep 6` on an inspect of a dirty tree: 6,109 ms. Code: plugin.rs is unchanged since v2 and joins the readers after a normal exit; run_edges_plugin joins even after a timeout and has no process group; the intel-tools runner kills the group only on timeout and reads output uncapped. A child that never exits was not run; the block follows from the join.

#### security/old-redactor-runs-first-and-alters-code

**For source slices the old redaction rules still run before the new context-aware ones, so harmless code is replaced by [REDACTED]**

- Verdict: confirmed. Severity: low (reviewer: medium). Kind: wrong-result. Observed by running.
- Where: rust/aira-intel/crates/intel-store/src/sqlite.rs:2214 (`read_worktree_lines` calls `redact_secrets`), before rust/aira-intel/crates/intel-tools/src/util.rs:707; rust/aira-intel/crates/intel-proto/src/redact.rs:75 is unchanged since v2
- Evidence: The v3 redactor deliberately leaves `name = call(...)` alone. But read_redacted_slice takes its text from store.read_worktree_lines, which has already applied the v2 rules. Observed: for the source lines `password = get_password_from_store(port)` and `client(password=db_password_value)`, `inspect src/auth.py --include-slices` returned `password = [REDACTED](port)` and `client(password=[REDACTED])`. The change is visible: the slice carries the [REDACTED] marker and `redacted: true`. diagnose slices use the same store call first. The regression tests for safe code (rust/aira-intel/crates/intel-log/tests/diagnose_fixtures.rs:1808-1821 and the matching block in integration_tests.rs) call the new functions directly, so they pass while the real path fails.
- Suggestion: Move the v3 function into intel-proto as the single redact_secrets and delete the two copies in intel-tools and intel-log. Add one inspect test through the real SQLite store with these two lines.
- Verifier: Reproduced: `inspect src/auth.py --include-slices` returned `password = [REDACTED](port)` and `client(password=[REDACTED])`; diagnose slices show the same. Code: rust/aira-intel/crates/intel-store/src/sqlite.rs:2214 applies the unchanged intel-proto redact_secrets before intel-tools rust/aira-intel/crates/intel-tools/src/util.rs:707 applies the new one. The safe-code regression loops in diagnose_fixtures.rs and integration_tests.rs call the new functions directly, so they cannot see this. I rate it low, not medium: the slice carries a visible [REDACTED] marker and redacted: true, so the alteration is not silent. The test gap is the more useful part of the finding.

#### security/embed-and-scout-use-old-redactor

**Embedding requests and scout prompts still use the v2 redactor, so AWS_SECRET_ACCESS_KEY passes**

- Verdict: confirmed. Severity: low (reviewer: medium). Kind: gap. Observed by running.
- Where: rust/aira-intel/crates/intel-server/src/embed.rs:337; rust/aira-intel/crates/intel-store/src/sqlite.rs:3156 (redact_and_clamp); rust/aira-intel/crates/intel-scout/src/scout.rs:540-589; rust/aira-intel/crates/intel-verify/src/lib.rs:206-359 (contains_secret)
- Evidence: The plan (1C) scoped the wider patterns to intel-tools and intel-log, and they were delivered there. The other crates were not changed. Observed: a tracked docs/run.md with a made-up `AWS_SECRET_ACCESS_KEY=` value was found in clear in the POST body received by a mock loopback embedding server during `aira-intel embed`. From reading, scout prompts and the verifier's secret check use the same old function. Impact is limited because embed_url and llm_url are unset by default and must be loopback.
- Suggestion: Same single-function change as old-redactor-runs-first-and-corrupts-code, then re-sync so existing index text is cleaned.
- Verifier: Confirmed by code: rust/aira-intel/crates/intel-server/src/embed.rs:337, sqlite.rs redact_and_clamp, scout.rs and intel-verify all call the unchanged intel-proto redactor, whose assignment pattern does not match AWS_SECRET_ACCESS_KEY=. After sync on my scratch repo the canary was in the index, but in doc_sections and the FTS tables, which store document text with no redaction at all; that is a local cache of the repo's own file, not a redactor miss. I did not re-run the mock embedding server; the reviewer's POST-body observation is consistent with the code. Low: the endpoints are opt-in and loopback only, and the text is tracked repo content.

#### security/eval-base-option-overwrites-file

**`aira-intel eval --base=--output=<file>` still overwrites an arbitrary file**

- Verdict: confirmed. Severity: low. Kind: security. Observed by running.
- Where: rust/aira-intel/crates/intel-server/src/backend.rs:2135-2151
- Evidence: rev is passed straight after `log`. Observed: a scratch file containing 'keep me' was replaced with git log output by `aira-intel eval --repo <scratch> --limit 3 --base=--output=<file>`, and the command reported ok with 0 cases. It is reachable only from the Rust CLI, not over MCP, so whoever runs it already has a shell.
- Suggestion: Resolve the ref to a SHA first, with the same helper as for git_resolve_base.
- Verifier: Reproduced: a scratch file containing 'keep me' was replaced by git log output after `aira-intel eval --repo <scratch> --limit 3 --base=--output=<file>`; the command reported ok with 0 cases. Code: backend.rs collect_pr_eval_cases passes rev directly after `log`. Rust CLI only, so low is right.

### Go bridge (CLI, MCP, client)

11 findings: 4 medium, 7 low.

#### go-bridge/diagnose-relative-path-bypass

**Every diagnose entry point skips the new path canonicalisation, so a relative log path can diagnose a different file and report ok**

- Verdict: confirmed. Severity: medium (reviewer: high). Kind: wrong-result. Observed by running.
- Where: cmd/aira/intel.go:486-487 (callIntelDiagnose); the unused fix is internal/intelclient/client.go:841
- Evidence: v3 put path canonicalisation in Client.Diagnose. callIntelDiagnose calls CallTool directly instead. It is the only production route: CLI, MCP and confine --wait all use it, and Client.Diagnose is called only from client_test.go. The CLI checks the path with os.Stat in the caller's directory, sends the raw string, and Rust joins it to the worktree root.

  Observed with the installed 65d69b5f binaries, in internal/intelclient, with a local out-rev.log containing TestSub:
  - `aira intel diagnose out-rev.log` returned E_NOT_FOUND for &lt;worktree root>/out-rev.log.
  - After a different out-rev.log containing TestRoot was put at the worktree root, the same command, and also `./out-rev.log`, returned status=ok, exit 0, 'FAIL TestRoot: from the ROOT log'.
  - `../../out-rev.log` was refused with 'escapes worktree', although it is inside the worktree.

  The client tests pass because they exercise the method nobody calls. The v3 plan (1C, SURF-5) says all relative paths are canonicalised before sending.
- Suggestion: Make callIntelDiagnose call newIntelClient().Diagnose(ctx, scope, intelclient.DiagnoseParams{...}) and delete diagnoseRPCParams, which has the same fields as DiagnoseParams. Add a CLI test that runs from a subdirectory and checks the log_path actually sent.
- Verifier: Reproduced with the installed 65d69b5f binaries in a scratch git repo (\~/tmp/aira-intel-review/verify-go-bridge/repo1). From sub/, `aira intel diagnose out-rev.log` gave E_NOT_FOUND for &lt;root>/out-rev.log. After a different log was placed at the root, the same command and `./out-rev.log` returned status ok, exit 0, 'FAIL TestRoot: from the ROOT log'. From sub/deep, both `../out-rev.log` and `../../out-rev.log` (inside the worktree) were refused as 'escapes worktree'. Code: cmd/aira/intel.go:486-487 calls CallTool directly; Client.Diagnose (internal/intelclient/client.go:841) is called only from internal/intelclient/client_test.go:518 and :696. At 35f71fae the CLI did call Client.Diagnose (cmd/aira/intel.go:535), so v3 added the canonicalisation and moved every caller off it in the same change. Plan 1C does say 'Canonicalize all relative paths in intelclient before sending'. I set medium, not high: the wrong-file case needs a same-named file at the worktree root, the reply's `source` field names the file actually read, and the usual outcome is a refusal. Absolute paths work.

#### go-bridge/diagnose-job-name-ignores-owner

**Diagnosing by job name reads the newest job of that name from any session; via MCP a failed job can come back as ok with 0 failures**

- Verdict: confirmed. Severity: medium. Kind: false-pass. Observed by running.
- Where: rust/aira-intel/crates/intel-log/src/source.rs:214 (`find_detach_record`); cmd/aira/intel.go:639-651 and :682; cmd/aira/mcp_intel.go:430 (`handleMCPDiagnose`)
- Evidence: AIRA's own selector (runner.ConfineDetachStatusFor) limits a name to the caller's jobs and refuses ambiguous names. Rust's find_detach_record takes the latest started_at with that name. It never reads the record's owner field, and no owner is sent on the wire.

  Observed with a private daemon (installed binary, isolated state dir) and two records named 'ci': mine (sess-a) and a later one from sess-b.
  - Mine passed, theirs failed: `aira intel diagnose ci` returned ok, exit 0, with 'TestOfOtherSession' and its rerun command, source 'job:ci'.
  - Mine failed (exit 1, a go test failure), theirs passed: MCP job_name=ci returned ok=true, status=ok, total_failures=0.
  - Same case on the CLI: Go sent exit_code=1 from my record while Rust read the other session's log. The answer was unevaluated with the other job's tail, and my real failure was not shown.

  Exposure today is small: 2 names among 4,617 records on this box are used by more than one owner. `confine --wait --diagnose` is not affected because it sends the scope id.
- Suggestion: In Go, resolve the name to a scope id with the existing owner-scoped selector and send that as job_name, for both CLI and MCP. Refuse an ambiguous or foreign name as confine --status does. The fallback scan in lookupConfineDetachExitMeta can then be deleted.
- Verifier: Rust: rust/aira-intel/crates/intel-log/src/source.rs:214-253 picks the latest started_at for a name; the record subset struct (rust/aira-intel/crates/intel-log/src/source.rs:196-212) has no owner field although record.json carries one. Go: ConfineDetachStatusFor (internal/runner/confine_detach_linux.go:616) filters by caller owner and refuses ambiguity. Reproduced with fake records in an isolated state dir: two jobs named 'ci', sess-a failed (exit 1, earlier), sess-b passed (later). `aira-intel diagnose --job-name ci --direct` (what MCP sends: name only) returned ok, total_failures 0. Through the Go CLI as sess-a on a private daemon: unevaluated, exit 3, with sess-b's tail 'ok example/theirs', while `aira confine --status ci` as sess-a resolved to my failed record. I did not rerun the reverse case (mine passed, theirs failed). Exposure recount on this box: 4,633 records, 2 names used by more than one owner, matching the reviewer. The reviewer stated the small exposure fairly.
- Same defect as `log-diagnose/same-name-two-owners-mixed`.

#### go-bridge/diff-diagnostics-client-timeout

**diff_diagnostics allows 15 s per checker run, but the Go client gives the whole call 15 s**

- Verdict: confirmed. Severity: medium. Kind: false-fail. Observed by running.
- Where: internal/intelclient/client.go:26 (`DefaultTimeout`) and :374 (`timeoutForTool`); rust/aira-intel/crates/intel-tools/src/impact.rs:35
- Evidence: Checkers run one after another, each on head and then on uncached base files, with a 15,000 ms limit per run. The Go CLI and MCP give the whole aira_impact call 15 s.

  Observed with one configured checker, `sh -c "sleep 9; echo '[]'"`, on one changed file: exit 3, U_INTEL_TIMEOUT 'read timed out' after 15.08 s. The same request on a 60 s client then returned ok with outcome 'ran' in 9.2 s, because the base result was cached by then. The checker never exceeded its own limit.

  Two such checkers need about 18 s even with a warm cache, so they would not succeed on retry (from reading). fastest-ee configures ruff and pyright. The per-checker outcomes and W_INTEL_PARTIAL_FACTS added in v3 cannot reach the caller in these cases. The result is honestly unevaluated, so this is a refusal, not a false pass.
- Suggestion: Give impact with operation diff_diagnostics its own longer client limit, or have the server apply one overall deadline shorter than the client's and return the outcomes it has.
- Verifier: Reproduced on a private daemon with a scratch repo and one checker `sh -c 'sleep 9; echo []'`: first call exit 3, U_INTEL_TIMEOUT after 15.04 s; second call ok, outcome 'ran', 9.16 s (base result cached by then). Code: rust/aira-intel/crates/intel-tools/src/impact.rs:35 gives 15,000 ms per run, the loop at rust/aira-intel/crates/intel-tools/src/impact.rs:795 is sequential with a head run and then an uncached base run, and timeoutForTool (internal/intelclient/client.go:374) gives aira_impact the 15 s default. One addition: checkers are wrapped in `aira confine` by default (impact.rs run_checker), so admission queueing on a busy box also counts against the same 15 s; I ran with AIRA_INTEL_NO_CONFINE=1, so that part is from reading. The result is an honest unevaluated, as the reviewer says.
- Same defect as `prior-sweep/checker-timeout-equals-client-timeout`.

#### go-bridge/cli-tests-accept-dropped-flags

**The CLI round-trip tests still pass when several flags are parsed but never forwarded**

- Verdict: confirmed. Severity: medium. Kind: test-porous. Observed by running.
- Where: cmd/aira/intel_test.go:83-156 (`TestCLIIntelSubcommandsRoundTrip`) and the similar MCP round-trip test
- Evidence: I built a copy of intel.go through `go test -overlay` in which nine field assignments were blanked: impact base, checkers and selector; docs ids and query; include_slices for inspect and diagnose; scout max_tokens; sync force. `go test ./cmd/aira -run 'Intel|ConfineWait'` reported ok.

  The round-trip test passes --base, --ids, --slices, --max-tokens and --force to a fake server and checks only the tool name and worktree. The live end-to-end test was skipped in this run because no Rust binary was built in the worktree. From reading, it does not assert these CLI flags either. A dropped --base would silently compare against the wrong ref. This is v2 finding T8.
- Suggestion: Add the expected params JSON to each row of the existing table and compare it with the captured request.
- Verifier: Mutation rerun in a throwaway worktree with `go test -overlay`: nine forwards blanked in cmd/aira/intel.go (inspect and diagnose include_slices; docs ids and query; impact base, checkers, selector; scout max_tokens; sync force). `go test ./cmd/aira -run 'Intel|ConfineWait' -count=1 -v` exit 0, 13 PASS, TestGoRustIntelLiveUnixSocketE2E SKIP. TestCLIIntelSubcommandsRoundTrip (cmd/aira/intel_test.go:83-156) checks only tool and worktree. Limits of the claim: other tests do assert inspect targets and op, embed scope/force/batch-size, metrics since-hours and (new in v3) diagnose job_name/exit_code/terminated_by; and the live test that CI runs (.github/workflows/ci.yml:101) would catch dropped MCP forwards of docs ids, impact selector and diagnose include_slices by their effect. No test catches a dropped CLI --base, --checkers, --query, --max-tokens or --force.

#### go-bridge/doctor-exit-zero-on-error

**`aira intel doctor` returns ok and exit 0 when its own checks report errors**

- Verdict: confirmed. Severity: low (reviewer: medium). Kind: false-pass. Observed by running.
- Where: cmd/aira/intel.go:893 (`renderIntelDoctorResponse`); rust/aira-intel/crates/intel-server/src/lib.rs:398 (`execute_doctor`)
- Evidence: In a scratch repo whose .aira/config has the typo {"intel":{"langages":["go"]}}, `aira intel doctor` printed ok=true, status=ok and exited 0. Its data held scope.config status 'error' (unknown field `langages`) and scope.index 'missing'. `aira intel docs --op map` in the same repo returned E_CONFIG_INVALID, exit 2. `aira intel status` also returned ok.

  This matters more in v3: Go no longer validates the intel block, and the comment in internal/app/intel_config.go names doctor/sync as the place where validation now lives. doctor does print the config as [error] in its check list. Only a caller that reads the exit code or `ok` alone is misled.
- Suggestion: Derive the doctor envelope from the checks: any check with status 'error' gives a non-zero exit. Leave not_configured, and possibly missing, as informational.
- Verifier: Reproduced: scratch repo with {"intel":{"langages":["go"]}}; `aira intel doctor` exit 0, ok=true, status ok, with check scope.config status 'error' (unknown field `langages`) and scope.index 'missing'; `aira intel docs --op map` in the same repo gave E_CONFIG_INVALID, exit 2. Code: execute_doctor (rust/aira-intel/crates/intel-server/src/lib.rs:398-428) always returns RpcResponse::ok; renderIntelDoctorResponse takes the exit from the envelope only. I set low: the failing check is printed as [error] in both text and JSON, and every real tool call on that repo fails loudly with exit 2. Only a caller that reads the exit code or `ok` alone is misled.

#### go-bridge/diagnose-outside-git-refused

**Diagnosing a log from outside a git repository still always fails, although the Go code says it works**

- Verdict: confirmed. Severity: low (reviewer: medium). Kind: false-fail. Observed by running.
- Where: cmd/aira/intel.go:668; cmd/aira/mcp_intel.go:458 (`allowOutsideGit=true`); cmd/aira/confine_wait.go:190 (`runConfineWaitDiagnose`); rust/aira-intel/crates/intel-proto/src/rpc.rs:91
- Evidence: All three callers fall back to an empty RepoScope, with the comment 'Log diagnosis can still work against a standalone log path outside git'. Rust's requires_repo_scope exempts only health, ping, metrics and doctor.

  Observed from \~/tmp/aira-intel-review/go-bridge, which is not a git repo, with relative and absolute log paths: E_NOT_PROJECT 'tool aira_diagnose requires non-empty repo_common_dir and worktree_dir', exit 2. This is v2 finding PROTO-9, second half, unchanged.
- For fairness: The daemon behaves as its spec says (docs/specs/aira-intel-protocol-v1.md:131-132). The fault is the Go comment and fallback branches that promise something else. `--scope-dir <any repo>` is a workaround.
- Suggestion: Either exempt AiraDiagnose from the scope requirement and return no source slices, or delete the three fallback branches and the comment.
- Verifier: Reproduced from a non-git directory with relative and absolute paths: E_NOT_PROJECT 'tool aira_diagnose requires non-empty repo_common_dir and worktree_dir', exit 2. Adding `--scope-dir <any repo>` made the same absolute path work, and an absolute path outside the repo works from a git cwd. The Rust side matches the spec (docs/specs/aira-intel-protocol-v1.md:131-132 lists only health/ping/metrics/doctor as scope-free; rpc.rs requires_repo_scope agrees). The defect is the three Go fallback branches and the comment at cmd/aira/intel.go:668 that promise something the protocol refuses. It is an explicit refusal with a one-flag workaround, so low.
- Same defect as `log-diagnose/diagnose-needs-callers-cwd-in-a-repo`.

#### go-bridge/wait-diagnose-error-loses-reason

**`confine --wait --diagnose` text output drops the code and message when the diagnosis itself errors**

- Verdict: confirmed. Severity: low. Kind: ops. Observed by running.
- Where: cmd/aira/confine_wait.go:250
- Evidence: formatConfineWaitDiagnosis prints code and message only for status unevaluated. For status=error it goes to the generic branch. A malformed daemon reply (E_INTEL_PROTOCOL 'returned invalid JSON') rendered as exactly 'confine: diagnose=error elapsed=0ms'. By reading, the common route is running the wait from a non-git directory, which gives E_NOT_PROJECT. JSON output keeps the reason.
- Suggestion: Print code and message whenever diag.OK is false, not only for unevaluated.
- Verifier: By reading cmd/aira/confine_wait.go formatConfineWaitDiagnosis: code and message are printed only when status is unevaluated; status=error with no structured data falls to `confine: diagnose=%s elapsed=%dms`. Not run. Text mode applies only when stdout is a terminal (cmd/aira/main.go:121), so agents reading JSON are unaffected.

#### go-bridge/sync-error-hidden-in-text

**A failed background sync is visible only in JSON; CLI text says index=ready and doctor's index checks omit it**

- Verdict: confirmed. Severity: low. Kind: ops. Observed by running.
- Where: cmd/aira/intel.go:120; rust/aira-intel/crates/intel-server/src/doctor.rs:365
- Evidence: v3 keeps the old index serving after a failed sync and records last_sync_error, which is a sound design. The text renderer prints only the index status. Fed index_state {status:ready, syncing:true, last_sync_error:'E: git cat-file failed'}, it printed 'intel: status=ok index=ready elapsed=0ms'. index_state_check in doctor formats root, status, overlay_files and base_sha only, so a registered project with a failing sync shows 'ready' there too (doctor part from reading). JSON and MCP responses carry the field.
- Suggestion: Append syncing and last_sync_error to the text header when set, and to the doctor check detail.
- Verifier: By reading: renderIntelResponse (cmd/aira/intel.go:108-125) prints only index=&lt;status>; IndexState.Syncing and LastSyncError (internal/intelclient/protocol.go:81-82) are never printed. doctor.rs index_state_check formats root, status, overlay_files and base_sha only, and grep finds no last_sync_error or syncing in doctor.rs. I did not feed the renderer a sample. Text mode is terminal-only; JSON carries the fields.

#### go-bridge/index-missing-on-unrelated-errors

**index_state still says 'missing' when nobody looked at the index**

- Verdict: confirmed. Severity: low. Kind: wrong-result. Observed by running.
- Where: internal/intelclient/client.go:451-558 (timeout, unavailable and closed replies); rust/aira-intel/crates/intel-server/src/backend.rs:677-697 (`BackendError::into_response`)
- Evidence: v3 fixed this for `status`, which now reads the real state. Other replies still invent it. In one worktree, a diagnose with a wrong path returned E_NOT_FOUND with index_state.status 'missing', and the next successful call reported 'ready', complete=true. A client timeout against the private daemon after a successful sync also reported 'missing'. The field reads as a measurement when nothing was measured.
- Suggestion: Omit index_state unless it was read. The Go field is already an optional pointer; the Rust field would need to become Option.
- Verifier: Observed on the shared daemon with --scope-dir \~/claude/aira: a diagnose that timed out and `aira intel metrics` both reported index_state.status 'missing', while `aira intel status` seconds later reported 'ready', complete=true, base 65d69b5f. On the private daemon a client timeout right after a sync that returned 'ready' also said 'missing'. Code: internal/intelclient/client.go:451-558 and validate_envelope/handle_ping in intel-server/src/lib.rs write IndexState::missing() without reading.

#### go-bridge/protocol-spec-drift

**The protocol spec no longer matches the code on config keys, unknown-field handling and the code catalogue**

- Verdict: confirmed. Severity: low. Kind: claim-not-supported. Observed by running.
- Where: docs/specs/aira-intel-protocol-v1.md:25, :89, :169; rust/aira-intel/crates/intel-proto/src/config.rs:322,326; internal/codes/codes.go:414-418
- Evidence: 1. v3 added intel.gpu.llm_model and intel.gpu.embed_model to the Rust config. Neither appears in the spec's field table, in docs/guide or in the skill text (grep finds only plan files and an eval script).
  - Line 25 says strict unknown-field rejection applies inside "intel". That is still true of the system as a whole, but core aira now accepts any object there and only aira-intel rejects, as the plan intended. The spec does not say who validates.
  - Section 3.4 says its table is aligned with internal/codes/codes.go, but U_INTEL_INDEX_BUILDING, U_INTEL_INDEX_MISSING, E_INTEL_INTERNAL and E_INTEL_PLUGIN_FAILED are not registered. codes.ExitForCode would return 1 for them. intelResponseExit compensates, so I found no wrong exit code on the intel command itself.
- Suggestion: Add the two keys, state that aira-intel is the sole validator, and register the four codes so the special cases in intelResponseExit can go.
- Verifier: All three points check out by reading. (1) llm_model and embed_model are in rust/aira-intel/crates/intel-proto/src/config.rs:322,326 but grep finds them nowhere in docs/specs, docs/guide or the skill text. (2) Spec line 25 still says strict rejection inside "intel"; core aira now only checks that it is an object (internal/app/intel_config.go). (3) internal/codes/codes.go:414-418 registers five INTEL codes; U_INTEL_INDEX_BUILDING, U_INTEL_INDEX_MISSING, E_INTEL_INTERNAL and E_INTEL_PLUGIN_FAILED are absent, and intelResponseExit (cmd/aira/intel.go:145-170) covers them by prefix and special case.

#### go-bridge/embed-max-chunks-not-on-go-cli

**The bounded embed pass exists on the wire but not on `aira intel embed`**

- Verdict: confirmed. Severity: low. Kind: gap. Observed by running.
- Where: cmd/aira/intel.go:817 (`runIntelEmbed`); internal/intelclient/protocol.go:159 (`EmbedParams.MaxChunks`)
- Evidence: `aira intel embed --max-chunks 5` returns E_ARGUMENT_INVALID 'unknown option --max-chunks'. `aira-intel embed` accepts it. No production Go code sets MaxChunks. The Go client waits at most 5 minutes for embed, while the v2 notes recorded embeds of 625 to 3,364 s, so on such a repo the Go command reports U_INTEL_TIMEOUT with no option to ask for a shorter pass.
- For fairness: The plan promised `--max-chunks` on `aira-intel embed`, and that exists and works. The Go flag was never claimed.
- Suggestion: Add the flag to runIntelEmbed, its help line and the skill text, or remove the field from the Go struct.
- Verifier: Reproduced: `aira intel embed --max-chunks 5` gives E_ARGUMENT_INVALID 'unknown option --max-chunks', exit 2. runIntelEmbed accepts only --force, --scope and --batch-size; EmbedParams.MaxChunks (internal/intelclient/protocol.go:159) is set nowhere in production Go. `aira-intel embed --max-chunks` exists per its help. The 625 to 3,364 s embed times are reported from the v2 notes (line 38), not re-measured.

### Evaluation

12 findings: 2 high, 7 medium, 3 low.

#### eval-validity/grep-baseline-merge-subjects

**The git-grep arm mishandles GitHub merge subjects, so the data do not show that the index beats grep**

- Verdict: confirmed. Severity: high. Kind: claim-not-supported. Observed by running.
- Where: docs/dev/aira-intel-eval-matrix.py:49-107 (STOP_WORDS), :235-256 (\_extract_grep_terms); rust/aira-intel/crates/intel-proto/src/ident.rs:12-24
- Evidence: The index arm drops 'merge', 'pull', 'request' and 'branch' as stop words, and splits branch slugs into words. The grep arm does neither. It sorts subject-line terms before body terms and keeps 5. For a GitHub merge commit the subject is boilerplate and the real PR title is the first body line, so the title is never searched. (The index arm is title-first too, and does not search the PR title either on these commits. Its advantage there is the stop words and the split branch slug.) Example, flavour #1508: the terms are ['fk5-physnet-mlcc-design','fastest-ee','request','roadmap','Merge']. This affects 39 of the 120 cases, including 28 of 30 in flavour.

  I re-ran the author's own run_grep_eval_for_repo on those 39 cases with one change: the first body line is used as the title. Eight control runs without the change (two per repo) reproduced the stored results exactly.

  Macro File R@5/@10/@20:
  - grep as published: 8.18 / 16.43 / 20.40
  - grep with the title: 17.70 / 22.68 / 27.53
  - v3-arm1b: 11.06 / 16.72 / 21.46

  flavour grep R@5 goes from 4.00 to 37.42. The paired bootstrap 95% interval for index minus corrected grep at R@5 is [-11.8, -1.4] percentage points, but that compares a cleaned question in one arm with an uncleaned one in the other. So 'v3 beats stateless git grep on File R@5 (+35%)' is not established.

  Caveat: the index arm might also improve with a cleaned question. I did not measure that. The safe conclusion is 'not shown better than grep', not 'grep wins'.
- Suggestion: Normalise the question once (PR title, no merge boilerplate), pass the same text to every arm, use the same stop-word list, and re-run both arms. Until then withdraw the 'beats grep' sentence from the results doc.
- Verifier: Checked in code and by running. docs/dev/aira-intel-eval-matrix.py:59-107 has no 'merge', 'pull' or 'request' in STOP_WORDS, and :235-256 ranks subject terms before body terms and keeps 5. I rebuilt the 120 cases from the four pinned SHAs (ids match the stored grep JSON 30/30 in every repo): 39 are 'Merge pull request' subjects (aira 5, fastest-ee 5, stoner 1, flavour 28), and flavour #1508 gives exactly ['fk5-physnet-mlcc-design','fastest-ee','request','roadmap','Merge']. I re-ran the author's run_grep_eval_for_repo on 8 cases (4 unchanged, 6 flavour + 2 aira with the first body line as title): all matched the stored results and the reviewer's fairgrep.json. Recomputed macro R@5/@10/@20 from that data: 8.18/16.43/20.40 published, 17.70/22.68/27.53 with the title, index 11.06/16.72/21.46. So the '+35% R@5 over grep' sentence is not supported. One thing the finding under-states in the author's favour: the index arm is also title-first (intel-proto rust/aira-intel/crates/intel-proto/src/ident.rs:158-170, intel-scout rust/aira-intel/crates/intel-scout/src/retrieval.rs:1100-1107), so on merge commits its 7 full-text terms also come from the merge subject and it does not search the PR title either. Its real edge on those 39 cases is the stop words plus splitting the branch slug into words. The 'corrected grep vs index' interval [-11.8, -1.4] therefore compares a cleaned question against an uncleaned one and must not be read as 'grep wins'; the reviewer's caveat says this, the title does not. The fix did not help every case (flavour 0f0181ad737b went from R@10 0.091 to 0).

#### eval-validity/ab-turns-are-authored-constants

**'Turns 26 -> 11' was not measured: both arms are fixed command lists, and turns = number of commands the author wrote**

- Verdict: confirmed. Severity: high. Kind: eval-validity. Observed by running.
- Where: docs/dev/aira-intel-ab-10tasks.py:93-122 (turns=len(cmds)), :245-505
- Evidence: No model runs in this benchmark. Arm A is a hand-written list of 2-3 shell commands per task. Arm B is a hand-written list of 1 command (2 for T07). turns = len(cmds), so the 57.7% reduction was fixed when the file was written.

  The lists also split work an agent would do in one call. T03 arm A is three separate `git grep` commands on three known files; one `git grep -nE ... -- f1 f2 f3` gives the same content in 2,269 bytes. The commands in T02-T06, T09 and T10 do not use each other's output, so each task could be one shell call, which would make arm A 16 turns rather than 26. (That is the reviewer's illustration of how an agent might batch commands, not a measurement.)

  The v3 plan (Phase 2 item 3) required a 'Real-Agent A/B ... on the same model, measuring turns, total input/output tokens, wall time, and correctness'. The doc and PR body call this a 'Real-Workflow A/B' and say it reduced 'agent command turns'. The note claiming 45-120 s and 450k-1.5M tokens saved per session is extrapolated from the same constant.
- Suggestion: Relabel it as a scripted output-size comparison and drop the turn figures and the session-savings note. Keep N3 open until a model runs the tasks with and without the tools.
- Verifier: Confirmed by reading docs/dev/aira-intel-ab-10tasks.py: execute_arm sets turns=len(cmds) (:110), both arms are literal command lists (:245-460), no model is invoked anywhere. The plan (docs/plans/2026-12-25-aira-intel-v3-hardening-and-honest-eval-plan.md:113-114) asks for a 'Real-Agent A/B ... on the same model, measuring turns, total input/output tokens, wall time, and correctness'; the results doc calls it 'Real-Workflow A/B' and says it 'reduced agent command turns by -57.7%', and the 45-120 s / 450k-1.5M token note is derived from the same constant. I ran the T03 claim: the three separate git greps total 2,269 bytes and the single three-path git grep is also 2,269 bytes. The '16 turns instead of 26' figure is the reviewer's judgement of what an agent would batch, not a measurement, and should be read as an illustration. High stands because a headline number and the N3 requirement rest on it.
- Same defect as `prior-sweep/ab-turns-are-scripted-argv-counts`.

#### eval-validity/keep-rule-met-by-construction

**The keep rule's turns branch is met by how the command lists are written, so a KEEP says nothing about cost**

- Verdict: confirmed. Severity: medium (reviewer: high). Kind: eval-validity. Observed by running.
- Where: docs/dev/aira-intel-ab-10tasks.py:5-17, :545-549
- Evidence: A family is kept if tokens OR turns fall by 15%. Arm B has 1 command (T07: 2) against 2-3 in arm A, so every task passes on turns whatever the tool prints. `impact` is KEPT with +138.2% tokens (2,515 -> 5,990). T03 costs +677.5%, T04 +282.4% and T07 +181.8%, and all count as wins.

  The plan's rule was per 'tool/op', with pruning of 'any tool/op that adds cost without lift'. The harness aggregates per family, which hides that `inspect outline`, preflight on a package and `docs search` each cost more tokens than the shell. 'ALL 4 DETERMINISTIC FAMILIES KEEP' therefore carries no information about impact, outline or docs search. The diagnose and docs map token reductions do rest on measured bytes.
- For fairness: The rule can still reject on a failed assertion, and the results document prints every token regression and lists three as follow-ups. This shares its root cause with the turns finding above.
- Suggestion: Judge per operation on tokens, with equal content in both arms. Allow the turn criterion only when turns come from a model run.
- Verifier: Code is as described (:545-549: keep = b_pass and (tok_red >= 0.15 or turn_red >= 0.15)); arm B has 1 command (2 for T07) against 2-3, so the turn leg is always met and impact is KEPT at +138.2% tokens. The plan's rule is per 'tool/op' (plan :115) and the harness aggregates per family. Lowered from high for three reasons. (1) It is the same root cause as ab-turns-are-authored-constants, so two highs count one defect twice. (2) The rule can still reject on the assertion leg, so 'cannot reject any family' is too absolute (the assertions are weak, which is the next finding). (3) The author did not hide the cost: the results doc prints '+138.2%', '+677.5%', '+282.4%', '+181.8%' in the tables, says impact 'clears -60.0% turn gate', and lists three compactness follow-ups in section 3.4. The 'tokens OR turns' wording comes from the plan itself and would be meaningful with measured turns. What remains wrong is the sentence 'ALL 4 DETERMINISTIC FAMILIES KEEP' as a gate result.

#### eval-validity/ab-assertions-accept-errors-and-echo

**The '10/10 factual assertions' pass on an all-E_NOT_FOUND answer, and T02 passes with zero callers returned**

- Verdict: confirmed. Severity: medium (reviewer: high). Kind: test-porous. Observed by running.
- Where: docs/dev/aira-intel-ab-10tasks.py:98 (`_rc` ignored), :277-281 (T02), :311-315 (T03)
- Evidence: Exit codes are discarded and assertions are substring checks on output that echoes the request.

  T03: I ran the arm B command against the wrong repository. All three targets came back `"code":"E_NOT_FOUND"` in a 786-byte answer, and all three T03 assertions are true on that text.

  T02 is titled 'method slice + callers'. The arm B command returns `callers` = {caller_note: '254 of 254 caller(s) matched by trailing identifier name...', unresolved_name_matches: 254} and not one call site: there is no `"line"` field in the output. Arm A returned every matching line. The assertion `has_caller_note_or_hits` only checks for 'evaluateAdmitQueue' and 'admit', which the target name and path satisfy. T02's -73.0% is therefore the saving from omitting the requested callers. At --budget 4000 the same query returns 58 call sites.

  T01 is similar but milder: arm B returned 43 call sites with truncated=true, while the doc counts 221 callers and arm A listed them all.
- Suggestion: Require rc 0 and ok/no per-item error, and assert on facts absent from the request, such as a specific caller file:line and a minimum count. Record `truncated` and mark a truncated answer as not equal in completeness.
- Verifier: Ran both probes with the installed aira-intel. T03 against the aira repo: rc=0, 787 bytes, all three items 'code':'E_NOT_FOUND', and all three T03 assertions are true on that text. T02 at --budget 1200: callers = {caller_note, unresolved_name_matches: 254}, zero '"line"' fields, truncated=true; all three T02 assertions pass. At --budget 4000 the same query returns 58 call sites (2 same_pkg + 56 test). T01 returns 43 cross_tree call sites with truncated=true. \_rc is discarded at :105. Lowered from high: the E_NOT_FOUND case is a latent weakness of the checker and did not happen in the published run (real outlines were returned), and the answers do carry truncated=true. The part with real effect is T02: its saving (5,899 -> 1,594 tokens, 4,305 tokens) is about a third of the whole 12,576-token saving and comes from an answer that omits the callers the task asks for.

#### eval-validity/token-saving-fragile

**The -41% token total is fragile: it depends on how one shell arm was written and on one incomplete answer, and through the `aira intel` CLI it is about -18%**

- Verdict: confirmed. Severity: medium. Kind: claim-not-supported. Observed by running.
- Where: docs/dev/aira-intel-ab-10tasks.py:255-460 (arm B calls aira-intel directly); docs/dev/2026-12-25-aira-intel-eval-results.md:111
- Evidence: Seven of the ten tasks save tokens; the median saving per task is 47%. The total is less solid than that. From ab-10tasks.json: without its three largest winners (T01, T02, T10), arm A is 10,606 tokens and arm B is 14,100 (+33%). Dropping only winners is a selection, so this shows sensitivity, not that the saving is absent.

  T01 arm A is an unscoped `git grep -n ExitForCode` over every file in the repo, including docs and tickets (53,567 bytes today, 31,664 with `-- '*.go'`). T10 arm A tails 60 lines of stderr before reading a 2.5 KB record.json that already contains `"terminated_by": "oom"`.

  Arm B calls `aira-intel ... --socket`, which prints compact JSON. Agents are told to use the MCP tools or `aira intel`. The MCP tools print compact JSON as well (cmd/aira/mcp_intel.go:246); `aira intel` prints indented JSON. I ran the same 11 arm B queries through both today: raw 72,050 bytes, `aira intel` 100,030 bytes (T01 8,012 vs 12,263; T03 17,662 vs 27,369; T06 2,591 vs 4,629). That is about 25,007 tokens against arm A's 30,582, a reduction of about 18%.
- Suggestion: Measure the interface agents use, scope arm A's greps as a competent user would, and report the per-task median and spread next to the total. Printing compact JSON from `aira intel` when stdout is not a terminal would also recover much of the difference.
- Verifier: Arithmetic confirmed from \~/tmp/aira-eval-v3/ab-10tasks.json: without T01, T02, T10 arm A is 10,606 tokens and arm B 14,100 (+32.9%). I re-ran the 11 arm B queries through both faces: raw aira-intel 72,069 bytes, `aira intel` 100,055 bytes (cmd/aira/intel.go:99 and :137 use MarshalIndent), i.e. about 25,014 tokens against 30,582, -18%. Two parts are worded more strongly than the data. (1) 'Comes from three tasks' is a selection: 7 of 10 tasks save tokens (median per-task reduction 47%), and T06 saves 4,102 tokens, as much as T10. Removing the three largest winners and keeping the three losers will turn any total negative. The fair statement is that the total is fragile: it depends on T01's unscoped grep (58.6 KB vs 35.3 KB with '\*.go' at origin/master) and on T02's incomplete answer. (2) 'A binary agents are not told to call': CLAUDE.md names the MCP tools first, and the MCP face encodes with json.Marshal, compact like the raw binary (cmd/aira/mcp_intel.go:246). So -18% applies to the `aira intel` CLI face only. The MCP face does put the same JSON in both structuredContent and content.text; whether a client shows both to the model I did not check. The T10 remark (tail of stderr before record.json) is the reviewer's opinion of what a shell user would do; not checked.

#### eval-validity/leak-doc-body-stopword

**Post-parent document text still reaches retrieval when the question contains any common word**

- Verdict: confirmed. Severity: medium. Kind: eval-validity. Observed by running.
- Where: rust/aira-intel/crates/intel-scout/src/eval.rs:566 (`doc_section_matches_query_at_parent`) and :990 (`split_eval_query_tokens`)
- Evidence: For a section changed after the parent, the guard accepts the HEAD full-text hit if ANY query token of 3+ letters appears in the parent slice or path. The tokeniser has no stop-word list, while the search that produced the hit does. So 'the' in the question plus 'the' in the old text admits a section that matched only on text the PR wrote.

  Probe (a new test file in a throwaway worktree, using the public run_pr_eval): the parent GUIDE.md says 'Read the introduction first.' and the PR adds 'ZebraQuantumPayload is retried twice.' Title 'ZebraQuantumPayload retried': GUIDE.md correctly excluded, R@5=0. Title 'document the ZebraQuantumPayload': GUIDE.md retrieved, R@5=1. A real index built at the parent returns 0 hits for that query.

  112 of the 120 questions contain a common word such as 'the', 'and', 'for', 'from' or 'merge'. Ranking also still uses HEAD text. Doc embeddings are computed from HEAD text and kept if the heading existed at the parent (scrub_retrieval_bundle, rust/aira-intel/crates/intel-scout/src/eval.rs:677), so Arm 2 is favoured too (from reading). The bias favours the index arms, since the grep arm reads the parent tree directly. I did not measure how much it adds to the published recall.
- Suggestion: Build the index at parent_sha for each case instead of projecting HEAD back; that removes most of PreCommitEvalStore. If the projection stays, filter with the same stop words and require the tokens the search matched on.
- Verifier: Confirmed in code and by my own probe. eval.rs doc_section_matches_query_at_parent ends in tokens.iter().any(|tok| slice_lower.contains(tok) || path_lower.contains(tok)); split_eval_query_tokens (:990) keeps every token of 3+ letters with no stop list, and the match is a substring test, so 'the' also matches inside 'other'. My probe (new tests/zz_verify_leak.rs in a throwaway worktree, public run_pr_eval, parent GUIDE.md 'Read the introduction first.', PR adds 'ZebraQuantumPayload is retried twice.'): title 'ZebraQuantumPayload retried' -> GUIDE.md excluded; 'document ZebraQuantumPayload' -> excluded; 'document the ZebraQuantumPayload' -> GUIDE.md retrieved, R@5=1. The same five questions through the same pipeline on an index built at the parent return GUIDE.md for none. 112 of 120 questions contain a common word (my count from the rebuilt cases). Because the eval question is the whole subject plus body, the guard is close to a no-op for any changed section whose heading existed before. The doc-vector point (scrub_retrieval_bundle keeps a 'doc:' candidate when the heading exists at the parent, with no text check) is right from reading; not run. Size of the effect on the published recall is unmeasured, as the finding says; it favours the index arms. Medium is fair. The author's guard is correct for the cases its own test covers (new section, new heading).

#### eval-validity/differences-within-noise

**The recall differences are reported as wins or gate results without uncertainty, and most are within case-to-case noise**

- Verdict: confirmed. Severity: medium. Kind: claim-not-supported. Observed by running.
- Where: docs/dev/2026-12-25-aira-intel-eval-results.md:11, :53 and :76
- Evidence: I computed a paired bootstrap over cases, macro-averaged over repos, from the author's stored per-case JSON.

  Published grep vs arm1b, before the baseline fix:
  - R@5 +2.9 points, 95% interval [-1.4, +7.5]; 32 cases better, 36 worse, 52 tied
  - R@10 +0.3, [-4.4, +5.1]
  - R@20 +1.1, [-3.3, +5.5]

  The index arm has a lower R@10 than grep on 2 of 4 repos (stoner 6.56 vs 16.22, flavour 20.03 vs 22.80).

  Arm 2 vs arm1b on 90 cases: R@10 +1.6 points, [-0.05, +3.5]; 74 of 90 cases tied, 10 better, 6 worse. A relative +9.7% cannot be told apart from the +10% gate.

  Keeping embeddings off is still a sensible default given the cost and the regressions, but this sample does not establish 'FAILS' against 10%.
- Suggestion: Print wins/losses/ties and an interval next to each macro figure, and word the conclusions as 'no measurable difference' where the interval includes zero.
- Verifier: Recomputed a paired bootstrap (20,000 resamples, macro over repos) from the stored per-case JSON. grep -> arm1b: R@5 +2.89 points, 95% interval [-1.5, +7.6], 32 better / 36 worse / 52 tied; R@10 +0.29 [-4.4, +5.1]; R@20 +1.06 [-3.3, +5.5]. arm1b -> arm2 on 90 cases: R@10 +1.58 points [-0.06, +3.5], 10 better / 6 worse / 74 tied. These match the reviewer's figures to within resampling noise. The doc bolds '+35.2%' and states 'FAILS the >= +10% gate' at +9.7% with no interval. In the author's favour, and worth saying: the doc does publish the per-repo losses (stoner 6.56% vs 16.22%, flavour R@10 below grep) and has a paragraph explaining why grep won there, and the decision taken (embeddings stay off) is the conservative one.

#### eval-validity/stutter-gate-failure-omitted

**The GPU stutter probe failed its gate, but the doc reports only the passing median under a 'Stutter-Free' heading**

- Verdict: confirmed. Severity: medium. Kind: claim-not-supported. Observed by running.
- Where: docs/dev/2026-12-25-aira-intel-eval-results.md:89-94 (section 2.4); docs/dev/aira-intel-eval-matrix.py:52 (`MAX_FAST_INSPECT_DAEMON_P95_MS = 100`)
- Evidence: The stored \~/tmp/aira-eval-v3/arm2/stutter_probe.json says inspect_p50_ms 51.0, inspect_p95_ms 162.0, latency_budget_ms 100, "passed": false. The harness's own report says 'stutter=FAIL (... inspect p95=162.0ms)' and also lists max p95 2815 ms against the 300 ms gate.

  The committed doc says 'Win10 + WSL2 RTX 5080 Stutter-Free Sidecar Findings' and 'kept concurrent warm-daemon aira_inspect RPC p50 at 51.0 ms (0 errors)'. It gives neither the p95, nor the failed verdict, nor the 300 ms gate miss. The probe also times only 10 inspect calls and does not observe the desktop. The omission does not change the decision, since both failures point the same way.
- Suggestion: Add the p95 of 162 ms and the FAIL verdict to section 2.4, and rename the heading.
- Verifier: \~/tmp/aira-eval-v3/arm2/stutter_probe.json reads inspect_p50_ms 51.0, inspect_p95_ms 162.0, latency_budget_ms 100, passed false. The harness's own report (grep-vs-arm1b-vs-arm2.md line 43) says 'HOLD/FAIL ... max p95=2815ms (&lt;300ms), stutter=FAIL (mode=daemon_socket, inspect p95=162.0ms ...)'. The committed doc section 2.4 is headed 'Stutter-Free Sidecar Findings' and gives only the 51.0 ms p50. The probe loop is 10 timed inspect calls (docs/dev/aira-intel-eval-matrix.py:656), so the p95 is in effect the slowest one or two calls: one slow call makes the FAIL, and equally the p50 is not evidence of 'stutter-free'. The 2,815 ms p95 does appear in the section 2.3 table, without the 300 ms gate. The decision is unchanged. Medium is defensible because desktop stutter is the owner's stated concern (plan :17 and :112) and the heading asserts the opposite of the recorded probe result.

#### eval-validity/matrix-not-reproducible

**No committed command regenerates the 120-case table: the harness evaluates whatever HEAD is, and the pinning step is not in the repository**

- Verdict: confirmed. Severity: medium. Kind: eval-validity. Observed by running.
- Where: docs/dev/aira-intel-eval-matrix.py:259-275 (`git log HEAD`), :823-828 (no `--base` passed), :1294-1326 (options)
- Evidence: \_collect_git_pr_cases uses `git log HEAD` and cmd_run calls `aira-intel eval --repo R --limit N` without --base. There is no option for a commit or a case list. Running the documented harness today evaluates different commits.

  cmd_run always writes manifest.json, but none of the three v3 result directories has one, so the published numbers were not produced by `run` as committed. The stored files show different index bases: fastest-ee is 4d8c407ad4 for grep and 4edc692774 for arm1b (with 354 overlay files), and neither is the 380bd1c913 in the doc. The harness's own comparison prints +7.0% for Arm 2 (3 repos against 4). The doc's +9.7% matched figure is correct arithmetic, but was worked out outside the committed script.

  I could rebuild the case set only by substituting the doc's four SHAs for HEAD myself. It then matched 30/30 in every repo. The per-case results are uncommitted, in \~/tmp.
- Suggestion: Add a --base name=sha option or a committed case-list JSON, make the comparison use matched repos, and commit the per-case results (about 0.5 MB).
- Verifier: Confirmed. \_collect_git_pr_cases uses 'git log HEAD' (:263-275); cmd_run calls 'aira-intel eval --repo R --limit N' with no --base (:835), although the binary accepts --base (its help text lists it); the parser has no base or case-list option (:1294-1326). None of grep/, arm1b/, arm2/ contains manifest.json, which cmd_run always writes (:870). The stored aira grep result records base_sha 00cab6859a while its first case is f746b1fa, 10 first-parent commits earlier, so the committed script as written could not have produced that file. Stored index bases: fastest-ee 4d8c407ad4 (grep) and 4edc692774 with 354 overlay files (arm1b); the doc says 380bd1c913. The harness's compare output prints +7.0% for Arm 2; the doc's +9.7% on the three matched repos is correct arithmetic (16.31 -> 17.89). Per-case results exist only in \~/tmp.

#### eval-validity/leak-symbol-mention-counts-as-definition

**A symbol the PR defines is treated as pre-existing if its name was merely mentioned in that file before**

- Verdict: confirmed. Severity: low (reviewer: medium). Kind: eval-validity. Observed by running.
- Where: rust/aira-intel/crates/intel-scout/src/eval.rs:511 (`project_symbol_to_parent`), :1081 (`locate_symbol_line_in_text`) and :1125 (`best_def.or(best_any)`)
- Evidence: locate_symbol_line_in_text prefers a definition line but falls back to any line containing the identifier, so a call or comment at the parent makes the PR's new definition look old.

  Probe: the parent pkg/client.go contains only `return util.CanonicalizePath()`. The PR adds `func CanonicalizePath()` to that file. With the title 'CanonicalizePath', the eval returns pkg/client.go with R@5=1. An index built at the parent finds no symbol of that name. Moving or extracting a helper into a file that used it is an ordinary PR shape. The existing leak test uses a name wholly absent from the parent file, so it cannot catch this.
- Suggestion: Drop the best_any fallback, or index at parent_sha as in the previous finding. Add this case as a regression test.
- Verifier: Confirmed in code (eval.rs locate_symbol_line_in_text ends best_def.or(best_any); project_symbol_to_parent keeps the symbol when that returns a line) and by my probe: parent pkg/client.go has only 'return util.CanonicalizePath()', the PR adds 'func CanonicalizePath()' there; title 'CanonicalizePath' -> pkg/client.go retrieved, R@5=1. Control in the same run: a new function in a file that never mentioned its name ('FreshlyMintedHelper') is correctly excluded, and a parent-built index returns pkg/client.go for neither. Lowered to low: it needs a specific change shape (the new name already appears in that file) plus a question that names it, the file is one a text search at the parent also finds, and no effect on the published numbers was measured. It is still a real hole in a test the doc calls leak-free, and the suggested regression test is reasonable.

#### eval-validity/cases-not-prs

**The '120 PRs' are the latest 30 first-parent commits per repo, and nearly half of aira's cases are the commits that built this tool**

- Verdict: confirmed. Severity: low. Kind: eval-validity. Observed by running.
- Where: docs/dev/aira-intel-eval-matrix.py:259-275; rust/aira-intel/crates/intel-server/src/backend.rs:2129-2209
- Evidence: Cases are `git log --first-parent -n 30`, not PR records. Only 5 of aira's 30 are pull-request merges, and 14 of 30 change aira-intel or intelclient files. Aira is the repo with the best index result (2.18x).

  The ground truth also includes files the change created. On average only 49% of an aira case's files existed at the parent (74-76% in the other repos), and 11 of 120 cases have no reachable file at all, so they score 0 in every arm. A few cases are bulk changes (7,747, 1,931 and 1,229 files) where R@20 is close to 0 for any method. This applies equally to all arms, but it lowers every absolute figure, and the doc does not mention it.
- Suggestion: Call them commits, score only files that existed at the parent, exclude bulk changes by a stated rule, and report the aira result with and without the self-referential cases.
- Verifier: Recounted from the rebuilt cases: aira has 5 'Merge pull request' subjects of 30; 14 of 30 aira cases touch aira-intel or intelclient paths; mean share of ground-truth files present at the parent is 0.49 (aira), 0.74, 0.76, 0.75; 11 of 120 cases have no file present at the parent (aira 7, fastest-ee 2, flavour 2); bulk cases have 7,747, 1,931 and 1,229 files. All as stated. The doc header does say 'PRs/commits' once, and the effect is the same for every arm, so low is right.

#### eval-validity/ledger-recall-tautological

**'True Ledger R' counts an ID as found because its file exists, not because it was retrieved**

- Verdict: confirmed. Severity: low. Kind: test-porous. From reading.
- Where: docs/dev/aira-intel-eval-matrix.py:454-463; rust/aira-intel/crates/intel-scout/src/retrieval.rs:446 (`extract_ledger_ids(question)`)
- Evidence: The ground-truth IDs are parsed from the question text. The grep arm then counts an ID as found if any tracked path ends in '/&lt;ID>.md', even when that file is not in the ranked list. The index arm looks up each ID in the question directly. Both therefore measure whether the ID has an entry, which is why aira (75.00%) and fastest-ee (91.90%) are identical across arms. The 73.54% vs 55.63% macro difference is only stoner's missing ledger configuration.
- Suggestion: Drop the column, or count only IDs that are not in the question.
- Verifier: The reviewer marked this as not observed; I checked it. docs/dev/aira-intel-eval-matrix.py:454-463: an ID parsed from the question counts as found if any path tracked at the parent ends in '/&lt;ID>.md', with no reference to the ranked list (the comment above it says 'and was retrieved', the code does not require it). Index arm: retrieval.rs section 3b looks up each ID parsed from the question, and eval.rs scores those against IDs parsed from the same text. In the stored results the per-case ledger recall is identical between grep and arm1b for all 12 aira cases and all 21 fastest-ee cases; only stoner differs (2 of 9 identical), which the doc itself attributes to stoner's ledger configuration.

### CI, installation and operations

7 findings: 1 medium, 6 low.

#### ci-install-ops/checker-timeout-includes-confine-queue

**diff_diagnostics checkers now wait in the aira confine queue inside their fixed 15 s limit, so on a busy box even an instant checker times out**

- Verdict: confirmed. Severity: medium. Kind: false-fail. Observed by running.
- Where: rust/aira-intel/crates/intel-tools/src/util.rs:940-950 and 1044-1057; rust/aira-intel/crates/intel-tools/src/impact.rs:35, 1190-1207
- Evidence: v3 wraps each checker as `aira confine --name intel-chk-... --memory-reserve 1024M -- <argv>`. DEFAULT_CHECKER_TIMEOUT_MS=15000 counts from the spawn of the wrapper, so admission wait is charged to the checker. The confine wait itself is unbounded by design. Demonstration with the installed binary: scratch repo with checker `sh -c "echo '[]'"` and one dirty .py file, `aira-intel impact --op diff_diagnostics --base main --checkers fast --direct`. 5 of 5 runs returned U_INTEL_TIMEOUT `checker `fast` timed out after 15000 ms`, wall 15.1 s each. Control in the same repo with AIRA_INTEL_NO_CONFINE=1: status ok, 0.17 s. The same command run directly under `aira confine --memory-reserve 1024M` was admitted and finished after 132 s and 400 s, with about 60 jobs queued. The result is honest (unevaluated, exit 3), but the operation cannot work while the queue is longer than 15 s, and the message blames the checker instead of saying it never started. Limits of the test: run with --direct rather than through the service (same function), and at a time when the box was unusually busy.
- For fairness: Wrapping the checkers in `aira confine` is what the earlier review recommended (ARCH-7, OPS-4). The wait inside the 15 s limit is a side effect of that fix.
- Suggestion: Start the 15 s clock when the job is admitted, or give the wait its own limit and report `checker not started: queued for admission`. Alternatively return the command to run, as preflight does for tests.
- Verifier: Reproduced with the installed aira-intel at 65d69b5f. Scratch repo with checker `sh -c "echo []"` and one dirty .py: `aira-intel impact --op diff_diagnostics --base main --checkers fast --direct` returned U_INTEL_TIMEOUT `checker fast timed out after 15000 ms`, rc 3, wall 15.06 s. Same command with AIRA_INTEL_NO_CONFINE=1: status ok, 0.09 s. The box had 18 jobs queued and 32 of 32 CPU slots booked. Code agrees: rust/aira-intel/crates/intel-tools/src/impact.rs:1201-1207 passes DEFAULT_CHECKER_TIMEOUT_MS to run_command_with_timeout_and_confine, whose clock starts at the spawn of the `aira confine` wrapper (rust/aira-intel/crates/intel-tools/src/util.rs:983, 1041-1057). The service path wraps too: the unit sets PATH with BINDIR and no AIRA_CONFINE_SCOPE_ID. No queued intel-chk job was left behind after the timeout. Two points for the author: the Go client's DefaultTimeout is also 15 s (internal/intelclient/client.go:26), so moving the checker clock alone will not fix the normal `aira intel impact` path; and the result stays honest (unevaluated, exit 3). Evidence files: \~/tmp/aira-intel-review/verify-ci/probe.log, probe-confine.json, probe-noconfine.json.

#### ci-install-ops/stale-binary-check-counts-test-sources

**The new stale-binary check fails `make test` / `make ci` after a change to a Rust test file, when the checkout holds a built binary**

- Verdict: confirmed. Severity: low (reviewer: medium). Kind: false-fail. Observed by running.
- Where: cmd/aira/intel_e2e_test.go:71-74 and 78-114 (newestRustSourceModTime)
- Evidence: newestRustSourceModTime walks every .rs, Cargo.toml and Cargo.lock under rust/aira-intel, including crates/\*/tests/\*.rs, which are not inputs to the aira-intel binary. The test is in ./cmd/aira, so plain `make test` runs it whenever target/release or target/debug holds a binary (every checkout where `make install` was run). Observed: with a fresh binary in target/release the E2E test passes; after `touch crates/intel-store/tests/store_tests.rs` it fails with `local aira-intel binary ... is older than Rust source .../store_tests.rs; rebuild aira-intel or remove stale target binary`. Observed on a minimal cargo 1.95 crate: after touching tests/t.rs, `cargo build --release --bin tiny` prints Finished and leaves the binary's mtime unchanged, so for a test-only change the rebuild half of the advice does not help; the other half of the message, removing the stale binary, does. A `git pull` or branch switch that rewrites a Rust test file therefore fails a pure-Go gate, although Makefile:166-167 says pure-Go targets stay Rust-independent. CI is not affected, because it builds after checkout.
- Suggestion: Skip `tests/` directories in the walk. When AIRA_INTEL_BIN is unset, make a stale local binary a skip with the reason, and keep the hard failure for the explicit AIRA_INTEL_BIN path that CI uses.
- Verifier: Code confirmed: newestRustSourceModTime (cmd/aira/intel_e2e_test.go:78-114) skips only `target` and dot-directories, so crates/\*/tests/\*.rs count (six crates have a tests/ directory). resolveAiraIntelBinary returns a hard error for an ambient target/ binary older than any of them (lines 71-74). I did not rerun it; the reviewer's log \~/tmp/aira-intel-review/ci-install-ops/stale.log shows the E2E test passing, then failing after `touch crates/intel-store/tests/store_tests.rs`, and the cargo probe where the binary mtime stays unchanged after touching tests/t.rs. Lowered to low: the error message itself says `rebuild aira-intel or remove stale target binary`, so the remedy that works is offered; it needs a checkout that holds a built binary plus a Rust test-only change; CI is unaffected. The main checkout is currently fine (binary 18:09:02, newest source 18:07:48).

#### ci-install-ops/ollama-unit-has-no-memory-or-cpu-cap

**install-ollama-service ships without the memory and CPU caps that the v3 plan mentions**

- Verdict: confirmed. Severity: low (reviewer: medium). Kind: gap. From reading.
- Where: Makefile:228-271
- Evidence: Plan section 2 lists the `uncapped aira-ollama.service (no MemoryMax, no CPUQuota, ...)` among the causes of the desktop freeze, and Phase 2 step 2 describes the hardened unit as `MemoryMax=3G, CPUQuota=200%`. (The plan's own 'Required Hardening' list has only environment settings, and all of those landed.) The landed unit has Nice, CPUWeight, IOWeight and the GPU variables but no MemoryMax, MemoryHigh, CPUQuota or Slice, and it is not started through aira confine. The comment above the target says `zero-stutter guardrails`. The v2 review recorded a 12.4 GB host-memory cgroup peak for the uncapped unit; I did not re-measure it. The target is opt-in, which limits the reach.
- Suggestion: Add the planned MemoryMax and CPUQuota lines, or state in the plan and results document that they were dropped and why.
- Verifier: Makefile:229-271 has Nice, CPUWeight, IOWeight and the environment lines, and no MemoryMax, MemoryHigh, CPUQuota or Slice. The live unit on this box matches: `systemctl --user show aira-ollama.service` gives MemoryMax=infinity, MemoryHigh=infinity, CPUQuotaPerSecUSec=infinity, Slice=app.slice. Plan line 41 lists the missing caps among the freeze causes and line 110 describes the hardened unit as `MemoryMax=3G, CPUQuota=200%`. Lowered to low: the plan's own `Required Hardening` list (section 2, lines 44-49) contains only environment settings, and every one of those landed; the caps appear only in the cause list and the eval re-run description. The target is opt-in. No memory figure was re-measured for v3 by the reviewer or by me.
- Same defect as `prior-sweep/ollama-unit-caps-not-present`.

#### ci-install-ops/ollama-service-not-restarted-on-upgrade

**Re-running install-ollama-service writes the new guardrails but leaves an already running Ollama on its old environment**

- Verdict: confirmed. Severity: low (reviewer: medium). Kind: ops. From reading.
- Where: Makefile:270-271 (compare 225-226)
- Evidence: The target ends with `daemon-reload` and `systemctl --user enable --now aira-ollama.service`. Starting an already active unit does nothing, and environment changes reach a process only when it is started again. A machine that already runs the older unit (the v2 notes recorded one running with OLLAMA_MAX_LOADED_MODELS=2) gets the new file, exit 0, and a process that still has the old limits until the next restart. The sibling install-intel-service target does run an explicit `restart` after `enable --now`. From reading only; I did not run the target or touch the service.
- Suggestion: Add `systemctl --user restart aira-ollama.service` after the enable line, as install-intel-service does.
- Verifier: By reading only. Makefile:270-271 ends with `daemon-reload` and `enable --now`; starting an already active unit is a no-op in systemd, so a running Ollama keeps its old environment. install-intel-service (Makefile:224-226) does add an explicit `restart`. Not run by me or the reviewer. Whether the Ollama running on this box (active since 2026-12-25 02:24) has the new environment was not established. Lowered to low: opt-in target, affects only a machine already running the older unit, and it ends at the next restart.

#### ci-install-ops/gpu-config-values-without-effect

**`intel.gpu.vram_budget` is accepted but never used, and `scout_timeout_ms` and `max_slots` have no effect above the server's fixed limits**

- Verdict: confirmed. Severity: low. Kind: claim-not-supported. Observed by running.
- Where: rust/aira-intel/crates/intel-server/src/lib.rs:86, 268; rust/aira-intel/src/main.rs:378-391, 1235; rust/aira-intel/crates/intel-proto/src/config.rs:62-157, 413; docs/specs/aira-intel-protocol-v1.md:86-88
- Evidence: Scratch daemon and repo with `"vram_budget":"banana","max_slots":5,"scout_timeout_ms":20000` and a fake loopback LLM that answers after 12 s. (1) scout_timeout_ms: `aira-intel scout` returned `U_INTEL_TIMEOUT: aira_scout exceeded timeout of 9000 ms` at elapsed_ms 9002, because the server pool uses the constant ServerConfig.scout_timeout_ms and `serve` never sets it, so values above 9000 cannot take effect. (2) max_slots: health still reports gpu_slots_total 2, since the scout pool size comes only from `serve --gpu-slots`. (3) vram_budget: doctor reports `scope.config: ok, valid`; validate() never looks at it, effective_vram_budget() is called only from contract_tests.rs, and gpu-cmd uses the constant or --vram. The spec says vram_budget is `passed to aira confine --vram`. Low because the GPU path is off by default.
- Suggestion: Delete vram_budget. For the other two, either let the scout engine own the limit or document the ceiling (9000 ms, and the worker-pool size) and reject larger values. max_slots is not dead and should stay: it sizes the slot pool the scout engine uses.
- Verifier: By reading; I did not rerun the scratch daemon. (1) scout_timeout_ms: the server bounds scout with ServerConfig.scout_timeout_ms (rust/aira-intel/crates/intel-server/src/lib.rs:268), set to the 9000 constant at rust/aira-intel/crates/intel-server/src/lib.rs:86, and `serve` sets only fast_workers and gpu_slots (rust/aira-intel/src/main.rs:389-391). Values below 9000 work through the engine deadline (rust/aira-intel/crates/intel-scout/src/scout.rs:212); values above are cut at 9000. (3) vram_budget: effective_vram_budget() is called only from rust/aira-intel/crates/intel-proto/tests/contract_tests.rs:106; gpu-cmd uses --vram or the constant (rust/aira-intel/src/main.rs:1231-1235); validate() never reads it. This part repeats v2 OPS-5. (2) max_slots is NOT dead: it sizes the GpuSlotPool the scout engine acquires from (rust/aira-intel/crates/intel-server/src/backend.rs:1958-1963, rust/aira-intel/crates/intel-scout/src/scout.rs:248), so max_slots 1 limits LLM calls to one. Only values above the server's worker pool (default 2, `serve --gpu-slots`) have no effect, and health reports the worker pool, not this setting. The suggestion to delete max_slots is wrong.

#### ci-install-ops/doctor-omits-problems

**doctor leaves out missing registered projects and calls the GPU URLs `not configured` when it could not read the config**

- Verdict: confirmed. Severity: low. Kind: ops. Observed by running.
- Where: rust/aira-intel/crates/intel-server/src/doctor.rs:327-339 (missing roots skipped), :230-232 and :252-258 (GPU lines), :365-388 (`index_state_check`)
- Evidence: Observed with an isolated registry of two projects, one with a deleted root: doctor prints `registry ok (2 registered project(s))` and one `project:` line; the missing one is skipped by `if !root_path.is_dir() { continue; }` with no check entry. Observed with a mistyped key in `intel.gpu` while llm_url was set in the file: scope.config is `error` (correct, though worded `invalid JSON` for valid JSON with an unknown field), and gpu.llm_url is `not_configured / not configured`, which is untrue. From reading: index_state_check prints status, overlay and base_sha but not the new `last_sync_error` or `syncing`, so a registered project whose last sync failed shows plain `ready`.
- Suggestion: Emit a `missing` check for absent roots, report the GPU checks as `unevaluated` when the config failed to load, and append last_sync_error to the detail when it is set.
- Verifier: By reading doctor.rs; not rerun. (a) Lines 326-339: the registry line counts all roots, then `if !root_path.is_dir() { continue; }` drops a missing root with no check entry. (b) check_worktree_config returns (error, None) on any load failure, so run_doctor passes None to probe_gpu_url, which prints `not configured` (lines 252-257); an unknown field is reported as `invalid JSON in ...` (line 205). The same output does carry scope.config = error, so doctor is not green in that case. (c) index_state_check (lines 366-381) prints status, overlay_files and base_sha only; IndexState has `syncing` and `last_sync_error` (rust/aira-intel/crates/intel-proto/src/rpc.rs:172, 176) and neither is shown.

#### ci-install-ops/ci-e2e-run-filter-can-match-nothing

**Hardening suggestion: the CI Go-to-Rust step would pass with zero tests if the test were renamed**

- Verdict: confirmed. Severity: low. Kind: test-porous. Observed by running.
- Where: .github/workflows/ci.yml:101
- Evidence: The step is `go test -v ./cmd/aira -run TestGoRustIntelLiveUnixSocketE2E`. Observed: `go test ./cmd/aira -count=1 -run TestGoRustIntelLiveRenamed` prints `ok aira/cmd/aira 0.062s [no tests to run]` and exits 0. The test and race jobs would then skip it as well, because they build no binary. The repository already guards this class for its other narrowed targets with TestMakefileNarrowedPrePushTargets. The step works today: the PR #310 log shows the test running and passing.
- Suggestion: Fail the step when the output lacks `--- PASS: TestGoRustIntelLiveUnixSocketE2E`, or add the name to the existing pin test.
- Verifier: .github/workflows/ci.yml:101 is `go test -v ./cmd/aira -run TestGoRustIntelLiveUnixSocketE2E`. The reviewer's log (\~/tmp/aira-intel-review/ci-install-ops/stale.log) shows `-run TestGoRustIntelLiveRenamed` printing `ok aira/cmd/aira 0.062s [no tests to run]` with rc 0. The test exists today at cmd/aira/intel_e2e_test.go:209 and TestMakefileNarrowedPrePushTargets exists at internal/install/githooks_prepush_scope_test.go:795. This is a hardening gap that needs a future rename to matter; nothing is wrong today.

### Sweep of the earlier findings

8 findings: 1 high, 4 medium, 3 low.

#### prior-sweep/preflight-bad-base-is-clean

**impact preflight with a --base that does not exist returns status ok with an empty blast radius and no warning**

- Verdict: confirmed. Severity: high. Kind: false-pass. Observed by running.
- Where: rust/aira-intel/crates/intel-tools/src/util.rs:1212-1237 (`git_resolve_base`); rust/aira-intel/crates/intel-tools/src/impact.rs:169 (the unresolved base is discarded without a warning)
- Evidence: git_resolve_base returns (None, HEAD) when `git merge-base HEAD <explicit base>` fails, so an explicit base that does not resolve is treated as HEAD. Ran the installed tool on a clean detached worktree of master: `aira --json intel impact --op preflight --base no-such-ref --scope-dir <wt>` gave status ok, no message, preflight = {citation_diff: {}, docs_only: false}, with no changed_paths, blast_radius or warnings. The same command with `--base 35f71fae` gave 64 changed paths, 22 blast items and 526 test paths. A mistyped branch or an unfetched ref therefore reads as 'nothing changed'. This is the same class as SURF-3, which v3 fixed for targets but not for the base.
- For fairness: The function is unchanged since v2. The default path, with no `--base`, is not affected.
- Suggestion: When explicit_base is given and does not resolve, return E_NOT_FOUND (or E_ARGUMENT_INVALID) naming the ref. Keep the HEAD fallback only for the auto-detected case, with a warning.
- Verifier: Ran it twice. Installed tool on \~/claude/aira: `aira --json intel impact --op preflight --base no-such-ref` -> rc 0, status ok, data.preflight = {citation_diff:{}, docs_only:false}, no warning. Scratch repo with one changed file: real base gives changed_paths + 1 blast item, `--base no-such-ref` gives the same empty ok. Code: rust/aira-intel/crates/intel-tools/src/util.rs:1212-1237 returns (None, HEAD) when merge-base fails for an explicit base; rust/aira-intel/crates/intel-tools/src/impact.rs:169 discards the base_ref and pushes no warning. No guard elsewhere. Wider than reported: the same helper feeds diff_diagnostics (rust/aira-intel/crates/intel-tools/src/impact.rs:696) and pr_snapshot (rust/aira-intel/crates/intel-tools/src/impact.rs:1775); with a bad base pr_snapshot returned ok, ahead 0, behind 0, merge_base = HEAD. High is consistent with v2 SURF-3 (same class). Mitigation: the default no-base path is unaffected.
- Same defect as `security/bad-base-ref-silently-becomes-head`.

#### prior-sweep/pr-claim-every-p0-p1

**The PR body says every confirmed P0/P1 finding is hardened against; several items on the plan's own P0/P1 list are only partly fixed, and SEC-1/LOG-7 is open and not mentioned**

- Verdict: confirmed. Severity: medium. Kind: claim-not-supported. Observed by running.
- Where: PR #310 body, first paragraph; docs/plans/2026-12-25-aira-intel-v3-hardening-and-honest-eval-plan.md:19-33 (the author's P0/P1 list)
- Evidence: The earlier notes grade findings critical to low; they do not use P0/P1. The author's own P0/P1 list is in the v3 plan. On that list, ARCH-2, IDX-2/OPS-2, PROTO-1, SURF-3 and LOG-2 are fixed in their main case but not completely; the verifier re-checked each. Outside that list, SEC-1 and LOG-7 (the same defect, rated high in the earlier notes) are open: `aira-intel diagnose` on a scratch repo whose config sets log_parsers to a shell command ran the command. The PR body does not name them or say that any item is partial. The status table in this document lists every item.
- Suggestion: Add a short note to the results document: which items are partial and what remains, and SEC-1/LOG-7 as open or as an accepted risk.
- Verifier: The claim is overstated, but the reviewer's first count (18 fixed, 13 partly, 2 not, 1 not established, out of 34 critical and high findings) used a denominator the author did not adopt, so the finding was reworded to use the author's own list. That list leaves out SEC-1, LOG-7, PROTO-2 to PROTO-4, T1, T3 to T5, N3 and N4. What holds either way: SEC-1/LOG-7 is open and not named as declined (reproduced; rust/aira-intel/crates/intel-log/src/diagnose.rs:312-320 has no trust check), and five items from the plan's own list are only partly fixed.

#### prior-sweep/preflight-fuzzy-symbol-target

**Preflight silently replaces a misspelt symbol target with fuzzy matches and reports them as the changed files**

- Verdict: confirmed. Severity: medium. Kind: wrong-result. Observed by running.
- Where: rust/aira-intel/crates/intel-tools/src/impact.rs:456 (`resolve_preflight_target`) and :530-545 (fuzzy fallback)
- Evidence: Ran `aira --json intel impact --op preflight --targets evaluateAdmitQueu` (last letter missing). Result: status ok, no unresolved_targets, changed_paths = internal/daemon/admit.go, admit_cache_discount_test.go and admit_test.go, and 15 blast items. Its warnings covered only citations and truncation. Two of the three 'changed' files are there only because test names contain the substring. A target that matches nothing at all correctly gives E_NOT_FOUND.
- Suggestion: Accept only exact name, qualified-name or suffix matches as resolved. Put near matches in unresolved_targets with a 'did you mean' list.
- Verifier: Ran `aira --json intel impact --op preflight --targets evaluateAdmitQueu --scope-dir ~/claude/aira`: rc 0, status ok, no unresolved_targets, changed_paths = internal/daemon/admit.go, admit_cache_discount_test.go, admit_test.go, 15 blast items, 39 test_paths; the 4 warnings are 3 citation notes and 1 truncation note. Code: rust/aira-intel/crates/intel-tools/src/impact.rs:527-544, `let chosen = if !exact.is_empty() { exact } else { found };` accepts any find_symbols hit with no marker. In this demo the misspelling is a prefix of the intended name, so the right file is included; the harm case is a renamed or deleted symbol answered with other symbols' blast radius. I did not check why the two test files matched.

#### prior-sweep/diff-diagnostics-missing-target-ok

**diff_diagnostics on a file that does not exist returns status ok**

- Verdict: confirmed. Severity: medium. Kind: false-pass. Observed by running.
- Where: rust/aira-intel/crates/intel-tools/src/impact.rs:769-788 (the 'no changed target files present in worktree' branch)
- Evidence: Scratch repo with a `ruff` checker configured: `aira-intel impact --op diff_diagnostics --targets nosuch.py` returned ok:true, status ok, checkers=[{name: ruff, outcome: skipped, detail: 'no changed target files present in worktree'}], fixed_count 0, unchanged_count 0. No checker ran on the file asked about. Preflight treats the same input as E_NOT_FOUND. The outcome entry does say skipped, but status and exit code read as a clean result.
- For fairness: The same branch is the right answer for a clean tree with no targets, and the body does say `skipped`. Only the case of an explicit, missing target is wrong.
- Suggestion: Use the preflight rule here too: E_NOT_FOUND when no explicit target exists, unresolved_targets when some are missing.
- Verifier: Ran on a scratch repo with a `ruff` checker: `aira-intel impact --op diff_diagnostics --targets nosuch.py --direct` -> rc 0, ok:true, status ok, checkers=[{ruff, skipped, 'no changed target files present in worktree'}], fixed_count 0, unchanged_count 0. Code: rust/aira-intel/crates/intel-tools/src/impact.rs:769-788 returns ToolOutcome::ok when existing_targets is empty; the Go normaliser (cmd/aira/intel.go:545-590) has no case for 'skipped', so rc stays 0. The same function returns unevaluated when zero checkers are configured (rust/aira-intel/crates/intel-tools/src/impact.rs:760-766), so all-skipped-as-ok is inconsistent with its own rule. Fairness: the body does say skipped, and the same branch correctly serves 'clean tree, no targets'; only the explicit-missing-target case is wrong.

#### prior-sweep/ab-turns-are-scripted-argv-counts

**The '26 -> 11 turns (-57.7%)' A/B figure counts commands in a fixed script, not turns taken by an agent**

- Verdict: confirmed. Severity: medium. Kind: eval-validity. From reading.
- Where: docs/dev/aira-intel-ab-10tasks.py:107 (`turns=len(cmds)`) and :250-285 (tasks T01 and T02)
- Evidence: No agent takes part: both arms are hand-written argv lists and `turns` is the list length. Arm A splits steps an agent can put in one shell call (T03 is three greps of the same pattern on three files, counted as three turns). The keep rule passes a family on turns OR tokens, and `impact` is kept on turns alone while its tokens rose 138% (2,515 -> 5,990). Assertions run on the joined output and are mostly substring checks, e.g. T02 passes if 'evaluateAdmitQueue' and 'admit' appear, so they cannot tell a complete caller list from a truncated one. T01 and T02 also account for 12,025 of the 12,576 tokens saved overall; in both, Arm A prints an unlimited `git grep` while Arm B has --budget 1200. The report describes the harness openly; the unsupported part is reading it as an agent-workflow outcome (N3).
- For fairness: The tokens-or-turns rule was written down in the plan before the run, and the results document prints the +138.2% `impact` row and lists a follow-up for it. Both are disclosed.
- Suggestion: Call it an output-size comparison of scripted commands, count one shell call per task step in Arm A, cap Arm A output as an agent would, and drop the 'round-trips saved' extrapolation until real sessions are compared.
- Verifier: Read, not run. docs/dev/aira-intel-ab-10tasks.py:107 `turns=len(cmds)`; both arms are fixed argv lists. T03 Arm A is the same grep three times on three files. T01 Arm A ends with an unlimited `git grep -n ExitForCode` against Arm B `--budget 1200`. T02's assertion passes on substrings 'evaluateAdmitQueue' and 'admit'. Arithmetic holds: T01+T02 save 7,720+4,305 = 12,025 of 12,576 tokens. docs/dev/2026-12-25-aira-intel-eval-results.md:22 calls these 'agent command turns' and :121 extrapolates '15 frontier-model generation round-trips'. The plan (item 'Mandatory 10-Task Real-Agent A/B Benchmark') promised replay 'on the same model' measuring turns, tokens and correctness; that was not delivered. Fairness: the tokens-OR-turns keep rule was pre-committed in the plan and the script header, and the +138.2% impact row is shown openly with a follow-up.
- Same defect as `eval-validity/ab-turns-are-authored-constants`.

#### prior-sweep/checker-timeout-equals-client-timeout

**The checker's 15 s timeout equals the Go client's 15 s deadline, so callers get a generic timeout without the checker's name or the results of those that finished**

- Verdict: confirmed. Severity: low (reviewer: medium). Kind: lost detail. Observed by running.
- Where: rust/aira-intel/crates/intel-tools/src/impact.rs:35 (DEFAULT_CHECKER_TIMEOUT_MS = 15_000); internal/intelclient/client.go:26 (DefaultTimeout = 15 \* time.Second)
- Evidence: With a checker of `sleep 40`, `aira-intel impact --direct --op diff_diagnostics` returned U_INTEL_TIMEOUT naming the checker after elapsed_ms 15062, which is already past the Go client's 15 s. The limit applies per checker and now includes the `aira confine` admission wait, so two checkers or a busy slice exceed it further. A Go caller should then get its own generic timeout, without the name of the slow checker or the results of those that finished. I measured the server side; the Go side is from reading the constant.
- Suggestion: Give diff_diagnostics a longer client deadline (as sync and embed already have), or keep the total checker budget well below the client deadline.
- Verifier: Demonstrated both sides (the reviewer only read the Go side). Scratch checker `sh -c 'sleep 40'`. Rust direct: U_INTEL_TIMEOUT 'checker `ruff` timed out after 15000 ms', elapsed 15080 ms. Go client against a private scratch-socket server: rc 3, U_INTEL_TIMEOUT 'aira-intel read timed out ... i/o timeout', elapsed 15014 ms, index_state missing. Constants: rust/aira-intel/crates/intel-tools/src/impact.rs:35 = 15_000; internal/intelclient/client.go:26 = 15 s, and timeoutForTool (:373-386) lengthens only sync/index/embed; CLI and MCP both use NewClient. So the timed_out branch at cmd/aira/intel.go:547-553 is unreachable through the default client. Severity lowered: status and code are the same honest unevaluated/U_INTEL_TIMEOUT either way. What is lost is the checker's name and, with several checkers, the results of those that finished. 'wrong-result' is the wrong kind.
- Same defect as `go-bridge/diff-diagnostics-client-timeout`.

#### prior-sweep/overlay-search-follows-symlink-outside

**docs search still returns content from a file outside the worktree through an untracked symlink**

- Verdict: confirmed. Severity: low. Kind: security. Observed by running.
- Where: rust/aira-intel/crates/intel-store/src/overlay.rs:323 (`fs::metadata` follows the link)
- Evidence: Scratch repo with an untracked docs/link2.md symlinked to a file above the repo root. `docs --op toc` and `--op section` correctly refuse ('escapes worktree via symlink'). `docs --op search --query outside` returned status ok with a section from docs/link2.md, heading 'outside heading', which is text from the outside file. The overlay path was not given the guard that the direct readers got. Only the heading and slug came back in this output; the body is indexed for matching.
- Suggestion: Use symlink_metadata in compute_overlay and skip links (or resolve them and check containment), as resolve_worktree_path does.
- Verifier: Ran on a scratch repo with untracked docs/link2.md -> a file outside the repo. `docs --op toc` and `--op section` refuse ('escapes worktree via symlink'). `docs --op search --query zebraquartz` returns status ok with heading 'zebraquartz outside heading', path docs/link2.md. A query for a word found only in the outside file's body also returns that section, so the body is matchable though not returned. Code: rust/aira-intel/crates/intel-store/src/overlay.rs:323 fs::metadata and :364 fs::read follow links; the file has no symlink or deny check. Low is right: it needs a symlink already in the worktree.
- Same defect as `security/overlay-follows-symlinks-out-of-worktree`.

#### prior-sweep/ollama-unit-caps-not-present

**The v3 plan describes MemoryMax=3G and CPUQuota=200% on aira-ollama.service; neither is in the unit**

- Verdict: confirmed. Severity: low (reviewer: medium). Kind: gap. Observed by running.
- Where: Makefile:230-271 (install-ollama-service); docs/plans/2026-12-25-aira-intel-v3-hardening-and-honest-eval-plan.md:41 and :110
- Evidence: The plan names the uncapped unit (no MemoryMax, no CPUQuota) among the causes of the desktop stutter and mentions the two values when it describes the unit for the re-run. The Makefile target sets the GPU environment variables, Nice=10, CPUWeight=50 and IOWeight=50, but no hard memory or CPU limit. On this box `systemctl --user show aira-ollama.service` reports ActiveState=active, MemoryMax=infinity, Slice=app.slice, so the model server runs outside aira.slice with no cap.
- Suggestion: Add the two lines from the plan to the unit template, or record why they were dropped.
- Verifier: Facts hold: Makefile install-ollama-service (origin/master \~:230-271) has no MemoryMax or CPUQuota; live unit shows MemoryMax=infinity, CPUQuotaPerSecUSec=infinity, Slice=app.slice. Severity lowered. 'Calls for' is stronger than the text: MemoryMax=3G/CPUQuota=200% appear at plan line 41 (diagnosis) and line 110 (description of the unit for the re-run), but the 'Required Hardening' list in section 2 does not include them. The unit does set Nice=10, CPUWeight=50, IOWeight=50 (live unit agrees), which the evidence omits. The target is opt-in; live MemoryCurrent 13 MB, MemoryPeak 1.57 GB. A one-line note on why the caps were dropped would close it.
- Same defect as `ci-install-ops/ollama-unit-has-no-memory-or-cpu-cap`.

## Refuted findings

No finding was refuted outright. The verifiers did refute or correct these parts, and they should not be raised again:

- **"The new reader pool introduced the mixed-snapshot race."** It did not; v2 had the same gap.
- **"The preflight result for the protocol file is all wrong because it lists Rust files."** Those files are the other end of the same protocol.
- **"`max_slots` does nothing."** It limits the scout engine's slots. Only values above the worker-pool size have no effect.
- **"There is no version handshake."** `protocol_version` is checked and a mismatch is refused. Only build versions are not compared.
- **"The job's recorded directory would have fixed the stale source slice"** (an example under LOG-10). That directory no longer exists, and the slice did show the right call.
- **"Agents are told not to use the compact interface."** The MCP tools print compact JSON.
- **"The index still holds secrets that the redactor missed."** Document text is stored unredacted by design in the local cache. Only text sent onward goes through the redactor.
- **"The plan's hardening list promised a memory cap for Ollama."** That list has only environment settings, and all of them landed.
- **"N3 is not fixed."** Three of its five gaps are closed.

## The evaluation

### What the numbers establish

- The published recall tables match the stored per-case results. The 120 cases are the same 30 commits per repository as in the earlier run, so they were not re-picked after seeing the results.
- Most of v2's +77% from embeddings was the answer leaking into the index. Saying so in the document is right.
- On this sample, embeddings show no gain large enough to justify a GPU service. The change is +1.6 percentage points of R@10, with a 95% interval of about 0 to +3.5; 74 of 90 cases are ties.
- The local LLM failed its gates. We did not re-check those figures.
- `diagnose` gives shorter output than the shell commands on all three real failure logs tried (36%, 47% and 93% fewer tokens).
- In the ten scripted tasks, seven used fewer tokens and three used more. The document prints all ten.

### What they do not establish

- **That the index beats `git grep`.** For 39 of the 120 cases the question starts with GitHub's merge line, and the grep arm searched for words such as "Merge" and "request". With the PR title in its place, grep's R@5 rises from 8.2% to 17.7%, against 11.1% for the index. This does not show that grep wins, because the index arm was not given the cleaned question. Even as published, the difference (+2.9 points at R@5) has an interval from -1.5 to +7.6.
- **That agents need fewer turns.** No model ran. The counts 26 and 11 are the lengths of two hand-written command lists. The estimate of 45 to 120 s and 450,000 to 1.5 million tokens saved per session is derived from the same counts.
- **That all four tool families earned a KEEP.** The rule accepts fewer tokens or fewer turns, and the turns are fixed by the lists. `impact` was kept with 138% more tokens.
- **That the answers were equally complete.** The checks look for words that also appear in the question. They pass on an answer made only of E_NOT_FOUND, and one task passed with none of the requested callers in its output.
- **That the GPU service is free of stutter.** The stored probe says "passed: false" (95th percentile 162 ms, limit 100 ms). It timed ten calls, so it is thin evidence in both directions. The document gives only the median.
- **How much of the published recall is still leakage.** Two small leaks remain. Both favour the index arms, and nobody has measured their size.
- **That anyone can repeat the run.** The harness has no option for pinned commits, and the per-case results are not in the repository.

### What would settle it

- Give every arm the same cleaned question and the same stop words, pin the commits in a committed case list, and print intervals.
- Build a throwaway index at each parent commit in place of projecting today's index backwards.
- Run one model on about ten past tasks with and without the tools, three times each, and read turns and tokens from the transcripts.

## Findings grouped by shared cause

These are options for the author, not decisions. Each group names one change that would close several findings together, and prefers a change that deletes code. 55 of the 99 entries would be closed by such a change; 44 need code of their own.

### A. Callers are looked up as text, not as a resolved definition

`edges_to` takes a string. The caller of `edges_to` therefore asks twice, by id and by bare name, and the confidence label is lost on the way to preflight.

**Design option.** Pass a resolved definition (file, language, receiver or not) and return three sets: proven, possible, excluded. This deletes the second lookup by bare name, the string splitting inside `edges_to`, and the second homonym count in `inspect`.

Closed by that change:

- `parse-callers/preflight-name-matches-presented-as-fact`
- `parse-callers/import-disproved-calls-kept-as-callers`
- `parse-callers/real-callers-crowded-out-by-file-order`
- `parse-callers/file-qualified-query-loses-disambiguation`
- `parse-callers/cross-language-name-matches`

Needs code:

- `parse-callers/go-single-type-arg-generic-calls-lost`
- `parse-callers/rust-calls-inside-macros-lost`
- `parse-callers/non-call-uses-silent-empty`
- `parse-callers/test-command-first-package-only`
- `parse-callers/common-names-time-out`
- `parse-callers/inline-rust-tests-as-prod-callers`
- `parse-callers/local-shadowing-labelled-ast`
- `parse-callers/rust-module-suffix-false-ast`

### B. "The input did not resolve" has no representation

Each operation decides for itself what an unknown base, target or symbol means. Most choose something plausible and carry on.

**Design option.** One `resolved or not` result shared by targets, base refs and symbols, with near matches returned as suggestions. An unresolved explicit input is then always an error. This deletes the HEAD fallback for an explicit base and the two loose-match branches.

Closed by that change:

- `prior-sweep/preflight-bad-base-is-clean`
- `security/bad-base-ref-silently-becomes-head`
- `prior-sweep/preflight-fuzzy-symbol-target`
- `parse-callers/ambiguous-or-misspelt-symbol-still-ok`
- `prior-sweep/diff-diagnostics-missing-target-ok`
- `security/eval-base-option-overwrites-file`

### C. "building" and "error" are stored, although they are facts about a running process

A process that dies leaves its state behind, and a second process can write its own failure over a good index.

**Design option.** Delete both stored states. An index is either published (it has a base commit) or missing. "Syncing" comes from the in-memory table of active syncs, and `last_sync_error` stays as a note.

Closed by that change:

- `store-schema/interrupted-first-build-not-recovered`
- `server-concurrency/interrupted-first-sync-stuck-building`
- `store-schema/error-stamped-over-ready-by-second-process`

### D. The base is not defined by one commit alone

The commit comes from a local ref, the config from the caller's directory, and the rows from whatever snapshot is newest when each query runs.

**Design option.** One function resolves the base commit, preferring `origin/<default>`. A sync reads files and config from that commit only, and each request keeps one read snapshot. This deletes one of the two branch resolvers and `default_branch_sync_scope`. A file lock beside the database covers a second process.

Closed by that change:

- `store-schema/base-pinned-to-stale-local-branch`
- `store-schema/shared-base-uses-callers-config`
- `server-concurrency/shared-base-uses-callers-config`
- `store-schema/default-branch-fallbacks-move-base`
- `store-schema/reader-mixes-base-sha-and-rows`
- `store-schema/two-process-sync-mixes-commits`

Needs code:

- `store-schema/unparsed-file-keeps-stale-rows`
- `store-schema/recent-commits-not-in-callers-history`
- `store-schema/concurrent-v2-migration-locked`
- `store-schema/cache-file-removed-under-daemon`
- `store-schema/fts-errors-read-as-no-matches`
- `store-schema/wal-reader-test-cannot-detect-old-design`

### E. Long jobs are blocking requests, and several timers decide the same thing

Client, worker pool, engine and checker each have a limit. Whichever fires first decides what the caller sees.

**Design option.** Keep one in-memory job record per repository (kind, done, total). The request starts or joins the job and returns at once; health reads the record. For everything else, one deadline travels with the request, and only that one decides. This deletes the two waiting-slot types, both guards and the special 300 s limits.

Closed by that change:

- `server-concurrency/embed-outlasts-client-no-progress`
- `server-concurrency/joiners-hold-pool-workers`
- `server-concurrency/embed-single-flight-untested`
- `server-concurrency/scout-pool-timeout-beats-engine`
- `go-bridge/diff-diagnostics-client-timeout`
- `prior-sweep/checker-timeout-equals-client-timeout`

Needs code:

- `server-concurrency/fast-pool-starved-by-checkers`
- `server-concurrency/join-returns-pre-commit-sync`
- `server-concurrency/shutdown-waits-for-idle-connections-and-jobs`
- `server-concurrency/embed-max-chunks-silent-remainder`
- `ci-install-ops/checker-timeout-includes-confine-queue`

### F. Commands named in a repository are run by the daemon

There are three plugin hooks with three separate runners.

**Design option.** Remove the hooks. AIRA's own config uses none, and simple log formats can be a list of patterns in config. If they stay, run them only from a list approved on this machine, through the one runner the checkers already use, and delete the other two runners.

Closed by that change:

- `security/repo-config-runs-commands-from-readonly-tools`
- `security/plugin-timeout-ignored-after-normal-exit`

### G. The same guard exists in several copies

There are three redactors, two deny lists and several path resolvers. Each open finding here is a place where one copy was missed.

**Design option.** One module that resolves a path, applies the deny list and redacts, used by store, tools, log and verify. Delete the copies.

Closed by that change:

- `security/overlay-follows-symlinks-out-of-worktree`
- `prior-sweep/overlay-search-follows-symlink-outside`
- `security/old-redactor-runs-first-and-alters-code`
- `security/embed-and-scout-use-old-redactor`

Needs code:

- `security/secret-denylist-misses-env-named-files`
- `security/diagnose-tail-reads-files-outside-repos`
- `security/redaction-misses-json-signatures-ledger-fields`

### H. Diagnosis status depends on whether a parser matched, not on what is known about the job

"No match" and "no failure" end up as the same answer.

**Design option.** One function maps (is the exit code known, how did the job end, what was parsed) to a status. It replaces the separate check in Go.

Closed by that change:

- `log-diagnose/ok-zero-failures-when-outcome-unknown`
- `log-diagnose/gate-dir-nonzero-exit-dropped`
- `log-diagnose/unevaluated-termination-called-killed`

Needs code:

- `log-diagnose/unevaluated-excerpt-loses-the-end`
- `log-diagnose/passing-go-test-reported-failed`
- `log-diagnose/go-timeout-rerun-matches-nothing`
- `log-diagnose/plain-go-race-double-count-and-invented-file`
- `log-diagnose/first-log-line-reported-as-failure`

### I. A job or a parameter is described twice, once in Go and once in Rust

Go resolves a job by owner and Rust resolves it by newest name. Go has two copies of the diagnose parameters, and only one is corrected.

**Design option.** Resolve the job once in Go and send its scope id and recorded directory. Use one parameter struct per tool for the CLI and MCP. This deletes `diagnoseRPCParams`, the name scan in Rust and the empty-scope fallbacks.

Closed by that change:

- `go-bridge/diagnose-relative-path-bypass`
- `go-bridge/diagnose-job-name-ignores-owner`
- `log-diagnose/same-name-two-owners-mixed`
- `log-diagnose/diagnose-needs-callers-cwd-in-a-repo`
- `go-bridge/diagnose-outside-git-refused`
- `log-diagnose/absolute-log-path-dotdot-refused`

Needs code:

- `go-bridge/cli-tests-accept-dropped-flags`
- `go-bridge/embed-max-chunks-not-on-go-cli`
- `go-bridge/protocol-spec-drift`

### J. Health fields are filled in without looking

The index state, the daemon line and the GPU flag have default values that read like measurements.

**Design option.** Leave a field out unless it was read, and derive the envelope of `doctor` from its own checks. Print the same state fields in text and JSON.

Closed by that change:

- `go-bridge/index-missing-on-unrelated-errors`
- `go-bridge/doctor-exit-zero-on-error`
- `go-bridge/sync-error-hidden-in-text`
- `server-concurrency/doctor-omits-failed-sync`
- `server-concurrency/gpu-configured-is-last-caller`
- `ci-install-ops/doctor-omits-problems`

Needs code:

- `go-bridge/wait-diagnose-error-loses-reason`

### K. The evaluation reconstructs the past and scripts the agent

Leaks come from projecting today's index back to an earlier commit. The A/B figures come from fixed command lists.

**Design option.** Build a throwaway index at each parent commit; that removes most of `PreCommitEvalStore`. Drop the turn figures until a model runs the tasks.

Closed by that change:

- `eval-validity/leak-doc-body-stopword`
- `eval-validity/leak-symbol-mention-counts-as-definition`
- `eval-validity/ab-turns-are-authored-constants`
- `prior-sweep/ab-turns-are-scripted-argv-counts`
- `eval-validity/keep-rule-met-by-construction`

Needs code:

- `eval-validity/grep-baseline-merge-subjects`
- `eval-validity/ab-assertions-accept-errors-and-echo`
- `eval-validity/token-saving-fragile`
- `eval-validity/differences-within-noise`
- `eval-validity/stutter-gate-failure-omitted`
- `eval-validity/matrix-not-reproducible`
- `eval-validity/cases-not-prs`
- `eval-validity/ledger-recall-tautological`
- `parse-callers/preflight-23-callers-is-a-truncated-count`
- `prior-sweep/pr-claim-every-p0-p1`

### L. GPU parts are shipped although the evaluation keeps them off

A service target and some settings exist for a path that is off by default.

**Design option.** Remove `install-ollama-service` (the guide already recommends the `gpu-cmd` path, which goes through AIRA's VRAM admission) and the unused `vram_budget` setting.

Closed by that change:

- `ci-install-ops/ollama-unit-has-no-memory-or-cpu-cap`
- `prior-sweep/ollama-unit-caps-not-present`
- `ci-install-ops/ollama-service-not-restarted-on-upgrade`

Needs code:

- `ci-install-ops/gpu-config-values-without-effect`

### M. No shared cause

Needs code:

- `ci-install-ops/stale-binary-check-counts-test-sources`
- `ci-install-ops/ci-e2e-run-filter-can-match-nothing`

## Reviewers' opinions

**These are opinions, not defects.** They say what one reviewer would do differently, or would remove. They were not verified, and nothing follows from them unless the author or the owner agrees.

### Store and schema

- Could be removed: the persisted 'building' and 'error' states. With last_sync_error and the in-memory active_syncs map, an index is either published (it has a base_sha) or missing. That would close interrupted-first-build-not-recovered and error-stamped-over-ready-by-second-process by deleting code.
- Could be removed: one of the two default-branch resolvers. git.rs and backend.rs implement the same rule separately, and the fix for the stale base has to be made in both.
- Could be removed: the version 0/1 migration path and the legacy `doc:<rowid>` embedding lookup, since all four live databases are at version 3 and the index is a rebuildable cache. For the same reason, dropping and rebuilding on a schema change would replace the backfill code, at the cost of one unavailable period per repository.
- Could be simplified: the synthetic unit-test fallback at the end of enrich_embedding_hit is production code that exists for test keys; the tests could use real keys.
- After the migration, callers stay at 'name' confidence until a sync, and auto-sync does not start one while the branch is unmoved. `aira install` covers registered projects; a pending re-extract flag would cover the rest.
- An overlay above some size could return an honest partial answer quickly (for example 'base is N commits behind, overlay too large') instead of working past the client's timeout. The daemon kept computing for 62 to 70 s after each flavour-kernel client had given up.

### Parsing, callers and blast radius

- Design change that closes most of this list: make edges_to take a resolved definition (file, language, receiver or not) instead of a string, and return three results: proven, possible, excluded. That deletes the double lookup by id and bare name, the string decomposition in edges_to and the second homonym count in group_callers, and gives preflight the label it lacks. It covers preflight-name-matches-presented-as-fact, import-disproved-calls-kept-as-callers, file-qualified-query-loses-disambiguation, cross-language-name-matches and ambiguous-or-misspelt-symbol-still-ok. The three missing-edge findings (generics, macros, non-call uses) need parser code.
- For Go methods with common names, a syntax-only index cannot do much better than grep. For those it may be more useful to return the count, the definitions and the exact grep to run than up to 8192 tokens of possible callers.
- Could be removed: expand_edge_dst_targets duplicates logic now in edges_to; is_test_path exists in three copies (treesitter.rs, intel-tools util.rs, intel-log parsers/mod.rs) with different rules; looks_like_file_path has several copies with slightly different extension lists.
- Import lines are mixed into `callers` (kind=imports) and into `callees`, where the standard-library imports of the whole file come first. A caller list of call sites only, with imports counted separately, would be easier to use and cheaper.
- A small standing check would have caught most of these: for about 10 named symbols per language, compare inspect with a text search on the real repo and pin false and missed counts. ExitForCode and evaluateAdmitQueue are both easy cases (unique names). Add New, a Close or Remove method, decodeResponseData, a constant, and one Rust function used in assert macros.

### Server and concurrency

- Design fix for the job group (embed timeouts, parked joiners, no progress, slow shutdown): one job record per repo with kind and done/total, held in memory; the RPC submits or joins and returns at once, and health reads the record. That could replace the two condition-variable slot types, both guard types and the 300 s special timeouts in both clients.
- Design fix for the stuck 'building' state: delete the stored building and error states. A store either has a complete index or it does not, and 'building' is a fact about the running process.
- The sync is serialised three times: AutoSyncState slot, sync_lock_for_db and the writer connection mutex, with in-flight tracked in both active_syncs and the slot. One of each would do.
- The f32/f16 upsert methods on SqliteVectorIndexAdapter store model 'default' and appear to have no production use; worth checking whether they can go.
- Four concurrent sync workers inside a 2 GB service seems more than needed. One worker, with joins held on connection threads, would bound memory and still keep queries fast.

### Log diagnosis

- The stored job history is the best test set available. The v3 fixtures are written by hand, and most defects above appear at once with real tool output or real history. A small scrubbed set of real logs, with the expected first failure, would catch more than further hand-written cases.
- The unevaluated test passes budget_tokens 1200 and short lines, so it cannot see that the default budget of 500 cuts the end off. Testing at the default budget would have shown it.
- A rerun command should be left out when the target is not certain. A wrong one that exits 0 is worse than none.
- When status is ok but the only match is a generic traceback, adding the last few lines of each stream would guard against a handled exception hiding the real failure, at little cost.
- What could be removed: `resolve_via_confine_cli` (the detach store is read directly), StubDiagnoser, the second unevaluated check in normalizeIntelDiagnoseResponse (it repeats the server's rule and matches on warning text), and the log_parsers hook, whose job could be a list of patterns in config.
- The kill reason, exit code and last lines of each stream need no daemon, index or git scope. Printing those from Go in `--wait --diagnose`, and asking aira-intel only for parsed clusters, would remove the E_NOT_PROJECT and daemon-down gaps for the commonest case.
- Clusters are ordered by count, then position. For a multi-step log that exits at the first failing step, ranking matches near the end first would more often put the fatal one on top.

### Security and privacy

- Most security findings share one cause: the same guard exists in several copies and one was missed. One redactor, one deny list and one worktree reader in a low-level crate would close the overlay, embedding, corrupted-code and signature findings while deleting code.
- The three plugin hooks could be removed. Aira's own config uses none, and a list of regexes in config would cover simple log formats without running anything. That would also remove most of SEC-1 and SEC-5.
- If plugins stay, running edges only at sync, and not again in the overlay and in inspect, would narrow when a query can execute repo code.
- PluginRunner::run_log_parser has no caller in the crates' src directories, only tests; it could go.
- The eval subcommand and its git log parsing could live outside the shipped binary.
- The endpoint URLs would fit better in machine-level config than in a repo file, since the repo currently picks which local port receives the text.

### Go bridge (CLI, MCP, client)

- normalizeIntelDiagnoseResponse and normalizeIntelImpactResponse repeat decisions the v3 daemon already makes, partly by searching for text such as 'base comparison warning'. They only matter against an older daemon. A build id check would replace both and keep the Go side a thin face.
- diagnoseRPCParams is a copy of intelclient.DiagnoseParams with nothing added. Deleting it closes `go-bridge/diagnose-relative-path-bypass`.
- AutoStart, DefaultAutoStart and their tests could go: systemd owns the daemon, and no production code sets the flag.
- A reply with ok=true and status 'unevaluated' gives exit 3 on the CLI but isError=false on MCP, and an unknown status with ok=true gives exit 0. The current daemon cannot send either, so this is hardening only: derive ok from status in one place in Client.Call.
- The positional argument of `aira intel diagnose` is silently a path if one exists and otherwise a job name. Elsewhere aira refuses ambiguous selectors; the explicit flags already cover both cases.
- Smallest version of this bridge: one Call function, one parameter struct per tool shared by CLI and MCP, and a table that generates flags, MCP schema and help.

### Evaluation

- Building a throwaway index at each parent_sha would be slower (120 syncs) but would replace most of PreCommitEvalStore (roughly 600 lines of projection logic) and close the leak class instead of patching it.
- File recall on commit messages exercises only scout and retrieval, the part the author already recommends de-emphasising. The four kept families would be better judged by caller recall and precision against a type checker, and by real agent runs.
- Evidence that would settle 'keep four families': the same model on about 10 past tasks, with and without the tools, 3 runs each, with turns and tokens read from transcripts.
- The latency comparison ('3.0x faster') sets five sequential `git grep` runs over a historical tree object against a prebuilt index. A working-tree grep, which is what an agent does, took 5-128 ms in the author's own A/B, so I would drop the latency claim.
- What could go while still solving the problem: Arm 3 code paths, the stutter probe and gate evaluation in the matrix script, and the synthetic fallback logs in the A/B script, which would produce different numbers from the published ones.

### CI, installation and operations

- Could be removed: vram_budget in the config (the reviewer also named max_slots, but the verifier showed that it is in use), `AutoStart`/`DefaultAutoStart`, and the second user-facing CLI in main.rs beyond serve, sync, embed and doctor.
- Could be removed: install-ollama-service. The guide already recommends the gpu-cmd path, which goes through AIRA's VRAM admission, and the evaluation keeps both GPU arms off by default.
- Running sync as a one-shot confined process would remove the RPC timeouts and the 2G-daemon indexing question together, but it would then meet the same admission wait the checkers now meet.
- A one-line hint on a missing cargo (`install Rust 1.95 or use ./install.sh --no-intel`) would help, since README lists Rust as optional while the default install needs it.
- If aira-intel stays a second binary, a musl build for both architectures in release.yml plus a shared build revision would restore the matched-pair property that the single Go binary had.
- `aira intel embed` has no --max-chunks flag although the Go protocol struct and the Rust CLI both carry it.

### Sweep of the earlier findings

- One design change would close SEC-1, LOG-7, ARCH-7 (rest), SEC-5 (rest) and SEC-10 in part: do not run commands named in a repository's config from the daemon. Run adapters only from an owner-approved list, through the one confined runner that checkers already use, and delete the other plugin runners.
- One file-access module (resolve, deny list, redact) used by store, tools, log and verify would close the remaining parts of SEC-2, SEC-3, SEC-4 and SEC-10, and delete the copies in intel-log and intel-store.
- A shared 'requested input did not resolve' result for targets, base and symbols would close SURF-3, SURF-6 and several of the new findings together.
- Could be removed now, on the author's own evidence: the generative scout with its verifier, cache and reranker (25% pass against an 85% gate), SCIP ingestion (deferred, no edges), WorkspaceBackend with its stubs, AutoStart, and gpu-cmd.
- Plain `start-end signature` lines for outlines, and test packages in place of test files in preflight, would fix most of the budget overshoot more cheaply than finer accounting.

### Wording the verifiers called unfair

The entries above have been reworded or annotated accordingly. In short:

- Several items were first called "not fixed" without saying that the v3 plan never included them. The table now says so.
- Findings with one root cause were first rated high side by side. This applies to the A/B script and to the name matches from the standard library. One shared cause should count once.
- Some findings sounded worse than their evidence: timings taken on an overloaded machine, crafted inputs without a real case, and faults that only occur with a GPU configured. The conditions are now stated.
- Some findings are side effects of doing what the earlier review asked: pinning to the local branch, running checkers under `aira confine`, and refusing a stale binary. The entries now say so.

## What the reviewers checked and found right

These are the reviewers' own lists. The verifiers were not given them, but confirmed several points in their own runs.

### Store and schema

- Migration 2 to 3 is one transaction including user_version (rust/aira-intel/crates/intel-store/src/schema.rs:117-160). Probe: files copied mid-transaction with 1.7 MB of uncommitted WAL reopened at version 2, then migrated cleanly with all 30,000 dst_name values correct.
- The four live indexes migrated fully: user_version 3, status ready, no empty dst_name and no empty blob_sha in any of them (read-only query).
- A ready index is not marked building or error by a sync in the same process (rust/aira-intel/crates/intel-store/src/sqlite.rs:495-545). The test covers a missing worktree and checks that queries still answer.
- Rows, base_sha and ready status are committed in one transaction, and the edges plugin runs before it opens (sqlite.rs run_base_sync), so no subprocess holds the write lock.
- Sync locks are per database, so one repository's sync no longer blocks another's (rust/aira-intel/crates/intel-store/src/sqlite.rs:265).
- Reader connections set query_only and skip migration and the journal-mode switch (rust/aira-intel/crates/intel-store/src/schema.rs:76-94).
- The base is pinned with no remote and from a detached worktree: a detached worktree with its own commit still synced to main's commit (probe).
- A stale `main` beside an active `master` resolves to master while the main checkout is on master (rust/aira-intel/crates/intel-store/src/git.rs:71-79, with a test).
- The overlay handled a committed rename and a file replaced by a directory of the same name (probe): the renamed symbol appeared only at its new path, the deleted one was gone, and the new one was found.
- Overlay cache entries are checked by mtime, size and config hash, with a content hash when the mtime is under 2 s old, so quick successive edits are not served stale (overlay.rs compute_overlay).
- A failing delta plugin in a worktree keeps the base plugin edges instead of dropping them (keep_base_edge_with_overlay).
- git runs with optional locks and terminal prompts disabled, and submodules are skipped in diff and status (git.rs).
- Invalid JSON in .aira/config is an error for sync and queries, not silently defaults (ledger.rs try_load_aira_config).
- The v2 to v3 migration test builds a real v2 table layout and checks both the immediate name-level answer and the ast-level answer after a normal sync.

### Parsing, callers and blast radius

- ExitForCode: 230 callers, 0 false, 0 missed. The 14 extra lines a plain grep gives are comments, strings and boardExitForCode. The '100% ast' claim is true (the document says 221 at an earlier commit).
- Server.evaluateAdmitQueue: 254 callers against 254 grep call lines, all honestly labelled `name`, with a note saying why. The 0 -> 248 claim holds.
- Go import aliases: explicit aliases, default package names and /vN suffixes are handled in treesitter.rs (import_spec, default_go_package_alias), and an aliased cross-package call is tested against the real SQLite store.
- Go package identity uses the directory, so build-tag variants of one function in one package are not treated as homonyms (sqlite.rs def_unit_key).
- Longest-suffix rule: an import of .../internal/codes does not match a top-level codes/ directory; tested in both directions.
- A Go package qualifier is never accepted as proof of a method call (import_target_matches_def returns false when the definition has a receiver), so no false `ast` from that route.
- Same-named Rust modules in different crates are separated, with a real-store test that would fail on a plain name match.
- Ambiguous bare-name queries are never labelled `ast`; pinned by a test.
- A two-argument generic call, decodeRespData[T](t, x), is resolved: 24 of 24.
- unresolved_name_matches, same_name_definitions and caller_note are computed before trimming, so those totals are right even when the list is cut.
- inspect splits test from production callers using both the file name and the stored is_test flag.
- Uncommitted files in a separate worktree are picked up at once (overlay_files=10 for my fixture), and languages not enabled in .aira/config are left out as configured.
- The new v3 store tests for caller resolution run on a real git repo and real SQLite, not the mock that hid the v2 defect.
- Timeouts come back as unevaluated with U_INTEL_TIMEOUT, never as an empty ok.

### Server and concurrency

- Installer exit 3 for fastest-ee and flavour-kernel is explained and fixed in v3. The cause was the old CLI's 30 s sync timeout (main.rs at 35f71fae used DEFAULT_RPC_TIMEOUT) plus one global sync lock in the v2 store. In the 06:17 install on 2026-12-25 the metrics show fastest-ee taking 65.7 s and flavour-kernel starting 32 s after it, queuing on the lock for 36.9 s, with stoner starting 30 s later. Both clients therefore gave up at 30 s with U_INTEL_TIMEOUT (exit 3) while both syncs finished ok.
- The 18:09 v3 install shows fastest-ee ok after 53.2 s and flavour-kernel ok after 6.7 s, started only once fastest-ee had finished, so no timeout occurred. The metrics show the 30 s pattern today only at 06:17, not in the 06:18, 07:02 or 07:03 rounds. I did not need the permitted extra sync run.
- Single-flight has no lost wake-up: waiters re-check in_flight and generation under the lock, and finish() changes state before notify_all (rust/aira-intel/crates/intel-server/src/backend.rs:374-394, 528-542).
- A leader that panics does not strand joiners: the guard's Drop clears in_flight and bumps the generation, and joiners then run the job themselves (rust/aira-intel/crates/intel-server/src/backend.rs:545-549, 580-591). Leader errors are cloned to joiners. From reading.
- A force sync never joins a non-force run, and run_exclusive_sync_op leaves no shareable result, so a sync that waited on an index call runs itself (rust/aira-intel/crates/intel-server/src/backend.rs:375, 435).
- A failed auto-sync thread spawn clears the slot and wakes waiters (rust/aira-intel/crates/intel-server/src/backend.rs:343-350).
- No lock is held while git or the sync itself runs, and lock order is always states then slot, so I found no deadlock.
- Inspect, docs and health are no longer blocked by sync or embed; the new server_integration test would fail if sync were put back on the 2-worker fast pool.
- Request frames are bounded at 16 MiB while being read, oversized frames are drained to a limit and then the connection is closed, and connections are capped at 128 (rust/aira-intel/crates/intel-server/src/socket.rs:90-151, 311-324).
- Stale-socket recovery and the inode check before removing the socket file are right for a normal restart; the private server restarted cleanly after SIGKILL.
- A sync killed after a complete index exists leaves that index intact, because all row changes and the ready status are in one transaction (rust/aira-intel/crates/intel-store/src/sqlite.rs:723-925). From reading.
- The server's and the store's default-branch resolution follow the same order, so auto-sync does not loop on a disagreement (rust/aira-intel/crates/intel-server/src/backend.rs:132-155, rust/aira-intel/crates/intel-store/src/git.rs:40-94).
- The Go client accepts the empty request_id in the connection-limit reply, so that message reaches the user (client.go request_id check).

### Log diagnosis

- AIRA-416 holds: `aira confine --wait` returned the job's own status for exit 0, exit 7, OOM (137) and SIGTERM (143), each three ways: plain, with --diagnose, and with --diagnose while the intel socket was unreachable (AIRA_INTEL_SOCKET pointed at a missing path). cmd/aira/confine_wait.go
- With the intel socket unreachable the diagnosis is an honest unevaluated U_INTEL_UNAVAILABLE and the wait itself does not fail. cmd/aira/confine_wait.go
- A job that exited 0 is not diagnosed by --wait --diagnose, so that path cannot invent a failure for a passed job. shouldDiagnoseConfineWait
- Both streams are loaded for a job. Of 1,418 stored failed jobs replayed, 692 normal exits gave parsed failures, 388 kills gave a kill cluster and 338 gave unevaluated; none gave ok with zero failures. source.rs resolve_in_detach_dir
- In about 65 parsed jobs I sampled and compared with the logs' own last lines, I saw no wrong first failure among the cargo, pytest, pyright and python-traceback ones; the Go exceptions are in the findings. parsers/\*
- An OOM-killed job with no output of its own reports 'killed: oom (exit 137)' first and shows aira's cap advice. diagnose.rs
- `go test -json` with a real DATA RACE: one failure, right test, right file and callee, and the rerun keeps -race. parsers/go_test.rs parse_go_test_json
- Go build errors in a test package, and Go subtests, are located correctly on real logs, with parent tests not double counted. parsers/go_test.rs
- The generic rustc-style 'file:line: error:' matcher found the real cause in both stored clippy jobs that used it. parsers/generic.rs
- The plugin result is additive: a plugin saying handled:true with no failures no longer hides built-in matches, and a test covers it. diagnose.rs
- Unevaluated reaches the CLI exit status: `aira intel diagnose` returned 3 for unparsed failed jobs. cmd/aira/intel.go
- The tests pass: cargo test -p intel-log (24 tests) and go test ./cmd/aira -run 'ConfineWait|IntelDiagnose'. The Go wait test checks scope id, exit code, terminated_by and that no log_path is sent, so it would fail against the old behaviour. cmd/aira/confine_wait_test.go

### Security and privacy

- Path guard for direct reads, observed: '../outside/x.md', an absolute path outside the worktree, a path into another repo (\~/claude/aira/README.md) and an escaping symlink all return E_ARGUMENT_INVALID (rust/aira-intel/crates/intel-tools/src/util.rs:365).
- The resolver checks the deny list on the raw, cleaned and canonical path, so a symlink to .env is refused too (tested in integration_tests.rs).
- store.dir from repo config is now resolved through the guard before the ledger disk fallback (rust/aira-intel/crates/intel-tools/src/docs.rs:591).
- Unix socket: 0600 inside a 0700 directory, seen on the live socket. Stale-socket removal checks that no daemon is listening, frames are capped, and the guard removes only its own inode (intel-server/src/socket.rs). A peer check would add little here.
- GPU is off by default in code: run_embed returns U_INTEL_UNAVAILABLE without embed_url (embed.rs). The Makefile unit sets only PATH, and the running unit's Environment property lists only PATH.
- Loopback check: the client uses fixed loopback addresses with no DNS lookup, and rejects userinfo, https and other hosts (rust/aira-intel/crates/intel-scout/src/http.rs:57).
- Telemetry: 400 recent lines of intel-metrics.jsonl contain only timestamp, repo slug, tool, op, status, times and counts. No query text or paths. It rotates at 10 MiB.
- Checker commands are built as argv with no shell, after `--`, and the job name is reduced to alphanumerics and dashes, so a file name cannot inject shell syntax (intel-tools/src/util.rs wrap_checker_argv_with_confine).
- A checker that could not start was reported as unevaluated with the reason, not as clean (observed).
- The process-group timeout test would fail against a direct-child-only kill (intel-tools/src/util.rs, process_group_timeout_kills_grandchild_holding_pipes).
- MCP inputs: unknown arguments, relative scope_dir, nulls and out-of-range budgets are refused (cmd/aira/mcp_intel.go).
- The unparsed-log fallback answers unevaluated with a tail instead of ok with 0 failures, which is the right behaviour for real logs.

### Go bridge (CLI, MCP, client)

- Absent daemon: CLI returns unevaluated, U_INTEL_UNAVAILABLE, exit 3 with a start hint; MCP sets isError=true for unevaluated replies (observed)
- Hung daemon: U_INTEL_TIMEOUT, unevaluated, exit 3 on the CLI, isError on MCP (observed, internal/intelclient/client.go Call)
- Malformed JSON, a reply cut midway, a wrong protocol number and a wrong request_id all give E_INTEL_PROTOCOL, exit 2, never a pass (observed)
- A connection closed without a reply is unevaluated, exit 3 (observed)
- partial_facts_only keeps its status, code and message in text, JSON and MCP, with exit 0 as the spec says (observed)
- Unevaluated diagnose replies keep their data, so the tail excerpt reaches the caller (observed; intel-server/src/lib.rs value_output_to_response)
- New exit codes follow the repo rule: U_INTEL_UNEVALUATED is 3 and W_INTEL_PARTIAL_FACTS is 0; the internal/codes tests pass (ran)
- Wire structs match field by field between protocol.go, rpc.rs, tools.rs and the spec for the envelope, index_state (including syncing and last_sync_error) and all request parameters, except Rust's unused scope_dir
- confine --wait --diagnose sends the exact scope id, exit code and termination reason, and keeps the job's own exit status whatever the diagnosis says (tests read and passed)
- shouldDiagnoseConfineWait also diagnoses OOM and signal kills, not only non-zero exits (cmd/aira/confine_wait.go)
- Inspect path handling keeps symbols, module paths and same-named directories intact while resolving subdirectory files (client tests passed; one subdirectory case observed)
- Git calls in intelclient scrub inherited GIT\_\* variables and disable optional locks and prompts, with a test
- The no-cgo rule holds: no import "C", the installed aira has CGO_ENABLED=0 and is statically linked, and intelclient depends only on gitcontext and gitremote inside aira
- The stale-binary guard in intel_e2e_test.go fails rather than skips for a missing or old AIRA_INTEL_BIN, and has its own test
- MCP refuses a relative scope_dir, unknown arguments and null values with E_ARGUMENT_INVALID (cmd/aira/mcp_intel.go, read)

### Evaluation

- The results doc states openly that v2's +77% embedding lift was mostly leakage, and keeps embeddings and the local LLM off. Reporting a result against one's own feature is good practice (results doc sections 2.1, 2.3, 2.4).
- The 120 cases are the same 30 commits per repo as the 2026-12-23 Arm 0 run (I matched 30/30 in all four repos), so they were not re-picked after seeing v3 results.
- The published recall tables match the stored per-case JSON, and the matched 3-repo +9.7% is correct arithmetic (17.89/16.31).
- The grep arm is deterministic: my 8 control re-runs gave identical file lists and recall. It reads the tree at parent_sha, so it has no leak of its own.
- commit:\* rows are gone from the embeddings (0 commit rows in all three embed stats), and canonicalize_vector_hit refuses commit hits (retrieval.rs).
- PreCommitEvalStore correctly blocks files, headings and names wholly absent at the parent, and relocates shifted symbols. Its test uses a real git repo and SQLite, and checks both leak and wrongful suppression (eval.rs tests).
- The per-task token table shows the losing tasks (+677.5%, +282.4%, +181.8%) and the slower wall time (927 -> 6,114 ms) instead of hiding them.
- The keep rule was committed in the plan (50731589, 02:36) hours before the benchmark ran (12:30), so 'pre-committed' is true even though the rule is weak.
- diagnose shows a token reduction on all 3 real failure logs (-36%, -47%, -93%); the T09 and T10 outputs are small through both interfaces today.
- The doc explains why grep beats the index on stoner and on test recall, and calls the two complementary.

### CI, installation and operations

- CI really gates the Rust code: fmt, clippy with -D warnings, all tests, release build and the live socket test all ran in the PR #310 log (.github/workflows/ci.yml:76-101)
- The live Go-to-Rust test cannot skip in CI: a missing, non-executable or stale AIRA_INTEL_BIN is a hard error, with a unit test for each case (cmd/aira/intel_e2e_test.go:35-52, 117-167)
- Install is fail-loud and keeps the old matched pair when the Rust build fails (Makefile:276-287, shape reproduced in scratch)
- A plain make install never runs install-ollama-service and downloads no model; it does enable aira-intel.service, which README and the guide state (Makefile:276-288)
- v2 to v3 upgrade works in place: on a simulated v2 database (137,725 edges, dst_name removed, user_version 2) the first query took 3.4 s against 1.4 s for the next, returned the same size answer with the same 15 `ast` edges as a native v3 index, and stayed `ready` (intel-store/src/schema.rs migrate)
- The migration runs in one transaction and clears code blob hashes, so the next normal sync re-parsed 871 code files and skipped 646 others without --force (rust/aira-intel/crates/intel-store/src/schema.rs:146-156)
- GGML_CUDA_ENABLE_UNIFIED_MEMORY=0 does disable the feature on ggml 0.27.0, the version installed here: upstream source parses the value; older ggml treated any value as on, so I checked. The other GGML, OLLAMA and LLAMA_ARG names I looked up exist in the installed binaries (Makefile:242-262)
- GPU URL validation rejects https, userinfo tricks, look-alike hosts, 0.0.0.0 and port 0, with tests that can fail (intel-proto/src/config.rs is_loopback_http_url)
- GPU model names are bounded and checked for blanks, padding and control characters in both the file and the environment paths (config.rs is_valid_gpu_model_name)
- Sync CPU is bounded to between 2 and 6 threads, half the cores (intel-store/src/sqlite.rs resolve_sync_threads_from)
- Sync and embed have their own worker pools, so they no longer occupy the fast query workers (intel-server/src/lib.rs dispatch_routed)
- Embedding is throttled as planned: batch 16, 50 ms between batches (rust/aira-intel/crates/intel-server/src/embed.rs:23-26)
- The results document reports the vector arm as below its own gate and keeps it off by default (docs/dev/2026-12-25-aira-intel-eval-results.md section 2.3)

### Sweep of the earlier findings

- Callers: `aira intel inspect evaluateAdmitQueue` reports 254 callers and `git grep` finds 254 call sites; the uncertain ones are labelled confidence 'name' with a note (intel-store/src/sqlite.rs edges_to)
- Unmatched preflight target gives E_NOT_FOUND, not an empty ok (impact.rs, ran with nosuch.go)
- Unparsed log with a non-zero exit code gives unevaluated, exit 3 and a tail excerpt (intel-log/src/diagnose.rs, ran)
- Go parallel test log attributes the failure to the right test; a bare `go build` error is found (go_test.rs, ran)
- Rust panic headers with a thread id are parsed (ran)
- A failing edges plugin keeps the earlier edges and records the error, with a test that would fail on the old code (rust/aira-intel/crates/intel-store/tests/store_tests.rs:2230)
- A failed sync leaves a ready index ready, and readers work during a write lock (same test)
- The base stays on the default branch when synced from a feature worktree (same test)
- Direct docs reads refuse a symlink that leaves the worktree (rust/aira-intel/crates/intel-tools/src/util.rs:365, ran)
- A slow checker is stopped at 15 s and named in a structured U_INTEL_TIMEOUT answer when run with --direct (ran)
- `aira intel status` returns the real base sha and overlay count (ran on aira and fastest-ee)
- A changed exclude_globs takes effect on the next sync without --force (ran)
- The Go-to-Rust test now fails on a missing or stale named binary (intel_e2e_test.go resolveAiraIntelBinary)
- The results document reports its own negative results: embeddings and the local LLM miss their gates and stay off, and git grep wins on stoner and on test recall

## Not covered

- **GPU and LLM paths with real models.** No model was run, no Ollama service was started or stopped, and no embedding run was timed. The figures for the local LLM, the cold-load times and the throughput were not checked.
- **The index arms of the retrieval evaluation** were not re-run, so the size of the remaining leak and the gain from a cleaned question are unknown.
- **Large syncs.** Nobody synced or upgraded a large repository. The memory finding on blobs (SEC-8) is from reading. The cause of slow queries on fastest-ee, even with a small overlay, was not found.
- **Exact callers of common method names.** Go truth came from grep and reading, not from a type checker. Python, JavaScript and TypeScript resolution was read, not demonstrated. C extraction and SCIP were not exercised.
- **A real v2 daemon or index.** Version skew was judged from the code, and the upgrade was tried on a simulated v2 index.
- **Test suites.** The full Go and Rust suites were not run. The Rust results rest on the CI log of the PR.
- **Timing.** The machine was heavily loaded (load average about 100 to 120), and the reviewers' own queries added to it. Absolute times are upper limits.
- **Checkers under `aira confine`.** Nobody observed a confined checker finish through aira-intel itself.
- **Real installation.** `make install`, `aira install` and the Ollama target were judged from the Makefile and a scratch copy.
- **Smaller gaps:** races between a path check and the read, hostile git configuration in an unpacked archive, slow regular expressions supplied by a repository, arm64, metrics rotation, cancellation over MCP, and the ruff, lint-imports and traceability log parsers against real output.
- **Side effects of the review.** Six tiny job records named `intelrevlog-*` remain in the confine store. One 0.4 MB scratch index remains in the intel cache, keyed to a review scratch repository; it was left because the reviewers were told never to delete an index. The metrics file holds the reviewers' queries.
