---
{"schema":1,"id":"AIRA-382","project":"aira","title":"confine: retire aira run, aira time, aira gate, and whale-run remnants; fold command_key into confine","status":"done","kind":"chore","severity":"P2","assignee":null,"milestone":"v0.48","labels":["cleanup","confine"],"hold":false,"relations":[{"kind":"blocks","from":"AIRA-382","to":"AIRA-383"}]}
---
Owner decision 2026-11-28: retire aira time, aira run, aira gate, and legacy whale-run remnants (whale-run was the pre-confine wrapper), unifying useful features into aira confine.

Machine-wide state.db audit across all 10 registered projects (2026-11-28):
- aira gate: 0 rows in gates, 0 in gate_attestations, 0 gate* events; all 20 gate_results and 37 gate_proofs came from one 3-day clops-gate experiment in /home/mark/claude/tooling (2026-10-09..2026-10-12), whose .aira/gates directory no longer exists.
- aira time / commands: 0 rows in command_events across all 10 projects.
- aira run: 0 active supervisor_leases (10 old lapsed rows: RUN-1..220 in fastest-ee, RUN-9 in aira); internal/store/gate_command.go:77 was the sole non-test Go caller of runner.Runner.Launch.

Scope (Slice 1 of confine unification):
1. Remove aira gate (internal/gate/*, internal/store/gate_*.go, gate/gate_results/gate_proofs/gate_attestations schema & handlers, audit.bin/hmac.key plumbing, CLI/MCP/TUI/skill surfaces; supersedes AIRA-300).
2. Remove aira run, run-log, run-kill, run-input, __supervise, internal/runner/runner_linux.go Runner.Launch stack, detach_linux.go, runner_shim_linux.go, ledger.go, internal/core/run_wiring.go, and supervisor_leases (keeping shared helpers used by confine_* and test-report EnvDigest).
3. Remove aira time and aira commands (internal/core/command.go, internal/store/command.go, command_events, command_event_counter, daemon AddCommandEvent relay), moving normaliseCommandKey into internal/runner for confine telemetry and updating/removing the command-latency insight source until Slice 2 re-points it to confine_runs.
4. Clean up legacy whale-run references and run.prefix config plumbing across CLAUDE.md, docs/dev/agentic-development-loop.md, docs/review-and-merge-policy.md, and .aira/config.
