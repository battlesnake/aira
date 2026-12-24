# State-machine study, 2026-12-24

Historic record. It answers: based on how AIRA is supposed to work, which state machines should exist, how do they stack, and where does today's code differ? The work that follows from it is in [`../plans/2026-12-24-state-machine-architecture-plan.md`](2026-12-24-state-machine-architecture-plan.md).

## Method

- 11 readers each inventoried one area (plus one for code intelligence, reported separately in [`../plans/2026-12-24-intel-review-notes.md`](2026-12-24-intel-review-notes.md)). For every machine: states, transitions, where the state physically lives, every writer, validation, crash behaviour, tests, and which other machines record the same fact.
- Two architects designed a target independently, one deleting first and one starting from a strict containment tree. A third agent attacked both for remaining overlaps, unassigned machines and uncovered review findings, then merged them.
- Nothing was built or run. Line references are as read on 2026-12-24.

## What exists today

152 machines were found outside code intelligence: 4 explicit and clean, 27 explicit but writable from outside their file, 121 implicit. 63 have writers in more than one package.

| Area | Machines | Explicit, clean | Explicit, leaky | Implicit | Span packages | Readers' verdicts |
|---|---|---|---|---|---|---|
| job-client | 14 | 0 | 4 | 10 | 5 | 6 derive, 5 make-explicit, 2 merge, 1 keep |
| admission-lease | 14 | 1 | 3 | 10 | 5 | 6 make-explicit, 5 merge, 2 derive, 1 keep |
| daemon-process | 14 | 0 | 0 | 14 | 3 | 6 make-explicit, 6 merge, 2 derive |
| killers | 14 | 0 | 0 | 14 | 7 | 5 merge, 4 derive, 3 make-explicit, 2 delete |
| tickets-claims | 14 | 1 | 2 | 11 | 6 | 5 make-explicit, 5 merge, 2 derive, 2 keep |
| store | 14 | 0 | 2 | 12 | 5 | 4 make-explicit, 4 merge, 3 keep, 2 delete, 1 derive |
| message-board | 14 | 1 | 7 | 6 | 4 | 4 keep, 3 merge, 3 make-explicit, 2 derive, 2 delete |
| aitest | 14 | 0 | 1 | 13 | 7 | 8 make-explicit, 2 keep, 2 merge, 1 derive, 1 delete |
| install | 14 | 1 | 3 | 10 | 8 | 7 make-explicit, 4 merge, 2 derive, 1 keep |
| tui | 14 | 0 | 2 | 12 | 1 | 7 make-explicit, 5 merge, 1 delete, 1 derive |
| outcome-crosscut | 12 | 0 | 3 | 9 | 12 | 7 make-explicit, 4 merge, 1 derive |

The recurring shapes of implicit state:

- **The program counter.** A job launch is one 1,085-line function; its phase is which statement is executing, plus atomics and `sync.Once` values.
- **The same fact in several records.** "This job is running" is held by the supervisor, the daemon lease, the cgroup, the detach record, the list record and the child pid.
- **Two numbers where one is meant.** Each admission lease carries a cap and a separate mutable booking with five writers.
- **Stored "in progress" markers** that a dead process had to clear, in place of an operating-system fact (lock held, socket open, cgroup populated).
- **Mode strings read from the environment** in several places, each with its own default.
- **Three-valued facts flattened to two** on the way to an exit code, a row or a display.

Every machine, with file and line references, is in the [inventory appendix](2026-12-24-state-machine-study-inventory.md).

## Principles for the target

- P1 Delete first. Something is a state machine only if (a) some event is illegal in some state, (b) its state outlives one straight-line call or takes events from several sources, and (c) no kernel or filesystem fact already holds it. Fail (a): a value or label. Fail (b): a procedure with a typed result. Fail (c): a pure derived view, never stored. About 150 inventoried machines become 23: 17 Go, 4 Python, 2 deferred Rust.
- P2 One fact, one home, preferring kernel fact, then one durable record, then one in-memory field. 'Queued or holds capacity' = daemon Lease. 'Processes exist' = the cgroup. 'How far the launch got' = the supervisor's Attempt. 'How the job ended' = one confine_runs row per scope id. 'Who works on X' = one claim file. 'Ticket stage' = the status key in the ticket file. 'A daemon serves this state' = flock plus socket.
- P3 One machine = one file = one package. The state type and fields are unexported and only that file assigns them. One stated exception for durable machines: the pure transition file is in internal/domain and exactly one load/save pair is in the storing package, which names no state constant.
- P4 Containment, never overlap. A child has one parent. Two ends of a socket are two machines owning different facts, joined by one wire type in a leaf package. A routine called by two owners (scope teardown, signalling a tree) is a stateless idempotent procedure with a typed result, not a machine with two parents.
- P5 Exactly one actor may end a scope at any moment. While the supervisor process is alive it is the Attempt; once the supervisor pid (with start tick) is dead it is the Lease. Aitest worker scopes always belong to the Lease. Socket EOF alone never kills an ordinary job.
- P6 Process death is observed through an OS fact (flock, socket, pid plus start tick, cgroup populated), never through a stored 'in progress' marker that the dead process had to clear. Every machine states 'ephemeral, rebuilt by X' or 'durable in Y, one atomic write per edge'.
- P7 An in-between configuration is a state, not an error or an intruder. The half-applied slice-limit and WSL RAM resize (soft limit above hard limit) reads as 'pending: <remaining step>'. It never blocks the daemon upgrade, is never auto-reverted, and admission always uses the live hard limit.
- P8 Modes and settings are one immutable configuration value resolved at daemon start into configured, effective and reason, readable from the running daemon.
- P9 Unknown is a value: distinct in memory, on the wire and in the database (NULL, never 0, false, empty or 'missing'). A terminal outcome is computed once and every surface renders it.
- P10 Order: make installs work, make kill behaviour safe, make the gates mechanical, delete, then formalise what survives. Do not convert, port tests for, or pilot a pattern on anything whose deletion is undecided.
- P11 Enforcement is mechanical and small: declared legal edges, a test that drives the real machine over every state and event, and one source scan that fails on an outside writer.
- P12 Admission, crash recovery, lease, ID-allocation and kill-path changes take the two-loop review. Everything from WP-10 on lands through a PR with the WP-07 gates.

## The target stack

21 machines survive (code intelligence excluded). Each has one owning file, one home for its state, and one parent.

| Machine | Owning file | Parent | States | Single home of the state |
|---|---|---|---|---|
| DaemonLifecycle | `internal/daemon/lifecycle.go` | root (started by the systemd unit) | Configuring (build the immutable Config); Owning (flock held, databases open); Recovering (listening; grants frozen so survivors re-establish first); Serving; Draining (evaluator stopped first, then handler contexts cancelled); Stopped | Memory only. Ownership is the kernel flock on <state>/aira/daemon.lock plus the socket; build id and protocol are stamped in the lock record and every reply. |
| Lease | `internal/daemon/lease.go` | DaemonLifecycle (driven by the pure per-pass admission function) | Queued; Granted{holder attached \| detached: socket closed but supervisor pid alive, capacity still held}; Closing{cause}: teardown in progress, capacity still held until the scope is confirmed empty; Ended{reported(outcome) \| rejected(reason) \| cancelled \| holder-lost \| daemon-stopping} | Memory while live. On Ended (except daemon-stopping) one insert-once confine_runs row in confine.db keyed by scope id, written by one store function called only from this file. Exit, OOM and peak are nullable. |
| SliceCeiling | `internal/daemon/sliceceiling.go` | DaemonLifecycle | Unevaluated{reason}; Unthrottled; Throttled{machine-reserve \| system-pressure}; the last two optionally Held{since} | One typed in-memory value; inputs are kernel files and the host-memory sampler shared with WatchdogEpisode. |
| WatchdogEpisode | `internal/daemon/watchdog_episode.go` | DaemonLifecycle | Idle; Arming(n); Critical(cooldown); Hold; flag Latched | Memory; audit rows are output written after the signal. |
| LongPollExchange | `internal/daemon/longpoll.go` | DaemonLifecycle (one per long-poll connection) | Admitting; Scanning; Waiting; Draining (answer eof); Replying; Closed | Request memory; the awaited facts are durable rows or lease events. |
| LongPollClient | `internal/wire/longpoll_client.go` | the calling verb or UI | Init; Exchanging; Backoff; Done{answered \| timeout \| fatal(code) \| cancelled} | Invocation memory; owns the cursor. |
| Attempt | `internal/runner/attempt.go` | root of the supervisor process | Preflight; Queued; Admitted; Placing (setup handshake read to EOF); Running; Stopping{cause; first cause wins}; Draining (streams, bounded); TornDown; Ended{Completed(exit, cause) \| NeverRan(code) \| LaunchFailed(code) \| Unknown(reason)} | Supervisor memory. The outcome travels on the lease release and the Lease writes the row. A detached job's record.json becomes a write-once launch descriptor with no phase. |
| LeaseClient | `internal/runner/lease_client_linux.go` | Attempt (or the aitest broker, one instance per worker) | Requesting{queued \| reconnecting}; Held; Reconnecting; Redeclaring; Lost{gave-up \| exclusive-lost \| refused}; Closed | Memory; the socket is the reservation. |
| StdinPlane | `internal/runner/run_input_server_linux.go` | Attempt (opened entering Running, closed on any end) | Prepared; Free; Claimed; Closed | One in-memory field plus the socket file. |
| WorkItemStatus | `internal/domain/workitem_sm.go (load/save only in internal/entry/write.go)` | root of the ticket domain | per class from config; aira's class: held, planned, in-progress, in-review, done, retired, superseded | The single `status` key in the ticket file (git, per checkout). 'Held' is a status value, not a second key. |
| WorkClaim | `internal/entry/claim.go (transition and storage in one package)` | root of the ticket domain (refers to a ticket by id; not reset by status, because status differs per checkout) | Unclaimed; Claimed{owner session, worktree, branch, since} | One small file per ticket under <git common dir>/aira/claims/, written under the existing entry-write lock. Every worktree sees it and no daemon is needed. |
| Message (only if the board is kept) | `internal/domain/msg_lifecycle_sm.go (load/save in internal/store/board.go)` | board event log (plain type) | open (expired is derived from expires_at); closed; redacted; terminal edge: deleted by retention | state.db board_messages, one save function. |
| Receipt (only if the board is kept) | `internal/domain/msg_receipt_sm.go (load/save in store/board.go)` | Message | none (no row); seen; ack; nack; done | state.db board_receipts. |
| AgentCursor (only if the board is kept) | `internal/domain/msg_cursor_sm.go (load/save in store/board.go)` | board event log | derived from the three numbers: Uninitialised, Clean, Pending | state.db board_cursors, three sequence numbers, no state column. |
| Loader | `cmd/aira/ui_loader.go` | Screen | NeverLoaded; Loading; Ready; Refreshing (last-good shown); Stale{last-good, code}; Failed{code} | UI memory. |
| Screen | `cmd/aira/ui_screen.go` | the app's run(), which returns one typed exit reason (quit \| hop \| signal \| error) | top: None \| Filter \| Picker \| Form \| Confirm \| Result, with Follow \| Frozen and pane Closed \| Inspector \| LogTail; board: Columns \| Detail \| SearchInput \| SearchResults; overview: Table \| SearchInput | UI memory. |
| Action | `cmd/aira/ui_action.go` | Screen | Collecting; Confirming{none \| confirm \| arm-then-confirm with a deadline}; Dispatching(request id); Done{applied \| rejected \| unknown} | UI memory. |
| SuiteRun | `internal/pylib/aitest/suite_run.py` | the confined job's process | Collected; Bootstrapped; Running; Stopping{complete \| fail-fast \| maxfail \| admission-terminal \| stall \| leases-lost}; Draining; Reported{pass \| fail \| unevaluated-only}; containment grade changed only by degrade(reason): Enforced \| LedgerOnly \| UnconfinedFallback | Python memory; not resumable by design. |
| Worker | `internal/pylib/aitest/worker_record.py` | SuiteRun | Acquiring; Placing; Idle; Running{assignment, since}; Stalled; Stopping; Retiring{deadline}; Killed; Finalized | Python memory. The scope directory belongs to the daemon Lease; Python never removes it. |
| TestRecord | `internal/pylib/aitest/test_record.py` | SuiteRun | Collected; Queued; Assigned(attempt); Passed; Failed; Skipped; Error; Unevaluated{reason, required} | Python memory; junit and terminal output are renderings. |
| BrokerSession | `internal/pylib/aitest/admit.py` | SuiteRun | New; Starting; Ready; Failed; Closed; pending-request table: entry present = sent; a late grant for an abandoned id is released | Python memory, child process and pipes. |

### Per machine

#### DaemonLifecycle

- Purpose: One daemon process per state directory. Only owner of 'recovering / serving / draining' and only taker of the instance lock.
- Children: Lease (through the admission pass), SliceCeiling, WatchdogEpisode, LongPollExchange
- How others interact with it: Phase(), Done(phase), Context(), Config(). Outsiders use the pure read wire.ObserveOwnership(paths), which never takes the lock.
- Crash rule: Ephemeral. The kernel drops the lock; the next start has an empty ledger in Recovering. A handler panic logs the stack and exits. No drain-timeout state.
- Absorbs today's: daemon-process/1 Daemon process lifecycle; daemon-process/2 State-directory ownership (lock-holding half); daemon-process/10 Restart-recovery freeze; daemon-process/11 Shutdown drain; outcome-crosscut/Daemon launch provenance

#### Lease

- Purpose: One reservation for one job, worker or sub-reservation: sole authority for 'queued / holds capacity', sole actor on a scope whose supervisor is dead, sole writer of the job's durable end row.
- Children: none
- How others interact with it: Enqueue, Establish(peer), Grant, Reject(reason), Reanchor(peer), Push, Cancel, RequestStop(cause), HolderEnded(outcome), HolderGone, Adopt(orphan scope) which enters Closing directly, TeardownDone. Queries: IsQueued, HoldsCapacity, Kind, Cap. Kind is fixed at creation and is the only input to the kill rule. Transitions return the effects to run after the queue lock is released. The shim-only fail-fast latch is one one-way bool set only by Trip() in this file, which also rejects every Queued lease. The connection handler is one linear driver in lease_conn.go.
- Crash rule: Daemon restart: leases vanish and holders re-Establish during Recovering. Supervisor pid dead without an outcome: Closing, teardown, row with cause supervisor-lost. Supervisor alive but socket closed (keeper gave up): detached, no kill. Both daemon and supervisor died: after Recovering the scope sweep calls Adopt, so capacity, teardown and the row keep one owner. Worker lease: broker socket EOF goes straight to Closing, as today.
- Absorbs today's: admission-lease/Admission lease lifecycle; admission-lease/Lease booking (reduced to one cap); admission-lease/Lease holder; admission-lease/Worker claim and daemon-created worker scope; admission-lease/CPU slot booking (one more field, or deleted after the replay); admission-lease/VRAM per-lease ramp; daemon-process/7 Server side of a lease-bearing connection; killers/Lease close triggers scope kill; killers/Stale granted-lease reclaim; killers/Kill request (cancel and stop edges); killers/Fail-fast latch; aitest/M8 Worker lease (daemon half); recentScopeRuns and the cancelled-scope tombstones

#### SliceCeiling

- Purpose: Pressure throttle on how much of the slice may be booked; publishes one reading per pass.
- Children: none
- How others interact with it: Sample(reading, now); Snapshot() carries raw maximum, effective maximum and soft-limit state ('inert' when soft >= hard).
- Crash rule: Ephemeral; admission uses the live hard limit until a window is sampled.
- Absorbs today's: admission-lease/Slice RAM ceiling (controller half)

#### WatchdogEpisode

- Purpose: Debounce and cadence for acting on host memory pressure against uncapped work only.
- Children: none
- How others interact with it: Sample(available, ok) -> action. Victims chosen by cgroup, ranked by subtree RSS, thresholds from MemTotal. Confine supervisors are never victims (their jobs are capped), so this machine never touches a Lease or Attempt.
- Crash rule: Ephemeral; a new daemon starts Idle and needs a fresh debounce.
- Absorbs today's: killers/Watchdog pressure episode

#### LongPollExchange

- Purpose: One blocking request on the daemon: confine --wait, and board wait if the board is kept.
- Children: none
- How others interact with it: Pure Step(event) -> next action, driven by one loop; parameterised by scan function and timeout mode.
- Crash rule: Ephemeral; daemon stop answers eof and the client reconnects with its cursor or scope id.
- Absorbs today's: message-board/WaitExchangeSM; daemon-process/14 Watch long-poll exchange; job-client/End-of-job observation (daemon waiter); admission-lease/Job terminal outcome as resolved by confine --wait

#### LongPollClient

- Purpose: Client end of every long wait: exchange, back off, reconnect across a daemon restart, finish typed.
- Children: none
- How others interact with it: Step(event) -> action; request builder, decoder and fatal-code predicate are parameters. Works on wire frames only and must not import core.
- Crash rule: Ephemeral; resumes from its cursor.
- Absorbs today's: message-board/WaitClientSM; tui/WatchConnection; job-client/End-of-job observation (client half)

#### Attempt

- Purpose: One confined launch (one scope id): what the live supervisor may do next, producing the single JobOutcome value. One machine over two backends (cgroup, ci-shim).
- Children: LeaseClient, StdinPlane
- How others interact with it: fire(event) under one mutex, fed by admission reply, setup result, child exit, signal, deadline, daemon stop{cause} and lease change. Deadlines and the scope monitor are event sources. Phase bodies may live in sibling files; state and edges live here.
- Crash rule: Ephemeral. Supervisor death by any signal is handled by the Lease. Death before the release byte: the setup child reads EOF and exits.
- Absorbs today's: job-client/Attempt launch lifecycle; job-client/ci-shim lifecycle; job-client/Job and OOM-retry loop; job-client/Setup handshake and release gate; job-client/Stop request and kill execution; job-client/Deadline source; job-client/Stream capture (output half); job-client/Detached job record (its phases)

#### LeaseClient

- Purpose: Client end of one lease connection from first dial to close; reports loss upward.
- Children: none
- How others interact with it: Request(ctx) -> Granted{cap, cpu} | Ungoverned{why} | Refused{code}; State(); OnChange; OnStop(cause); Close(outcome).
- Crash rule: Ephemeral. Daemon restart: re-declare from the same pid. A detached supervisor delivering its outcome waits for the daemon without a deadline; a foreground one waits a bounded time and says so if undelivered.
- Absorbs today's: job-client/Admission outcome as seen by the client; job-client/Lease keeper; daemon-process/8 Client lease keeper; daemon-process/9 Client pre-grant admission reconnect loop; aitest/M7 Worker admission request (Go half); aitest/M8 Worker lease (Go half); aitest/M12 Lease keeper reconnect machine

#### StdinPlane

- Purpose: Optional stdin socket of a detached job: one client at a time. Candidate for deletion under the 60-day use rule.
- Children: none
- How others interact with it: Open(), Close(); clients learn readiness by connecting.
- Crash rule: A leftover socket refuses connections and is removed with the scope's launch descriptor.
- Absorbs today's: job-client/Stream capture and stdin conduit (stdin half)

#### WorkItemStatus

- Purpose: A ticket's workflow stage in one ticket model, with a per-class vocabulary and an optional edge table.
- Children: none
- How others interact with it: ValidateTransition(class, from, to); IsClosed, IsWorkable, IsOpen are the only definitions. Ready(items, claims) is a pure function with a closed reason enum.
- Crash rule: Durable; one atomic rename under the entry-write lock with a digest recheck. A killed writer leaves only a temp file, swept by the next writer.
- Absorbs today's: tickets-claims/TicketStatus; tickets-claims/Hold / milestone gate; tickets-claims/Entry-v1 store status

#### WorkClaim

- Purpose: The only record of 'someone is working on X, in this checkout'.
- Children: none
- How others interact with it: Claim, Release, Takeover (legal only when the holder's worktree is gone). Resolve(git worktree list) is the only liveness reader.
- Crash rule: Durable single-file write. A claim whose worktree is gone reads as abandoned and is replaceable. Nothing expires by clock.
- Absorbs today's: tickets-claims/Ticket lease incl. token file; tickets-claims/Worktree binding; tickets-claims/Area hints (deleted); the dead assignee field

#### Message (only if the board is kept)

- Purpose: May one board message still be receipted, closed or redacted.
- Children: Receipt
- How others interact with it: Close, Redact, Resolve(now); effects are returned.
- Crash rule: Durable; one transaction per edge. Physical erasure is a truncating checkpoint after redaction and at every open.
- Absorbs today's: message-board/MessageSM; message-board/Row retention and compaction

#### Receipt (only if the board is kept)

- Purpose: How far one recipient acknowledged one message.
- Children: none
- How others interact with it: Transition(parent, event); one edge table instead of three copies.
- Crash rule: Durable; one transaction.
- Absorbs today's: message-board/ReceiptSM

#### AgentCursor (only if the board is kept)

- Purpose: One agent's position in the board log: committed <= nudged <= delivered.
- Children: none
- How others interact with it: Apply(PollMode, batch), Commit, Nudge, Reset.
- Crash rule: Durable; a crash while Pending redelivers from committed.
- Absorbs today's: message-board/CursorSM; message-board/Hook nudge watermark and turn guard; message-board/Poll mode

#### Loader

- Purpose: One keyed asynchronous load in a terminal UI, with late replies rejected in one place.
- Children: none
- How others interact with it: Request, Result(token, payload | code), TimerDue, Invalidate.
- Crash rule: Ephemeral.
- Absorbs today's: tui/PanelFetch; tui/BoardDataFreshness; tui/BoardCardLoaders; tui/TopDetailPane log-tail loader; tui/TopLiveView (last-good half)

#### Screen

- Purpose: Which overlay owns the keyboard, one enum per app; pages and focus are rendered from it.
- Children: Loader, Action
- How others interact with it: Key(event) -> (state, effects).
- Crash rule: Ephemeral.
- Absorbs today's: tui/Overlay/modal stack; tui/BoardBrowse; tui/TopLiveView (follow/frozen); tui/TopDetailPane; tui/App session and mode

#### Action

- Purpose: One user-initiated daemon verb: collect, confirm, dispatch once, classify.
- Children: none
- How others interact with it: One per-verb table gives value source and confirm policy; the target is pinned by job id.
- Crash rule: Ephemeral; a lost reply is shown as unknown.
- Absorbs today's: tui/PaletteAction; tui/InlineAction; tui/TopKillArm

#### SuiteRun

- Purpose: One aitest session from collection to a three-valued verdict; every stop condition is a named edge.
- Children: BrokerSession, Worker, TestRecord
- How others interact with it: run() -> verdict mapped to distinct exit codes.
- Crash rule: Death closes the broker; the daemon tears down every worker scope.
- Absorbs today's: aitest/M1 Suite run lifecycle; aitest/M2 Suite admission mode; aitest/M13 Fail-fast latch

#### Worker

- Purpose: The supervisor's view of one forked worker: pipes, pidfd, one lease handle, one ordered assignment.
- Children: none
- How others interact with it: placed, assign, started, result, stop, exited, lease_lost, finalize.
- Crash rule: In-flight test retried once alone; the unstarted tail is requeued without spending attempts.
- Absorbs today's: aitest/M3 Worker record; aitest/M6 Fixture-batch chunk lifecycle; aitest/M8 Worker lease (Python handle)

#### TestRecord

- Purpose: One collected test through to its reported outcome.
- Children: none
- How others interact with it: One method per edge; queue, results and attempts are views of the records.
- Crash rule: Ephemeral.
- Absorbs today's: aitest/M5 Per-test lifecycle; outcome-crosscut/Test-result outcome (aitest side)

#### BrokerSession

- Purpose: The Python end of the one broker conversation. The Go end (worker_admit_broker_linux.go) is a relay over LeaseClient instances with no state of its own.
- Children: none
- How others interact with it: start, claim -> id, cancel, release, on_event on the supervisor's selector; one 'all leases lost' event on death. No silent restart.
- Crash rule: Death closes every lease socket; SuiteRun gets one leases-lost event.
- Absorbs today's: aitest/M10 Broker session; aitest/M7 Worker admission request (Python half)

## Machines that disappear

Deleted outright, or turned into a pure view computed from another machine's state and never stored:

- DERIVED job-client/Outcome and termination-cause classification, outcome-crosscut/Confined-job outcome, confine --wait/--status projection, job-client/Deadline facet: one JobOutcome value in internal/wire (it crosses the process boundary, so it cannot live in runner). Trailer, summary, wait result, stats and exit status are renderings of it.
- DERIVED job-client/Scope-integrity verdict: reduced to three anomaly events (escaped, migrated, stragglers killed). contained / unverified / handoff-unverified deleted.
- DERIVED job-client/Detached job record status, killers/Scope liveness status, tui/JobRowProjection: one pure JobPhase(lease state, scope observation, run row) with one word function, in internal/runner/job_phase.go.
- PROCEDURE killers/Confine scope teardown and aitest/M9 Worker cgroup scope: runner.TeardownScope(scope, cause, grace, timeout) -> NoOp | ConfirmedEmpty | Unconfirmed | Removed. The only code writing cgroup.kill or removing a scope. Python's two rmdir sites (supervisor.py:611, 620) are deleted.
- PROCEDURE killers/Watchdog per-target signal escalation, the shim group kill and the fail-fast sweep's signalling: one signalTree(targets, grace) with a closed per-target result including Survived.
- PROCEDURE killers/Kill request: resolve through JobPhase, authorise by one rule, then Lease.Cancel or Lease.RequestStop(operator).
- PROCEDURE killers/Orphan-scope reaper: a stateless sweep; empty unowned directories are removed, populated scopes with a dead supervisor and no lease go to Lease.Adopt.
- PROCEDURE job-client/Detach launch handshake, daemon-process/3 ensure-daemon, daemon-process/6 per-connection handler (one per-verb kind table), aitest/M4 worker child loop: linear code, one function each, one typed result.
- MERGED daemon-process/4 Client one-shot exchange (seven copies): one wire.Exchange with a sealed result Answered | NotSent | OutcomeUnknown.
- DERIVED daemon-process/2 ownership as seen by clients, install/M8 Daemon authority: wire.ObserveOwnership(paths).
- DERIVED daemon-process/5 and install/M9 Version skew: one wire.Compat verdict per handshake. install/M10 Build identity stays a value, extended with protocol and tag.
- VALUE daemon-process/12 Daemon modes, killers/Subsystem mode, outcome-crosscut/Subsystem mode x5 and start-up configuration, admission-lease/Admission configuration switches: one immutable Config built in DaemonLifecycle.Configuring, in internal/daemon/config.go.
- VALUE outcome-crosscut/Confine/install mode and install/M2: one three-value mode in the install record; an unreadable record is unevaluated.
- DERIVED admission-lease/Queue admission gate, Queue order, Head protection, Small-job lane, exclusive drain/hold: pure functions computed once per pass in internal/daemon/admit_pass.go. The gate precedence reads Phase(); it stores no copy of closing or recovering.
- KEPT AS DATA admission-lease/Session tier table: a persisted table with a load status, not a machine.
- DERIVED admission-lease/VRAM gauge and killers/VRAM sample: one reading function (NeverSampled | Unavailable | Fresh | Stale), one source.
- DELETED killers/OOM-steer (owner decision, after WP-08) and the whale interlock.
- DELETED killers//etc system policy: user-slice and user-service oomd kill drop-ins and their two threshold lines. What remains (delegation, sysctl) is three separate derived facets.
- DERIVED killers/Slice memory limits, install/M4: one LimitState per limit from desired record, unit text, systemd value with drop-in paths, cgroup file and MemTotal -> applied | pending{step} | overridden-by{path} | unevaluated; soft limit additionally 'inert'.
- DERIVED install/M3, M5, M6, M7, M11, M12, M13, message-board/Board hook installation: one ArtifactState classifier with one atomic publish, a delegation facet, and 'daemon's own report differs from the desired record'.
- PROCEDURE install/M1, M14: one ordered observe-compare-act list; the only stored fact is the desired-configuration record. No install machine and no step journal.
- DELETED daemon-process/13 Project scope cache and eject exclusion: with one file-based ticket store the daemon holds no per-project store. Until WP-22 it stays as is; if the owner keeps schema 1 it returns as an explicit ScopeRegistry (Building, Ready, Failed, Ejecting).
- DELETED tickets-claims/Outbox intent, store/1 write intent saga, store/3 journalling, store/4 counter trust, store/5 audit-log ownership, store/6 and tickets-claims project registration, store/8 index freshness, store/9 Rebuild, outcome-crosscut/Project schema mode: all go with the single store.
- MERGED tickets-claims/ID allocation, store/2, store/14: one allocator, internal/entry/write.go. Read in this pass: under one flock it scans all worktrees plus the high-water file plus a configured floor, fsyncs the high-water file, then link(2)s, so a crash leaves a gap, never a reissue.
- DERIVED tickets-claims/Readiness and Worktree audit recommendation; tickets-claims/Worktree registry and store/7 from `git worktree list`.
- DELETED tickets-claims/Finding disposition and Requirement status with their families.
- VALUE outcome-crosscut/Operation verdict, Response envelope, Facet establishment values, store/10 Check report dimension status: Verdict, Outcome and Known[T] in internal/codes.
- HELPERS, not machines: store/12 schema version (ordered step list), store/13 file locks, message-board/Board notifier and wait slots, aitest/M14 extraction cache (marker file plus prune and repair, or deleted if aitest is packaged separately).
- NOT A MACHINE outcome-crosscut/Build/CI gate step outcome: the gate prints ran / skipped(reason) per tier and exits 3 when a required tier was skipped.
- PLAIN TYPES message-board/BoardLogSM (Append, Compact, CheckCursor), IdempotencyGateSM (a lookup over a unique key), SubscriptionSM (a filter record), Board identity resolution (one function shared with the confine owner chain).
- DERIVED store/11 Rant redaction and board redaction: one bool on the row plus a truncating checkpoint after the write and at every open. No purge-pending state.
- DELETED aitest/M11 legacy admit relay, confine-reserve, tui/ExecuteLauncher and the dashboard palette, area hints.

## Where the two designs disagreed

- Holder identity on re-declare. A returns a grant token; B compares the peer pid. Chose B's direction. The re-declare frame is documented as version-frozen, and the daemon ledger is memory only, so a token could not be checked after a restart, which is the case re-declare exists for.
- What a lost lease socket means. A tears down any scope-bearing lease on holder EOF; B waits a grace. Chose neither: teardown requires the supervisor pid (with start tick) to be dead. The keeper has a deliberate give-up path that leaves the job running, so EOF alone would kill live jobs.
- Admission queue. B makes it a machine; A computes the gate per pass. Chose A: B's Closing and Recovering gate values repeat the daemon phase.
- Scope teardown, process teardown, connection handler, detach launcher, ensure-daemon, install. B models them as machines; A as procedures. Chose A: each is linear with a typed result, and B itself calls teardown stateless and install journal-free.
- Redaction. B adds a three-state machine with a purge-pending column; A uses a checkpoint. Chose A, with a checkpoint at every open to cover a crash in between.
- Project registration and the daemon's scope cache. B keeps two machines; A deletes registration and never mentions the cache. Chose deletion of both once the ticket store is file-only, with the explicit machines as the named fallback.
- Claim home. A: a state.db table; B: a file under the git common directory. Chose the file: the entry writer already locks there and works without the daemon.
- Claims before or after the ticket store. A builds claims first; B after. Chose B: A's version is built in the store layer its next package largely deletes.
- Hold. A keeps a second front-matter key; B makes it a status. Chose B: one key per state, and entry-v1 classes already have free status vocabularies while `hold` is a refused key.
- Session tiers and deadline source. B lists them as machines; A as data and an event source. Chose A.
- AppSession. B has a machine; A returns a typed exit reason from run(). Chose A.
- Where JobOutcome lives. Both put it in runner. Chose internal/wire because supervisor, daemon and store all use it and store should stop importing runner.
- Lease and job contract packaging. A does it in few large packages; B in five. Kept lease (WP-17), outcome (WP-19) and attempt (WP-20) separate because each needs its own two-loop review. Orphan cleanup moved into the lease package so it does not wait for the attempt rewrite.
- Watchdog timing. Both place it near the end. Moved to WP-09 by excluding confine supervisors from victims, which removes the dependency on the lease connection and one stop cause.
- Rebuild storm. A offers an interim fix only if the decision slips; B defers it to the store rewrite. Made it a separate 1-2 hour package.
- Pattern package. A: event-keyed table plus five checks; B: the same plus file directives, a parent-graph check and a generated document. Chose a next-state map, one walker and one scan.
- Pilot machines. Both pilot on Receipt (B also on Message). Changed to the ticket graph and the long-poll pair, because the board may be cut.

## Defects the critic found in the designs

All are resolved in the merged target above unless the entry says it is left open.

- (a) Overlap, A: after a restart with a dead supervisor the reaper tears down the orphan outside the Lease, so row writing, capacity and teardown have two owners. Closed by Lease.Adopt.
- (a) Overlap, B: Redaction and Message both store 'redacted', and Redaction has two parents.
- (a) Overlap, B: a stop in progress is recorded in Job.Stopping, in the StopRequest sub-state and in ScopeTeardown's states.
- (a) Overlap, B: ScopeTeardown and ProcessTeardown are declared machines with two possible parents, against B's own containment rule.
- (a) Overlap, A: ticket stage is held in two keys, status and hold.
- (a) Both end the claim when the ticket closes. Status is per checkout, so closing on a branch would free the claim while every other checkout still shows the ticket as planned and offers it again.
- (b) A does not absorb, delete or derive daemon-process/13 (project scope cache and eject exclusion). It also does not name store/12, store/13 or the CI gate step outcome in its lists.
- (b) B accounts for every inventoried machine in substance, but it does not name store/14 or several intel entries (daemon socket, plugin runner) one by one.
- (c) A and B place JobOutcome in runner although the daemon and store must read and write it; internal/store already imports runner for this reason.
- (c) WorkClaim (both), Message, Receipt and the cursor span domain and store despite 'one machine, one package'. Claim now sits in one package; the others use a stated load/save exception.
- (c) A combines Screen and Action into one entry with two files; B's EnsureDaemon in the leaf wire package would pull process spawning and daemon paths into a leaf.
- (d) All 10 critical/high findings appear in a package in both designs, but three closures were weak: queue-wait-dominant (both concede the booking change may address less than half the wait), rebuild-git-storm (depended on an undecided owner choice) and watchdog attribution (scheduled behind the lease or lifecycle rewrites).
- (d) Both claim capability-product/unserved-contention is closed by the lease work. It is not: its evidence is long-idle live codex scopes plus missing disk, port and I/O limits. It is left open.
- (d) domain/readiness-is-per-checkout, claimed by B, is only softened by the longer-lived claim; it needs readiness read from one integration ref. Left open.
- (e) A deletes oom-steer in WP-08 with a dependency on WP-01 only, although its own note says to decide it together with the admission model in WP-07.
- (e) A builds the claim machine in the schema-1 store layer one package before deleting most of that layer.
- (e) B compacts the registry and prunes worktree rows in WP-11, then deletes both in WP-22 and WP-23.
- (e) Neither saw that deployment order matters: the user leg of `aira install` fails at the limit check before publishing the daemon, so on this box no daemon change can be installed cleanly until the limits package lands. The /etc leg runs first and is not blocked.
- (e) B's re-declare rule for workers names the parent lease's holder, but the worker socket is held by the aitest broker process, not the supervisor whose pid is in the scope id. As written it would refuse legitimate worker re-declares after a restart.
- (f) The event-keyed table in both designs cannot express machines that exist today: admit(true|false) reaches two states, and daemon EOF reaches Done or Backoff.
- (f) A's smtest checks and B's directives, forest check, ratchets and generated page cost several times the lines they save. Only three of the eight board machines keep a legal-next list.
- Both treat the move to entry-v1 as a migration. The code refuses `hold` and `blocked_by` as reserved keys and makes no readiness claim, so features must be added first and another project's contract changes.
- internal/entry/write.go, flagged by both as unread in full: I read its create, high-water and edit paths. Locking, high-water fsync before link, and digest recheck before rename are present. Not read: the high-water scan and file helpers, the set, mv and note front ends, and the stage-4 validator.
