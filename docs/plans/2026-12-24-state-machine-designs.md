# State-machine designs, 2026-12-24: the two independent designs and the critique

Historic record. Two architects designed the target stack from the same inventory without seeing each other's work; a third agent attacked both and merged them. The merged result is the target in [`2026-12-24-state-machine-study.md`](2026-12-24-state-machine-study.md) and the work packages in [`2026-12-24-state-machine-architecture-plan.md`](2026-12-24-state-machine-architecture-plan.md). The two source designs are kept here because the roads not taken explain the merged choices.

Both designs include entries for code intelligence drawn from the inventory only. They are records of the designers' view; the plan schedules no change there, and the plan's later addendum keeps the message board.

## The critique

### Disagreements resolved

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

### Defects found in the designs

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

### Residual risks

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
- The intel machines come from the inventory only and may already be superseded in the v2 worktree.

## Design A: delete first

### Principles

- P1 Admission test for a machine (delete-first). Something is a state machine only if all three hold: (a) it has a refused edge, i.e. some event is illegal in some state; (b) its state must outlive one call or one goroutine's straight-line code, because several event sources post to it or it is durable; (c) no kernel or filesystem fact already holds that state. Fail (a): it is a label or value type. Fail (b): it is a procedure with a typed result. Fail (c): it is a pure derivation over the kernel fact. Applying this takes today's ~150 inventoried machines to 22 (15 Go, 4 Python, 3 Rust).
- P2 One fact, one home, chosen in this order: kernel/filesystem fact (cgroup populated, socket open, flock held, pidfd, file exists, `git worktree list`) > one durable record > one in-memory field. Every other carrier is a pure projection function in one file and is never written independently. Concretely: 'job is queued or holds capacity' lives only in the daemon Lease; 'job processes exist' only in the cgroup; 'how the job ended' only in one confine_runs row per scope id; 'who works on ticket X' only in one claim row; 'daemon serves this state dir' only in the flock plus socket.
- P3 One machine = one file = one package. State type and fields are unexported; only transition functions in that file assign them; readers get query methods. A durable machine has exactly one load/save pair in the store that contains no state literals and writes with compare-and-set on the previous state. A machine may call other machines only through their exported API; a parent drives its children (Lease closing calls runner.TeardownScope), never by writing their fields.
- P4 Hierarchy by ownership, never by overlap. A child is held by exactly one parent and is reset when the parent leaves the state that owns it. Two machines in different processes that mirror each other (Lease and LeaseClient, LongPollExchange and LongPollClient, BrokerSession Go and Python halves) share exactly one wire definition in the leaf package and report divergence as a named state (Lost), not as a silent mirror.
- P5 Process death is a transition observed through an OS fact, never a stored 'in progress' marker. No machine persists a non-terminal marker that its own process must clear (today's violations: detach record phases, intel meta.status=building, cancelled-scope tombstones, oom-steer applied map, hook watermark). Each machine declares one crash rule: 'ephemeral, rebuilt from X by Y' or 'durable in Z, resume action per non-terminal state'.
- P6 A transitional configuration is a state, not an error and not an intruder. The half-applied slice-limit and WSL RAM resize (soft limit above hard limit, declared != loaded != live, declared cap versus MemTotal) is represented by one derived LimitState with a named remedy; it never blocks the daemon upgrade leg and admission keeps using the live hard limit (kernel truth) throughout.
- P7 Modes and settings are configuration, not state: one immutable Config resolved once in the daemon's Configuring phase from (install record, environment), with configured/effective/reason per subsystem, served by one status read. Five off/observe/enforce types, 20+ FromEnv parsers and 29 shimMode branches are not machines.
- P8 Three-valued facts stay three-valued end to end. A terminal value (JobOutcome, Verdict) is computed once at the terminal transition and every surface renders from it; 'unevaluated' is a distinct value with a reason, stored as NULL, never as zero, false, empty string or 'missing'.
- P9 Delete before formalising, and decide the deletion before designing the machine. No machine is made explicit while the deletion decision on its host is open (booking stack, leases, schema-1 store, `aira tui`, oom-steer, legacy relay, findings/requirements). Order of work: cheap safety fixes, then deletions, then the tiny pattern package, then restructuring; tests for mechanisms about to be deleted are not ported.
- P10 Ordering constraints that are safety-critical: (1) re-declare must be bound to the original holder before lease-close kills are generalised to every scope; (2) restarts must be harmless (booking identity across restart, wait reconnects, outcome delivery is at-least-once) before the daemon becomes crash-only; (3) the admission replay precedes the booking collapse. Anything touching admission, crash recovery, leases or ID allocation takes the two-loop review.
- P11 Mechanical enforcement, not prose: every machine's edges are data (a declared table), an exhaustive state-by-event test is generated from it, and source-scan guard tests (the repo already uses this pattern in internal/codes/produced_test.go, internal/daemon/admit_pin_charge_guard_test.go, internal/daemon/small_lane_guard_test.go) fail the build when a state field, a state column or a kernel kill write appears outside its owning file.

### Target machines

#### DaemonLifecycle

- Owning file: `internal/daemon/lifecycle.go`
- Purpose: The one daemon process per state dir: exactly one writer of state.db and one admission ledger, and every handler can ask which phase the daemon is in. Crash-only: a handler panic logs the stack and exits; systemd restart plus re-declare is the recovery path.
- States: Configuring (build immutable Config: confine mode, per-subsystem configured/effective/reason, knobs, Origin); Owning (state flock held, DB open); Recovering (listening; grants held until deadline so survivors re-declare first); Serving; Draining (evaluator stopped first; handler contexts cancelled; lease conns released without kill); Stopped
- Parent: root (supervised by the systemd unit, an external machine AIRA does not model). Children: Lease (through the admission pass), SliceCeiling, WatchdogEpisode, LongPollExchange (one per long-poll connection)
- Single home of the state: Nothing durable. Phase is one in-memory field; ownership is the kernel flock on <state>/aira/daemon.lock plus the socket; build id and protocol are stamped into LockInfo and every reply.
- How others interact with it: Phase(); Done(phase) channel; Context() that handlers derive from; Config() read-only; Serve becomes a short driver calling the transitions. Clients never touch it: they call wire.ObserveOwnership(paths), a pure function returning Free | Serving{pid,build,proto} | Starting | UnreachableFromHere | ServiceOwnedStopped | Stale.
- Crash rule: Ephemeral. Kernel drops the flock; next start opens an empty ledger in Recovering and granted survivors re-establish through LeaseClient re-declare carrying their cap (booking is one number, so restart is an identity). No drain-timeout path: ErrDrainTimeout, retainInstance and the silent recover are deleted.
- Absorbs: daemon-process/1 Daemon process lifecycle (Server.Serve); daemon-process/10 Restart-recovery freeze; daemon-process/11 Shutdown drain and its per-handler meaning; daemon-process/12 Daemon modes and settings (as the Config value built in Configuring); outcome-crosscut/Daemon subsystem mode x5; outcome-crosscut/Daemon start-up configuration; outcome-crosscut/Daemon launch provenance (Origin attribute); killers/Subsystem mode and effective authority; admission-lease/Admission configuration switches; admission-lease/Queue admission gate (its stored inputs: recovering and closing come from Phase())

#### Lease

- Owning file: `internal/daemon/lease.go`
- Purpose: One admission request and its hold on capacity, for a job, a worker or a sub-reservation. The ledger is the sum of caps over leases that hold capacity; a lease holds capacity exactly until its scope is confirmed gone. The only authority for 'queued / holds capacity / gone'.
- States: Queued; Granted (holder attached); Closing (holder lost or release requested while the scope may still be populated; teardown in progress; still counted); Rejected{reason: timeout | failfast | cancelled}; Released{cause: holder-release(outcome) | holder-lost | operator | daemon-stopping | reaper}
- Parent: DaemonLifecycle (driven by the per-pass admission function, which is pure over leases). Children: none stored; calls runner.TeardownScope(scope, cause, grace) and store.RecordRunOutcome through their APIs
- Single home of the state: In memory only, by design: the slice queue's lease table. Sub-state is fields of this one type changed only by its methods: kind (job | worker | sub-reservation, fixed at creation), holder (conn identity plus a grant token), cap (the single booking number), push mark. Recovery is the Establish event.
- How others interact with it: Enqueue, Establish(token), Grant, Reject(reason), Reanchor(token), Push, Cancel, BeginClose(cause), Release(cause, outcome). Queries: IsQueued, HoldsCapacity, Kind, Cap. Each transition returns effects split into under-lock (ledger re-derive, close grant channel) and after-unlock (kick evaluator, notify LongPollExchange, teardown, write run row), so no call site remembers them by hand. One holder routine shared by admit, worker-admit and re-declare front halves; stop and peer-EOF beat a coincident grant.
- Crash rule: Ephemeral; rebuilt by Establish during Recovering. Holder socket EOF without a release message, daemon not Draining: BeginClose(holder-lost), TeardownScope with cause lease-closed, run row written with cause supervisor-lost, then Released. Daemon Draining: Released(daemon-stopping) with no kill. A populated scope with no lease found after Recovering is handled by the stateless reaper pass, not by this machine.
- Absorbs: admission-lease/Admission lease lifecycle (admitWaiter.state); admission-lease/Lease booking (charge vs cap): reduced to the single cap field; admission-lease/Lease holder: connection handlers and re-declare; admission-lease/Worker claim and daemon-created worker scope; admission-lease/CPU slot booking and idle downgrade (if CPU admission survives the replay: a second field, same transitions); admission-lease/VRAM per-lease ramp marks; daemon-process/7 Server side of a lease-bearing connection; killers/Lease close triggers scope kill (worker peer-EOF), generalised to every scope-bearing lease; killers/Stale granted-lease reclaim (deleted: Closing makes the state impossible); killers/Kill request (the queued-cancel half); aitest/M8 Worker lease (daemon half); aitest/M9 Worker cgroup scope (daemon is sole creator and remover); admission-lease/Job terminal outcome ... cancel tombstones (cancelled is a run row, not a side map)

#### SliceCeiling

- Owning file: `internal/daemon/sliceceiling.go`
- Purpose: The daemon's pressure throttle on how much of the slice may be booked; publishes one RamCeiling snapshot per pass (raw max, terminal ceiling, effective max, soft-limit state including 'inert: high >= max') so every consumer sees the same numbers.
- States: Unevaluated{reason} (warming up, expired, unreadable); Unthrottled; Throttled{basis: machine-reserve | system-pressure}; each of the last two optionally Held{since} within TTL
- Parent: DaemonLifecycle. Children: none
- Single home of the state: In memory, one typed value published under one mutex; inputs are kernel files (memory.max, memory.high, memory.current, memory.stat) and the single host-memory sample shared with WatchdogEpisode.
- How others interact with it: Sample(reading, now) transition called by its own loop; Snapshot() read-only for the admission pass, `confine --list` and `aira top`.
- Crash rule: Ephemeral; starts Unevaluated and admission uses the raw live hard limit until a full window is sampled.
- Absorbs: admission-lease/Slice RAM ceiling: static limit and dynamic ceiling controller; killers/Watchdog pressure episode (only the shared MemAvailable sampler)

#### WatchdogEpisode

- Owning file: `internal/daemon/watchdog.go`
- Purpose: Debounce and cadence for acting on host memory pressure against uncapped work (the middle layer of the stated kill model: scope cap, watchdog, kernel). Victims chosen by cgroup, ranked by subtree RSS; thresholds derived from MemTotal at start.
- States: Idle; Arming(n); Critical(cooldown); Hold; flag Latched on the episode
- Parent: DaemonLifecycle (gated by Config's effective watchdog mode). Children: none stored; each action calls the shared procedure signalTree(targets, grace) -> per-target outcome {Exited | Killed | Survived | Skipped | Unresolved}; a confine supervisor in a victim subtree is routed to runner.TeardownScope with cause=watchdog
- Single home of the state: In memory on the watchdog goroutine; audit rows written after the signal from a buffered channel.
- How others interact with it: Sample(available, ok) -> action; nothing else writes its fields.
- Crash rule: Ephemeral; restart begins Idle and needs a fresh debounce. A victim that had only SIGTERM when the daemon died is not pursued.
- Absorbs: killers/Watchdog pressure episode; killers/Watchdog per-target signal escalation (becomes the shared signalTree procedure, also used by the fail-fast sweep and the shim backend); killers/Fail-fast latch and sweep (the sweep half)

#### LongPollExchange

- Owning file: `internal/daemon/longpoll.go`
- Purpose: One blocking wait on the daemon, as a pure step function (event in, next action out) driving a small loop, parameterised by a scan function and a timeout mode. One implementation for board wait, `confine --wait` and (if kept) watch.
- States: Admitting; Scanning; Waiting; Draining (daemon stopping: terminal answer eof); Replying; Closed
- Parent: DaemonLifecycle (one per LongPoll-kind connection; connection handling itself is a linear procedure with a per-verb kind table, not a machine). Children: none
- Single home of the state: Per-request memory only; the facts it waits on are durable rows (board events, confine_runs) or Lease events.
- How others interact with it: Step(event) -> action {scan, wait, drain, reply, close}; zero action is stop. Callers supply scan(); wake comes from one notifier that the store write path fires when rows were appended.
- Crash rule: Ephemeral; daemon stop answers eof and the client machine reconnects with its cursor or scope id; nothing is lost because the awaited facts are durable.
- Absorbs: message-board/WaitExchangeSM; daemon-process/14 Watch long-poll exchange; admission-lease/Job terminal outcome as resolved by confine --wait (the waiting half); job-client/End-of-job observation (the daemon waiter loop); outcome-crosscut/confine --wait / --status result projection (the wait itself); message-board/Board notifier and wait slots (kept as primitives it uses)

#### LongPollClient

- Owning file: `internal/wire/longpoll_client.go`
- Purpose: Client end of every long wait: exchange, back off, reconnect across a daemon restart, finish with a typed result. Lives in the leaf wire package next to the single Exchange implementation and the Compat verdict.
- States: Init; Exchanging; Backoff; Done{answered | timeout | fatal(code) | cancelled}
- Parent: the calling verb (msg wait, confine --wait, board TUI stream, watch if kept). Children: none
- Single home of the state: Per-invocation memory; owns the cursor.
- How others interact with it: Step(event) -> action; parameterised by request builder, decoder and fatal-code predicate; zero action is stop.
- Crash rule: Ephemeral. A mutating wait whose outcome is unknown is reported unknown and not retried.
- Absorbs: message-board/WaitClientSM; tui/WatchConnection; daemon-process/9 Client pre-grant admission reconnect loop is NOT absorbed here (it goes to LeaseClient); daemon-process/4 one-shot exchange is the plain Exchange function beside it; job-client/End-of-job observation (client fallback and reconnect)

#### Attempt

- Owning file: `internal/runner/attempt.go`
- Purpose: The single lifecycle of one confined launch (one scope id) inside the supervisor: decides what may happen next and what may be claimed afterwards. One machine over a Backend value (real cgroup | ci-shim process group) with declared capabilities; unsupported capabilities yield unevaluated evidence or an up-front refusal.
- States: Preflight; Queued; Admitted; Placing; Running; Stopping{cause, first cause wins}; Reaped; TornDown; terminal Outcome: Completed{exit, cause} | NeverRan{code} | LaunchFailed{code} | Unknown{reason}
- Parent: root of the `aira confine` process (the detach launcher is a separate short linear procedure; --retry-on-oom is deleted, so there is no Job machine above it). Children: LeaseClient, StdinPlane, calls TeardownScope, deadlineSource (event source), scope monitor (three anomaly events) through their APIs
- Single home of the state: Supervisor memory. Its only durable projection is one confine_runs row per scope id (the JobOutcome), delivered at-least-once on the lease release message and idempotent by scope id; the daemon writes that row itself when it tears down an orphan. The detached record.json becomes write-once launch metadata (argv, log paths, input socket, supervisor identity) with no phase.
- How others interact with it: fire(event, evidence) under one mutex, callable from the signal, deadline, wait and lease-watch goroutines; Outcome() after terminal. One observer hook per committed transition feeds trailer facets and the release message. Phase bodies take one struct. External observers never read it: they call runner.JobPhase(leaseState, scopeObservation, runRow), a pure function.
- Crash rule: Ephemeral. Supervisor death by any signal closes the lease socket; the daemon Lease handles it (Closing, teardown, run row with cause supervisor-lost). A signal while Queued is an ordinary edge to NeverRan. Every terminal kind emits exactly one run report, including LaunchFailed.
- Absorbs: job-client/Attempt launch lifecycle (real-cgroup supervisor); job-client/ci-shim lifecycle; job-client/Job and OOM-retry loop; job-client/Setup handshake and release gate (Placing; handshake read to EOF); job-client/Stop request and kill execution (Stopping; one stop routine: optional grace, subtree kill, wait-empty); job-client/Deadline source and deadline facet (source kept as event source; facet is a pure function of Stopping); job-client/Outcome and termination-cause classification (the terminal JobOutcome value in runner/job_outcome.go); job-client/Scope-integrity verdict (reduced to three events); job-client/Detached job record and its status (phases deleted); killers/Confine scope teardown (the supervisor-side call sites); outcome-crosscut/Confined-job outcome

#### LeaseClient

- Owning file: `internal/runner/lease_client.go`
- Purpose: Client end of one lease connection from first dial to close: wait fail-closed for a grant, keep the hold across daemon restarts by re-declaring with the grant token, and report loss upward instead of logging it. Used by Attempt and by the aitest broker.
- States: Requesting(queued | reconnecting); Held; Reconnecting; Redeclaring; Lost{reason: gave-up | exclusive-lost | refused}; Closed; terminal results of Requesting: Granted{lease, cap, cpu} | Ungoverned{why} | Refused{code}
- Parent: Attempt (or the broker's lease table). Children: none
- Single home of the state: Memory plus the socket itself, which is the reservation.
- How others interact with it: Request(ctx, req) -> typed result; State(); OnChange(callback); Close(outcome) carries the JobOutcome so lease end and job end are one event. Mode is an explicit policy value {Redeclare, HoldOnly, ExclusiveWatch}.
- Crash rule: Ephemeral. Daemon restart: reconnect and re-declare; Lost reaches the trailer and the ledger as lease=lost. Client death: socket EOF is the release signal to the daemon.
- Absorbs: job-client/Admission outcome as seen by the client; job-client/Lease keeper; daemon-process/8 Client lease keeper; daemon-process/9 Client pre-grant admission reconnect loop; aitest/M12 Lease keeper reconnect machine; aitest/M8 Worker lease (Go client half); aitest/M7 Worker admission request (Go client classification)

#### StdinPlane

- Owning file: `internal/runner/run_input_server_linux.go`
- Purpose: The optional stdin socket of a detached job: at most one client at a time, permanently closed at job end. Deletion candidate under the 60-day use rule; kept minimal until then.
- States: Prepared; Free; Claimed; Closed
- Parent: Attempt (opened on entering Running, closed on any terminal). Children: none
- Single home of the state: Memory (one atomic state) plus the socket file.
- How others interact with it: Open(), Close(); accept loop does compare-and-swap Free<->Claimed.
- Crash rule: Ephemeral; a socket file left by a killed supervisor is removed by the daemon when it tears the scope down.
- Absorbs: job-client/Stream capture and stdin conduit (the stdin half; output becomes one stream helper with a bounded Draining step, no machine)

#### WorkItemStatus

- Owning file: `internal/domain/workitem_sm.go`
- Purpose: One work item's stage in ONE ticket model (entry-v1 files): a per-class status vocabulary with an optional transition table, with 'held' as a gate on the start edge instead of a free boolean. Exports the only IsClosed/IsWorkable/IsOpen predicates.
- States: per class, from config; for aira's own class: planned(open | held), in-progress, in-review, done, retired, superseded
- Parent: root of the ticket domain (project adoption is the fact '.aira/config exists at the git toplevel', not a machine). Children: WorkClaim
- Single home of the state: The `status` (and `hold`) front-matter keys of the entry file in git, per checkout, written by the one entry writer (lock, read, validate, temp, rename).
- How others interact with it: Restore(file); Transition(event) -> result; IsClosed/IsWorkable/IsOpen. Readiness is the pure function Ready(status, blockers, claim) -> reason enum {ready | claimed-by | in-progress | held | blocked | closed | fail | unevaluated}.
- Crash rule: No intermediate durable state: an edit is one atomic rename under the entry-write flock; a killed writer leaves a temp file swept by the next writer.
- Absorbs: tickets-claims/TicketStatus (schema-1 workflow); tickets-claims/Hold / milestone gate; tickets-claims/Entry-v1 store status; outcome-crosscut/Project schema mode (deleted by unifying)

#### WorkClaim

- Owning file: `internal/domain/claim_sm.go`
- Purpose: The single record of 'someone is working on ticket X, in which checkout'. Shown as claimed_by in `aira ready`; gives the board a stable address. Liveness is derived (the worktree still exists per `git worktree list`), not a TTL, heartbeat or boot id.
- States: Unclaimed; Claimed{owner session, worktree, branch, since}; Ended{released | abandoned(worktree gone) | closed(ticket closed)}
- Parent: WorkItemStatus (live only while the item is workable; the closing transition ends it). Children: none
- Single home of the state: One row per (project, ticket) in state.db table claims, written only by one load/save pair in internal/store/claim.go with compare-and-set on generation.
- How others interact with it: Claim(owner, worktree), Release, Takeover(owner), WorktreeRemoved, TicketClosed; Resolve(worktreeExists) is the only liveness reader.
- Crash rule: Durable, single transaction per transition, no intermediate state. A claim whose worktree vanished is moved to Ended{abandoned} by the audit pass; nothing expires by clock.
- Absorbs: tickets-claims/Ticket lease (claim) incl. token file; tickets-claims/Area hints (touch) (deleted); tickets-claims/Worktree binding (worktree register); tickets-claims/Worktree registry / activity (existence derived from git); store/7 Worktree registration and activity

#### Message

- Owning file: `internal/domain/msg_lifecycle_sm.go`
- Purpose: One board message: may it still be receipted, closed or redacted.
- States: open (expired is derived from expires_at, never stored); closed; redacted; terminal edge from any state: deleted by retention
- Parent: board event log (a plain type: Append allocates the seq and writes the event row together; Compact; CheckCursor). Children: Receipt
- Single home of the state: state.db board_messages.state plus fields, through one save function in internal/store/board.go.
- How others interact with it: Restore (with cross-field invariants), Close, Redact; Resolve(now). Transitions return effects (append event of kind K, redact body).
- Crash rule: Durable; each transition is one IMMEDIATE transaction, no torn state.
- Absorbs: message-board/MessageSM; message-board/BoardLogSM (becomes the plain event-log type); message-board/IdempotencyGateSM (becomes one lookup function over a UNIQUE key); message-board/Row retention and compaction (a stated terminal edge); store/11 Rant redaction (shares one redaction helper; physical purge is a routine TRUNCATE checkpoint, not a state)

#### Receipt

- Owning file: `internal/domain/msg_receipt_sm.go`
- Purpose: How far one recipient has acknowledged one message.
- States: none (no row); seen; ack; nack; done
- Parent: Message (reads its resolved state read-only). Children: none
- Single home of the state: state.db board_receipts, one save function.
- How others interact with it: Transition(event, reason, seq) -> result; the edge table is declared once (three copies today).
- Crash rule: Durable, one transaction per receipt or batch.
- Absorbs: message-board/ReceiptSM

#### AgentCursor

- Owning file: `internal/domain/msg_cursor_sm.go`
- Purpose: One agent's position in the board event log: committed <= nudged <= delivered. Owns the poll policy keyed by an explicit PollMode value, and the hook's 'already announced' position.
- States: Uninitialised (no row); Clean (delivered == committed); Pending (delivered > committed); the state is derived from the three numbers, no state column
- Parent: board event log. Children: none
- Single home of the state: state.db board_cursors row (committed_seq, delivered_seq, nudged_seq).
- How others interact with it: Apply(mode PollMode, batch) ; Commit(seq); Nudge(seq); Reset(seq); EffectiveSince(). Refuses regression and seq ahead of the log by calling the log's CheckCursor.
- Crash rule: Durable; a crash while Pending redelivers from committed_seq. Nudge is at-most-once per event by construction.
- Absorbs: message-board/CursorSM; message-board/Poll mode (implicit); message-board/Hook nudge watermark and turn guard (watermark file, flock and stale heuristics deleted); message-board/SubscriptionSM (becomes a plain optional filter record plus match functions)

#### Loader

- Owning file: `cmd/aira/ui_loader.go`
- Purpose: One keyed async load in a terminal UI: is the data absent, loading, shown, or last-good under an error; rejects late replies in one place. One type, many instances (every panel, board card detail, board search, top log tail).
- States: NeverLoaded; Loading; Ready; Refreshing (last-good shown); Stale{last-good, code}; Failed{code}
- Parent: Screen. Children: none
- Single home of the state: UI process memory.
- How others interact with it: Request(), Result(token, ok|code), TimerDue(), Invalidate(); pure value-returning reducer (state, effects).
- Crash rule: Ephemeral; rebuilt on start.
- Absorbs: tui/PanelFetch; tui/BoardDataFreshness; tui/TopLiveView (its last-good snapshot; Follow/Frozen is one field of the top Screen); tui/TopDetailPane and log-tail loader; tui/BoardCardLoaders (humanize deleted)

#### Screen (with child Action)

- Owning file: `cmd/aira/ui_screen.go and cmd/aira/ui_action.go (one file each; per-app enums top/board/overview declared in ui_screen.go)`
- Purpose: Which overlay owns the keyboard in each terminal app, and the one user-initiated mutation flow under it. Pages, focus and key routing are rendered from the enum, so dashboard-only keys cannot exist in top.
- States: top Screen: None | Filter | Picker | Form | Confirm | Result, plus Follow/Frozen and pane Closed|Inspector|LogTail; board Screen: Columns | Detail | SearchInput | SearchResults; overview Screen: Table | SearchInput; Action: Collecting(Picker|Form) -> Confirming(policy: none | confirm | arm-then-confirm with wall-clock deadline) -> Dispatching(request id) -> Done(applied | rejected | unknown)
- Parent: the app's run() function, which returns one typed exit reason (quit | hop(target) | signal | error); context cancellation is the stop state. Children: Loader instances, Action, LongPollClient (board stream)
- Single home of the state: UI process memory.
- How others interact with it: Key(event) reducer; a parent leaving Confirm drops the Action. Job and claim words come from runner.JobPhase and the claim Resolve result, never re-derived in the face.
- Crash rule: Ephemeral. A dispatched action whose reply is lost is shown as unknown; the daemon is the authority.
- Absorbs: tui/Overlay/modal stack; tui/PaletteAction; tui/InlineAction; tui/TopKillArm; tui/BoardBrowse; tui/App session and mode; tui/ExecuteLauncher (deleted with `aira tui`); tui/JobRowProjection (replaced by the shared phase-to-word function)

#### SuiteRun

- Owning file: `internal/pylib/aitest/suite_run.py`
- Purpose: One pytest --aitest-workers session: phases, the containment grade, and every stop condition as a named edge; ends with a three-valued verdict mapped to distinct exit codes.
- States: COLLECTED; BOOTSTRAPPED; RUNNING; STOPPING{reason: complete | fail-fast | maxfail | admission-terminal | stall | all-leases-lost}; DRAINING; REPORTED{pass | fail | unevaluated-only}; sub-state admission mode: ENFORCED | LEDGER_ONLY | UNCONFINED_FALLBACK | TERMINAL (one degrade(reason) edge)
- Parent: the confine job (the Go Attempt) through one structured launch coordinate (one env var holding JSON). Children: BrokerSession, Worker, TestRecord
- Single home of the state: Python process memory; results reach pytest reports and junit as renderings.
- How others interact with it: _enter(phase, reason); degrade(reason); stop(reason).
- Crash rule: Ephemeral, not resumable by design: supervisor death closes the broker, the daemon tears down every worker scope.
- Absorbs: aitest/M1 Suite run lifecycle; aitest/M2 Suite admission mode; aitest/M13 Fail-fast latch (suite level)

#### Worker

- Owning file: `internal/pylib/aitest/worker_record.py`
- Purpose: The supervisor's view of one forked worker from admission to reaping; owns its pipes, pidfd, exactly one lease handle and its current Assignment (an ordered list of TestRecords; a 'chunk' is just an Assignment longer than one).
- States: ACQUIRING; PLACING; IDLE; RUNNING{since}; STALLED; STOPPING; RETIRING{deadline}; KILLED; FINALIZED
- Parent: SuiteRun. Children: its Assignment's TestRecords while assigned
- Single home of the state: Python memory; the process, pidfd and pipes are kernel facts. The scope directory is owned by the daemon Lease; Python only enters it and reads counters, and final peak and OOM flag come back on the release acknowledgement.
- How others interact with it: placed, assign, started(nodeid), result, stop, exited, lease_lost, kill_deadline, finalize. Deadlines are properties of states so the selector timeout is computed, not hand-merged.
- Crash rule: Ephemeral. Worker death: unstarted tail of the Assignment is requeued without spending attempts; the in-flight test is retried once alone.
- Absorbs: aitest/M3 Worker record; aitest/M6 Fixture-batch chunk lifecycle; aitest/M9 Worker cgroup scope (Python rmdir path and retry set deleted); aitest/M4 Worker child loop stays a linear procedure sharing one wire module with this file

#### TestRecord

- Owning file: `internal/pylib/aitest/test_record.py`
- Purpose: One collected test from collection to its reported outcome, with 'unevaluated(reason)' first-class through junit to the exit code.
- States: COLLECTED; QUEUED; ASSIGNED(attempt); PASSED; FAILED; SKIPPED; ERROR; UNEVALUATED{reason}
- Parent: SuiteRun (assigned to at most one Worker at a time). Children: none
- Single home of the state: Python memory; queue, results, attempts, reasons and the replayed set become views of it.
- How others interact with it: assign(), record(outcome), requeue(), unevaluated(reason) (the only path to UNEVALUATED, reason required).
- Crash rule: Ephemeral; lost with the supervisor.
- Absorbs: aitest/M5 Per-test lifecycle; outcome-crosscut/Test-result outcome (aitest side)

#### BrokerSession

- Owning file: `internal/pylib/aitest/admit.py (Go peer: internal/runner/worker_admit_broker_linux.go, a table of LeaseClient instances with no state machine of its own)`
- Purpose: The one long-lived broker conversation carrying admission requests and lease events for a suite. Responses are selector events, not blocking reads; no silent restart and no relay fallback.
- States: NEW; STARTING; READY; FAILED; CLOSED; pending-request table inside it: entry present = SENT; removed on GRANTED | DENIED; a late grant for an abandoned id is released by the session
- Parent: SuiteRun. Children: none
- Single home of the state: Python memory plus the child process and two pipes; hello carries protocol and vocabulary versions generated from one table into Go and Python.
- How others interact with it: start(), claim(need) -> id, cancel(id), release(lease), on_event(frame); raises one suite-level 'all leases lost' event when the session dies holding leases.
- Crash rule: Ephemeral. Broker death: every lease socket closes, the daemon tears down every worker scope, SuiteRun gets all-leases-lost and stops or requeues without spending attempts.
- Absorbs: aitest/M10 Broker session; aitest/M7 Worker admission request (Python half); aitest/M11 Legacy admit relay (deleted)

#### RepoWriter (intel, Rust; deferred until the v2 worktree lands)

- Owning file: `rust/aira-intel/crates/intel-store/src/writer.rs (proposed; intel code was not opened for this plan)`
- Purpose: The only component allowed to rebuild a repository's index: single-flight with one coalesced pending request, publishing a new generation in the same transaction as the rows so readers keep the previous generation during and after a failed build.
- States: Idle{last_outcome}; Running{kind: sync | scip | embed | warm, target, started}
- Parent: intel server process (binding, serving, draining is process position plus a lock file held for its lifetime). Children: none
- Single home of the state: The published index is a value: Absent | Published{generation, base_sha, config hash} in the SQLite meta table; 'building' and 'error' are deleted as index states. Writer exclusion is an OS file lock on the DB.
- How others interact with it: request(kind, target, deadline) -> accepted(job id) | coalesced; status().
- Crash rule: Process death releases the file lock; the previous generation stays published and readable; nothing to repair.
- Absorbs: intel/Base index lifecycle (meta.status); intel/Repo writer; intel/Auto-sync trigger (a trigger policy); intel/Embed job; intel/Plugin invocation (run before the transaction via one subprocess helper)

#### ScoutRun (intel, Rust; kept as is, deferred with the rest)

- Owning file: `rust/aira-intel/crates/intel-scout/src/scout.rs`
- Purpose: One grounded question: retrieve, draft, verify, repair or fall back to facts only; fail-closed by construction.
- States: retrieving; drafting; verifying; repairing(n<=2); verified; facts_only{reason enum}
- Parent: one intel request (which pins one index generation and one worktree overlay). Children: none
- Single home of the state: Nothing until verified; then one row in the SQLite verified_cache keyed by repo, question, scope and cited blobs (the in-memory copy is deleted).
- How others interact with it: run(question, deadline) -> brief; one finish function for all early returns.
- Crash rule: A crash loses only the run.
- Absorbs: intel/Scout run; intel/Verified brief cache (two copies); intel/GPU and worker admission (one process-wide permit pool it takes a slot from)

### Deleted or derived

- DELETED outright - admission: the separate booking machine (charge vs cap) with its five writers, the `accounted` flag, the outcome string as state, charge==0 sentinel, grantCharge/discountable/autoResized flags, pin_charge.go and its three modes, the RAM half of auto_resize.go, `confine --resize` with its verb and MCP tool, the test-fixture ramp class, fastClass provisional/proven, freezeHolderSeq and the lane's own head reference, admitRegistryMu and the single-queue registry accessors. Replaced by one cap per lease and one configured factor (after the replay; owner decision).
- DELETED outright - killers: oom-steer (owner decision; if overbooking keeps it, it becomes a stateless per-pass write with no `applied` map), the whale interlock, the systemd-oomd user-slice and user-service kill policy and its two threshold lines, the stale granted-lease reclaim pass (impossible once Lease has Closing), the cancelled-scope tombstone map, recentScopeRuns, the 250 ms settle timer and its unknown path.
- DELETED outright - job client: the ci-shim lifecycle as a second copy, the Job/OOM-retry machine (--retry-on-oom deleted; owner decision), ConfineAdmissionTimeout and the 'rejected' literal, neverRanExitCode, the scope-integrity contained/unverified/handoff-unverified verdict (three anomaly events kept), ledger columns oom_killed and timed_out (derived from the cause), confineLockedWriter and the relay pipe, the 1 s handshake timer, the mutable phases of the detached record.json (Phase/Terminal/AdmittingAt/RunningAt), the pidfd-polling second end-waiter.
- DELETED outright - daemon process: the legacy runtime-dir lock, ErrDrainTimeout/retainInstance/exitOnDrainTimeout, the silent recover(), the duplicate runner.DaemonProtocolVersion constant and its pin test, six of seven hand-written exchange copies, withOldDaemonManagementHint, the eight *ForTest setters in the release binary.
- DELETED outright - tickets and store (owner decision: entry-v1 files as the only ticket store): the outbox write-intent saga and intent-retire, the ID allocation lifecycle table states, counter trust (next_seq=0 sentinel), owner.json audit-log ownership, journal.jsonl with both journaled flags and its flush/replay, the tickets/requirements index and its freshness state (W_STALE_INDEX), most of Rebuild (ref scan, phases), the project registration lifecycle (staged/registered/ejected rows), the schema-mode switch and internal/entry/guard.go verb tables, legacy migration code. If the owner keeps schema 1 instead, two machines return: CreateIntent (Reserved, Written, Logged, Conflicted, Retired) in internal/store/intent_sm.go and Project (Staged, Registered, Ejected) in internal/store/project_sm.go.
- DELETED outright - coordination: the ticket lease with TTL, heartbeat, boot-id liveness, token files, steal and the 30 s reaper (nine liveness predicate copies), area hints, the dead assignee field, the unreachable draft status, worktrees.active.
- DELETED outright - unused families (owner decision per family): finding disposition and reconciliation findings as stored rows, requirement status as anything but a label, test-report ingest and FlakyState, quota/spend/usage mod/insights, `aira git` and internal/gitremote, `aira tui` with its ExecuteLauncher and palette, the legacy admit relay and the `worker-admit` verb, `confine-reserve`, the board humanize loader and its remote-model call, the board hook watermark file and lock, agy and opencode hook installers (unless 30 days of rows show use).
- DELETED as machines, kept as plain types or functions - board: IdempotencyGateSM (one lookup over a UNIQUE key), SubscriptionSM (optional filter record plus match functions), BoardLogSM (event-log type: Append, Compact, CheckCursor), the stored 'expired' message state and MaterializeExpiry, the cursor state column, WaitExchangeSM shadow fields slotHeld/hasResponse/eof.
- DERIVED view - JobPhase: runner.JobPhase(lease state from the daemon, scope observation from cgroupfs, run row) -> one enum (queued, admitted-not-launched, running, unsupervised, stopping, finished, gone, unevaluated) with one phase-to-word function, in internal/runner/job_phase.go. Replaces Scope liveness status (four derivations in three packages), the `--list` row, ConfineDetachState, ConfineKillResult.Phase, topLiveCell and the board's SupervisorLive read.
- DERIVED view - every surface of a job's end: trailer, ran=no line, summary JSONL, wait result, log-chunk state fields, `--status`, stats 'clean/failed', and the process exit of both the launch form and `--wait` are rendered by functions in one file from the single runner.JobOutcome value (from the Attempt's terminal transition, or read back from the confine_runs row).
- DERIVED view - admission pass: QueueGate (one enum per pass: closing > failfast-tripped > slice-unreadable > recovering > exclusive-held > exclusive-draining > open, from DaemonLifecycle.Phase, the fail-fast latch bool and the leases), Order(leases, tiers, now), HeadProtection (computed once per pass and shared by lane and main walk), lane eligibility and occupancy, exclusive drain/hold, the restart freeze, ramp windows. All pure functions in internal/daemon/admit_pass.go with an injected clock; no stored state besides the fail-fast latch.
- DERIVED view - gauges: VRAM reading (NeverSampled | Unavailable | Fresh | Stale from one function used by admission and display, one source), CPU ceiling (a constant), the host-memory sample (one sampler, two consumers). The session tier table stays a persisted table with a load state (unevaluated | loaded); it is a value store, not a machine.
- DERIVED view - daemon reachability and compatibility: wire.ObserveOwnership(paths) -> named state (replaces StatusInfo's two booleans, state-directory ownership, daemon authority, launch provenance probes); wire.Compat(client, daemon) -> Same | BuildDiffers | DaemonOlder | DaemonNewer computed once per handshake with one reaction table (replaces protocol/build skew handled in five files). Build identity stays the existing value type, extended with protocol and tag.
- DERIVED view - install (no machine at all; `aira install` is a reconciler and `--status` is its Observe step): ArtifactState(path, desired bytes) -> absent | current | stale | modified-by-user | foreign | unsafe | unevaluated for unit files, /etc drop-ins, hook configs, skill targets; LimitState per slice limit from four observations (desired record, unit text, systemd effective value plus DropInPaths, cgroup file, MemTotal) -> applied | pending-reload | pending-relogin | resize-in-progress (declared != live, or soft limit >= hard limit) | overridden-by(path) | exceeds-machine | unevaluated; delegation not-installed | pending-relogin | active from delegation facts only; daemon currency = desired record versus the daemon's own reported build and effective Config. The single stored fact is the desired-configuration record (today's install-mode.json extended, with a three-value mode enum). Replaces install M1-M9, M11-M14 and killers 'Slice memory limits' and '/etc system policy'.
- DERIVED view - tickets: Readiness (one function, closed reason enum), worktree audit recommendation (kept as the existing pure classifier, fed by WorkItemStatus.IsClosed and WorkClaim.Resolve), worktree existence (from `git worktree list`), check-report dimension status (three helper functions as the only writers; becomes codes.Verdict folding).
- PROCEDURE with a typed result, not a machine - runner.TeardownScope(scope, cause, grace, confirmTimeout) -> {NoOp | ConfirmedEmpty | Unconfirmed | Removed, cause} in internal/runner/scope_teardown.go: the only code that writes cgroup.kill or rmdirs a scope; called by Attempt's stop routine, the daemon Lease on close, the kill request and the reaper. Replaces seven kill sites with seven result types.
- PROCEDURE, not a machine - kill request (Resolve through JobPhase, Authorise by one rule shared by CLI/MCP/TUI, then Lease.Cancel or deliver a stop cause to the supervisor over the lease connection, falling back to TeardownScope(cause=operator) only when the supervisor is gone); orphan-scope reaper (stateless reconcile pass over JobPhase for every slice with a queue, with the added edge unsupervised -> TeardownScope); detach launch handshake (linear, two pipes are the state; the acknowledge call moves from cmd/aira into runner); per-connection handler (linear, with a per-verb kind table OneShot | LongPoll | LeaseBearing); client connect-or-start (one function returning Reachable | Unreachable{reason} from one ObserveOwnership call); Rebuild and Reconcile; the pytest extraction cache (marker file plus prune and repair steps); signalTree for process subtrees.
- VALUE types, not machines, in the existing leaf package internal/codes: Verdict {none, pass, fail, unevaluated} with Worst/Exit/Parse; Outcome (class plus stable code; OK, Exit and MCP isError are methods, so core.Response, daemon.ResponseFrame and entry.Result are one type rendered three ways); Known[T] (established | none | unevaluated plus reason) replacing 17 per-facet vocabularies and the nil-pointer, empty-string and separate-bool encodings. ConfineMode becomes a three-value enum in the install record. Requirement status, milestone and message subscription are labels or records.
- DERIVED view - intel (deferred): worktree view (exact | base+overlay(n) | cannot-compute) computed once per request; embedding coverage from rows matching (model, blob sha); GPU capability per request from config plus env; doctor and status as projections; the Go request outcome as one sealed type; index_state null when not observed, never 'missing'.

### Shared state-machine package

- Recommendation: build
- Rationale: Build the smallest thing that makes the owner's rule 'every edge tested' mechanically checkable, and nothing more. That rule cannot be enforced unless each machine's edges exist as data; today five board machines hand-write legal-next tables (two of them twice), 22 transition-error builders and 11 unknown-state arms, and no confine, lease or daemon machine has a table at all, so tests are scenario-only. A declared table plus a generated state-by-event test is the one piece every surviving Go machine (15 of them) shares. Everything else the area readers asked for is deliberately NOT in the package, because it does not generalise: Lease runs under the queue lock with two-phase effects, Attempt needs a mutex and first-cause-wins, the TUI machines are pure value-returning reducers, the domain machines are value types with Restore, and install/status/phase are derivations that must not become machines. So: no mutex, no observer hook, no persistence, no timers, no goroutines, no generic Machine object. Those stay conventions written in docs/architecture/state-machines.md and checked by guard tests. Value types (Verdict, Outcome, Known[T]) go in internal/codes, not here. Python gets a 40-line equivalent inside internal/pylib/aitest (Enum state, declared table, one _to(state, reason)) plus a pytest grid helper; Rust uses plain enums with data. Kill criterion: if internal/sm passes 250 non-test lines or needs a second concept, stop and fall back to convention plus the guard tests alone.
- Size: internal/sm at most 150 non-test lines; smtest at most 120; the repo guard test about 200; Python helper 40 plus a 40-line pytest grid walker. About 4 agent-hours including one pilot conversion (Receipt: three copies of its edge table collapse to one) and the guard wired into `make ci`.
- Enforcement: Five mechanical checks, all run by `make ci`, modelled on the source-scan tests the repo already has (internal/codes/produced_test.go, admit_pin_charge_guard_test.go, small_lane_guard_test.go). (1) One machine, one file: a go/ast scan in internal/sm/guard_test.go lists every sm.New call; each machine name must be unique, declared in exactly one file, and that file must also declare the machine's state type as an unexported type. (2) No outside writers: the same scan fails on any assignment, composite literal or address-of that sets a field of a registered state type outside the owning file, including in test files other than that file's own test (this is what stops 214 admitWaiter literals from being rebuilt); for durable machines an annotation `// sm:column <table>.<column>` on the table makes the scan fail on any INSERT/UPDATE string literal naming that column outside the one store load/save file, and on bare state string literals in SQL elsewhere. (3) Every edge tested: each registered table must be passed to smtest.Exhaustive in its own package's tests (scan), and sm.New itself refuses unreachable states and exits from terminals at init, so an incomplete table fails every test in the package. (4) Never several packages: a `go list -deps` allowlist test (about 30 lines) pins the import layering (sm and codes are leaves; store and core may not import runner; nothing imports cmd), and a literal scan fails if the strings cgroup.kill or a scope rmdir appear outside internal/runner/scope_teardown.go, or if a second exchange/dial implementation appears outside internal/wire. (5) Derivations stay single: a scan forbids outcome predicates such as `exit_code <> 0` / `ExitCode != 0` and status-set literals (the closed/workable sets) outside their owning file. The Python tier gets the same three rules by a pytest that imports each machine module, walks its table, and greps for attribute writes to `_state` outside the owning module.

```go
package sm // internal/sm, leaf: imports only the standard library

type Edge[S, E comparable] struct{ From S; On E; To S }

// New declares a machine's complete edge set. Panics at init on a duplicate (From, On),
// on an edge out of a terminal state, or on a state unreachable from initial.
// Records name and declaring file (runtime.Caller) for the repo guard test.
func New[S, E comparable](name string, initial S, terminal []S, edges ...Edge[S, E]) *Table[S, E]

func (t *Table[S, E]) Next(from S, on E) (S, error) // *IllegalError when (from, on) is undeclared
func (t *Table[S, E]) Legal(from S) []E
func (t *Table[S, E]) States() []S
func (t *Table[S, E]) Events() []E
func (t *Table[S, E]) Terminal(s S) bool

// Callers wrap this with their own stable code (E_MSG_TRANSITION_INVALID, E_TRANSITION_INVALID, ...).
type IllegalError struct{ Machine, From, On string; Legal []string }

package smtest // internal/sm/smtest

// Exhaustive walks States x Events. For a declared edge, apply must return To with a nil error;
// for an undeclared pair, apply must return an error and leave the state unchanged.
func Exhaustive[S, E comparable](t *testing.T, tbl *sm.Table[S, E], apply func(from S, on E) (S, error))

// The convention a machine file follows (not package code):
//   type attemptPhase uint8                       // unexported state type, declared in the owning file
//   var attemptTable = sm.New("runner.Attempt", phasePreflight, terminals, edges...)
//   func (a *Attempt) fire(ev attemptEvent, ev Evidence) (changed bool, err error) // the only writer of a.phase
```

### Work packages

#### WP-00: Land the state-machine study as a historic document, plus a one-page target tree

- Does: Commit the 12-area inventory and this plan as a dated, frozen study under docs/decisions/, and a short living page docs/architecture/state-machines.md holding the principles, the target tree and the rule 'one machine, one file, no outside writers, every edge tested'. No code. This agent's step was read-only; the orchestrator lands it.
- Deletes: Nothing.
- Closes: none
- Depends on: none. Review class: trivial. Size: 0.5 agent-hours.
- Owner decision: None.

#### WP-01: Stop AIRA-installed policy killing agent sessions; state the kill model once

- Does: Remove the systemd-oomd kill policy on the user slice and user services and the two threshold overrides (keep SwapUsedLimit and the delegation drop-in); add the missing installer path that removes an obsolete managed /etc file; delete the whale interlock; set oom-steer's default to off so code matches its comment until WP-08 decides its deletion; report three independent /etc facets instead of one boolean. Write the three-layer kill model (scope cap, watchdog, kernel) on the architecture page.
- Deletes: About 35 asset lines, the four-way status predicate, about 95 interlock lines plus tests and 41 whale references.
- Closes: `watchdog-killers/oomd-kills-agent-sessions`, `install-release/etc-policy-not-portable-status-lumped`, `watchdog-killers/watchdog-kill-path-coupling`
- Depends on: none. Review class: normal. Size: 3-4 agent-hours plus one `sudo aira install` and an oomd restart.
- Owner decision: Confirm removing the oomd backstop entirely versus keeping it on aira.slice only. Owner must run the sudo install. One-file stopgap available today: ManagedOOMPreference=avoid on app-tmux.slice.

#### WP-02: `confine --wait` returns the job's own result; setup failure is never reported as exit 127

- Does: Make `--wait` exit with the waited job's status when established and 3 when unevaluated, cancelled or never-ran (keeps timeout and not-found codes; inverts the pinned test). Read the setup handshake to EOF with no timer so a slow setup child cannot surface as the job's own exit 127 with terminated-by=normal; a setup failure is reported as ran=no.
- Deletes: The HandshakeTimeout field and timer; one of three exit conventions.
- Closes: `honesty-errors/wait-exit-zero-on-failed-job`, `runner-confine/handshake-timeout-fake-127`
- Depends on: none. Review class: normal. Size: 1.5 agent-hours.
- Owner decision: None (reverses a pinned test deliberately; record it in the commit).

#### WP-03: Represent the half-applied slice and WSL RAM resize as a state; never let it block the daemon upgrade

- Does: Add one LimitState derivation per slice limit from desired value, unit text, systemd effective value with DropInPaths, the cgroup file and MemTotal: applied, pending-reload, pending-relogin, resize-in-progress (declared != live, or soft limit at or above hard limit), overridden-by(path), exceeds-machine, unevaluated. `aira install --status` and `confine --list` print it with the remedy; the daemon reports the soft limit as inert when it is at or above the hard limit and keeps admitting against the live hard limit. Move the daemon publish/restart ahead of slice verification and make a limit mismatch a reported, non-fatal state.
- Deletes: The fatal exact-equality check in front of the daemon steps; the wrong 'pending re-login' reading produced by comparing limits inside the delegation check.
- Closes: `install-release/live-limit-verify-blocks-daemon-upgrade`, `admission-core/slice-high-above-max`, `watchdog-killers/slice-effective-config-drift`, `operational-evidence/live-slice-misconfigured`
- Depends on: none. Review class: normal. Size: 2-3 agent-hours.
- Owner decision: Finish or state the intended end values of the pending resize (hard limit, soft limit, WSL RAM), and decide whether MemoryHigh and MemorySwapMax leave the slice template (that makes soft-above-hard impossible).

#### WP-04: Make the merge and release rules mechanical

- Does: Branch protection on master requiring the CI checks with no direct pushes; release workflow refuses a tag whose commit has no green run; the local gate forces the real-cgroup and real-pytest tiers on, prints a skip count, and exits 3 when a required tier was skipped; lint returns the linter's exit code or is deleted. One short process file states the change classes and the path list that defines the correctness-critical (two-loop) class.
- Deletes: About 250 lines of process prose that restate the rules; the 'skipped means passed' behaviour in three places.
- Closes: `process-overhead/loop-bypassed-since-nov-29`, `process-overhead/red-master-13-days-releases-on-red`, `test-quality/real-tests-silent-skip`, `deps-portability/gates-skip-real-cgroup`, `runner-aitest/python-tier-not-gated`, `test-quality/lint-fail-reported-as-skip`, `deps-portability/lint-target-never-lints`, `test-quality/ci-unenforced-and-partial`, `install-release/release-ungated-unsigned-incomplete`
- Depends on: none. Review class: normal. Size: 3-5 agent-hours.
- Owner decision: Which process is the real one: add a 'swarm' row with its gates, or make it the default and keep the spec loop only for the correctness-critical class. Owner must enable branch protection (repository admin action).

#### WP-05: Peer-written text never enters another agent's context or leaves the machine by default

- Does: Make the Stop-hook nudge a fixed, content-free count; delete the board `t` key and its remote-model call; route stored command lines through the one existing tested redactor; hook installers off by default.
- Deletes: 60-120 lines of nudge formatting, about 290 non-test and 385 test lines of humanize code (the humanize loader machine goes with it), one duplicate preview function.
- Closes: `security/board-hook-injects-peer-text`, `mcp-skill-msg/board-hook-injection`, `security/board-humanize-remote-llm-egress`, `tui-top-board/board-translate-remote-llm`, `security/argv-preview-unredacted`
- Depends on: none. Review class: normal. Size: 3-4 agent-hours.
- Owner decision: Confirm deleting the plain-English rewrite rather than making it opt-in.

#### WP-06: Bind re-declare to the original holder; decide kill-on-disconnect from the stored lease

- Does: Return a token in the grant and require it on re-declare; give every lease an explicit kind fixed at creation (job, worker, sub-reservation); decide the worker kill on peer EOF from the stored kind and parent, never from fields in the client's frame (verified in this session: internal/daemon/server.go:1337 uses charge.ParentScopeID from the frame); audit every re-anchor with the peer pid. Prerequisite for generalising lease-close kills in WP-15.
- Deletes: Four ways of inferring 'this is a worker' (handler identity, parent id presence, scope-name prefix, frame shape).
- Closes: `security/ardr-redeclare-takeover`
- Depends on: none. Review class: two-loop. Size: 2-3 agent-hours.
- Owner decision: None.

#### WP-07: Admission model of record, a machine-read rollback trigger, and the replay

- Does: Write one page stating the rule that actually runs (used = max(live anon + ramp, factor x sum of caps)), its static worst case at the current slice size, and one trigger the daemon evaluates itself (slice memory.events.local oom_kill non-zero: drop the factor to 1.0 and log). Mark the superseded specs. Run a read-only replay of confine_runs that splits queue wait by cause (RAM, CPU, head, ceiling cut) and tests the single-factor rule, and trace where the 7 GiB worker bookings come from.
- Deletes: The human-read rollback trigger and its watch script; contradicted spec text.
- Closes: `admission-core/model-contradicts-specs`, `process-overhead/process-ends-at-merge-aira-324`, `simplify-challenge/admission-worst-case-ledger`
- Depends on: none. Review class: normal. Size: 3 agent-hours.
- Owner decision: Accept the overbooking model and name who owns the factor; meanwhile set pin-charge to observe now, as the open ticket note recommends.

#### WP-08: Deletion sweep: remove machines and families nobody uses, before formalising anything

- Does: Delete, after one caller grep per sibling repository: `aira git` and internal/gitremote; the telemetry family (test-report, quota, spend, usage mod, insights); findings, requirements, traceability, import; `aira tui` with watch and the execute launcher; the legacy admit relay and `worker-admit` verb; `confine-reserve`; oom-steer; dead `aira run` residue; legacy migration code; the legacy runtime lock; non-Linux stubs and one-off mutation scripts. Add one per-verb invocation counter and the release rule 'unused for 60 days is deleted or gets a written reason'.
- Deletes: About 14,700 non-test and 10,600 test lines and about 35 MCP tool schemas; roughly a dozen inventoried machines (ExecuteLauncher, finding disposition, requirement status, FlakyState, legacy relay, oom-steer, dashboard palette) disappear with their hosts.
- Closes: `coordination-worktree/git-verb-ignores-scope-dir`, `simplify-challenge/gitremote-unreferenced`, `security/daemon-git-exec-in-client-named-roots`, `simplify-challenge/telemetry-zero-use`, `simplify-challenge/findings-requirements-unused-and-broken`, `capability-product/unused-feature-families`, `domain/finding-key-overwrites`, `honesty-errors/gojson-package-failure-lost`, `honesty-errors/junit-complete-on-undeclared`, `tui-top-board/tui-dashboard-vestigial`, `tui-top-board/top-hidden-palette-reachable`, `simplify-challenge/human-tuis`, `runner-aitest/legacy-admit-relay`, `runner-aitest/confine-reserve-orphan-verb`, `runner-aitest/dead-code-cluster`, `watchdog-killers/oomsteer-never-exercised`, `performance/slice-path-reresolved-4hz`, `store/legacy-migration-code`, `deps-portability/dead-nonlinux-stubs`, `test-quality/mutation-scripts-one-off`, `simplify-challenge/no-use-or-delete-rule`
- Depends on: WP-01. Review class: normal. Size: 12-16 agent-hours, plus 2 for the counter.
- Owner decision: One yes/no per family. oom-steer deletion reverses a recorded dependency (the cap-headroom spec makes steering a precondition for headroom above 1) and overbooking is the one thing that could make it matter: decide it together with WP-07. The MCP cut waits for a one-week call count across all harnesses.

#### WP-09: Collapse lease booking to one number and one factor

- Does: After the replay: each lease carries only its cap; the ledger rule is the single-factor formula from the model page; workers are booked like jobs at a measured figure; a client pin can no longer lower a cap below recorded history; restart becomes an identity because the re-declare frame already carries the cap. Reduce the fairness freeze to one timestamp with a bounded head yield, count a lane lease until it exits, and settle CPU admission from the replay (delete the slot ledger or keep it as one more field). Drop admitRegistryMu.
- Deletes: The booking machine: pin_charge.go (180 lines), the RAM half of auto_resize.go (about 150), confine_resize.go with its verb and MCP tool (192), the charge field with five writers, three env settings, two wire fields, the `accounted` flag: about 600 non-test and over 1,500 test lines. Possibly about 300 more with CPU slots.
- Closes: `admission-core/booking-stack-collapse`, `admission-core/worker-bookings-exempt`, `admission-core/restart-brownout`, `capability-product/reservation-waste`, `operational-evidence/queue-wait-dominant`, `admission-core/head-no-terminal-bound`, `admission-core/lane-cap-is-a-rate`, `admission-core/cpu-slots-unmeasured`, `operational-evidence/cpu-slots-conservative`, `admission-core/stale-design-comments`, `spec-docs-sprawl/lane-default-spec-vs-code`, `daemon-lifecycle/admit-registry-mutex-vestigial`
- Depends on: WP-07. Review class: two-loop. Size: 6-8 agent-hours.
- Owner decision: The factor value and whether CPU admission is deleted or kept. Explicit partial deferral: this addresses the worker-booking and head shares of queue wait; the largest tagged share (ceiling cuts from pressure outside the slice, about 1,250 of 2,751 hours as reported by the review) is only made visible here and stays open until the replay explains it.

#### WP-10: One claim record: delete leases and area hints, keep the binding with real end edges

- Does: Introduce WorkClaim (unclaimed, claimed, ended) as the only record of who works on a ticket: `claim` records owner session, worktree and branch; `worktree register` becomes an alias; the claim ends on release, ticket closed, or the audit proving the checkout gone. `aira ready` shows claimed_by and no longer offers in-progress items. Random project and worktree ids written once into the git dir so a reused directory name inherits nothing.
- Deletes: About 700 of lease.go's 850 lines, area.go (573), heartbeat/steal/touch/lease verbs with five MCP tools, token files, the lease reaper, boot-id clock handling, nine liveness predicate copies, the assignee field, draft status, worktrees.active: about 1,400 non-test and 1,000 test lines.
- Closes: `domain/claims-do-not-hold-or-gate`, `capability-product/ready-ignores-leases`, `coordination-worktree/lease-is-15min-announcement`, `simplify-challenge/leases-never-contended`, `coordination-worktree/area-hints-overbuilt`, `coordination-worktree/binding-inherited-by-reused-worktree-name`, `domain/dead-fields-and-states`, `domain/identity-is-a-path-hash`, `coordination-worktree/coordination-state-never-pruned`, `operational-evidence/unused-coordination-features`
- Depends on: WP-08. Review class: two-loop. Size: 1 session (6-8 agent-hours).
- Owner decision: Confirm 'keep one claim record' rather than deleting claims altogether (the review's reviewers split three ways).

#### WP-11: One ticket store: entry-v1 files; delete the intent, journal, counter and index machinery

- Does: Make the entry-v1 file writer (flock, read, validate, temp, rename; IDs from the per-prefix high-water file) the only ticket write and allocation protocol; WorkItemStatus gets an optional per-class transition table so aira's own graph is one configured class; readiness becomes one pure function over files plus the claim; migrate the schema-1 ticket files and checkouts. state.db keeps only what has no file home (rants, claims, board, confine history), each table declared authoritative or disposable. Interim if the decision is delayed (2-3 agent-hours): vacuum, registry compaction, per-project rebuild lock and a single ref scan.
- Deletes: The outbox saga and intent-retire, journal.jsonl and its flush/replay, owner.json and claim/demote logic, id and event counters, the tickets/requirements projections and W_STALE_INDEX, Rebuild's ref scan, the project registration lifecycle, the schema-mode switch and guard tables: roughly 7,000-9,000 non-test and about 12,000 test lines; eight inventoried store machines.
- Closes: `store/rebuild-git-storm`, `performance/check-rebuild-git-fanout`, `store/ticket-index-unused`, `store/journal-low-value`, `store/split-counter-authority`, `store/write-protocol-refuses`, `store/no-gc-unbounded-growth`, `store/sqlite-only-authoritative`, `domain/two-work-item-models`, `domain/derived-index-write-only`, `domain/id-counter-seeds-at-one`, `domain/event-log-says-nothing`, `capability-product/two-ticket-stores`, `simplify-challenge/two-ticket-stores`, `core-entry-app/two-ticket-systems-same-verbs`, `arch-layering/three-engines-same-verbs`, `operational-evidence/own-check-fails`, `capability-product/check-false-fail-masked`, `performance/registry-append-only-reparsed`, `daemon-lifecycle/registry-discovery-unbounded-rescan`
- Depends on: WP-08, WP-10. Review class: two-loop. Size: 2-3 sessions.
- Owner decision: The largest decision in the plan: entry-v1 as the only store reverses the recorded 'SQLite is the coordination authority' decision. internal/entry/write.go (the proposed sole write path) was not read in full by the review and must be reviewed before betting on it. If the owner keeps schema 1, this package instead makes two machines explicit (CreateIntent, Project) and keeps the interim fixes.

#### WP-12: The tiny pattern package and its guard tests

- Does: Add internal/sm (declared edge table, Next, Legal, IllegalError), internal/sm/smtest (exhaustive state-by-event walker) and the repo guard test (one file per machine, no outside writers of state fields or state columns, every table exercised), plus the import allowlist test. Pilot on Receipt, whose edge table exists three times. Add the 40-line Python equivalent and grid helper for aitest. Done after the deletions so no doomed machine is converted.
- Deletes: Hand-written legal-next tables and transition-error builders as each machine converts (300-400 lines across the board files alone).
- Closes: `test-quality/deadline-discipline-not-enforced`
- Depends on: WP-08. Review class: normal. Size: 4 agent-hours.
- Owner decision: Approve building it under the 150-line cap with the stated kill criterion (fall back to convention plus guards if it grows).

#### WP-13: One leaf wire package and three value types

- Does: Create internal/wire holding the wire types, the single Exchange implementation (long-wait is a parameter), ObserveOwnership, and the Compat verdict computed once per handshake from protocol and build id stamped on every reply and in LockInfo, with one reaction table and per-verb-family minimum versions so an unrelated bump stops refusing queued admissions. Add codes.Verdict, codes.Outcome and codes.Known[T]; build responses only through constructors; unknown verdict strings are refused.
- Deletes: Six exchange copies, the duplicate protocol constant and pin test, withOldDaemonManagementHint and per-field re-ask fallbacks, core.exitCode/verdictExit, CheckReport.Unevaluated, hand-built Response literals, the 'ok' verdict spelling.
- Closes: `arch-layering/upward-imports-and-shadow-protocol`, `daemon-lifecycle/global-proto-exact-match-kills-queued-and-suites`, `daemon-lifecycle/build-skew-invisible-without-proto-bump`, `daemon-lifecycle/stale-version-and-ardr-docs`, `tui-top-board/top-version-skew-invisible`, `install-release/version-has-no-tag-or-protocol`, `honesty-errors/unknown-code-exits-1`, `core-entry-app/codes-convention-broken`, `cli-face/output-contract-four-shapes`
- Depends on: WP-08. Review class: two-loop. Size: 8-10 agent-hours.
- Owner decision: Whether a FAIL verdict counts as an error for MCP callers (recorded once in the Outcome type).

#### WP-14: One home for how a job ended; delete the copies and the settle timer

- Does: Introduce runner.JobOutcome (ran, exit as Known, cause enum, never-ran code) computed once, and make the confine_runs row (primary key scope id, nullable unknowns) its single durable home, written exactly once per attempt for every terminal kind including launch failures and queue cancels, delivered at-least-once on the lease release message. Render trailer (with exit=), ran=no line, summary, wait result, stats and both exit statuses from it. `--wait` and `--status` resolve through one function over (lease state, run row) and the wait client reconnects across a daemon restart. record.json becomes write-once launch metadata.
- Deletes: recentScopeRuns, the cancelled-scope tombstone map, the 250 ms settle timer and finalize-unknown path, five resolution-order copies, the detached record's mutable phases and terminalize calls, oom_killed and timed_out columns, neverRanExitCode, three independent 'failed' predicates, the pidfd-polling end-waiter.
- Closes: `honesty-errors/wait-settle-races-run-report`, `honesty-errors/wait-result-conflates-measures`, `honesty-errors/confine-runs-ledger-collapses-unknowns`, `honesty-errors/wait-name-reuse-returns-old-result`, `daemon-lifecycle/confine-wait-not-restart-safe`, `cli-face/never-ran-exit-code`, `runner-confine/trailer-verbose-no-exit`, `honesty-errors/trailer-and-comment-weight`, `performance/runs-prune-offset-scan`
- Depends on: WP-02, WP-13. Review class: two-loop. Size: 6-8 agent-hours.
- Owner decision: Accept that a detached job's status needs the daemon (the client waits and reconnects while it is down) instead of a second on-disk state machine. Fallback if daemon-independent status is required: keep exactly one terminal write to record.json, rendered from the same JobOutcome.

#### WP-15: The Lease machine, one teardown routine, and kill-on-close for every scope

- Does: Move the lease into one file with unexported state and the only transition methods (enqueue, establish, grant, reject, reanchor, push, cancel, begin-close, release), effects split into under-lock and after-unlock, and one holder routine for admit, worker-admit and re-declare. Add the Closing state: a scope-bearing lease whose holder is lost while the daemon is not draining is torn down and stays booked until the scope is confirmed gone; the daemon writes the run row with cause supervisor-lost. Put the only cgroup.kill and scope rmdir in runner.TeardownScope with a cause; the reaper becomes a stateless pass over JobPhase with the missing 'unsupervised' edge; the daemon is the sole remover of worker scopes and returns peak and OOM on the release acknowledgement. Admission order, gate, head protection and lane become pure per-pass functions. Tests move to a request-path scenario harness with table rows.
- Deletes: Seven hand-assigned state write sites and 36 direct state comparisons across 13 files, three copies of the hold-and-release handler, seven kill sites with seven result types, the stale-lease sweep and its 120-line comment, the accepted orphan gap and the 'never kill -9 the supervisor' rule in four instruction texts, a large share of 16.8k white-box admission test lines.
- Closes: `runner-confine/supervisor-death-orphans-job`, `watchdog-killers/orphan-populated-scope`, `runner-confine/lease-released-before-scope-empty`, `watchdog-killers/stale-lease-unexplained`, `capability-product/unserved-contention`, `daemon-lifecycle/shutdown-evaluator-grants-during-drain`, `test-quality/daemon-tests-whitebox`, `runner-aitest/learned-overhead-resting-sample`, `arch-layering/god-objects`
- Depends on: WP-06, WP-09, WP-12, WP-14. Review class: two-loop. Size: 10-12 agent-hours (2 sessions with the harness migration).
- Owner decision: The grace before tearing down an orphaned scope (short, since a live daemon never sees a transient socket break), and confirmation that killing a job whose supervisor died is the intended behaviour.

#### WP-16: The Attempt machine: one launch lifecycle over two backends, one stop path

- Does: Replace the 1,085-line function and its shim copy with one Attempt machine (named phases, one mutex-guarded fire method fed by the signal, deadline, wait and lease-watch goroutines) over a Backend value with declared capabilities. Signals are handled from process start, so 'signalled while queued' is an ordinary edge. One stop routine for every cause (signal, wall and CPU deadline, fail-fast, operator kill delivered over the lease connection, launch abort): first cause wins, optional grace, then subtree kill, then wait-empty. The child gets real file descriptors and a bounded drain step. LeaseClient merges the pre-grant reconnect loop and the keeper and reports Lost on the trailer. Scope integrity shrinks to three anomaly events. Wait lines are printed on change only.
- Deletes: About 300 duplicated shim lines, five interrupted polls, 19 positional parameters, the Job/retry loop if --retry-on-oom goes, confineLockedWriter, the scope-integrity classifier (about 150 lines), the dead timeout admission branch, 17 admission-state string literals, the 'no graceful shutdown' rule in the instruction texts.
- Closes: `runner-confine/no-signal-handling-before-admission`, `runner-confine/no-grace-real-mode`, `runner-confine/stderr-pipe-blocks-wait`, `runner-confine/kill-verb-unattributed`, `runner-confine/scope-integrity-mostly-unverified`, `honesty-errors/scope-integrity-facet-mostly-unverified`, `operational-evidence/containment-rarely-attested`, `runner-confine/wait-line-volume`, `runner-confine/detach-split-streams`, `runner-confine/run-residue-and-history-comments`
- Depends on: WP-12, WP-13, WP-14, WP-15. Review class: two-loop. Size: 12-16 agent-hours (2 sessions).
- Owner decision: Delete --retry-on-oom (callers re-run on the advisory line; the daemon already learns from the OOM), which removes the Job machine; and the default grace before a subtree kill in real mode.

#### WP-17: The daemon lifecycle machine, crash-only, with one immutable Config

- Does: One lifecycle machine owning the stop signal and the recovery deadline; handlers derive their context from it and ask Phase(); a handler panic logs the stack and exits; draining stops the evaluator first, then cancels handlers by connection kind. One Config value built once from the install record and environment (one mode type, one parser, one table of knobs with one bad-value rule, shim overrides applied in the same place), reported verbatim with configured, effective and reason by one status read that `install --status` and `aira top` use. Only the daemon ever takes the instance lock; the client start mutex is a separate file; a client-spawned daemon gets an explicit, filtered environment.
- Deletes: The silent recover, ErrDrainTimeout/retainInstance/exitOnDrainTimeout, ten hand-copied loop context pairs, five mode types and five parsers, 29 shimMode branches (one strategy chosen once), the dead pin-charge observe state, the *ForTest setters, lock-taking probes.
- Closes: `daemon-lifecycle/recover-swallows-panic-wedges-admission`, `daemon-lifecycle/shutdown-neither-cancels-nor-waits`, `daemon-lifecycle/lock-probe-steals-startup-lock`, `daemon-lifecycle/test-seams-in-production-struct`, `store/single-conn-wedge`, `capability-product/no-health-verdict`, `runner-aitest/env-parsing-triplicated`
- Depends on: WP-09, WP-14, WP-15. Review class: two-loop. Size: 6-8 agent-hours.
- Owner decision: Confirm crash-only (exit on handler panic) now that restarts are harmless; and whether the client's ad-hoc daemon spawn is deleted where a managed unit exists.

#### WP-18: Watchdog: explicit episode, victims by cgroup, thresholds from machine size

- Does: Make the pressure episode a named state type with one Sample transition; choose victims by cgroup (uncapped, outside the protected set) ranked by subtree RSS instead of descent from a process named claude; derive thresholds from MemTotal at start so the WSL RAM change does not silently change their meaning; route a confine supervisor found in a victim subtree to TeardownScope with cause=watchdog; share one signal-grace-kill procedure with the fail-fast sweep and the shim backend, with exit observed on the held pidfd so 'still alive after SIGKILL' can be said. Run widened attribution in observe first. Management actions log the peer pid and a self/foreign flag; one security-model page says these are accident guards, not boundaries.
- Deletes: claudeDescendants (about 35 lines), three copies of signal-grace-kill, the per-project audit write in front of the signal.
- Closes: `watchdog-killers/watchdog-attribution-claude-only`, `watchdog-killers/watchdog-thresholds-absolute`, `deps-portability/watchdog-absolute-thresholds`, `watchdog-killers/watchdog-outcome-always-unresolved`, `watchdog-killers/watchdog-subtree-hits-supervisors`, `watchdog-killers/self-steal-habit`, `security/ownership-controls-are-advisory`, `tui-top-board/top-mutation-policy-inconsistent`
- Depends on: WP-01, WP-15, WP-17. Review class: normal. Size: 5-6 agent-hours plus an observe period.
- Owner decision: When to move the widened watchdog from observe to enforce (after reading the would-signal lines).

#### WP-19: Install as one reconciler over one desired-configuration record

- Does: Make `aira install` Observe, Plan, Place (its own binary by rename, managed files, the record), Load, switch the daemon only when its reported build or effective Config differs from desired, apply limits, verify, extras; `--status` is the Observe step with a verdict and exit code. One ArtifactState classifier and one atomic publish for every managed file; one settings table drives flags, sudo forwarding, rendering, status and removal; the mode is a three-value enum in the record; activation is decided from 'live differs from desired', never from 'I changed the file this run'.
- Deletes: Makefile unit recipes (lines 198-257), regex read-back of rendered units, 16 forwarding branches (about 330 lines), whale.slice handling, five atomic-write helpers and four absent/ok/modified implementations, the /proc exe byte compare: target about 2,500 lines from 6,637.
- Closes: `install-release/make-install-skew-window-and-swallowed-failure`, `install-release/install-is-two-installers`, `install-release/no-uninstall`, `install-release/reexec-flag-forwarding-by-hand`, `install-release/install-size-and-minimum`
- Depends on: WP-03, WP-13, WP-17. Review class: normal. Size: 1-2 sessions.
- Owner decision: None beyond WP-03's template decision.

#### WP-20: Board: eight declared machines become three plus the shared wait pair

- Does: Message stops storing 'expired' and gains restore invariants and one save function; Receipt declares its edge table once; AgentCursor owns committed, nudged and delivered in one row with the poll policy keyed by an explicit PollMode and one daemon verb that returns items above the nudged position and advances it in the same transaction; the store's write path fires the notifier; board wait, confine-wait and the client loops use the generic long-poll pair; one session-identity resolver shared with the confine owner chain; redaction is logical plus a routine truncating checkpoint.
- Deletes: IdempotencyGateSM (173 lines), SubscriptionSM (157) and BoardLogSM (140) as machines, the hook watermark file, lock, paging and five write sites, the cursor state column, MaterializeExpiry, nine notify call sites, WaitExchangeSM shadow fields, 31 nil-receiver guards.
- Closes: `mcp-skill-msg/board-overbuilt`, `mcp-skill-msg/hook-lost-wakeup`, `mcp-skill-msg/hook-scan-unbounded`, `mcp-skill-msg/board-guide-recipe-refused`, `mcp-skill-msg/board-addressing`, `security/board-redact-not-physical`
- Depends on: WP-05, WP-12, WP-13. Review class: normal. Size: 6-8 agent-hours.
- Owner decision: Whether the board stays at all (the review reports zero messages in four months); if it is cut, this package is a deletion instead.

#### WP-21: aitest: four explicit Python machines, stall detection, unevaluated as a first-class result

- Does: Split the 973-line supervisor into SuiteRun, Worker, TestRecord and BrokerSession, each one file with an enum state and a declared table; one wire module and one generated vocabulary shared with Go; one structured launch coordinate; the worker emits 'started <nodeid>' so a per-test stall limit exists; -x/--maxfail become stop edges; unevaluated-only suites get their own exit code and junit marker; broker responses are selector events; a dead broker raises 'all leases lost'. Add prune and repair to the extraction cache and stop embedding test files.
- Deletes: The untyped 20-key worker dict, six parallel per-test containers, the chunk id namespace, the Python scope rmdir path and retry set, the broker one-miss latch, duplicated env parsing.
- Closes: `runner-aitest/no-hang-detection`, `runner-aitest/maxfail-ignored`, `runner-aitest/unevaluated-reported-as-failure`, `runner-aitest/synchronous-admission-stalls-dispatch`, `runner-aitest/embed-tests-and-extraction-gc`, `deps-portability/pylib-extract-never-pruned`
- Depends on: WP-08, WP-12, WP-15. Review class: normal. Size: 1-1.5 sessions.
- Owner decision: Whether aitest moves to its own pip package (that deletes the extraction cache entirely).

#### WP-22: Terminal UIs: one loader, one screen enum per app, one action flow

- Does: Replace five hand-written async loaders with one keyed Loader, two modal-stack implementations with one Screen enum per app from which pages and focus are rendered, and three collect-confirm-run flows with one Action (every dispatch carries a request id and yields a receipt line; selection pinned by job id). Job and claim words come from the shared phase function. Add `aira top --once` so agents get the same picture without a terminal; run() returns one typed exit reason.
- Deletes: HasData/Stale/ErrorCode triples, eleven copies of the modal guard, the tick-counted kill arm, AgeNote string compares, three derivations of job-live wording, the split runtime flags.
- Closes: `tui-top-board/runtime-god-struct-and-thin-face`, `tui-top-board/top-selection-by-row-index`, `tui-top-board/no-non-tty-surface`, `tui-top-board/top-poll-cost-and-tmux-fork`
- Depends on: WP-08, WP-12, WP-14. Review class: normal. Size: 6-8 agent-hours.
- Owner decision: None once `aira tui` is deleted in WP-08.

#### WP-23: Close the loop: as-built page, instruction texts, guards on for every machine

- Does: Update docs/architecture/state-machines.md to the built tree; rewrite the CLAUDE.md layout and rules from the real package list; remove the retired safety rules from the skill and MCP instructions; confirm every surviving machine is registered with the guard test and has an exhaustive table test.
- Deletes: Stale Phase-1 contract text and history comments tied to deleted machines.
- Closes: `spec-docs-sprawl/no-current-architecture-doc`, `arch-layering/spec-and-claude-md-stale`, `spec-docs-sprawl/claude-md-stale-contract`, `process-overhead/stale-phase-rules-claude-md`
- Depends on: WP-16, WP-17, WP-18, WP-19, WP-20, WP-21, WP-22. Review class: trivial. Size: 3 agent-hours.
- Owner decision: None.

#### WP-24: Deferred: intel index and writer machines

- Does: After the v2 worktree lands: published index as Absent or Published{generation}, one RepoWriter per database with an OS lock and single-flight, auto-sync and embed as request kinds, one subprocess helper, one process-wide GPU permit pool, Go request outcome as one sealed type, service installed through the managed-artifact path. Deferred because another agent is rewriting this area and it was excluded from the review; intel code was not opened for this plan.
- Deletes: meta.status building/error and the complete flag, the in-memory brief cache, Go AutoStart and the second binary lookup, three of four plugin runners.
- Closes: `install-release/install-runs-unconfined-intel-sync`, `deps-portability/rust-second-toolchain-ungated`
- Depends on: WP-19. Review class: two-loop. Size: 2 sessions, to be re-estimated against v2.
- Owner decision: Timing relative to the v2 rewrite.

#### WP-25: Deferred follow-on (not state-machine work): one verb descriptor table

- Does: Generate CLI parsing, help and MCP schema from one descriptor per verb and split `aira confine` into a launch-only verb plus one management noun. Listed so the review's largest non-machine group has an owner; it should follow the deletions because they remove a large share of the verbs.
- Deletes: An estimated 1,200-1,500 lines of main.go, four option grammars, 18 stub handlers, five reconciliation tables.
- Closes: `arch-layering/verb-routing-in-five-places`, `arch-layering/core-do-not-the-core`, `cli-face/confine-ten-modes-one-verb`, `cli-face/four-option-grammars`, `cli-face/help-omits-flag-descriptions`
- Depends on: WP-08, WP-13. Review class: normal. Size: about 2 sessions.
- Owner decision: Whether to invest in the MCP face or cut it to about six tools (needs the one-week call count).

### Open questions

- Scope of this step: the workflow assigned this agent a read-only design step, so nothing was committed. The loaded state-machines skill and the owner's request both ask for the study to be landed in the repo; that is WP-00 and is left to the orchestrator.
- What was verified versus carried: three facts were checked by opening code on master at 00cab685 (the re-declare handler decides the worker kill from the client frame's ParentScopeID at internal/daemon/server.go:1337; `confine --wait` returns 0 unless outcome-unknown at cmd/aira/confine_wait.go:150-153; msg_wait_sm.go hand-writes its legal-next table). Everything else, including all line counts, usage figures and queue-wait hours, is reported from the 12-area inventory and the review, not re-measured. Nothing was built or run.
- Ticket store (WP-11): does the owner accept entry-v1 files as the only ticket store? This decides whether eight store machines are deleted or two (CreateIntent, Project) are made explicit. The proposed sole write path, internal/entry/write.go, has not been read in full by anyone in this exercise.
- Admission (WP-07, WP-09): the single-factor rule is unproven until the replay runs; the origin of the 7 GiB worker bookings is untraced; and the largest tagged cause of queue wait (ceiling cuts from pressure outside the slice) is not explained, so queue-wait-dominant is only partly closed by the collapse.
- oom-steer: deleting it and overbooking the slice pull in opposite directions. If the owner keeps overbooking, should steering survive as a stateless per-pass write, or is the daemon-evaluated rollback trigger (factor back to 1.0 on the first slice-level OOM) enough?
- Detached job status without the daemon (WP-14): the plan makes the daemon's run row the single home for a job's result and reduces record.json to launch metadata. Is a daemon-independent status for detached jobs a requirement? If yes, one terminal write to the record is kept.
- Jobs launched with no daemon reachable still run ungoverned unless --require-admission is given. They have no lease, so the daemon cannot clean up after a dead supervisor or record their result. Should ungoverned launch remain the default?
- --retry-on-oom (WP-16): delete it and let callers re-run, which removes the Job machine, or keep a 30-line loop over attempt outcomes?
- Slice resize (WP-03): what are the intended end values (hard limit, soft limit, WSL RAM), and should the soft limit and swap limit leave the slice template? Who wrote the two existing drop-ins is still inferred, because ~/.config was not readable under the rules.
- Board: with zero messages reported in four months, does the board stay (WP-20 shrinks it to three machines) or is it cut in the sweep?
- Claims: keep one claim record (WP-10) or delete claims entirely, as two reviewers proposed? The plan keeps one because `aira ready` needs a cross-checkout answer once ticket status is per branch.
- Crash-only daemon (WP-17): confirm that exiting on a handler panic is acceptable once restart is an identity for bookings and waits reconnect; and whether the client's ad-hoc daemon spawn is removed where a managed unit exists.
- Pattern package size discipline: the recommendation is to build about 150 lines plus a test walker and guards. If the owner prefers no new package at all, the fallback is the same conventions with only the guard tests, at the cost of hand-written edge tables and no generated exhaustive test.
- Intel: the target shape (WP-24) is derived from the inventory's reading of master, not from the v2 worktree, and may already be superseded there.

## Design B: hierarchy first

### Principles

- One fact, one owner, one home. Every fact (capacity is reserved, how far a launch got, how a job ended, a ticket's status, who is working on what, what the slice limit should be) has exactly one machine that may change it and one persisted home, or the stated rule 'memory only, rebuilt by event X'. Everything else is a pure function of that home, recomputed when read and never stored.
- A machine never spans processes. A lifecycle that crosses a process boundary is two machines joined by one wire contract defined once in a leaf package, and the two ends own different facts. For a confined job: the supervisor's Job owns launch progress and the outcome value; the daemon's Lease owns the reservation and the durable end record. Neither keeps a copy of the other's fact.
- Strict containment. A parent drives a child only through the child's API; a child reports upward by return value or by posting an event; siblings never write each other's state; a child's life is inside its parent's and it is reset when the parent leaves the state that contains it.
- Delete before formalising. A machine whose only job is to bring two copies of one fact back into agreement is removed by removing the copy (outbox and journal flags, stale-lease sweep, settle timer, cancel tombstones, recent-runs map, detach-record phases, hook watermark file, index freshness). Only what survives deletion gets a state type.
- Three kinds of thing, kept apart. A machine has stored state and edges it refuses. A derived view is a pure total function from observations to a closed enum, with an exhaustive table test, never stored (scope status, slice limits, readiness, compatibility, artifact state). A value is immutable data (verdict, outcome, known-or-unevaluated, configuration, modes). Values and views are not dressed up as machines.
- One machine, one file, one package. Unexported state, a declared transition table, transition methods only in that file, readers use query methods. A linear single-goroutine procedure may keep its state as code position if it is one function in one file with one typed terminal result (the lease connection driver, the worker child loop, the install step list).
- Events from several goroutines enter a machine through one serialised method. For stop and terminal edges the first cause wins and later ones are only logged; a coincident stop or peer-EOF beats a grant. Effects that must run after the owner's lock is released (kick, notify, kill) are returned by the transition, not remembered by call sites.
- Every machine declares its crash rule: 'ephemeral, rebuilt by X' or 'durable in Y, resumed by Recover'. No in-progress marker may outlive its writer unless a named parent finalises it. The daemon's Lease finalises a dead supervisor's job; an OS lock or socket closing is the death notice.
- Unknown is a value. 'Not established' and 'not observed' are distinct from every real state at every boundary and in every column (NULL, not 0). A terminal outcome is computed once and every surface renders from it; no surface recomputes failed or clean.
- An in-between configuration is a state, not an error. Desired (one record) against live (kernel, systemd) is classified by one function into applied, pending with the remaining step named, or unevaluated. A half-applied slice-limit or machine-RAM resize degrades status, never blocks the daemon or its upgrade, and admission always computes from the live kernel values.
- Primitives, not judgement. Machines report states and refuse illegal edges; they do not hide policy. Off/observe/enforce modes are constants resolved once at start into configured, effective and reason, and are readable from the running daemon.
- Correctness-critical machines (Lease, Job teardown, LeaseClient, ID allocation, WorkClaim) change only under the two-loop review, and each carries a full state-by-event grid test plus a kill-at-each-edge test for anything it persists.

### Target machines

#### DaemonLifecycle

- Owning file: `internal/daemon/lifecycle.go (new; extracted from Serve in internal/daemon/server.go)`
- Purpose: One daemon process for one state directory, from start to exit. Sole owner of 'the daemon is recovering / serving / stopping' and of the instance lock.
- States: Configuring (build immutable Config, modes and Origin); Owning (instance lock + databases); Recovering (listening; grants frozen while holders re-establish); Serving; Draining (handler contexts cancelled, evaluator stopped first); Stopped
- Parent: root (systemd unit, or a client's EnsureDaemon). Children: Conn, AdmissionQueue, ScopeRegistry, Watchdog, SliceCeiling, SessionTiers, stateless background passes (scope reaper, flusher) under one start/cancel supervisor
- Single home of the state: Memory. External projection written only here: flock on <state>/aira/daemon.lock, LockInfo{pid, boot id, build id, protocol}, the socket inode.
- How others interact with it: Phase(), Entered(phase) channel, Context() cancelled on Draining, Config(). Outsiders use the pure read Ownership.Observe(paths), which never takes the lock.
- Crash rule: Ephemeral. The kernel drops the lock; the next start enters Recovering with an empty queue. A handler panic logs the stack and exits the process (no recover); systemd restart plus re-establish is the recovery. No drain-timeout state.
- Absorbs: daemon-process/1 Daemon process lifecycle; daemon-process/10 Restart-recovery freeze; daemon-process/11 Shutdown drain; daemon-process/2 State-directory ownership (the lock-holding half); outcome-crosscut/Daemon launch provenance (Origin computed once)

#### Conn

- Owning file: `internal/daemon/conn.go (new; from serveConnection)`
- Purpose: One accepted connection: handshake, pick the handler kind, own deadlines and the single peer-EOF watcher.
- States: Sniffing; Handshaking; Refused; Dispatched(OneShot | LongPoll | LeaseBearing); Closed
- Parent: DaemonLifecycle. Children: one-shot handler (no state), LongPollExchange, lease connection driver (one linear function that calls the Lease API)
- Single home of the state: Memory.
- How others interact with it: None outward. The kind is declared per verb in the dispatch table; handler contexts derive from DaemonLifecycle so Draining can cancel them.
- Crash rule: Ephemeral. The client sees EOF: a one-shot gets outcome-unknown, a lease holder reconnects.
- Absorbs: daemon-process/6 Per-connection handler; the three hand-copied peer-cancel watchers and the dual-meaning wrote flag

#### LongPollExchange

- Owning file: `internal/daemon/longpoll.go (new; from internal/daemon/msg_wait_sm.go)`
- Purpose: One blocking request on the daemon (board wait, watch, confine-wait): admit against a cap, scan, wait, answer or drain.
- States: Admitting; Scanning; Waiting; Draining (daemon stopping); Replying; Closed
- Parent: Conn. Children: none
- Single home of the state: Memory.
- How others interact with it: Pure Step(event) returning the next action (scan, wait, reply); a small loop performs it. Parameterised by a scan function and timeout mode. No shadow fields.
- Crash rule: Ephemeral. Draining answers eof; the client reconnects with its cursor or selector.
- Absorbs: message-board/WaitExchangeSM; daemon-process/14 Watch long-poll exchange; job-client/End-of-job observation (the daemon waiter loop); admission-lease/Job terminal outcome as resolved by confine --wait (the five resolution sites)

#### AdmissionQueue

- Owning file: `internal/daemon/admit_queue.go (new; evaluator and gate from internal/daemon/admit.go). Order, head protection, lane and fit are pure functions in sibling files with no state.`
- Purpose: The one slice queue: each pass decides whether anything may be granted, and to which leases.
- States: Gate, computed once at the top of each pass with fixed precedence: Closing; Tripped (fail-fast); Unreadable (slice memory unreadable, reason reported); Recovering; ExclusiveHeld; ExclusiveDraining; Open
- Parent: DaemonLifecycle. Children: Lease
- Single home of the state: Memory: the lease set, the fail-fast latch, at most one head-protection timestamp. Ledger totals are sums over leases computed in the pass.
- How others interact with it: Enqueue / Establish (return a Lease), Kick(), Trip(), Forget() on Draining, Snapshot() for the list wire (gate reason, per-lease ScopeStatus). Reads capacity only through read-only readings (CapacityReading, VRAM reading, CPU ceiling) and SessionTiers.
- Crash rule: Ephemeral. Rebuilt by Establish during Recovering. The latch, push marks and queue positions are lost by design.
- Absorbs: admission-lease/Queue admission gate; admission-lease/Queue order inputs; admission-lease/Head protection; admission-lease/Small-job lane; killers/Fail-fast latch and sweep; the evaluator goroutine and the vestigial registry mutex

#### Lease

- Owning file: `internal/daemon/lease.go (new; the admitWaiter state and all its writers)`
- Purpose: One reservation for one job, worker or sub-reservation. The system-wide owner of 'capacity is held' and the only writer of a job's durable end record.
- States: Queued; Granted; Closing (holder lost while the scope is still populated; capacity still held); Ended: Reported(outcome); Ended: Rejected(reason: saturated | failfast | too-large ...); Ended: Cancelled; Ended: HolderLost
- Parent: AdmissionQueue. Children: none; creating and tearing down a worker's scope are effects of Grant and of the end transition, calling ScopeTeardown
- Single home of the state: Memory while live. On entering Ended, exactly one row keyed by scope id in the job ledger (confine.db, today's confine_runs), written by one store function called only from this file. Exit, OOM and peak are nullable.
- How others interact with it: Enqueue, Establish, Grant (queue only), Reject(reason), Reanchor(peer), SetBooking(cause, value) with 1 MiB <= booked <= cap, Push(), RequestStop(cause) which sends stop{cause} to the holder, HolderEnded(outcome), HolderLost(). Queries IsQueued, HoldsCapacity, Kind. One end hook wakes waiters and kicks the queue. Kind (job | worker | sub-reservation) is fixed at creation and is the only input to kill-on-loss. The three connection handlers become one linear driver in internal/daemon/lease_conn.go.
- Crash rule: Daemon restart: leases vanish and holders re-Establish inside the freeze; an establish is accepted only from the peer whose pid is the one embedded in the scope id (worker: the parent lease's holder). Holder death: EOF without an outcome frame moves to Closing, waits the re-declare grace, kills the scope, writes Ended HolderLost. Both dead: the reaper pass finds a populated scope with no lease and a dead supervisor and does the same.
- Absorbs: admission-lease/Admission lease lifecycle; admission-lease/Lease booking; admission-lease/Lease holder (anchor); admission-lease/Worker claim and worker scope; admission-lease/CPU slot booking; admission-lease/VRAM ramp marks; daemon-process/7 Server side of a lease-bearing connection; killers/Lease close triggers scope kill; killers/Stale granted-lease reclaim; killers/Kill request (cancel and stop edges); recentScopeRuns and cancelledScopes

#### ScopeRegistry

- Owning file: `internal/daemon/scope_registry.go (new; the seven maps on Server)`
- Purpose: The daemon's handle on each project worktree's store, and the exclusion while a project is ejected.
- States: per worktree: Building; Ready; Failed(retry policy); per project: Active(uses); Ejecting
- Parent: DaemonLifecycle. Children: none
- Single home of the state: Memory; rebuilt lazily.
- How others interact with it: Ensure(scope), Use(project) with release, BeginEject / EndEject. The ready barrier is closed by a defer registered at publication. Shrinks further when the single ticket store lands.
- Crash rule: Ephemeral; first request rebuilds.
- Absorbs: daemon-process/13 Project scope cache entry and eject exclusion; coveredWorktrees, discoveryFailed, discoverySkipLogged

#### Watchdog

- Owning file: `internal/daemon/watchdog_episode.go (new; from internal/daemon/watchdog.go)`
- Purpose: The host memory-pressure episode for uncapped work: when the watchdog may act and when it has recovered.
- States: Idle; Arming(n); Critical(cooldown); Hold; flag: Latched
- Parent: DaemonLifecycle (gated by its effective mode). Children: ProcessTeardown (one per victim)
- Single home of the state: Memory. Audit rows are output only.
- How others interact with it: Sample(available, ok) returns an action; side effects stay outside. One shared MemAvailable sampler feeds this and SliceCeiling. Thresholds derive from MemTotal at start. A confine supervisor found in a victim subtree is routed to Lease.RequestStop(cause=watchdog), never signalled.
- Crash rule: Ephemeral. A new daemon starts Idle and needs a fresh debounce.
- Absorbs: killers/Watchdog pressure episode; the whale interlock (deleted)

#### ProcessTeardown

- Owning file: `internal/runner/proc_teardown_linux.go (new)`
- Purpose: End one process subtree that is not in a confine scope: signal, grace, kill, confirm. Used by the watchdog and by the ci-shim backend.
- States: Selected; Skipped (revalidation failed); Termed; Exited; Killed; Survived; Unresolved (no pidfd support)
- Parent: Watchdog, or Job (shim backend). Children: none
- Single home of the state: Kernel (pidfd held for the duration).
- How others interact with it: Run(target, cause, grace) returns one result type; pidfd with start-time revalidation on every step.
- Crash rule: Caller death mid-escalation leaves the victim at its last signal; nothing is resumed and the audit says so.
- Absorbs: killers/Watchdog per-target signal escalation; the shim process-group SIGTERM/grace/SIGKILL in three places; the fail-fast SIGUSR1 sweep's signalling

#### SliceCeiling

- Owning file: `internal/daemon/sliceceiling.go`
- Purpose: The pressure throttle on how much of the slice may be booked.
- States: Unevaluated(reason); Unthrottled; Throttled(basis: machine-reserve | system-pressure); each optionally Held(since)
- Parent: DaemonLifecycle (gated by its effective mode). Children: none
- Single home of the state: Memory.
- How others interact with it: Publishes one typed value; the evaluator reads one CapacityReading per pass that carries raw maximum, terminal ceiling, effective maximum and the state of the soft limit together.
- Crash rule: Ephemeral; warms up for one sample window, during which admission uses the raw live maximum.
- Absorbs: admission-lease/Slice RAM ceiling (the controller half)

#### SessionTiers

- Owning file: `internal/daemon/session_tiers.go`
- Purpose: Per-session admission tier. Kept as it is: the cleanest machine in the admission area.
- States: table: Unevaluated; Loaded; per owner: medium; high; low
- Parent: DaemonLifecycle. Children: none
- Single home of the state: confine.db table confine_session_tiers.
- How others interact with it: Get(owner), Set(owner, tier); read by the pure order function.
- Crash rule: Durable; reloaded at start. A failed load leaves Unevaluated until restart.
- Absorbs: admission-lease/Session tier table

#### Job

- Owning file: `internal/runner/job.go (new; replaces confineAttemptWithDeps in internal/runner/confine_linux.go and the copy in internal/runner/confine_shim_linux.go)`
- Purpose: One aira confine invocation with one scope id: decides what the supervisor may do next and produces the single Outcome value.
- States: Preflight; Queued; Admitted; Placing (setup handshake read to EOF); Running; Stopping; Draining (streams, bounded); TornDown; Reported; terminal Outcome: Completed{exit, cause} | NeverRan{code} | LaunchFailed{code} | Unknown{reason}; sub-state StopRequest: None -> Requested{cause} -> KillSent -> Confirmed | Unconfirmed | NoOp
- Parent: root of the supervisor process (DetachLauncher gates the start of a detached job). Children: LeaseClient, ScopeTeardown, DeadlineSource, StdinPlane, scope monitor (observer only), Backend interface (cgroup | process-group shim) with declared capabilities
- Single home of the state: Memory. The durable record is the Lease's end row, delivered as the ended{outcome} frame. A detached job's launch descriptor file is immutable data.
- How others interact with it: Run(ctx, request) returns Outcome. All events (admit reply, setup ok/failed, child exit, signal, deadline, stop{cause} from the daemon, lease lost) enter through one mutex-guarded Apply. Trailer, ran=no line, summary, wait result, list row and exit status are functions of Outcome in internal/runner/job_outcome.go.
- Crash rule: Supervisor death by any signal: nothing is recovered in-process; the daemon's Lease.HolderLost kills the scope and records Unknown(supervisor-lost). Death before the release byte: the setup child reads EOF and exits, the reaper removes the empty scope.
- Absorbs: job-client/Attempt launch lifecycle; job-client/ci-shim lifecycle; job-client/Job and OOM-retry loop (retry deleted); job-client/Setup handshake and release gate; job-client/Stop request and kill execution; job-client/Stream capture (output half); job-client/Detached job record (its phases); outcome-crosscut/Confined-job outcome

#### LeaseClient

- Owning file: `internal/runner/lease_client_linux.go (from internal/runner/lease_keeper_linux.go plus the reconnect loop in internal/runner/admission_linux.go)`
- Purpose: The client end of one lease connection from first dial to close; the mirror of Lease across the socket, also used once per worker inside the aitest broker.
- States: Requesting(queued | reconnecting); Held; Reconnecting; Redeclaring; Lost(reason: gave-up | exclusive-lost | refused); Closed; mode fixed at construction: Redeclare | HoldOnly | Exclusive
- Parent: Job (or the worker-admit broker). Children: none
- Single home of the state: Memory; the socket is the reservation.
- How others interact with it: Request(ctx) returns one closed value Granted{reserve, booked, cpu} | Ungoverned{why} | Refused{code}; State(); OnChange callback (Lost reaches the trailer and, for workers, the Python Worker); OnStop(cause) posts to the parent; Close(outcome) writes the ended frame.
- Crash rule: Daemon restart: reconnect and re-declare (or re-queue if not yet granted). Process death: the socket closes, which is the daemon's HolderLost event.
- Absorbs: job-client/Lease keeper; job-client/Admission outcome as seen by the client; daemon-process/8 Client lease keeper; daemon-process/9 Client pre-grant admission reconnect loop; aitest/M12 Lease keeper reconnect machine; aitest/M8 Worker lease (Go half)

#### ScopeTeardown

- Owning file: `internal/runner/scope_teardown_linux.go (new)`
- Purpose: End one cgroup scope: optional grace, kill the subtree, confirm empty, remove. The only code that writes cgroup.kill or removes a scope directory.
- States: Observed; Empty; Populated; TermSent (optional grace); KillWritten; ConfirmedEmpty; Unconfirmed; Removed; RemoveFailed
- Parent: Job while the supervisor lives; Lease (Closing) or the reaper pass when it does not. Children: none
- Single home of the state: The cgroup directory itself.
- How others interact with it: Run(scope, cause, grace, confirmTimeout) returns one result type rendered by every surface. Causes: signal, deadline:wall|cpu, operator:<owner>, failfast, watchdog, lease-closed, reaper, launch-abort.
- Crash rule: Stateless and idempotent: a second caller re-observes and continues. Two actors are tolerated because the kill write is idempotent and a vanished directory is success.
- Absorbs: killers/Confine scope teardown (seven sites); the straggler kill inside teardown attestation; KillAndRemoveWorkerScope; the Python worker-scope rmdir path

#### DeadlineSource

- Owning file: `internal/runner/deadline_linux.go`
- Purpose: Wall and CPU bounds of one job. Kept as is; it only posts an event.
- States: Armed; Fired(wall | cpu); Halted
- Parent: Job. Children: none
- Single home of the state: Memory.
- How others interact with it: Posts DeadlineFired to Job.Apply; the trailer facet stays a pure function, now fed from StopRequest and the only writer on both backends.
- Crash rule: Ephemeral; lost with the supervisor.
- Absorbs: job-client/Deadline source (the source half)

#### StdinPlane

- Owning file: `internal/runner/run_input_server_linux.go`
- Purpose: The optional stdin socket of a detached job.
- States: Prepared; Free; Claimed; Closed
- Parent: Job (opened on entering Running, closed on the terminal edge). Children: none
- Single home of the state: Memory plus the socket file.
- How others interact with it: Open(), Close(); clients learn readiness by connecting, not from a record field.
- Crash rule: The socket file outlives a killed supervisor; a connect is refused, which is the honest answer.
- Absorbs: job-client/Stream capture and stdin conduit (stdin half)

#### DetachLauncher

- Owning file: `internal/runner/confine_detach_linux.go`
- Purpose: The launching process of a detached job: spawn the supervisor, learn it is ready, print the handle, acknowledge.
- States: Spawned; Ready; Failed; Acked; Abandoned
- Parent: root of the launcher process. Children: none
- Single home of the state: Two pipes; the immutable launch descriptor file.
- How others interact with it: Launch(request) returns the handle; the acknowledge call moves out of cmd/aira into this function.
- Crash rule: Launcher death before the ack: the supervisor cancels before admission (fail closed).
- Absorbs: job-client/Detach launch handshake

#### EnsureDaemon

- Owning file: `internal/wire/ensure.go (new leaf package; from cmd/aira/dispatcher.go)`
- Purpose: One client's effort to reach a daemon that may not be running, without starting two.
- States: Probe; Reachable; Starting (own); WaitingForOther; Unreachable(reason fixed at the transition that caused it)
- Parent: a verb dispatch, or Job with policy 'never start, never time out'. Children: Exchange (one function with a sealed result: Answered | NotSent | OutcomeUnknown)
- Single home of the state: Memory. Uses its own start mutex file, never the daemon's instance lock.
- How others interact with it: Ensure(ctx, policy) returns a connection or Unreachable; the spawned daemon gets an explicit filtered environment.
- Crash rule: Ephemeral; a client killed mid-start is recovered by the next client.
- Absorbs: daemon-process/3 Client ensure-daemon; daemon-process/4 Client one-shot exchange (seven copies); install/M8 Daemon authority (through Ownership.Observe)

#### LongPollClient

- Owning file: `internal/wire/longpoll_client.go (from cmd/aira/msg_wait_client_sm.go)`
- Purpose: A reconnecting long-poll: msg wait, confine --wait, the board and overview event stream.
- States: Init; Exchanging; Backoff; Done
- Parent: the verb or AppSession that started it. Children: none
- Single home of the state: Memory; owns its cursor.
- How others interact with it: Pure Step(event) returning the next action; the zero action is stop. Parameterised by request builder, decoder and fatal-code predicate.
- Crash rule: Ephemeral; on daemon restart it backs off and resumes from its cursor.
- Absorbs: message-board/WaitClientSM; tui/WatchConnection; the inline backoff in aira watch; the confine --wait client without reconnect

#### Project

- Owning file: `internal/store/project_sm.go (new)`
- Purpose: A repository's adoption by the machine-wide state.
- States: Staged; Registered; Ejected
- Parent: root of the coordination tree. Children: WorkItem, WorkClaim, Redaction
- Single home of the state: state.db projects.state column with a CHECK; the tombstone becomes a state of the same row.
- How others interact with it: Adopt(), Eject(); init and eject in the app and daemon packages call these instead of sequencing the steps themselves. Eject asks WorkClaim for live holders.
- Crash rule: Durable. A Staged row whose creator is gone is rolled back at the next open.
- Absorbs: tickets-claims/Project registration lifecycle; store/6 Project registration lifecycle; store/5 Audit-log ownership and store/4 Counter trust (deleted with the per-repo allocator)

#### WorkItem

- Owning file: `internal/domain/workitem_sm.go (new; one model for both schemas, on the entry-v1 file store)`
- Purpose: A ticket's workflow position, and through it whether dependants are unblocked.
- States: per class, from its configured table; the schema-1 class is: held; planned; in-progress; in-review; done; retired; superseded
- Parent: Project. Children: WorkClaim (live only while the item is open)
- Single home of the state: The status key in the ticket file's front matter (git, per checkout). No SQL copy.
- How others interact with it: Restore(file), Transition(event) with events start, submit, accept, reopen, hold(by, reason), unhold(by), retire, supersede, import-force; exported IsClosed, IsWorkable, IsOpen are the only definitions of those sets.
- Crash rule: Durable by atomic temp-file rename under the path lock taken before the read; no pending intent exists to recover.
- Absorbs: tickets-claims/TicketStatus; tickets-claims/Hold / milestone gate (held becomes a status); tickets-claims/Entry-v1 store (status half); the four re-declared closed/workable predicates; draft status (deleted)

#### WorkClaim

- Owning file: `internal/domain/claim_sm.go (new); persisted by one function in internal/store/claim.go`
- Purpose: The only record of 'someone is working on ticket X, in this worktree'.
- States: Unclaimed; Claimed(owner, worktree, since)
- Parent: WorkItem. Children: none
- Single home of the state: One record per (project, ticket). Recommended home: a file under the git common directory, written under the allocator's lock, so every worktree sees it and state.db loss does not lose it.
- How others interact with it: Claim, Release, Takeover (legal only when the holder's worktree no longer exists), TicketClosed. Resolve(git worktree list) is the single liveness reader. Shown as claimed_by in readiness.
- Crash rule: Durable single-file write. A claim whose worktree is gone reads as abandoned and is removed by the next writer.
- Absorbs: tickets-claims/Ticket lease incl. token file; tickets-claims/Worktree binding; tickets-claims/Area hints; the dead assignee field; nine liveness predicate copies, heartbeat, steal, lease reaper, boot-id clock handling

#### Redaction

- Owning file: `internal/store/redaction.go (new; shared by rants and board messages)`
- Purpose: Erase pasted text logically and then physically.
- States: Live; Redacted (purge pending); Purged
- Parent: Project (rants), Message (board). Children: none
- Single home of the state: redacted and purge_pending columns on the owning row.
- How others interact with it: Redact(row); RetryPurges() called at open and by a daemon pass.
- Crash rule: Durable. A crash between commit and checkpoint leaves purge_pending set, and the next open retries.
- Absorbs: store/11 Rant redaction; the board's logical-only redaction

#### Message

- Owning file: `internal/domain/msg_lifecycle_sm.go`
- Purpose: One board message: can it still be receipted, closed or redacted.
- States: open; closed; redacted; terminal edge: deleted by retention; (expired is derived from expires_at, not stored)
- Parent: the board event log (a plain type: Append, Compact, CheckCursor). Children: Receipt, Redaction
- Single home of the state: board_messages row; one save function replaces four SQL write sites.
- How others interact with it: Transition(event) returning effects (event kind to append, redacted body); Restore checks cross-field invariants.
- Crash rule: Durable; one transaction per mutation.
- Absorbs: message-board/MessageSM; message-board/Row retention (as a stated terminal edge); MaterializeExpiry and the Expire event (deleted)

#### Receipt

- Owning file: `internal/domain/msg_receipt_sm.go`
- Purpose: How far one recipient has acknowledged one message.
- States: none; seen; ack; nack; done
- Parent: Message. Children: none
- Single home of the state: board_receipts row; none is the absence of a row.
- How others interact with it: Transition(event, seq); one declared edge table replaces three copies; AttachSeq goes.
- Crash rule: Durable; one transaction.
- Absorbs: message-board/ReceiptSM

#### AgentPosition

- Owning file: `internal/domain/msg_cursor_sm.go`
- Purpose: One agent's place in the board event log: confirmed, announced by the hook, handed out.
- States: derived from committed <= nudged <= delivered: Uninitialized (no row); Clean; Pending
- Parent: the board event log. Children: none
- Single home of the state: board_cursors row with three sequence numbers; no state column.
- How others interact with it: Deliver, Commit, Nudge, Reset, and Poll(mode) which holds the cursor policy keyed by one PollMode value.
- Crash rule: Durable; a crash while Pending redelivers from committed.
- Absorbs: message-board/CursorSM; message-board/Hook nudge watermark and turn guard; message-board/Poll mode (the policy switch in the store)

#### SuiteRun

- Owning file: `internal/pylib/aitest/suite_run.py (new; split out of supervisor.py)`
- Purpose: One pytest --aitest-workers session from collection to exit status.
- States: Collected; Bootstrapped; Running; Stopping(reason: complete | fail-fast | maxfail | admission-terminal | stall | leases-lost); Draining; Reported(verdict: pass | fail | unevaluated-only); sub-state mode: Enforced | LedgerOnly | UnconfinedFallback | Terminal, changed only by degrade(reason)
- Parent: the confined Job's child process. Children: BrokerSession, Worker, TestRecord
- Single home of the state: Memory; nothing is resumable by design.
- How others interact with it: run() returns the verdict, which maps to distinct exit codes. The launcher hands over one structured coordinate instead of eight environment strings.
- Crash rule: Supervisor killed: no report; the broker sees stdin EOF, closes every lease, and the daemon tears the worker scopes down.
- Absorbs: aitest/M1 Suite run lifecycle; aitest/M2 Suite admission mode; aitest/M13 Fail-fast latch

#### Worker

- Owning file: `internal/pylib/aitest/worker_record.py (new)`
- Purpose: One forked pytest worker from admission request to reaping; owns its pipes, pidfd, assignment and one lease handle.
- States: Acquiring (request out; a late grant has an owner); Placing; Idle; Running(assignment, started at); Stalled; Stopping; Retiring; Killed; Finalized
- Parent: SuiteRun. Children: none
- Single home of the state: Memory; the kernel process and pidfd.
- How others interact with it: placed, assign, started, result, stop, exited, lease_lost, finalize. An Assignment is an ordered list of TestRecords, so a chunk is no longer a second kind of queue entry.
- Crash rule: Worker death is the exited edge: the in-flight test is retried once alone and the unstarted tail returns to the queue.
- Absorbs: aitest/M3 Worker record; aitest/M6 Fixture-batch chunk lifecycle; aitest/M7 Worker admission request; aitest/M8 Worker lease (Python handle)

#### TestRecord

- Owning file: `internal/pylib/aitest/test_record.py (new)`
- Purpose: One collected test from collection to its reported outcome.
- States: Collected; Queued; Assigned(attempt); Passed; Failed; Skipped; Error; Unevaluated(reason, always required)
- Parent: SuiteRun (lent to a Worker while assigned). Children: none
- Single home of the state: Memory; junit and the terminal report are renderings of it, with unevaluated first-class.
- How others interact with it: One method per edge; queue, results, attempts and reasons become views of the records.
- Crash rule: Ephemeral.
- Absorbs: aitest/M5 Per-test lifecycle; outcome-crosscut/Test-result outcome (the Python half)

#### BrokerSession

- Owning file: `internal/pylib/aitest/admit.py; Go peer internal/runner/worker_admit_broker_linux.go (a relay holding one LeaseClient per worker)`
- Purpose: The one long-lived broker child and its conversation with the Python supervisor.
- States: New; Starting; Ready; Failed; Closed
- Parent: SuiteRun. Children: LeaseClient instances (in the Go peer)
- Single home of the state: Memory; one generated vocabulary shared by Go and Python, version checked at hello.
- How others interact with it: start, request, release, close; lease-lost and all-leases-lost arrive as events on the supervisor's selector. No silent restart.
- Crash rule: Broker death is one suite-level event (leases-lost): tests are requeued without spending an attempt, or the run stops.
- Absorbs: aitest/M10 Broker session; aitest/M11 Legacy admit relay (deleted)

#### InstallReconcile

- Owning file: `internal/install/reconcile.go (new; from runUserInstall in internal/install/install.go)`
- Purpose: One aira install run: bring the box to the desired configuration and say what is still pending.
- States: an ordered step list, each step observe / compare / act / observe: Observe; Plan; Place (binary by rename, managed files, desired-config record); Load; SwitchDaemon; ApplyLimits; Verify; Extras; end verdict: applied | degraded(pending items) | failed
- Parent: root; selected by one ConfineMode value (systemd-slice | direct-slice | shim). Children: derived views it calls: ArtifactState, SliceLimits, Delegation, system policy facets, DaemonCurrency
- Single home of the state: The desired-configuration record (today's install-mode record, extended with limits, daemon settings and ratio). Units are rendered from it; nothing is parsed back out of unit text.
- How others interact with it: Run(mode, stage), Status() (the same Observe with a verdict and exit code), Remove().
- Crash rule: No step journal. Every step is derived from observation, so a re-run converges; a restart is decided from 'running differs from desired', never from 'I changed the file this run'.
- Absorbs: install/M1 Install/upgrade procedure; install/M2 Install mode and stage; install/M14 Binary placement and the shell-side installer; install/M6 System policy leg (sequencing)

#### AppSession

- Owning file: `cmd/aira/tui_session.go (new)`
- Purpose: The life of one terminal UI process hop (top, board or overview).
- States: Starting; Running; Stopping(reason: quit | hop(target) | signal | error); Stopped
- Parent: root of the UI process. Children: Screen, Loader, LongPollClient, Action
- Single home of the state: Memory.
- How others interact with it: run() returns the typed exit reason; a terminal check before Starting gives a stable usage error.
- Crash rule: Ephemeral.
- Absorbs: tui/App session and mode; the ShuttingDown flag and exit-reason flags read off a dead runtime

#### Loader

- Owning file: `cmd/aira/tui_loader.go (new; generic over payload, keyed)`
- Purpose: One asynchronously loaded view: nothing yet, loading, shown, stale under an error.
- States: NeverLoaded; Loading; Ready; Refreshing (last-good shown); Stale(last-good, code); Failed(code)
- Parent: AppSession or Screen. Children: none
- Single home of the state: Memory.
- How others interact with it: Request, Result(token, payload | code), TimerDue, Invalidate; late replies are rejected in one place.
- Crash rule: Ephemeral.
- Absorbs: tui/PanelFetch; tui/BoardDataFreshness; tui/BoardCardLoaders; tui/TopDetailPane log-tail loader; the last-good half of tui/TopLiveView

#### Action

- Owning file: `cmd/aira/tui_action.go (new)`
- Purpose: One user-initiated daemon verb from a UI: collect, confirm, dispatch exactly once, classify.
- States: Collecting(Picker | Form); Confirming(policy: none | confirm | typed-id | arm-then-confirm); Dispatching(request id); Done(applied | rejected | unknown)
- Parent: Screen. Children: none
- Single home of the state: Memory.
- How others interact with it: One per-verb table gives value source, confirm policy and steal policy; the target is pinned by job id, not row index.
- Crash rule: Ephemeral; transport loss yields Done(unknown).
- Absorbs: tui/PaletteAction; tui/InlineAction; tui/TopKillArm

#### Screen

- Owning file: `cmd/aira/tui_top_screen.go, tui_board_screen.go, tui_overview_screen.go (new; one enum per app, one file each)`
- Purpose: Which overlay owns the keyboard in one app; pages and focus are rendered from it.
- States: top: None | Filter | Picker | Form | Confirm | Result, with Follow | Frozen and pane Closed | Inspector | LogTail; board: Columns | Detail | SearchInput | SearchResults; overview: Table | SearchInput
- Parent: AppSession. Children: Action, Loader
- Single home of the state: Memory.
- How others interact with it: One transition function per app; handlers never show or hide pages themselves.
- Crash rule: Ephemeral.
- Absorbs: tui/Overlay/modal stack; tui/BoardBrowse; tui/TopLiveView (follow/frozen); tui/TopDetailPane (pane enum)

#### IntelRepoWriter (deferred; Rust; from the inventory only, code not opened)

- Owning file: `rust/aira-intel/crates/intel-store (one module; to be confirmed against the v2 rewrite)`
- Purpose: The only writer of one repository's index; publishes a new generation or leaves the previous one readable.
- States: Idle{last outcome}; Running{kind: sync | scip | embed | warm, target, started}; published value: Absent | Published{generation, base commit}
- Parent: IntelServerLifecycle. Children: none
- Single home of the state: An OS file lock on the database for exclusion; the generation and rows in one SQLite transaction. No building or error status is stored.
- How others interact with it: request(reason) with one coalesced pending request; status reports state and last error.
- Crash rule: Process death releases the lock; readers keep the previous generation.
- Absorbs: intel/Base index lifecycle; intel/Repo writer; intel/Auto-sync trigger; intel/Embed job

#### IntelServerLifecycle and IntelScoutRun (deferred; Rust; from the inventory only)

- Owning file: `rust/aira-intel/crates/intel-server (socket module) and rust/aira-intel/crates/intel-scout (scout module)`
- Purpose: Server: one process owns the socket and accepts work. Scout: one grounded question, verified or facts-only.
- States: server: Binding; Serving; Draining; Stopped; scout: Retrieving; Drafting; Verifying; Repairing(n<=2); Verified; FactsOnly(reason enum)
- Parent: server: the managed unit (through InstallReconcile's artifacts); scout: a request. Children: IntelRepoWriter (under the server)
- Single home of the state: Server: a lock file held for the process lifetime. Scout: nothing until a brief is verified.
- How others interact with it: Observers connect; they never test for the socket file. The Go side holds one sealed request outcome and no state.
- Crash rule: Server: the lock releases on death and the next start recovers the socket. Scout: a crash loses only the run.
- Absorbs: intel/Daemon process and socket; intel/Service installation and start (unit half moves to the Go installer); intel/Scout run; intel/Request lifecycle

### Deleted or derived

- job-client/Admission outcome as seen by the client: DERIVED. One closed value (Granted | Ungoverned | Refused) returned by LeaseClient.Request; status, ledger and summary fields are rendered from it. The dead timeout branch and the invented 'rejected' literal are deleted.
- job-client/Job and OOM-retry loop: DELETED as a machine (owner decision). Without supervisor-side retry, one invocation is one scope id is one lease; callers re-run and the daemon has already learned from the OOM.
- job-client/Outcome and termination-cause classification: DERIVED. A pure classifier produces the Outcome value at the Job's terminal edge; neverRanExitCode, the OOMKilled and TimedOut duplicates and the two literal writers elsewhere are deleted.
- job-client/Deadline facet: DERIVED. Stays a pure total function, fed from StopRequest; the shim's direct writes and the ledger's timed_out column are deleted.
- job-client/Scope-integrity verdict: DERIVED and reduced to three anomaly events (escaped, migrated, stragglers-killed). The contained/unverified distinction and handoff-unverified are deleted.
- job-client/Detached job record and its status: DERIVED. The file becomes an immutable launch descriptor (scope id, name, log paths, input socket, supervisor identity). Status is one pure function of (descriptor, supervisor alive, lease, ledger row). Phase, Terminal and the re-read classifier are deleted.
- job-client/End-of-job observation: DERIVED. One resolver over the Lease and the job ledger row, delivered by LongPollExchange; one of the two end-waiters, the settle timer and the kill verb's own phase inference are deleted.
- admission-lease/Lease holder handlers (three copies): one linear driver function calling the Lease API; the local released/discharged/slotReleased flags are deleted.
- admission-lease/Worker scope and aitest/M9 Worker cgroup scope: DERIVED from the kernel. Created and removed only by the daemon as effects of Lease transitions; final peak and OOM return on the release acknowledgement.
- admission-lease/Queue order inputs, Head protection, Small-job lane: DERIVED per pass by pure functions computed once and shared. fastClass provisional/proven, freezeHolderSeq and the lane's own head reference are deleted.
- admission-lease/Lease booking flags: DELETED. The charge==0 sentinel, grantCharge, discountable, autoResized, accounted and the test-fixture ramp class go; with the booking collapse, pin-charge, the RAM half of auto-resize and manual resize go with them.
- admission-lease/VRAM gauge and killers/VRAM sample: DERIVED. One typed reading (NeverSampled | Unavailable | Fresh | Stale) from one function used by admission and display; the post-grant ramp is a pure function of the grant time.
- admission-lease/Job terminal outcome as resolved by confine --wait: DELETED. recentScopeRuns, cancelledScopes and the three-flag event are replaced by the Lease end row.
- admission-lease/Admission configuration switches, daemon-process/12 Daemon modes, killers/Subsystem mode, outcome-crosscut/Daemon subsystem mode x5 and start-up configuration: VALUE. One immutable Config with one SubsystemMode type and one table giving configured, effective and reason, served by one status verb. Five parsers, pin-charge observe and the per-loop empty-string checks are deleted.
- daemon-process/2 State-directory ownership and install/M8 Daemon authority: DERIVED. Ownership.Observe returns one named state (Free, Serving, Starting, UnreachableFromHere, ServiceOwnedStopped, Stale, Unevaluated). Probes never take the lock; the legacy lock is deleted.
- daemon-process/5 and install/M9 Client/daemon version skew: DERIVED. Compat(client, daemon) computed once per handshake from protocol and build id on every reply, with one reaction table. The duplicate protocol constant, its pin test and the per-verb guesses are deleted.
- killers/OOM-steer: DELETED (owner decision, after the admission model is written). If kept it becomes stateless: each pass writes the wanted value from kernel readings, with no applied map.
- killers/Kill request: no machine. A thin procedure: resolve through ScopeStatus, authorise by one rule, then Lease.Reject(cancelled) or Lease.RequestStop(operator), then one audit line with peer pid.
- killers/Orphan-scope reaper: DERIVED. A stateless reconciliation pass over ScopeStatus for every slice with a queue: empty and unowned is removed; populated, unowned and past the grace is torn down.
- killers/Stale granted-lease reclaim: DELETED once lease end follows scope removal; until its cause is known it stays as an invariant check that logs the supervisor's liveness and wait state.
- killers/Scope liveness status and tui/JobRowProjection: DERIVED. One ScopeStatus(observation) enum with an exhaustive table test, returned on the list wire; the CLI, top, board, kill reply and reaper read that value and one wording function.
- killers/Slice memory limits, install/M4 and the static half of admission-lease/Slice RAM ceiling: DERIVED. SliceLimits(desired record, unit text, systemd effective value and drop-in paths, cgroup files, machine RAM) gives per limit Applied | Pending{remaining step named} | Unevaluated, and for the soft limit none | effective | inert (at or above the hard limit). A half-applied resize is Pending, reported by install status and by the daemon, never fatal.
- killers//etc system policy and install/M6 health boolean: DERIVED as three independent facets (delegation, sysctl, oomd tuning), each present / stale / not-live / not-applicable. The user-slice oomd kill policy is deleted.
- install/M3, M11, M12, M13 and message-board/Board hook installation: DERIVED. One ArtifactState(path, desired bytes, marker or hash) enum (absent, current, stale, modified-by-user, foreign, unsafe, unevaluated) and one atomic publish; five write helpers and four status implementations collapse. Hook installers and the usage mod are deleted in the sweep if unused.
- install/M5 Memory delegation and install/M7 Daemon service currency: DERIVED. Delegation from delegation facts only; restart needed is 'what the daemon reports about itself differs from the desired record'.
- install/M10 Build identity: VALUE, kept, extended with protocol and tag.
- outcome-crosscut/Operation verdict, Response envelope, Facet establishment values: VALUES in the codes package. Verdict with one Worst(); Outcome whose ok, exit and MCP error flag are methods; Known[T] replacing 17 per-fact vocabularies, nil pointers and render-time defaults.
- outcome-crosscut/confine --wait result projection: DERIVED from the Outcome; both Build functions' own outcome logic is deleted and the CLI exit is the job's own.
- outcome-crosscut/Confine/install mode: VALUE. One three-value ConfineMode stored in the record; the substring and capability-map inference is deleted and an unreadable record is unevaluated, not silently real.
- outcome-crosscut/Build/CI gate step outcome: no machine. The gate prints ran / skipped(reason) per tier and exits 3 when a required tier was skipped.
- outcome-crosscut/Project schema mode and tickets-claims/Entry-v1 store: DELETED as a mode by unifying on one work-item model; until then one ProjectKind resolved once per invocation.
- tickets-claims/Readiness and Worktree audit recommendation: DERIVED, each in exactly one function returning a closed reason enum (ready | claimed-by | in-progress | held | blocked | closed | fail | unevaluated); the TUI copies are deleted.
- tickets-claims/Worktree registry and store/7 Worktree registration: DERIVED from git worktree list at use; the active flag and per-worktree breadcrumbs are deleted.
- tickets-claims/ID allocation and store/2 ID allocation lifecycle: no machine. One Allocate() under a file lock from the log's own high water, shared by both schemas; 'has a file' is a stat.
- tickets-claims/Outbox intent and store/1 Write intent saga: DELETED. Taking the path lock before the read leaves no persisted intent; E_PATH_INTENT_BUSY and intent-retire go.
- store/3 Event journalling, store/4 Counter trust, store/5 Audit-log ownership, store/8 Derived index freshness, store/9 Rebuild run: DELETED with the single-store decision. If any projection stays it is present/absent only, deleted and rebuilt per worktree.
- store/10 Check report dimension status: VALUE (Verdict per dimension, helpers as the only writers). store/12 Schema version and store/13 File locks: helpers (ordered step list; ranked, context-aware lock), not machines.
- tickets-claims/Finding disposition and Requirement status: DELETED with their families (owner decision); if kept, a requirement status is a label and reconciliation findings are derived at read time.
- message-board/BoardLogSM: plain event-log type (Append allocates and writes together, Compact, CheckCursor). IdempotencyGateSM: one lookup function over a unique key. SubscriptionSM: an optional filter record. Poll mode: one PollMode value. Notifier and wait slots: primitives, with the wake decided in one wrapper. Identity resolution: one function shared with the confine owner chain.
- aitest/M4 Worker child loop: kept as a linear loop with one shared wire module and a started line. aitest/M11 Legacy relay: DELETED. aitest/M14 Extraction cache: kept as a file-marker helper with prune and repair edges, or deleted if aitest becomes its own package.
- tui/ExecuteLauncher and the palette in the dashboard: DELETED with aira tui (owner decision).
- intel/Worktree view, Embedding coverage, GPU capability, Brief-cache validity: DERIVED per request (deferred). The second brief cache, the GPU flag, Go AutoStart and the Makefile-written units are deleted; one GPU permit pool and one subprocess runner replace the copies.

### Shared state-machine package

- Recommendation: build
- Rationale: Build a very small one, and nothing more. After the deletions about 25 Go machines remain across six packages (daemon, runner, domain, store, install, cmd/aira). The eight board machines show what hand-rolling costs: five hand-written legal-next tables, 22 transition-error builders and 31 nil guards in 2,676 lines; the two existing source-guard tests are about 100 hand-copied lines each. The rule the owner asked for (one file, no outside writers, every edge tested) needs a registry and a shared checker anyway, so some package must exist. What goes in it: a declared transition table, a grid test that drives the real machine over every state-by-event cell, and the source checker. What stays out, permanently: mutexes, observers, persistence, timers, goroutines, clocks. Those differ per machine (the Job needs a mutex and first-cause-wins, the Lease returns after-unlock effects, the store needs a compare-and-set UPDATE) and each is 10 to 20 lines in the owning file. Derived views and values (about as many as there are machines) must not use the table at all; they get only the exhaustive-enum test. Python gets a 40-line equivalent inside the aitest package, and the Go/Python vocabulary is generated from one table instead of a regex over source. Exit rule: retrofit Receipt, Message and LongPollClient first; if that does not remove more lines than the package adds, keep only the test helpers and fall back to convention plus lint.
- Size: About 150 non-test lines in internal/sm, about 300 in smtest (grid, shape check, source checker, registry), 40 lines of Python, one generated vocabulary file. 6 to 8 agent-hours including the three retrofits. A size test caps internal/sm at 200 lines and its import list at fmt and sort.
- Enforcement: One test, smtest.Registry, run by make ci, parses the tree with go/parser (no build) and fails when any of these is false. (1) One machine, one file: each //aira:machine directive names a state type and fields that are unexported and declared in that file, and a table variable of type sm.Table in that file. (2) No outside writers: no other non-test file in the package assigns, increments or sets in a struct literal any listed field, or references the state constants; other packages cannot reach unexported names. Test files are held to the same rule through a ratchet count per machine that may only fall, which retires the 214 hand-built waiter literals gradually. (3) Every edge tested: a sibling test file calls smtest.Exhaustive and smtest.Grid on that table. (4) Hierarchy, not overlap: the parent named in each directive exists, the parent graph is a forest, and no two machines declare the same home (file key or table.column). (5) One persistence writer: for a SQL home, the column appears in INSERT or UPDATE text in exactly one named store file; forbidden-predicate patterns (for example a raw exit_code comparison, an age-note string compare, a waiter state compare outside lease.go) are listed per machine and scanned for. (6) Derived views carry //aira:derived and a test calling smtest.Total; their enum constants are returned only from the owning file. (7) The as-built tree at docs/architecture/state-machines.md is generated from the directives and make test-docs fails when it is stale. Alongside it, a 30-line import-allowlist test pins the layering (sm and codes import nothing internal; runner never imports daemon; wire is a leaf). The Python machines get the same shape check from a pytest helper over their declared tables.

```go
// internal/sm: leaf package. Imports fmt and sort only. No sync, time, os, context.
package sm

type Edge[S, E comparable] struct{ From S; On E; To S }

type Table[S, E comparable] struct{ /* unexported */ }

// New panics at init on a duplicate (From, On) or an edge leaving a terminal state.
func New[S, E comparable](name string, initial S, terminal []S, edges ...Edge[S, E]) Table[S, E]

func (t Table[S, E]) Next(from S, on E) (S, error) // *IllegalError when the cell is not declared
func (t Table[S, E]) Legal(from S) []E
func (t Table[S, E]) Terminal(s S) bool
func (t Table[S, E]) States() []S
func (t Table[S, E]) Events() []E

// Error text: E_TRANSITION_INVALID: <machine>: <event> is not legal in <state>; legal: a, b
type IllegalError struct{ Machine string; From, On any; Legal []any }

// internal/sm/smtest: imported from _test.go files only (checked).
package smtest

// Shape of the table: every state reachable, every non-terminal has an exit, no exit from a terminal.
func Exhaustive[S, E comparable](t *testing.T, tab sm.Table[S, E])

// Drives the REAL machine over all |S| x |E| cells. Legal cells must land on the table's To;
// illegal cells must return *sm.IllegalError and leave the machine unchanged.
func Grid[S, E comparable](t *testing.T, tab sm.Table[S, E], at func(S) (apply func(E) (S, error)))

// Every value of a derived view's enum is produced by some input row, and no other file produces it.
func Total[O comparable](t *testing.T, all []O, rows []O)

// Reads the //aira:machine and //aira:derived directives of every package and enforces the rules below.
func Registry(t *testing.T, repoRoot string)

// A machine file starts with one directive, for example:
//aira:machine name=Lease state=leaseState fields=state,booking,anchor table=leaseTable parent=AdmissionQueue home=confine.db:job_ledger crash=ephemeral+establish
```

### Work packages

#### WP-00: Land the study and this plan

- Does: Commit the 12-area inventory as a dated historic document and this plan under docs/plans through a docs-only PR on the light path. No code.
- Deletes: Nothing.
- Closes: none
- Depends on: none. Review class: trivial. Size: 0.5 agent-hours.
- Owner decision: None.

#### WP-01: Remove the oomd policy that kills agent sessions, and the dead interlock

- Does: Delete the user-slice and user-service oomd drop-ins and the two threshold lines from the installer's assets; add the missing installer path that removes an obsolete managed /etc file; report delegation, sysctl and oomd tuning as three separate facets. Delete the whale interlock from the watchdog. Make the oom-steer default match its comment (off).
- Deletes: About 35 asset lines, the four-way health boolean, about 95 interlock lines plus tests and 41 whale references.
- Closes: `watchdog-killers/oomd-kills-agent-sessions`, `install-release/etc-policy-not-portable-status-lumped`, `watchdog-killers/oomsteer-never-exercised`
- Depends on: none. Review class: normal. Size: 3-4 agent-hours, plus one sudo aira install and an oomd restart.
- Owner decision: Run the root install and restart systemd-oomd in a quiet window. Decide whether any oomd backstop is wanted on aira.slice only. One-file stopgap available today: ManagedOOMPreference=avoid on app-tmux.slice.

#### WP-02: confine --wait returns the job's own exit status

- Does: The wait command exits with the waited job's status when established, 3 when not established, cancelled or never ran; timeout and not-found keep their codes. Invert the test that pins exit 0. One sentence in the waiting guide. --status stays a query.
- Deletes: The unconditional return 0 at the end of cmd/aira/confine_wait.go (confirmed by reading).
- Closes: `honesty-errors/wait-exit-zero-on-failed-job`
- Depends on: none. Review class: normal. Size: under 1 agent-hour.
- Owner decision: Confirm pass-through (it reverses a pinned behaviour).

#### WP-03: Slice limits become a reported state; the daemon upgrade stops depending on them

- Does: Add the one SliceLimits function and use it in install, install --status and the daemon's list header. Install records the desired limits first, publishes and restarts the daemon before and independently of limit checks, and ends 'degraded' with the remaining step named when live differs from desired. A soft limit at or above the hard limit reads 'inert'. Admission keeps using live kernel values. The half-applied slice and WSL RAM resize then shows as 'pending: <step>' instead of failing every install.
- Deletes: The exact-equality abort before the daemon steps, and the limit comparison inside the delegation classifier.
- Closes: `install-release/live-limit-verify-blocks-daemon-upgrade`, `admission-core/slice-high-above-max`, `watchdog-killers/slice-effective-config-drift`, `operational-evidence/live-slice-misconfigured`
- Depends on: none. Review class: normal. Size: 2-3 agent-hours.
- Owner decision: State the target MemoryMax, MemoryHigh and machine RAM of the pending resize so they are recorded as desired. Decide whether MemoryHigh stays in the slice template at all (dropping it makes soft-above-hard impossible). Do not revert the drop-ins as foreign before this lands.

#### WP-04: Two supervisor fixes that cannot wait for the rewrite

- Does: Read the setup handshake to EOF with no timer and report a setup failure as ran=no with the unavailable code, never as the job's exit 127. Install the signal handler at process start so a signal while queued cancels cleanly and terminalises a detached record.
- Deletes: The handshake timeout field and timer.
- Closes: `runner-confine/handshake-timeout-fake-127`, `runner-confine/no-signal-handling-before-admission`
- Depends on: none. Review class: two-loop. Size: 2-3 agent-hours including review.
- Owner decision: None.

#### WP-05: Re-declare is bound to the lease's own holder

- Does: A re-anchor is accepted only from the peer pid and start tick stored on the lease (both already stored); an establish after restart only from the pid embedded in the scope id (worker: the parent lease's holder; assumption from parseConfineScopeID, to verify in the build). Kill-on-disconnect is decided from the stored lease kind, never from frame fields. Every re-anchor writes an audit line. Add the one-page security model: same-user controls are accident guards, not boundaries.
- Deletes: The frame-shape kill decision in the re-declare handler.
- Closes: `security/ardr-redeclare-takeover`, `security/ownership-controls-are-advisory`, `security/decorative-hardening-overbuilt`
- Depends on: none. Review class: two-loop. Size: 3-4 agent-hours.
- Owner decision: None. (A real boundary would need separate Unix users; recorded as a decision point only.)

#### WP-06: Peer text and off-box egress

- Does: The Stop-hook nudge becomes a fixed count with no peer text or sender name; hook installers default to off; delete the board key that sends ticket text to a remote model; stored command lines go through the existing redactor; poll and show output carry one 'data from another agent' field.
- Deletes: 60-120 lines of nudge formatting, about 290 non-test and 385 test lines of the remote rewrite, the duplicate preview function.
- Closes: `security/board-hook-injects-peer-text`, `mcp-skill-msg/board-hook-injection`, `security/board-humanize-remote-llm-egress`, `tui-top-board/board-translate-remote-llm`, `security/argv-preview-unredacted`, `security/cross-project-text-to-root-chain`
- Depends on: none. Review class: normal. Size: 3-4 agent-hours.
- Owner decision: Confirm hooks off by default.

#### WP-07: Make the merge and release rules mechanical

- Does: Branch protection on master requiring the CI checks; the release workflow refuses a tag whose commit has no green run; the local gate forces the real-cgroup and real-pytest tiers on, prints ran / skipped per tier and exits 3 when a required tier was skipped; lint returns the linter's exit code or is deleted. One process file with the change-class table and the path list that defines the two-loop class. Everything after this lands through a PR.
- Deletes: About 250 lines of process prose restating the rules.
- Closes: `process-overhead/loop-bypassed-since-nov-29`, `process-overhead/red-master-13-days-releases-on-red`, `test-quality/real-tests-silent-skip`, `deps-portability/gates-skip-real-cgroup`, `runner-aitest/python-tier-not-gated`, `test-quality/ci-unenforced-and-partial`, `test-quality/lint-fail-reported-as-skip`, `deps-portability/lint-target-never-lints`, `install-release/release-ungated-unsigned-incomplete`, `process-overhead/rule-sprawl-and-contradictions`
- Depends on: none. Review class: normal. Size: 3-5 agent-hours.
- Owner decision: Which process is the real one (add a swarm row, or make swarm the default outside the two-loop class), and turn on branch protection (needs the owner's GitHub rights).

#### WP-08: Admission model of record, a machine-read rollback trigger, and the replay

- Does: One page stating the running formula, its worst case at the current slice size and one acceptance; mark the superseded specs. A trigger the daemon evaluates itself (slice OOM-kill count non-zero: fall back and log). A read-only replay of the run history that splits queue wait into RAM, CPU, head and ceiling-cut time, plus a standing weekly wait figure in the stats output. Settle the pin-charge mode now.
- Deletes: The human-read rollback trigger, its watch script and timer.
- Closes: `admission-core/model-contradicts-specs`, `process-overhead/process-ends-at-merge-aira-324`, `simplify-challenge/admission-worst-case-ledger`, `admission-core/stale-design-comments`
- Depends on: none. Review class: two-loop. Size: 3-4 agent-hours (page 1, trigger 1, replay 1-2).
- Owner decision: Accept or reject overbooking as the model and its factor. Pin-charge: back to observe, or delete enforce, today (the trigger has been met for weeks).

#### WP-09: Deletion sweep A: families nobody uses

- Does: Delete, with no design work: aira git and the gitremote package (after one grep per sibling repository); the telemetry family (test-report, quota, spend, usage mod, insights); findings, requirements, traceability, review tier, import; the aira tui dashboard with its palette and launcher; legacy schema migration code; the removed aira run's residue; non-Linux stubs; one-off mutation scripts; whale.slice handling. Add one per-verb use counter and the release rule that an unused verb is deleted after 60 days. Cut the MCP face only after a week of counter data.
- Deletes: About 14,700 non-test and 10,600 test lines and about 35 tool schemas. Machines removed: execute launcher, dashboard palette, finding disposition, requirement status, flaky state, test-report ingest.
- Closes: `coordination-worktree/git-verb-ignores-scope-dir`, `simplify-challenge/gitremote-unreferenced`, `security/daemon-git-exec-in-client-named-roots`, `simplify-challenge/telemetry-zero-use`, `simplify-challenge/findings-requirements-unused-and-broken`, `capability-product/unused-feature-families`, `domain/finding-key-overwrites`, `honesty-errors/gojson-package-failure-lost`, `honesty-errors/junit-complete-on-undeclared`, `tui-top-board/tui-dashboard-vestigial`, `tui-top-board/top-hidden-palette-reachable`, `simplify-challenge/human-tuis`, `test-quality/traceability-unchecked`, `spec-docs-sprawl/requirements-backlog-vestigial`, `store/legacy-migration-code`, `deps-portability/dead-nonlinux-stubs`, `test-quality/mutation-scripts-one-off`, `simplify-challenge/no-use-or-delete-rule`, `security/eject-cross-project-over-mcp`
- Depends on: WP-07. Review class: normal. Size: 12-16 agent-hours.
- Owner decision: Confirm each family. If aira git has a sibling caller, fix its working directory instead (20 lines). MCP: cut to about six tools, or invest.

#### WP-10: Deletion sweep B: aitest's second admission client and dead confine code

- Does: Delete the legacy relay path with the worker-admit verb and its line renderer and parser (port tests to a fake broker); delete confine-reserve after a sibling grep; delete dead knobs and the unread response field; stop embedding test files; add prune and repair to the extraction cache; one batch-cap resolver; delete the unreachable admission-timeout branch and the scope-integrity residue.
- Deletes: About 350 Go and 120 Python lines of relay, about 240 production and 1,700 test lines of confine-reserve, every isinstance branch on the lease handle.
- Closes: `runner-aitest/legacy-admit-relay`, `runner-aitest/confine-reserve-orphan-verb`, `runner-aitest/dead-code-cluster`, `runner-aitest/embed-tests-and-extraction-gc`, `deps-portability/pylib-extract-never-pruned`, `runner-aitest/env-parsing-triplicated`
- Depends on: WP-07. Review class: normal. Size: 5-7 agent-hours.
- Owner decision: Confirm confine-reserve goes (an earlier ticket kept it). Whether aitest moves to its own pip package.

#### WP-11: Small deletions and housekeeping

- Does: Delete oom-steer (or make it stateless) once WP-08 has settled the model; keep one VRAM source; vacuum state.db, compact the registry, prune rows for vanished worktrees; one git call per launch; prune run history on a cadence; reuse the outside-consumer scan.
- Deletes: About 540 code and 1,200 test lines of oom-steer, about 590 lines of the second VRAM source, about 431 MB of free pages.
- Closes: `performance/slice-path-reresolved-4hz`, `watchdog-killers/vram-sysmon-second-source`, `performance/statedb-433mb-free-pages`, `performance/registry-append-only-reparsed`, `daemon-lifecycle/registry-discovery-unbounded-rescan`, `coordination-worktree/coordination-state-never-pruned`, `performance/confine-launch-two-git-forks`, `performance/runs-prune-offset-scan`, `performance/outside-rss-scan-every-2s`
- Depends on: WP-08. Review class: normal. Size: 4-6 agent-hours.
- Owner decision: Delete oom-steer (this reverses a recorded precondition in the cap-headroom spec). Keep or drop the sysmon VRAM path.

#### WP-12: Booking collapse: one number per lease

- Does: First a behaviour-level admission harness driven through the request path, with cases as table rows, covering only what will survive. Then replace cap-plus-mutable-booking with the one rule from WP-08. Restart becomes an identity; workers are booked like jobs at a measured figure.
- Deletes: The charge field and its five writers, the pin-charge file, the RAM half of auto-resize, manual resize with its verb and tool, two wire fields, three settings: about 600 non-test and over 1,500 test lines, and the tests of removed mechanisms instead of porting them.
- Closes: `admission-core/booking-stack-collapse`, `admission-core/worker-bookings-exempt`, `admission-core/restart-brownout`, `capability-product/reservation-waste`, `operational-evidence/queue-wait-dominant`, `operational-evidence/oom-pins-and-cold-start`, `test-quality/daemon-tests-whitebox`
- Depends on: WP-08. Review class: two-loop. Size: 1 session for the harness, then 4-6 agent-hours.
- Owner decision: The factor, from the replay. Note: the replay's tagged reasons put ceiling cuts first (about 45% of wait), so this may close less than half of the queue wait; the rest is head and CPU policy, decided from the same replay (head bound, lane cap, CPU slots kept or deleted).

#### WP-13: The pattern package, the registry check, and the value types

- Does: Build internal/sm and smtest as sketched, the import-allowlist test and the generated machine tree. Retrofit Receipt, Message and the wait client as proof and apply the exit rule. Add Verdict, Outcome and Known[T] to the codes package; one precedence function; unknown verdict strings are refused; the response triple is built only by constructors.
- Deletes: Five legal-next tables, the transition-error builders and nil guards in the retrofitted files; the two exit mappers in core; the separate Unevaluated boolean on the check report; the 'ok' verdict spelling.
- Closes: `honesty-errors/unknown-code-exits-1`, `capability-product/check-false-fail-masked`, `core-entry-app/codes-convention-broken`, `test-quality/history-as-test-structure`
- Depends on: WP-07. Review class: normal. Size: 8-10 agent-hours.
- Owner decision: Whether a FAIL verdict is an error to MCP callers (recorded once in the Outcome type).

#### WP-14: One wire package: one exchange, one compatibility verdict, one long-poll client

- Does: Create the leaf wire package that daemon, runner and cmd all import. One Exchange with one sealed result; build id and a per-verb-family minimum protocol on every reply and in the lock record; one Compat function and one reaction table; the long-poll client moved there and used by confine --wait, which now reconnects across a daemon restart. Do this before any later protocol change so a bump no longer refuses queued jobs.
- Deletes: Six exchange copies, the runner's duplicate protocol constant and its pin test, the per-verb old-daemon hints and per-field re-ask fallbacks, two inline reconnect loops.
- Closes: `arch-layering/upward-imports-and-shadow-protocol`, `daemon-lifecycle/global-proto-exact-match-kills-queued-and-suites`, `daemon-lifecycle/build-skew-invisible-without-proto-bump`, `daemon-lifecycle/stale-version-and-ardr-docs`, `tui-top-board/top-version-skew-invisible`, `install-release/version-has-no-tag-or-protocol`, `daemon-lifecycle/confine-wait-not-restart-safe`
- Depends on: WP-10, WP-13. Review class: two-loop. Size: 8-10 agent-hours.
- Owner decision: None.

#### WP-15: The Lease machine and the queue gate

- Does: Move every write of lease state into one file behind transition methods with typed kind, reject reason, end cause and one SetBooking; readers get query methods; one end hook; one lease connection driver for admit, worker-admit and re-declare with stop and peer-EOF given priority over a grant; one QueueGate value per pass with a reported reason, including the unreadable-slice case; one CapacityReading per pass; drop the second lock level.
- Deletes: The accounted flag, the outcome string as state, lease kind inferred four ways, three hold-and-release copies, the provisional/proven lane classes, the freeze holder copy, the registry mutex with four accessors and the duplicate kick helper.
- Closes: `daemon-lifecycle/admit-registry-mutex-vestigial`, `daemon-lifecycle/shutdown-evaluator-grants-during-drain`, `admission-core/lane-cap-is-a-rate`, `admission-core/head-no-terminal-bound`, `spec-docs-sprawl/lane-default-spec-vs-code`
- Depends on: WP-05, WP-12, WP-13. Review class: two-loop. Size: 8-10 agent-hours.
- Owner decision: None beyond WP-12's replay-driven choices.

#### WP-16: Daemon lifecycle, connection kinds, crash-only

- Does: Serve becomes a short driver over the lifecycle phases; the restart freeze and the drain are its Recovering and Draining states; handler contexts derive from it; a panic logs and exits. Connection kind is declared per verb. The generic server long-poll replaces the watch and board-wait copies. Ownership.Observe replaces the two booleans; probes stop taking the lock; the client start mutex gets its own file. One immutable Config and mode table with an effective-configuration verb; test setters leave the release binary; a client-spawned daemon gets a filtered environment.
- Deletes: The silent recover, the drain-timeout error and its retained-lock path, the legacy lock, five mode types and parsers, ten hand-copied loop context pairs.
- Closes: `daemon-lifecycle/recover-swallows-panic-wedges-admission`, `daemon-lifecycle/shutdown-neither-cancels-nor-waits`, `daemon-lifecycle/lock-probe-steals-startup-lock`, `daemon-lifecycle/test-seams-in-production-struct`, `store/single-conn-wedge`, `arch-layering/god-objects`
- Depends on: WP-12, WP-14, WP-15. Review class: two-loop. Size: 6-8 agent-hours.
- Owner decision: Whether a client may still start a daemon by itself in real mode (deleting that leaves two origins).

#### WP-17: One job outcome value and its projections

- Does: Introduce the Outcome value and one file of pure renderers for trailer (with exit=), ran=no line, summary, wait result, list row and exit status; one typed admission result; a reserved never-ran exit status; facets printed only when they deviate; nullable exit, OOM and peak in the ledger. No lifecycle change yet.
- Deletes: The prefix-based never-ran exit mapper, three independent 'failed' predicates, the OOM and timed-out duplicate columns, about 350 bytes per trailer and most wait lines.
- Closes: `honesty-errors/confine-runs-ledger-collapses-unknowns`, `honesty-errors/wait-result-conflates-measures`, `cli-face/never-ran-exit-code`, `runner-confine/trailer-verbose-no-exit`, `honesty-errors/trailer-and-comment-weight`, `runner-confine/wait-line-volume`, `honesty-errors/scope-integrity-facet-mostly-unverified`, `runner-confine/scope-integrity-mostly-unverified`
- Depends on: WP-02, WP-13. Review class: two-loop. Size: 6-8 agent-hours.
- Owner decision: The reserved never-ran exit number (check the ticket store for the earlier exit-code decision).

#### WP-18: The Job machine: one lifecycle, two backends, one teardown

- Does: Replace the 1,085-line attempt function and its shim copy with one Job machine over a small backend interface with declared capabilities. All events enter one serialised method; the first stop cause wins; one ScopeTeardown routine with optional grace serves signals, deadlines and aborts; the child gets real file descriptors with a bounded drain; the stdin plane opens and closes on Job edges; LeaseClient merges the pre-grant loop and the keeper and reports Lost on the trailer.
- Deletes: About 300 duplicated shim lines, three of four kill sites, the locked relay writer, five interrupted polls, 19 positional parameters, the supervisor-side OOM retry.
- Closes: `runner-confine/no-grace-real-mode`, `runner-confine/stderr-pipe-blocks-wait`, `runner-confine/detach-split-streams`, `runner-confine/run-residue-and-history-comments`
- Depends on: WP-04, WP-14, WP-17. Review class: two-loop. Size: 12-16 agent-hours (2 sessions).
- Owner decision: Delete --retry-on-oom (opt-in today) so one invocation is one scope id. Default grace before the subtree kill in real mode.

#### WP-19: The Job-Lease contract: outcome on release, attributed stop, kill on holder loss

- Does: The lease socket gains two small frames: ended{outcome} from the supervisor and stop{cause} from the daemon. The Lease writes the single ledger row at its end. A scope-bearing lease whose holder vanishes moves to Closing, waits the re-declare grace, tears the scope down and records holder-lost. --kill and fail-fast deliver a cause to the supervisor and fall back to a direct teardown only when it is gone. confine --wait becomes a long-poll over the lease and the row, keyed by scope id. One ScopeStatus function on the list wire; the reaper becomes a stateless pass with the missing unsupervised edge; the daemon is the sole remover of worker scopes and returns peak and OOM on the release acknowledgement. The detached record becomes an immutable descriptor.
- Deletes: The recent-runs map, cancel tombstones, the 250 ms settle timer and its unknown path, five resolution sites, the SIGUSR1 sweep, the 15-minute stale-lease sweep's purpose, the detach record's phases and classifier, the Python scope removal and retry set, the 'never kill -9 the supervisor' and 'no graceful shutdown' rules in four instruction texts.
- Closes: `runner-confine/supervisor-death-orphans-job`, `watchdog-killers/orphan-populated-scope`, `runner-confine/kill-verb-unattributed`, `runner-confine/lease-released-before-scope-empty`, `honesty-errors/wait-settle-races-run-report`, `honesty-errors/wait-name-reuse-returns-old-result`, `watchdog-killers/stale-lease-unexplained`, `watchdog-killers/self-steal-habit`, `capability-product/unserved-contention`, `runner-aitest/learned-overhead-resting-sample`
- Depends on: WP-05, WP-15, WP-16, WP-18. Review class: two-loop. Size: 10-12 agent-hours.
- Owner decision: The single durable home for a job's end: the daemon's ledger row (recommended) or a per-job file written by the supervisor. Whether --detach requires admission (a detached job with no lease has no durable record).

#### WP-20: Watchdog as an explicit episode with honest outcomes

- Does: Named episode states and one Sample function; victims chosen by cgroup (uncapped, outside the protected set) and ranked by subtree RSS; thresholds derived from machine RAM at start, enforce refused when they cannot hold; ProcessTeardown per victim with a closed outcome set including Survived; a confine supervisor in the subtree gets stop{cause=watchdog} through its lease; audit written after the signal; one MemAvailable sampler shared with the slice ceiling, whose state becomes one typed value. Runs in observe first.
- Deletes: The claude-descendant walk (about 35 lines), the per-project audit write in front of the signal, four independent counters as state.
- Closes: `watchdog-killers/watchdog-attribution-claude-only`, `watchdog-killers/watchdog-outcome-always-unresolved`, `watchdog-killers/watchdog-thresholds-absolute`, `deps-portability/watchdog-absolute-thresholds`, `watchdog-killers/watchdog-subtree-hits-supervisors`, `watchdog-killers/watchdog-kill-path-coupling`
- Depends on: WP-01, WP-16, WP-19. Review class: two-loop. Size: 6-8 agent-hours.
- Owner decision: Flip from observe to enforce after reading the would-signal lines.

#### WP-21: Install as one reconciler over one record

- Does: One ordered step list where every step is observe, compare, act, observe, using the same functions as status; the desired-configuration record is the only stored fact and units are rendered from it; one settings table drives parse, render, status, sudo forwarding and removal; the binary is placed by rename as the first acting step and the Makefile only builds; one ArtifactState for every managed file; status ends with a verdict and exit code; a three-value mode in the record.
- Deletes: The Makefile unit recipes, the regex read-back of rendered units, 16 forwarding branches, three hand-copied stage blocks, the per-project sync launched from install: target about 2,500 lines from 6,637.
- Closes: `install-release/make-install-skew-window-and-swallowed-failure`, `install-release/install-is-two-installers`, `install-release/no-uninstall`, `install-release/reexec-flag-forwarding-by-hand`, `install-release/install-size-and-minimum`, `install-release/install-runs-unconfined-intel-sync`, `capability-product/no-health-verdict`
- Depends on: WP-03, WP-09, WP-16. Review class: normal. Size: 1-2 sessions.
- Owner decision: None beyond WP-03 and the hook-installer decision in WP-09.

#### WP-22: One ticket store

- Does: After a full read of the entry write path (a stated gap in the review): entry-v1 files as the only store; one WorkItem model with an optional per-class transition table and held as a status; one Allocate under a file lock from the log's own high water; relations stored on the ticket whose readiness they change, with a cycle check; readiness as a pure function over files; Project gets a state column. Migrate the 404 ticket files and the small schema-1 checkouts.
- Deletes: The outbox and intent-retire, the journal and its flush and replay, the owner marker and counter demotion, the ticket and requirement projections, the stale-index warning, Rebuild's per-ref git scan: roughly 7,000-9,000 non-test and 12,000 test lines.
- Closes: `store/rebuild-git-storm`, `store/ticket-index-unused`, `store/journal-low-value`, `store/split-counter-authority`, `store/write-protocol-refuses`, `store/no-gc-unbounded-growth`, `domain/two-work-item-models`, `domain/id-counter-seeds-at-one`, `domain/derived-index-write-only`, `domain/blocks-cycle-undetected`, `capability-product/two-ticket-stores`, `simplify-challenge/two-ticket-stores`, `core-entry-app/two-ticket-systems-same-verbs`, `arch-layering/three-engines-same-verbs`, `operational-evidence/own-check-fails`, `performance/check-rebuild-git-fanout`
- Depends on: WP-09, WP-13. Review class: two-loop. Size: 2-3 sessions.
- Owner decision: Approve the single store; it reverses 'SQLite is the coordination authority'. The high-severity rebuild finding is deliberately deferred to here: it was verified at about 12 s under a lock in this repository and is unreachable for the largest adopter, and a separate fix would be deleted by this package.

#### WP-23: One claim record

- Does: Collapse lease, token file, worktree binding and area hints into WorkClaim; liveness is 'the worktree still exists'; readiness shows claimed_by and stops offering in-progress work; random project and worktree ids written once into the git directory; configuration read only at the git top level.
- Deletes: About 700 of the lease file's 850 lines, area hints (573), heartbeat, steal, touch and lease verbs with five tools, the lease reaper: about 1,400 non-test and 1,000 test lines.
- Closes: `domain/claims-do-not-hold-or-gate`, `capability-product/ready-ignores-leases`, `coordination-worktree/lease-is-15min-announcement`, `simplify-challenge/leases-never-contended`, `coordination-worktree/binding-inherited-by-reused-worktree-name`, `coordination-worktree/area-hints-overbuilt`, `domain/identity-is-a-path-hash`, `domain/readiness-is-per-checkout`, `coordination-worktree/config-walks-above-repo-root`, `core-entry-app/config-walks-above-git-root`
- Depends on: WP-22. Review class: two-loop. Size: 1 session.
- Owner decision: Collapse (recommended) or delete claims outright. The claim's home: a file under the git common directory (recommended) or a state.db table.

#### WP-24: The board: eight declared machines become three

- Does: Only if the board is kept at its 30-day use checkpoint. Keep Message, Receipt and AgentPosition; the nudged position joins the cursor row and one daemon verb returns and advances it; expired is derived; the event log, idempotency lookup and subscription record become plain types; one PollMode; one wake wrapper; shared physical redaction.
- Deletes: Two SM types and the log as a machine (about 470 lines), the stored expired state, the cursor state column, the watermark file with its lock and five write sites, nine notify call sites.
- Closes: `mcp-skill-msg/board-overbuilt`, `mcp-skill-msg/hook-lost-wakeup`, `mcp-skill-msg/hook-scan-unbounded`, `mcp-skill-msg/board-guide-recipe-refused`, `security/board-redact-not-physical`, `mcp-skill-msg/mcp-poll-blocks-server`
- Depends on: WP-06, WP-13, WP-16. Review class: normal. Size: 6-8 agent-hours.
- Owner decision: Keep the board at all (0 messages in the review sample).

#### WP-25: aitest: four explicit Python machines

- Does: SuiteRun, Worker, TestRecord and BrokerSession as classes with an enum state and one transition method each, on a 40-line table helper; one generated Go/Python vocabulary checked at hello; a started line and a per-test stall limit; -x and maxfail honoured; unevaluated first-class with its own exit code and junit marker; broker responses and lease-lost events on the selector.
- Deletes: The untyped 20-key worker dict, six parallel per-test containers, the chunk id namespace, the regex pin test, seven warn-once latches.
- Closes: `runner-aitest/no-hang-detection`, `runner-aitest/maxfail-ignored`, `runner-aitest/unevaluated-reported-as-failure`, `runner-aitest/synchronous-admission-stalls-dispatch`
- Depends on: WP-10, WP-19. Review class: normal. Size: 8-12 agent-hours.
- Owner decision: The new exit code for 'only unevaluated tests'.

#### WP-26: Terminal UIs on a shared shell

- Does: AppSession, Loader, Action and one Screen enum per app; top, board and overview each get their own state and key map; job and claim words come from the shared status functions; selection pinned by job id; one operator rule and a receipt line per action; aira top --once for agents.
- Deletes: Five hand-written loaders, two modal implementations, three collect-confirm-run flows, the row-word derivations, the shared runtime struct's mode flags.
- Closes: `tui-top-board/runtime-god-struct-and-thin-face`, `tui-top-board/top-selection-by-row-index`, `tui-top-board/top-mutation-policy-inconsistent`, `tui-top-board/no-non-tty-surface`, `tui-top-board/top-poll-cost-and-tmux-fork`
- Depends on: WP-09, WP-14, WP-19. Review class: normal. Size: 8-10 agent-hours.
- Owner decision: None.

#### WP-27: One verb descriptor table; confine becomes launch-only

- Does: Not a state-machine change, sequenced here because it must follow the sweep: one descriptor per verb generates parser, help and tool schema; management moves from confine flags to one noun with a common selector; one output envelope.
- Deletes: An estimated 1,200-1,500 lines of the CLI main file, four option grammars, 18 stub handlers, five reconciliation tables.
- Closes: `arch-layering/verb-routing-in-five-places`, `arch-layering/core-do-not-the-core`, `cli-face/confine-ten-modes-one-verb`, `cli-face/output-contract-four-shapes`, `cli-face/four-option-grammars`, `core-entry-app/args-not-validated-in-do`, `cli-face/help-omits-flag-descriptions`
- Depends on: WP-09, WP-17. Review class: normal. Size: about 2 sessions.
- Owner decision: The name of the management noun.

#### WP-28: As-built text only

- Does: Rewrite the repository's agent guide from the real package list and the generated machine tree (the 30-60 minute part can go any time after WP-00); as-built pages, admission first; archive or delete specs for shipped and deleted features; the skill becomes a stub with on-demand topics; source comments cut to present-tense invariants.
- Deletes: At least 10,650 spec lines, about 120 KB per skill load, several thousand history comment lines.
- Closes: `arch-layering/spec-and-claude-md-stale`, `spec-docs-sprawl/no-current-architecture-doc`, `spec-docs-sprawl/claude-md-stale-contract`, `mcp-skill-msg/skill-md-129kb`, `process-overhead/stale-phase-rules-claude-md`, `spec-docs-sprawl/retired-feature-specs-unmarked`
- Depends on: WP-13. Review class: trivial. Size: 8-12 agent-hours.
- Owner decision: None.

#### WP-29: Code-intelligence machines (deferred)

- Does: After the current rewrite in the other worktree lands, check it against the five-machine structure from the inventory: one repo writer holding an OS lock, a published generation with no building or error status, a server lifecycle enum, one request outcome on the Go side, one GPU permit pool, one subprocess runner, the unit managed by the Go installer.
- Deletes: The building and error index states, the auto-sync controller as a second machine, the in-memory brief cache, the global GPU flag, Go auto-start, three of four plugin runners.
- Closes: none
- Depends on: WP-21. Review class: normal. Size: to be sized after the rewrite is read; not examined in this plan.
- Owner decision: When the other worktree's work is far enough along to review.

### Open questions

- Where a job's end is durably recorded. Recommended: the daemon's ledger row, written once by the Lease when it ends, with the outcome carried on the lease release. Cost: if the daemon is down at the exact moment a job ends, the supervisor retries delivery for a bounded time and otherwise prints that the ledger was not updated. Alternative: a per-job file written by the supervisor for every job, with the ledger row derived from it.
- Delete --retry-on-oom from the supervisor? It is opt-in today. Without it one invocation is one scope id is one lease, and the Job-and-retry machine disappears.
- The admission model: is overbooking with one factor accepted, with what worst case, and what happens to pin-charge today? The replay has not been run, so the factor is unproven and a booking change may address less than half of the queue wait (ceiling cuts were about 45% in the review's tagged reasons).
- The pending slice-limit and WSL RAM resize: what are the target hard limit, soft limit and machine RAM? They need to be recorded as the desired values so the in-between state reads as pending. Should the soft limit stay in the slice template at all?
- oom-steer: delete it (reversing the cap-headroom spec's precondition) or keep it stateless? And is any oomd backstop wanted on aira.slice only?
- One ticket store on the entry-v1 file base, and one claim record. Both reverse earlier decisions (SQLite as coordination authority; leases). Should the claim live in a file under the git common directory or in state.db?
- Which unused families go: telemetry, findings and requirements, the aira tui dashboard, board hook installers, most MCP tools, aira git. Sibling repositories have not been searched for callers of aira git, confine-reserve, leases or findings.
- Keep the message board? It decides whether WP-24 is built or the board code is deleted.
- May a client still start a daemon by itself in real mode, and may --detach run without admission? Saying no to both removes two edge states.
- aitest: stay embedded or move to its own pip package (which deletes the extraction cache).
- Which development process is real since late November, and will branch protection be turned on? Every restructuring package here assumes work lands through a PR with the gates in WP-07.
- Assumptions not verified in this pass: that the scope id embeds the supervisor's pid in a form the daemon can compare with the peer credential (seen only as a parse function signature); that systemctl show reports the loaded unit's environment rather than the process's; the entry write path's lock and allocation behaviour, which was not read in full by anyone. Nothing was built or run; the restart brown-out, the re-declare takeover, the stderr hang and the predicted install failure all rest on code reading.
- The code-intelligence area was not opened for this plan. Its target structure is taken from the inventory of master only and may already differ in the other worktree.

## What each area would need from a shared helper

From the inventory readers, before any design.

### job-client

- A named state type with a transition table and one transition method that rejects illegal edges and names the legal next states: the shape already used in internal/daemon/msg_wait_sm.go, which the confine path has nowhere.
- Transitions callable from several goroutines (signal handler, deadline source, wait goroutine, lease watcher): the method must serialise them and give first-event-wins semantics for terminal and stop edges. The message-board machines are single-goroutine, so this is new.
- An evidence payload attached to each transition, with a three-valued result (established, not established, not applicable), so trailer facets are produced by transitions and not by scattered assignments.
- One observer hook per machine, called after each committed transition, so the detached record, the run ledger and the daemon message are written from one place.
- A persisted-machine variant for record.json: load, validate the stored state, transition, write atomically (temp, fsync, rename, dir fsync), with a defined reading of a record whose writer died (last recorded state plus writer liveness).
- A table-test helper that enumerates state x event, asserts the legal set, and fails if a declared state is unreachable or a terminal state has an outgoing edge.
- Pure classifiers (decideConfineDeadlineState, classifyConfineTermination, classifyLaunchScopeIntegrity, classifyConfineDetachRecord) must stay plain total functions; the helper should not turn them into machines. They need only the exhaustive table-test helper.
- Size guard: this area needs about 100 lines of generic helper (a Machine[S] with a table, a mutex, an observer) plus the test helper. No timers, goroutines or persistence policy inside it. If the helper cannot stay that small, a documented convention plus the test helper is enough.

### admission-lease

- A transition table per machine: (state, event) -> next state, with an error for every illegal pair, unexported state and Transition*/event methods as the only writers (the msg_*_sm.go convention already does this; the area needs the same for Lease, the holder, QueueGate, WorkerScope).
- Two-phase effects: effects that must run under the owner's lock (re-derive the ledger, close the grant channel) and effects that must run after unlock (kick the evaluator, notify --wait, kill a cgroup). Today each call site remembers both by hand; the stale-sweep release forgets the notify.
- Typed sub-state payloads instead of flag fields: reject reason, release cause, booking cause, lease kind. In Go this is a small sealed interface or an enum plus a struct, not a library.
- A 'measured reading' type shared by the gauges and the tier table: Unevaluated{reason} | Fresh{value, at} | Held{value, since} | Stale{value, at}, with one derivation function per gauge and an injected clock. Slice ceiling, VRAM and session tiers each hand-roll this today.
- Time-derived phases as pure functions of (anchor instant, now, duration): restart freeze, fairness hold, ramp window, lane occupancy window, tombstone retention. admitFreezePhaseAt is the existing good example; the helper is the convention plus a fake clock, not stored state.
- Hierarchy by ownership: a parent transition drives its children through their APIs (Lease.Release -> WorkerScope.Remove; queue closing -> leases), never by another file writing the child's fields.
- A table-driven test helper that enumerates every (state, event) pair for a machine and asserts the legal ones and the refusals, plus one source guard that fails when a state field is assigned outside its machine file (the repo already uses such guards: admit_pin_charge_guard_test.go, small_lane_guard_test.go).
- No persistence, goroutines or generics-heavy framework in the helper: admission state is in memory by design and recovery is the Establish event. A shared package is justified only for the reading type, the clock and the test/guard helpers (about 150-250 lines); the machines themselves stay plain Go types in the package that owns them.

### daemon-process

- A small shared helper is justified: this area alone has about ten machines that need a state type, and the eight existing board machines each hand-write the same legal-next table, transition-error builder and nil-receiver checks (for example internal/daemon/msg_wait_sm.go:95-124). Keep it to roughly 150 lines: a table and a validator, not a framework.
- Declarative transition table: (from state, event) -> to state, with terminal states marked. One Fire/Transition call validates against the table and returns a typed error naming the legal next states, as BoardError.LegalNext does today.
- Generated table tests: a test helper that walks every (state, event) pair asserting legal or refused, and checks that every state is reachable and every non-terminal state has an exit. This replaces scenario-only coverage for lifecycle, connection, ownership and lease machines.
- Concurrency support, because these machines are driven by goroutines, timers and peer EOF: a mutex-guarded transition, a way to wait for entry into a state (replacing the raw stopping channel and the restart-freeze timestamp), and a declared priority for coincident events (stopping and peer EOF beat a grant), which today only the board machine implements.
- An Observe pattern for machines whose state is external (lock file, socket, systemd unit, cgroup): one function that maps the external facts to a named state, including a named Inconsistent state, instead of pairs of booleans such as StatusInfo{Running, Ready}.
- Declared crash semantics per machine: either 'ephemeral, re-derived at restart by X' or 'durable in Y', with a Recover constructor that enters a named state. The lifecycle and both lease machines need this written down, not implied by comments.
- A transition hook for one log or audit line per transition, so re-anchors, give-ups and forced mode changes are recorded uniformly.
- It must be a leaf package with no dependencies, so internal/runner, internal/daemon and cmd/aira can all import it without recreating the daemon/runner import cycle that forced the duplicated protocol constant.
- Not needed for the environment modes: those are constants and want one immutable Config value, not a machine.

### killers

- A typed state plus a transition table with validated Transition methods that return an error naming the legal next states, as internal/daemon/msg_wait_sm.go already does; needed by the watchdog episode, process teardown, scope teardown and kill request.
- A separate, lighter pattern for derived state: a pure function from observations to an enum with an exhaustive table test and no stored state. Scope status, slice-limit status, /etc policy status and VRAM state are this kind, and most of this area's defects come from deriving them in several places.
- A tri-state observation type (true / false / not established) usable as transition input, because most inputs are kernel reads that can fail and 'unevaluated' must stay distinct from false.
- An injected clock and timer hooks for debounce, cooldown, grace and confirm timeouts, so transitions are testable without sleeping and a machine never blocks its own sampling loop.
- A Recover(observations) entry point: after a daemon or supervisor restart a machine rebuilds its state from external truth (cgroup directory, lease table, pidfd) instead of from memory. This is what oom-steer's `applied` map and the cancelled-scope tombstones lack.
- An act / confirm / timeout step shape (effect, confirmation read, bounded wait, explicit Unconfirmed terminal) with one result type, shared by scope teardown and process teardown.
- A cause field carried on every terminal transition (operator:<owner>, deadline, signal, lease-closed, watchdog, reaper, oom) and one non-blocking audit sink, so trailers, the run ledger and the journal read one value.
- A mode wrapper (off / observe / enforce) around effectful transitions, so 'would do X' output is uniform and the effective mode is queryable.
- Size: this is about 150 to 250 lines of helper plus a table-test generator. A general framework or a DSL is not needed; the larger gain is the rule that one file owns each machine and every other site calls its API.

### tickets-claims

- A shared package is NOT justified by this area alone: the machines here are small tables (7 statuses, 4 claim states, 4 allocation states, 5 intent stages). The repo's existing convention (unexported state, New/Restore constructors, one Transition(event) returning a result, one Resolve(now) reader, as in internal/domain/msg_lifecycle_sm.go) is sufficient and should be applied as a convention, one file per machine.
- If a helper is created anyway, the only things worth sharing are: (1) a generic transition table type `Table[S, E comparable]` with `Next(from S, ev E) (S, error)` that produces the stable E_TRANSITION_INVALID text listing legal next events (today hand-built at domain/ticket.go:186-198); (2) a table-driven test helper that enumerates every (state, event) pair and asserts legal/illegal against the table, so each machine gets a full transition test for free.
- Persistence rule rather than code: each machine's stored state is one typed column with a SQL CHECK (as leases has, store.go:1397) or one front-matter key, written by exactly one store function that takes the machine's Transition result; no string literals for states at call sites (allocations has seven such sites).
- Time-derived states (lease expiry) need the Resolve(now) pattern: the stored state plus a clock sample go through one domain method; SQL guards compare generation only and never re-encode the time predicate.
- Derived verdicts (readiness, audit recommendation) need a closed reason enum returned by one function; a lint or test that greps for status-set literals outside the owning file would stop the four-copies drift.
- Tri-state inputs: the existing gitcontext value/none/unevaluated type (used by internal/worktree/types.go) should be the standard input type for projections so 'unevaluated' never collapses to false.

### store

- A shared helper is worth having only for the PERSISTED machines here (create saga, project lifecycle, rant redaction, and the ledger event state if the journal is kept). The board convention (unexported state, validated Transition methods, e.g. internal/domain/msg_receipt_sm.go) covers the in-memory half; what this area lacks is the storage half.
- Compare-and-set persistence: a transition is applied as `UPDATE ... SET state=? WHERE key=? AND state=?` inside the caller's transaction and fails loudly on zero rows. Today 18 raw SQL sites each hand-roll a partial guard.
- A declared transition table (state x event -> state) as data, so one generic test can enumerate legal and illegal edges per machine and a CHECK constraint can be generated from the same list of states.
- Stored states as a Go enum with a matching SQL CHECK; no state encoded as a boolean pair, a NULL blob, an empty path or a magic integer (next_seq=0).
- Recovery as a first-class part of the machine: each non-terminal state names its resume action, and one `Resume(row)` entry point is what reconcile, retire, eject and import all call, instead of each re-deriving the stage from disk.
- Side-effect ordering hooks: 'effect then record' steps (append file line, rename file, checkpoint WAL) expressed as idempotent effects attached to an edge, so crash points are enumerable and testable by fault injection at each edge rather than through ad-hoc test seams (beforeMaterialise, rebuildPhaseBHook, afterRetireJournalCommit).
- No helper needed for: file locks (a ranked lock type is enough), check dimensions (three helpers already), schema version (an ordered step list), worktree existence and index freshness (these should stop being state).

### message-board

- Measured repetition across the eight SM files (2,676 lines in total: 277+173+363+140+406+157+559+601): 31 nil-receiver guards (93 lines with their bodies); 12 newTransitionError calls taking 84 lines plus 10 waitTransitionError calls; 5 hand-written legal-next tables, two of them duplicated as typed and string versions (msg_lifecycle_sm.go:153 and :166, msg_receipt_sm.go:141 and :156, msg_wait_sm.go:93); 11 'unknown state' default arms; 14 New/Restore constructors; 46 one-line accessors; 65 lines that build a *TransitionResult literal; and in the store 11 load/save helpers (internal/store/board.go:182-516, about 340 lines) while the message machine has no save helper at all.
- A declared transition table, generic over state and event types: for each (state, event) one of legal with a target, no-op, or refused with a reason. From that one table the helper produces the refusal error with the legal-next list (replacing newTransitionError call sites and all five legal-next functions) and the unknown-state arm.
- A test helper that walks the full state-by-event grid and fails if any cell is undeclared, so 'every legal edge, every illegal edge refused, refused edges leave the value unchanged' is checked the same way for every machine. Today only the message, receipt, cursor and wait-exchange tests come close, each with its own hand-built matrix.
- A standard result shape (previous, current, changed, effects) so transitions return effects such as 'append event of kind K' or 'redact body' instead of the caller inferring them; this is what lets the store notify from one place.
- A Restore convention: one invariant function per machine used by both the constructor and the loader, so cross-field checks (missing today in RestoreMessageSM) are not optional.
- A persistence convention, not code: exactly one load and one save function per machine in the store, and no other SQL that writes its columns; row deletion by retention must be an edge in the table.
- A second small shape for ephemeral drivers, taken from WaitClientSM: a pure Step(event) that returns the next action, a zero action value that means stop, and a loop that handles a refused step once.
- Value types instead of pointer receivers with nil guards, which removes the 31 guards without any helper.
- Honest sizing: a shared helper would remove roughly 300 to 400 of the 2,676 lines. Deleting the three types that are not machines (subscription 157, idempotency 173, log as a machine 140) and the watermark logic removes more. The helper is worth building only if the other areas (confine job, lease, install units) adopt the same table and grid test; for the board alone the conventions above are enough.
- Counters with an invariant (the event log) and optional values (subscription) should stay outside the helper; forcing them into it is how the count reached eight.

### aitest

- Most machines in this area are Python (SuiteRun, Worker, TestRecord, BrokerSession), so a Go state-machine package cannot serve them. They need a small Python equivalent of the msg_*_sm.go convention: an Enum state, private fields, a declared transition table, and one `_to(new_state, reason)` that raises on an undeclared edge. About 40 lines, kept inside internal/pylib/aitest.
- A cross-language vocabulary source: one table (states, outcome enum with disposition, reason constants that drive control flow, wire tokens, protocol and catalogue versions) from which Go constants and a Python module are generated, replacing the regex-over-source pin test. This is the main thing a shared helper should give this area.
- For the Go halves (lease keeper, broker lease/inflight entries): a helper with a typed state, a transition table checked at runtime, a State() accessor, an on-change callback (needed to surface LOST leases), and injectable clock/timers so tests can step it; the existing leaseKeeper tests already work this way.
- Transition-table tests generated from the declared table (every declared edge exercised, every undeclared edge refused), in both languages, so scenario tests stop hand-building state dicts.
- No persistence support is needed here: every machine is in-memory or kernel-backed and is meant to be rebuilt or killed on crash. What is needed instead is a stated reconcile rule per kernel-backed fact (lease vs scope directory), which the daemon reader's machines should own.
- Timed states: Worker.STALLED, RETIRING deadlines, placement-ack and claim timeouts need a uniform 'deadline as a property of the state' so the run loop's selector timeout is computed from current states instead of being hand-merged at supervisor.py:947-950.

### install

- This area is mostly convergence, not lifecycle: the helper it needs is a desired/recorded/live facet type with a derived classification and a mandatory `unevaluated` value, not a transition table. A table-driven FSM helper alone would not fit M1-M7.
- One typed artifact-state helper: classify(path, desired bytes, ownership marker or recorded hash) -> enum plus cause, and one atomic publish. It replaces five separate atomic-write helpers (install.go:2270, registry.go:426, claude_usage_mod.go:281, board_hooks.go:603, runner/confine_mode.go:247) and four separate 'absent/ok/modified' implementations.
- A verdict roll-up: each facet yields pass / degraded / fail / unevaluated with a one-line cause and remedy; the parent's verdict and exit code are computed from the children. This is what `install --status` and the `aira top` header lack.
- A settings table type {flag, record key, default, validate} that drives parse, sudo re-exec forwarding, render and status from one row per setting (the seven daemon settings are hand-listed in five places today).
- For the few true enums here (install mode, skew, authority, delegation): unexported state field, constructor from observations, exhaustive switch enforced by a test that enumerates all values, as the msg_*_sm.go files do. No Transition* methods are needed because these are derived per call, not stored.
- Fault-injection test support for the upgrade sequence: run the reconciler against a fake box, fail at step k, re-run, assert the observed end state. The existing installDeps seam (install.go:258-321) is enough to host this; the missing piece is the step list as data.

### tui

- A keyed async-loader machine (generic over payload): typed states NeverLoaded/Loading/Ready/Refreshing/Stale/Failed, a request token (generation or sequence) so late replies are rejected in one place, trailing-refetch and timer-armed flags inside it, and a single Apply(result) transition. This alone replaces five hand copies in this area.
- An unexported state type with validated transition methods that return (next, effects) and refuse illegal edges with a stable error, in the style of cmd/aira/msg_wait_client_sm.go; the reducer functions here already return (state, []tuiCmd), so the helper must fit pure value-returning reducers, not only mutex-guarded objects.
- A declarative transition table (state x event -> state) that a test can enumerate, so each machine gets an exhaustive legal/illegal edge test instead of scenario tests; plus a String() for states for footers and logs.
- Hierarchy support by composition only: a parent state holds its child machine as a field and the child is reset on parent exit (e.g. leaving Modal.Confirm drops the Action), so 'modal open but no action' cannot be represented.
- A long-poll client machine parameterised by request builder, decoder and fatal-code predicate, shared by `aira watch`, the TUI/board stream and msg wait.
- No persistence or crash-recovery support is needed for the UI machines (all in memory); the helper should not force it. What the UI needs from the durable machines is an exported phase enum and one wording function, not access to their internals.
- If the `aira tui` dashboard is deleted first (about 1,800-2,300 non-test lines by the review's estimate, not re-measured here), the Action machine shrinks to top's four verbs and a shared helper is justified mainly by the loader and long-poll client; decide the deletion before sizing the helper.

### outcome-crosscut

- Most of this area needs VALUE TYPES, not a state-machine helper: codes.Verdict, codes.Outcome and codes.Known[T] in the existing leaf package internal/codes. A generic transition engine would add nothing here.
- For the two real machines touched (daemon start-up config/modes, wait exchange) the existing board convention is sufficient: unexported state field, constructor, validated Transition* methods returning a stable code on an illegal edge, read-only accessors, one file per machine (see internal/daemon/msg_wait_sm.go:48-75).
- If a shared helper package is created for other areas, what this area would use from it: (a) a declared transition table per machine so a test can enumerate every (state, event) pair and assert legal or refused; (b) a String()/Parse() pair generated or table-driven so wire and SQLite spellings cannot drift from the Go constants; (c) a rule that persisted state is written only by the machine's own file, with a static test (like internal/codes/produced_test.go's source scan) that fails when another package assigns the state field or writes the column.
- A projection rule rather than code: a terminal value (JobOutcome, Verdict) is computed once and every surface renders from it; add a source-scan test that forbids predicates such as `exit_code <> 0` or `ExitCode != 0` outside the owning file.
- A declarative config table for daemon env knobs (name, type, default, bounds, one bad-value policy, shim override) with a generated listing for docs and for the daemon status read; this is a table plus a loader, not a state machine.
