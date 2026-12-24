# Architecture and review-fix plan: one stack of state machines

Date: 2026-12-24. Status: proposed; owner decisions are listed at the end and gate the packages that name them. **Amended the same day by [`2026-12-24-plan-addendum-resources-board-harnesses.md`](2026-12-24-plan-addendum-resources-board-harnesses.md), which governs where the two differ** (admission model, memory division, message board, harness neutrality, package order).

## Problem

A full review of AIRA found 254 standing issues outside code intelligence (1 critical, 9 high). Most of the serious ones share causes: state that is implicit, the same fact recorded by several parts that can disagree, and subsystems built ahead of demand. This plan fixes the urgent issues directly, deletes what is unused, and then rebuilds what survives as a small tree of explicit state machines that compose by containment and never overlap.

Inputs, all historic records:

- [`2026-12-24-review-findings.md`](2026-12-24-review-findings.md): the findings, by id.
- [`2026-12-24-state-machine-study.md`](2026-12-24-state-machine-study.md): today's machines and the target stack.
- [`2026-12-24-intel-review-notes.md`](2026-12-24-intel-review-notes.md): notes for the code-intelligence v2 work.

## Scope rules

- **Code intelligence is out of scope.** It is being reworked on `feat/aira-intel-v2`. No package here edits, deletes, disables or reconfigures intel code, its Rust workspace, its services, its config or the guidance that refers to it. Where a package sweeps an area that contains intel pieces (installer, `CLAUDE.md`, the MCP face, CI), it leaves those pieces as they are. Issues found in the committed intel code are recorded as notes for that work, not scheduled here.
- Nothing in the review or the study was built or run. Each package starts by reproducing its finding with one targeted test.
- Line counts and hours are estimates carried from the reviewers and designers.

## Order

1. Make installs work and stop wrong kills (WP-01 to WP-06).
2. Make the merge and release rules mechanical (WP-07), and write down the admission model (WP-08).
3. Delete (WP-10 to WP-12).
4. Formalise what survives (WP-14 onward). Nothing whose deletion is undecided is converted, has tests ported, or is used as a pattern pilot.

## Target

The target stack, principles and per-machine detail are in the study. In brief:

| Machine | Owning file | Parent |
|---|---|---|
| DaemonLifecycle | `internal/daemon/lifecycle.go` | root (started by the systemd unit) |
| Lease | `internal/daemon/lease.go` | DaemonLifecycle (driven by the pure per-pass admission function) |
| SliceCeiling | `internal/daemon/sliceceiling.go` | DaemonLifecycle |
| WatchdogEpisode | `internal/daemon/watchdog_episode.go` | DaemonLifecycle |
| LongPollExchange | `internal/daemon/longpoll.go` | DaemonLifecycle (one per long-poll connection) |
| LongPollClient | `internal/wire/longpoll_client.go` | the calling verb or UI |
| Attempt | `internal/runner/attempt.go` | root of the supervisor process |
| LeaseClient | `internal/runner/lease_client_linux.go` | Attempt (or the aitest broker, one instance per worker) |
| StdinPlane | `internal/runner/run_input_server_linux.go` | Attempt (opened entering Running, closed on any end) |
| WorkItemStatus | `internal/domain/workitem_sm.go (load/save only in internal/entry/write.go)` | root of the ticket domain |
| WorkClaim | `internal/entry/claim.go (transition and storage in one package)` | root of the ticket domain (refers to a ticket by id; not reset by status, because status … |
| Message | `internal/domain/msg_lifecycle_sm.go (load/save in internal/store/board.go)` | board event log (plain type) |
| Receipt | `internal/domain/msg_receipt_sm.go (load/save in store/board.go)` | Message |
| AgentCursor | `internal/domain/msg_cursor_sm.go (load/save in store/board.go)` | board event log |
| Loader | `cmd/aira/ui_loader.go` | Screen |
| Screen | `cmd/aira/ui_screen.go` | the app's run(), which returns one typed exit reason (quit \| hop \| signal \| error) |
| Action | `cmd/aira/ui_action.go` | Screen |
| SuiteRun | `internal/pylib/aitest/suite_run.py` | the confined job's process |
| Worker | `internal/pylib/aitest/worker_record.py` | SuiteRun |
| TestRecord | `internal/pylib/aitest/test_record.py` | SuiteRun |
| BrokerSession | `internal/pylib/aitest/admit.py` | SuiteRun |

## A shared state-machine package

Decision: **build**, kept very small. Build a much smaller package than either design proposed. Read in this pass: of the eight board machines only three keep a legal-next list (MessageSM and ReceiptSM twice each, WaitExchangeSM once). CursorSM is arithmetic on sequence numbers, and the log, idempotency gate and subscription should not be machines. The sixth copy of the same idea is the ticket graph in domain.ValidateTransition. All six are the same shape: state -> allowed next states, plus an error naming them. Both designs instead proposed a table keyed (state, event) -> one next state. That does not fit the code: WaitExchangeSM.TransitionAdmit(true|false) goes to two states, WaitClientSM on daemon EOF goes to Done or Backoff depending on payload and budget, and Message close depends on --force. Forcing it would split events artificially. So share only the next-state map, the refusal error and one test walker that drives the real machine. Surviving users: ticket status, LongPollExchange, LongPollClient, Lease, Attempt, LeaseClient, Loader, Action, and Message and Receipt if the board stays. Left out for good: mutexes, observers, persistence, timers, directives, generated documents, registries. Pilot on the ticket graph and the two long-poll machines, not on Receipt or Message, because the board may be deleted. Stop rule: if it passes 100 non-test lines or needs a second concept, keep only the test walker and the scan.

```go
package sm // internal/sm; imports fmt, sort only

// Edges is a machine's complete set of state changes. A state with no entries is terminal.
type Edges[S ~string] map[S][]S

// Check returns nil when to == from (no-op) or from -> to is declared, else *Illegal.
func (e Edges[S]) Check(machine string, from, to S) error

// Illegal is wrapped by the caller with its own stable code.
type Illegal struct { Machine, From, To string; Legal []string }

package smtest // internal/sm/smtest; imported by tests only

// Cover drives the REAL machine from every state with every concrete event value (guard
// variants are separate events). Every change must be declared, every refusal must leave the
// state unchanged, and every declared edge must be taken at least once.
func Cover[S ~string, E any](t *testing.T, e sm.Edges[S], events []E,
	apply func(from S, ev E) (to S, err error))

// Convention in a machine file (not package code):
//   func (l *Lease) to(next leaseState) error // the only assignment to l.state; calls Check
```

Size: internal/sm about 40 lines, smtest about 60, one source-scan test about 120 (it can also replace two hand-copied guard tests of about 100 lines each). Python: a dict of edges and a 25-line grid helper. About 3 agent-hours including the three pilots.

Enforcement: Three checks run by `make ci`. (1) One table-driven source scan (go/parser) with one row per machine {package, file, state field, table.column if durable}. It fails on an assignment or composite literal setting that field outside the owning file, and on INSERT/UPDATE text naming that column outside the one store function. Test files get a per-machine ceiling that may only fall (217 `admitWaiter{` occurrences in internal/daemon today, counted by grep). (2) smtest.Cover is called for every row, so every edge is driven through real code, not merely listed. (3) An import allowlist of about 30 lines: sm, codes and wire are leaves, store and core do not import runner, and the text cgroup.kill is written in one file only. Pure derived views need only a table test covering every enum value.

## Work packages

| Id | Title | Review class | Size | Depends on | Findings closed |
|---|---|---|---|---|---|
| WP-00 | Land the study and this plan | trivial | 0.5 agent-hours | none | 0 |
| WP-01 | Represent the half-applied resize as a state; installs stop failing on it | normal | 2-3 agent-hours | none | 4 |
| WP-02 | Stop AIRA-installed oomd policy killing agent sessions | normal | 3-4 agent-hours plus one `sudo aira install` and an oomd restart | none | 3 |
| WP-03 | `confine --wait` returns the job's own exit status | normal | 1 agent-hour | none | 1 |
| WP-04 | Two supervisor fixes that cannot wait for the rewrite | two-loop | 2-3 agent-hours | none | 2 |
| WP-05 | Bind re-declare to the lease's own holder, without changing the frozen frame | two-loop | 3-4 agent-hours | none | 2 |
| WP-06 | Peer text and off-box egress | normal | 3-4 agent-hours | none | 6 |
| WP-07 | Make merge and release rules mechanical | normal | 3-5 agent-hours | none | 10 |
| WP-08 | Admission model of record, a machine-read rollback, and the replay | two-loop | 3-4 agent-hours | none | 3 |
| WP-09 | Watchdog: explicit episode, victims by cgroup, thresholds from machine RAM | two-loop | 5-7 agent-hours plus an observe period | WP-01, WP-02 | 5 |
| WP-10 | Deletion sweep: families nobody uses | normal | 12-16 agent-hours | WP-07 | 20 |
| WP-11 | Deletion sweep: second admission client and dead confine code | normal | 5-7 agent-hours | WP-07 | 6 |
| WP-12 | Remove oom-steer and small running costs | normal | 3-5 agent-hours | WP-07, WP-08 | 7 |
| WP-13 | Interim fix for the Rebuild git storm | two-loop | 1-2 agent-hours | WP-07 | 2 |
| WP-14 | Booking collapse: one number per lease | two-loop | 11-15 agent-hours (harness 6-8, change 5-7) | WP-07, WP-08 | 12 |
| WP-15 | The small pattern helper and three value types | normal | 5-6 agent-hours | WP-10 | 3 |
| WP-16 | One leaf wire package | two-loop | 8-10 agent-hours | WP-11, WP-15 | 7 |
| WP-17 | The Lease machine, one teardown routine, and cleanup after a dead supervisor | two-loop | 10-12 agent-hours | WP-05, WP-11, WP-14, WP-15 | 8 |
| WP-18 | Daemon lifecycle, crash-only, one Config | two-loop | 6-8 agent-hours | WP-14, WP-16, WP-17 | 7 |
| WP-19 | One job outcome, one durable row | two-loop | 6-8 agent-hours | WP-03, WP-16, WP-17 | 10 |
| WP-20 | The Attempt machine: one lifecycle, two backends, attributed stops | two-loop | 12-16 agent-hours (2 sessions) | WP-04, WP-19 | 7 |
| WP-21 | Install as one reconciler | normal | 8-14 agent-hours | WP-01, WP-10, WP-18 | 6 |
| WP-22 | One ticket store on the entry-file writer | two-loop | 18-28 agent-hours (2-3 sessions) | WP-10, WP-15 | 20 |
| WP-23 | One claim record | two-loop | 5-7 agent-hours | WP-22 | 11 |
| WP-24 | The board: kept; eight declared machines become three, plus cross-harness delivery (see addendum) | normal | 6-8 agent-hours | WP-06, WP-10, WP-15, WP-16 | 9 |
| WP-25 | aitest: four explicit Python machines | normal | 8-12 agent-hours | WP-11, WP-15, WP-17 | 4 |
| WP-26 | Terminal UIs: one loader, one screen enum per app, one action | normal | 7-9 agent-hours | WP-10, WP-15, WP-19 | 5 |
| WP-27 | One verb descriptor table (not state-machine work) | normal | 12-16 agent-hours | WP-10, WP-20, WP-22 | 8 |
| WP-28 | As-built text only | trivial | 8-12 agent-hours | WP-20, WP-21, WP-23, WP-25 | 7 |
| WP-29 | Code-intelligence machines (not scheduled; owned by the v2 work) | n/a | n/a | n/a | 0 |

### WP-00: Land the study and this plan

- Does: Commit the study, the inventory, the findings record, this plan and the notes for the code-intelligence v2 work. Docs-only PR; no file of the v2 work is changed.
- Deletes: Nothing.
- Closes: none
- Depends on: none. Review class: trivial. Size: 0.5 agent-hours.
- Owner decision: None.

### WP-01: Represent the half-applied resize as a state; installs stop failing on it

- Does: First, because every later daemon change reaches this box through `aira install`, whose user leg returns an error at verifyLiveLimits before the daemon unit is published. Add the one LimitState function and use it in install, install --status and the list header. Record desired limits, publish and restart the daemon regardless of limit state, end 'pending: <step>' when live differs. A soft limit at or above the hard limit reads 'inert'. Never auto-revert the drop-ins. Seen live today: MemoryMax 53687091200, MemoryHigh 64424509440, MemorySwapMax 8589934592, MemTotal 82362168 kB, two user.control drop-ins.
- Deletes: The fatal exact-equality check in front of the daemon steps; the limit comparison inside the delegation check.
- Closes: `install-release/live-limit-verify-blocks-daemon-upgrade`, `admission-core/slice-high-above-max`, `watchdog-killers/slice-effective-config-drift`, `operational-evidence/live-slice-misconfigured`
- Depends on: none. Review class: normal. Size: 2-3 agent-hours.
- Owner decision: The intended end values: hard limit, soft limit, swap limit, WSL RAM. Whether the soft limit stays in the slice template at all; dropping it makes soft-above-hard impossible.

### WP-02: Stop AIRA-installed oomd policy killing agent sessions

- Does: Remove the user-slice and user-service oomd kill drop-ins and the two threshold lines; add the missing path that removes an obsolete managed /etc file; report delegation, sysctl and oomd as separate facets; delete the whale interlock; make the oom-steer default match its comment (off). The /etc leg runs before the user leg in runRootInstall, so the oomd part takes effect even before WP-01; the daemon part needs WP-01.
- Deletes: About 35 asset lines, the lumped health boolean, about 95 interlock lines plus tests.
- Closes: `watchdog-killers/oomd-kills-agent-sessions`, `install-release/etc-policy-not-portable-status-lumped`, `watchdog-killers/watchdog-kill-path-coupling`
- Depends on: none. Review class: normal. Size: 3-4 agent-hours plus one `sudo aira install` and an oomd restart.
- Owner decision: Run the root install in a quiet window. Any oomd backstop on aira.slice only, or none? Stopgap today: ManagedOOMPreference=avoid on app-tmux.slice.

### WP-03: `confine --wait` returns the job's own exit status

- Does: Exit with the waited job's status when established; 3 when unevaluated, cancelled or never ran; timeout and not-found codes unchanged. Invert the pinned test and add one sentence to the waiting guide.
- Deletes: The unconditional return 0 at the end of cmd/aira/confine_wait.go.
- Closes: `honesty-errors/wait-exit-zero-on-failed-job`
- Depends on: none. Review class: normal. Size: 1 agent-hour.
- Owner decision: None beyond noting that it reverses a pinned behaviour.

### WP-04: Two supervisor fixes that cannot wait for the rewrite

- Does: Read the setup handshake to EOF with no timer and report setup failure as ran=no, never exit 127. Handle signals from process start so a signal while queued cancels cleanly. WP-20 replaces the surrounding function; the tests carry over.
- Deletes: The handshake timer and its field.
- Closes: `runner-confine/handshake-timeout-fake-127`, `runner-confine/no-signal-handling-before-admission`
- Depends on: none. Review class: two-loop. Size: 2-3 agent-hours.
- Owner decision: None.

### WP-05: Bind re-declare to the lease's own holder, without changing the frozen frame

- Does: Live lease: accept a re-anchor only from the stored pid and start tick. After a restart: for a job scope the peer pid must equal the pid embedded in the scope id; for a worker scope the peer must be a process inside the parent job's cgroup, because a worker scope id embeds the parent supervisor's pid while the broker holds the socket. Decide the EOF kill from the stored lease kind, never from the frame. Log every re-anchor. One page: same-user controls are accident guards, not boundaries.
- Deletes: The frame-shape kill decision in the re-declare handler (server.go, `charge.ParentScopeID != ""`).
- Closes: `security/ardr-redeclare-takeover`, `security/ownership-controls-are-advisory`
- Depends on: none. Review class: two-loop. Size: 3-4 agent-hours.
- Owner decision: None. To verify in the build: that the broker process really sits in the parent job's cgroup (inferred from the Python Popen, not observed).

### WP-06: Peer text and off-box egress

- Does: The Stop-hook nudge becomes a content-free count; hook installers default to off; delete the board key that sends ticket text to a remote model; stored command lines go through the existing redactor; message output is marked as data from another agent.
- Deletes: 60-120 lines of nudge formatting; about 290 non-test and 385 test lines of the remote rewrite.
- Closes: `security/board-hook-injects-peer-text`, `mcp-skill-msg/board-hook-injection`, `security/board-humanize-remote-llm-egress`, `tui-top-board/board-translate-remote-llm`, `security/argv-preview-unredacted`, `security/cross-project-text-to-root-chain`
- Depends on: none. Review class: normal. Size: 3-4 agent-hours.
- Owner decision: Confirm hooks off by default and the plain-English rewrite deleted rather than opt-in.

### WP-07: Make merge and release rules mechanical

- Does: Branch protection requiring CI; release refuses a tag without a green run; the local gate forces the real-cgroup and real-pytest tiers, prints ran / skipped per tier and exits 3 if a required tier was skipped; lint returns its real exit code or goes. One process file with the change classes and the path list defining the two-loop class.
- Deletes: About 250 lines of process prose.
- Closes: `process-overhead/loop-bypassed-since-nov-29`, `process-overhead/red-master-13-days-releases-on-red`, `test-quality/real-tests-silent-skip`, `deps-portability/gates-skip-real-cgroup`, `runner-aitest/python-tier-not-gated`, `test-quality/ci-unenforced-and-partial`, `test-quality/lint-fail-reported-as-skip`, `deps-portability/lint-target-never-lints`, `install-release/release-ungated-unsigned-incomplete`, `process-overhead/rule-sprawl-and-contradictions`
- Depends on: none. Review class: normal. Size: 3-5 agent-hours.
- Owner decision: Which process is the real one; turn on branch protection (repository admin action).

### WP-08: Admission model of record, a machine-read rollback, and the replay

- Does: One page with the running formula, its worst case at the slice size and one acceptance; mark superseded specs. The daemon evaluates the trigger itself (slice oom_kill non-zero: factor to 1.0, log). A read-only replay of confine_runs splitting wait into RAM, CPU, head and ceiling cuts, plus a standing wait-hours / wall-hours figure in the stats output. Settle pin-charge now.
- Deletes: The human-read trigger, its watch script and timer.
- Closes: `admission-core/model-contradicts-specs`, `process-overhead/process-ends-at-merge-aira-324`, `simplify-challenge/admission-worst-case-ledger`
- Depends on: none. Review class: two-loop. Size: 3-4 agent-hours.
- Owner decision: Accept or reject overbooking and its factor. Set pin-charge to observe today: the review read enforce at 0.9 on the live unit although the rollback trigger was met.

### WP-09: Watchdog: explicit episode, victims by cgroup, thresholds from machine RAM

- Does: Named states with one Sample transition; choose uncapped processes by cgroup outside the protected set, ranked by subtree RSS; exclude confine supervisors from victims; derive thresholds from MemTotal so the WSL RAM change does not silently change their meaning; one signalTree procedure with Survived as a result; audit after the signal. Observe first. Placed early because it closes a high finding and, once supervisors are excluded, needs none of the lease work.
- Deletes: claudeDescendants, duplicate signal-grace-kill code, the audit write in front of the signal.
- Closes: `watchdog-killers/watchdog-attribution-claude-only`, `watchdog-killers/watchdog-thresholds-absolute`, `deps-portability/watchdog-absolute-thresholds`, `watchdog-killers/watchdog-outcome-always-unresolved`, `watchdog-killers/watchdog-subtree-hits-supervisors`
- Depends on: WP-01, WP-02. Review class: two-loop. Size: 5-7 agent-hours plus an observe period.
- Owner decision: When to move from observe to enforce.

### WP-10: Deletion sweep: families nobody uses

- Does: After one caller search per sibling repository, delete: `aira git` and gitremote; test-report, quota, spend, usage mod, insights; findings, requirements, traceability, import; `aira tui` with watch, launcher and palette; area hints and `touch`; legacy migration code; `aira run` residue; non-Linux stubs; one-off mutation scripts. Add a per-verb use counter and the rule 'unused for 60 days is deleted or gets a written reason'.
- Deletes: About 14,700 non-test and 10,600 test lines and about 35 tool schemas as the designs report them, plus area.go (573).
- Closes: `coordination-worktree/git-verb-ignores-scope-dir`, `simplify-challenge/gitremote-unreferenced`, `security/daemon-git-exec-in-client-named-roots`, `simplify-challenge/telemetry-zero-use`, `capability-product/spend-unattributed`, `simplify-challenge/findings-requirements-unused-and-broken`, `capability-product/unused-feature-families`, `domain/finding-key-overwrites`, `honesty-errors/gojson-package-failure-lost`, `honesty-errors/junit-complete-on-undeclared`, `tui-top-board/tui-dashboard-vestigial`, `tui-top-board/top-hidden-palette-reachable`, `simplify-challenge/human-tuis`, `test-quality/traceability-unchecked`, `spec-docs-sprawl/requirements-backlog-vestigial`, `store/legacy-migration-code`, `deps-portability/dead-nonlinux-stubs`, `test-quality/mutation-scripts-one-off`, `simplify-challenge/no-use-or-delete-rule`, `coordination-worktree/area-hints-overbuilt`
- Depends on: WP-07. Review class: normal. Size: 12-16 agent-hours.
- Owner decision: One yes/no per family (the message board is kept: owner, 2026-12-24). If `aira git` has a sibling caller, fix its working directory instead (about 20 lines); that keeps the high finding closed.

### WP-11: Deletion sweep: second admission client and dead confine code

- Does: Delete the legacy admit relay with the worker-admit verb, confine-reserve, dead knobs and the unreachable admission-timeout branch; stop embedding test files; add prune and repair to the extraction cache; one batch-cap resolver.
- Deletes: About 470 lines of relay, about 240 non-test and 1,700 test lines of confine-reserve.
- Closes: `runner-aitest/legacy-admit-relay`, `runner-aitest/confine-reserve-orphan-verb`, `runner-aitest/dead-code-cluster`, `runner-aitest/embed-tests-and-extraction-gc`, `deps-portability/pylib-extract-never-pruned`, `runner-aitest/env-parsing-triplicated`
- Depends on: WP-07. Review class: normal. Size: 5-7 agent-hours.
- Owner decision: Confirm confine-reserve goes. If aitest becomes its own pip package, skip the cache work.

### WP-12: Remove oom-steer and small running costs

- Does: Delete oom-steer once WP-08 has settled overbooking; keep one VRAM source, coordinating with the open vram-smi-backoff worktree; vacuum state.db; one git call per launch; prune run history on a cadence; reuse the outside-consumer scan. Registry compaction is left out on purpose because WP-22 deletes the registry.
- Deletes: About 540 non-test and 1,200 test lines of oom-steer; about 590 lines of the second VRAM source; about 431 MB of free database pages.
- Closes: `watchdog-killers/oomsteer-never-exercised`, `performance/slice-path-reresolved-4hz`, `watchdog-killers/vram-sysmon-second-source`, `performance/statedb-433mb-free-pages`, `performance/confine-launch-two-git-forks`, `performance/runs-prune-offset-scan`, `performance/outside-rss-scan-every-2s`
- Depends on: WP-07, WP-08. Review class: normal. Size: 3-5 agent-hours.
- Owner decision: Delete oom-steer; this reverses a recorded precondition in the cap-headroom spec.

### WP-13: Interim fix for the Rebuild git storm

- Does: Scan refs once per Rebuild instead of once per worktree, make the rebuild lock per project, batch the worktree flag updates. Stops a high finding depending on the largest owner decision in the plan.
- Deletes: All but one ref scan per Rebuild.
- Closes: `store/rebuild-git-storm`, `performance/check-rebuild-git-fanout`
- Depends on: WP-07. Review class: two-loop. Size: 1-2 agent-hours.
- Owner decision: Skip only if WP-22 is approved and scheduled straight after WP-15; WP-22 then closes the finding by deleting Rebuild.

### WP-14: Booking collapse: one number per lease

- Does: First an admission scenario harness driven through the request path, covering only surviving behaviour. Then each lease carries only its cap and the ledger uses the one rule from WP-08; workers are booked like jobs at a measured figure; restart becomes an identity. From the same replay settle head bound, lane cap, CPU slots and what causes ceiling cuts. Re-measure the wait figure a week later; the queue-wait finding closes on that number, not on the merge.
- Deletes: pin_charge.go (180), the RAM half of auto_resize.go, manual resize with its verb and tool, the charge field and its five writers, two wire fields, three settings: about 600 non-test and over 1,500 test lines.
- Closes: `operational-evidence/queue-wait-dominant`, `admission-core/booking-stack-collapse`, `admission-core/worker-bookings-exempt`, `admission-core/restart-brownout`, `capability-product/reservation-waste`, `operational-evidence/oom-pins-and-cold-start`, `admission-core/head-no-terminal-bound`, `admission-core/lane-cap-is-a-rate`, `admission-core/cpu-slots-unmeasured`, `operational-evidence/cpu-slots-conservative`, `admission-core/stale-design-comments`, `spec-docs-sprawl/lane-default-spec-vs-code`
- Depends on: WP-07, WP-08. Review class: two-loop. Size: 11-15 agent-hours (harness 6-8, change 5-7).
- Owner decision: The factor, and keep or delete CPU slots, both from the replay.

### WP-15: The small pattern helper and three value types

- Does: internal/sm (about 40 lines), smtest.Cover, the table-driven source scan and the import allowlist. Pilot on the ticket status graph and the two long-poll machines, which survive every open decision. Add Verdict, Outcome and Known[T] to internal/codes; unknown verdict strings are refused.
- Deletes: Hand-written legal-next lists in the piloted files, two exit mappers in core, the separate Unevaluated bool on the check report.
- Closes: `honesty-errors/unknown-code-exits-1`, `capability-product/check-false-fail-masked`, `core-entry-app/codes-convention-broken`
- Depends on: WP-10. Review class: normal. Size: 5-6 agent-hours.
- Owner decision: Whether a FAIL verdict counts as an error for MCP callers.

### WP-16: One leaf wire package

- Does: internal/wire holds wire types (including the row and budget types store takes from runner today, and JobOutcome), one Exchange, ObserveOwnership, Compat with per-verb-family minimum protocols, and LongPollClient, which `confine --wait` uses so it survives a daemon restart. Lands before any further protocol change. The frozen re-declare package stays untouched.
- Deletes: Six exchange copies, the runner's duplicate protocol constant and its pin test, old-daemon hints, two inline reconnect loops, the store-to-runner import.
- Closes: `arch-layering/upward-imports-and-shadow-protocol`, `daemon-lifecycle/global-proto-exact-match-kills-queued-and-suites`, `daemon-lifecycle/build-skew-invisible-without-proto-bump`, `daemon-lifecycle/stale-version-and-ardr-docs`, `tui-top-board/top-version-skew-invisible`, `install-release/version-has-no-tag-or-protocol`, `daemon-lifecycle/confine-wait-not-restart-safe`
- Depends on: WP-11, WP-15. Review class: two-loop. Size: 8-10 agent-hours.
- Owner decision: None.

### WP-17: The Lease machine, one teardown routine, and cleanup after a dead supervisor

- Does: Move every lease state write into lease.go; one connection driver for the three handlers, where stop and EOF beat a coincident grant; gate, order, head and lane as pure per-pass functions. Add Closing, the detached holder and Adopt: teardown when the supervisor pid is dead, never on EOF alone for a job; capacity held until the scope is confirmed empty; the Lease inserts the supervisor-lost row while supervisors still write normal rows until WP-19, insert-once by scope id. TeardownScope is the only cgroup.kill writer; the daemon is the only remover of worker scopes and returns peak and OOM on release.
- Deletes: Five state-assignment sites outside one owner, three hold-and-release copies, the registry mutex and accessors, the stale-lease sweep, Python's scope removal and retry set, the accepted orphan gap and the 'never kill -9 the supervisor' rule.
- Closes: `runner-confine/supervisor-death-orphans-job`, `watchdog-killers/orphan-populated-scope`, `runner-confine/lease-released-before-scope-empty`, `watchdog-killers/stale-lease-unexplained`, `daemon-lifecycle/admit-registry-mutex-vestigial`, `daemon-lifecycle/shutdown-evaluator-grants-during-drain`, `test-quality/daemon-tests-whitebox`, `runner-aitest/learned-overhead-resting-sample`
- Depends on: WP-05, WP-11, WP-14, WP-15. Review class: two-loop. Size: 10-12 agent-hours.
- Owner decision: Confirm that a job whose supervisor process has died is killed.

### WP-18: Daemon lifecycle, crash-only, one Config

- Does: Serve becomes a short driver over the phases; handler contexts derive from it; a panic logs and exits; connection kind declared per verb. One immutable Config with configured / effective / reason served by one status read. Only the daemon takes the instance lock; the client start mutex is a separate file.
- Deletes: The silent recover, the drain-timeout and retained-lock path, the legacy lock, five mode types and parsers, test setters in the release binary.
- Closes: `daemon-lifecycle/recover-swallows-panic-wedges-admission`, `daemon-lifecycle/shutdown-neither-cancels-nor-waits`, `daemon-lifecycle/lock-probe-steals-startup-lock`, `daemon-lifecycle/test-seams-in-production-struct`, `store/single-conn-wedge`, `capability-product/no-health-verdict`, `arch-layering/god-objects`
- Depends on: WP-14, WP-16, WP-17. Review class: two-loop. Size: 6-8 agent-hours.
- Owner decision: Confirm exit-on-panic. May a client still start a daemon itself where a managed unit exists?

### WP-19: One job outcome, one durable row

- Does: The supervisor's outcome travels on the lease release and the Lease becomes the sole row writer. One file of pure renderers for trailer (with exit=), ran=no, summary, wait, stats and exit status. `--wait` and `--status` resolve from (lease, row) by scope id. Exit, OOM and peak become nullable. record.json becomes a write-once launch descriptor.
- Deletes: The recent-runs map, cancel tombstones, the 250 ms settle timer, five resolution sites, the detached record's phases, the prefix-based never-ran exit mapper, the oom_killed and timed_out columns, the scope-integrity classifier.
- Closes: `honesty-errors/confine-runs-ledger-collapses-unknowns`, `honesty-errors/wait-result-conflates-measures`, `honesty-errors/wait-settle-races-run-report`, `honesty-errors/wait-name-reuse-returns-old-result`, `cli-face/never-ran-exit-code`, `runner-confine/trailer-verbose-no-exit`, `honesty-errors/trailer-and-comment-weight`, `honesty-errors/scope-integrity-facet-mostly-unverified`, `runner-confine/scope-integrity-mostly-unverified`, `operational-evidence/containment-rarely-attested`
- Depends on: WP-03, WP-16, WP-17. Review class: two-loop. Size: 6-8 agent-hours.
- Owner decision: The reserved never-ran exit number. Accept that detached status needs the daemon, and whether --detach then requires admission (recommended).

### WP-20: The Attempt machine: one lifecycle, two backends, attributed stops

- Does: Replace the 1,085-line attempt function and its shim copy with Attempt over a small backend interface. LeaseClient merges the pre-grant loop and the keeper and reports Lost on the trailer. The lease connection gains stop{cause}, so --kill is attributed and falls back to a Lease teardown only when the supervisor is dead or does not act. One stop routine with a grace, then subtree kill, then wait-empty. Real file descriptors for the child and a bounded drain. Wait lines printed on change only.
- Deletes: About 300 duplicated shim lines, three kill sites, five interrupted polls, 19 positional parameters, the output relay writer, supervisor-side OOM retry, the 'no graceful shutdown' rule in the instruction texts.
- Closes: `runner-confine/no-grace-real-mode`, `runner-confine/stderr-pipe-blocks-wait`, `runner-confine/kill-verb-unattributed`, `watchdog-killers/self-steal-habit`, `runner-confine/wait-line-volume`, `runner-confine/detach-split-streams`, `runner-confine/run-residue-and-history-comments`
- Depends on: WP-04, WP-19. Review class: two-loop. Size: 12-16 agent-hours (2 sessions).
- Owner decision: Delete --retry-on-oom, so one invocation is one scope id. The default grace.

### WP-21: Install as one reconciler

- Does: One ordered list where each step observes, compares, acts and observes again, sharing its functions with --status. The desired-configuration record is the only stored fact and units are rendered from it. One settings table drives flags, sudo forwarding, status and removal. One ArtifactState classifier. The binary is placed by rename as the first acting step.
- Deletes: Makefile unit recipes, regex read-back of units, 16 forwarding branches, five atomic-write helpers: target about 2,500 lines from 6,637.
- Closes: `install-release/make-install-skew-window-and-swallowed-failure`, `install-release/install-is-two-installers`, `install-release/no-uninstall`, `install-release/reexec-flag-forwarding-by-hand`, `install-release/install-size-and-minimum`, `install-release/install-runs-unconfined-intel-sync`
- Depends on: WP-01, WP-10, WP-18. Review class: normal. Size: 8-14 agent-hours.
- Owner decision: None beyond WP-01.

### WP-22: One ticket store on the entry-file writer

- Does: Extend entry-v1 with what aira's own tickets need and it currently refuses: `hold` and `blocked_by` are reserved keys rejected by its config check, and `ready` explicitly makes no claim. Add a blocked_by id list with a cycle check, an optional per-class edge table (with `held` as a status value), and Ready as a pure function over files. Then migrate the 404 ticket files and delete the schema-1 machinery. state.db keeps rants and the board.
- Deletes: Outbox and intent-retire, journal and flush/replay, owner marker, counters, ticket projections, Rebuild, project registration and eject, the daemon's scope cache, the schema switch: roughly 7,000-9,000 non-test and 12,000 test lines as reported by the review.
- Closes: `store/ticket-index-unused`, `store/journal-low-value`, `store/split-counter-authority`, `store/write-protocol-refuses`, `store/no-gc-unbounded-growth`, `store/sqlite-only-authoritative`, `domain/two-work-item-models`, `domain/derived-index-write-only`, `domain/id-counter-seeds-at-one`, `domain/event-log-says-nothing`, `domain/blocks-cycle-undetected`, `domain/ticket-file-format-fragile`, `capability-product/two-ticket-stores`, `simplify-challenge/two-ticket-stores`, `core-entry-app/two-ticket-systems-same-verbs`, `arch-layering/three-engines-same-verbs`, `operational-evidence/own-check-fails`, `performance/registry-append-only-reparsed`, `daemon-lifecycle/registry-discovery-unbounded-rescan`, `security/eject-cross-project-over-mcp`
- Depends on: WP-10, WP-15. Review class: two-loop. Size: 18-28 agent-hours (2-3 sessions).
- Owner decision: The largest decision here. It reverses 'SQLite is the coordination authority' and widens the entry-v1 contract that another project relies on. If refused: keep WP-13 and make CreateIntent, Project and ScopeRegistry explicit machines instead.

### WP-23: One claim record

- Does: WorkClaim as a file under the git common dir; `claim` records owner, worktree and branch; `worktree register` becomes the same act; readiness shows claimed_by and stops offering in-progress items; random project and worktree ids are written once into the git dir; config is read only at the git top level. The claim ends on release, takeover or worktree removal, not on closing the ticket, so other checkouts do not see it offered again before the branch merges.
- Deletes: Most of lease.go (850 lines), heartbeat, steal and lease verbs, token files, the lease reaper, nine liveness predicate copies, worktrees.active.
- Closes: `domain/claims-do-not-hold-or-gate`, `capability-product/ready-ignores-leases`, `coordination-worktree/lease-is-15min-announcement`, `simplify-challenge/leases-never-contended`, `coordination-worktree/binding-inherited-by-reused-worktree-name`, `domain/dead-fields-and-states`, `domain/identity-is-a-path-hash`, `coordination-worktree/coordination-state-never-pruned`, `operational-evidence/unused-coordination-features`, `coordination-worktree/config-walks-above-repo-root`, `core-entry-app/config-walks-above-git-root`
- Depends on: WP-22. Review class: two-loop. Size: 5-7 agent-hours.
- Owner decision: Keep one claim record (recommended) or delete claims outright.

### WP-24: The board: kept; eight declared machines become three, plus cross-harness delivery (see addendum)

- Does: If kept: Message, Receipt and AgentCursor only; expiry derived; the nudged position joins the cursor row; one poll mode value; the store write path fires the notifier; one save function per table; a truncating checkpoint after redaction. If cut in WP-10, this package does not exist.
- Deletes: Three machine types (about 470 lines), the stored expired state, the cursor state column, the watermark file and lock, nine notify call sites.
- Closes: `mcp-skill-msg/board-overbuilt`, `mcp-skill-msg/hook-lost-wakeup`, `mcp-skill-msg/hook-scan-unbounded`, `mcp-skill-msg/board-guide-recipe-refused`, `mcp-skill-msg/board-addressing`, `security/board-redact-not-physical`, `mcp-skill-msg/mcp-poll-blocks-server`, `simplify-challenge/messageboard-scope`, `capability-product/messageboard-unproven`
- Depends on: WP-06, WP-10, WP-15, WP-16. Review class: normal. Size: 6-8 agent-hours.
- Owner decision: Decided in WP-10.

### WP-25: aitest: four explicit Python machines

- Does: Split the 973-line supervisor into SuiteRun, Worker, TestRecord and BrokerSession, each one file with an enum and one transition method; a 'started' line and a per-test stall limit; -x and maxfail honoured; unevaluated first-class with its own exit code; broker replies and lease loss as selector events; one vocabulary file shared by Go and Python.
- Deletes: The untyped worker dict, six parallel per-test containers, the chunk id namespace, seven warn-once latches.
- Closes: `runner-aitest/no-hang-detection`, `runner-aitest/maxfail-ignored`, `runner-aitest/unevaluated-reported-as-failure`, `runner-aitest/synchronous-admission-stalls-dispatch`
- Depends on: WP-11, WP-15, WP-17. Review class: normal. Size: 8-12 agent-hours.
- Owner decision: The exit code for 'only unevaluated tests'.

### WP-26: Terminal UIs: one loader, one screen enum per app, one action

- Does: Replace five loaders, two modal stacks and three confirm flows. Words come from JobPhase and claim Resolve. Selection pinned by job id. Add `aira top --once` for agents.
- Deletes: HasData/Stale/ErrorCode triples, the tick-counted kill arm, three derivations of job wording, shared runtime mode flags.
- Closes: `tui-top-board/runtime-god-struct-and-thin-face`, `tui-top-board/top-selection-by-row-index`, `tui-top-board/top-mutation-policy-inconsistent`, `tui-top-board/no-non-tty-surface`, `tui-top-board/top-poll-cost-and-tmux-fork`
- Depends on: WP-10, WP-15, WP-19. Review class: normal. Size: 7-9 agent-hours.
- Owner decision: None.

### WP-27: One verb descriptor table (not state-machine work)

- Does: One descriptor per verb generates parser, help and tool schema; confine becomes launch-only with management under one noun; one output envelope. Sequenced here because the deletions remove many verbs first.
- Deletes: An estimated 1,200-1,500 lines of main.go, four option grammars, 18 stub handlers.
- Closes: `arch-layering/verb-routing-in-five-places`, `arch-layering/core-do-not-the-core`, `cli-face/confine-ten-modes-one-verb`, `cli-face/output-contract-four-shapes`, `cli-face/four-option-grammars`, `core-entry-app/args-not-validated-in-do`, `cli-face/help-omits-flag-descriptions`, `cli-face/top-level-help-undiscoverable`
- Depends on: WP-10, WP-20, WP-22. Review class: normal. Size: 12-16 agent-hours.
- Owner decision: Invest in the MCP face or cut it to about six tools, after a week of counter data.

### WP-28: As-built text only

- Does: Correct CLAUDE.md from the real package list at once (under 1 hour; needs no other package). After WP-20 to WP-25: update the living state-machine page to the built tree, remove retired safety rules from the skill and MCP texts, archive superseded specs, turn the skill into a stub with on-demand topics.
- Deletes: At least 10,650 spec lines and about 120 KB per skill load, as reported by the review.
- Closes: `arch-layering/spec-and-claude-md-stale`, `spec-docs-sprawl/no-current-architecture-doc`, `spec-docs-sprawl/claude-md-stale-contract`, `process-overhead/stale-phase-rules-claude-md`, `mcp-skill-msg/skill-md-129kb`, `spec-docs-sprawl/retired-feature-specs-unmarked`, `simplify-challenge/contract-describes-other-product`
- Depends on: WP-20, WP-21, WP-23, WP-25. Review class: trivial. Size: 8-12 agent-hours.
- Owner decision: None.

### WP-29: Code-intelligence machines (not scheduled)

Owned by the v2 work. The inventory of intel machines read from master, and the review findings, are in the notes file for whoever carries that work. This plan makes no change there.

## Owner decisions

- Resize end values: hard limit, soft limit, swap limit, WSL RAM. Does the soft limit stay in the slice template?
- Ticket store: accept entry files as the only store, including widening the entry-v1 contract with blocked_by and an edge table?
- Admission: is overbooking accepted, with which factor? What happens to pin-charge enforce today? The replay has not been run.
- Board: DECIDED 2026-12-24, keep and improve; see the addendum.
- Is a job killed when its supervisor process has died? The plan says yes, and says no when only the socket closed.
- Should --detach require admission? A detached job without a lease has nobody to clean up after it and no durable result.
- Delete --retry-on-oom?
- Exit-on-panic for the daemon, and may clients still start a daemon themselves?
- Which unused families go? Sibling repositories have not been searched for callers of `aira git`, confine-reserve, leases or findings.
- Does aitest move to its own pip package?
- Not verified here: broker placement in the parent job's cgroup; all usage counts, wait hours and most deletion line counts are carried from the review and the two designs. Nothing was built or run.

## Risks

- The queue-wait finding may stay open after WP-14. The largest tagged cause (ceiling cuts, about 1,122 of 2,751 hours in the review's query) comes from memory pressure outside the slice and is not explained. The package closes on a re-measured figure, not on merge.
- WP-17, WP-19 and WP-20 rewrite the live job path of a shared box. Each needs a kill-at-every-edge test, and a daemon restart with live jobs as an acceptance step.
- Between WP-17 and WP-19 two processes insert run rows for different end causes. Insert-once by scope id keeps one row, but a supervisor killed just after reporting must not be overwritten.
- Pid reuse can make a dead supervisor look alive. Use the stored start tick; after a restart also require the peer to have started before the scope id's timestamp. A zombie supervisor must count as dead.
- A detached holder whose supervisor hangs keeps its capacity indefinitely. This is deliberate and visible in the list; the operator kill is the exit.
- With the run row as the only home of a result, a foreground supervisor that ends while the daemon is down for longer than its bounded wait leaves no durable result.
- Exit-on-panic turns one handler bug into a daemon restart; a panic that recurs at start becomes a restart loop, so the unit needs a start limit and a visible failure.
- Widening watchdog victims beyond processes descended from `claude` raises the chance of killing the wrong process. Observe mode and the protected set are the only guards.
- Removing the oomd policy leaves the watchdog and the kernel as the only protection against uncapped runaways, and until WP-09 the watchdog still sees only claude descendants. Keep the gap between WP-02 and WP-09 short.
- WP-22 is the largest and least certain package. If the owner refuses it, WP-23 needs a different home for the code and three machines come back.
- The in-package source scan is syntactic: it catches direct field writes and literals, not writes through a helper that returns a pointer.
- Findings coverage: the packages map 196 of 257 review findings and all 10 critical/high ones, checked by script except that I removed two medium findings by hand afterwards. That leaves 22 medium findings unassigned, mostly help text, skill size, MCP scope defaults and worktree-audit details; they need a separate small batch.
- Total of the package sizes is about 175-245 agent-hours, excluding WP-29. The packages needed for the critical/high findings (WP-01, 02, 03, 07, 08, 09, 10, 13, 14) are about 41-57 of those. These are summed estimates, not measurements.

## Reviewer disagreements carried from the review

- Slice soft limit: admission-core wants memory.high made effective as the throttle band that absorbs overbooking; watchdog-killers proposes deleting MemoryHigh from the slice template because with swap off it only turns kills into stalls. The two also differ on cause: operational-evidence blames a partial install, install-release says a foreign `systemctl set-property` drop-in (the installer is tested never to call it). Reconciled reading, not verified because ~/.config is unreadable under the rules: the drop-in pinned 60 GiB while the slice was 64 GiB, then lowering the cap to 50 GiB made install fail.
- oom-steer: watchdog-killers says delete it (the slice limit has never been hit); admission-core says the overbooked ledger makes a slice-level OOM the main new risk and did not check how the victim is chosen. Deleting it and overbooking further pull in opposite directions; decide the admission model first. Settled by reading: the code defaults oom-steer to enforce while its comment says default-off (internal/daemon/paths.go:236-244).
- Worker memory figure: admission-core proposes booking workers at the daemon's learned per-worker figure; runner-aitest says that figure is a resting sample, can sit below the static default, never learns from OOMs, and should be deleted. Neither reviewer traced where the observed 7 GiB worker booking comes from (the unannotated default is 512 MiB and the learned value is clamped to 2 GiB, so it is presumably a test annotation).
- aitest defaults: one reviewer cites 256 MiB and another 512 MiB at internal/pylib/aitest/protocol.py:12. Settled: both constants are on that line (annotation default 256 MiB, worker overhead default 512 MiB); there is no conflict, but the guide's 'overhead floor alone' wording for unannotated tests remains unchecked.
- Rebuild cost: the store reviewer rates the per-ref git fan-out high on a computed 1.9 h for fastest-ee. Settled: fastest-ee is a schema-2 project and full `check` is refused there (internal/entry/guard.go), so that scenario is not reachable today; the roughly 12 s cost under a machine-wide lock in the aira repo stands, which makes this medium, as the performance reviewer rated it.
- Relations index: the domain reviewer says the SQL relations table is read only to produce a divergence warning; the store reviewer says `aira show` uses it. Settled: `show` does read it (internal/store/query.go:415-420), so deleting it requires `show` to scan files or keeping one small projection.
- Leases: simplify-challenge and operational-evidence say delete claim/heartbeat/release outright; domain and capability-product offer a stopgap that makes `ready` consult live leases; domain and coordination-worktree say collapse lease and binding into one record. The binding has its own confirmed defects (never deleted, inherited by a reused directory name), so 'keep only the binding' is not free.
- Crash-only daemon versus restart cost: daemon-lifecycle wants a restart to be the routine recovery path; admission-core shows a restart today re-books every lease at full cap and can stop admissions for minutes, and `confine --wait` does not survive one. The restart fixes must land first.
- Kill on supervisor loss versus the re-declare hole: runner-confine and watchdog-killers want the daemon to kill a populated scope when its lease closes; security shows the re-declare frame already lets any client turn another job into kill-on-disconnect. Generalising kill-on-EOF before fixing that widens the hole.
- MCP face: mcp-skill-msg and simplify-challenge say cut to about six tools (zero calls in a 3-day, Claude-Code-only sample); core-entry-app, coordination-worktree and install-release propose investing in it (entry verbs over MCP, required scope_dir, a status tool, registering the server at install). The usage sample excludes other harnesses and large transcripts.
- Restructure versus delete: arch-layering proposes more packages (leaf contract, three service cores, store handles, client, tui, render); simplify-challenge shows a large share of that code is a deletion candidate. Sequencing matters: delete first.
- Admission tests: test-quality wants a behaviour-level scenario harness built before the next admission change; simplify-challenge and admission-core expect the collapse to delete 10,000-15,000 test lines. Porting tests for mechanisms about to be deleted would be wasted work.
- CPU admission: admission-core proposes deleting the slot ledger or replacing it with a pressure gate; operational-evidence proposes raising slots per core or sizing from history. Both ask for a replay first.
- What causes the queue wait: admission-core attributes it to worker bookings; operational-evidence's tagged reasons put ceiling cuts from pressure outside the slice first (about 1,250 h, 45%), then head blocking (820 h) and CPU (766 h). A booking change alone may address less than half.
- Sample windows and counts differ between reviewers: the 100,002-run history is called 14 days by one and 18 by another (the dates given span 14); scope-integrity 'unverified' is 92% in ~/tmp logs and 78% in the run table; state.db is 507 MB or 484 MB; the lane default is 4G in code but the live lane capacity reads 8 GiB.
- Security hardening: the security reviewer calls same-user peer checks decorative yet proposes pid and start-tick binding and daemon-stamped identity; mcp-skill-msg proposes SO_PEERCRED-stamped board identity. These are accident guards, not boundaries, and should be described that way.
- Spend: simplify-challenge says delete it; capability-product offers a machine-wide rebuild keyed by session and repository.
- aitest weight: simplify-challenge calls it questionable on run count (426 of 100,002 runs); admission-core shows its worker leases hold 66-90% of bookings, so it dominates the admission problem whatever its run share.
- oomd status: `aira install --status` reports the oomd and delegation drop-ins as missing, stale or inactive, while the journal shows that same policy live and killing from the user-slice monitor.

## Not covered by the review

- Nothing was built, run, reproduced or replayed. The restart brown-out, re-declare takeover, stderr hang, ID counter seeding at 1, wrong-checkout push, MCP escaping and the predicted install failure all rest on code reading; each needs one targeted test.
- No admission replay exists: queue wait is not split by cause, the one-factor rule is not shown safe, and the origin of the 7 GiB worker bookings is untraced.
- Why user-slice memory pressure exceeds 40% with tens of GiB free (the trigger for the oomd kills) is not established.
- The installed unit files and drop-in contents under ~/.config were not read, so who set the slice overrides and what the daemon's environment is are inferred.
- internal/entry/write.go (1,313 lines), the proposed sole ticket store's write path, was not read in full; its allocation, atomic edit and lock behaviour need review before betting on it.
- The message board's state machines, store correctness and the four harness hook installers were sized, not reviewed; hook semantics (stop_hook_active) were taken from documentation.
- aitest Python internals, the daemon side of worker admission, the ci-shim and direct modes, container integration and VRAM admission were skimmed or not covered.
- Lease compare-and-swap, crash replay and the ownership ledger were read once and not attacked; the lease findings are about usefulness, not correctness.
- Sibling repositories were not searched for callers of `aira git`, `confine-reserve`, leases or findings; MCP usage from Codex, Gemini and OpenCode sessions is unmeasured; flag usage covers committed automation only.
- The ticket store was not searched for prior owner decisions that several proposals would reverse (exit-code contract, both-spellings rule, milestone as a label only, the unbounded admission wait, the 8G to 4G lane change).
- The December swarm method's review quality and escape rate are unmeasured, so there is no evidence on whether it is better or worse than the written loop.
- The TUIs were not run interactively; the palette-in-top and cursor-drift findings are from code.
- All performance timings are estimates; no benchmark was run, and the cost of cgroup stat reads under many scopes was not measured.
- Git behaviours behind two audit findings (submodule git-dir placement, squash-merge ancestry) were cited from memory.
- Reviewer side effects to know about: two reviewers ran systemctl commands that print unit text from ~/.config, one ran `aira check` once (it refreshes derived index rows), one contacted the public Go module proxy; nothing in the repository was modified.
