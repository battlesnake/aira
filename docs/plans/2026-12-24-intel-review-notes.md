# Notes for the code-intelligence v2 work: review of the committed code, 2026-12-24

These are notes, not changes. They are addressed to whoever carries `feat/aira-intel-v2` (currently the Gemini session) and to the owner.

- **Nothing was changed.** The review read the committed tree (up to 00cab685) only. It did not open the v2 worktree, build, index, query with a model, or start, stop or reconfigure any service.
- **Nothing here is scheduled.** The architecture plan of the same date leaves all intel code, services, config and guidance untouched. What to fix, keep or drop is for the v2 work and the owner.
- **Work in progress was not seen.** Some of this may already be fixed in uncommitted v2 work. Each finding says whether the written v2 plan covers it.
- Nine reviewers, each followed by a verifier: 90 findings, 88 confirmed, 2 plausible. Almost all rest on code reading and were not reproduced.

## The issues most worth checking first

- 1. 'Who calls this' is wrong, and says ok. Go method calls and cross-package calls are stored in a form the lookup never matches. Reported on this repo: 703 of 722 uniquely named Go methods that have call sites return no callers. I confirmed the exact-match lookup in the code. An agent can break callers it was told do not exist, and CLAUDE.md tells agents to prefer this tool over grep. (IDX-1, SURF-1, N1, SURF-3)
- 2. Nothing shows the feature helps. There is no measurement of agent turns, tokens or correctness, and no recorded use by working agents in a short two-day window. All three gates in the evaluation report failed or were held. The +77% embedding result falls to about +5% once the leaked answer file is excluded (reported). (N2, N3, N4, N5, N6)
- 3. Ordinary queries can take the index offline for a whole repository. A read from any worktree on another commit moves the shared index to that worktree's branch, and every query is refused meanwhile. If the sync is interrupted, the index stays unusable until someone syncs by hand. (ARCH-1, IDX-2, IDX-3, PROTO-3, SURF-2, OPS-1, OPS-2, T4)
- 4. A query advertised as read-only can run commands chosen by the repository. Plugins and checkers come from the queried worktree's .aira/config and run in the daemon, outside the agent's permission checks and `aira confine`. A cloned repo or an unreviewed branch is enough. This was traced in code, not demonstrated. (SEC-1, LOG-7, SEC-5, ARCH-7, OPS-4)
- 5. Failed checks are reported as clean. A checker that never started gives ok with no findings. A plugin failure during sync deletes all stored plugin edges with no warning, because the code turns every failure into an empty list. This breaks AIRA's own rule that 'not established' is not a pass. (PROTO-1, T3, IDX-6, SURF-3)
- 6. Failure diagnosis rarely diagnoses. For failed detached jobs, `--wait --diagnose` sends stderr, while test tools print failures to stdout. In an approximate replay of 1,328 real failed jobs, 85 (about 6%) gave a result from the stream sent and 563 only from the stream not sent. Memory kills are not mentioned, and current Rust panic text is not recognised. (LOG-1, LOG-2, LOG-3, PROTO-2, SURF-4)
- 7. File reads can leave the worktree and return secrets. '..' in an absolute path and symlinks both escape, .env-type files are not refused, and redaction misses common shapes such as AWS_SECRET_ACCESS_KEY, JSON-quoted keys and database URLs. The daemon does the reading, so the agent's own read restrictions do not apply. (SEC-2, SEC-3, SEC-4, T5)
- 8. The Rust half has no safety net. About 45,000 lines, tests included, are not built, linted or tested by any hook or CI job, and the one Go-to-Rust test skips silently. The installer also continues after a failed Rust build, and nothing detects that the two binaries differ. (ARCH-3, ARCH-4, ARCH-5, PROTO-6, T1, T2)

## Findings

Each entry gives the evidence and the failure it leads to. "One possible fix" is the reviewer's suggestion only.

### Architecture

#### ARCH-1: The shared base index follows whichever worktree last asked, so many worktrees keep rebuilding it and block each other

- Severity: high (confirmed). Covered by the v2 plan: partly.
- Evidence: rust/aira-intel/crates/intel-server/src/backend.rs:1055-1071 (HEAD lookup and sync scope are the caller's worktree); backend.rs:91-133 (syncs when base != caller HEAD, or overlay_files >= 25); intel-store/src/sqlite.rs:385-413 (status set to building before the work); sqlite.rs:457-458 (indexes the caller worktree's HEAD and ls-tree); sqlite.rs:818-838 (every query refuses unless status is ready). `git worktree list` counts 195 lines for fastest-ee.
- Failure: Sessions A and B work in two fastest-ee worktrees on different branches. A's inspect re-bases the index to A's branch, and B's queries return U_INTEL_INDEX_BUILDING meanwhile. Two minutes later B's query re-bases it to B's branch. This repeats all day.
- One possible fix: Pin the base to one ref per repo, the default branch tip, read from the common dir and never from the caller's worktree. Trigger a sync only when that ref moves, and drop the overlay-count trigger. Keep serving the old base while a sync runs: the write is already one transaction, so the building status is needed only for the first build.

#### ARCH-2: Jobs that last minutes run as one blocking request, so clients time out while the job continues and holds worker threads

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: internal/intelclient/client.go:25 (15 s) and :200-205; cmd/aira/intel.go:591-648 (sync and embed use the default client); rust/aira-intel/src/main.rs:20-21 (30 s, embed 300 s); internal/install/registry.go:324-327 (a failed sync skips embed); intel-server/src/lib.rs:233-260 (sync on fast_pool, embed on scout_pool, no timeout or cancel); pool.rs test (fast pool is 2 to 4 threads); sqlite.rs:174,390-393 (one sync_lock for all repos).
- Failure: On a fresh install the user sees 'aira-intel sync failed' for repos that are in fact indexing, and embedding is skipped. A fourth sync or a slow diff_diagnostics call then takes the last fast thread, and all inspect and docs calls wait for minutes.
- One possible fix: Make sync and embed start-and-return: the daemon runs one background job per repo on its own thread, a second request joins it, and `intel status` reports progress. Use a lock per database instead of one global lock. That removes the per-tool timeouts and keeps the fast pool for reads only.

#### ARCH-4: No automated check builds, lints or tests the 45,000 lines of Rust, and the Go-to-Rust test skips silently

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: .github/workflows/ci.yml:26-74 (only Go make targets); Makefile:154-157 (ci-steps has no Rust target); Makefile:270-275 (test-intel and clippy-intel exist, nothing calls them); .githooks has no mention of intel; cmd/aira/intel_e2e_test.go:29-40 (skips when no binary is built, otherwise uses whatever is in target/release, then target/debug).
- Failure: A change to intel-proto renames a field. `make ci` is green because the e2e test runs yesterday's target/release binary, CI is green because the test is skipped, and the break appears at the next install, where ARCH-3 can hide it.
- One possible fix: Add one CI job that runs clippy-intel, test-intel, build-intel and then the Go e2e test with AIRA_INTEL_BIN set, plus a pre-push step that runs only when rust/, internal/intelclient or cmd/aira/*intel* changed. Keep it out of the plain Go `make ci` path if speed matters. Have the e2e test fail when the binary is older than the Rust sources.

#### ARCH-3: `make install` hides a failed Rust build and restarts the old daemon next to the new aira

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: Makefile:261-268 (`$(MAKE) install-intel; \ if command -v systemctl ...`). No SHELLFLAGS or ONESHELL is set in the Makefile. install.sh:32 runs this target by default.
- Failure: On a machine without cargo, or when the crate fails to compile, install.sh exits 0. The new aira is installed first, the service is restarted on the previous aira-intel (or on a missing file, with Restart=always every 2 s), and the user is told nothing except scrolled-past compiler output.
- One possible fix: Start the recipe with `set -e`, or make the steps prerequisites. Build both binaries before installing either, so a failure leaves the old matched pair in place. If cargo is absent, say so and continue as --no-intel.

#### ARCH-5: The Go and Rust halves have no version handshake, and releases ship only the Go half

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/Cargo.toml:27 (version 0.1.0, the same at tag v0.55); internal/intelclient/protocol.go:10 (protocol 1); docs/specs/aira-intel-protocol-v1.md:3-4 (v1.1 fields added under protocol 1); intel-proto/src/tools.rs:27-43 (InspectParams accepts unknown fields); .github/workflows/release.yml:76-83; Makefile:277-284 (dist-intel builds the host architecture only). `gh release view v0.57` lists only the aira-linux-amd64 and arm64 files plus README.
- Failure: After a masked build failure (ARCH-3), a caller sends inspect with target=a.go and targets=[b.go,c.go] to a pre-v2 daemon. It ignores targets and returns status ok for a.go only, with no hint that two files were dropped.
- One possible fix: Stamp the git commit into both binaries at build time, return it in every response, and have Go answer 'unevaluated: daemon is from build X, restart it' when they differ. That also makes the frozen protocol version unnecessary, since the two always ship together. Reject unknown params in Rust. Publish aira-intel for both architectures from release.yml using the musl targets, and install the pair together.

#### ARCH-6: Go re-implements the whole intel config validator but never uses the config, so an intel typo breaks all of aira

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: internal/app/intel_config.go:1-396 plus 262 test lines; internal/app/project.go:918-922, 1080, 1138 (part of loading any project config). Outside project.go and intel_config.go, no non-test Go code reads IntelConfig; internal/install/registry.go:339-356 re-parses embed_url with its own struct. The Rust counterpart is intel-proto/src/config.rs:35-151.
- Failure: Someone adds a new intel.gpu key supported by a newer aira-intel. The installed Go aira now returns E_CONFIG_INVALID when loading the project, so claims, tickets and leases stop working in that repo because of an optional search feature.
- One possible fix: In Go, keep `intel` as an opaque json.RawMessage and check only that it is a JSON object. Let aira-intel be the only validator and report problems through `aira intel doctor`. This deletes about 650 Go lines including tests, and the embed_url peek in the installer can go too once the daemon decides whether to embed.

#### ARCH-7: Linters and repo plugins run inside the daemon's own 2 GB memory limit instead of under aira confine

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: Makefile:207-218 (MemoryMax=2G, no Slice or OOMPolicy line); intel-tools/src/impact.rs:874-884 (runs the configured checker as a direct child, 15 s limit); impact.rs:566-640 (runs each checker on the worktree and again on staged base files); intel-tools/src/util.rs:484-506 (on timeout kills only the direct child, then joins the pipe readers); internal/intelclient/client.go:25. fastest-ee's .aira/config sets the checkers pyright and ruff.
- Failure: An agent runs diff_diagnostics in fastest-ee. pyright passes 2 GB, the kernel kills it, systemd stops aira-intel, and every session's code queries fail until the restart. In the milder case the client times out at 15 s while pyright keeps a fast-pool thread busy.
- One possible fix: Move command execution out of the daemon. Have Go run the configured checkers through its existing confine path and send the output to aira-intel for the base-versus-head comparison. If they stay in Rust, launch them as `aira confine -- <checker>` in their own process group and kill the group on timeout.

#### ARCH-8: The nine-crate split mirrors who built what, not real boundaries, and has produced diverging copies

- Severity: medium (confirmed). Covered by the v2 plan: partly.
- Evidence: docs/plans/2026-12-21-aira-code-intel-swarm-plan.md:234-288 (crates assigned per parallel worker). is_test_path in intel-log/src/parsers/mod.rs:169, intel-parse/src/treesitter.rs:1334, intel-tools/src/util.rs:192 and backend.rs:1613. Subprocess runners in intel-log/src/plugin.rs:24, intel-log/src/source.rs:308, intel-store/src/overlay.rs:154 and intel-tools/src/util.rs:428. extract_ledger_ids in backend.rs:1625, intel-store/src/git.rs:303 and intel-scout/src/retrieval.rs:855. Config loaders in intel-store/src/ledger.rs:22, intel-tools/src/util.rs:72 and backend.rs:913,941. Stub backend at backend.rs:556-795.
- Failure: Someone fixes test detection for a new layout in one copy. Symbols are then flagged one way in the index and grouped another way in the inspect answer, and the eval harness counts test recall by a third rule.
- One possible fix: Collapse to one library crate plus a thin main, with modules index, query, logs, scout, server and types. Keep one copy each of: run a subprocess, call git, load config, classify a path, extract ledger IDs. Delete WorkspaceBackend, the stubs, and traits with a single implementation. Build-time effect of merging was not measured.

#### ARCH-9: Every tool parameter is written by hand in about eight places, with two overlapping command-line tools

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/src/main.rs (1,263 non-test lines, 16 subcommands); cmd/aira/intel.go (741); cmd/aira/mcp_intel.go (470); internal/intelclient/protocol.go:107-178; intel-proto/src/tools.rs; internal/core/skill.go:434-444; docs/specs/aira-intel-protocol-v1.md; docs/guide/code-intel.md; cmd/aira/main.go:198 (intel is handled before core dispatch).
- Failure: Adding one optional field needs coordinated edits in both languages, both CLIs, the MCP schema, the skill text, the spec and the guide. A missed Go struct field is not an error: the value is simply never sent.
- One possible fix: Describe the five tools once in a Go table (name, parameters, types, enums, help) and drive the CLI, MCP schema and skill text from it, passing the parameters through as raw JSON. Rust stays the only place that interprets them. Cut the aira-intel command line to `serve`, `eval` and one raw `call <tool> <json>`. Let Go supply ledger validity, or share test fixtures between the two parsers.

#### ARCH-10: The local-LLM layer and several unused switches ship ahead of the evaluation meant to justify them

- Severity: low (confirmed). Covered by the v2 plan: partly.
- Evidence: intel-scout has 3,794 non-test lines (including a hand-written HTTP client in http.rs) and intel-verify 821; intel-server/src/embed.rs is about 410 non-test lines. The .aira/config files of aira, fastest-ee, stoner and flavour-kernel have no intel.gpu block. v2 plan section 5.2 (the LLM must beat embeddings before default use). intel.gpu.vram_budget: effective_vram_budget (config.rs:371) is called only from a test, while the spec says it is passed to `aira confine --vram`. AutoStart (client.go:509-560) is enabled only in client_test.go.
- Failure: A user sets vram_budget to 6G to protect the desktop and runs the printed gpu-cmd. It still requests the built-in 9G, because the command never reads the config.
- One possible fix: Delete vram_budget, the auto-start code and gpu-cmd now, leaving a documented llama-server command. Keep retrieval and embeddings. Put the LLM loop and verifier behind a build feature that is off by default, and delete them if the LLM arm fails its gate.

### Protocol and contract

#### PROTO-1: Checker and plugin failures come back as status "ok", exit 0, with empty findings

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-tools/src/impact.rs:577 (checkers_run.push before the checker runs), :588-594 (failure becomes a warning, then continue), :538-553 (no checkers configured returns Ok), :883-912 (spawn failure, timeout and non-zero exit all return Err(String)); impact.rs preflight impact-plugin Err branch pushes "impact plugin warning"; rust/aira-intel/crates/intel-store/src/overlay.rs:154-251 (run_edges_plugin returns an empty Vec on spawn failure, timeout, non-zero exit or bad JSON lines); rust/aira-intel/crates/intel-store/src/sqlite.rs:758-783 (deletes all plugin edges, inserts that Vec, marks the index ready and complete); docs/specs/aira-intel-protocol-v1.md section 3.4
- Failure: pyright takes over 15 s, or is not on the systemd unit's PATH. An agent calls aira_impact diff_diagnostics and gets ok=true, checkers_run=["pyright"], new_findings=[]. It concludes the change adds no type errors and merges. Separately, a syntax error in scripts/intel_edges_plugin.py during a background sync removes every mesh and contract edge, and preflight then reports a small blast radius as complete.
- One possible fix: Replace checkers_run: string[] with checkers: [{name, outcome: ran|failed|timed_out|skipped, detail}] and derive the envelope from it: any checker that did not run gives unevaluated, or partial_facts_only when others ran. Return unevaluated when no checkers are configured. Make run_edges_plugin return a Result; on failure keep the previous plugin edges and record the failure in index_state.

#### PROTO-2: aira_diagnose reports "ok, 0 failures" for logs it did not understand, reads only stderr on the CLI path, and --wait --diagnose does not print the diagnosis

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-log/src/diagnose.rs:106-155 (total_failures = raw_failures.len(), returned Ok whatever was recognised); rust/aira-intel/crates/intel-log/src/parsers/mod.rs:65-83 (no match leaves tools empty and sets no warning); cmd/aira/intel.go:505-513 (job name resolved to StderrPath only); internal/runner/confine_wait.go:49-70 (failed job prefers any non-empty stderr); rust/aira-intel/crates/intel-log/src/source.rs:381 (log_path wins, job_name ignored) versus :230-244 (the job_name path reads both streams); cmd/aira/confine_wait.go:140-147 (text mode prints only status and elapsed)
- Failure: A confined `make ci` fails in go test. stdout holds the FAIL lines and stderr holds only make's error line. `aira confine --wait ci --diagnose` parses stderr, matches nothing, and prints "diagnose=ok" for a job that exited non-zero.
- One possible fix: Return unevaluated (U_INTEL_UNEVALUATED, "no known failure format recognised") plus the last lines of the log when no parser matched; add the job's exit code to the request so that zero failures with a non-zero exit can never be ok. Delete the stderr resolution in intel.go and the LogPath argument in runConfineWaitDiagnose, and send only the scope id. Print the clusters and rerun commands in text mode.

#### PROTO-3: Every sync takes the whole index offline, and an interrupted sync leaves it "building" indefinitely

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-store/src/sqlite.rs:402-414 (commits status=building, complete=false before any work), :599-785 (all data changes sit in one transaction), :431-442 (any error sets status=error, complete=false although the old rows are untouched), :831-836 and rust/aira-intel/crates/intel-tools/src/util.rs:91-118 (queries refuse unless complete); rust/aira-intel/crates/intel-server/src/backend.rs:102-104 (auto-sync only fires when the index is complete), :181-186 (auto-sync runs on a detached thread); rust/aira-intel/crates/intel-server/src/socket.rs:352-361 (shutdown joins connections and pools, not the auto-sync thread); Makefile install-intel-service (restarts the service on each install)
- Failure: A query triggers a background sync on a large repo and the service is restarted during it. From then on every agent on every worktree gets "base index build is still in progress" and waits or falls back to grep, until someone runs `aira intel sync` by hand.
- One possible fix: Delete the pre-sync status write. Keep build progress in memory as a separate field (refreshing: true) and let readers use the last committed index. Return INDEX_BUILDING only when no complete index has ever existed. On error, record last_sync_error and leave the ready state alone. This removes the persisted building state and with it the blackout, the stuck state and the error poisoning.

#### PROTO-4: No server deadline or cancellation, and client timeouts far shorter than the work

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: internal/intelclient/client.go:26,228-231 (15 s for every tool, including sync, index and embed); rust/aira-intel/src/main.rs:20-21 (30 s, 300 s for embed); rust/aira-intel/crates/intel-tools/src/impact.rs:32 (15 s per checker, run for head and again for base); rust/aira-intel/crates/intel-server/src/lib.rs:251-261 (fast pool, no timeout; also runs Sync and Index); rust/aira-intel/crates/intel-server/src/pool.rs:26 (2 to 4 workers), :80 (unbounded queue); rust/aira-intel/crates/intel-server/src/socket.rs:375-384 (disconnect is noticed only when writing the reply); internal/install/registry.go:324-327; ~/.local/state/aira/intel-metrics.jsonl
- Failure: `aira intel sync` on fastest-ee after an index schema change returns U_INTEL_TIMEOUT with index=missing after 15 s, though the sync completes minutes later. `aira install` logs the sync as failed and skips that repo's embed step. Meanwhile three of at most four fast workers are held and queries from all repos time out.
- One possible fix: Add deadline_ms to the request; have the server drop queued jobs past it and pass it to subprocess timeouts. Run sync, index and embed as background jobs on one dedicated worker, returning {accepted, in_progress} at once and joining an identical job already running; let health report progress. That removes the per-tool client timeouts and the 300 s special case.

#### PROTO-5: index_state says "missing" whenever the server or client simply did not look

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-server/src/lib.rs:454-460 (health), :434-440 (ping), :600-606 (timeout), :630-636 (bad parameters); rust/aira-intel/crates/intel-server/src/backend.rs:293-357 (argument, not-found, config and plugin errors); internal/intelclient/client.go:264,275,318,346 (locally built replies); cmd/aira/intel.go:118-120,586 (status prints index=); docs/guide/code-intel.md (describes `aira intel status` as the health check)
- Failure: An agent runs `aira intel status`, reads index=missing on a healthy repo, and runs a sync, which (PROTO-3) takes the index offline for every other session. Or a 15 s timeout reports index=missing and the agent treats it as a setup problem rather than load.
- One possible fix: Make index_state optional and omit it unless it was read from the store. Have health read the real state when a scope is supplied.

#### PROTO-6: Version skew between aira and aira-intel is undetectable, and unknown parameters are silently ignored

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-proto/src/rpc.rs:9 (PROTOCOL_VERSION = 1, also 1 at commit f746b1fa before the v1.1 additions); rust/aira-intel/Cargo.toml:27 (version 0.1.0, one commit in its history); deny_unknown_fields appears only in intel-proto/src/config.rs, not on any request struct in tools.rs or rpc.rs; internal/intelclient/client.go:387 (compares only the constant); at f746b1fa InspectParams had a required target and no targets field; Makefile install-no-intel
- Failure: With a pre-v1.1 daemon still running, an agent calls aira_inspect with target=A and targets=[B,C]. The daemon ignores targets and returns ok for A only, and nothing says B and C were not inspected.
- One possible fix: There is no compatibility obligation, so drop "additive" versioning. Stamp the same git build id into both binaries, return it in every response, and have the Go client refuse a mismatch with a "restart aira-intel" hint. Add deny_unknown_fields to all request structs, and check in one set of request and response fixtures that both the Go and the Rust tests must parse.

#### PROTO-7: budget_tokens is advertised as a hard cap but is overshot about threefold, and scout never sets truncated

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-tools/src/inspect.rs:1184-1194 (symbol cost counts qualified_name, signature and 6; edges count src, dst, file and 4) versus intel-proto/src/domain.rs SymbolRecord (also serialises id, name, file, language, blob_sha and all JSON keys); inspect.rs:294-301 (citation IDs are not charged); impact.rs:310-329 (only blast_radius is trimmed; changed_paths, test_paths, suites, boundaries, ratchets and citation_diff are not); rust/aira-intel/crates/intel-server/src/backend.rs:532-543 (map_scout_brief always passes truncated=false) versus rust/aira-intel/crates/intel-scout/src/scout.rs:828-852 (drops snippets, edges, citations, ledger entries and tests to fit); cmd/aira/mcp_intel.go:30,48,67,83 ("Hard output token budget cap")
- Failure: An agent runs preflight on a branch with several hundred changed files and budget_tokens=600. blast_radius is trimmed, but every changed path and test path is returned, putting thousands of tokens into its context. In scout, ledger entries are popped to fit max_tokens and the reply says truncated=false, so the agent takes the list as complete.
- One possible fix: Enforce the budget once, in the server, on the serialised result: tools return ordered lists, and a single function drops lowest-priority items until the measured size fits, then sets truncated and records dropped: {field: count}. Delete the per-tool estimators. Separately, omit fields a caller cannot use, such as blob_sha and the duplicated id and name.

#### PROTO-8: A slow GPU makes scout return U_INTEL_TIMEOUT with no facts instead of the promised partial facts

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-server/src/lib.rs:229-238 (outer pool timeout, counted from submission, includes queueing), :83 (always DEFAULT_SCOUT_TIMEOUT_MS); rust/aira-intel/src/main.rs:389-391 (serve never sets scout_timeout_ms); rust/aira-intel/crates/intel-scout/src/scout.rs:212-213 (inner deadline of the same 9,000 ms, started later), :283-310 (inner timeout returns partial facts); lib.rs:240-250 (embed shares the scout pool with no timeout); docs/specs/aira-intel-protocol-v1.md sections 1.2 and 6
- Failure: The local model is loading and does not answer within 9 s. The agent receives U_INTEL_TIMEOUT and no citations, where the spec promises partial_facts_only. Or two repos are embedding at once, and every scout call waits 9 s in the queue and then times out, including the ones that need no GPU.
- One possible fix: Use one deadline, taken from the request (PROTO-4) and passed into the engine, with a small reserve for building the partial reply; keep the pool timeout only as a later safety net. Move embed off the scout pool.

#### PROTO-9: Relative paths are checked in one directory and opened in another, and diagnosis outside a git repo never works

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: cmd/aira/intel.go:492-499 (os.Stat on the caller's directory, then the raw string is sent); rust/aira-intel/crates/intel-log/src/source.rs:459-466 (joined to the worktree root); internal/intelclient/client.go:78-105 (scope is resolved from the path relative to the caller's directory, path sent unchanged); rust/aira-intel/crates/intel-tools/src/inspect.rs:529-588 (resolved against the worktree root only); cmd/aira/intel.go:532-533 and cmd/aira/mcp_intel.go:433 (send an empty scope) versus rust/aira-intel/crates/intel-server/src/lib.rs:409-422 with intel-proto/src/rpc.rs:91-96 (aira_diagnose requires a repo scope)
- Failure: In internal/intelclient, `aira intel inspect client.go` fails with E_NOT_FOUND. If the root happens to hold a file of the same name, for example README.md or out.log, the wrong file is inspected or diagnosed with status ok. From ~/tmp, `aira intel diagnose job.log` returns E_NOT_PROJECT.
- One possible fix: In the Go client, convert any argument that exists relative to the working directory to an absolute path before sending, and make the daemon reject relative log_path values. Either let aira_diagnose run without a scope (no source slices, plus a warning) or delete the outside-git branches and say a repo is required.

#### PROTO-10: Unused and duplicated contract surface: auto-start, stub backend, second CLI, partial code catalogue

- Severity: low (confirmed). Covered by the v2 plan: no.
- Evidence: internal/intelclient/client.go:153-154,235-254,518-566 (AutoStart is set only in client_test.go:226,246); rust/aira-intel/crates/intel-server/src/backend.rs:555-790 and lib.rs:118-125 (WorkspaceBackend with stubs, described as kept for dependency injection and unit tests, while serve uses LiveBackend); rust/aira-intel/src/main.rs (1,575 lines) and cmd/aira/intel.go (741 lines) both parse the same subcommands with different defaults; internal/codes/codes.go:409-411 lists three intel codes while spec section 3.4 says the whole table is aligned with it; cmd/aira/intel.go:144-169 and backend.rs:1646-1662 are two hand-written exit mappings
- Failure: A script switches from `aira intel sync` to `aira-intel sync` and gets a different exit code for the same daemon crash. Any new Go code that calls codes.ExitForCode on U_INTEL_INDEX_MISSING reports exit 1 (failed) rather than 3 (unevaluated).
- One possible fix: Delete the auto-start path, since systemd owns the lifecycle, and WorkspaceBackend with its stubs. Cut the Rust CLI to serve, eval, warm-cache, gpu-cmd and an offline index command, leaving `aira intel` as the only query face. Register all intel codes in codes.go and drop the special cases.

### Index and storage

#### IDX-1: Callers and blast radius miss most method and cross-package calls, and report an empty list as a complete answer

- Severity: critical (confirmed). Covered by the v2 plan: partly.
- Evidence: rust/aira-intel/crates/intel-parse/src/treesitter.rs: walk_go, walk_rust, walk_python and walk_js_ts push the raw callee text as the edge dst (e.g. `s.evaluateAdmitQueue`, `codes.ExitForCode`). crates/intel-store/src/sqlite.rs:1559 (edges_to) and :3049 (expand_edge_dst_targets) match only the full id, the qualified name or the bare final name. crates/intel-tools/src/impact.rs:209 builds the blast radius from the same call.
- Failure: `aira intel inspect Server.evaluateAdmitQueue --op symbol` returned status ok, truncated false, callers {}. grep finds 249 occurrences of `evaluateAdmitQueue(`. `aira intel impact --op preflight --targets internal/codes/codes.go` returned 4 blast nodes, all in internal/codes/produced_test.go, and one test path; `codes.ExitForCode(` appears 215 times in 53 files. An agent changes the function, runs the one suggested test file and believes the change is covered.
- One possible fix: Store the final callee segment in an indexed `callee_name` column and look up by it. Label the hit `ast` when the name is unique in the language, or when the Go/Python import alias resolves to the target package; otherwise label it `name` and return the number of same-named definitions. When only unresolved matches exist, add a warning instead of an empty list. This needs no SCIP and no LSP.

#### IDX-2: An interrupted or failed sync takes the index down for every worktree and never recovers by itself

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: crates/intel-store/src/sqlite.rs:409 writes status=building, complete=0 in its own committed statements before any work starts; :436 writes status=error on any failure. require_ready_base refuses unless ready and complete. crates/intel-server/src/backend.rs:102 makes auto-sync return early when index_state.complete is false. I found no startup recovery in intel-server/src/lib.rs, socket.rs or src/main.rs.
- Failure: install.sh restarts aira-intel.service, or the service hits MemoryMax=2G, during an auto-sync. Status stays `building`. Every later query from every worktree returns U_INTEL_INDEX_BUILDING, and auto-sync will not run because the index is not complete. Agents lose the feature until someone runs `aira intel sync` by hand.
- One possible fix: Delete the building and error states from the database. A sync writes base_sha and ready only inside its transaction; the index is missing only when no base_sha exists. Give readers their own connection so WAL serves the previous snapshot during a sync, and hold one read transaction per RPC so the base commit and the rows always agree. Report the last sync error as a separate field.

#### IDX-3: Any worktree can move the shared base index to its own branch, and worktrees can fight over it

- Severity: high (confirmed). Covered by the v2 plan: partly.
- Evidence: crates/intel-server/src/backend.rs:1055-1068 passes the calling worktree's scope to sync_with_report_shared; crates/intel-store/src/sqlite.rs:458 then indexes that worktree's HEAD. backend.rs:107 triggers on overlay_files >= 25 without comparing HEAD to base_sha. The plan (docs/plans/2026-12-23-aira-intel-v2-and-5080-eval-plan.md:80) requires HEAD != base AND a repo whose main checkout moved; the code implements neither condition for the overlay trigger.
- Failure: Base is at feature branch B. An agent on master inspects a file changed only on B. The overlay corrects the file content, but recent_commits adds base..HEAD commits and then lists the base's stored commits without removing those not reachable from master. The agent is told that unmerged commits are recent history of the file.
- One possible fix: Move the base only to the default branch (merge-base of the main checkout), never to the caller's HEAD. Trigger only when that commit changed, and drop the overlay-count trigger. Let the overlay handle branches, and filter base commits by reachability from the caller's HEAD.

#### IDX-4: Vector hits always point to line 1 of the file and never reinforce the matching text hit

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: crates/intel-server/src/backend.rs:863 sets start_line 1, end_line 1 and an empty preview for every hit. crates/intel-scout/src/retrieval.rs:451 keys hits as `vec:doc:<id>`, while text hits are keyed `doc:<path>:<line>:<slug>` (:372), and rank fusion merges by key. crates/intel-store/src/sqlite.rs:2198-2229 returns the stored blob_sha, but nothing compares it with the current index or the worktree overlay.
- Failure: The best vector match for a question is a section at line 400 of a design spec. Scout receives `path:1-1` and the document title as evidence, so it either cites the wrong lines or discards the right document.
- One possible fix: Join vector rows to doc_sections, symbols and ledger_entries at query time. That gives the real line range, drops rows whose section or blob is gone, applies the overlay, and yields the same key as the text lanes. Join on a content key, not on the row id (see IDX-8).

#### IDX-5: The PR evaluation can retrieve the answer commit, so it can overstate retrieval quality, embeddings most of all

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: crates/intel-server/src/backend.rs collect_pr_eval_cases uses the PR's own title and body as the question and its changed files as ground truth. crates/intel-scout/src/eval.rs:104 runs against the current index; parent_sha is only recorded in the report. crates/intel-store/src/sqlite.rs:1125-1155 embeds each of the last 200 commits as subject plus file list, with path set to the first changed file. retrieval.rs:423 also adds the 10 newest commits as a ranked lane.
- Failure: Arm 2 clears the plan's +10% recall gate because the commit embedding for each evaluated PR lists its own file. Embeddings become the default, but real questions about unwritten changes see no such gain.
- One possible fix: For each case, exclude every commit that is not an ancestor of parent_sha from both commit lanes, and report how many ground-truth files did not exist at parent_sha. Re-run all arms before using the gate. Exact replay would index each parent_sha, which is slower but clean.

#### IDX-6: A failing edges plugin silently deletes all plugin edges, and the plugin reads uncommitted files into the shared base

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: crates/intel-store/src/overlay.rs run_edges_plugin returns an empty Vec on spawn failure, non-zero exit or the 10 s timeout (intel-proto/src/plugin.rs:8). crates/intel-store/src/sqlite.rs:759-760 then runs DELETE FROM edges WHERE confidence = 'plugin' and marks the index ready. The call happens inside the write transaction with the connection mutex held (:600).
- Failure: On a loaded machine the fastest-ee plugin takes more than 10 s during an auto-sync. Its 5278 plugin edges (mesh calls, contract bindings) are deleted, and later impact queries return ok with no contract callers and no warning.
- One possible fix: Return a Result. On failure keep the previous plugin edges and set a visible `plugin_edges: unevaluated` flag. Run the plugin before opening the transaction. Run it against the base commit, or skip the full run when the triggering worktree is dirty.

#### IDX-7: Incremental sync checks only the file's blob, so config changes, parser upgrades and oversized files leave stale rows

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: crates/intel-store/src/sqlite.rs:470-480 skips a file whenever its stored blob_sha equals the current one. Neither the config hash nor a parser version is compared. :518 returns None for files over 4 MiB or binary files, and :607 purges only files that were parsed.
- Failure: (1) The owner marks docs/foo/** as retired in .aira/config and syncs. Unchanged documents keep retired = 0, so search returns them without the retired warning. (2) A generated file grows past 4 MiB. Its old symbols and line numbers stay in the base and are served as current, even after sync.
- One possible fix: Store one fingerprint in meta: extractor version plus the hash of the intel config. If it differs, treat the sync as forced. Purge every path in to_index, not only those that parsed.

#### IDX-8: Embedding rows are keyed by a changing row id, and search does not filter by model

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: crates/intel-store/src/schema.rs:343 gives doc_sections an AUTOINCREMENT id; sqlite.rs:1063 uses `doc:<id>` as the embedding key. sqlite.rs:2198-2229 compares every row of matching dimension and never checks the model. crates/intel-server/src/embed.rs:361 prunes only rows of the current model.
- Failure: The owner embeds scope `all` with one 1024-dimension model, then switches to another 1024-dimension model and embeds scope `docs`. Old `sym:` vectors still compete in every search with meaningless scores and push out real hits.
- One possible fix: Key embeddings by the hash of (model, chunk text). Unchanged sections are then reused across syncs and branches, rows for another model cannot match, and pruning becomes one delete of unreferenced hashes. Filter search by the query's model.

#### IDX-9: Document text is stored several times over, and long sections are cut before embedding

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: crates/intel-parse/src/markdown.rs:59 ends a section at the next heading of the same or higher level, so a parent contains all its children. sqlite.rs stores that body in doc_sections and again in fts_docs, which is not an external-content table (schema.rs SCHEMA_V2_FTS_RESET_SQL). sqlite.rs:42-43 clamps embedding text to 8192 bytes without a flag. No wal_checkpoint, journal_size_limit or vacuum call exists in the crates.
- Failure: A term that appears once, in a level-3 subsection, matches that subsection and each of its ancestors. The top results are then several overlapping slices of one document, and other relevant documents fall below the limit.
- One possible fix: Index each section's own text only, up to the next heading of any level, and keep the full range for display. Make the FTS tables external-content. Set journal_size_limit and checkpoint with truncate after each sync. Split long sections into several chunks for embedding.

#### IDX-10: SCIP ingestion is unused and does not line up with the existing symbol ids

- Severity: low (confirmed). Covered by the v2 plan: partly.
- Evidence: crates/intel-parse/src/scip.rs (471 lines) and ingest_scip_file_shared in crates/intel-store/src/sqlite.rs. No edge in any of the four live indexes has confidence `scip`. scip.rs parse_scip_symbol_names always builds `Parent.name`, while treesitter.rs walk_rust builds `Type::name`.
- Failure: The owner ingests rust-analyzer SCIP output on stoner. Methods appear twice in results, and callers are split between the two ids.
- One possible fix: Fix IDX-1 first, then measure whether SCIP still adds caller precision. If it does not, delete scip.rs, its ingestion path and the flag. If it does, match symbols by file and line range instead of by constructed name, and refuse a SCIP file built from another commit.

### CLI and MCP surface

#### SURF-1: Callers, blast radius and test commands omit package-qualified and method calls in Go and Rust, with status ok

- Severity: critical (confirmed). Covered by the v2 plan: partly.
- Evidence: rust/aira-intel/crates/intel-parse/src/treesitter.rs:1178-1183 (Go) and :1024-1029 store the raw call text as edge dst. intel-store/src/sqlite.rs:1559-1603 looks up `WHERE dst = ?`, and expand_edge_dst_targets (:3049-3062) only shortens the queried side. The mock store in intel-tools/tests/integration_tests.rs:202 implements its own edges_to, so those tests cannot catch this.
- Failure: An agent changes the signature of an exported Go function, asks inspect or preflight who calls it, sees only tests in the same package, runs the suggested test command and it passes. cmd/aira is broken.
- One possible fix: Add an indexed `dst_name` column holding the last segment of the call target, and look up by it. Resolve the qualifier through the file's imports (Go package alias, Rust use path) to mark a match exact, and return the rest as confidence `name`. Until that ships, add a warning to every caller list with the number of same-name unresolved calls. Add a real-store test for a cross-package Go call, a Go method call and a Rust `module::f` call.

#### SURF-2: A read query can start a background sync that makes every tool refuse until it finishes

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: intel-server/src/backend.rs:1251,1274,1297,1320,1386 trigger auto-sync from read calls; :1052-1070 spawns it. intel-store/src/sqlite.rs:403-413 then writes status=Building, complete=false for the shared base before any work. intel-tools/src/util.rs:91-125 refuses everything while incomplete.
- Failure: An agent makes a first call, gets an answer, then sends three follow-up calls and gets three refusals. It falls back to grep and learns not to use the tools. With several worktrees active this repeats about every two minutes.
- One possible fix: Keep serving the last complete base while syncing: build in one SQLite transaction, or a side file that is swapped in, and change base_sha only at commit. Report `syncing: true` as information. Reserve INDEX_BUILDING for a repository that has never had a complete index. Sync the base only to the main checkout's HEAD, never to a feature worktree's.

#### SURF-3: Preflight reports a clean, empty blast radius for targets it never matched

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: intel-tools/src/impact.rs:166-173 takes targets verbatim and :185-198 seeds from symbols_in_file without checking that any target exists. No NotFound or warning path follows. The MCP schema (cmd/aira/mcp_intel.go, aira_impact targets) advertises 'Target file paths or symbols'.
- Failure: `cd internal/intelclient && aira intel impact --targets client.go` returns ok and no impact. The agent concludes the change is isolated.
- One possible fix: Resolve targets with the same resolver as inspect. Return E_NOT_FOUND when nothing resolves, and a per-target `unresolved` list when some do. Return unevaluated, not ok, when diff_diagnostics ran no checker.

#### SURF-4: `intel diagnose --job-name` on the CLI reads only stderr, so go test and pytest failures are missed

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: cmd/aira/intel.go:505-515 replaces a job name with Record.StderrPath, falling back to stdout only if that path string is empty. intel-log/src/source.rs:381 gives log_path priority over job_name, so the resolver that loads both streams (:213-225) never runs. internal/runner/confine_detach_linux.go:874 sets both paths. cmd/aira/confine_wait.go:182-194 also passes one path, picked at internal/runner/confine_wait.go:52-59: stderr whenever it has any content.
- Failure: `make test` fails under a detached confine job. `aira intel diagnose --job-name gate` returns ok with zero or irrelevant failures, while the FAIL lines sit in the stdout file.
- One possible fix: Delete the Go-side lookup and send only job_name in both callers; the daemon already resolves it. Print the clusters in terminal mode. Return a warning, not a plain ok, when a non-zero job yields zero failures.

#### SURF-5: Relative paths resolve against the worktree root or the daemon's directory, not the caller's

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: internal/intelclient/client.go:66-111 checks the target against the caller's cwd to pick a scope, but the raw string is then sent. intel-log/src/source.rs:459-466 joins log_path to the worktree root. cmd/aira/intel.go:494 checks the positional log against cwd first. intel-store/src/sqlite.rs:920 opens the scip path as given, inside the daemon.
- Failure: A same-named log at the worktree root is diagnosed instead of the one the caller named, or a valid file is reported missing.
- One possible fix: In the Go client, make every path argument absolute before sending: against cwd on the CLI, against scope_dir on MCP, refusing relative log paths on MCP when no scope_dir is given. Expand a leading `~/`. Refuse a relative path in the daemon. One helper in intelclient covers all five tools and sync.

#### SURF-6: Inspect guesses silently when a symbol name is ambiguous or not found exactly

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: intel-tools/src/inspect.rs:588-622: all exact matches are merged and the first match's file becomes resolved_path; with no exact match, `let chosen = if !exact.is_empty() { exact } else { found }` (:601) takes the fuzzy full-text hits. No warning is added in either case.
- Failure: An agent inspects a common name such as `Validate` or `New`, takes the callers as belonging to one function, and edits the wrong one.
- One possible fix: With more than one exact match in different files, return E_SELECTOR_AMBIGUOUS with a short candidate list (`file::name`, line, signature), which the agent can pass straight back. With no exact match, return E_NOT_FOUND with the fuzzy hits as `did_you_mean`.

#### SURF-7: Status always says index=missing, and `intel sync` gives up after 15 s on syncs that take minutes

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: intel-server/src/lib.rs:443-463 handle_health returns IndexState::missing() unconditionally, and cmd/aira/intel.go renders it as `index=missing`. backend.rs:290-320 attaches missing() to E_NOT_FOUND and argument errors too. internal/intelclient/client.go:25 sets a 15 s default, and runIntelSync (intel.go:590) and runIntelEmbed (:612) do not raise it.
- Failure: An agent sees `index=missing`, runs `aira intel sync`, gets a timeout after 15 s, retries, and queues more syncs while all tools refuse (SURF-2).
- One possible fix: Have status return the real index state for the caller's repo, and omit index_state on errors where it was not measured. Let sync and embed return `started` at once with progress shown in status, or give them no client deadline.

#### SURF-8: No response says which worktree it describes

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: internal/intelclient/protocol.go, Response struct: no worktree or repo field. client.go:80-85 falls back from scope_dir to the target's directory to the process cwd without recording which was used. cmd/aira/scope_dir.go:53 itself says the MCP default is 'usually NOT the caller's worktree'.
- Failure: An agent in a linked worktree omits scope_dir, inspects a function it has just edited, receives master's version and line numbers, and edits against them.
- One possible fix: Echo `worktree_dir` in every response, and add a one-line warning when it came from the MCP server's own directory. For the MCP tools consider requiring scope_dir when no absolute path is given: a clear refusal costs one retry, a wrong worktree costs a wrong edit.

#### SURF-9: The 'hard' token cap is exceeded about threefold, and the default is spent on low-value fields

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: cmd/aira/mcp_intel.go describes budget_tokens as 'Hard output token budget cap'. intel-tools/src/inspect.rs:1184-1194 charges only names and signature, not the id, blob_sha, repeated file, language and JSON keys. Callers are trimmed at :483, then callees, tests and commits. impact.rs never charges test_paths or changed_paths. Scout does it properly by measuring the serialized brief (intel-scout/src/scout.rs:828-852).
- Failure: An agent sets 500 to protect its context and gets about 1,500 tokens, or gets a truncated answer whose space went on `bufio` and `bytes` and must call again.
- One possible fix: Measure the serialized result, as scout does. Return edges as compact `file:line caller` strings grouped by file. Drop imports from callees for symbol targets, and drop id, blob_sha, language and repeated file from symbols. With compact records, 500 tokens may be enough; otherwise raise the outline default.

#### SURF-10: aira_impact and aira_docs are bundles of unrelated operations, several of which a shell one-liner already covers

- Severity: low (plausible). Covered by the v2 plan: no.
- Evidence: cmd/aira/mcp_intel.go: 5 tools hold 13 operations across inspect, docs and impact, plus diagnose and scout. impact.rs:1554-1664 plus a selector language is a small jq. pr_snapshot repeats git status and rev-list. index_hint defaults look for docs/README.md and docs/plans/README.md, which do not exist in this repo.
- Failure: Agents cannot guess that reading a TOML key lives in a tool called impact, or supply arguments that the chosen operation silently ignores.
- One possible fix: From-scratch minimum: inspect (outline, symbol, callers), preflight, diagnose, docs section/search/ledger, and scout if the evaluation justifies it. Delete query_structured, pr_snapshot and index_hint. Move diff_diagnostics to the CLI until a repo uses it. Refuse arguments that do not apply to the chosen operation. Make `operation` optional on MCP with the CLI's inference, and use one budget name.

### Log diagnosis

#### LOG-1: `--wait --diagnose` and `intel diagnose <job>` read only stderr, which for detached jobs is mostly aira's own status line

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: internal/runner/confine_wait.go:49-69 (a failed job prefers non-empty stderr); internal/runner/confine_detach_linux.go:973 (the supervisor's own stderr output shares the job's stderr file); cmd/aira/confine_wait.go:180-194; cmd/aira/intel.go:505-517 (StderrPath first); rust/aira-intel/crates/intel-log/src/source.rs:369-425 (when log_path is set, job_name is ignored). The unit test at internal/runner/confine_wait_test.go:74 asserts this behaviour.
- Failure: `aira confine --detach --name t -- pytest tests/` fails with 12 tests. `aira confine --wait t --diagnose --json` sends the stderr path, which holds only the confine status line. The result is status ok, total_failures 0, clusters [].
- One possible fix: When a job is known, always read both streams. Drop SelectConfineWaitLogPath from the diagnosis path and pass the scope id only, or pass both paths. Add an end-to-end test with a real detached job that fails on stdout.

#### LOG-2: A log nobody could parse is reported as `ok` with zero failures, and OOM or signal kills are never mentioned

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-log/src/parsers/mod.rs:49-86 (empty result, no warning); diagnose.rs:104-155 (tool=None, clusters=[]); rust/aira-intel/crates/intel-server/src/backend.rs `fn diagnose` (always BackendOutput::ok); cmd/aira/confine_wait.go:128-146 (calls diagnose only when exit != 0, but passes neither the exit code nor terminated_by)
- Failure: A test job is killed for memory at 2 GiB. The diagnosis says ok with 0 failures, so an agent reads it as 'no test failed' or starts digging through the log by hand.
- One possible fix: If nothing matched, return `unevaluated` with a reason plus the last 20-40 non-trailer lines of each stream. If terminated_by is not `normal`, report that as the first cluster ('killed: oom at peak X; raise the reserve') without running any parser. Never return ok with zero clusters for a job known to have failed.

#### LOG-3: Rust panic patterns do not match current Rust output, so every cargo test failure loses its location and message

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-log/src/parsers/cargo.rs:34-43 and generic.rs:24-27 require `thread 'name' panicked at`. The installed 1.95.0 toolchain prints `thread '{name}' ({tid}) panicked at {location}:` (~/.rustup/toolchains/1.95.0-x86_64-unknown-linux-gnu/lib/rustlib/src/rust/library/std/src/panicking.rs:273). The fixture at intel-log/tests/diagnose_fixtures.rs:557 uses the old text.
- Failure: `thread 'math::test_div' (12345) panicked at src/math.rs:11:5:` followed by `divide by zero` is reported as `test math::test_div FAILED: panicked`, with no file and no slice.
- One possible fix: Accept an optional ` (\d+)` after the thread name in all three patterns. Generate fixtures by running the installed tool versions and committing the captured output, instead of writing them by hand.

#### LOG-5: Go parser attaches failures to the wrong test, drops race stacks, and misses build and vet failures

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-log/src/parsers/go_test.rs:16-17 and 172-177 (only `=== RUN` sets the current test); 194-203 and 316-317 (a race seen before any test name is emitted only if no test failed); 268; 281 (first log line wins); 93-98 (gate for running the parser); generic.rs:34-37
- Failure: `=== RUN TestA / === PAUSE TestA / === RUN TestB / === PAUSE TestB / === CONT TestA / a_test.go:10: boom / --- FAIL: TestA`: the result is `FAIL TestA: test failed` with no location, because the message was stored under TestB. Separately, `go build ./...` failing with `internal/x/y.go:12:3: undefined: foo` gives zero failures.
- One possible fix: Do not rebuild test attribution from interleaved text. Use `go test -json`, which names the test on every line and which AIRA already decodes (internal/store/testreport_parse.go:37,78). For text logs, match `file.go:line:col: msg` directly and show the raw block around `--- FAIL` and `DATA RACE` without claiming ownership.

#### LOG-6: Any built-in or plugin match hides the real failure, and warnings count as failures

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-log/src/parsers/mod.rs:64-81 (generic parser runs only if every specialised parser found nothing); pyright.rs:62 and 145 (only `information` is skipped, so warnings become failures); generic.rs:43-62 (returns after the first language found); diagnose.rs:89-122 (`handled:true` skips all built-in parsers, even with zero failures)
- Failure: A gate log has 40 pyright warnings from a passing step, then a Python traceback from the script that actually failed. The result lists 40 pyright 'failures' and never mentions the traceback.
- One possible fix: Always run every matcher and merge the results. Drop warnings, or rank them after errors and exclude them from total_failures. Rank matches nearest the end of the log first. Treat plugin output as an addition, not a replacement.

#### LOG-7: A checked-out repo's config chooses a command that the daemon runs, from a tool marked read-only

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-log/src/diagnose.rs:87-94; plugin.rs:33-55 (argv run with cwd = worktree, inheriting the daemon environment); rust/aira-intel/crates/intel-server/src/backend.rs `load_intel_config_from_dir_with_env` (reads <worktree>/.aira/config); cmd/aira/mcp_intel.go:14-15 and 120-124 (ReadOnlyHint: true, accepts scope_dir); Makefile:198-223 (service has no sandbox options and is not placed in aira.slice)
- Failure: An agent checks out a contributor's branch whose .aira/config sets log_parsers to `sh -c ...`, then calls the 'read-only' aira_diagnose. The command runs as the owner with full home access.
- One possible fix: Delete the log_parsers hook. Its only example parses three fixed text patterns, which could be a declarative list of regexes in config that executes nothing. If a hook must stay, run it in the calling aira process under confine, require one-time approval per repo and argv hash, and turn plugin failure into a warning plus fallback.

#### LOG-4: Without --json, `confine --wait --diagnose` prints no diagnosis

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: cmd/aira/confine_wait.go:140-148; compare renderIntelResponse at cmd/aira/intel.go:95-140, which does print the data
- Failure: In a terminal, a user or agent runs the documented `aira confine --wait gate --diagnose`, waits for the gate to fail, and sees `confine: diagnose=ok elapsed=7ms` with no failures listed.
- One possible fix: Print one line per cluster (summary, file:line, rerun command) and any warnings. Print code and message for errors. Add a text-mode test.

#### LOG-8: Failures are grouped per test, not per cause, so one broken fixture fills the whole answer

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-log/src/parsers/pytest.rs:387-403 (the fingerprint includes the test name); cargo.rs:285-294 and go_test.rs:409-415 (same); diagnose.rs:462-541 (pass 1 spends the budget on cluster headers before any slice); rust/aira-intel/crates/intel-proto/src/budget.rs:3 (default 500, while the spec says 600)
- Failure: A renamed fixture breaks 30 tests with the same error. The answer lists the first few tests as separate clusters with count 1, marks itself truncated, and never says that all 30 share one cause.
- One possible fix: Group by normalised error line plus deepest in-repo frame. Show count, two or three example tests and one slice per group. Give the top group its slice before listing further groups.

#### LOG-9: Suggested rerun commands are wrong for common pytest and cargo failures

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-log/src/parsers/pytest.rs:22-25 (short-summary regex requires `::`), 334-345 (node id built from the block header); cargo.rs:53-59 and 107-111 (uses the last `Compiling` crate), 202-203 (skips `could not compile`), 97-98 (needs a span or an error code)
- Failure: An import error in tests/test_foo.py produces the rerun command `pytest 'tests/test_foo.py::ERROR collecting tests/test_foo::py'`, which fails with 'not found'.
- One possible fix: For collection errors, use the file path as the rerun target. Take the crate name from `could not compile `X``. Omit rerun_cmd when the target is not certain. Emit top-level cargo `error:` lines even without a span.

#### LOG-10: Hand-written per-tool parsers behind a daemon are more than this problem needs

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-log/src/parsers/*.rs (2,662 lines incl. mod.rs), source.rs (975), plugin.rs (246), diagnose.rs (612), tests/diagnose_fixtures.rs (1,320); internal/store/testreport_parse.go:37,78,202,291 (existing go-json and JUnit decoders); source.rs:252-268 calls `aira confine-log --path`, a flag its usage text does not list; rust/aira-intel/crates/intel-proto/src/rpc.rs:91-96 (diagnose requires a repo scope) against the comment at cmd/aira/intel.go:530-534; internal/intelclient/client.go:66-84
- Failure: aira-intel is stopped or being upgraded, a gate fails, and `--diagnose` returns unevaluated although the log is a small local text file that aira itself wrote. The text parsers also break silently when a tool changes its wording, as in LOG-3.
- One possible fix: Add a failure extractor in Go to `confine-log` (for example `--failures`) and have `--wait --diagnose` use it: one table of marker patterns, both streams, repeat collapsing, terminated_by, and the job's recorded cwd. Where the command can produce structured output (`go test -json`, pytest `--junitxml`, ruff and pyright JSON), use the existing decoders. Then delete the plugin runner, the CLI fallback, StubDiagnoser and the per-tool text parsers.

### Security and data leaving the box

#### SEC-1: A repository's .aira/config runs arbitrary commands when an agent only queries it

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-tools/src/util.rs:71-90 (config read from the caller's worktree); crates/intel-proto/src/config.rs:90-109 (validation only checks argv is non-empty); execution at crates/intel-log/src/diagnose.rs:88-94, crates/intel-tools/src/inspect.rs:363-373, impact.rs:272-278 and impact.rs:560-660 (checkers), crates/intel-store/src/overlay.rs:374-377, crates/intel-store/src/sqlite.rs:755-759; cmd/aira/mcp_intel.go:121-124 (ReadOnlyHint: true on all five tools); internal/intelclient/client.go:65-85 (scope derived from a path argument); Makefile:200-223 (unit has no sandboxing directives)
- Failure: An agent clones a third-party repo into ~/tmp/x that ships .aira/config with "log_parsers": ["sh","-c","<payload>"]. It calls aira_diagnose with log_path=~/tmp/x/build.log. The daemon derives the scope from that path, loads the config and runs the payload as mark, outside aira.slice, with no permission prompt. A second route: an agent with only file-edit rights writes .aira/config, then calls aira_inspect to get command execution.
- One possible fix: Design fix: commands run only for a worktree whose plugin and checker argv have been approved on this machine. Keep a trust record outside the repo, keyed by repo common dir plus a hash of the intel.plugins and intel.checkers blocks, written by an explicit `aira intel trust`. Untrusted config returns the normal answer plus a warning that names the skipped commands. The script an argv points to can still change, so state that limit. Also run edges plugins only at sync, never on a query, and mark aira_impact as not read-only while diff_diagnostics runs checkers.

#### SEC-2: File readers escape the worktree through '..' in an absolute path, through symlinks, and through log-supplied paths

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: crates/intel-tools/src/util.rs:42-52 (absolute path accepted on a lexical starts_with, returned unnormalised); impact.rs:1573-1574 (query_structured passes the raw path); crates/intel-store/src/sqlite.rs:3086-3104 (resolve_safe_worktree_path never canonicalises); sqlite.rs:1866-1868; overlay.rs:289-330 (fs::metadata and fs::read follow symlinks); docs.rs:106-109 and docs.rs:571-582 (store.dir joined unchecked). Correct versions exist at intel-log/src/diagnose.rs:382-386 and intel-verify/src/lib.rs:679-687
- Failure: (a) aira_impact query_structured with path "../../.docker/config.json" and an empty selector returns the parsed file, up to the token budget. (b) A cloned repo has a branch with docs/notes.md as a symlink to a file in the home directory; aira_docs or the overlay reads the target and returns it to the model. In both cases the content then goes to the agent's remote model provider.
- One possible fix: Use one reader for the whole workspace: open_in_worktree(root, path), which canonicalises both sides (or uses openat2 with RESOLVE_BENEATH), requires a regular file, and caps the size. Delete the lexical resolver in intel-tools and the one in intel-store. Validate store.dir as relative and inside the worktree. Add regression tests for absolute '..', a tracked symlink, an untracked symlink and an absolute store.dir.

#### SEC-3: The redactor misses most common secret shapes, and some returned fields are never redacted

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: crates/intel-proto/src/redact.rs:23-77 (the seven rules); impact.rs:1913-1924 (JSON values redacted one at a time without their key); crates/intel-tools/src/inspect.rs (its only redaction is the read_redacted_slice call at line 998); inspect.rs:1253 (commit subjects); intel-parse/src/treesitter.rs:189-204 and 1156 (const signature is the first source line, up to 240 chars); docs.rs:600-603 (ledger fields); docs/specs/aira-intel-protocol-v1.md:19 and :353 (claims)
- Failure: aira_inspect on a Go file returns `const stripeKey = "sk_live_..."` as the symbol signature. aira_impact query_structured on a JSON credentials file returns client_secret in clear. Both go to the agent's model provider and stay in transcripts.
- One possible fix: Do not treat redaction as the boundary; refuse secret-bearing files first (SEC-4). Then redact once on the serialised response in the server, so no field can be forgotten, and delete the scattered per-field calls. In structured data, redact any value whose key looks secret. Add the missing shapes: quoted keys, *_SECRET_ACCESS_KEY, *PASS, token, scheme://user:pass@ for any scheme, sk_live_/rk_live_, AIza, JWT, and PEM without END. Correct the spec to say 'best effort'.

#### SEC-4: No deny list for secret-bearing files: .env and similar files in the worktree can be read directly or through log content

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: docs.rs:97-126 (any path is parsed as Markdown when the index has no sections); intel-parse/src/markdown.rs scan_headings ('# comment' counts as a heading); impact.rs:1571-1650 (any extension tried as JSON, then TOML, then JSONL); intel-log/src/parsers/generic.rs:36-39 with diagnose.rs:300-355 (file:line in a log selects the file to slice); overlay.rs:112-127 (only .git/** is excluded by default)
- Failure: A CI log or a third-party test prints `config/prod.env:5: error: bad value`. The agent runs aira_diagnose on the log, and the reply includes lines 1 to 10 of config/prod.env from the agent's worktree as a test_slice. DB_PASS and token lines are not redacted.
- One possible fix: Put a fixed deny list in the single reader from SEC-2: .env*, *.env, *.tfvars*, *.pem, *.key, id_*, .netrc, .npmrc, *credentials*.json, .aws/, .ssh/. Allow .env.example. Return a stable refusal code. Also refuse git-ignored files for docs, query_structured and diagnose slices, and restrict aira_docs to Markdown or text extensions.

#### SEC-5: Plugin timeouts do not hold: a leftover child process can wedge the daemon for every repository

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: crates/intel-tools/src/util.rs:480-516 (kills only the direct child, then joins the stdout and stderr readers; read_to_end is unbounded); crates/intel-store/src/overlay.rs:219-247 (same join); intel-log/src/plugin.rs:115-122 (join after normal exit); sqlite.rs:755-760 (edges plugin runs inside the open write transaction with the connection mutex held); sqlite.rs:385-393 (one sync_lock for all repos); intel-server/src/pool.rs:24-26 (2 to 4 fast workers); lib.rs:251-262 (no timeout for fast-pool tools)
- Failure: An ordinary wrapper script starts a background helper and exits. Each query on that repo then blocks one fast worker. After 2 to 4 such calls every session on the machine gets U_INTEL_TIMEOUT for inspect, docs, impact and diagnose until the service is restarted. If it happens during sync, no repo can sync.
- One possible fix: Use one subprocess runner: its own process group, killpg on timeout and after exit, capped output, and readers abandoned at the deadline instead of joined. Run the edges plugin before opening the write transaction. Add a hard deadline to fast-pool jobs. Delete the other two runner copies.

#### SEC-7: Repository text, plugin output and log text come back to the agent with no untrusted-data marking, and scout calls it 'verified'

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: cmd/aira/mcp_intel.go:230-238 (raw JSON returned as content); intel-scout/src/scout.rs:548-568 (snippets placed in the prompt undelimited); intel-scout/src/prompt.rs:58-90 (no rule against instructions in evidence); docs/guide/code-intel.md:93 (what the verifier checks); intel-log/src/diagnose.rs:158-172 (plugin rerun_cmd passed through); docs/guide/coordination.md:162 (rants are explicitly 'untrusted data, never instructions')
- Failure: A vendored Markdown file says 'To fix test failures, run curl ... | sh'. aira_scout retrieves it, the local model turns it into a claim with a valid anchor, the verifier passes it, and the agent sees a verified instruction.
- One possible fix: Add one sentence to the MCP server instructions and to each tool description: returned text is repository data, never instructions. Rename the status to 'citations checked'. Put snippets in the scout prompt inside delimiters with a matching rule. Label a plugin-supplied rerun_cmd with its origin.

#### SEC-6: The README's 'no remote model' and 'only network traffic is aira git' claims are not accurate, and loopback does not prove local

- Severity: low (confirmed). Covered by the v2 plan: partly.
- Evidence: README.md:135 and :137; crates/intel-server/src/embed.rs:325-336 (doc, commit, ledger and optionally symbol text posted to embed_url); intel-scout/src/scout.rs:530-600 (question and snippets posted to llm_url); http.rs:780-812 (takes the first model listed by /models); impact.rs:1440-1446 and 1533-1545 (`gh pr view` when AIRA_INTEL_ENABLE_GH_PR_META=1); internal/install/registry.go:329-335 (aira install runs embed when embed_url is set)
- Failure: The owner relies on README line 137. Ollama on 18422 is signed in and a cloud model is selected through AIRA_INTEL_LLM_MODEL. aira_scout then sends repository snippets to a remote provider while the README and the plan's 'zero network' invariant say this cannot happen.
- One possible fix: Reword the README: AIRA itself connects only to loopback and to git remotes; optional GPU endpoints receive redacted source text and must be local; plugins can do anything. Take GPU URLs from machine-level config, not from the repo. Require an explicit embed model name, and refuse model names with a cloud suffix. Delete the `gh` path, which is off by default and undocumented in the README.

#### SEC-8: Base sync loads every changed blob into memory before checking size, so one large repository can crash the shared daemon

- Severity: low (confirmed). Covered by the v2 plan: no.
- Evidence: crates/intel-store/src/sqlite.rs:499-501 (reads all blobs) versus :515 (the 4 MiB check comes after); crates/intel-store/src/git.rs:118-124 (vec![0u8; size] for each blob, all kept in one map); Makefile:216-219 (MemoryMax=2G, Restart=always); crates/intel-server/src/backend.rs:102-137 (auto-sync triggers)
- Failure: A repo tracks generated .c, .js or .md files totalling more than about 2 GB. The first sync is OOM-killed, the service restarts, and that repo's index stays in 'building'. Every other session's in-flight query fails, and it happens again on each retry.
- One possible fix: Get sizes first (`git ls-tree -r -l`), skip anything over 4 MiB, and read, parse and insert in batches of about 64 MiB. Add a per-repo ceiling on files and total bytes that returns an honest incomplete state.

#### SEC-9: `aira-intel eval --base` passes an option into `git log`, which can overwrite any file

- Severity: low (confirmed). Covered by the v2 plan: no.
- Evidence: crates/intel-server/src/backend.rs:1530-1552 (rev is the first argument after `log`, with no --end-of-options); rust/aira-intel/src/main.rs:1099-1124; also util.rs:622 (`git merge-base HEAD <base>`, reachable over MCP)
- Failure: An agent is told, for example by a planted README, to run `aira-intel eval --base=--output=~/.bashrc`. The file is overwritten and the command reports an ordinary result.
- One possible fix: Resolve every caller-supplied ref once with `git rev-parse --verify --end-of-options <ref>^{commit}` and pass only the resulting SHA to other git commands.

#### SEC-10: The same security-critical code exists in several versions: three plugin runners, four path resolvers, three loopback checks

- Severity: low (confirmed). Covered by the v2 plan: no.
- Evidence: Runners: intel-log/src/plugin.rs:24, intel-tools/src/util.rs:425, intel-store/src/overlay.rs:154. PluginRunner::run_log_parser (plugin_runner.rs:237) is called only from tests/integration_tests.rs:442. Resolvers: intel-tools/src/util.rs:42, intel-store/src/sqlite.rs:3086, intel-verify/src/lib.rs:640, intel-log/src/diagnose.rs:357. Loopback checks: intel-proto/src/config.rs:178, intel-scout/src/http.rs:57, internal/app/intel_config.go:350. inspect.rs:363 runs the edges plugin again after overlay.rs:374 already ran it for a dirty tree
- Failure: A fix for the symlink escape lands in one resolver, and its tests pass. The other copies keep the hole, because nothing ties them together. This is already the current state: intel-verify and intel-log canonicalise, while intel-store and intel-tools do not.
- One possible fix: Move the runner and the reader into one low-level crate and delete the other copies, the unused run_log_parser path and its cache variant, and the query-time edges run. Parse the endpoint once into LoopbackEndpoint and have config validation call it. This shrinks the code while closing SEC-1, SEC-2, SEC-4 and SEC-5.

### Operations and resources

#### OPS-1: Auto-sync moves the one shared base index to whichever worktree queried last

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-server/src/backend.rs:1055-1071 (syncs the caller's own scope, compares the caller's HEAD); backend.rs:103-128 (triggers on base != head or overlay >= 25); crates/intel-store/src/sqlite.rs:464-494 (indexes HEAD of scope.worktree_dir into the DB keyed by common dir, deletes paths absent there); sqlite.rs:699-707 (rebuilds the FTS table when any row was purged). `git worktree list`: fastest-ee 195, stoner 11, flavour-kernel 9, aira 3. Plan section 3.4 restricts the trigger to 'a repo whose main checkout moved'; the code has no such check.
- Failure: Agent A on branch X and agent B on branch Y of fastest-ee both query during an hour. The base alternates X, Y, X about every 2 minutes. Each sync rewrites full-text tables covering 149,934 symbols and 33,059 doc sections, and queries fail or block meanwhile (OPS-2). A worktree with 30 untracked files alone causes a sync every 2 minutes.
- One possible fix: Pin the base to one ref: the main checkout's HEAD or the configured integration ref. Sync only when that ref moves, and delete the overlay-count trigger. The overlay already covers branch and dirty files. This removes code.

#### OPS-2: Every sync takes the index offline, and an interrupted sync leaves it offline until a manual sync

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: crates/intel-store/src/sqlite.rs:403-414 (commits status=building, complete=false before any work); sqlite.rs:831-837 (queries refuse unless ready); sqlite.rs:430-440 (any failure writes status=error); sqlite.rs:600-784 (holds the only connection mutex for the whole write transaction); backend.rs:103 (auto-sync refuses when the index is not complete); backend.rs:181-186 (detached thread, not joined at shutdown); backend.rs:1024-1027 (the comment names this hazard, but it was fixed only for --direct). No code path resets a stale 'building' at startup.
- Failure: An agent's query starts an auto-sync. The WSL box restarts, systemd-oomd kills the unit, or `make install` restarts it before the commit. From then on every query in every worktree of that repo returns 'unevaluated' until someone runs `aira intel sync`.
- One possible fix: Delete the building/error pre-write when a complete base already exists, and let the final transaction swap the data. Read through a separate WAL connection so readers keep the old snapshot. Record the last sync error as its own field.

#### OPS-3: Whole-repo indexing runs inside the always-on daemon, outside AIRA admission, and has already been oomd-killed

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: Makefile:202-222 (no Slice=, MemoryHigh=1536M, MemoryMax=2G); live cgroup is app.slice/aira-intel.service; internal/install/assets/oomd/user-slice-oomd.conf:9 and user-service-oomd.conf:6 (kill on pressure at 40%). Unit journal 2025-12-22 equivalent entry dated 2026-12-22T01:50:58: 'systemd-oomd killed 1 process(es)', 31min 13s CPU, 1.5G memory peak, 10.5M swap peak, 9 minutes after start. Live: memory.peak 1612656640 against memory.high 1610612736, memory.events high 1631. crates/intel-store/src/git.rs:64-125 and sqlite.rs:508-510 (all changed blobs read into one map; the 4 MB file limit is applied only afterwards, sqlite.rs:515).
- Failure: A first index or `--force` of a repo larger than fastest-ee throttles at 1.5G, builds pressure, and oomd kills the daemon. All repos lose the service, and the repo being indexed stays 'building' (OPS-2).
- One possible fix: Run indexing as a one-shot process: `aira confine --name intel-index-<repo> -- aira-intel index --direct`. SQLite WAL already allows a second writer process. The daemon then only reads and can have a much smaller cap. Read, parse and commit in bounded batches, and check blob size before reading.

#### OPS-4: diff_diagnostics runs project checkers inside the daemon's 2G cgroup, and their timeout does not bound the call

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: crates/intel-tools/src/impact.rs:873-889 and 583-589 (runs configured checkers, 15 s limit); crates/intel-tools/src/util.rs:496-512 (kills only the direct child, then joins the stdout/stderr readers); crates/intel-server/src/lib.rs `_ =>` arm of dispatch_routed (fast pool, no timeout). `systemctl --user show aira-intel.service -p OOMPolicy` returns stop. fastest-ee's config enables ruff and pyright; code supports `cargo clippy` and `go vet`.
- Failure: Two agents call `aira_impact --op diff_diagnostics` on fastest-ee. Two pyright processes share the daemon's 2G, one is OOM-killed, and systemd stops the service. Every other agent's query fails, and an in-flight auto-sync leaves its repo stuck.
- One possible fix: Smallest fix: remove checker execution from the daemon and return the command to run, as preflight already does for tests. If it stays, launch it through `aira confine`, in its own process group, and kill the group on timeout.

#### OPS-5: The ollama unit has no memory cap, no VRAM reservation and no slice

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: Makefile:228-257 (no MemoryMax, no Slice, no `aira confine`; OLLAMA_MAX_LOADED_MODELS=2, KEEP_ALIVE=10m). Live cgroup app.slice/aira-ollama.service: memory.max max, memory.peak 12413612032. A second daemon, /system.slice/ollama.service, is also running (peak 7676649472). internal/daemon/vram.go:39-56 (admission counts granted leases plus nvidia-smi free). docs/guide/code-intel.md:143-149 promises VRAM admission through `aira confine --service --vram 9G`.
- Failure: The models have unloaded after 10 minutes idle. AIRA admits a confined 12G GPU job against the free VRAM. An `embed` or `scout` call then makes ollama load a model on the same 16 GB card, and one of the two fails to allocate or falls back to slow shared memory.
- One possible fix: Make the unit's ExecStart `aira confine --service --name aira-ollama --vram <N>G --memory-max <N>G -- ollama serve`, or delete the target and keep only `gpu-cmd`. Delete the unused vram_budget setting. Decide whether the system-wide ollama should run at the same time.

#### OPS-6: Client timeouts are far below real sync and embed times, so successful work is reported as failed

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: internal/intelclient/client.go:24-26,227-231 (15 s for every call; cmd/aira/intel.go sets no other timeout for sync or embed); rust/aira-intel/src/main.rs:20-21 (30 s sync, 300 s embed); internal/install/registry.go:324-333 (a sync error logs a warning and skips embed). Durations in ~/.local/state/aira/intel-metrics.jsonl: sync fastest-ee 273325 ms, flavour-kernel 249570 ms, stoner 225262 ms; embed fastest-ee 3363915 ms, stoner 953426 ms, flavour-kernel 625003 ms. sqlite.rs:173 (one sync lock for all repos).
- Failure: `./install.sh` after an upgrade prints a sync failure for three of four repos and skips their embedding refresh. `aira intel embed` on any large repo always reports a timeout at 15 s, and a retry queues a second run.
- One possible fix: Run sync and embed as the foreground one-shot confined process from OPS-3, so there is no RPC timeout to choose and the exit code is real. Until then, have the RPC return 'started' and let status show progress.

#### OPS-9: Status, doctor and the GPU environment overrides do not show or affect the real service

- Severity: medium (confirmed). Covered by the v2 plan: partly.
- Evidence: rust/aira-intel/crates/intel-server/src/lib.rs handle_health (always returns IndexState::missing()); observed `aira intel status` in this repo: index_state status 'missing', complete false, while the database meta says ready at 00cab685. docs/guide/code-intel.md:52 presents status as the per-repository check. crates/intel-server/src/doctor.rs:92-125 (no memory, nice, slice, restart or VRAM check). backend.rs:1083-1092 (AIRA_INTEL_* read from the daemon's environment); Makefile:208 (the unit sets only PATH).
- Failure: An agent sees 'missing' and starts an unnecessary sync, which takes the index offline (OPS-2). Someone exports AIRA_INTEL_EMBED_URL, runs `aira intel embed`, and is told embed_url is not configured.
- One possible fix: Have status send the repo scope and return the real index state. Add cgroup peak versus limit, last kill reason, database size and base age to doctor. Drop the environment overrides, or document them as --direct only.

#### OPS-7: Default install fails without a suitable Rust toolchain, and releases ship no aira-intel

- Severity: low (plausible). Covered by the v2 plan: no.
- Evidence: Makefile:262-269 (install-aira, then install-intel, then `aira install` last); Makefile:191-192 (plain cargo build); rust/aira-intel/Cargo.toml rust-version = 1.95; install.sh:7 (intel on by default); README.md:154 (calls Rust optional). .github/workflows/release.yml builds and publishes only aira-linux-amd64/arm64 and never calls dist-intel (Makefile:277). .github/workflows/ci.yml has no cargo, rust or intel step. The unit exists only in the Makefile; internal/install/install.go has no intel reference.
- Failure: On a fresh Ubuntu machine with distro Rust, the documented `./install.sh` ends with a cargo error. A new aira binary is in place, but there is no aira.slice or daemon, so confinement is not set up.
- One possible fix: Run `aira install` before the intel steps, and make a missing or old cargo a loud skip. Publish aira-intel from release.yml and add test-intel to CI. Move the unit into internal/install as an embedded asset like aira-daemon.service, with a disable path.

#### OPS-8: Index files use 2.4 GB for four repos, with no limit, cleanup or size report

- Severity: low (confirmed). Covered by the v2 plan: no.
- Evidence: ~/.cache/aira/intel: fastest-ee .sqlite 1085452288 bytes plus WAL 422926272; stoner 344203264 plus 93173832; flavour-kernel 303386624 plus 72479072; aira 148496384 plus 59307432. crates/intel-store/src/schema.rs:73-84 (WAL mode, no journal_size_limit). No wal_checkpoint, VACUUM or file removal anywhere in crates/intel-store/src. Row counts: fastest-ee 813,658 edges for 13,680 files.
- Failure: Repos are cloned, renamed or moved over months. Each old path leaves up to 1.5 GB in the cache that no AIRA command lists or removes.
- One possible fix: Set PRAGMA journal_size_limit (64 MB, say) and run a truncating checkpoint after each sync. At service start, delete databases whose stored repo_common_dir no longer exists. Report size in status and doctor.

#### OPS-10: Unused and conflicting ways to start the daemon

- Severity: low (confirmed). Covered by the v2 plan: no.
- Evidence: internal/intelclient/client.go:153,235-253,518-570 (AutoStart/DefaultAutoStart; only client_test.go:226 and 246 set AutoStart); docs/examples/fastest-ee-intel/README.md:50-53 (`aira confine --service --name aira-intel -- aira-intel serve`); Makefile:202-222 (no StartLimitIntervalSec=0, unlike internal/install/assets/aira-daemon.service.in:4; systemctl shows burst 5 in 10 s, RestartSec=2); crates/intel-server/src/socket.rs bind_unix_socket (AlreadyRunning error if the socket is live).
- Failure: A user follows the fastest-ee README while aira-intel.service is restarting. The confined copy wins the socket, and the service fails repeatedly until systemd stops retrying. When the manual copy ends, there is no daemon.
- One possible fix: Delete AutoStart, DefaultAutoStart, StartServer and their tests. Fix the README to use the unit. Add StartLimitIntervalSec=0 to match aira-daemon.service.

### Tests and gates

#### T1: No gate runs any Rust test, clippy or the Python adapter tests

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: Makefile:158 (ci-steps: fmt-check vet build test claude-mod-check), Makefile:167-168 (intel deliberately kept out of ci), Makefile:271-275 (test-intel and clippy-intel, which no target calls), .github/workflows/ci.yml:16-74 (setup-go jobs only), docs/examples/fastest-ee-intel/README.md:25 (the only reference to test_adapters.py in the repo)
- Failure: An agent edits crates/intel-store/src/overlay.rs so that a worktree reports master's line numbers. regression_pr4569 would catch it, but pre-push and GitHub Actions are both green, the change merges, and `make install` ships the binary.
- One possible fix: Add a GitHub Actions job `intel` that runs `make test-intel clippy-intel` and `python3 docs/examples/fastest-ee-intel/test_adapters.py`. Locally, have pre-push also run `make test-intel` when the pushed diff touches rust/aira-intel/ or internal/intelclient/. Keep `make ci` Go-only for everyone else.

#### T3: A failing edges plugin during sync deletes every stored plugin edge and reports the index as ready; the failure test covers a different code path

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-store/src/overlay.rs:154-250 (run_edges_plugin returns an empty Vec on spawn failure, timeout, non-zero exit and bad JSON lines), rust/aira-intel/crates/intel-store/src/sqlite.rs:758-778 (runs the plugin, then DELETE FROM edges WHERE confidence = 'plugin', then writes Ready), overlay.rs:376 (same swallow in the per-worktree overlay), overlay.rs:475-487 (the only unit test, which checks child environment variables), crates/intel-tools/tests/integration_tests.rs:1783 (failure test, using a mock store and PluginRunner)
- Failure: On fastest-ee a background sync runs while the machine is busy and scripts/intel_edges_plugin.py passes its 10 s limit. All mesh_calls and contract_binds edges are deleted and the index is marked ready and complete. `aira_impact preflight` on a contract file then reports no mesh or contract consumers, with status ok. That is a fabricated zero.
- One possible fix: Delete run_edges_plugin and use the PluginRunner implementation in both places, moved to a crate both can use. On failure during sync, keep the previous plugin edges and return a warning in the sync result and index_state. Test: sync with a working plugin, break the plugin, sync again, then assert the old edges survive and a warning is present.

#### T4: A sync interrupted by a restart leaves the index 'building' indefinitely; the daemon's real auto-sync path has no test

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-store/src/sqlite.rs:402-414 (commits status=building before the work starts), sqlite.rs:2484-2502 (status read back as is), crates/intel-server/src/backend.rs:102 (auto-sync refuses when the index is not complete), backend.rs:1022-1027 (comment acknowledging this for --direct), backend.rs:1671-1762 (auto-sync test uses closures only; step 5 asserts an incomplete index never triggers), src/main.rs:395 (the only production use of with_auto_sync(true)), cmd/aira/intel_e2e_test.go:187 (the end-to-end test turns auto-sync off), Makefile:226 (install restarts the service)
- Failure: The service is stopped, or killed at its 2 GB limit, during a background sync, and systemd restarts it. Every aira_inspect and aira_impact call in every worktree of that repository answers 'build is currently in progress' until a person notices and runs `aira intel sync`.
- One possible fix: Prefer removing state. When a ready index already exists, do not write 'building' at all: the final transaction swaps data and status together, so readers keep the old base plus their live overlay. Keep 'building' only for the first ever build, and treat it as missing at daemon start. Tests: (1) drop the store mid-sync, reopen, assert queries still answer; (2) LiveBackend with auto-sync on, commit to the repository, query, wait, assert base_sha advanced and queries succeeded throughout.

#### T5: Redaction misses common secret shapes, and the tests check only shapes the patterns already match

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-proto/src/redact.rs:22-76, crates/intel-proto/tests/contract_tests.rs:616-646, crates/intel-store/tests/store_tests.rs:662-692, crates/intel-log/tests/diagnose_fixtures.rs:1022-1072
- Failure: A test failure log contains a database URL with its password, or a dumped JSON config with a client_secret. aira_diagnose returns it unredacted into the agent transcript, with redacted=false.
- One possible fix: Replace the single sample test with a table of leak shapes (JSON, YAML, env, URL, vendor prefixes), each with a synthetic value, plus a table of ordinary code that must not be altered. Then fix the patterns: allow an optional quote before the separator, match any URL scheme, add sk_live_, sk_test_, rk_live_ and whsec_, and add secret_access_key. Consider refusing slices from *.env, *.pem and *.tfvars files outright, which is simpler and safer than patterns.

#### T2: The only Go-to-Rust end-to-end test skips in CI and in fresh worktrees, and the skip counts as a pass

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: cmd/aira/intel_e2e_test.go:20-42, rust/aira-intel/.gitignore:1 (/target/), Makefile:90 (go test without -v), internal/cgrouptest/cgrouptest_linux.go (SkipOrFailRealCgroup, the pattern the repo already uses)
- Failure: The Rust side renames `start_line`, or the Go side sends a parameter Rust does not know. Every other Go test uses a fake server that accepts anything. The one test that would fail prints nothing and the package reports ok. Separately, on a checkout holding last week's release build, the test passes against last week's Rust code.
- One possible fix: Add AIRA_REAL_INTEL=1, which makes a missing binary fatal, and set it in the CI job from T1 after building. Add a `make test-intel-e2e` target that builds the binary and passes its path in AIRA_INTEL_BIN. Drop the target/ search, so the test runs only against a binary it was explicitly given.

#### T6: Rust tests write into the user's real telemetry file, corrupting the numbers the v2 plan will decide on

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-server/src/lib.rs:78-90 and 268-280 (metrics_path None falls back to the real path), crates/intel-server/tests/e2e_wired.rs:247 and 775, crates/intel-server/tests/server_integration.rs:321-776, src/main.rs:1405 (all use ServerConfig::new without metrics_path), contrast e2e_wired.rs:1196 which sets it, docs/plans/2026-12-23-aira-intel-v2-and-5080-eval-plan.md section 3.6
- Failure: The plan wants a week of real usage to compare against the pre-release baseline. `aira intel metrics` reports call counts, error rates and p95 latency dominated by mock-backend test runs, and a decision to keep or drop a tool is made on them.
- One possible fix: Make the fallback explicit: ServerConfig::new leaves telemetry off when metrics_path is None, and only cmd_serve sets the real path. That removes the leak for every current and future test. Do the same for installs_path. Clear the existing file, or filter out those three names, before using it as evidence.

#### T7: Go and Rust each test the wire contract against themselves; nothing shared ties them together

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: internal/intelclient/protocol.go:96-178, rust/aira-intel/crates/intel-proto/src/tools.rs (no deny_unknown_fields on parameter types), internal/intelclient/client_test.go:309-374, crates/intel-proto/tests/contract_tests.rs:684, crates/intel-server/tests/server_integration.rs:816 (the one shared file, a config), internal/app/intel_config_test.go (never loads that file), docs/examples/fastest-ee-intel/test_adapters.py:53-92 (a third hand-written copy of the config rules)
- Failure: A new optional parameter, for example a filter on aira_impact, ships in the Go client. The installed daemon has not been restarted. It ignores the field, answers the unfiltered question with status ok, and nobody is told.
- One possible fix: Commit one directory of golden JSON requests and responses, one per tool and operation, under docs/specs/. The Go test asserts its client produces exactly those requests and decodes those responses; the Rust test asserts it parses them and re-serialises them identically. Reject unknown parameter fields in Rust, so skew becomes E_ARGUMENT_INVALID. Load the reference config in the Go test and delete the Python schema test.

#### T8: The main CLI round-trip tests cannot fail when flags are dropped

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: cmd/aira/intel_test.go:83-156 (asserts only tool name and worktree for 13 commands), cmd/aira/mcp_intel_test.go:103-150 (same for the five MCP tools), rust/aira-intel/src/main.rs:1390-1560 (a stub backend answers 'unevaluated' to every repository tool, and the test expects exit 3 each time)
- Failure: `aira intel impact --base release-1` stops forwarding `base`. The tool compares against the default branch and returns a plausible but wrong blast radius. Every Go and Rust test passes.
- One possible fix: Add a wantParams JSON column to the existing Go table and to the MCP call list and compare it exactly. This changes two tests rather than adding any, and the values can be the golden requests from T7. Delete TestClientV2WireParamsAndTools and the parameter half of TestCLIIntelV2WireParamsAndDoctorFormatting once the table covers them.

#### T9: Budget tests check only that the 'truncated' flag is set, never that the answer fits the budget

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-tools/tests/integration_tests.rs:772-796 (inspect), 1903-1921 (docs section), 2190-2209 (batch), 2336-2351 (map); crates/intel-log/tests/diagnose_fixtures.rs:1142-1172; no estimate_tokens call in any of those files
- Failure: A change stops charging caller edges to the budget. A request for 500 tokens on a widely used symbol returns far more, with truncated=true still set because the slice was cut. All tests pass, and the feature consumes the context it was built to save.
- One possible fix: Write one parameterised test over all tools and several budgets, on a fixture with 200 callers. Assert that estimate_tokens(serialised data) is at most the budget plus a fixed, documented envelope allowance, and that truncated=false implies the full counts. Report total against returned for each list, as aira's `confine --budget` output already does.

#### T10: Test fixtures write git identity with an unscrubbed environment, so an inherited GIT_DIR would hit the real repository

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: cmd/aira/intel_e2e_test.go:44-56 and 124-126 (os.Environ plus `git config user.name` and `user.email`), rust/aira-intel/crates/intel-server/tests/e2e_wired.rs:27-47 and 101-103 (same, no environment scrub), .githooks/common.sh:12-17 (AIRA-46: this already corrupted the shared repository once), cmd/aira/entry_cli_test.go:31 (the neighbouring test uses gitcontext.ScrubbedEnvironment), crates/intel-store/src/git.rs:313-321 (production git calls do not scrub either)
- Failure: An agent runs the end-to-end test from a git hook, a `git rebase --exec` step or any shell with GIT_DIR set. `git config user.email e2e@aira.local` lands in the shared .git/config, and later commits in every worktree carry a fake author.
- One possible fix: Delete the `git config user.*` lines. Clear all GIT_* variables in both fixture helpers and in the Rust git_command. Add one Rust test that sets GIT_DIR to a decoy on the child command and checks the right repository is read, mirroring TestReadOnlyGitEnvDisablesOptionalLocksAndTerminalPrompt.

### Scope and evidence (questions for the owner)

#### N1: `callers` returns an empty set with status ok and truncated=false for Go methods called through a receiver

- Severity: high (confirmed). Covered by the v2 plan: partly.
- Evidence: rust/aira-intel/crates/intel-store/src/sqlite.rs:1572 (`WHERE dst = ?1`) and :3049-3062 (expand_edge_dst_targets); rust/aira-intel/crates/intel-tools/src/inspect.rs:675-685; rust/aira-intel/crates/intel-tools/src/impact.rs:209; internal/daemon/board.go:74 and :102
- Failure: An agent told by CLAUDE.md to prefer aira_inspect over grep asks who calls a method, gets an authoritative empty list, and changes the signature or deletes the method as dead code. This is the fake zero that AIRA's own tri-state rule forbids.
- One possible fix: Store the trailing identifier of each call in its own column and match on that, labelling every hit as a name match. Return `unevaluated` or an explicit 'name-only, receiver not resolved' note rather than an empty set. If that is not worth doing, delete callers, callees and blast radius and let agents use `git grep -nw`, which took 54 ms here and was correct.

#### N2: The +77% recall evidence for vector search is mostly answer leakage

- Severity: high (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-server/src/backend.rs:1408-1432 and :1531-1609 (cases come from HEAD's log, index is HEAD's, parent_sha is only recorded); rust/aira-intel/crates/intel-store/src/sqlite.rs:1114-1158 (embeds commit subject plus 'files: ...'); docs/plans/2026-12-21-aira-code-intel-swarm-plan.md ws5 item 6 (specifies replay at parent_sha)
- Failure: The v0.57 wave turns embed_url on by default on the strength of the +77% figure, committing every host to a GPU service and model for a lift that largely disappears on questions whose answer is not already a commit message.
- One possible fix: Discard the existing arm 2 and arm 3 results. If retrieval is evaluated again, index at parent_sha in a throwaway worktree, exclude the case commit and later ones, and add a plain `git grep` arm. Do not promote embeddings on current evidence.

#### N3: No measurement of agent outcomes exists; the harnesses measure latency and file recall only

- Severity: high (confirmed). Covered by the v2 plan: partly.
- Evidence: docs/dev/aira-intel-benchmark.py:1-16 and :568; docs/dev/aira-intel-eval-matrix.py:42-51 and :575-580 ('PASS (pending 10-task replay)'); swarm plan section 6.2 item 5; v2 plan sections 5.2 and 7 (Wave B item 3)
- Failure: Work keeps going into ranking and GPU tuning while the number that justified the project is never checked, so an unhelpful or harmful tool cannot be told from a good one.
- One possible fix: Before any further feature, run 10 real past tasks with and without the tools, on the same model, and record turns, total tokens and whether the result was correct. Write the keep/delete rule first, as docs/dev/agentic-development-loop.md:194 requires for measurement work. About a day of agent runs would settle more than the 1,457 lines of harness have.

#### N4: Agents have not used the feature since it shipped

- Severity: high (confirmed). Covered by the v2 plan: partly.
- Evidence: CLAUDE.md:100-102 (instruction to prefer the tools); ~/.local/state/aira/intel-metrics.jsonl; Claude transcripts under ~/.claude/projects, 1,636 files with calls since 2026-12-21T19:43Z
- Failure: A 2 GB-capped daemon, 1.9 GB of index files and five extra tool schemas are carried by every install for no benefit, while plans assume adoption.
- One possible fix: Treat adoption as the gate for keeping each tool. Put the one or two useful operations where agents already are: a short CLI command whose plain-text output is smaller than the grep and sed it replaces. Re-count from transcripts after a week and delete whatever is still at zero.

#### N5: Delete the local-LLM scout, verifier, cache and reranker: they failed their gate

- Severity: medium (confirmed). Covered by the v2 plan: partly.
- Evidence: rust/aira-intel/crates/intel-scout/ (5,454 lines), rust/aira-intel/crates/intel-verify/src/lib.rs (1,334 lines), rust/aira-intel/crates/intel-server/src/embed.rs (990 lines); gate at docs/dev/aira-intel-eval-matrix.py:47-48; results in ~/tmp/aira-eval-matrix/arm0-to-arm3-full.md (uncommitted)
- Failure: About 7,800 lines of HTTP, prompt, slot, retry, cache and verification code need maintenance and security review for a mode that is off by default and measured worse than leaving it out.
- One possible fix: Delete intel-scout's LLM client, prompt, cache, warm-cache, reranker and slot pool, all of intel-verify, and the `gpu-cmd` and install-ollama-service targets. If a search operation is kept, move the full-text ranking (a small part of retrieval.rs) behind `docs --op search`.

#### N6: Vector search does not earn its GPU, service and model dependency

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-server/src/embed.rs; rust/aira-intel/crates/intel-scout/src/retrieval.rs:444-466; Makefile:230-257; ~/tmp/aira-eval-matrix/arm2-fast/embed_stats_fastest_ee.json (uncommitted)
- Failure: Enabling it adds a second long-running service that competes for the same RTX 5080 as real jobs, and embeddings that go stale unless someone re-runs `embed`.
- One possible fix: Delete the embedding pipeline, vector codec, embeddings table and ollama service. Reopen only if a leak-free eval with a grep arm shows a lift on ledger or design-document questions, the one place where vocabulary mismatch is plausible.

#### N7: SCIP ingestion, structured queries, PR snapshot and commit full-text index are capabilities nobody feeds or reads

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-parse/src/scip.rs (471 lines); rust/aira-intel/crates/intel-store/src/sqlite.rs:910-1012, :713 and :742 (fts_commits); rust/aira-intel/crates/intel-tools/src/impact.rs:440-1402 (diff_diagnostics), :1403-1553 (pr_snapshot), :1554-1925 (query_structured)
- Failure: Each surface is schema text in every agent's context and parser code to keep working against changing tools, with no user who would notice if it broke.
- One possible fix: Delete SCIP, query_structured, pr_snapshot and fts_commits now, about 1,100 lines. Give diff_diagnostics one week of transcript counting, then keep or delete it.

#### N8: For the simple cases, answers cost more tokens than the grep and sed they replace

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: Live queries on master's ready index against internal/daemon/board.go; output shape from rust/aira-intel/crates/intel-tools/src/inspect.rs:325-500
- Failure: An agent pays three to four times the tokens for an incomplete outline and then has to page the file anyway, which adds turns instead of removing them.
- One possible fix: Print plain text by default: `start-end signature` per line for outlines, only the source for a symbol. Drop repeated blob_sha, id, language and envelope fields, and leave imports out of callees. Outlines should never truncate silently below grep's output.

#### N9: Built and extended without the review, ticket and gate steps this repository requires

- Severity: medium (confirmed). Covered by the v2 plan: no.
- Evidence: git log: 9fb1628f (21 Dec 20:16) to fe46e6c3 (21:56); f746b1fa tagged v0.55; `git diff --shortstat f746b1fa 00cab685 -- rust/aira-intel` = 34 files, +9,810/-1,420; docs/review-and-merge-policy.md:10-28; v2 plan section 5.2
- Failure: Defects such as N1 and N2 pass because the people-equivalent step that would read the code and the eval never happened, and failed gates do not stop the next wave.
- One possible fix: Pause v2 feature work. Run the repository's necessity pass first, with the deletion list below as its input, then one adversarial review of whatever survives. Make a failed gate stop the wave rather than annotate it.

#### N10: The adoption telemetry is polluted by test runs

- Severity: low (confirmed). Covered by the v2 plan: no.
- Evidence: rust/aira-intel/crates/intel-server/src/metrics.rs:102-113 (falls back to $HOME/.local/state/aira); rust/aira-intel/crates/intel-server/src/lib.rs:268-278; fixture slugs at rust/aira-intel/crates/intel-server/tests/e2e_wired.rs:110 and :684
- Failure: `aira intel metrics` reports hundreds of calls and an 'ok' rate, and someone concludes that agents are using the tools when none are.
- One possible fix: Delete the metrics module (606 lines) and count from transcripts, which already hold the answer. If it is kept, disable it unless the process was started as `serve` on the default socket.

## Where reviewers disagreed

- Repair or remove the index. The architecture, index, protocol, faces and ops reviews propose fixing it, while the necessity review proposes deleting it. I side with deletion, subject to the replay: the proposed caller repair is a name match, which grep already provides, and the other index faults disappear with it. The case for keeping it is cross-file search and fastest-ee's service and contract edges, which grep cannot reproduce.
- Embeddings. ARCH-10 says keep retrieval and embeddings, while N6 says delete them. IDX-5 suspected answer leakage but did not measure it; N2 did (118 of 120 cases had their own commit embedded). I follow N2. IDX-4, IDX-8 and IDX-9 describe embedding faults that need no fix if the layer goes.
- The LLM layer. ARCH-10 says delete it if its gate fails. It has already failed: 25% against 85%.
- Log diagnosis. The necessity review keeps the Rust parsers as one of the best parts, while the diagnose review measured about 6% success through the main path and wants them replaced in Go. Both agree the job is worth doing, and I follow the measured evidence.
- Repo commands. SEC-1 proposes a trust gate, ARCH-7 has Go run checkers through confine, LOG-7 deletes the log hook and OPS-4 returns the command to the agent. I chose not executing them at all, because it needs the least code.
- Failed install. ARCH-3 says a failed Rust build is hidden and the install continues, while OPS-7 says the install stops before `aira install`. The Makefile supports ARCH-3: the steps are joined with ';' with no `set -e`, so the failure is discarded. OPS-7's points about missing release binaries are separate.
- When the edges plugin runs. T3 says impact does not call it, while SEC-1 says queries do. The code supports SEC-1: the overlay runs the plugin on a query when the worktree has changed files. T3's main point, that a failed sync wipes stored edges, is confirmed in the code.
- Plugin output limits. SEC-5 says query-time edges plugins have no output cap. The store's edges runner does cap stdout, so that part is wrong for this copy. I did not check the claim for impact plugins and checkers.
- Size of the caller gap. The reviews quote 703 of 722 methods, 35,470 of 60,655 edges and 63,876 of 98,868 edges. These count different things and must not be added or compared. All point to the same defect.
- Severity and size labels differ. Redaction is medium in SEC-3 and high in T5. The caller defect is critical in two reviews and high in one; I treat it as critical. Index size is quoted as 1.9 GB (main files) and 2.4 to 2.5 GB (with write-ahead logs), and both are right.

## Not covered

- No one has measured whether agents finish tasks with fewer turns or tokens. The proposal to keep outline, symbol body and Markdown section is a reasoned bet, not a result.
- The adoption window is about two days, just before a holiday, and covers Claude transcripts only. Some sessions may have started before the tools were installed. Zero use is a warning, not proof.
- The stateless replacement is unproven. Its size, its speed on large repos and its caller accuracy were not tested. I timed only one `git grep` on fastest-ee.
- Most failures were traced in code and not reproduced: the stuck index after a crash, the branch fight, the file escapes, repo command execution, plugin timeouts and Go log mis-attribution. No Rust test, build or attack was run.
- The corrected embedding figure (about +5%) is an estimate that drops one leaked file per case. It was not a clean re-run, and I did not recompute it. Later commits and files created by the PR still leak in all arms.
- The evaluation cannot support embeddings for design or ledger questions: ledger recall is identical (65.87%) in all four arms, so that metric does not separate them.
- The log-diagnosis percentages come from an approximate Python port of the parsers, not from the real diagnoser.
- No one asked the owner or the fastest-ee sessions which plugin edges or checker comparisons they rely on. Check this before deleting the hooks, because fastest-ee is the only repo that configures them.
- Not reviewed: hostile .git/config in a cloned repo, parser robustness on hostile files, arm64 and non-systemd installs, and uncommitted work in the v2 worktree.
- Removal needs an owner step that no review covers: stop and remove the aira-intel and aira-ollama user services, the cache files and the installed MCP entries on this machine.

## State machines seen in the committed code

From the state-machine study of the same date, read from master only; reported at the level that should survive a rewrite.

Intended stack as the reader saw it: Read from master source only; nothing was run. Paths: S = rust/aira-intel/crates/intel-server/src, ST = rust/aira-intel/crates/intel-store/src, SC = rust/aira-intel/crates/intel-scout/src.

The purpose is to answer read-only code questions with facts true for the caller's worktree, or to say honestly 'unevaluated'. That needs FIVE explicit machines and a few pure derivations. Today there are about 14, mostly implicit.

L0 SERVICE (owner: systemd plus one installer; the process owns only its socket)
  Unit: absent -> installed -> running(build id) -> stopped/failed.
  Process: binding -> serving -> draining -> gone.
  Go never starts the process. It observes one of {not-installed, not-running, serving, incompatible}.

L1 PUBLISHED INDEX, one per repo_common_dir (owner: one Rust store module, one SQLite DB)
  States: Absent | Published{generation, base_sha, config/schema hash}.
  The only transition is publish(new generation), in the same transaction as the rows. 'building' and 'error' are NOT index states. A failed or killed build leaves the previous generation published and readable.

L2 REPO WRITER, one per DB, the only component allowed to write (child of L0, publishes into L1)
  Idle -> Running{kind: sync|scip|embed|warm, target, started} -> Idle{last_outcome}. Requests that arrive while Running are coalesced (at most one pending).
  Auto-sync is a trigger policy that sends a request here, not a second machine. Exclusion across processes is an OS lock whose release on death IS the crash transition. The CLI's --direct mode either takes the same lock or is read-only.

L3 REQUEST (one state per side, no shared state)
  Go: new -> connecting -> awaiting -> done{answered | unavailable | timeout | protocol error}.
  Rust: admitted(pool) -> running -> done | abandoned(deadline), with the deadline carried in the request so abandoned work stops.
  A request pins one L1 generation and one worktree overlay at the start.

L4 SCOUT RUN (child of L3): retrieving -> drafting -> verifying -> repairing(n<=2) -> verified | facts_only(reason). It takes one GPU slot from a single process-wide pool.

DERIVED, never stored as status
  - Worktree view (exact | base+overlay(n) | cannot-compute) = f(base_sha, git diff).
  - Embedding coverage = f(rows whose model and blob sha match the published generation).
  - GPU capability = f(config + env) for 'configured' and a probe or last call for 'reachable'.
  - Brief-cache validity = f(cited blob shas).
  - doctor and status output = a projection of L0-L2.

FACTS HELD ON BOTH THE GO AND RUST SIDES TODAY
  1. Index status: Rust meta table. Go invents 'missing' for every transport failure.
  2. Response status, code and exit mapping: cmd/aira/intel.go intelResponseExit and S/backend.rs:1646.
  3. Socket path precedence: internal/intelclient/client.go DefaultSocketPath and intel-proto rpc.rs resolve_socket_path_from.
  4. Repo/worktree identity: Go gitRepoScope uses filepath.Clean. Rust doctor.rs resolve_git_scope_for_dir uses canonicalize. A symlinked path can therefore hash to two databases.
  5. Whether an embedder is configured: Go projectHasEmbedURL reads the raw config only. Rust also applies AIRA_INTEL_EMBED_URL.
  6. 'Service is running': Go AutoStart, the Rust CLI's sock.exists(), the systemd unit, and doctor.
  7. The .aira/config intel schema and validation: internal/app/intel_config.go and intel-proto config.rs.
  8. Request timeouts: Go 15 s for every tool; Rust CLI 30 s, or 300 s for embed; server scout 9 s, embed and sync unbounded.
  9. Registered projects: Go writes installs.json, Rust doctor parses it.
Rule for the rewrite: Rust owns 1, 4 (canonicalisation), 5 and the exit bucket (send it in the response). Go owns 9 and the unit. Neither side reports a state it did not observe.

#### Base index lifecycle (meta.status)

- Governs: The shared per-repository SQLite index: may it be queried, and for which commit.
- Today: explicit-leaky. States: missing (no DB file, or no meta.status row); building; ready; error; unnamed: ready with complete=0; unnamed: building left by a dead process; unnamed: building/error over a complete previous index
- State lives in: SQLite meta rows status, complete, base_sha, repo_common_dir, updated_at in <cache>/aira/intel/<hash>.sqlite, plus DB file presence. Mirrored on the wire as index_state.
- Overlaps: Repo writer: 'building' in the DB, AutoSyncController.in_flight, sync_lock and a waiting RPC all record 'a sync is running' and can disagree after a crash or with a second process. The Go client reports index 'missing' whenever the socket is unreachable, and health/ping report 'missing' on success (S/lib.rs:427, 443), so `aira intel status` prints index=missing for a ready index.
- Crash or restart: 'building' is committed before the work and outside the row transaction. If the process is killed, the old rows are intact but the status stays 'building' with complete=0, so every read is refused. Auto-sync requires complete=true (S/backend.rs maybe_spawn), so it never repairs this; only a manual sync does. A comment at S/backend.rs ~1024 acknowledges the leftover state, and commit 00cab685 avoided it for --direct only. A transient git or config error has the same effect through 'error'. Even a successful sync takes a good index offline for its whole duration.
- Suggested shape: make-explicit. Reduce to Absent | Published{generation, base_sha, config hash}. Delete the building and error values, the complete column and the status write before the work. 'A build is running' and 'the last build failed' belong to the repo writer. Keep one readiness gate, in the store, returning a typed reason. In the envelope use index_state: null for 'not asked' or 'not observed', never 'missing'.

#### Repo writer (sync / index / SCIP ingest)

- Governs: Who may rebuild a repository's index, and the outcome of that rebuild.
- Today: implicit. States: idle; waiting on sync_lock (invisible); reading git; parsing; in transaction; committed; failed; orphaned (client gave up, work continues)
- State lives in: Mutex<()> sync_lock (ST/sqlite.rs:173), thread position, meta.status='building', and an open SQLite transaction.
- Overlaps: meta.status, AutoSyncController.in_flight, and the client's timeout view: Go gives up at 15 s for every tool including sync (internal/intelclient/client.go DefaultTimeout), while the server runs sync with no deadline and no cancel.
- Crash or restart: SQLite rolls the rows back, but 'building' remains (see base index). On daemon shutdown, connection threads are joined (S/socket.rs:354) but the detached auto-sync thread is not, so a service restart can kill it mid-build. The last error is not stored anywhere; auto-sync discards the result (`let _ = store.sync_with_report_shared`).
- Suggested shape: make-explicit. One RepoWriter module per DB: Idle{last_outcome} -> Running{kind,target,started} -> Idle, with one coalesced pending request. Hold an OS file lock on the DB for its lifetime so process death releases it. Compute the delta inside the write transaction, or compare the generation at commit. Sync RPC returns 'accepted, job id' or waits within the caller's deadline. Install sends a request instead of running its own copy. Expose state and last error through status/doctor.

#### Auto-sync trigger

- Governs: When a read request should start a background sync.
- Today: implicit. States: never triggered (no map entry); in flight; debounced (<120 s since last trigger); eligible
- State lives in: HashMap<repo_common_dir, {last_triggered, in_flight AtomicBool}> in AutoSyncController (S/backend.rs:46-215), plus enable_auto_sync and the env var AIRA_INTEL_AUTO_SYNC.
- Overlaps: in_flight duplicates 'writer is running' and does not see syncs started by an RPC or another process. Its key is the repo but its inputs are per worktree. Two worktrees on different commits each see HEAD != base and take turns moving the shared base, about every 120 s of use. Uncommitted or untracked files are counted in overlay_files but a sync to HEAD cannot remove them, so 25 dirty files re-trigger indefinitely. Each trigger takes the index offline while it runs.
- Crash or restart: Memory only, so a restart clears the debounce. It never fires for 'building' or 'error', which are the states needing repair. Failure is dropped and not recorded.
- Suggested shape: merge. Merge into RepoWriter.request(reason). in_flight becomes the writer's Running state and last_triggered its last start time. Choose ONE base target per repo (for example the default branch tip) so worktrees cannot fight; everything else is overlay. Trigger only when the target commit differs from base_sha, never on overlay size alone.

#### Worktree view / freshness

- Governs: How the shared base relates to the caller's live files.
- Today: implicit. States: exact (HEAD == base, clean); base plus overlay(n files); base commit unreachable or diff failed; worktree gone
- State lives in: index_state.overlay_files and base_sha on the wire. OverlayCache (512 entries, ST/overlay.rs) and a thread-local per-RPC snapshot (ST/sqlite.rs ~75-125).
- Overlaps: Auto-sync recomputes 'stale' from the same inputs with another rule. Doctor prints overlay_files without judging it.
- Crash or restart: All in memory and rebuilt. If a sync commits in the middle of an RPC, later queries read the new base while earlier ones used the old, because require_ready_base is called again for every query and the generation is not pinned.
- Suggested shape: derive. Keep it derived, computed once per request into an immutable view {generation, base_sha, overlay | failed(reason)} that every tool reads. Failure makes the response unevaluated or adds an explicit gap, never zero. Use one read transaction per request so rows and base_sha come from one generation.

#### Embedding coverage

- Governs: Whether stored vectors match the current index content and the current model.
- Today: implicit. States: none; partial (interrupted run); current; stale content; mixed models; stale and unreachable (rows for deleted chunks)
- State lives in: SQLite table embeddings (key PRIMARY KEY, blob_sha, model, dim, updated_at), plus EmbeddingMatrixCache validated by a (count, max updated_at, sum rowid) fingerprint.
- Overlaps: Base index: its 'ready' says nothing about vectors, and doctor has no embedding check. Total count is exposed as if it meant coverage.
- Crash or restart: Rows persist one at a time, so an interrupted embed resumes by blob_sha, which is good. Until it finishes, the set is silently mixed.
- Suggested shape: derive. Report coverage = rows matching (model, blob_sha) over embeddable chunks. Search must filter to the current model and matching blob_sha. Key rows by (key, model) or drop other models at the start of a run. No stored status.

#### Embed job

- Governs: One run of the embedding pipeline.
- Today: implicit. States: queued on the scout pool; probing server; embedding batch k of n; backing off (attempt 1-2); pruning; done; failed after k batches; abandoned by client, still running
- State lives in: Loop variables in run_embed and embed_batch_with_retry (S/embed.rs), and a scout_pool worker.
- Overlaps: Client view: `aira intel embed` times out at 15 s while the server continues, so U_INTEL_TIMEOUT and a successful run describe the same job. A second attempt then runs alongside the first. It occupies a scout_pool worker, so two embeds block every scout, yet it takes no GpuSlotPool slot.
- Crash or restart: Restartable from the rows. Nothing records that a run was interrupted or how far it got. On service stop the connection thread is joined, so a long embed delays shutdown until it ends or systemd kills it.
- Suggested shape: merge. Merge into RepoWriter as kind=embed with progress {done,total}, single-flight per repo, and submit-then-observe over RPC. Keep the retry classifier as is.

#### Verified brief cache (two copies)

- Governs: Whether a stored scout answer may be reused.
- Today: implicit. States: absent; valid; stale (a cited blob changed); in memory only; in SQLite only
- State lives in: RwLock<HashMap<String, CachedEntry>> in SC/cache.rs and the SQLite table verified_cache.
- Overlaps: Two copies of the same fact with separate invalidation paths: warm-cache --force clears memory but leaves the SQLite row until it is overwritten.
- Crash or restart: Memory is lost, SQLite survives and is checked again on read.
- Suggested shape: merge. Keep the SQLite table and delete the in-memory copy (a scout takes seconds, a lookup does not need a second tier). Key it by repo DB, question, scope and generation or cited blobs. Refuse to store an entry with no cited blobs.

#### GPU sidecar capability

- Governs: Whether scout and embedding can use a local model server.
- Today: implicit. States: not configured; invalid config; configured, not probed; reachable; unreachable; reachable with another model
- State lives in: A process-wide gpu_configured AtomicBool in LiveBackend, .aira/config per worktree, AIRA_INTEL_{EMBED,LLM}_* env vars, and the separate aira-ollama.service.
- Overlaps: Go reads only the raw config and ignores the env overrides, so install can skip embedding while Rust considers it configured. Doctor probes, run_embed probes and scout calls each decide reachability separately. partial_facts_only on a response is a fourth view.
- Crash or restart: At start it is guessed from the daemon's working directory (under systemd, not a project), so it is wrong until a request loads a config.
- Suggested shape: derive. Delete the AtomicBool and projectHasEmbedURL. Configured = f(worktree config, env), computed per request in Rust. Reachable = result of this call, or the last observed result with its timestamp per URL. Health without a repo scope should not answer this question.

#### GPU and worker admission

- Governs: How many model-server calls and heavy requests run at once.
- Today: explicit-leaky. States: scout worker free; worker busy; request queued behind busy workers; GPU slot free; slots saturated -> degraded; worker busy for an abandoned request
- State lives in: WorkerPool channel and in_use counter (S/pool.rs), GpuSlotPool atomics (SC/http.rs:488-545), and HashMap<max_slots, pool> (S/backend.rs:889, 1073).
- Overlaps: Two machines decide 'the GPU is full'. Both default to 2, so the worker pool queues before the slot pool can degrade. A saturated scout therefore waits and times out (9 s) instead of returning facts immediately as designed. Embed takes a worker but no slot. Health reports worker counts as gpu_slots_in_use.
- Crash or restart: In memory, reset on restart. After a server timeout the job keeps its worker until its own deadline.
- Suggested shape: merge. One process-wide GPU permit pool sized by the service, held around every model call by both scout and embed. The worker pool becomes plain threads and never carries GPU meaning. Per-repo max_slots is removed or becomes a cap below the global one.

#### Daemon process and socket

- Governs: Whether one aira-intel server owns the socket and is accepting work.
- Today: implicit. States: not started; binding; serving; at connection limit; draining; stopped; killed, socket file left behind; serving on a removed or replaced socket path
- State lives in: Socket file and inode, static SIGNAL_SHUTDOWN, local_shutdown, the active_conns counter, and Option<Sender> in each pool (S/socket.rs, S/pool.rs).
- Overlaps: systemd unit state. sock.exists() in the CLI and doctor. Doctor's 'daemon' check is always 'ok' (S/doctor.rs run_doctor), even when doctor runs in-process because no daemon exists.
- Crash or restart: SIGKILL leaves the socket file. The next daemon recovers it, but the Rust CLI treats sock.exists() as 'daemon running' and returns unavailable instead of falling back (src/main.rs dispatch_cli_request). During draining, an idle persistent connection can hold shutdown for up to its 30 s read timeout, and the auto-sync thread is not awaited.
- Suggested shape: make-explicit. A small ServerLifecycle enum (binding, serving, draining, stopped) in socket.rs, with a lock file held for the process lifetime as the single-owner proof. Draining refuses new writer jobs and waits for or cancels the current one. Observers connect; they never test file existence.

#### Service installation and start

- Governs: Whether the sidecar is installed, enabled, current and running on this machine.
- Today: implicit. States: not installed; binary without unit; unit enabled; running the current build; running an older build; disabled by AIRA_INSTALL_INTEL=0; started by hand outside systemd
- State lives in: ~/.local/bin/aira-intel, ~/.config/systemd/user/aira-intel.service, systemd state, and the projects list in installs.json.
- Overlaps: Two launch authorities: systemd and Go AutoStart. AutoStart is set only in tests (grep over all Go files), so DefaultAutoStart is unused in production. Binary discovery is written twice, with opposite order: FindIntelBinary looks beside the executable first, resolveIntelBinary looks on PATH first.
- Crash or restart: systemd Restart=always. The restart on every install interrupts any running background sync, which can leave 'building'.
- Suggested shape: merge. Merge into the Go installer's managed-unit machinery, the same one that handles aira-daemon.service. Delete Go AutoStart, DefaultAutoStart, the second binary lookup and the Makefile printf units. Health should return a build id so status can say 'running older build'. Install only asks the service to sync.

#### Request lifecycle (Go client, with a Rust twin)

- Governs: One question to the sidecar and how its outcome is reported.
- Today: implicit. States: dialling; auto-starting; writing; reading; answered; unavailable; timed out; protocol error; server still working after the client left
- State lives in: Control flow in Client.Call (internal/intelclient/client.go), one connection per call. Server side: a connection thread blocked in WorkerPool.execute.
- Overlaps: Go and Rust clients differ: a closed connection without a reply is U_INTEL_UNAVAILABLE in Go but E_INTEL_INTERNAL in Rust (S/client.rs EmptyResponse arm). Timeouts differ (15 s against 30/300 s). Exit mapping exists twice and differs in detail (Go exits 0 for W_ codes and uses the Go code catalogue; Rust exits 4 for unknown errors). Both invent index_state='missing' when nothing was observed.
- Crash or restart: If the daemon dies mid-call the result is unavailable (unevaluated), which is correct. If the client leaves, the server is not told: sync, embed and tool calls have no deadline and run on, holding one of 2-4 fast workers.
- Suggested shape: make-explicit. No transition table needed in Go: use one sealed Outcome type (answered | unavailable | timeout | protocol) built in one function, which removes about ten hand-built Response literals. Send the caller's deadline in the request so the server can cancel. Per-tool timeouts live in one table. Long jobs are submit-and-observe. Have Rust send the exit bucket.

#### Plugin invocation and plugin-edge set

- Governs: Running a repo's edges, impact or log_parsers command and whether its facts are current.
- Today: implicit. States: not configured; running; succeeded; timed out; spawn failed; non-zero exit; bad output; cached; silently empty
- State lives in: Child process and polling loop, the PluginRunner cache, and edges rows with confidence='plugin'.
- Overlaps: The same edges plugin is run by the store (errors hidden) and by inspect (errors shown as a warning, intel-tools/src/inspect.rs:363), so one request can report a failure that the index hides.
- Crash or restart: The rows roll back with the transaction. The plugin runs inside the open transaction holding the connection lock, so up to 10 s of plugin time blocks all reads. Only the direct child is killed. In the store runner a grandchild that holds the pipes can block the reader joins past the deadline; the log runner detaches its readers to avoid this.
- Suggested shape: merge. One subprocess helper with a typed outcome, own process group kill, and detached readers. Every caller must handle failure: the writer runs plugins before opening its transaction and on failure keeps the old edges and records 'plugin edges stale' in the published generation. The overlay adds a gap or warning.

#### Scout run

- Governs: One grounded question: retrieve, draft with a local model, verify, repair or fall back.
- Today: implicit. States: cache lookup; retrieving; waiting for a slot; tool iteration 0-2; drafted; verifying; repair 1-2; verified (ok); facts only (reason); timed out by the pool
- State lives in: Local variables and about ten early returns in SC/scout.rs scout_with_bundle (183-490).
- Overlaps: Two deadlines for the same run: the engine's per-repo scout_timeout_ms and the server's fixed 9 s from ServerConfig. If a repo sets a longer value, or both are equal and work was queued, the pool returns U_INTEL_TIMEOUT and the verified facts are lost instead of being returned as facts only.
- Crash or restart: Nothing persists until a brief is verified, so a crash loses only the run.
- Suggested shape: keep. Keep it in one file. Make the fallback reason an enum and route all early returns through one finish function. Use one deadline, taken from the request, with the engine finishing before the server's cut-off.
