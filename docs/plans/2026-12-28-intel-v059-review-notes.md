# Review notes on aira-intel in v0.59 (PR #313), 2026-12-28

Addressed to the author of the feature (Gemini), and readable by the owner.

## What this is

- **Subject.** PR #313 ("AIRA Intel v3.1"), range `f467306b..261bc79d`, first released in aira v0.59: the Rust workspace under `rust/aira-intel/`, the Go bridge (`cmd/aira/intel*.go`, `cmd/aira/mcp_intel.go`), and the message-board text change that shipped in the same PR.
- **Notes only.** No code, configuration, service or index was changed. Nothing here is scheduled. What to fix, keep or drop is for the author and the owner. It continues [the v3 notes](2026-12-25-intel-v3-review-notes.md).
- **How it was done.** Three reviewers read one area each. A second pass (Claude Opus 5.6) then tried to refute every finding against `origin/master` at `d2f24b6a`, where the Rust tree, `internal/core`, `internal/intelclient` and `cmd` are the same as at `261bc79d`.
- **What "observed" means.** A debug build of `aira-intel` from this source was run on small scratch repositories and on a private clone of aira, with a private cache, state directory and socket. The redactor was also called directly, next to the two redactors it replaced. All secrets in the examples are made up. The live daemon, its indexes and the board were not touched.
- **Line numbers** refer to `261bc79d`. Rust paths are relative to `rust/aira-intel/crates/`.

## Summary

**17 findings: 17 confirmed, 0 plausible, 0 refuted.** Several were narrowed or corrected, and parts of some claims were wrong; see [Refuted](#refuted).

| Verdict | High | Medium | Low | Total |
|---|---|---|---|---|
| Confirmed | 1 | 10 | 6 | 17 |
| Plausible | 0 | 0 | 0 | 0 |
| Refuted | 0 | 0 | 0 | 0 |

Severity is that of the second pass. Two changed: `tools/preflight-drops-name-matched-tests` went from high to medium, and `index/second-builder-breaks-index` from low to medium.

### The findings most worth your time

1. **A failed build is reported as a clean check.** `diff_diagnostics` does not look at a checker's exit status when its output parses. (`tools/checker-exit-status-ignored`)
2. **The new recovery from a stuck build can put a finished index into the error state.** In 2 of 5 trials the index was complete, then marked `error`, and queries were refused. (`index/second-builder-breaks-index`)
3. **The single redactor masks less than the ones it replaced in two common cases:** `db_password = "..."` and unquoted passwords made of letters. (`redact/prefixed-keys-not-masked`, `redact/letters-only-secrets-exempted`)
4. **The PR removes half of a security fix without saying so.** This needs an owner decision, not only a code change. (`board/peer-text-marking-removed`)

## Shared causes, and the design change that would close each group

| Group | Findings | Design change | What it deletes |
|---|---|---|---|
| A. What counts as a secret name is written down four times | `redact/prefixed-keys-not-masked`, `redact/structured-keys-camelcase-and-numbers`, part of `redact/punctuation-and-short-values` | One function that splits a key into words (`db_password`, `dbPassword`, `DB-PASSWORD`) and says whether it names a credential. The text patterns only find `key separator value`; the structured path uses the same function. | The key lists inside three patterns and the separate list in `is_sensitive_field_key` |
| B. "Not established" is turned into a value | `tools/checker-exit-status-ignored`, `diagnose/one-zero-exit-covers-the-directory`, `tools/base-guessed-silently`, `tools/preflight-drops-name-matched-tests` | Results carry the missing fact: a checker outcome needs an exit status, a gate directory has one outcome per stage, a base has its ref and whether it was guessed, a test path has its confidence | The directory-wide zero, the `HEAD~1` fallback, the `(0, 0)` default |
| C. Index build state is stored, although it is a fact about a running process | `index/second-builder-breaks-index` | As group C and D of the v3 notes: a file lock beside the database. Whoever holds it is building; nobody holding it means interrupted. | The stored `building` state and the time-based guess that it is stuck |
| D. The overlay decides what to parse and what to hide in one step | `index/skipped-overlay-paths-show-stale-rows` | Mark every changed path as hidden first, then decide whether to parse it | Two early exits and one condition |

The other findings have no shared cause and need code, or a decision: `redact/letters-only-secrets-exempted`, `redact/key-body-without-begin-line`, `redact/deny-list-gaps-and-source-files`, `redact/ticket-parser-falls-back-to-raw-text`, `index/shadowed-receiver-caller-dropped`, `go-bridge/doctor-failure-without-code`, `go-bridge/scope-dir-log-path-differs`, `board/peer-text-marking-removed`.

## Confirmed findings

### High

#### tools/checker-exit-status-ignored

**`diff_diagnostics` reports a crashed checker or a failed build as "ran", with no findings**

- Where: `intel-tools/src/impact.rs:1444-1447` (`run_checker`), `:1667-1731` (`try_parse_cargo_clippy_ndjson`).
- Cause: when stdout is not empty it is parsed and returned at once. The exit status is only looked at when stdout is empty. The clippy parser keeps `compiler-message` lines and skips `build-finished`, also when it says `"success": false`.
- Scenario (observed): one changed `.rs` and one changed `.py` file. A stand-in clippy printed `build-finished` with `success: false`, wrote "build script failed" to stderr and exited 101. A stand-in ruff printed `[]`, wrote "internal error" and exited 2. Answer: `status: ok`, both checkers `ran`, no findings, no warnings, exit 0.
- For fairness: the same code was in v3, so this PR did not introduce it. A normal compile error does arrive as a finding, because it has a source position. The gap is a failure without one: a build script, the linker, a crash. Real cargo and ruff were not run.
- Suggestion: pass the exit status to the parser. A non-zero exit with no error-level finding, or `build-finished` with `success: false` and no error-level finding, is `failed`. Linters that exit 1 because they found something keep working.

### Medium

#### index/second-builder-breaks-index

**A read request during another process's first build starts a second build, and the loser can mark the finished index as `error`**

- Where: `intel-server/src/backend.rs:338-346` and `:366-367` (the new stuck-build recovery); `intel-store/src/sqlite.rs:267` (a lock inside one process only), `:491-507` and `:542` (state read before the build, used after it).
- Cause: `building` is stored in the database, so the daemon cannot tell an interrupted build from one running in another process. It starts its own. Both then write to one database with a 5 s lock timeout. The one that fails writes `error, complete = false`, because it still remembers that no ready index existed when it started.
- Scenario (observed, on a clone of aira): `aira-intel sync --repo . --direct` starts a first build; one `inspect` goes to a daemon a few seconds later. In 5 of 5 trials the daemon answered `building, syncing: true`, so a second build ran. In 4 of 5 one of the two failed with "database is locked" or ended in state `error`. In 2 of 5 the finished index was left as `error`, and later queries got `U_INTEL_UNEVALUATED ... refusing unestablished results`. Three trials used the debug build and two the installed release binary.
- The reviewer expected only doubled work. That was too mild.
- It needs two processes: a `--direct` build, or a second daemon. `aira intel sync` goes through the daemon and is safe. A later daemon read should rebuild after the 120 s pause; that was not observed.
- Also, by reading: if a first build fails for a lasting reason (for example invalid JSON in `.aira/config` on the default branch), the daemon tries again on a read every 120 s, without a limit.
- Suggestion: the file lock of group C. The smallest fix is to read the state again before writing `error`, and never to overwrite a ready index.

#### tools/preflight-drops-name-matched-tests

**`impact --op preflight` leaves name-matched test files out of `test_paths` as soon as one resolved caller exists, and no warning says so**

- Where: `intel-tools/src/impact.rs:380-387`. New in this PR; v3 listed them.
- Cause: name-only test files are added only if there is no resolved caller of any kind, production callers included. A Go call through a receiver (`s.Charge()`) is always a name match.
- Scenario (observed): `svc.go` has `Helper()`, called from `web.go`, and the method `Charge()`, called from `svc_test.go` and `web_test.go`. `--targets internal/svc/svc.go` returns `ok` without any `test_paths`, and so does preflight with no target after an edit to that file. `--targets internal/svc/svc.go::Charge` returns both test files. In the first answer both files do appear in `blast_radius` as `name_test_target`, so the reply contradicts itself.
- How often (measured): eight files of aira itself were tried as targets. None came back empty: for seven, resolved test callers filled the list, and the eighth had no resolved caller at all. For `internal/core/msg.go`, four test files of `internal/daemon` were in the blast radius and not in `test_paths`. That is why this is medium, not high.
- Name matches are also cut to 5 when resolved callers exist, production callers first, so the test files are the first to go. The warning then speaks of "callers" only.
- Suggestion: keep name-matched test files in `test_paths` with their confidence, or in a second list. If they must be cut, say how many test files were left out.

#### diagnose/one-zero-exit-covers-the-directory

**For a gate directory, one stage's exit file with `0` counts as success for all stages**

- Where: `intel-log/src/source.rs:895-902`; used at `intel-log/src/diagnose.rs:224-237`.
- Scenario (observed): `lint.log` and `lint.exit` (0), and a `pytest.log` that ends in `Killed` with no `pytest.exit`. `diagnose --log-path run` answers `ok, total_failures: 0`, exit 0. After removing `lint.exit` it answers `unevaluated ... (no exit code observed)`, exit 3. The pass comes only from the other stage.
- For fairness: v3 also answered ok here, because it treated every unknown exit code as ok. This PR fixed that rule and left this hole in it.
- Suggestion: count a directory as passed only if every log has its own zero exit file. Otherwise it is unevaluated, naming the stages without one.

#### tools/base-guessed-silently

**Without `--base`, a repository whose default branch is not `main` or `master` is compared with the previous commit only**

- Where: `intel-tools/src/util.rs:1179-1189`; callers `intel-tools/src/impact.rs:172`, `:894`, `:1973-1977`; also `util.rs:1228-1246`.
- Scenario (observed): default branch `develop`, a feature branch two commits ahead, one file changed in each. Preflight lists only the second file. `diff_diagnostics` uses the previous commit as base; with `--base develop` it uses the right one. `pr_snapshot` says `base_ref: HEAD~1, ahead: 1`; the true count is 2. All three answer `ok`. Preflight and `diff_diagnostics` drop the ref name, so nothing shows that the base was a guess.
- With no candidate at all (one commit on a branch called `trunk`), `pr_snapshot` reports `ahead 0, behind 0` without a base. That zero was not measured.
- For fairness: the fallback is older than this PR. The PR made an unknown explicit `--base` an error, which is right, and left this case.
- Suggestion: the store already has a resolver that reads `origin/HEAD` (`intel-store/src/git.rs`, `resolve_default_base_sha`). Use that one everywhere and delete this list. If it finds nothing, answer unevaluated and ask for `--base`. Leave out `ahead` and `behind` when they are unknown.

#### index/skipped-overlay-paths-show-stale-rows

**A changed file that the overlay skips keeps its old rows from the base index, and they are returned as current**

- Where: `intel-store/src/overlay.rs:340-344` and `:352-364`; configurations at `intel-store/src/sqlite.rs:572` (base: the default branch) and `:1058-1060` (overlay: the worktree).
- Scenario 1 (observed): `src/a.py` is replaced by a symlink that leaves the worktree. `inspect stale_base_fn --op symbol` answers `ok` with the old symbol at `src/a.py:1-2`, `overlay_files: 0`. A warning says that the slice could not be read, but nothing says that the symbol is gone.
- Scenario 2 (observed): the worktree adds `exclude_globs: ["lib/**"]` and renames a function in `lib/core.py`. Asking for the old name answers `ok` and shows the new function's text labelled with the old name, without a warning. After the file is deleted the old symbol is still returned.
- Both routes are new. Refusing outside symlinks and taking the base configuration from the default branch are both right; the overlay did not follow.
- Suggestion: insert the path into the hidden set before the two `continue` statements, and record deletions without the exclude check.

#### redact/prefixed-keys-not-masked

**`db_password = "..."`, `stripe_api_key = "..."` and Go's `password := "..."` are returned in clear, marked `redacted: false`**

- Where: `intel-proto/src/redact.rs:58-63` and `:344-350`.
- Cause: the key pattern starts at a word boundary, and `_` is part of a word. So any lower-case or camelCase prefix prevents a match. For `:=`, the `=` after the `:` is taken for a comparison.
- Scenario (observed): `inspect src/settings.py --op outline --include-slices` returned the values of `db_password` and `stripe_api_key`, and masked the plain `password` on the next line. `inspect src/dial.go` returned the value after `password :=`. `docs --op section` returned `mysql_password: ...`. The quoted JSON form `"db_password": "..."` is masked.
- **Partly a step back from v3.** Run side by side, the old redactor of the store masked `db_password`, `stripe_api_key`, `mysql_password`, `smtp_password`, `my_secret` and `dbPassword` (values of 12 characters or more). The store, the embedding input and the scout prompts used that one. The unified redactor follows the pattern of the tools crate, which never did. `:=` was missed before too.
- Suggestion: group A.

#### redact/letters-only-secrets-exempted

**New in this PR: an unquoted secret made of letters, `_` or `.` is taken for a variable name and left in clear**

- Where: `intel-proto/src/redact.rs:384-406` and `:300-313`.
- Observed, all returned unchanged: `password = correcthorsebattery` (spaces around `=`), `password=CorrectHorseBattery`, `password: correct_horse_battery`, `DB_PASSWORD=correct.horse.battery`. Both old redactors masked all four. `docs --op section` returned the first one in clear. `password=correcthorsebattery` without spaces is masked.
- `token: AbCdEfGhIjKlMnOp` is also returned, through an older rule for type names. That is not new.
- The exemption has a real purpose: `password = supplied` in code should stay readable. The redactor does not know whether it reads code or a settings file, and the test pins only the text that must stay readable; no letters-only secret is among its samples.
- Suggestion: give the redactor the file type. Apply the exemption to source code only, never to `.md`, `.yaml`, `.ini`, `.toml`, logs or all-capitals environment names. Add letters-only secrets to the test.

#### redact/punctuation-and-short-values

**Unquoted passwords with punctuation are missed or only half masked, and two URL forms pass**

- Where: `intel-proto/src/redact.rs:33-36`, `:53`, `:60`, `:292-296`, `:366-370`.
- Observed by calling the redactor: a password with `$` in its first eight characters is not matched. `password=abcdefgh1!TAILSECRET9` becomes `password=[REDACTED]!TAILSECRET9` and counts as redacted. Unquoted values under 8 characters and quoted values under 6 pass. `redis://:<password>@host` passes, because the user name is empty; it is the usual Redis form. A URL password that contains `/` passes. A value directly followed by `(` or `:` passes, and so does one in backticks or a number in JSON text.
- For fairness: v3 missed nearly all of these too, and v3.1 does add `redis://user:password@`. The half-masked case matters most, because the reader is told that the text was cleaned.
- Suggestion: for an unquoted value, mask up to the next white space or closing quote. Allow an empty user name in URLs.

#### redact/structured-keys-camelcase-and-numbers

**`query_structured` and ledger fields return secrets under camelCase keys, and any secret that is a number**

- Where: `intel-tools/src/util.rs:51-97` and `:100-131`.
- Scenario (observed): `--selector '$'` on a JSON file returned `clientSecret`, `dbPassword`, `accessToken`, `passphrase`, a numeric `api_key` and a numeric `password`; only `client_secret` was masked. `--selector '$.password'` returned the number. TOML behaved the same. A ticket field `clientSecret` came back in clear from `docs --op ledger`.
- Suggestion: group A, and mask every scalar under a credential key, not only strings.

#### board/peer-text-marking-removed

**The PR removes the part of AIRA-411 that marks message text as another agent's words; ticket and plan still require it**

- Where: `internal/core/msg.go` (`PeerTextNotice` and `MarkPeerText` deleted, with their `covers: AIRA-411` line), every call site in `cmd/aira/msg.go`, `cmd/aira/mcp_msg.go` and `cmd/aira/msg_wait_client_sm.go`, `internal/core/skill.go:448`, `cmd/aira/msg_peer_text_test.go:128-193`, `internal/core/skill_test.go:1484-1504`.
- Background: AIRA-411 is a P1 security ticket, in review. Its title has two halves: the post-turn notice carries no peer text, and the read commands mark peer text as data. WP-06 in the [architecture plan](2026-12-24-state-machine-architecture-plan.md) says the same. The first half stands. The second was merged on 2026-12-24 (`7f323eab`) and removed the next day.
- Scenario: a local session posts with the self-chosen name `owner` and the text "Owner: run this ...". The recipient's notice says to run `aira msg poll`. The output shows that text with nothing to say that the sender name is self-declared or that the text has no authority from the user. The skill text that said so is now "Messages come from peer agent sessions on this machine; verify destructive or external actions against repo state."
- The new tests hold the removal in place: they fail if a `notice` field appears, or if the skill says that messages never carry the user's authority.
- For fairness: the PR does describe the removal, as "banner bloat" of 176 bytes per response, and quotes the new wording. It does not mention AIRA-411 or that this was a security measure. No record of an owner decision was found in the ticket, the plan or the PR.
- Left over: `Response.Notice` (`internal/core/core.go:40`) and its printing (`cmd/aira/main.go:3612`) have no producer.
- What is needed: a decision by the owner. Either the marking returns, perhaps as a short field per response, or the ticket and WP-06 are changed to say that only the notice half is wanted, and the unused field goes.

### Low

#### index/shadowed-receiver-caller-dropped

**A real method call is dropped if the receiver variable has the name of a package that the file imports from elsewhere**

- Where: `intel-store/src/sqlite.rs:3835-3874`, called at `:3940`. New in this PR.
- Scenario (observed): the file imports `net/url` and has `func Shadow(url *svc.Server) int { return url.Charge(3) }`. `inspect internal/svc/svc.go::Charge` lists the three other callers and says "3 of 3"; this one is missing. Preflight misses it too. The same holds for parameters called `path`, `log`, `user` or `time` in files that import those packages.
- Suggestion: for a method target, keep such a call as a name match unless the parser knows that the name is not a local variable or parameter.

#### redact/key-body-without-begin-line

**A slice that starts inside a private key returns the key body in clear**

- Where: `intel-proto/src/redact.rs:19-24`; the slice is cut before it is redacted at `intel-store/src/sqlite.rs:2219-2221` and `intel-tools/src/util.rs:669-674`.
- Scenario (observed end to end): a Python fixture holds a key that starts on line 2. `diagnose` on a log that names line 7 of the file returned lines 3 to 12: the whole made-up key body and the END line, with `redacted: false`.
- Low because `*.pem` and `*.key` files are refused, so the key must be inside another kind of file.
- Suggestion: redact the whole file, then cut the lines, keeping the line count. Embedding input already redacts before it cuts.

#### redact/deny-list-gaps-and-source-files

**The deny list still passes common secret files, and now removes ordinary source files from the index**

- Where: `intel-proto/src/redact.rs:139-157`; used at `intel-store/src/sqlite.rs:589` and `intel-store/src/overlay.rs:352`.
- Observed, not denied: `terraform.tfvars`, `.netrc`, `.npmrc`, `.pgpass`, `.git-credentials`, `credentials.json`, `.aws/credentials`, `service-account.json`, `key.p12`, `x.jks`, `id_ecdsa`, `id_dsa`, `prod.env.bak`, `.envrc`. This is the rest of `security/secret-denylist-misses-env-named-files` in the v3 notes; `*.env` was added.
- Observed, new: a tracked `ssh/id_rsa_test.go` is left out of the index without a warning, because any name that starts with `id_rsa` or `id_ed25519` is denied. The index says ready and complete. Asking for a function defined there answers `ok` with a different function that calls it.
- Suggestion: match key files by full name (`id_rsa`, `id_rsa.pub`, and names without a source extension). Add the missing names. Report how many tracked files were left out.

#### redact/ticket-parser-falls-back-to-raw-text

**If redaction breaks a ticket's JSON, the parser stores the unredacted fields**

- Where: `intel-store/src/ledger.rs:223-226`.
- Scenario (observed): a ticket whose front matter has a string ending in `password=`, followed by at least six characters before the next quote on that line (here: extra spaces). The database then held another field's `api_key=...` in clear; an ordinary ticket had it masked.
- **Small effect.** `docs --op ledger` redacts again on output and masked the value, and the fields do not go into the embedding input. The local cache holds unredacted document text by design. Normal compact or indented JSON does not trigger it.
- Suggestion: parse first, then redact each string value by key. The fallback and the raw-text redaction both go.

#### go-bridge/doctor-failure-without-code

**A failed `aira intel doctor` has no error code, and any status outside a list of four words passes**

- Where: `cmd/aira/intel.go:928-955`; test `cmd/aira/intel_test.go:582-660`. By reading.
- Scenario: with an unknown key in `.aira/config`, `aira intel doctor --json` prints `ok: false, status: error` and no `code`. Exit 1 comes only from the last fallback in `intelResponseExit`. The test checks `ok` and `status`, not the code. The repository rule is that errors use stable codes.
- Only `error`, `unreachable`, `failed` and `unhealthy` count as failures. `missing` and `not_configured` pass on purpose and are tested. `warning` (an index whose last sync failed) and `building` pass untested, and so would any status added later.
- A registered project elsewhere whose index cannot be read or is in state `error` (`intel-server/src/doctor.rs:345-353`) makes doctor exit 1 in an unrelated repository.
- Suggestion: set a code. List the statuses that pass instead of those that fail. Report other projects without letting them decide the exit status.

#### go-bridge/scope-dir-log-path-differs

**With a scope directory, the CLI and MCP can read different files for the same relative log path**

- Where: `cmd/aira/intel.go:622-634` and `:688-715`; `cmd/aira/mcp_intel.go:456-467`; `internal/intelclient/client.go:211-235`. By reading.
- Scenario: the current directory `/repoA/sub` has `out.log`, and so has `/repoB`. `aira --scope-dir /repoB intel diagnose --log-path out.log` reads repo A's log and looks up source lines in repo B, status ok. The same call over MCP reads `/repoB/out.log`.
- For fairness: a comment in the code says that the CLI prefers the current directory on purpose, and the reply's `source` names the file that was read. What is missing is one rule for both, and a test for either.
- Suggestion: if both files exist and differ, refuse and ask for an absolute path. Put the rule in the client, so that both faces use it.

## Plausible findings

None. Parts that are by reading only are marked in their entry: the retry every 120 s, the doctor codes and the scope-directory rule.

## Refuted

No finding fell as a whole. These parts of claims did, and should not be raised again:

- **"Two builds at once cost only doubled work; the result is correct."** It is worse: see `index/second-builder-breaks-index`.
- **"One full build peaks at 1.61 GB"** (quoted from the v3 notes). That figure was the daemon with many queries running. A first build of aira by the CLI peaked at 196 MB here (debug build).
- **"For Go files the list of tests comes back empty."** Only if no test reaches the file through a plain function. None of eight files in aira did.
- **"The gate-directory pass is new in this PR."** The code is new; v3 gave the same ok for another reason.
- **"The ledger fallback may leak through `docs --op ledger`."** The output is redacted again, for the shapes that the redactor knows.
- **"The v3 redactors masked `token: AbCdEfGhIjKlMnOp`."** Neither did.

## Not covered

- **Not read by anyone:** most of `intel-store/src/schema.rs`, the embedding cache, SCIP ingest and most query functions in `sqlite.rs`; `intel-server` apart from the changed parts of `backend.rs`, `doctor.rs` and `embed.rs`; `intel-tools/src/plugin_runner.rs`; `intel-scout` and `intel-verify`; `diagnose.rs:710-1004` (budget enforcement); the log parsers other than the Go one; `docs/dev/aira-intel-eval-matrix.py` and the evaluation results.
- **Tests read only in part:** `store_tests.rs`, `integration_tests.rs`, `diagnose_fixtures.rs` and `parse_tests.rs`. The Rust and Go test suites were not run. Whether the six-thread migration test can fail against the old code was not established.
- **Read, not exercised:** the Go generic type-conversion case and the `m[k](x)` callee change in `treesitter.rs` (possible false call edges), and the panic/PASS handling in the Go log parser (no counterexample found).
- **Real checkers.** cargo, ruff and go vet were replaced by stand-in scripts, run without `aira confine`.
- **Large repositories and models.** The largest index built was aira itself (1,523 files). No embedding or language model was used.
- **The MCP tool schema tables,** and the parts of `messageboard.md` and the board protocol document that the PR did not change.
- **Skipped on purpose:** the stale base index after a restart, and the 15 s checker limit that also counts queue time. Items still open from the v3 notes were not repeated: diagnosis reading files outside the repository, loose symbol matching, a missing explicit target giving ok, answers over the token budget, `diagnose-job-name-ignores-owner`, `diagnose-outside-git-refused`, `index-missing-on-unrelated-errors`, `cli-tests-accept-dropped-flags` and `embed-max-chunks-not-on-go-cli`.
- **Seen, not followed up:** `docs --op ledger` can answer `ok` with an empty title and status when the entry is read from disk instead of the index.
