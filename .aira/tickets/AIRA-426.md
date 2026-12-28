---
{"schema":1,"id":"AIRA-426","project":"aira","title":"aira-intel: a result that was not established is reported as unevaluated or failed, never as a pass or zero","status":"in-review","kind":"bug","severity":"P1","assignee":null,"milestone":null,"labels":["intel"],"hold":false,"relations":[]}
---
Findings from docs/plans/2026-12-28-intel-v059-review-notes.md: tools/checker-exit-status-ignored, diagnose/one-zero-exit-covers-the-directory, tools/base-guessed-silently, tools/preflight-drops-name-matched-tests, index/skipped-overlay-paths-show-stale-rows, go-bridge/doctor-failure-without-code.

## Built

1. Checkers: one function (`judge_checker_exit` in `impact.rs`) decides whether a checker process that ended has a
   result: it exited 0, or the findings it reported explain the exit code. Everything else is `failed`. A cargo build
   that did not succeed needs an error with a source position. `go vet` had two parsers and now has one; it also reads
   the `vet: ` lines for packages that did not type-check, and the `warning: ` lines the go command puts in front, which
   had turned real `go vet -json` findings into "no findings" (seen with the installed go).
2. Base: `resolve_default_branch` in `intel-store` is the one place that finds the default branch, for the index and for
   `impact`. The `HEAD~1` and `HEAD` fallbacks are deleted. The answer carries `base_ref`; without a base it is
   unevaluated, or partial where facts remain. `ahead` and `behind` are absent when not counted.
3. Preflight: name-matched test files are in their own list, `name_matched_test_paths`, always. A cut list says how many
   files it leaves out.
4. Gate directory: one exit code per stage. It passes only if every log has its own zero.
5. Overlay: every path of the base that changed hides its base rows; whether to index it is decided after that.
6. `aira intel doctor`: `E_INTEL_DOCTOR_FAILED` (exit 1). The passing statuses are listed; an unknown one is
   unevaluated. Other registered projects are shown and decide nothing.
7. `index/second-builder-breaks-index`, the smallest part: a status is written only if the index is not ready, checked
   in the same transaction. Two processes still build twice, and `building` is still a stored state.

Not changed: `index/shadowed-receiver-caller-dropped` needs the parser to know local variable names. The base side of
`diff_diagnostics` runs in a directory with the changed files only, so cargo and `go vet` fail there (no `Cargo.toml`,
no `go.mod`) and the answer is partial with every finding listed as new; that was so before.
