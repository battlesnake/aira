# aira-intel: usage, a head-to-head trial against grep, and a plan, 2026-12-29

For the owner, and for whoever builds the next stage of the feature.

## Summary

- **Agents do not use `aira intel`, and today they are right not to.** On 8 real questions, agents using intel scored 24 of 40 and agents using grep and file reads scored 34 of 40. Tokens were about equal (505,553 against 548,863). Intel took 3,386 s in total, grep 462 s.
- **Intel won no question.** It tied one (an impact question) and lost seven.
- **The largest single cause is one design fault, visible in the service's own log.** Reads share four workers, and a read whose caller has given up still runs to the end. In the trial 69 of 201 reads took longer than the client's 15 s limit; the slowest took 214 s.
- **The second cause is missing answers.** There is no "where is this used", no "what is this", no directory listing and no search by part of a name. Those are the questions that decide exploration.
- **The plan has three stages:** make it reliable and honest, build the few operations that decide "explore" and "what is", then make it visible. The trial is repeated after each stage. **A capability that does not beat grep is cut.**
- **Now, before any of that:** stop telling agents to prefer intel for lookups ([section 6](#6-what-to-stop-claiming-now)).

The owner's direction of 2026-12-29, which this plan serves: intel should be really good at exploring unfamiliar code and at "what is this" questions, and it must not rely on agents remembering to choose it.

**Status: proposed.** Nothing here is built, and this PR changes no code, guide or configuration. It does not repeat the open findings of [the v0.59 notes](2026-12-28-intel-v059-review-notes.md).

## 1. What was measured

### The trial

Eight questions on three working repositories (aira, stoner, fastest-ee), each with an answer key written from the source. One agent answered each question with `aira intel`, another with grep and file reads. A judge scored each answer from 0 to 5 against the key and checked its claims in the source.

| Kind | Questions | Score, intel | Score, grep | Tokens, intel | Tokens, grep | Seconds, intel | Seconds, grep |
|---|---|---|---|---|---|---|---|
| Explore ("how does X work end to end") | Q1, Q4, Q8 | 9 of 15 | 12 of 15 | 209,332 | 207,568 | 1,177 | 213 |
| What is ("what is X for, what are its rules") | Q3, Q6 | 5 of 10 | 8 of 10 | 102,654 | 145,294 | 475 | 102 |
| Impact ("what else must change") | Q2, Q7 | 7 of 10 | 9 of 10 | 134,792 | 127,239 | 1,372 | 101 |
| Tests ("which tests cover X") | Q5 | 3 of 5 | 5 of 5 | 58,775 | 68,762 | 362 | 46 |
| **Total** | 8 | **24 of 40** | **34 of 40** | **505,553** | **548,863** | **3,386** | **462** |

| Question | Subject | Intel | Grep |
|---|---|---|---|
| Q1 | How a session learns of unread board messages (aira) | 3 | 4 |
| Q2 | Adding a tool to the RPC enum, Rust and Go (aira) | 3 | 5 |
| Q3 | What the `LinearBackend` trait is (stoner) | 3 | 4 |
| Q4 | How a run survives a spot VM being preempted (stoner) | 3 | 4 |
| Q5 | Tests of `stage_resume_input` (stoner) | 3 | 5 |
| Q6 | What the canonical JSON module is (fastest-ee) | 2 | 4 |
| Q7 | Adding a field to `OutputFile` (fastest-ee) | 4 | 4 |
| Q8 | The path of a model call (fastest-ee) | 3 | 4 |

The intel agents ran 202 commands and the grep agents 69, as counted by the judge. The per-answer records count agent tool calls instead: 133 and 86. One tool call can hold several commands. Both counts point the same way.

The intel answers were mostly incomplete, not false: the judge found wrong claims in one of eight (Q5). The agents marked what they could not establish.

### Limits of the trial

- **One run per question and arm.** A difference of one point on one question means little. The total, and seven losses with no win, mean more.
- **One model:** Sonnet at medium effort in both arms.
- **Eight intel agents ran at once on a heavily loaded machine.** This may explain part of the stalls, so the time figures describe intel under load, not at its best. Load is normal on this machine, however, and the grep agents finished under it.
- **The aira main checkout was at an older commit than the index base,** so for the aira questions intel worked through an 84-file overlay.
- **The installed service** was built from `eddf03d4`, not from the newest master (`7285e8de`).
- **The key was wrong in one place** (Q2: only one of the three dispatch matches is exhaustive). The grep agent found that; the judge did not mark it down.

### Usage

| Source | Figure |
|---|---|
| `aira daemon verb-use`, 25 December | 1,181 `aira intel` CLI calls, from sessions building and reviewing intel itself |
| The same, 26 to 28 December, before the trial | 15 calls, as reported when the survey was sent. The trial then added to the count for 28 December. |
| The same, through the MCP tools | 0 since counting began on 25 December. The counter does count MCP intel calls (`countMCPVerbUse`), so this is a real zero. |
| The service's log, 22 to 28 December | 64 requests to the five tools against the three other working projects (stoner 24, flavour-kernel 23, fastest-ee 17). All fall on 24 and 25 December. |
| The same, `diagnose` | 1,018 requests, more than any other tool; 952 of them against aira itself |

## 2. Why agents do not use it

Eleven sessions answered a survey: eight Claude Code (five Opus 5.5, two Fable 5.2, one Sonnet 5.5) and three Antigravity (Gemini). **None had used intel in its session.** Nine knew that it existed. A reply can name several causes.

| Cause | Replies | What it asks for |
|---|---|---|
| The question was "where is this string" or "what does this known line say", and one grep answered it | 9 | Nothing. Intel should not compete here. |
| The session reads `origin/master` or a PR head through `git grep` and `git show`, and intel cannot be asked about a ref, or the session did not know | 5 | Query at a ref |
| Code reading is done by sub-agents, and the briefs did not name intel, or only one did | 4 | A line for briefs and agent definitions |
| MCP tools are loaded on demand, so the first call costs an extra round trip | 3 | A CLI form that needs no schema |
| The Antigravity session has no aira MCP server | 3 of 3 | Registration |
| Did not know that intel existed; the aira skill is not in Antigravity's list | 2 of 3 | Skill installation |
| The Antigravity sandbox blocks the service's socket, so the CLI needs a bypass each time | 2 of 3 | MCP registration, which by their account avoids it |
| Nobody says when intel beats grep | 3 | One line with the winning cases |
| JSON output costs more tokens than the answer is worth | 3 | Compact text |
| Habit | 2 | Follows from the rest |
| Fear that the index shows code which a licence rule forbids the session to read | 1 | A stated exclude list |

Three sessions tried one real question for the survey. **None of the three was better served by intel:**

- Who uses a given type: 5 KB of JSON, "callers = 0", and a note that types are not indexed. `git grep` gave the full answer in about 1 KB.
- A question to `scout`: a timeout after 9 s with the index reported as "missing". `git grep` found the line at once.
- An outline with a budget of 800 tokens: cut off at line 137, because the JSON keys are repeated for every symbol.

What respondents said they would use: callers and uses of types, the smallest set of tests for a diff, and "every reader of this field, across modules".

**Reading.** Better advertising alone would make things worse. Agents that remember to choose intel today get a slower and less complete answer. Visibility comes last in the plan for this reason.

## 3. Defects found

"Rechecked" means that the command was run again for this document, against the installed service, on 2026-12-29. The others are reported by the judge from the trial transcripts.

### Reliability and honesty

| # | Defect | Shown by |
|---|---|---|
| D1 | **Reads stall for minutes.** See below. | `aira intel inspect fastest_ee/contracts/canonical_json.py --op target --slices --budget 6000` never returned source in Q6 |
| D2 | **A reply without index information says that the index is "missing".** It is hard-coded in every failure path of `internal/intelclient/client.go` (lines 459 to 566) and is the default in the service. It is wider than timeouts. | Rechecked: `aira intel inspect PollMessages` gives `E_NOT_FOUND` with `index_state.status: "missing"` while the index is ready. So does a refused budget, and even a successful `aira intel metrics`. |
| D3 | **`--budget` does not limit the reply.** `trim_commits` (`intel-tools/src/inspect.rs`) charges a commit for its subject and author, but not for its list of files. | Rechecked: `aira --scope-dir <stoner> intel inspect run_session_resuming --slices --budget 3000` returns 115 KB with `truncated: false`. Of that, `recent_commits` is 85 KB and the source slice about 0.5 KB. |
| D4 | **The useful part comes last.** Imports are listed as callees, and commits come before the source, so the source is what a reader or a limit cuts off. | Rechecked: `aira intel inspect LinearBackend --slices --budget 3000`: 9.1 KB callees, 4.5 KB commits, 3.7 KB source |
| D5 | **Names resolve to other symbols without saying so.** | `aira intel inspect --targets PollBoard` lists a test fake before the real method; `MsgPoll` resolves to `runMsgPoll` and unrelated symbols |
| D6 | **A name that intel's own outline prints is not accepted.** | Rechecked: `aira intel inspect "rust/aira-intel/crates/intel-server/src/lib.rs::IntelServer.execute_tool"` gives `E_NOT_FOUND`. `file:1-60` gives `E_NOT_FOUND` too; in a batch the judge saw it return nothing and no error. |
| D7 | **A ledger entry that exists is "not found".** | Rechecked: `aira --scope-dir <stoner> intel docs --op ledger --ids DL-547`, although `docs/decisions/entries/DL-547.md` exists |
| D8 | **`scout` without a language model returns unrelated citations.** | 13 of 13 trial calls came back `partial_facts_only`. For the canonical JSON question it cited a benchmark; it never named the right file. |

**D1 in detail.** The judge could not say why reads stalled. The log (`intel-metrics.jsonl`) shows this for the trial, 22:52 to 23:07 UTC on 28 December:

- 201 read requests (inspect, docs, impact). 69 took more than 15 s, the client's limit. The log records 68 of those as `ok`, although a client with the default limit had already gone. The median was 1.8 s and the worst case 214 s.
- About 40 reads were in progress at the peak (the log has one-second resolution). The pool for reads has four workers (`default_fast_workers`, 2 to 4).
- By reading: reads enter the pool without a time limit, and nothing cancels a request when its client disconnects (`intel-server/src/lib.rs`, `dispatch_routed`; `pool.rs`, `execute`).

So the pile-up feeds itself: a request times out, the agent retries, and the abandoned request still takes a worker later. `scout`, `sync` and `embed` have their own pools, so they did not hold the read workers. `status` runs outside the pools and stays "ready" during a stall. What made the first reads slow is **not established**. Candidates are the machine's load, and building the overlay of changed files for each request.

### Missing capabilities

| # | Missing | Shown by |
|---|---|---|
| M1 | **Where a type, enum variant, field or constructor is used** | `aira intel inspect ToolName --op symbol --slices` lists imports as callers and none of the `match` sites; `inspect OutputFile --slices` lists no production constructor |
| M2 | **Doc comments and module docstrings.** All of Q6 is answered in the first 30 lines of one file. | `aira intel inspect fastest_ee/contracts/canonical_json.py --op outline` gives names and signatures only |
| M3 | **A directory listing** | Rechecked: `aira intel inspect internal/core --op outline` gives `E_NOT_FOUND`. Agents guessed file names; several guesses were wrong. |
| M4 | **Search by part of a name,** or nearest names when nothing matches | Rechecked: `aira intel inspect PollMessages` gives `E_NOT_FOUND` and no suggestion |
| M5 | **A call path between two functions** | `callers` is empty for `run_session_preemptible`, with the note to use `git grep` |
| M6 | **Tests by resolved call.** Most are matched by name only, so a sibling (`stage_resume`) was counted as `stage_resume_input`, and one test file was missed. | The Q5 answer; `tests` is empty for `newest_verified_or_fatal` |
| M7 | **Search by literal key or wire string.** Links between languages and through JSON are strings, not symbols. | Q2 (Go constants that mirror the Rust enum) and Q7 (the keys `relpath`, `size`, `sha256`) |

### Discoverability and form

| # | Defect | Shown by |
|---|---|---|
| F1 | The maximum budget (8,192) appears only in the refusal, and the default of 500 is too small to be useful | Rechecked: `aira intel inspect cmd/aira/intel.go --op outline --budget 12000`; `inspect ToolName --op symbol --slices` is cut at 500 |
| F2 | The usage line calls the target optional, and the warning recommends `names=[...]`, which is then refused | Rechecked: `aira intel inspect --op symbol --names ToolName --slices` |
| F3 | Source has no line numbers, so every citation needs counting | The answers to Q4 |
| F4 | A batch reply has another shape than a single one; `docs --op search` returns headings without text | `inspect --targets a,b`; `docs --op search --query ...` |

### Shared causes, and the design change for each

| Group | Closes | Design change | What it deletes |
|---|---|---|---|
| A. A request outlives its caller | D1 | Each request carries a deadline. Queued work past it is dropped, running work stops at the next check. | Abandoned work. No larger pool is needed first. |
| B. An unknown is stored as a value | D2 | `index_state` is absent unless the index was looked at | The "missing" default in both programs |
| C. Size is estimated per part before the reply is written | D3, D4, F1 | One writer adds parts in a fixed order and measures the bytes it writes | The cost estimate per part, commits and imports in the default reply |
| D. Names are matched by similarity | D5, D6, D7, M6 | One resolver with one name format, the one that intel prints. Several matches are a refusal with a list, as AIRA does elsewhere. | Silent similarity matches |
| E. The index holds calls, not references | M1, M5, M6 | Store every use of a name with its kind (call, type, match arm, constructor, import) | The separate treatment of imports, and tests matched by name |

## 4. The plan

### Simplify first

**The from-scratch minimum** for "explore" and "what is": a list of files with their one-line doc comment, a search over names, one reply that explains a symbol, and a list of its uses. No language model, no embeddings and no ledger are needed. The present feature has five tools with about 15 operations and lacks three of those four.

**Candidates for removal.** The trial shows no value for these; it does not prove that they have none.

| Operation | Evidence | Proposal |
|---|---|---|
| `scout` without a language model | No useful result in the trial: 13 of 13 partial, with unrelated citations | **Remove, or refuse with `unevaluated`.** Do this in WP-2. |
| `scout` with a language model, and `embed` | Not tested. No model is configured. `intel-scout` is the third-largest crate (about 7,600 lines). | Owner decides. Remove unless it wins explore questions in a re-test with a model configured. |
| `docs --op ledger` | Its one call in the trial failed on an existing entry | Fix the lookup in WP-5, or remove |
| `docs --op map` | Two successful calls, but it gives totals, not a way into the code | Replace by the directory outline (WP-7) |
| `impact --op query_structured`, `pr_snapshot`, `docs --op index_hint` | Not called in the trial, whose questions did not need them. The whole log has 9, 8 and 0 calls. `jq`, `git` and `gh` do the same. | Remove unless a user is named |
| `impact --op diff_diagnostics` | Not called in the trial; 4 calls in the log | Keep only if a gate uses it |
| `recent_commits` in `inspect` | 85 of 115 KB in D3; the judge mentions it only as bulk | Remove from the default reply (WP-3) |

**Keep, not judged here:** `diagnose` (no trial question needed it, and it is the most called tool, wired into `aira confine --wait --diagnose`) and `impact --op preflight` (two successful calls; two survey replies want its test selection).

**No new tool.** `explain` becomes the default reply of `inspect` and replaces the present one. The directory outline is the present `outline` with a directory. Only `find`, `refs` and `path` are new operations.

### Stage 1: reliability and honesty

| WP | Work | Acceptance test |
|---|---|---|
| WP-1 Stalls (D1) | Give every request a deadline from the client. Drop queued work past it, stop running work at the next check, and answer "busy" at once when the queue is too long to meet it. Log queue time and run time separately. Show the queue length in `status`. Then find out why single reads are slow, using that log. | Eight clients replay the 201 reads of the trial against the three repositories, on a machine kept at full CPU load: no reply later than 5 s, 95% within 2 s, and no work running for a client that has gone. A test that disconnects a client during a read shows the worker free within 1 s. |
| WP-2 Unknown is not "missing" (D2, D8) | Leave out `index_state` when the index was not looked at. A timeout says how long it waited and whether the service answers a ping. `scout` without a model answers `unevaluated` or is removed. | For timeout, refused connection, bad argument and unknown name against a ready index, no reply contains "missing". A repository that was never indexed still says "missing". Both tests fail on today's code. |
| WP-3 `--budget` is a hard limit (D3, F1) | One writer that measures its output. Default 2,000 tokens; the range is in the usage line. Remove commits from the default reply. | For 200 symbols of each repository and budgets of 500, 2,000 and 8,192: the whole reply, envelope included, is never over 4 bytes per budget token, and `truncated` is true exactly when something was left out. |
| WP-4 Order of the reply (D4) | Definition and source, then calls and uses, then tests. Imports are not callees. | At a budget of 1,000, `inspect` on 50 functions under 40 lines returns the complete source for all 50, and no import is listed as a callee. |
| WP-5 Exact names (D5, D6, D7) | One resolver. An exact match wins, production before tests. Several matches: refuse and list them. No match: `E_NOT_FOUND` with the nearest names. Accept every name and `file:start-end` form that intel prints. | Every name printed by `outline` for the three repositories resolves to that same symbol. `PollBoard` gives the store method first. `DL-547` is found in stoner. |

**Stop and re-test here** (section 5). If WP-1 cannot be met, do not start stage 2.

### Stage 2: the capabilities that decide "explore" and "what is"

In this order, because each makes the next more useful.

| WP | Work | Acceptance test |
|---|---|---|
| WP-6 `explain` as the default of `inspect` (M2) | One reply for a symbol or file: the doc comment word for word, the definition with required and defaulted members, implementors (production apart from tests), where it is constructed or selected, main callers | One call on `canonical_json.py` contains the purpose, the three profiles with their options, and the rule against changing one. One call on `LinearBackend` names `Cpu`, `DeviceOperator` and `MgpuDeviceOperator`. Each within 2,000 tokens. |
| WP-7 Docs in `outline`, and `outline` of a directory (M2, M3) | The first paragraph of the doc comment per symbol; for a directory, each file with its one-line doc and main symbols | `outline internal/core` and `outline crates/fs-ckpt-supervisor/src` list every source file within 4,000 tokens, or say how many were left out |
| WP-8 `find`: search names and strings (M4, M7) | Part of a name, prefix or regular expression over symbols; and exact strings and dictionary keys | `find hook` in aira lists `runMsgHookCheck`. `find '"aira_scout"'` lists both the Rust and the Go side. |
| WP-9 `refs`: every use (M1) | Uses of functions, types, variants, fields and constructors with `path:line` and one line of source, grouped by kind, production apart from tests. For an enum: each `match`, and whether it has a wildcard arm, or that this is not established. | `refs ToolName` lists the three matches in `intel-server/src/lib.rs` and says that two have a wildcard. `refs OutputFile` lists the construction sites in `pod_dispatch.py`, `cas.py` and `local.py`. On 50 symbols per language, no production use that `git grep -w` finds is absent, unless it is among the other places with the name. A use is matched by import and name, from the text without a compiler: a place is a use, or it is one of the other places with the name; that it is no use is never said, for that would take the types of the whole program. |
| WP-10 `path <from> <to>`: call chain (M5) | A chain over resolved calls, with `path:line` for each step. A step that is a guess is marked. Crossing a process boundary by a known route or verb comes second, and only if the re-test shows the need. | From `runMsgHookCheck` it reaches the request builder; from the daemon's handler it reaches `MatchMessageWithFilters`. The gap between the two processes is stated, not hidden. |
| WP-11 Tests by resolved call (M6) | Direct calls, and calls through one helper, with test name and line. Name matches go in a separate list. | For `stage_resume_input`: all four test files, and no call of `stage_resume` counted as coverage |
| WP-12 `--rev <ref>` | Answer from `origin/master` or a PR head without a checkout. The index is already keyed by blob, so only the file list differs. | For 50 symbols, `--rev X` in any worktree gives the same answer as a clean checkout of X |
| WP-13 Compact text (F3, F4) | Text by default on the CLI, source lines prefixed `path:line`, one shape for single and batch replies; `--json` stays | The outline of a file costs at most a quarter of the tokens of today's JSON, and any line can be cited without counting |
| WP-14 Exclude list | `exclude_globs` in `.aira/config` exists. Make it hold for every operation, including direct file reads, changed files and `--rev`. Document it in the agent guide, not only in the long guide. | With `lib/**` excluded, no operation returns a path, name or line from `lib/`, committed or changed. The reply says that the path is excluded, not that it was not found. |

### Stage 3: reach agents without relying on memory

Only for capabilities that have passed their re-test.

| WP | Work | Acceptance test |
|---|---|---|
| WP-15 Guide recipe | `aira skill guide intel` opens with one recipe of at most five lines: outline the directory, find the name, explain it, list uses, follow the path. Then when not to use intel: known strings and known lines. | An agent given only this section answers three new explore questions without an `E_ARGUMENT_INVALID` |
| WP-16 One line for briefs | A "when to use" sentence that names only the winning cases. Put it into the agent definitions and brief templates that do code reading, because sub-agents do most of it. | Ten sub-agent runs with explore tasks and that line: at least seven use intel without being asked |
| WP-17 One CLI form | `aira intel <name or path>` means `explain`. No schema load is needed, so it works in every harness. | It works from Claude Code, Codex, OpenCode and Antigravity |
| WP-18 Antigravity | Register the aira MCP server, and install the skill where Antigravity lists it. No code in `cmd/`, `internal/install` or `install.sh` was found that registers the MCP server with any harness. | A new Antigravity session lists the aira skill and the intel tools, and calls one without a sandbox bypass |

**The check on the owner's direction** is unprompted use: `aira daemon verb-use`, leaving out sessions that work on intel itself. If the count is still near zero two weeks after stage 3, ask why again before building more. A hint at the moment of a broad grep (one respondent asked for it) is the next step to consider then. It is not in the plan now, because a hint towards a slower answer does harm.

## 5. The re-test

**Result of the 2027-01-01 re-test** (16 questions, two runs per arm): intel first scored the same as grep and reads (80.1 % against 80.8 % of key points) and cost more calls and output tokens; the prefer-intel guidance was then removed. Method, table and caveats: [docs/dev/2027-01-01-intel-retest-results.md](../dev/2027-01-01-intel-retest-results.md).

**After each stage,** run the same 8 questions plus 8 new ones. The new ones are written before the stage is built, by someone who does not build it, with keys checked against the source. Four are "explore" and four "what is". Correct the Q2 key first.

**The bar, per question kind.** Intel must have:

1. a **higher score** than grep, for "explore" and for "what is";
2. **no more tokens** than grep;
3. **no more than twice the time** of grep.

With the figures of this trial, that would mean: for explore, over 12 of 15, at most 207,568 tokens and 426 s; for "what is", over 8 of 10, at most 145,294 tokens and 204 s. The grep arm is run again each time, so the limits come from the same day and the same load.

**What happens then:**

- **After stage 1** the bar is not expected to be met. This run must show that no answer was lost to a stall, and how much of the gap was stalls and how much missing capabilities.
- **After stage 2** the bar decides. **A capability that misses it is cut,** not tuned for another round. For operations that serve both kinds, look at the transcripts: an operation that no better answer used is cut.
- **After stage 3** agents are not told which tool to use. The result must hold, and intel must have been chosen.
- **Impact and tests** have the same bar for `refs` and WP-11: if they do not beat grep on those questions, the guide does not recommend them there.

**Method.** At least two runs per question and arm, because one run cannot separate one point from chance. Both arms run at the same time under the same load, at most four agents at once, with a separate run of eight intel agents for load. The judge does not see which arm wrote an answer. The checkout, the index base and the service build are recorded and are the same commit.

## 6. What to stop claiming now

Until a capability has passed the bar:

- **`CLAUDE.md`, "Hard engineering rules"** (lines 100 to 103): "Prefer AIRA's code-intelligence MCP tools ... over multi-turn grep/sed/log-slicing when exploring code, specs, blast radius, or test failures". Take exploring, specs and blast radius out. Suggested text: "`aira intel` is available for code questions. For exploring code and for lookups, grep and file reads are the better tools today (`docs/plans/2026-12-29-intel-usage-trial-and-plan.md`)." Failure logs (`aira_diagnose`) were not tested; they can stay as an option.
- **The agent guide** (`aira skill guide intel`, from `internal/core/skill.go`): it says that the tools "cover exploration" and calls `scout` "hybrid retrieval plus verified brief". Say that intel does not list uses of types, that without a model `scout` gives no useful answer, and that the budget is 500 by default and 8,192 at most.
- **`docs/guide/code-intel.md` and `README.md`:** "token-budgeted answers" is not true until WP-3.
- **Other projects' `CLAUDE.md` files:** fastest-ee (line 13) and stoner (lines 35 to 42) both tell agents to prefer intel. Tell their coordinators the result; the change is theirs to make.

These are small text changes for a separate PR, and they need not wait for stage 1.

## 7. Decisions for the owner

1. **Who builds it.** Intel is another model's work in progress, and the standing rule is notes, not changes. This plan needs an owner decision before anybody starts.
2. **Remove `scout` and `embed`,** or give them one trial with a model configured?
3. **Is "cut if it does not win" accepted** for `find`, `refs` and `path` as well, after they have been built?

## Not covered

- **The survey** reached sessions active on one evening. Most coordinate; the sub-agents that read the code were not asked. No Codex or OpenCode session replied.
- **Why single reads are slow** under load (WP-1 finds out).
- **`diagnose`, `diff_diagnostics`, `pr_snapshot` and `query_structured`** were not judged by any question.
- **The trial transcripts** were not read again for this document. Defects without "rechecked" rest on the judge's report.
