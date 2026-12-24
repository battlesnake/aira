# State-machine inventory, 2026-12-24 (appendix to the study)

Historic record: what the code did on 2026-12-24, one entry per machine found by 11 area readers. Summary and target design: [`2026-12-24-state-machine-study.md`](2026-12-24-state-machine-study.md).

## job-client

Intended stack for this area, as the reader saw it: Authority runs one way. Everything below "Projections" is rendered from the machine state and never written independently.

Job (one `aira confine` invocation; file: one, package runner)
  - owns identity (name, owner), the list of attempts, the Job outcome (ran = any attempt reached Running), the summary line and the exit status
  - LaunchGate edge: for a detached job this is where the launcher handshake is completed
  - contains 1 or 2 of:

  Attempt (one scope id; the single lifecycle; one file)
    Preflight -> Queued -> Admitted -> Placing -> Running -> Stopping -> Reaped -> TornDown -> Reported
    terminal kinds: Completed{exit, cause} | NeverRan{code} | LaunchFailed{code} | Unknown{reason}
    - all events (admit reply, setup-ok/failed, child exit, signal, deadline fire, kill request, lease lost) enter through one mutex-guarded transition method
    - each transition records its evidence; trailer facets are filled only there
    - calls, through their APIs:
        Admission lease (client handle of the daemon's lease machine): typed result Granted | Ungoverned | Refused; keeper states Held, Reconnecting, Abandoned, Lost, Closed
        Backend (real cgroup | ci-shim process group): create, configure, start, stop(grace), wait-empty, usage, attest, with declared capabilities
        StopRequest (child): None -> Requested{cause} -> KillSent -> Confirmed | Unconfirmed | NoOp; first cause wins; one stop routine for signal, deadline, fail-fast, --kill, abort
        DeadlineSource (child): armed -> fired | halted; only posts an event
        Scope monitor (child observation): events escaped, migrated, stragglers-killed
        Streams: output helper with a bounded Draining step; stdin plane Prepared -> Free <-> Claimed -> Closed

Detach launcher (separate process, small machine): Spawned -> Ready | Failed -> Acked | Abandoned

Daemon side (other area, reached only through the lease API): the lease machine is the authority for queued/granted/released; it receives the Attempt's Outcome on release, and kills a scope whose supervisor is gone.

Projections of the Attempt/Job state (pure functions, one file): ConfineStatus and the trailer, the `ran=no` line, the summary JSONL record, the detached record.json (the transition observer persisted atomically), the run-ledger report (exactly one per attempt, for every terminal kind), the peak sample, ConfineDeadlineState, TerminatedBy, ScopeIntegrity, the wait result, the log chunk's state fields, the `--list` row, and the exit status of both the launch form and `--wait`.

Today's records that become projections: ConfineDetachRecord.Phase/Terminal, ConfineDetachState, ConfineStatus facets, ConfineAdmission/AdmissionState/AdmitOutcome, ConfineDeadlineState, TerminatedBy plus OOMKilled/TimedOut, ConfineRunReport, ConfineWaitResult, ConfineLogChunk.State, ConfineKillResult.Phase, daemon recentScopeRuns and cancelledScopes.

### job-client/1: Attempt launch lifecycle (real-cgroup supervisor)

- Governs: One scope id / one launch attempt of a confined job, from argument validation to the last report. Purpose: decide what the supervisor may do next (admit, create scope, start child, release, kill, tear down, report) and what it may claim on the trailer.
- Today: implicit; spans packages: no
- States: validating (confine_linux.go:613-705); preflight: slice resolve, probe, finite cap, delegation (:707-748); launch-gate (BeforeAdmit, :974-978); admission-wait (:1080); admitted / not-admitted-but-launching (bypassed, disabled, unevaluated) (:1185-1190); scope-created (:1270); scope-configured: oom.group, swap, memory cap (:1374-1490); child-started, held on release pipe (:1660); handshake-read (:1684); placed: membership + identity verified (:1705, OnPlaced :1714); released / running (:1745); stop-in-progress (signal :1356, deadline :1791); child-reaped (runEnded, :1840); attesting + teardown (:1861, :1928); lease-released (:1929 or defer :1184); reporting peak + run (:1936, :1960); returned: completed | launch-error
- Transitions: Strictly sequential by statement order inside confineAttemptWithDeps (confine_linux.go:925-2010, 1,085 lines, 19 positional parameters). Side arms: any pre-release failure returns an error (19 return sites); signal after :1334 sets interrupted and runs cleanup, then five polled checks (:1371, :1492, :1657, :1676, :1719) turn it into E_CONFINE_UNAVAILABLE; abortStarted (:1667) for failures after start; deadline arm (:1789-1820). No transition function: the state is the program counter.
- State lives in: Goroutine position plus locals: started atomic.Bool (:1276), interrupted atomic.Bool (:1277), runEnded bool under supervisorSignalMu (:1331), cleanupOnce/cleanupConfirmed (:1278-1280), releaseAdmissionOnce (:1176), command pointer nil-ness (:1296), monitorStop channel. Also encoded a second time as the set of ConfineStatus facets that have been upgraded from their unevaluated defaults: Cap :744, Admission :1187, OOMGroup :1377, Containment :1383, ScopeSwapCap :1409, Priorities :1686, Scope :1705, TerminatedBy :1874. Externally: daemon lease socket, cgroup dir .aira-<scope id>, child process.
- Writers: internal/runner/confine_linux.go only for the real path (single file, but one function with 9 concurrent goroutines: admit ticker :1041, signal forwarder :1335, CPU-weight decay :1291, monitor :1719, anon sampler :1756, wait :1767, deadline source :1776, exclusive watcher :1265, lease keeper). Phase is re-published by callbacks into confine_detach_linux.go:977 and :996.
- Validation: No. There is no state type, so nothing validates. Representable but meaningless combinations: started=false with interrupted=true (cleanup then kills an empty scope, :1282), runEnded with the handler still live (handled by the late branch :1338), lease released while scope not confirmed empty (:1928 conditional is undone by defer :1184). A signal between process start and :1334 (the whole admission wait and scope create) uses the default disposition, so the machine has no state at all for 'signalled while queued'.
- Crash or restart: Supervisor killed by anything other than SIGINT/SIGTERM (SIGKILL, SIGHUP in foreground, SIGQUIT, SIGPIPE): the job keeps running in its scope, the lease socket closes so the daemon discharges the reservation, no trailer, no run-ledger row, detached record stays non-terminal. Launch failures between admission and release (scope create :1271, oom.group :1375, swap :1407, cap :1474, start :1661, membership :1693-1697, interrupted) return an error without calling reportNeverRan, so the run ledger gets no row for them. Daemon restart mid-run: lease keeper re-declares (non-exclusive) or reports exclusive=lost.
- Tests: Scenario tests only, through the confineDeps seam: confine_linux_test.go (3,503 lines), confine_termination_linux_test.go, confine_completion_facts_linux_test.go, confine_never_ran_linux_test.go, confine_retry_oom_linux_test.go. No transition-level test exists because there is no transition to name; cleanupConfineScopeWithWait and neverRanExitCode have no direct test.
- Overlaps: 'Job is running' is recorded by: this goroutine; the daemon lease (admitWaiter.state, internal/daemon); the cgroup directory and its populated bit; the detach record Phase; the --list ConfineRecord (Pending/Populated/SupervisorLive); the child PID. 'How far the launch got' is recorded twice inside this machine (program counter and status facets). 'Never ran' is recorded as err != nil (confine.go:1057), ConfineSummary.Ran (confine_summary.go:141), started_at_ms == 0, terminated_by 'never-ran' and containment 'none' in the ledger (confine_linux.go:1155-1164).
- Hierarchy: Child of the Job/retry machine. Contains: admission outcome, lease keeper, setup handshake, stop request, deadline source, scope-integrity monitor, stream plumbing. The shim lifecycle is a second copy of it.
- Explains findings: `runner-confine/no-signal-handling-before-admission`, `runner-confine/lease-released-before-scope-empty`, `honesty-errors/wait-settle-races-run-report`, `runner-confine/run-residue-and-history-comments`, `arch-layering/god-objects`, `runner-confine/trailer-verbose-no-exit`, `honesty-errors/trailer-and-comment-weight`, `runner-confine/supervisor-death-orphans-job`
- Should be: **make-explicit**. One Attempt machine in one file with a named phase type: Preflight, Queued, Admitted, Placing, Running, Stopping, Reaped, TornDown, Reported, with terminal kinds Completed{exit, cause}, NeverRan{code}, LaunchFailed{code}. Transitions go through one method that takes a mutex (signal, deadline and wait goroutines all post events to it), so 'signalled while queued' is an ordinary edge and the five interrupted polls disappear. Each transition carries its evidence; ConfineStatus facets are filled from the transition, never set ad hoc. A single observer hook on transitions feeds the detach record, the run ledger and the trailer. Every terminal kind emits exactly one run report, including LaunchFailed. Phase bodies (admit, place, run, harvest, report) become functions taking one struct instead of 19 parameters.

### job-client/2: ci-shim lifecycle (second copy of the attempt lifecycle)

- Governs: The same attempt, when the install-mode record says ci-shim: no cgroup, process-group signalling, advisory ledger admission.
- Today: implicit; spans packages: no
- States: launch-gate; admission-wait; admitted/not-admitted; child-started; handshake-read; placed (OnPlaced without any verification); running; stopping: SIGTERM, 2 s grace, SIGKILL; reaped; reported
- Transitions: Statement order inside confineShim (confine_shim_linux.go:45-703). Same shape as the real path with these differences: signal source installed at :479 (still after admission :187); signal handler does deliver, grace, SIGKILL (:505-528) where real mode does cgroup.kill; wall timeout is its own goroutine (:582-620) not deadlineSource; no retry; no teardown attestation; lease released at :634 before output drain; fail-fast trip sent at :702.
- State lives in: Program counter plus interrupted (:466), runEnded (:469), confineCommand.reaped, timeoutState written by the timer goroutine (:600-609), waitDone/timerDone channels.
- Writers: internal/runner/confine_shim_linux.go. Selected by deps.resolveMode at confine_linux.go:706; mode comes from a file read once per process (confine_mode.go:293-311).
- Validation: No. Carries one unreachable branch: admission state 'timeout' mapped to ConfineAdmissionTimeout (:266-267) although the admit client can no longer return it (confine_linux.go:1191-1195 says so). OnPlaced fires with no placement proof (:561), so a detached shim job's record says 'running' on weaker evidence than the real path.
- Crash or restart: Supervisor death leaves the process group running with no cgroup to find it by; ShimConfineKill can only refuse and tell the operator the supervisor pid (confine_shim_manage.go:141).
- Tests: confine_shim_linux_test.go, confine_shim_signal_linux_test.go, confine_failfast_run_linux_test.go, aira386_env_shim_timeout_linux_test.go: scenario level.
- Overlaps: Duplicates about 300 lines of the real path verbatim: reserve and signature resolution (:78-103 vs confine_linux.go:773-808), wait ticker (:156-185 vs :1041-1078), cpuReserved (:206-217 vs :1119-1130), never-ran report (:218-253 vs :1131-1171), final run report (:667-697 vs :1960-1994). Two copies of the lifecycle can and do disagree: grace on signal, when the lease is released, who writes the deadline state, whether OOMKilled is known.
- Hierarchy: Sibling copy of the real attempt lifecycle; should be the same machine over a different backend.
- Explains findings: `runner-confine/no-grace-real-mode`, `runner-confine/stderr-pipe-blocks-wait`, `honesty-errors/confine-runs-ledger-collapses-unknowns`, `honesty-errors/wait-result-conflates-measures`
- Should be: **merge**. Merge into the one Attempt machine. Mode becomes a backend value with a small interface (create, configure, start, stop(grace), wait-empty, usage, attest) and a capability set (can-measure-cpu, can-kill-subtree, can-read-oom). The machine asks the backend; unsupported capabilities yield 'unevaluated' evidence or an up-front refusal (as --cpu-timeout already does at :66). Deletes roughly 300 duplicated lines and the dead 'timeout' admission branch.

### job-client/3: Job and OOM-retry loop

- Governs: One `aira confine` invocation: owns name/owner identity, the summary line, the process exit code, and at most two attempts.
- Today: implicit; spans packages: yes
- States: validated; attempt-1; retry-decided; attempt-2; diagnostics-emitted; summary-written
- Transitions: confineWithDeps (confine_linux.go:613-858): attempt 1 at :824; canRetry is an eight-term boolean (:829-836: flag, terminated-by oom, cap source auto, no preset scope id, peak report acknowledged, ctx live, wall and CPU budget left); attempt 2 at :851 with RetryCount=1. Confine (confine.go:1048-1070) wraps it: summary fd opened before launch, ran=no line printed when err != nil, summary appended after.
- State lives in: Locals attempt1/attempt2, RetryCount on ConfineStatus, summaryFD. Detached jobs are excluded by two independent switches: cmd/aira/main.go:1742-1744 forces retryOnOOM=false and confine_linux.go:832 requires presetScopeID empty.
- Writers: internal/runner/confine_linux.go:824-857, internal/runner/confine.go:1048-1070, cmd/aira/main.go:1742 (two packages decide whether retry is possible).
- Validation: No. When attempt 1 ran and was OOM-killed and attempt 2 then fails before release (cancelled in the queue, saturated, fail-fast tripped), :852-854 returns attempt 2's error, attempt 1's trailer was never emitted (:837-839 is skipped on the retry branch), and Confine prints `ran=no` (confine.go:1057) and writes Ran:false to the summary (confine_summary.go:141) for a job whose target did run once. Read from code, not reproduced.
- Crash or restart: Supervisor death between attempts leaves the first attempt's ledger row and peak sample, no trailer, no second attempt.
- Tests: confine_retry_oom_linux_test.go (scenario). No test for attempt-2-never-ran.
- Overlaps: The attempt count is held as RetryCount on the status, as `retried-after-oom=` appended outside FormatConfineStatus (:919-921), and as two ledger rows with different scope ids and no link between them. BeforeAdmit fires once per job (:974 retryCount==0) while OnPlaced fires once per attempt.
- Hierarchy: Parent of the Attempt machine. Parent of the detach record projection.
- Explains findings: `operational-evidence/oom-pins-and-cold-start`, `cli-face/never-ran-exit-code`
- Should be: **make-explicit**. A small Job type that owns identity and the list of attempt outcomes. Job outcome is a function of the attempt outcomes: ran = any attempt reached Running. The retry predicate becomes one method on the first attempt's terminal state. One place decides retry eligibility (delete the CLI override). If the owner prefers the from-scratch minimum: delete --retry-on-oom from the supervisor and let callers re-run, since the daemon already learns from the OOM; that removes this machine entirely.

### job-client/4: Admission outcome as seen by the client

- Governs: What the admit call returned and whether the job holds a real daemon lease; gates launch, the scope cap, CPU env and the container facet.
- Today: implicit; spans packages: no
- States: immediate; waited; bypassed; disabled; unevaluated (no-daemon); refused; too_large / saturated; exclusive_unavailable; wait_too_long; failfast_tripped; cancelled; timeout (dead)
- Transitions: Produced once by Runner.admit (admission_linux.go:226-285, :334-720) as a free string in admissionResult.state plus release io.Closer nil-ness. Consumed by re-deriving the same predicate in many places.
- State lives in: admissionResult.state string and admissionResult.release (admission_linux.go:25-38); copied to ConfineStatus.Admission (3-value enum, confine.go:121-127), ConfineStatus.AdmissionState (string, confine_linux.go:1117), ConfineRunReport.AdmitOutcome with a fourth value 'rejected' invented at :1134 and shim :221, and the summary's admission field (confine_summary.go:52-57).
- Writers: internal/runner/admission_linux.go (17 literal sites, e.g. :229, :243, :256, :275, :514, :528, :549, :569, :684); copies written at confine_linux.go:1117, :1187-1189, :1133-1135 and confine_shim_linux.go:204, :265-269, :220-222.
- Validation: No: untyped strings. The launchable predicate `(state == immediate || waited) && release != nil` is written out at confine_linux.go:1126, :1424+:1466, :1516, confine_shim_linux.go:213, :317 and confine_reserve_linux.go:142, with and without the release term. ConfineAdmissionTimeout is unreachable. A non-admitted state still launches unless --require-admission (:2580-2596).
- Crash or restart: Daemon restart during the wait: client reconnects and re-sends; a protocol bump makes the refusal terminal for every queued job (admission_linux.go:669-685).
- Tests: admission_linux_test.go, admission_cancelled_linux_test.go, confine_require_admission_linux_test.go, admission_saturated_message_test.go: outcome level per code.
- Overlaps: The daemon's admitWaiter.state (admitQueued/admitGranted/admitRejected, internal/daemon/admit.go) is the authority; this is a client copy in a different vocabulary, then three more copies in status, ledger and summary.
- Hierarchy: Client-side projection of the daemon lease machine; consumed by the Attempt machine.
- Explains findings: `daemon-lifecycle/global-proto-exact-match-kills-queued-and-suites`, `honesty-errors/confine-runs-ledger-collapses-unknowns`, `runner-confine/wait-line-volume`
- Should be: **derive**. The admission API returns one closed typed value: Granted{lease, reserve, charge, cpu}, Ungoverned{why: bypassed|disabled|no-daemon}, Refused{code}. The Attempt machine switches on the type once. Status.Admission, AdmissionState, AdmitOutcome and the summary field are rendered from it by one function. Delete ConfineAdmissionTimeout and the 'rejected' literal.

### job-client/5: Lease keeper (client end of a granted lease)

- Governs: The socket that is the job's reservation: keeps it open, re-declares after a daemon restart, reports loss of exclusivity.
- Today: implicit; spans packages: no
- States: held; reconnecting (dial back-off); re-declaring; given-up after 10 unacked attempts (job runs uncounted); closed (stopped); exclusive variant: held, lost
- Transitions: reconnectLoop (lease_keeper_linux.go:213-227): read returns -> reconnectAndReDeclare (:250-299) -> acked returns to held; stopped or maxNoAck ends. Close (:153-167) sets stopped then closes conn. Exclusive leases never reconnect: watchExclusive (:334-352) sets exclusiveLost on a close that is not under stopped.
- State lives in: leaseKeeper{conn, stopped bool, done chan, exclusiveLost atomic.Bool} (:63-87), the goroutine position, reDeclareOutcome enum (:239-247). Result surfaces as ConfineStatus.Exclusive (granted/lost/unevaluated) written at confine_linux.go:1208, :1260, :1911.
- Writers: internal/runner/lease_keeper_linux.go only; Close is called from releaseAdmission (confine_linux.go:1181-1184, :1929; shim :259-262, :634).
- Validation: Partly: stopped is checked under the mutex before adopt (:185-198). 'given-up' is not a recorded state: the goroutine just returns after a log line (:286), and nothing on the trailer says the job ran unbooked.
- Crash or restart: Daemon restart: non-exclusive leases re-declare at full cap; exclusive is reported lost and the job is not killed. Supervisor crash: socket closes, daemon discharges the ledger while the job keeps running.
- Tests: lease_keeper_linux_test.go (reconnect, stop, give-up), admission_exclusive_linux_test.go, confine_exclusive_e2e_linux_test.go.
- Overlaps: The daemon's lease record for the same scope id. The Exclusive facet is a third copy of 'is the hold still mine'. Lease-held and scope-exists are independent facts with no ordering guarantee between them.
- Hierarchy: Child of the Attempt machine; peer of the daemon lease machine across the socket.
- Explains findings: `admission-core/restart-brownout`, `security/ardr-redeclare-takeover`, `watchdog-killers/orphan-populated-scope`, `daemon-lifecycle/confine-wait-not-restart-safe`
- Should be: **make-explicit**. Keep it in its one file, give it a named state (Held, Reconnecting, Abandoned, Closed, Lost) and expose State(). Abandoned must reach the trailer and ledger as 'lease=abandoned'. The release call should carry the attempt's terminal outcome so that lease end and job end are one event for the daemon.

### job-client/6: Setup handshake and release gate (supervisor and confine-setup child)

- Governs: The window between starting the re-exec'd `confine-setup` child inside the scope and letting it exec the target.
- Today: implicit; spans packages: no
- States: child: parsing args; child: scope verified; child: priorities applied; child: handshake written; child: waiting for release byte; child: exec'd target | exited 127; supervisor: started; supervisor: handshake read or timed out; supervisor: membership and identity verified; supervisor: release byte written
- Transitions: Child: RunConfineSetup (confine_linux.go:3764-3835) is sequential and exits 127 on any failure, including a failed handshake write. Supervisor: readHandshake with a 1 s default (:1680-1688, reader closed on expiry at :2887), result only affects Priorities; then Members check (:1690-1697), identity (:1698-1704), release write (:1745).
- State lives in: Two pipes (handshake, release) in ExtraFiles (:1653), confineCommand{process, reaped, group} (:129-141), started atomic.Bool.
- Writers: internal/runner/confine_linux.go (both ends); the shim path repeats the supervisor end at confine_shim_linux.go:541-574.
- Validation: No. A handshake timeout is ignored and the launch continues; the supervisor has already closed its read end, so the child's later write gets EPIPE and returns 127, which the supervisor then reports as the job's own exit with terminated-by=normal. 'setup failed before exec' and 'target exited 127' are the same representable outcome.
- Crash or restart: Supervisor death before the release byte: child reads EOF and exits 127 (:3813-3818), scope left empty for the reaper.
- Tests: confine_linux_test.go and confine_unify_linux_test.go inject readHandshake; no test delays the child past the timeout (the finding's verifier found none).
- Overlaps: Priorities facet, Scope facet and the detach record's 'running' phase are all derived from this window. The child's exit code 127 overlaps with the job's exit-code space.
- Hierarchy: Sub-phase 'Placing' of the Attempt machine.
- Explains findings: `runner-confine/handshake-timeout-fake-127`
- Should be: **merge**. Fold into the Attempt machine as the Placing phase with two events: setup-ok and setup-failed. Read the handshake to EOF (no timer). A setup failure is a LaunchFailed terminal, reported as ran=no with E_CONFINE_UNAVAILABLE, never as the job's exit code. confineCommand's process/reaped booleans become part of the same phase.

### job-client/7: Stop request and kill execution

- Governs: Why and how a running job is being ended by AIRA, and what that kill established.
- Today: implicit; spans packages: yes
- States: none; requested by: supervisor signal | deadline wall | deadline cpu | fail-fast SIGUSR1 | external --kill | launch abort | ctx cancel | straggler sweep; kill written; confirmed empty; unconfirmed; no-op (scope already empty)
- Transitions: Eight separate code paths, each with its own evidence and its own kill: (1) signal handler -> cleanup -> cleanupConfineScopeWithWait -> scope.Kill (confine_linux.go:1335-1366, :3741-3761); (2) deadline -> killConfineScope (:1791, :3076-3103); (3) abortStarted: scope.Kill plus child.Kill (:1667-1675); (4) attestScopeTeardown straggler kill (scope_monitor_linux.go:400); (5) deferred cleanup always re-writes cgroup.kill when started (:1287, :3745-3747); (6) exec.CommandContext kills the leader on ctx cancel (:1561); (7) `--kill` from another process writes cgroup.kill directly (confine_manage_linux.go:885); (8) shim: process-group SIGTERM, 2 s, SIGKILL in three places (confine_shim_linux.go:505-528, :565, :596-618).
- State lives in: Signal path: supervisorSignal + runEnded under a mutex, interrupted (:1329-1331). Deadline path: fired, deadlineFired, deadlineAttempt{Empty,Started,Completed}, deadlineKillErr, deadlineNotExecuted (:1771-1778). Straggler path: scopeTeardownResult. --kill and ctx cancel: nothing recorded in the supervisor at all.
- Writers: internal/runner/confine_linux.go, scope_monitor_linux.go, confine_manage_linux.go, confine_shim_linux.go (four files); --kill is invoked from internal/daemon, so the fact 'this job was killed on request' is produced in a different process and package from the one that classifies it.
- Validation: No. Causes are merged after the fact by precedence in classifyConfineTermination (:3324-3355). Two causes can both be recorded (deadline fired and then Ctrl-C: terminated-by says supervisor-signal while timeout= says fired-kill-completed). A --kill or ctx kill has no cause and falls to unattributed-sigkill. Real mode kills first and then 'forwards' the signal to a dead leader (:1363), shim mode forwards first and kills after a grace: same event, opposite order.
- Crash or restart: A kill written and then a supervisor crash leaves no record of who killed; the daemon has an audit line only for --kill.
- Tests: confine_termination_linux_test.go, confine_deadline_linux_test.go, confine_deadline_danger_linux_test.go, confine_kill_wording_linux_test.go, confine_shim_signal_linux_test.go, external_cgroup_kill_probe_linux_test.go. Each path tested on its own; no test covers two causes racing.
- Overlaps: TerminatedBy, the two deadline facets, ScopeIntegrity descendant-killed, ConfineKillResult.Status/Phase (confine_manage.go:1192-1197) and the daemon's cancelled-scope set all record 'who ended this job'.
- Hierarchy: Child of the Attempt machine (the Stopping phase). Fed by the deadline source, the signal source and, in the intended design, a kill request relayed to the supervisor.
- Explains findings: `runner-confine/kill-verb-unattributed`, `runner-confine/no-grace-real-mode`, `runner-confine/supervisor-death-orphans-job`, `watchdog-killers/orphan-populated-scope`, `watchdog-killers/self-steal-habit`, `runner-confine/lease-released-before-scope-empty`
- Should be: **make-explicit**. One StopRequest value inside the Attempt machine: None -> Requested{cause, at} -> KillSent -> Confirmed | Unconfirmed | NoOp, first cause wins and later ones are logged only. One stop routine used by every cause (optional grace, then subtree kill, then wait-empty), implemented per backend. `--kill` and fail-fast deliver a cause to the supervisor (signal or lease message) and fall back to a direct cgroup.kill only when the supervisor is gone, in which case the daemon records the cause. Supervisor death with a populated scope is handled by the daemon lease machine killing the scope, as it already does for worker scopes.

### job-client/8: Deadline source and deadline facet

- Governs: The wall and CPU bounds of one attempt: when a bound fires, and what the trailer says about each bound.
- Today: explicit-leaky; spans packages: no
- States: source: armed; source: fired(wall|cpu); source: halted; facet: (absent); not-reached; fired-kill-completed; fired-kill-unconfirmed; fired-not-executed; fired-unevaluated; unenforced (cpu only)
- Transitions: deadlineSource goroutine (deadline_linux.go:107-176) sends one deadlineFire then exits; halt() joins it (:178). The facet is computed once after the wait by the total function decideConfineDeadlineState (decisions.go:66-88) from six booleans; cpuUnenforced from decideCPUBudgetUnenforced (:48-56).
- State lives in: deadlineSource channels; locals at confine_linux.go:1769-1776; ConfineStatus.Timeout/CPUTimeout and their budgets (confine.go:412-415); run-ledger timed_out column derived again at confine_linux.go:1953-1954 and shim :651-652.
- Writers: Real path: confine_linux.go:1903 and :1907 via the decision function. Shim path writes the vocabulary directly from a timer goroutine without the decision function (confine_shim_linux.go:600, :604, :609, :640-642) and then overrides TerminatedBy from the facet (:645-647).
- Validation: The real path is a pure total function, so only legal values appear. The shim bypasses it: it can only ever produce not-reached, fired-not-executed, fired-unevaluated or fired-kill-unconfirmed, never fired-kill-completed, and the meaning of 'unconfirmed' differs from the real path's.
- Crash or restart: In-memory only; a supervisor crash loses it. The CPU sampler baseline is taken before release (:1741-1744).
- Tests: confine_deadline_rules_linux_test.go (table over the decision function), deadline_linux_test.go, confine_deadline_linux_test.go, confine_deadline_danger_linux_test.go, confine_deadline_real_linux_test.go. Best-tested part of the area.
- Overlaps: TerminatedBy deadline:wall|cpu, ledger timed_out, ConfineDeadlineDidFire (confine_runs.go:76) and ConfineQuietSuppressesTrailer each re-derive 'a bound fired'.
- Hierarchy: The source is a child of the Attempt machine that only posts an event to the stop request. The facet is a projection.
- Explains findings: `honesty-errors/confine-runs-ledger-collapses-unknowns`, `runner-confine/no-grace-real-mode`
- Should be: **derive**. Keep deadlineSource as is (small, one file, tested). The facet stays a pure function, fed from the StopRequest state instead of six locals, and is the only writer on both backends. Delete the shim's direct writes and its TerminatedBy override; delete the ledger timed_out column and derive it from terminated_by.

### job-client/9: Outcome and termination-cause classification

- Governs: The single answer to 'did it run, how did it end, with what exit code'.
- Today: explicit-leaky; spans packages: yes
- States: (empty = classifier never ran); normal; oom; supervisor-signal:<SIG>; failfast-cancelled; child-signal:<SIG>; deadline:wall|cpu; unattributed-sigkill; unevaluated; never-ran (ledger only); cancelled (daemon wait result only)
- Transitions: Computed once per attempt by classifyConfineTermination (confine_linux.go:3324-3355) from wait status, memory.events.local, the first supervisor signal and the deadline kind. Exit code from waitConfineCommand (:3186-3212; 128+signal, or 3 when undecodable).
- State lives in: ConfineStatus.TerminatedBy, ConfineStatus.OOMKilled, ConfineResult.Exit, the error return. Projected to: trailer (confine.go:1284), ran=no line (confine.go:982), summary JSONL (confine_summary.go:137), detach record Exit/ErrorCode/Status, run report ExitCode/OOMKilled/TimedOut/TerminatedBy -> SQLite confine_runs, peak report OOM bit, ConfineWaitResult, ConfineLogChunk, process exit status.
- Writers: Classifier at confine_linux.go:1874 and shim :649; direct literal writers: shim :647 (deadline:wall), 'never-ran' at confine_linux.go:1164 and confine_shim_linux.go:247, 'cancelled' at internal/daemon/confine_wait.go:477. Never-ran exit codes are derived twice: neverRanExitCode by string prefix for the ledger (confine_linux.go:3602-3620) and codes.ExitForCode for the process (cmd/aira/main.go:1883, verb_help.go:215).
- Validation: The closed vocabulary in confine.go:538-594 is not closed in practice: two extra values are string literals in other files and another package. The two never-ran exit-code tables can disagree for any code outside neverRanExitCode's five prefixes (for example codes.go:74 gives E_DAEMON_TIMEOUT 3, the prefix rule gives 4; whether the admit path can emit that code was not checked). shouldRecordConfinePeak (:3387-3400) re-implements the 'normal and exit 0' arm of the classifier and needs a test to keep the two in step.
- Crash or restart: Nothing durable until the report and the detach terminal write; a crash before them leaves outcome-unknown.
- Tests: confine_termination_linux_test.go (table over the classifier, plus TestShouldRecordConfinePeakTracksTheClassifier), oom_events_local_linux_test.go, confine_never_ran_test.go, confine_summary_test.go. neverRanExitCode has no test.
- Overlaps: OOM is held as terminated-by=oom, Status.OOMKilled, ledger oom_killed and the peak report bit. Never-ran is held five ways (see the attempt machine). The exit code is held as Result.Exit, record.Exit, ledger exit_code (fabricated for never-ran) and the process status; `--wait` returns a sixth value, always 0 unless outcome-unknown (cmd/aira/confine_wait.go:150-153).
- Hierarchy: Projection of the Attempt machine's terminal state; every listed carrier is a projection of this projection.
- Explains findings: `honesty-errors/wait-exit-zero-on-failed-job`, `honesty-errors/wait-result-conflates-measures`, `honesty-errors/confine-runs-ledger-collapses-unknowns`, `cli-face/never-ran-exit-code`, `runner-confine/kill-verb-unattributed`, `runner-confine/trailer-verbose-no-exit`, `cli-face/output-contract-four-shapes`
- Should be: **derive**. One Outcome value produced by the Attempt machine's terminal transition: Completed{exit, cause}, NeverRan{code}, LaunchFailed{code}, Unknown{reason}. Every carrier is rendered from it by a function in one file: trailer (with exit=), ran=no line, summary, record, run report, wait result, and one exit-status function used by the launch form and by --wait. 'never-ran' and 'cancelled' become named members of the vocabulary. Delete OOMKilled/TimedOut duplicates and neverRanExitCode.

### job-client/10: Scope-integrity verdict

- Governs: Whether every process of the job stayed inside the scope; gates peak-history recording.
- Today: explicit-leaky; spans packages: no
- States: contained; unverified; handoff-unverified; migrated; descendant-killed; descendant-escaped
- Transitions: monitorScopeMembership samples members until stopped (scope_monitor_linux.go:191-303); attestScopeTeardown reads, kills stragglers and re-reads (:387-437); classifyLaunchScopeIntegrity is a pure function of the two fact bundles (:62-93).
- State lives in: scopeMonitorResult{LeaderMigrated, HadDescendants, Gap, Escape}, scopeTeardownResult{Observed, Empty, Waited, DescendantKilled, Gap, Escape}; result in ConfineStatus.ScopeIntegrity and the ledger scope_integrity column.
- Writers: One: confine_linux.go:1866. Type in types.go:12-25.
- Validation: Yes, single total function. handoff-unverified cannot be produced from the confine call site, which passes ScopeVerified, PlacementGuaranteed, IdentityValid and WaitObserved all true (:1862-1865); it is residue of the removed `aira run`, as is the ScopeIntact alias. The teardown fact bundle has representable contradictions (Empty with Gap, DescendantKilled with Escape) that the function resolves by order.
- Crash or restart: In-memory; lost with the supervisor.
- Tests: descendant_escape_linux_test.go, worker_escape_exemption_linux_test.go, scope_monitor_linux_test.go: table and real-cgroup.
- Overlaps: The teardown attestation is also a kill site and its Empty/Waited bits decide the lease-release timing (:1924-1929), so one bundle feeds three decisions. ConfineQuietSuppressesTrailer (confine_runs.go:101) and the ledger's clean count treat unverified as contained.
- Hierarchy: Child observation of the Attempt machine's Running and TornDown phases.
- Explains findings: `runner-confine/scope-integrity-mostly-unverified`, `honesty-errors/scope-integrity-facet-mostly-unverified`
- Should be: **derive**. Keep the sampler and the pure classifier. Reduce the verdict to the events that change behaviour: escaped, migrated, stragglers-killed; delete handoff-unverified and the contained/unverified distinction. The straggler kill moves into the single stop routine; the attestation only observes.

### job-client/11: Detached job record and its status

- Governs: The durable, session-independent answer to 'what happened to my detached job'.
- Today: explicit-leaky; spans packages: no
- States: record phase: starting; admitting; running; finished; derived status: starting; admitting; running; finished; outcome-unknown
- Transitions: Written by the supervisor at fixed points: initial starting (confine_detach_linux.go:885), stdin plane added (:967), admitting from BeforeAdmit (:978-980), running from OnPlaced (:997-1004, one retry then log), finished+Terminal from terminalize (:893-913), which every return path after :885 must call (also from a recover at :922-927). Status is derived on read by classifyConfineDetachRecordWithReread (confine_detach.go:197-266) from the record and a supervisor liveness probe, with one re-read to close the exit race.
- State lives in: File <state>/confine-detach/<scope id>/record.json, replaced by write-temp, fsync, rename, dir fsync (:312-353). Fields Phase, Terminal, Exit, ErrorCode, AdmittingAt/RunningAt/EndedAt, Supervisor PIDIdentity. Supervisor liveness lives in /proc.
- Writers: Only the supervisor: internal/runner/confine_detach_linux.go:885, :905, :967, :980, :1004. pruneConfineDetachStore deletes terminal records older than retention (:748-808). Readers in three packages: runner (status, log, input), internal/daemon/confine_wait.go:254-278 and :309, cmd/aira/confine_wait.go:91.
- Validation: Writes are closure assignments to a struct, not validated transitions. Redundant encodings allow illegal records: Phase=finished without Terminal (read as an unrecognised phase), Terminal without Exit or ErrorCode (handled as outcome-unknown, confine_detach.go:218-222), timestamps that disagree with Phase. There is no phase for the interval between child exit and the terminal write, during which the lease is already released (confine_linux.go:1929) and the record still says running. No phase for a stop in progress.
- Crash or restart: Supervisor SIGKILL or a signal while queued (default disposition before confine_linux.go:1334): record stays non-terminal and reads outcome-unknown for ever; nobody finalises it, and the job may still be running. A lost running write leaves 'admitting' while the job runs (accepted and logged). SIGHUP is ignored (:843).
- Tests: confine_detach_test.go (table over the classifier, the cleanest tests in the area), confine_detach_linux_test.go (2,104 lines: terminalize on every path, panic, rename hook), confine_summary_detach_linux_test.go.
- Overlaps: A second, coarser copy of the Attempt lifecycle. Disagrees with the daemon lease (released before terminal), with the run ledger (written before terminal, and absent for launch failures), and with the cgroup (may be populated while the record says outcome-unknown).
- Hierarchy: Projection of the Job machine; read by wait, log, input and status.
- Explains findings: `runner-confine/no-signal-handling-before-admission`, `honesty-errors/wait-settle-races-run-report`, `daemon-lifecycle/confine-wait-not-restart-safe`, `runner-confine/detach-split-streams`, `runner-confine/supervisor-death-orphans-job`
- Should be: **derive**. Keep the file and the read-side classifier. Stop writing it by hand: the record becomes the Attempt machine's transition observer persisted atomically, so its phases are the machine's phases (adding stopping and reaped) and Terminal/Exit/ErrorCode are the machine's Outcome. One phase field, no separate Terminal bool. The terminal write happens before the lease is released, or the release carries the outcome. A supervisor-lost terminal is written by the daemon when it kills an orphaned scope.

### job-client/12: Detach launch handshake (launcher and supervisor)

- Governs: Whether a detached supervisor is allowed to proceed past the launch gate, and what the launcher may tell the user.
- Today: implicit; spans packages: yes
- States: control file written; supervisor spawned; ready received | error received | timed out (10 s) | pipe closed; handle printed; acknowledged | abandoned; supervisor: proceeds to admission | cancels with U_CONFINE_DETACH_CANCELLED
- Transitions: Launcher: LaunchConfineDetached (confine_detach_linux.go:74-203) then the CLI prints the handle and calls Acknowledge (cmd/aira/main.go:2050-2094). Supervisor: consumes the control file (:831), reports errors through detachSignal until the single send is used, sends ready from BeforeAdmit and blocks on the ack byte (:977-994).
- State lives in: A control file in the state dir, two pipes (ready, ack), detachSignal.sent (detach_protocol.go:10-14), the launcher's acknowledged bool (:181), the supervisor's terminalWritten bool (:892).
- Writers: internal/runner/confine_detach_linux.go, internal/runner/detach_protocol.go, internal/runner/detach_control.go, cmd/aira/main.go:2076-2092 (the acknowledge decision is made in the CLI).
- Validation: By construction only: single-use send, single-use ack, EOF on the ack pipe means abandon. A launcher that dies after reading ready and before acking makes the supervisor cancel, which is the intended fail-closed edge.
- Crash or restart: Launcher crash: supervisor cancels before admission. Supervisor crash before ready: launcher reports E_CONFINE_DETACH_FAILED; the control file is removed unconditionally (:100).
- Tests: confine_detach_linux_test.go and cmd/aira/confine_detach_test.go cover unacknowledged, timeout, error-code pass-through.
- Overlaps: The ready message repeats slice, cap and supervisor pid that the record also holds. Shares spawnDetachedShim and detach_control with the removed `run --detach`.
- Hierarchy: Launcher side is its own small machine; supervisor side is the Job machine's launch-gate edge.
- Explains findings: `runner-confine/run-residue-and-history-comments`
- Should be: **keep**. Keep the protocol. Give the launcher side a five-state type in confine_detach_linux.go (Spawned, Ready, Failed, Acked, Abandoned) and make the supervisor side the Job machine's LaunchGate transition, so sent/acknowledged/terminalWritten booleans go away. Move the acknowledge call out of cmd/aira into the runner function that owns the handshake.

### job-client/13: End-of-job observation (wait, log follow, status, list and kill from outside)

- Governs: How another process learns a job's phase and outcome: `confine --wait`, `confine-log --follow`, `--status`, `--list`, and `--kill`'s view of whether there is something to kill.
- Today: implicit; spans packages: yes
- States: no match; active in queue or granted; released, settling (250 ms); finished with report; finished from detach record; cancelled in queue; outcome-unknown; timeout; daemon stopping; kill's view: queued | mid-launch (no dir) | nothing to kill yet (empty dir) | running | empty with dead supervisor
- Transitions: Daemon waiter loop (internal/daemon/confine_wait.go:280-455): resolve the selector against active leases, the detach store and an in-memory recent-runs map, subscribe, then react to report / cancelled / released events with a settle timer. Client: one long exchange, with a detach-record fallback only on transport error (cmd/aira/confine_wait.go:88-117). Log follow: a separate implementation that polls the record with a pidfd and a back-off (confine_log_linux.go:62-272). Kill: re-derives launch phase from queue membership, directory existence, populated bit and supervisor liveness (internal/daemon/confine_kill_queued.go:190-234, confine_manage_linux.go:819-878).
- State lives in: Daemon memory: scopeWaiters, recentScopeRuns (lost on restart), cancelledScopes; the lease queue; record.json files; cgroup directories; the settle timer.
- Writers: internal/daemon/confine_wait.go, internal/daemon/confine_kill_queued.go, cmd/aira/confine_wait.go, internal/runner/confine_wait.go (result builders), internal/runner/confine_log_linux.go, internal/runner/confine_manage_linux.go: three packages.
- Validation: No. The result's State field reuses ConfineDetachState for jobs that were never detached; a never-ran ledger row and a job cancelled in the queue are both returned as state=finished (confine_wait.go:131-139 in runner, :471-481 in daemon). PeakRSS falls back to single-process maxrss (runner/confine_wait.go:140-146). The command's own exit status is 0 for any state except outcome-unknown.
- Crash or restart: Daemon restart: every waiter gets E_DAEMON_UNAVAILABLE with no reconnect; recent-runs is empty afterwards, so a foreground job that finished just before reads as not found. Log follow is unaffected because it never uses the daemon.
- Tests: internal/daemon/confine_wait_test.go, cmd/aira/confine_wait_test.go (pins exit 0 with ExitCode=1 at :56 and :77-79), confine_wait_test.go, confine_wait_diagnosis_linux_test.go, confine_log_input_linux_test.go, confine_manage_linux_test.go.
- Overlaps: Four sources each answer 'has it ended and how' (lease, record, recent-runs, cancelled set) and the loop arbitrates among them with a timer. Two independent end-waiters exist (daemon events and pidfd polling). `--kill` and `--list` each classify launch phase from the outside again.
- Hierarchy: Readers only; should sit entirely below the Job machine's published state.
- Explains findings: `honesty-errors/wait-exit-zero-on-failed-job`, `daemon-lifecycle/confine-wait-not-restart-safe`, `honesty-errors/wait-settle-races-run-report`, `honesty-errors/wait-result-conflates-measures`, `runner-confine/kill-verb-unattributed`, `tui-top-board/top-poll-cost-and-tmux-fork`
- Should be: **derive**. No machine of its own. One resolver function maps (published job state) to a wait result; the published state is the Attempt machine's phase and Outcome, delivered by one event (lease release carrying the outcome for foreground jobs, the record for detached ones). That deletes the settle timer, finalizeWaitAfterRelease's unknown path, the recent-runs/cancelled reconciliation and one of the two end-waiters. `--wait` exits with the job's own status. The client retries across a daemon restart. `--kill` asks the lease machine for the phase instead of inferring it from the cgroup.

### job-client/14: Stream capture and stdin conduit

- Governs: Where the job's stdout/stderr go and when capture is complete; and the optional stdin socket of a detached job.
- Today: implicit; spans packages: no
- States: output: direct file | piped through supervisor copier; output: open | drained | abandoned; capture complete = finished and not truncated; stdin plane: not requested; prepared (socket bound, not serving); serving, free (0); claimed by one client (1); permanently closed (2)
- Transitions: Output, real path: stderr is always wrapped in confineLockedWriter (confine_linux.go:1225), so os/exec makes a pipe and cmd.Wait joins the copier; stdout is passed as given. Shim path: shimChildStream passes files through or owns an abandonable pipe (confine_shim_linux.go:713-742). Detached: two files per job (confine_detach_linux.go:973). Stdin: prepareRunInputPlane before launch (:950), serve() only from OnPlaced (:1019), acceptLoop CAS 0->1, handle returns 1->0, closeInput/closeTerminal store 2 (run_input_server_linux.go:133-270). Client is gated on record state == running and InputSocket set (confine_input.go:64-88).
- State lives in: File descriptors and copier goroutines; runInputPlane.state atomic.Int32 with bare integers 0/1/2 (run_input_server_linux.go:37); record.StdinConnect and record.InputSocket; the socket file under the runtime dir.
- Writers: internal/runner/confine_linux.go, confine_shim_linux.go, confine_detach_linux.go, run_input_server_linux.go, confine_input_linux.go, confine_log_linux.go (one package, six files).
- Validation: Stdin plane: CAS-guarded but unnamed integers; closed is terminal. Output: nothing. The real path cannot leave the Running phase while any process still holds the stderr pipe, because Wait blocks on the copier before teardown runs; the shim path fixed this for itself and a comment there says the real path does not need it.
- Crash or restart: Supervisor death breaks the stderr pipe (the job gets EPIPE or SIGPIPE on its next write), which is what incidentally ends some orphaned jobs; stdout to a file is unaffected. The input socket file outlives a killed supervisor; the record still names it.
- Tests: run_input_server_linux_test.go, run_input_hello_race_linux_test.go, confine_log_input_linux_test.go, confine_input_test.go, captured_output_test.go, confine_trailer_newline_linux_test.go. The real-cgroup straggler tests close fds 1 and 2 first, so the blocked-Wait case is untested.
- Overlaps: 'The child has exited' is observed by cmd.Wait only after stream EOF, so stream state and process state are fused. Log completeness is derived from the detach status again (confine_log.go:86-92). The stdin plane's readiness duplicates the record's running phase.
- Hierarchy: Child resources of the Attempt machine; the stdin plane is a small machine of its own.
- Explains findings: `runner-confine/stderr-pipe-blocks-wait`, `runner-confine/detach-split-streams`, `runner-confine/supervisor-death-orphans-job`
- Should be: **make-explicit**. Output: one stream helper for both backends (the shimChildStream shape), so child exit is observed independently of stream EOF and the Attempt machine has a separate bounded Draining step; delete confineLockedWriter. Stdin plane: name the three states and keep it in its one file; open and close it from Attempt transitions (Placed opens, terminal closes) instead of from callbacks in the detach supervisor.

Left out by the reader: Not written up as separate machines:
- `--list` row (ConfineRecord: Pending, Populated, SubtreePopulated, SupervisorLive; internal/runner/confine_manage.go:146) and the orphan-scope reaper's classification of a scope from outside; partly covered under end-of-job observation.
- CPU-weight decay goroutine (armed, stepping, stopped; fail-open; confine_linux.go:2799) and the anon-memory sampler (confine_linux.go:3524).
- Install-mode record selecting real or ci-shim (internal/runner/confine_mode.go, read once per process).
- Summary-file descriptor lifecycle (opened before launch, appended after, `summary-file=unwritten`; confine.go:1048-1128).
- Detach store pruning with its marker file (confine_detach_linux.go:748-808).
- Exclusive facet (granted, lost, unevaluated) beyond what the lease keeper entry says; the `aira drain` hold built on it (cmd/aira/main.go:1960-2050).
- Nested confines: the parent link is only the environment variables AIRA_CONFINE_SCOPE_ID and AIRA_CONFINE_EXCLUSIVE (confine_linux.go:2455-2516, cmd/aira/confine_nested.go); a nested job is a sibling scope with no lifecycle tie to its parent, which is why killing the outer job orphans the inner one.
- Admission-wait progress ticker and queue-position probe (confine_queue_position_linux.go).
- Container plan (docker/podman injection), `confine-reserve` sub-reservations, aitest worker scopes and the worker-admit broker, oom-steer, confine budget/stats/dump: other areas or no lifecycle.
- Daemon-side lease, queue, fail-fast latch and run-ledger row: referenced only where they overlap.

No PTY handling exists in the confine path (no ptmx/openpty/Setctty in internal or cmd); the "pane" code only reads tmux pane names for `--list`.

Limits of this study: read-only, nothing was run. The attempt-2-never-ran `ran=no` case, the two never-ran exit-code tables disagreeing, and the missing ledger row for launch failures after admission are read from code and not reproduced. Line numbers are from master at 00cab685.

## admission-lease

Intended stack for this area, as the reader saw it: Daemon lifecycle (other area): starting -> serving -> stopping. It owns the immutable AdmissionPolicy (config, resolved once) and hands 'recovering' and 'closing' to the queue.

AdmissionQueue (one per daemon, one lock, one package; today internal/daemon, 13 files reach into it):
  1. QueueGate: explicit value per pass (closing > fail-fast tripped > slice unreadable > recovering > exclusive-held > exclusive-draining > open). Exclusive stays a derived view of leases.
  2. Lease (the ONE explicit machine, one file): absent -> queued -> granted -> released; queued -> rejected{timeout|failfast|cancelled} -> released; absent -> granted by Establish (restart re-declare). Sub-states of this one machine, changed only through its methods:
       - kind (job | worker | sub-reservation | service), fixed at creation;
       - holder/anchor (one holder machine shared by admit, worker-admit and re-declare);
       - booking {cap, booked RAM, CPU slots} with one SetBooking(cause) transition (manual resize, auto-resize, re-anchor are causes, not separate writers);
       - post-grant ramp (ramping -> steady) for RAM and VRAM;
       - push mark (queued only).
     Child machine: WorkerScope (absent -> live -> removed) for kind=worker.
  3. Pure per-pass functions over leases, no stored state: Order(leases, tiers, now); HeadProtection(head, remaining budget), computed once and shared; Lane eligibility and occupancy.
  4. Independent capacity gauges composed by the evaluator through read-only APIs, each a typed reading (Unevaluated | Fresh | Held | Stale): RAM ceiling (static slice limit + dynamic controller), CPU ceiling (constant), VRAM gauge.
SessionTierTable: independent persisted table (keep as is).
JobOutcome: one durable record per scope id owned outside admission (runner job record); the lease emits Released into it and --wait reads it.

Should not exist: the `accounted` flag; the outcome string as state; charge==0 sentinel, grantCharge/discountable/autoResized flags; three copies of the hold-and-release handler; lease kind inferred from name prefix or frame shape; fastClass provisional/proven; the freeze hold phase as state without behaviour; pin-charge 'observe'; the test-fixture ramp class in production code; recentScopeRuns and the cancel tombstone map as separate outcome stores; admitRegistryMu as a second lock level; freezeHolderSeq and the lane 'reference' as second copies of the head.

### admission-lease/1: Admission lease lifecycle (admitWaiter.state)

- Governs: One admission request/lease per job, worker or sub-reservation on the one slice queue: whether it is waiting, holds capacity, was refused, or is gone. Purpose: the ledger (outstanding RAM/CPU/VRAM) is the sum over granted leases.
- Today: explicit-leaky; spans packages: no
- States: (absent); queued; granted (outcome string: immediate | waited; re-established leases reuse 'immediate'); rejected (outcome string: saturated=timeout | failfast | cancelled); released; implicit sub-states: granted-but-grant-frame-not-yet-written; granted-but-scope-not-launched (found only by probing the cgroup, confine_manage.go:489-490); granted-with-stale-but-open connection (stale-lease sweep, confine_reaper.go:182-223)
- Transitions: absent->queued: enqueueAdmitInternal literal admit.go:2830. absent->granted (restart re-declare, skips all ceiling gates): admit.go:2761-2806 via newEstablishedWaiter admit.go:2498-2511. queued->granted: grantWaiterLocked admit.go:3282-3307, called from evaluator admit.go:3036 and lane pre-pass small_lane.go:200. queued->rejected: timeout admit.go:3463-3474 (non-blocking or exclusive deadline), fail-fast admit.go:2881-2890, operator cancel confine_kill_queued.go:227-230. any->released: releaseAdmitWaiterLocked admit.go:3558-3594, reached from anchored EOF (admit.go:3498), operator kill (confine_manage.go:106-124), stale sweep (confine_reaper.go:283-297), handler return on daemon stop. granted->granted re-anchor SET rewrites reserve/charge/cpu/vram/anchor: admit.go:2741-2752.
- State lives in: In memory only: admitWaiter.state + accounted + outcome + grantedCh + grantedAt + anchor + membership of queue.waiters (admit.go:190-410, 952-955). Derived caches queue.outstanding/cpuOutstanding/vramOutstanding/outstandingJobs/supervisorJobs written only by rederiveLedgerLocked (admit.go:472-488).
- Writers: State is assigned at 7 sites in 2 files: admit.go:2503, 2830, 2886, 3296, 3469, 3580 and confine_kill_queued.go:227; small_lane.go:200 triggers a grant. grantedCh is closed by hand at each of the reject/grant sites. One package. Readers: 13 non-test files compare waiter.state directly (admit.go 36 sites, small_lane.go 3, confine_manage.go 3, auto_resize.go, ci_dump.go, confine_front.go, confine_kill_queued.go, confine_reaper.go, confine_resize.go, confine_wait.go, confine_failfast.go, oomsteer.go, testing_seams.go), each taking queue.mu itself.
- Validation: No. There is no transition function; each writer hand-checks its own precondition (e.g. admit.go:3465, confine_kill_queued.go:205-208). Representable illegal states: granted && !accounted (accounted is set only together with granted, admit.go:3296-3298, yet 18 of 36 granted predicates test it and 18 do not); rejected with outcome '' or 'immediate'; granted with grantedCh open; released but still in queue.waiters. The CAUTION at admit.go:2447-2455 documents two different 'live' predicates (!= released vs == granted) that callers must pick between by hand. Release has three wrappers with different side effects: releaseAdmitWaiter and releaseAdmitWaiterAnchored notify --wait subscribers (admit.go:3482, 3504); the stale-sweep discharge does not (confine_reaper.go:293-297).
- Crash or restart: Nothing is persisted. Daemon restart: ledger starts empty; granted survivors re-declare inside a 2 s freeze and are re-established as granted at grantedAt=now with full-cap booking; queued waiters reconnect and re-enqueue with a new seq, losing position, push mark and head budget; cancelled-scope tombstones are forgotten. A handler panic while holding queue.mu is swallowed by recover and wedges every later admit. Shutdown: handlers release on stopping while the evaluator keeps granting.
- Tests: Incidental only. No transition-table test. Behaviour tests exist (admit_test.go, admit_anchor_test.go incl. TestSETGatesOnGrantedNotRejected and TestReconnectRaceBothLockOrders, confine_kill_queued_test.go race tests, admit_release_e2e_test.go) but tests build 214 admitWaiter literals and 36 test files set or read state fields directly, so any representation change breaks them.
- Overlaps: 'Job is running' is also held by the runner supervisor process, the scope cgroup directory, the detach record file, the confine_runs row and the daemon's recentScopeRuns map. Disagreements observed in code and findings: lease granted but scope absent ('not launched'); lease released while scope still populated (supervisor returns after 2 s); supervisor dead, job alive, no lease (orphan); lease held 15-20 min after the job ended (stale sweep).
- Hierarchy: Child of the admission queue. Parent of: booking, holder/anchor, CPU slots, VRAM/RAM ramp marks, push mark, lane class, lease kind. Exclusive drain/hold is a derived view over it.
- Explains findings: `daemon-lifecycle/recover-swallows-panic-wedges-admission`, `daemon-lifecycle/shutdown-evaluator-grants-during-drain`, `admission-core/restart-brownout`, `runner-confine/lease-released-before-scope-empty`, `watchdog-killers/orphan-populated-scope`, `watchdog-killers/stale-lease-unexplained`, `test-quality/daemon-tests-whitebox`, `arch-layering/god-objects`, `daemon-lifecycle/admit-registry-mutex-vestigial`
- Should be: **make-explicit**. One Lease type in one file with unexported state and the only transition methods: Enqueue, Establish, Grant, Reject(reason enum), Reanchor, Release(cause enum). Delete `accounted`; replace the outcome string with typed grant-kind and reject-reason; close grantedCh and re-derive the ledger inside the transitions; one notify hook on Release so every release path tells --wait. Readers get query methods (IsQueued, HoldsCapacity) instead of comparing the field. Drop admitRegistryMu (one queue, one lock).

### admission-lease/2: Lease booking (charge vs cap)

- Governs: How many RAM bytes a granted lease counts for in the ledger (booking), as distinct from its hard cap (reserve = scope memory.max). Purpose: overbooking.
- Today: implicit; spans packages: no
- States: booked-at-cap (charge==0 sentinel); pin-discounted at grant (flat factor, or 1.25 x clean anon history); history-booked at grant (unpinned, clean anon peak); worker (always at estimate, never discounted); manually lowered (confine --resize); auto-decayed (autoResized=true); auto-rebounded; reset to grant-time booking by a live re-anchor; re-established after restart (full cap); time-derived overlay: ramping (first 20 s counted at 100%, three ramp classes incl. a test-fixture class) -> steady (max(liveAnon+ramp, 0.75 x bookings))
- Transitions: Set at enqueue: admitBookingFor pin_charge.go:89-139 -> bookingField -> admit.go:2829-2830 (charge and grantCharge). Lower by operator: confine_resize.go:144. Decay: auto_resize.go:366-367 (needs age >= 3 min, not worker/sub-reservation/exclusive). Rebound: auto_resize.go:344 (only if autoResized). Re-anchor reset: reAnchorBooking admit.go:3207-3215 applied at admit.go:2744. Restart: newEstablishedWaiter sets no charge (admit.go:2498-2511). Ramp classes computed in effectiveRampLocked admit.go:3137-3193 from grantedAt/ramGrantSet/ramGrantFloor.
- State lives in: admitWaiter.charge, grantCharge, discountable, autoResized, maxObservedAnon, reserve, ramGrantSet, ramGrantFloor, grantedAt (admit.go:191-216). Encoding: charge 0 means 'equals reserve'; charge >= reserve is silently ignored by ledgerCharge (admit.go:453-461).
- Writers: 5 write sites in 3 files: admit.go:2830 (enqueue), admit.go:2741-2744 (re-anchor), confine_resize.go:144, auto_resize.go:344 and 366-367. One package. The 20 s ramp marks are written in grantWaiterLocked admit.go:3288-3293.
- Validation: Only by the read-side clamp in ledgerCharge. Writers do not know about each other: a manual resize is never rebounded (rebound requires autoResized, auto_resize.go:338) but can be decayed further; a re-anchor drops a resize yet leaves autoResized=true; a restart discards every booking. Illegal/odd states representable: autoResized with charge back at grantCharge; charge > reserve; grantedAt zero treated as a production ramp class ('fixtureRAM', admit.go:3113-3120, 3254-3265) that exists only for hand-built test waiters. A source-grep guard test (admit_pin_charge_guard_test.go) is what keeps direct reads of reserve out, not the type.
- Crash or restart: Lost. The re-declare frame carries the cap only (redeclareCharge redeclare_frame.go:46-63 has no booking), so after any daemon restart every survivor is booked at full cap, counted as uncertain ramp for 20 s, and the 0.75 floor can exceed the ceiling until decay (3 min) or worker exit.
- Tests: Per-writer tests: admit_ledger_charge_test.go, admit_pin_charge_test.go, auto_resize_test.go (TestAutoResizeRAMDecayGuardsHysteresisObserveAndRebound), confine_resize_test.go (11 tests incl. TestConfineResizeIsDroppedByAReDeclare, TestConfineResizeRacesReleaseAndGrant). No test found that interleaves manual resize with auto-resize (searched by test name only).
- Overlaps: The same number is echoed on the wire (admitGrantCharge pin_charge.go:158-166) and reported back by the client into confine_runs.booked_bytes; the cap is separately written by the client to the scope's memory.max and re-sent in the re-declare frame. After a resize the daemon's booking, the client's remembered charge and the run row can differ. Pin-charge mode and auto-resize mode both decide the booking.
- Hierarchy: Sub-state of a granted lease. Feeds the ledger cache, the head bypass budget (admit.go:683-688) and lane eligibility/occupancy (small_lane.go:70-73, 104-110).
- Explains findings: `admission-core/booking-stack-collapse`, `admission-core/model-contradicts-specs`, `admission-core/restart-brownout`, `admission-core/worker-bookings-exempt`, `admission-core/stale-design-comments`, `capability-product/reservation-waste`, `simplify-challenge/admission-worst-case-ledger`, `operational-evidence/queue-wait-dominant`
- Should be: **merge**. Merge into the Lease machine as one value {cap, booked, basis} with a single SetBooking(cause, bytes) transition that enforces 1 MiB <= booked <= cap and records the cause; no sentinel zero, no autoResized/discountable/grantCharge flags; carry booked in the re-declare frame or re-derive it from scope anon at establish. Design alternative that deletes this machine: one configured factor on caps (finding booking-stack-collapse), which needs a replay first. Remove the test-fixture ramp class from production code.

### admission-lease/3: Lease holder: connection handlers and re-declare (anchor)

- Governs: Which client connection currently owns a lease and what its handler goroutine does next. Purpose: release-on-EOF, and survive a daemon restart by re-declaring.
- Today: implicit; spans packages: yes
- States: slot held, validating; enqueued, waiting (select on grant / deadline / stopping / peer EOF); granted, slot released, grant frame being written; holding (blocked on peer EOF or stopping); rejected, replying; released; re-declare variant: frame decoded -> set-or-established -> ack sent -> holding -> released (-> worker scope kill); anchor: this conn | superseded by a newer conn (its later EOF is a no-op)
- Transitions: Encoded as goroutine position plus local booleans in three copies: admitConnection admit.go:2141-2437 (slotReleased, alreadyGranted, released), workerAdmitConnection worker_admit.go:304-599 (slotReleased, released, discharged), serveReDeclare server.go:1214-1350 (released, discharged). Anchor set/overwritten only by anchorLeaseLocked admit.go:2481-2485, called at admit.go:2747, 2795, 2836. Release is compare-and-release on conn identity: admit.go:3529-3541.
- State lives in: Goroutine stacks; admitWaiter.anchor/clientPID/processStartTick (admit.go:392-394); the socket; Server.admitSlots semaphore (server.go:124); client-side keeper state in the runner (other area).
- Writers: admit.go, worker_admit.go, server.go. One package on the daemon side; the peer half (lease keeper, worker relay) is in internal/runner.
- Validation: Compare-and-release is the one real guard and it is sound for the reconnect race. Otherwise unvalidated: the wait select does not prioritise stopping over a simultaneous grant (admit.go:2340-2348); a re-declare may re-anchor ANY granted lease from any same-uid peer and overwrite its reserve/cpu/vram (admit.go:2692-2752) with no owner check or audit; an absent-lease establish skips ceiling and waiter-count gates (admit.go:2761-2806). 'released' exists twice: the handler's local flag and waiter.state.
- Crash or restart: Client death: EOF releases the lease at once, even if the job's processes are still resident. Daemon stop: every handler returns on stopping and discharges; evaluator still runs. Daemon restart: survivors' keepers reconnect and re-declare within the 2 s freeze; a late re-declare lands after new grants (accepted over-admit). A queued client reconnects into a fresh position; a protocol bump refuses it terminally.
- Tests: Behaviour-level and fairly thorough per copy: admit_anchor_test.go (9), redeclare_handler_test.go (10), worker_scope_kill_test.go (4), restart_freeze_test.go (4). Nothing tests that the three copies behave the same.
- Overlaps: Three implementations of the same hold-and-release phase machine; the admit-slot flag is a fourth piece of the same lifecycle. The runner's keeper holds the mirror state ('I hold a grant') on the client.
- Hierarchy: Sub-state of the lease (its holder). Contained by the daemon connection lifecycle.
- Explains findings: `security/ardr-redeclare-takeover`, `daemon-lifecycle/shutdown-evaluator-grants-during-drain`, `daemon-lifecycle/global-proto-exact-match-kills-queued-and-suites`, `daemon-lifecycle/stale-version-and-ardr-docs`, `runner-confine/lease-released-before-scope-empty`, `runner-aitest/legacy-admit-relay`
- Should be: **merge**. One explicit holder machine (on the pattern of WaitExchangeSM in msg_wait_sm.go) used by all three entry points: states admitting/waiting/granted/holding/released, with stop and peer-EOF given priority over a coincident grant. The anchor becomes a field changed only by Lease.Reanchor. Re-declare must prove it is the original holder (a token returned in the grant), which closes the takeover finding by construction.

### admission-lease/4: Worker claim and daemon-created worker scope

- Governs: An aitest worker's lease plus the cgroup scope the daemon itself creates and later kills for it. Purpose: per-worker memory cap and kill-on-relay-death.
- Today: implicit; spans packages: yes
- States: probe (non-blocking, holds nothing); claim queued; granted, scope being created; scope live, lease held; create failed -> released (terminal denial); relay EOF -> discharged -> scope killed and removed; relay EOF but not the anchor -> nothing; daemon stopping -> held scope left alive; after restart: re-declared worker (kill keyed on frame shape)
- Transitions: workerAdmitConnection: probe return worker_admit.go:373-379; mint scope id 421-456; enqueue 477; wait 503-509; create scope after grant 545-565; reply 566-571; hold and kill-on-EOF 575-598. Re-declared worker kill: server.go:1331-1348. Kill itself: killWorkerScope server.go:1201-1212 -> runner.KillAndRemoveWorkerScope.
- State lives in: The lease (above); the kernel cgroup directory under the slice; counters Server.workerScopeSeq / shimWorkerSeq; local `discharged` flag; the aitest supervisor's own worker table (Python, other area).
- Writers: worker_admit.go, server.go (daemon); runner.CreateWorkerScope / KillAndRemoveWorkerScope (internal/runner); the aitest supervisor also removes the scope itself (comment server.go:1196-1200); the orphan-scope reaper removes empty leftovers. More than one package and more than one process.
- Validation: No. 'This lease is a worker' is inferred four different ways: which handler ran; parentScopeID != '' (admit.go:506-508); scope-name prefix IsAitestWorkerScopeName (auto_resize.go:259-260, confine_front.go:73-75, confine_resize.go:110); and frame shape scopeID && parentScopeID (server.go:1336). They disagree for confine-reserve sub-reservations (parent set, no scope) and for a forged re-declare, which makes the daemon cgroup.kill an ordinary job's scope. Worker bookings are excluded from every discount (pin_charge.go:102, 121; auto_resize.go:356; confine_resize.go:110-116).
- Crash or restart: Daemon restart never kills workers (stopping gate re-checked, worker_admit.go:588-595); they re-declare at full estimate. Daemon death between grant and scope creation: client sees EOF, no scope. Death between discharge and kill: a populated scope with no lease remains; the reaper only removes empty scopes.
- Tests: worker_scope_kill_test.go (4 tests, all three kill gates), worker_admit_test.go, worker_admit_outcome_test.go, worker_admit_exclusive_test.go. Real-cgroup variants skip unless AIRA_REAL_* is set.
- Overlaps: Scope existence is recorded by the lease, the kernel and the aitest supervisor; both the daemon and the supervisor delete it (race tolerated by ENOENT handling). Lease kind overlaps with the scope-name convention.
- Hierarchy: A worker lease is a Lease of kind=worker; the worker scope is its child. Contained by the parent suite's lease only by naming (parentScopeID), not structurally.
- Explains findings: `admission-core/worker-bookings-exempt`, `security/ardr-redeclare-takeover`, `watchdog-killers/orphan-populated-scope`, `runner-aitest/legacy-admit-relay`, `runner-aitest/confine-reserve-orphan-verb`, `deps-portability/gates-skip-real-cgroup`
- Should be: **make-explicit**. Give Lease an explicit kind (job | worker | sub-reservation | service) fixed at creation, and make the worker scope a small child machine (absent -> live -> removed) owned by one file, driven by Lease.Release(cause). The kill decision reads lease.kind, never the frame shape or the name prefix. One owner for scope removal (the daemon), with the supervisor only asking.

### admission-lease/5: Queue order inputs: push mark, job priority, aging, fair share

- Governs: The order in which queued leases are evaluated each pass.
- Today: implicit; spans packages: no
- States: normal; high (launch-time, immutable); pushed (pushSeq > 0; re-push moves to front again; no un-push); aged: promoted one tier per 20 min (derived from enqueued time); fair-share round (derived from owner's active CPU weight and queue depth)
- Transitions: normal|high -> pushed: pushQueuedConfineLocked confine_front.go:127-129 (queued, job-level, owner check). Everything else is recomputed per pass by admitOrderLocked admit.go:554-597, sortBucketFairShare 605-658, admitAgeSteps 533-538.
- State lives in: admitWaiter.pushSeq, high, enqueued, seq; queue.seq (shared counter for arrival and push); session tier table (separate machine).
- Writers: pushSeq: confine_front.go:129 only. high: enqueue literal admit.go:2830. One package.
- Validation: Push is validated (queued only, not a sub-reservation, ownership via caller-declared owner). The result is not bounded: a pushed head that does not fit holds every contending job-level waiter with no budget or backstop (admit.go:3017-3019, comment admit.go:1014-1015), ended only by a kill. pushSeq left on a granted waiter is inert residue.
- Crash or restart: Push and aging are lost on restart or client reconnect (new enqueue time and seq); `high` is re-sent by the client and survives.
- Tests: Order-level and good: admit_queue_order_test.go (20), admit_priority_test.go, admit_wp6_sched_test.go, session_tiers_test.go T1-T10.
- Overlaps: The order is computed by the evaluator and again by the listing snapshot (admitSliceSnapshotFor, admit.go:1575 onward) so the reported position can be one pass stale; the lane pre-pass and the head rule each pick 'the waiter being protected' from the same order with different predicates (see head protection).
- Hierarchy: Push mark and priority are fields of a queued lease; the order is a pure function over leases + tier table + clock.
- Explains findings: `security/ownership-controls-are-advisory`, `tui-top-board/top-mutation-policy-inconsistent`, `admission-core/booking-stack-collapse`
- Should be: **derive**. No machine of its own. Order = pure function Order(leases, tiers, now) in one file; push becomes Lease.Push() valid only in queued; pushed heads get the same bounded protection as any head.

### admission-lease/6: Session tier table

- Governs: Per-session (owner string) admission tier and the table's own load state.
- Today: explicit-clean; spans packages: no
- States: table: unevaluated (nil: shim mode, failed load, no Serve); table: loaded; per owner: medium (no row); high; low
- Transitions: Load once at start: loadSessionTiers session_tiers.go:127-155. Set: setSessionTier 174-219 (copy, apply, cap check, store write, then publish pointer, then kick queue). No delete other than set-to-medium.
- State lives in: SQLite table confine_session_tiers (confine DB) and Server.tiers atomic pointer to an immutable map (server.go:148), serialised by tiersMu.
- Writers: session_tiers.go only (plus the store method it calls).
- Validation: Yes for values (typed enum, parse, cap, whole-load failure on a bad row). Caller identity is not checked: any client may set any session's tier. Store-then-publish has a documented gap: a write that times out after committing leaves the store ahead of memory until the next set or restart (session_tiers.go:76-80).
- Crash or restart: Persisted; reloaded at start. A failed load leaves tiers unevaluated (ordered as no marks, sets refused) until restart.
- Tests: session_tiers_test.go (20+ numbered cases incl. setter refusals, cap, nil table), session_tiers_served_test.go. Transition-level for the setter.
- Overlaps: None for the stored fact. Its effect overlaps with --priority high and push in the order function.
- Hierarchy: Independent resource read by the order function; not part of the lease.
- Explains findings: `security/ownership-controls-are-advisory`, `tui-top-board/top-mutation-policy-inconsistent`
- Should be: **keep**. Keep as is; it is the cleanest machine in the area and a model for the gauges (unevaluated vs loaded). Add an authenticated caller if tiers are meant to be owner-only.

### admission-lease/7: Head protection: head selection, bypass budget, fairness freeze

- Governs: The first queued job-level waiter that cannot be granted, and how much later work may be admitted past it.
- Today: explicit-leaky; spans packages: no
- States: no head; head, budget remaining (bypassed < booking/2); head, budget spent -> hold armed (freezeArmedAt set); one yield pass after a completed hold; pushed head (absolute hold, reported 'pushed'); disabled (max hold <= 0, reported 'disabled')
- Transitions: Head chosen per pass: admit.go:3065-3069. Budget charge: admit.go:3045. Arm: admit.go:3061-3064. Completed-cycle clear -> yield: admit.go:2948-2952. Drain reset: admit.go:3615-3621. Phase derivation: admitFreezePhaseAt admit.go:1056-1066. Reported phase: admitReportedPhaseLocked admit.go:3092-3104 and admit.go:1576-1579.
- State lives in: queue.freezeArmedAt, freezeHolderSeq, freezeLogged (admit.go:1034-1036); admitWaiter.bypassed (admit.go:320); pass-local variables head and phase.
- Writers: admit.go only (three writes to the anchor, as its comment states).
- Validation: The time derivation is a pure tested function, which is the good part. Leaks: the enum has a yield value the derivation never returns; 'pushed' and 'disabled' are reported as strings outside the enum; the hold phase has no behaviour of its own (the switch at admit.go:3016-3033 has no hold case); the head-aged threshold uses the default constant, not the configured hold (admit.go:3013, small_lane.go:165); grants by the lane pre-pass, by earlier-ordered waiters and by sub-reservations are not charged to the budget.
- Crash or restart: In memory; cleared when the population drains and on restart.
- Tests: admit_freeze_test.go (16, incl. the pure derivation test TestAdmitFreezePhaseAtDerivesTheDutyCycle), admit_test.go:232, admit_single_queue_test.go:43,90.
- Overlaps: 'Which waiter is protected' is decided twice per pass with different predicates: the lane's reference (small_lane.go:153-170, nextRef) and the evaluator's head (admit.go:3065). freezeHolderSeq is a third, diagnostic copy.
- Hierarchy: Queue-level rule over queued leases; sibling of the lane and the gates.
- Explains findings: `admission-core/head-no-terminal-bound`, `admission-core/lane-cap-is-a-rate`, `admission-core/booking-stack-collapse`, `runner-confine/wait-line-volume`
- Should be: **merge**. One HeadProtection computed once per pass (head identity + remaining budget) and handed to both the lane and the main walk, so they cannot disagree. Either delete the freeze anchor and keep the budget alone, or give hold a real effect and a terminal bound; today it is state without behaviour.

### admission-lease/8: Small-job lane

- Governs: Whether a queued job may be granted ahead of the order because it is small and short, and how full the lane is.
- Today: implicit; spans packages: no
- States: lane off | on (config; never on in shim mode); per waiter fastClass: unset | none | provisional | proven; per granted lease: counts as lane occupancy for 60 s after grant, then ages out; diagnostic laneWait: '' | full | kept | pushed
- Transitions: fastClass set once at enqueue (classifyFastWaiter small_lane.go:68-83, assigned admit.go:2835; re-established leases get none, admit.go:2509). Eligibility re-derived each pass (effectiveFastClass small_lane.go:85-95). Grant: small_lane.go:171-209. Occupancy: smallLease/smallLeasesLocked small_lane.go:113-131.
- State lives in: admitWaiter.fastClass, laneKind, laneWait; Server.smallLaneCap/smallLaneJobMax from env; grantedAt for the 60 s window.
- Writers: admit.go:2835 (class), small_lane.go:182-195 (laneWait), small_lane.go:200 (grant). One package.
- Validation: No transition exists: provisional never becomes proven, and no reader distinguishes them (every use is `!= fastNone`, small_lane.go:117, 134-137), so two of the four enum values are dead. laneKind is `signature != ""` although its comment says suite parents are excluded (small_lane.go:65-67 vs admit.go:338-343). The cap bounds grants per minute, not occupancy.
- Crash or restart: Recomputed on re-enqueue; re-established leases are never lane leases.
- Tests: small_lane_test.go (34), small_lane_guard_test.go (source guard that diagnostics are not read by decisions), session_tiers_test.go T6-T7.
- Overlaps: Second grant path beside the main walk (both call grantWaiterLocked); its 'reference' duplicates the head; its occupancy is a second, time-windowed ledger over the same leases.
- Hierarchy: Queue-level rule over leases; should be a pure pre-pass with no stored state.
- Explains findings: `admission-core/lane-cap-is-a-rate`, `spec-docs-sprawl/lane-default-spec-vs-code`, `admission-core/stale-design-comments`, `admission-core/booking-stack-collapse`
- Should be: **derive**. Replace fastClass with one pure predicate evaluated per pass (bool), computed in the lane file; occupancy stays derived. Decide whether the cap is a rate or an occupancy and name it so. Consume the shared HeadProtection instead of its own reference.

### admission-lease/9: Queue admission gate: restart freeze, fail-fast latch, exclusive drain/hold, stopping, unreadable slice

- Governs: Whether the queue may grant anything at all this pass, and to whom.
- Today: implicit; spans packages: no
- States: open; restart-frozen (first 2 s after listen); exclusive draining (a queued exclusive waiter exists); exclusive held (a granted exclusive waiter exists); fail-fast tripped (terminal; shim daemons only); slice memory unreadable (grants nothing, silently); daemon stopping (not consulted by the evaluator)
- Transitions: Restart freeze armed once at listen-ready and expires by clock: reload.go:31-44, timer 52-62. Fail-fast set (never cleared): confine_failfast.go:97. Exclusive: derived each pass from leases, exclusiveGateLocked admit.go:702-718, blocks admit.go:900-929; single-exclusive refusal at enqueue admit.go:2815-2823. Stopping: close(stopping) server.go:734. Precedence is statement order in evaluateAdmitQueue: fail-fast admit.go:2913-2917 and 2939-2942, unreadable 2944-2946, restart freeze 2988-2992, exclusive 2993-3003.
- State lives in: Server.restartFreezeUntilNanos (atomic, server.go:165); sliceQueue.failfastTripped (admit.go:985); Server.stopping channel (server.go:119); exclusive in admitWaiter.exclusive + state; the worker probe reads the freeze separately (worker_admit.go:230).
- Writers: reload.go, confine_failfast.go, server.go, admit.go. One package, four files.
- Validation: Exclusive is derived and cannot be wedged (well argued at admit.go:240-250). The rest is three unrelated variables with no shared type; combinations such as tripped+stopping or frozen+exclusive are resolved only by code order. The unreadable-slice state leaves waiters queued with no blocked reason set (admit.go:2939-2946 clears diagnoses then returns).
- Crash or restart: All in memory. Restart always starts in restart-frozen; fail-fast and exclusive are dropped (exclusive is reported lost to the client).
- Tests: restart_freeze_test.go (4), confine_failfast_test.go (10), admit_exclusive_test.go (19), admit_exclusive_unwedge_test.go, restart_merge_gate_exclusive_linux_test.go.
- Overlaps: The daemon lifecycle (starting/serving/stopping) is the same fact as restart-frozen/stopping, stored separately here. Exclusive 'held' overlaps with the lease it is derived from (correctly, as a view).
- Hierarchy: Property of the queue; parent condition for every lease grant. Exclusive stays a derived view of leases.
- Explains findings: `daemon-lifecycle/shutdown-evaluator-grants-during-drain`, `admission-core/restart-brownout`, `admission-core/booking-stack-collapse`
- Should be: **make-explicit**. One QueueGate value computed at the top of each pass from the daemon lifecycle state and the leases: an enum with fixed precedence (closing > tripped > unreadable > recovering > exclusive-held > exclusive-draining > open) and one reported reason. The stored inputs shrink to the daemon lifecycle state and the fail-fast latch.

### admission-lease/10: Slice RAM ceiling: static limit and dynamic ceiling controller

- Governs: How much RAM the slice may be booked to: the kernel limits on aira.slice and the daemon's in-process pressure throttle.
- Today: explicit-leaky; spans packages: yes
- States: mode: off | observe | enforce (plus self-disabled to off on a refused policy); controller: warming up (unevaluated); unthrottled; throttled, basis machine-reserve; throttled, basis system-pressure; held (last established state, within TTL); expired (unevaluated); static memory.max: readable | unreadable; memory.high: none | set | unevaluated (set even when above memory.max)
- Transitions: One goroutine: evaluateSliceCeiling sliceceiling.go:431-566 (sample, window, publish), hold/expiry sliceCeilingHold 574-604, publish 606-613 and 707-715 (kicks the queue on change). Readers: effective maximum at admit.go:2954-2956 via sliceceiling.go:751-778; raw maximum at admit.go:2231 and 2925; terminal ceiling = max - headroom(1) at admit.go:2247 and admitCeiling 1791-1793; memory.high admit.go:4458-4472.
- State lives in: Goroutine-local sliceCeilingState (sliceceiling.go:173-205); published Server.sliceCeilingState under sliceCeilingMu (server.go:211); kernel files memory.max, memory.high, memory.current, memory.stat; /proc/meminfo; MemTotal read once at daemon start (server.go:641-644); the systemd unit and its drop-ins (install area).
- Writers: sliceceiling.go for the controller (single writer). The static limit is written by `aira install`, by systemd drop-ins and by hand (other area, other package, other process).
- Validation: Controller transitions are in one function, but the state is a string plus Held bool plus Basis string plus Reason, with totality stated only in comments (sliceceiling.go:99-127): Basis while unthrottled, or Held with unevaluated, are representable. The static side is not validated at run time: memory.high above memory.max reads as an ordinary 'set'. Four different 'ceiling' numbers are derived from the same read at different sites.
- Crash or restart: Restart: controller warms up for a full sample window and admission uses the raw maximum meanwhile, at the same time as the ledger is rebuilt by re-declares. A changed slice limit is picked up live each pass; a changed MemTotal or reserve setting needs a daemon restart. The pending slice-limit/WSL RAM change therefore currently exists as disagreeing copies (unit file, drop-in, live cgroup, daemon policy).
- Tests: sliceceiling_test.go (38 tests, state-level incl. hold/expiry), sliceceiling_real_cgroup_linux_test.go (skips by default), admit_single_ceiling_test.go, admit_ceiling_fitted_test.go.
- Overlaps: The configured limit is recorded in the unit file, in drop-ins, in the live cgroup and in what install last verified; the daemon trusts only the live cgroup. The dynamic ceiling and the 0.75 booking floor both reduce the same headroom. Comments claim the throttle never reaches workers, but it does (sub-reservations are evaluated against effectiveMaximum).
- Hierarchy: Independent capacity gauge composed by the evaluator; not part of the lease. Its mode belongs to configuration.
- Explains findings: `admission-core/slice-high-above-max`, `install-release/live-limit-verify-blocks-daemon-upgrade`, `watchdog-killers/slice-effective-config-drift`, `operational-evidence/live-slice-misconfigured`, `admission-core/stale-design-comments`, `performance/slice-path-reresolved-4hz`, `performance/outside-rss-scan-every-2s`
- Should be: **make-explicit**. Keep the controller but make its state one typed value (Unevaluated{reason} | Unthrottled | Throttled{basis}, each optionally Held{since}) so illegal combinations cannot be built. Add one RamCeiling reading per pass that returns all derived figures together (raw max, terminal ceiling, effective max, high with an 'ineffective' state) so every consumer sees the same snapshot, and have the daemon report when the live limits differ from the installed ones.

### admission-lease/11: CPU slot booking and idle downgrade

- Governs: How many CPU slots a lease counts for, including the background downgrade of idle jobs to zero.
- Today: implicit; spans packages: no
- States: booked n (history P80 or declared, minimum 1); idle-tracked (idleSince set, under 2 min); downgraded (cpu=0, baseCPU=n); rebounded (cpu=baseCPU); ceiling: constant slots-per-core x cores
- Transitions: Set at request: resolveAdmitCPU admit.go:1846-1880, admit.go:2161. Overwritten by re-anchor: admit.go:2745. Downgrade: auto_resize.go:400-409. Rebound: auto_resize.go:382-393 (no fit check). Idle tracking: auto_resize.go:205-228.
- State lives in: admitWaiter.cpu and baseCPU (admit.go:205-206); auto-resize goroutine-local map cpuSamples keyed by scope id (auto_resize.go:86-92); queue.cpuOutstanding cache; cpuSlotsPerCore from the install-mode record (server.go:420).
- Writers: admit.go (enqueue, re-anchor) and auto_resize.go (downgrade, rebound). One package, two files.
- Validation: No. Rebound can push cpuOutstanding over the ceiling (accepted by the signed ledger). A re-anchor overwrites cpu but keeps a stale baseCPU, and the next downgrade keeps the old baseCPU because it is only set when zero (auto_resize.go:403-405). Nothing measures or bounds real CPU use; no cpu.max is written.
- Crash or restart: Downgrade state and idle samples are lost on restart; the re-declare frame carries the client's cores figure.
- Tests: admit_cpu_ledger_test.go, auto_resize_test.go TestAutoResizeIdleCPUDowngradeAndRebound.
- Overlaps: Second per-lease mutable resource written by the same background pass as the RAM booking; the idle-tracking map is a second per-scope table beside queue.waiters.
- Hierarchy: Sub-state of a granted lease (one more dimension of its booking); the ceiling is an independent constant.
- Explains findings: `admission-core/cpu-slots-unmeasured`, `operational-evidence/cpu-slots-conservative`, `admission-core/booking-stack-collapse`
- Should be: **merge**. If CPU admission is kept: fold into the lease's booking value as a second dimension with the same SetBooking transition, and move idle tracking into the lease. The finding's alternative (gate on measured cpu.pressure, or delete) removes this machine and needs a replay of CPU waits first.

### admission-lease/12: VRAM gauge and per-lease VRAM ramp

- Governs: The GPU-memory reading used for admission and how a newly granted GPU lease is counted before its allocation shows up.
- Today: implicit; spans packages: no
- States: gauge: no GPU work yet (never sampled); no GPU / read failed; set (fresh); stale (older than 10 s); sampler: dormant | running (vramEverRequested latch, never cleared); per lease: ramping by time (10 s); floor-tracked (vramGrantSet); cold-conservative (re-established, no floor yet) -> floor assigned later
- Transitions: Sample: vramSampleOnce vram.go:149-157, from the 2 s sampler loop (186-198), from an admit bootstrap (admit.go:2168-2174) and from re-declare (server.go:1250-1258). Staleness is derived on read, twice: vramCurrent vram.go:159-168 (collapses three states to 'not evaluated') and fillVRAMFrame vram.go:201-228 (four states). Lease marks: recordVRAMGrantFloorLocked admit.go:3196-3205, cold marks admit.go:2790-2793 and assigned inside effectiveRampLocked admit.go:3188-3192; release adjusts other leases' floors admit.go:3562-3571.
- State lives in: Server.vramSnap atomic pointer and vramEverRequested (server.go:327-328); admitWaiter.vram, vramGrantSet, vramGrantFloor, vramConservative; external: a sysmon JSON file and nvidia-smi.
- Writers: vram.go (gauge), admit.go and server.go (latch, lease marks). One package.
- Validation: No. effectiveRampLocked is called as a calculation from the fit check, the grant and the floor recorder, but it mutates leases (assigns the cold floor), so a read changes state. vramGrantSet and vramConservative can both be true. Two readers classify the same snapshot differently. Totals are summed across GPUs.
- Crash or restart: Gauge re-bootstraps on the first GPU request; re-established GPU leases start cold-conservative.
- Tests: vram_test.go (7), vram_admission_test.go (7), vram_frame_test.go, sysmon_vram_test.go.
- Overlaps: Two sources for the same reading (sysmon file, nvidia-smi fallback). The RAM ramp marks on the lease are the same idea implemented a second time with different classes.
- Hierarchy: Gauge: independent capacity resource composed by the evaluator. Ramp marks: sub-state of a granted lease.
- Explains findings: `watchdog-killers/vram-sysmon-second-source`, `admission-core/booking-stack-collapse`
- Should be: **make-explicit**. Gauge becomes one typed reading (NeverSampled | Unavailable | Fresh | Stale) derived in one function used by admission and by the listing. The lease's ramp becomes one explicit post-grant sub-state shared by RAM and VRAM (ramping -> steady), assigned in Lease.Grant/Establish, never inside a calculation.

### admission-lease/13: Job terminal outcome as resolved by confine --wait (run rows, recent runs, cancel tombstones)

- Governs: Whether a named confine job has finished and with what result, as answered by the daemon's wait verb.
- Today: implicit; spans packages: yes
- States: not found; active (queued or granted in the ledger); released, settling (250 ms grace); finished with a run report; finished per detach record; cancelled while queued (tombstone, 30 min); outcome unknown; wait itself: timed out | daemon stopping
- Transitions: Run report arrives from the client: confineRun confine_runs.go:43-83 (DB row, then recentScopeRuns, then broadcast). Lease release broadcast: admit.go:3482, 3504 (not from the stale sweep). Cancel: confine_kill_queued.go:126-135 and tombstone 82-96. The resolution order is coded five times in confine_wait.go: before subscribing 326-368, after subscribing 375-385, in the event loop 414-436, finalizeWaitAfterRelease 484-507, finalizeWaitCancelled 467-482.
- State lives in: queue.waiters; detach record files under ConfineDetachDir (written by the runner); Server.recentScopeRuns map capped at 512 and scopeWaiters subscriptions (server.go:188-189); Server.cancelledScopes + order slice (server.go:181); SQLite confine_runs rows; event struct with three flags (confine_wait.go:23-28).
- Writers: confine_runs.go, confine_wait.go, confine_kill_queued.go, admit.go (daemon); the detach record by internal/runner in the job's own process; the row by internal/store. Several files, several packages, several processes.
- Validation: No. The event carries three independent flags; the five resolution sites use different precedence (for example cancelled-vs-detach-terminal). The persisted confine_runs row is never read by wait: only the in-memory map is (confine_wait.go:208-252), so the durable record and the answer can differ. The run row stores unknown OOM/exit as definite zeros (store area).
- Crash or restart: recentScopeRuns and tombstones vanish on daemon restart: a wait on a finished foreground job then answers not-found although the row exists; a wait in progress is answered 'daemon is stopping' although the job survives; a cancelled scope id can be re-admitted. A run report that arrives after the 250 ms grace yields outcome-unknown permanently for that waiter.
- Tests: confine_wait_test.go (3 tests: live wake, already-exited detached, timeout/not-found). No test of restart, of the settle race or of the five-way precedence.
- Overlaps: Same fact as the runner's detach record state (finished / outcome-unknown), the confine_runs row, the supervisor's exit status and the lease state. This is the clearest overlap in the area: five stores, no owner.
- Hierarchy: Should be a single job-outcome record owned outside admission (the runner's job record); the lease only emits a Released event into it.
- Explains findings: `honesty-errors/wait-exit-zero-on-failed-job`, `daemon-lifecycle/confine-wait-not-restart-safe`, `honesty-errors/wait-settle-races-run-report`, `honesty-errors/wait-name-reuse-returns-old-result`, `honesty-errors/wait-result-conflates-measures`, `honesty-errors/confine-runs-ledger-collapses-unknowns`, `runner-confine/no-signal-handling-before-admission`, `performance/runs-prune-offset-scan`
- Should be: **merge**. One job-outcome machine with one owner and one durable record per scope id (queued -> running -> finished{result} | cancelled | unknown); the wait verb subscribes to that record and reads it on reconnect, with one resolution function. Delete recentScopeRuns and the tombstone map as separate stores (the record holds 'cancelled'); the lease machine contributes only its Release event.

### admission-lease/14: Admission configuration switches (off/observe/enforce and install mode)

- Governs: Which admission mechanisms are active in this daemon process.
- Today: implicit; spans packages: yes
- States: confine mode: real | ci-shim; pin charge: off | observe | enforce; auto-resize: off | observe | enforce (default enforce); slice ceiling: off | observe | enforce; small lane: off | size; fairness freeze: disabled | hold duration; restart freeze: 0 | duration; CPU slots per core
- Transitions: None at run time: read once in Serve (server.go:395-476), with shim overrides forcing four of them off (server.go:443-447, 469-475) and the slice ceiling able to disable itself on a refused policy (server.go:645-652). A change is a unit rewrite by `aira install` plus a daemon restart.
- State lives in: systemd unit Environment lines written by install (internal/install/mode.go:334-337, 764-767); the live process environment; Server fields; the install-mode record file; startup log lines.
- Writers: internal/install writes the unit; internal/daemon parses env in pin_charge.go:27-57, auto_resize.go:44-55, paths.go:157-232, small_lane.go:37-51, shim.go:503-575. Two packages.
- Validation: Values are parsed and refused if malformed. But pin-charge 'observe' behaves exactly as 'off' in the daemon: every check is `== pinChargeEnforce` (pin_charge.go:78, 98; admit.go:1837, 2665), so one accepted state is dead. Shim mode is tested by 29 `s.shimMode()` branches across the package (14 in the admission files) rather than by one strategy. The effective mode can differ from the configured one with only a log line as evidence.
- Crash or restart: Re-read at each start. Because a mode change requires a restart, every rollout step triggers the restart booking spike.
- Tests: TestAutoResizeModeFromEnv, admit_mode_gate_test.go, TestAdmitFreezeMaxHoldFromEnv, sliceceiling mode tests; parse-level only.
- Overlaps: Installed unit vs live environment vs in-process value (install status compares the first two, internal/install/install.go:2649-2655). Mechanisms overlap in effect: pin charge, history booking, auto-resize and the 0.75 floor all discount the same booking.
- Hierarchy: Process-level, immutable after start; parameterises every machine above. Belongs to the daemon lifecycle, not to admission state.
- Explains findings: `admission-core/model-contradicts-specs`, `process-overhead/process-ends-at-merge-aira-324`, `spec-docs-sprawl/lane-default-spec-vs-code`, `admission-core/booking-stack-collapse`, `install-release/live-limit-verify-blocks-daemon-upgrade`, `daemon-lifecycle/test-seams-in-production-struct`
- Should be: **make-explicit**. One immutable AdmissionPolicy value resolved by one function at start and reported verbatim by one 'effective configuration' reply (configured vs effective, with the reason for any downgrade). Delete the dead pin-charge observe state. Replace the shim branches with a capacity/strategy implementation chosen once.

Left out by the reader: Not written up as separate machines (more than 14 exist in this area):
1. Per-signature reserve estimate state, recomputed at every admit from peak-history rows and encoded in a comma-suffixed basis string (pinned:client, estimate:*, fallback:no-history|insufficient-samples|history-unavailable, oom-on-record, oom-escalated, ceiling-fitted/clamped) with prefix checks as the readers: internal/daemon/admit.go:1882-2024. It is a learning machine across runs whose state lives in SQLite and partly in internal/runner; it belongs with the runner/estimate area.
2. Admission-slot semaphore (Server.admitSlots, admit.go:2123-2139) with a slotReleased flag in two handlers; folded into the holder machine above.
3. Evaluator goroutine (parked / ticking / stopped; kick, stop, stopped channels; admit.go:2842-2879) and the test seam admitManualEvaluation.
4. Diagnostic-only lattices on the waiter: contention (unset < none-observed < observed, admit.go:800-850), blocked bitmask (admit_diagnosis.go:16-60), heldByHead, lastGrantable. They are write-only for decisions; they should be outputs of the pass, not lease fields.
5. Stale-lease sweep and orphan-scope reaper (confine_reaper.go), oom steerer, watchdog, confine budget, learned worker overhead (admit.go:2026-2121): outside the listed files; only their contact points with the lease are described.
6. The single-queue registry (Server.admitQueue nil | present, five accessors, admit.go:2557-2622): vestigial second lock level, covered under the lease machine's recommendation.

Not verified: no build or test was run (read-only brief); test coverage statements are from test names and greps, not from reading every test body. Live cgroup values and counts quoted from the review findings are reported, not re-measured. The client-side halves (lease keeper, worker relay, detach record, what the client stores in confine_runs.booked_bytes) are in internal/runner and were not opened.

## daemon-process

Intended stack for this area, as the reader saw it: Daemon side, all in internal/daemon, one file per machine:

1. Config (not a machine): an immutable value built once from the environment and the install record, before anything else. Tests pass a Config instead of setting fields.
2. Daemon lifecycle (top machine): Configuring -> Owning -> Recovering -> Serving -> Draining -> Stopped | DrainFailed. It owns the stop signal and the recovery deadline. The restart freeze and the shutdown drain are its Recovering and Draining states, not separate mechanisms.
3. Ownership (child of lifecycle, external state): the single reader/writer of the instance lock, LockInfo and socket file, with one Observe() returning a named state. Only the daemon takes the lock; probes never acquire it; clients use a separate start mutex. The legacy lock is deleted.
4. Connection (child of lifecycle, one per accepted socket): Sniffing -> Handshaking -> Refused | Dispatched(kind) -> Closed. The kind is declared per verb in the dispatch table: OneShot, LongPoll or LeaseBearing.
5. Under a connection, exactly one of: a one-shot handler; a long-poll exchange (one generic machine for watch, board wait and confine-wait); a server lease connection (one machine for admit, worker-admit and re-declare: Pending -> Anchored -> Released{cause}).
6. Scope registry (child of lifecycle, called through its API by handlers, reaper, flusher, discovery): per-worktree Building / Ready / Failed and per-project Active / Ejecting.
7. The admission ledger and lease machines (another area) are called by the server lease connection through an API; they do not read connection state.

Client side, in one leaf client package that cmd/aira and internal/runner both import (with the wire types, so runner no longer keeps a shadow protocol):

8. Exchange: Dialing -> Sending -> Awaiting -> Answered | NotSent | OutcomeUnknown. One implementation.
9. Compat verdict (derived, not stored): computed once per handshake from protocol and build id stamped on every reply; one reaction table.
10. EnsureDaemon (parent of Exchange for auto-starting callers): Probe -> Reachable | Starting | WaitingForOther -> Reachable | Unreachable{reason}.
11. Client lease connection (child of the job-run machine, peer of 5): Requesting -> Held -> Reconnecting -> Redeclaring -> Held | Lost{reason} | Closed. It merges the pre-grant reconnect loop and the lease keeper.

Nesting: systemd unit > daemon lifecycle > {ownership, connections > {one-shot | long-poll | lease connection}, scope registry, background loops}. On the client: verb or job > EnsureDaemon > Exchange; job > lease connection > Exchange. The only cross-process pairs are Exchange with Connection, and client lease connection with server lease connection; each pair shares one wire definition.

Facts that must have one owner after this: 'a daemon serves this state' (Ownership only), 'the daemon is recovering / stopping' (lifecycle only), 'this lease is held' (server lease connection, mirrored by the client machine, with Lost reported when they diverge), 'client and daemon are compatible' (Compat only).

### daemon-process/1: 1. Daemon process lifecycle (Server.Serve)

- Governs: The daemon process for one state directory: from start, through taking ownership of state.db, recovery after restart, serving, to drain and exit. Purpose: there is exactly one writer of state.db and one admission ledger, and every handler and client can tell which phase the daemon is in.
- Today: implicit; spans packages: no
- States: constructed (NewServer; never served: confineMode real by default, stopping nil); configuring (env + install-record parse, server.go:371-475); locked (state lock, :518); legacy-locked (:526); db-open (:532) + session tiers loaded (:556); listening + restart-freeze armed (:561-581); ready-signalled (:594-599); accepting / serving (:711-729); stopping (close(stopping), :734); draining (:745-766); stopped (deferred lock release, DB close, socket unlink); drain-timed-out (:768-770, lock and DB retained; os.Exit(1) at cmd/aira/daemon_command.go:121-125)
- Transitions: Purely the statement order of one 400-line function. start -> configuring (any env parse error returns before the lock); -> locked (acquireInstanceLock, EWOULDBLOCK = ErrAlreadyRunning, exit 0 at daemon_command.go:63-70); -> db-open; -> listening (net.Listen) with freeze armed; -> ready (non-blocking send on s.Ready); 10 background loops started (:583-700); -> accepting; ctx cancel (SIGTERM/SIGINT) or accept error -> stopping (close(stopping), cancel 10 loop contexts); -> draining (connections.Wait, retireAdmitQueue, 10 done channels); drained -> stopped; DrainTimeout (10 s, :333) -> drain-timed-out.
- State lives in: Program counter of Serve; s.stopping channel (nil / open / closed, assigned at server.go:703-704, after Ready is signalled at :594); local bool retainInstance (:508); s.db nil-ness; s.admitQueue nil-ness; restartFreezeUntilNanos (atomic, 0 = unarmed); externally the flock on <state>/aira/daemon.lock, the LockInfo JSON in it, the socket inode, and the systemd unit's ActiveState (Restart=always, RestartSec=2 in internal/install/assets/aira-daemon.service.in).
- Writers: internal/daemon/server.go only (Serve, :370-773). One file, one package for the in-process part. The external projection is also written by cmd/aira/dispatcher.go:906 (client unlinks the socket) and by systemd.
- Validation: No state type and no transition function. Order is enforced only by statement order. A Server that never ran Serve is a legal object used by every unit test (server.go:118-121, shim.go:43-52), so handlers must tolerate stopping == nil, db == nil and confineMode == "". Representable but not intended: evaluator still granting after stopping is closed (retired only after connections.Wait, :748-749); 'serving with freeze unarmed' (restartFreeze <= 0, reload.go:31-36); drain-timed-out process that still holds the lock, the socket file and live goroutines until os.Exit.
- Crash or restart: Kernel drops the flock; the socket file and the stale LockInfo record stay on disk. The next start unlinks the socket (:529), overwrites LockInfo and opens an EMPTY ledger; survivors' keepers re-declare inside the 2 s freeze (reload.go). A SIGKILL mid-drain is the same path. An uncommitted SQLite transaction rolls back at next open. Nothing records that the previous instance ended uncleanly.
- Tests: Incidental, through full Serve runs: server_test.go:342 (flock before bind), :430 (graceful drain completes in-flight request), :1028 and :1089 (shutdown waits for reaper / flusher), :1147 and :1211 (drain timeout retains lock and DB); discovery_test.go:526, :569, :625; serve_env_settings_test.go:121, :256. No transition-level test; phases cannot be driven or asserted individually.
- Overlaps: 'Daemon is running' is recorded six ways that can disagree: the flock, LockInfo{PID,BootID}, socket file exists, socket accepts (StatusInfo.Ready), systemd ActiveState, and the client's own `spawned` flag (dispatcher.go:876). 'Daemon is recovering' is held separately by restartFreezeUntilNanos (machine 10). 'Daemon is stopping' is held by the stopping channel and re-interpreted by seven handlers (machine 11).
- Hierarchy: Parent: the systemd unit (external supervisor) or an ad-hoc client spawn. Children: the instance lock (2), connections (6), restart freeze (10), drain (11), project scopes (13), ten background loops, the admission queue (another area).
- Explains findings: `daemon-lifecycle/shutdown-neither-cancels-nor-waits`, `daemon-lifecycle/shutdown-evaluator-grants-during-drain`, `daemon-lifecycle/test-seams-in-production-struct`, `arch-layering/god-objects`, `admission-core/restart-brownout`
- Should be: **make-explicit**. One `lifecycle` machine in one file: Configuring -> Owning (lock + DB) -> Recovering (listening, freeze) -> Serving -> Draining -> Stopped | DrainFailed. It owns the stopping signal and the freeze deadline and exposes `Phase()` plus a per-phase channel; handlers ask it instead of selecting on a raw channel. Serve becomes a short driver that calls Transition* between steps. Machines 10 and 11 become its Recovering and Draining states. The ten loops get one supervisor (start in Serving, cancel in Draining) instead of ten hand-copied ctx/done pairs (server.go:583-700, 735-759).

### daemon-process/2: 2. State-directory ownership (instance lock + who-serves-this-state)

- Governs: Which process, if any, owns one state directory (state.db), and whether a client can reach it. Purpose: one daemon per state.db, and truthful `daemon status|stop`, install and error messages.
- Today: implicit; spans packages: yes
- States: free (no flock holder); held by a serving daemon (flock + fresh LockInfo + socket accepting); held, not yet bound (daemon between :518 and :561); held by a client in its start critical section (dispatcher.go:890-911); held momentarily by a status probe (paths.go:506-518); held by a pre-v0.34 daemon (legacy runtime-dir lock only); held but unreachable from here (holder's socket under another XDG_RUNTIME_DIR); owned by the enabled systemd unit but not running; stale leftovers (dead socket file, old LockInfo, nobody holding)
- Transitions: free -> held: acquireInstanceLock LOCK_EX|LOCK_NB, one attempt (server.go:44-61), state lock first then legacy lock (:518, :526). held -> free: releaseInstanceLock or process death; the record in the file is never cleared (:64-70). free -> client-held -> free: tryStartupLock / releaseStartupLock around a re-check and a socket unlink (dispatcher.go:1086-1104, 890-911). free -> probe-held -> free: lockHeldElsewhere takes LOCK_EX to test (paths.go:506-518), called by Status (:525), which is called by `daemon status|stop`, lockHolderError, unreachableDaemonError, replaceOlderDaemon, install.
- State lives in: Kernel flock on <state>/aira/daemon.lock and on <runtime>/aira/<id>/daemon.lock (legacy); LockInfo JSON {pid, boot_id, cpu_slots_per_core, socket} (paths.go:456-468); the socket inode; systemd: unit enabled, FragmentPath, baked XDG_STATE_HOME, manager XDG_RUNTIME_DIR (service.go:106-158); each process's own XDG_STATE_HOME / XDG_RUNTIME_DIR / HOME (paths.go:398-446).
- Writers: Three files in two packages take the same exclusive lock for three different meanings: internal/daemon/server.go:44-61 (daemon instance), internal/daemon/paths.go:506-518 (probe), cmd/aira/dispatcher.go:1086-1104 (client start mutex). Socket unlinked by server.go:529, :572 and dispatcher.go:906. systemd start issued from dispatcher.go:109, :1046 and daemon_command.go:56.
- Validation: No. StatusInfo is two booleans (Running, Ready, paths.go:470-474) for a space of at least nine situations. Reasoned from the code, not reproduced: while a client or probe holds the flock, Status reads the PREVIOUS daemon's record and, within the same boot, reports Running=true with a dead PID; Stop (paths.go:545-561) then signals that PID, guarded against reuse only across boots. lockHolderError (dispatcher.go:976-992) would name that dead PID as 'has not bound yet'. Running=false, Ready=true is also representable.
- Crash or restart: Daemon crash: flock released by the kernel; LockInfo and socket file stay. Client crash inside its start critical section: flock released; possibly a just-unlinked socket and no daemon, recovered by the next client. systemd restarts the unit every 2 s; a start that loses the flock race to a probe exits 0 and waits another 2 s.
- Tests: one_daemon_per_state_test.go:89, :102, :116, :134, :152, :161, :185; state_dir_agreement_test.go:22, :52; server_test.go:342, :354; cmd/aira/one_daemon_per_state_bus_test.go:173, :183; cmd/aira/daemon_service_test.go:32, :88. Scenario tests; no test enumerates the (lock, record, socket, unit) combinations.
- Overlaps: Machine 1 (the same 'is a daemon serving' fact), machine 3 (the client's private view of the same thing), and systemd's own unit state. The flock records two unrelated facts, 'a daemon owns this state' and 'a client is starting one'; the legacy lock is a second copy of the first fact kept for binaries older than v0.34.
- Hierarchy: Child of the daemon lifecycle (entered at Owning, left at Stopped). Read, never owned, by clients.
- Explains findings: `daemon-lifecycle/lock-probe-steals-startup-lock`, `install-release/live-limit-verify-blocks-daemon-upgrade`, `capability-product/no-health-verdict`, `daemon-lifecycle/stale-version-and-ardr-docs`
- Should be: **make-explicit**. One `Ownership` type in one file of internal/daemon with a single `Observe(paths) OwnershipState` returning a named state (Free, Serving{pid, socket, build, proto}, Starting, UnreachableFromHere{socket}, ServiceOwnedStopped, Stale{what}) instead of two booleans. Only the daemon ever takes the instance lock. Probes must not acquire it (query an OFD lock with F_OFD_GETLK, or ask the socket first). The client start mutex becomes a separate file (daemon.start.lock). Delete the legacy lock and LegacyLockPath (no compatibility obligation; about 40 lines and 3 tests). Clear or stamp the record on clean exit so a stale PID is never reported. Stop verifies the PID's start time, not only the boot id.

### daemon-process/3: 3. Client ensure-daemon (connect-or-start loop)

- Governs: One client request's effort to reach a daemon that may not be running: connect, or win the start mutex and start one, or wait for another starter. Purpose: any verb works on a box with no daemon, without two daemons being started.
- Today: implicit; spans packages: no
- States: first exchange; unavailable, deciding (only CodeUnavailable enters the loop, dispatcher.go:853); polling the socket (20 ms); start lock won: re-check, unlink stale socket, release; spawned (systemctl start, or /proc/self/exe daemon); child exited (0 = lost the race, non-zero = kept for diagnostics); reached (response); outcome-unknown (terminal); deadline: timeout, with lock-holder or child-stderr detail; cancelled
- Transitions: Loop at cmd/aira/dispatcher.go:877-947: every pass re-exchanges; if not spawned and tryStartupLock succeeds -> re-check -> os.Remove(socket) -> release -> spawnDaemon -> spawned=true; if spawned, drain childDone once; exit on success, OutcomeUnknown, ctx.Done, or startWait (5 s). spawnDaemon (:96-128) picks systemd when ManagedServiceForState matches, refuses when the unit serves this state at another socket, else forks.
- State lives in: Local variables of exchangeOrStartUsing: spawned bool, childDone channel nil-ness, childErr, childStderr, requestNotSent bool, deadline (dispatcher.go:846-876). Nothing persists.
- Writers: cmd/aira/dispatcher.go:838-965 (loop), :96-128 (spawn), :976-1074 (error wording that re-derives the situation from Status and systemd). A second, independent implementation of 'is the daemon unreachable for good' is unreachableDaemonError (:1011-1074), used by `aira confine` before its own deadline-free reconnect.
- Validation: No. Four booleans/nil-nesses encode about ten situations. requestNotSent is sticky-downgraded in three places (:888, :902, and the first call) and re-wrapped in five (:848, :937, :950, :961). The 'what went wrong' classification is recomputed after the loop from external state (lockHolderError), so it can describe a different moment from the one that failed.
- Crash or restart: A client killed after unlinking the socket and before spawning leaves no daemon and no socket; the next client recovers. A client killed after spawning leaves a healthy daemon. No durable state.
- Tests: cmd/aira/dispatcher_inprocess_test.go:238 (spawn at most once), :262 (pre-cancelled context does not spawn), :1638; daemon_service_test.go:32, :88; one_daemon_per_state_bus_test.go:173, :183. Scenario level; states are not addressable.
- Overlaps: Machine 2: the loop keeps a private copy of 'is someone starting / is a daemon up' (spawned, childDone) beside the lock and socket, and takes the daemon's own lock to do it. Runner admission has a third 'daemon down' loop (machine 9) with a different policy (no deadline, never starts a daemon), and install has waitDaemonReachable (install.go:1455).
- Hierarchy: Parent of the one-shot exchange (4). Child of a verb dispatch. Reads ownership (2).
- Explains findings: `daemon-lifecycle/lock-probe-steals-startup-lock`, `daemon-lifecycle/test-seams-in-production-struct`, `core-entry-app/config-invalid-umbrella`
- Should be: **make-explicit**. One `EnsureDaemon` machine in a client package: Probe -> Reachable | Starting(own) | WaitingForOther -> Reachable | Unreachable{reason}. The reason is fixed at the transition that causes it, from one Ownership.Observe call, not re-derived afterwards. unreachableDaemonError becomes the same machine with policy 'do not start, do not time out'. The ad-hoc spawn scrubs AIRA_DAEMON_* from the child environment.

### daemon-process/4: 4. Client one-shot exchange (dial, send, await, classify)

- Governs: One request/response over a fresh Unix connection, and the honesty verdict when it fails: provably not sent, outcome unknown, or answered.
- Today: implicit; spans packages: yes
- States: dialing; sending (request-phase deadline); awaiting response (response-phase deadline, or none for long waits); answered; not-sent (zero bytes written); outcome-unknown (some bytes written or reply not read); store-op outcome-unknown
- Transitions: dial error -> not-sent (store-op: plain error); write error with written==0 -> not-sent, else outcome-unknown; read error -> outcome-unknown; frame read -> answered. ctx cancel closes the connection via AfterFunc. internal/daemon/protocol.go:610-668.
- State lives in: Call stack; countingWriter.written (protocol.go:596-607) is the only recorded fact; the verdict is carried in the error's Go type (RequestNotSentError, RequestOutcomeUnknownError, StoreOpOutcomeUnknownError, protocol.go:554-594).
- Writers: Seven hand-written copies in two packages: internal/daemon/protocol.go:610 (exchange); internal/daemon/confine_wait.go:527 (ExchangeLongWait, same body without the read deadline); internal/runner/admission_linux.go:334 (admit), :917, :947, :994 (reports, fail-fast); internal/runner/confine_queue_position_linux.go:607; internal/runner/worker_admit_client_linux.go:143. The runner copies exist because runner cannot import daemon (admission_linux.go:78-99) and use untyped map frames.
- Validation: Partly: the two daemon-package copies classify by construction. The runner copies each classify differently (admit: reconnect sentinel; worker-admit: typed outcome classes; reports: plain error; queue position: bool). Store-ops and requests use different error types for the same verdict.
- Crash or restart: Client crash mid-exchange: daemon sees EOF; a routed mutation may still commit (handler runs on context.Background, server.go:727). Daemon crash mid-exchange: client gets outcome-unknown. No retry is safe for appends; none is attempted.
- Tests: deadlines_test.go:198, :232, :278 (phases); protocol_test.go; response_too_large_test.go. The runner copies are tested separately per copy.
- Overlaps: Itself, seven times. Deadline policy is defined once (deadlines.go:46-133) but only two of the seven copies use it.
- Hierarchy: Child of ensure-daemon (3), of the lease connection (8, 9) for its first exchange, and of every client verb.
- Explains findings: `arch-layering/upward-imports-and-shadow-protocol`, `daemon-lifecycle/confine-wait-not-restart-safe`, `honesty-errors/wait-settle-races-run-report`, `runner-aitest/synchronous-admission-stalls-dispatch`, `mcp-skill-msg/mcp-poll-blocks-server`
- Should be: **merge**. One exchange implementation in a leaf client/wire package that daemon, runner and cmd all import (the package the upward-imports finding proposes). One outcome type {Answered, NotSent, OutcomeUnknown} for requests and store-ops. Long-wait is a parameter, not a copy. Deletes six copies, DaemonProtocolVersion and its pin test (internal/runner/protocol_pin_linux_test.go:25).

### daemon-process/5: 5. Protocol and build skew between client and daemon

- Governs: The relation between a client binary and the daemon binary it reaches: same, daemon older, daemon newer, same protocol but different build. Purpose: never mis-serve a request across an incompatible change, and tell the user which half is stale.
- Today: implicit; spans packages: yes
- States: equal protocol (build may still differ, invisible); daemon older, ad-hoc daemon (client stops it and retries); daemon older, managed service (refuse, name the remedy); daemon newer (client is stale; hint appended); re-declare frame (skew ignored by design); same protocol, daemon predates a field or verb (per-feature fallback); unexpected Proto on a non-mismatch reply (protocol error)
- Transitions: Daemon: any non-ARDR frame with proto != 15 is refused with its own number (server.go:954-957; protocol.go:412-416). ARDR is routed before the check (server.go:923). Client CLI: exchangeWithReplacement (dispatcher.go:741-768) -> staleClientProtocolHint (:771) or replaceOlderDaemon (:1131-1158: managed -> refuse, else daemon.Stop + wait + retry once). Runner admit: refusal is terminal, 'refusing to launch ungoverned' (admission_linux.go:669-685 per the review). Worker-admit: classified admission-unusable (worker_admit_client_linux.go:433). Same-number skew: re-ask once without the new fields (protocol.go:200-226), or guess from an unrelated error code (withOldDaemonManagementHint, dispatcher.go:803-816). Install: restart when the live binary differs (install.go:1425-1448).
- State lives in: Two compile-time constants that must be equal (daemon.ProtocolVersion, protocol.go:227-228; runner.DaemonProtocolVersion, admission_linux.go:99); ResponseFrame.Proto, present only on a mismatch; the daemon's build id, returned only by the `version` verb (server.go:984-991); LockInfo carries neither. The history of 15 versions lives in a 225-line comment (protocol.go:21-226).
- Writers: Decisions are taken in five files across four packages: internal/daemon/server.go:954, cmd/aira/dispatcher.go:741-816 and :1131, internal/runner/admission_linux.go and worker_admit_client_linux.go, internal/install/install.go:1425.
- Validation: No single place decides. One global exact-match number covers every verb family. 'Same protocol, different build' has no representation on the wire at all. Long-lived clients (MCP server, worker-admit broker, lease keeper) keep their compiled-in number for hours.
- Crash or restart: A restart IS the skew event: after an upgrade restart, queued admits reconnect with the old number and are refused terminally; granted leases re-declare through the version-frozen ARDR path and survive. The ARDR frame has itself changed since being frozen (optional VRAM suffix), so an older daemon refuses a newer keeper's frame and the keeper gives up after 10 attempts.
- Tests: cmd/aira/dispatcher_inprocess_test.go:382, :414, :654; stale_client_protocol_test.go:19, :62; daemon_service_test.go:146; internal/runner/protocol_pin_linux_test.go:25; redeclare_test.go:70 (golden bytes). No table of (verdict x verb family x daemon ownership).
- Overlaps: The handshake of every exchange (4, 6), the keeper's ARDR path (8), install's binary-staleness check, and `aira top`'s field-absent rendering, each holding its own notion of 'is the daemon the same version as me'.
- Hierarchy: A verdict computed inside the handshake of machines 4 and 6; consumed by 3, 8, 9, install and the TUI.
- Explains findings: `daemon-lifecycle/global-proto-exact-match-kills-queued-and-suites`, `daemon-lifecycle/build-skew-invisible-without-proto-bump`, `daemon-lifecycle/stale-version-and-ardr-docs`, `tui-top-board/top-version-skew-invisible`, `install-release/make-install-skew-window-and-swallowed-failure`, `install-release/version-has-no-tag-or-protocol`, `arch-layering/upward-imports-and-shadow-protocol`
- Should be: **derive**. Not a stored state: a pure function `Compat(client{proto, build}, daemon{proto, build, minProto per family}) -> {Same, BuildDiffers, DaemonOlder, DaemonNewer}` in the shared wire package, computed once per handshake. The daemon stamps proto and build id on every reply and in LockInfo. The reaction is one table keyed by (verdict, verb family, daemon ownership), replacing exchangeWithReplacement, replaceOlderDaemon's branch, withOldDaemonManagementHint, the per-field re-ask fallbacks and the runner's separate constant. Per-family minimum versions stop an unrelated bump from refusing queued admissions.

### daemon-process/6: 6. Per-connection handler (serveConnection)

- Governs: One accepted connection on the daemon: identify the frame kind, handshake, dispatch, reply or hold, close. Purpose: bound every phase with the right deadline and make sure exactly one party writes to the connection.
- Today: implicit; spans packages: no
- States: sniffing 4 bytes (connect deadline); re-declare branch (handler owns the connection); parsing frame; refused at handshake (protocol, version, state identity); handshake done, read deadline cleared (server.go:973); one-shot: working then replying; long-poll with peer-cancel watcher (confine-wait, board wait, watch); lease-bearing hold (admit, worker-admit, re-declare); panicked and recovered; closed
- Transitions: server.go:890-1190. Sniff -> ARDR magic -> serveReDeclare (:923-934); else readInboundFrame -> three handshake refusals (:944-961) -> clear read deadline -> store-op (:974-977) or an if-chain of 14 verb arms (:978-1100) -> project-use guard -> routed dispatch (:1101-1190). Every arm ends in s.reply or hands the connection to a handler that owns it.
- State lives in: Local bool `wrote` (:892), which means both 'a frame was written' and 'the handler owns this connection, suppress the panic writer' (:932, :1076, :1087); the deadlines currently set on the net.Conn; goroutine position; three hand-copied 1-byte-read watcher goroutines (:1017-1021, :1100-1104, :1127-1131) plus watchPeerEOF (admit.go:2520).
- Writers: internal/daemon/server.go:890-1190, and the handlers it hands the connection to: admit.go:2141, worker_admit.go:304, server.go:1214, watch.go:32, msg_wait_sm.go, confine_wait.go, storeops.go:177. One package, at least seven files.
- Validation: No. The invariant 'no read deadline after the handshake; a new branch that reads must set its own' is a comment (:962-972). recover() (:893-898) swallows a panic without logging and leaves any mutex the handler held locked. Handlers run on context.Background (:727), so nothing can cancel them. Which arm a verb takes is a hand-maintained chain that must match the client's own chain (dispatcher.go:151-225).
- Crash or restart: Process crash: every connection EOFs; one-shot clients get outcome-unknown, lease holders reconnect and re-declare. Handler panic: connection closed, daemon continues, possibly with admission mutexes or a scope barrier held forever.
- Tests: server_test.go:98, :324, :407 (panic recovery is pinned behaviour), :1298; deadlines_test.go:39, :68, :98, :135, :381; response_too_large_test.go; protocol_test.go. Phase-specific tests exist for deadlines; there is no connection state to assert.
- Overlaps: The long-poll arms re-implement what WaitExchangeSM already does explicitly for the board (machine 14). The lease-bearing arms exist in three copies (machine 7). The verb-to-arm mapping duplicates core.ClassifyRequest and the client dispatcher's chain.
- Hierarchy: Child of the daemon lifecycle (exists from accepting to draining). Parent of one of: a one-shot handler, a long-poll exchange (14), a server lease connection (7).
- Explains findings: `daemon-lifecycle/recover-swallows-panic-wedges-admission`, `daemon-lifecycle/shutdown-neither-cancels-nor-waits`, `arch-layering/verb-routing-in-five-places`, `arch-layering/core-do-not-the-core`, `store/single-conn-wedge`, `security/daemon-git-exec-in-client-named-roots`
- Should be: **make-explicit**. A `conn` machine in one file: Sniffing -> Handshaking -> Refused | Dispatched(kind) -> Closed, where kind is one of OneShot, LongPoll, LeaseBearing, declared per verb in the dispatch table, not chosen by an if-chain. The machine owns deadlines (set on entry to each state) and the peer-EOF watcher (one implementation). `wrote` is replaced by the state. Handler contexts derive from the lifecycle so Draining can cancel them. Panic policy is one decision: log the stack and exit (systemd restart plus re-declare is the recovery).

### daemon-process/7: 7. Server side of a lease-bearing connection (re-declare handler)

- Governs: A daemon connection that anchors one admission lease for its lifetime. Purpose: the lease is released exactly when its holder's connection ends, and a restart or a stale connection never releases or kills a live job.
- Today: implicit; spans packages: no
- States: reading frame body (own deadline); rejected: malformed, slice unresolved, or enqueue refused (no ack, connection closed); lease-bearing: set or established, acked; held (no deadlines); released by peer EOF, discharged (worker scope killed); released by peer EOF, not discharged (a newer connection holds the anchor); released by daemon stopping (never kills)
- Transitions: internal/daemon/server.go:1214-1352: decode (:1218) -> clear deadline (:1234) -> peer credential (:1264) -> resolve slice (:1281) -> enqueueReDeclare (:1289) -> define release closure (:1303-1311) -> watchPeerEOF -> write 1-byte ack, failure ignored (:1320-1324) -> select on peer EOF or stopping (:1330-1351).
- State lives in: Locals `released`, `discharged` (:1303-1304); deadlines on the connection; the waiter's anchor field in the admission queue (admit.go:3498); goroutine position.
- Writers: Three near-copies of the hold phase in one package: server.go:1214 (re-declare), admit.go:2141 onwards (admit, stopping at :2344 and :2435), worker_admit.go:304 onwards (stopping at :504, :590, :597). Each repeats release-once, anchor-gated discharge and 'never kill on stopping'.
- Validation: No. The rules are numbered comments (1)-(6) in the function. The decision to kill a scope on EOF uses fields from the client's frame (charge.ParentScopeID, :1337), not the stored lease. Any same-uid process may re-anchor any scope id.
- Crash or restart: Daemon crash: the anchor is lost with the ledger; the client re-declares into the new daemon. Client crash: EOF releases the lease; for a worker lease the scope is killed, for an ordinary job nothing kills the still-populated scope.
- Tests: redeclare_handler_test.go:103, :144, :183, :217, :238, :268, :322, :372, :403, :422 (ten scenario tests, several pinning one numbered rule each); restart_freeze_test.go:117. Rule-level, good coverage, but the three copies are tested separately.
- Overlaps: The client keeper (8) holds the other end's view of 'lease is held'. The admission waiter state (granted, anchored) in the ledger records the same fact. The cgroup scope being populated is a third record of 'job is running'; after a keeper give-up or a supervisor death these three disagree.
- Hierarchy: Child of the connection machine (6). Calls the admission ledger through enqueueReDeclare / releaseAdmitWaiterAnchored. Peer of the client lease connection (8).
- Explains findings: `security/ardr-redeclare-takeover`, `watchdog-killers/orphan-populated-scope`, `admission-core/restart-brownout`, `daemon-lifecycle/shutdown-evaluator-grants-during-drain`, `watchdog-killers/stale-lease-unexplained`
- Should be: **merge**. One server-side `leaseConn` machine used by admit, worker-admit and re-declare: Pending -> Anchored -> Released{cause: PeerEOF | Superseded | DaemonStopping | Cancelled}. The follow-up (kill scope or not) is a function of (cause, stored lease kind), never of client-supplied frame fields. The three handlers keep only their front halves (how the lease is obtained).

### daemon-process/8: 8. Client lease keeper (hold, reconnect, re-declare)

- Governs: The client end of a granted lease's connection for the life of the job. Purpose: keep the lease booked across daemon restarts without ever launching ungoverned or leaking a lease.
- Today: implicit; spans packages: no
- States: holding (blocked on a 1-byte read); dialing (500 ms timeout, retry every 500 ms, forever); re-declaring (frame written, awaiting ack, 5 s grace); retry after no-ack (counted, max 10); gave up (job runs, lease no longer booked); hold-only mode (scope-less, no reconnect); exclusive mode (EOF = exclusivity lost, no reconnect); stopped (Close)
- Transitions: internal/runner/lease_keeper_linux.go: reconnectLoop (:207-217) alternates blockOnCurrentRead (:223-231) and reconnectAndReDeclare (:244-300); reDeclareOnCurrent (:306-325) returns acked / retry / stopped; Close (:151-166) from any state; adopt (:185-196) installs a new connection under the lock.
- State lives in: leaseKeeper fields: stopped bool, conn, done channel, frame nil-ness (selects one of three modes at construction, :90-121), exclusiveLost atomic, noAck counter local to one episode, goroutine position.
- Writers: internal/runner/lease_keeper_linux.go only (356 lines). Constructed from admission_linux.go and worker_admit_client_linux.go.
- Validation: Mostly, by one mutex and the invariant 'k.conn is always the connection Close will close'. There is a small outcome enum (reDeclareOutcome, :233-239) but no state type; the three modes are encoded as frame == nil / req.Exclusive. 'Gave up' is not observable by anyone: one log line, and the job continues unbooked.
- Crash or restart: Supervisor crash: connection EOF releases the lease in the daemon while the job's scope stays populated. Daemon crash: this machine is the recovery. A refusal and a daemon crash mid-re-declare are indistinguishable to it (both EOF without ack).
- Tests: internal/runner/lease_keeper_linux_test.go:55, :119, :152, :192, :225, :246, :270, :318, :350, :385. Scenario tests that drive the loop through fake connections; closest to transition-level in this area.
- Overlaps: Machine 7 (the daemon's anchor) and the cgroup scope: three records of 'this job holds its lease'. Machine 9 holds the same connection before the grant with a different reconnect loop.
- Hierarchy: Child of the confined-job run machine (runner area). Contains one-shot exchanges for the re-declare. Peer of 7.
- Explains findings: `daemon-lifecycle/stale-version-and-ardr-docs`, `admission-core/restart-brownout`, `watchdog-killers/orphan-populated-scope`, `daemon-lifecycle/confine-wait-not-restart-safe`
- Should be: **make-explicit**. Keep the file and the tests; add a state type {Holding, Dialing, Redeclaring, Lost{reason}, Closed} and a mode enum {Redeclare, HoldOnly, Exclusive}; absorb machine 9 as the leading state Requesting so one machine covers the connection from first dial to Close. `Lost` must be reported upward (job summary, confine --list), not only logged.

### daemon-process/9: 9. Client pre-grant admission reconnect loop

- Governs: A job waiting for admission while the daemon is down or restarting. Purpose: fail closed by waiting; never launch without a grant because the transport failed.
- Today: implicit; spans packages: no
- States: bypassed / disabled / no-daemon (unevaluated launch); exchanging (dial 500 ms, then no deadline); queued in the daemon; transport failed, waiting 500 ms to reconnect (no total deadline); granted (connection handed to the keeper); refused (terminal code); exclusive and incomplete (refused, never retried); cancelled by context
- Transitions: internal/runner/admission_linux.go: admit (:226-283) decides bypass/disabled; admitThroughDaemon (:285-327) loops on the errAdmitReconnect sentinel returned by admitExchangeOnce (:334 onwards); a periodic waiting note every 30 s.
- State lives in: Local loop variables (reconnectStart, lastNote), a sentinel error type (admitReconnectError, :54-70), admissionResult.state strings ('bypassed', 'disabled', 'unevaluated', 'exclusive_unavailable', 'wait_too_long', :226-283).
- Writers: internal/runner/admission_linux.go only.
- Validation: No. Control flow is an error sentinel that 'never escapes'. Result states are free strings. A reconnect re-sends the compiled-in protocol number, so a restart into a newer daemon turns a waiting job into a terminal refusal. A cancel whose reply was lost is covered by a separate daemon-side record of cancelled scope ids (server.go:186-196), i.e. the daemon keeps state to correct this loop.
- Crash or restart: Daemon restart: reconnect and queue afresh at a new position. Client crash: EOF removes the waiter.
- Tests: Runner admission tests (not opened individually); daemon side admit_release_e2e_test.go, admit_exclusive_unwedge_test.go by name.
- Overlaps: Machine 8 (same connection, second reconnect loop with different rules), machine 3 (third 'daemon is down' loop, different policy), the daemon's cancelledScopes record.
- Hierarchy: Child of the confined-job run machine. Precedes machine 8.
- Explains findings: `daemon-lifecycle/global-proto-exact-match-kills-queued-and-suites`, `runner-confine/wait-line-volume`, `operational-evidence/queue-wait-dominant`
- Should be: **merge**. Becomes the Requesting state of the single client lease-connection machine (8): Requesting(queued | reconnecting) -> Held -> ... The result strings become that machine's terminal states.

### daemon-process/10: 10. Restart-recovery freeze

- Governs: The window after the daemon starts listening in which new admissions are held so surviving jobs can re-declare first.
- Today: implicit; spans packages: no
- States: unarmed (0); frozen (now < deadline); thawed (deadline passed; queue kicked once)
- Transitions: armRestartFreeze once at listen-ready (reload.go:31-36, called at server.go:581); thaw is implicit by time; runRestartFreeze kicks the queue at the end (reload.go:53-63).
- State lives in: restartFreezeUntilNanos atomic int64 (server.go:173-174); a timer goroutine; the duration field restartFreeze (default 2 s).
- Writers: internal/daemon/reload.go (arm), testing_seams.go:51 (SetRestartFreezeForTest). Read at admit.go:1613, :2958, worker_admit.go:230, ci_dump.go:244. Not read by confine-wait or by the lifecycle.
- Validation: Trivially (one writer, once). But 'recovering' is a time guess, not a fact: the daemon does not know how many survivors exist or whether they have all re-declared, so thawed does not mean recovered.
- Crash or restart: Ephemeral; re-armed at every start.
- Tests: restart_freeze_test.go:14, :84, :117, :146 (boundary); restart_honesty_test.go:20. Adequate for what it is.
- Overlaps: The daemon lifecycle's 'recovering' phase (machine 1), which has no other representation. The duplicate queue-kick helper (reload.go:69-76 vs kickAdmitQueue in admit.go).
- Hierarchy: A sub-state of the daemon lifecycle.
- Explains findings: `admission-core/restart-brownout`, `daemon-lifecycle/confine-wait-not-restart-safe`, `daemon-lifecycle/admit-registry-mutex-vestigial`
- Should be: **merge**. Becomes the Recovering state of the lifecycle machine (1); `restartFrozenAt` becomes `lifecycle.Phase() == Recovering`. confine-wait and any 'not found' answer consult the same phase. Delete signalAdmitQueue in favour of the one kick helper.

### daemon-process/11: 11. Shutdown drain and its per-handler meaning

- Governs: What each in-flight connection and background loop does once the daemon is stopping, and when the process may exit.
- Today: implicit; spans packages: no
- States: serving; stopping signalled; handlers reacting (each its own way); connections drained; loops drained; exited cleanly; drain timed out (lock retained, hard exit)
- Transitions: close(stopping) + cancel 10 contexts (server.go:734-744) -> wait for connections, retire the evaluator, wait for 10 loops (:746-759) -> exit, or 10 s timeout -> ErrDrainTimeout -> os.Exit(1). Per handler: admit releases its lease (admit.go:2344, :2435); worker-admit and re-declare release without killing the scope (worker_admit.go:504-597, server.go:1343-1350); watch and board wait answer a terminal drain with eof (watch.go:116-190, msg_wait_sm.go:401-500); confine-wait answers E_DAEMON_UNAVAILABLE (confine_wait.go:447-452); routed verbs and store-ops ignore it and run to completion or to the hard exit.
- State lives in: The stopping channel; a sync.WaitGroup; ten done channels; retainInstance; ErrDrainTimeout holding the lock files (server.go:37-40).
- Writers: server.go:703-770 writes; seven handler files read and decide independently.
- Validation: No. There is no drain policy per connection class; each handler chose its own. Only the board machine resolves coincident wakes in favour of stopping (msg_wait_sm.go:494-500); admit's select is unprioritised. The unit file sets no TimeoutStopSec, so the 10 s limit is the daemon's alone.
- Crash or restart: A hard exit under a running handler gives its client outcome-unknown; SQLite rolls the transaction back. Leases released during drain are simply re-declared into the next daemon.
- Tests: server_test.go:430, :1028, :1089, :1147, :1211; discovery_test.go:569, :625; watch_test.go:199, :247, :355, :397; admit_drain_reason_test.go by name. Per-handler; no test states the policy as a whole.
- Overlaps: Machine 1 (it is the lifecycle's last phases) and each long-poll / lease machine's own 'terminal drain' state.
- Hierarchy: A sub-state of the daemon lifecycle; drives children 6, 7, 14.
- Explains findings: `daemon-lifecycle/shutdown-neither-cancels-nor-waits`, `daemon-lifecycle/shutdown-evaluator-grants-during-drain`, `daemon-lifecycle/confine-wait-not-restart-safe`
- Should be: **merge**. Becomes the Draining state of the lifecycle machine with a declared policy per connection kind: OneShot = cancel after a short grace and answer 'not applied, retry'; LongPoll = terminal drain; LeaseBearing = release without kill. The evaluator stops first. If the policy makes every handler cancellable, ErrDrainTimeout, retainInstance and exitOnDrainTimeout reduce to one 'stuck loop' case.

### daemon-process/12: 12. Daemon modes and settings read from the environment

- Governs: How this daemon process behaves for its whole life: real cgroups or advisory shim, and which subsystems run in off / observe / enforce.
- Today: implicit; spans packages: no
- States: confine mode: real | ci-shim; watchdog: off | observe | enforce; slice ceiling: off | observe | enforce (may be forced off at start); oom steer: off | observe | enforce (default enforce); auto-resize: off | on; pin charge: off | observe | enforce; small lane: off | on; each periodic loop: running | parked (interval 0 or 'disabled'); admission freeze hold: bounded | unbounded; launcher: managed by the unit | ad hoc
- Transitions: None after start: all are constants for the process. They are, however, rewritten after parsing: shim mode forces watchdog, slice ceiling, oom steer, auto-resize and the scope reaper off (server.go:422-445) and pin charge off (:467-472); the slice ceiling is forced off when its policy refuses (:630-650).
- State lives in: Environment variables read at start: AIRA_DAEMON_CONFINE_MODE and AIRA_DAEMON_SHIM_BUDGET_BYTES/_SOURCE/_CGROUP_PATH (shim.go:507-575); AIRA_DAEMON_WATCHDOG_MODE/_INTERVAL (paths.go:120, :133); AIRA_DAEMON_SLICE_CEILING_MODE/_INTERVAL/_RESERVE_MAX/_FREE_MIN (:158-232); AIRA_DAEMON_OOM_STEER_MODE/_INTERVAL (:242, :260); AIRA_DAEMON_AUTO_RESIZE (auto_resize.go:46); AIRA_DAEMON_PIN_CHARGE_MODE/_FACTOR (pin_charge.go:28, :48); AIRA_DAEMON_SMALL_LANE/_JOB_MAX (small_lane.go:38-42); AIRA_DAEMON_ADMIT_POLL_INTERVAL, _ADMIT_FREEZE_MAX_HOLD, _WATCH_POLL_INTERVAL, _REAP_INTERVAL, _JOURNAL_FLUSH_INTERVAL, _DISCOVERY_INTERVAL, _SCOPE_REAP_INTERVAL (paths.go:287-395); AIRA_VRAM_BUDGET (server.go:358, in NewServer, malformed value silently ignored); AIRA_ADMIT_EXCLUSIVE_WAIT_CEILING (admit.go:119); sysmon variables (sysmon_vram.go:45, :70); XDG_STATE_HOME, XDG_RUNTIME_DIR, HOME (paths.go:398-408); AIRA_DAEMON_MANAGED and INVOCATION_ID (cmd/aira/daemon_command.go:38, :65). Plus the durable install-mode record, read twice independently (shim.go:522, :549), the unit file's Environment= lines, and about 25 Server fields.
- Writers: Parsed in paths.go, shim.go, pin_charge.go, small_lane.go, auto_resize.go, admit.go, server.go; then mutated in Serve; also set directly by testing_seams.go (8 exported *ForTest setters compiled into the release binary) and by every test that builds a Server without Serve.
- Validation: Each value is validated on parse, with inconsistent strictness: a malformed watchdog interval fails start even when the mode is off (paths_test.go:227), the slice-ceiling interval is validated only when on (paths.go:181-207), a malformed VRAM budget is ignored. The effective mode after the Serve-time rewrites is only logged. A Server built without Serve has different defaults from one that served (server.go:118-121).
- Crash or restart: Re-read at every start. An ad-hoc daemon inherits the environment of whichever client spawned it (dispatcher.go:116-127 sets no Env), so a test harness's exported variables can decide the mode for every later session.
- Tests: paths_test.go:13-339; serve_env_settings_test.go:121 and :256 (coverage of every setting is pinned); shim_test.go; admit_mode_gate_test.go by name.
- Overlaps: The client resolves confine mode from the same install record on its own (internal/runner/confine_linux.go:528, confine_mode.go:301), so client and daemon can disagree; the unit file, the install record and LockInfo.CPUSlotsPerCore each hold a copy of settings that install then compares to decide a restart (install.go:1425-1448). The pending slice-limit and WSL RAM change will touch this same set of copies.
- Hierarchy: Input to the lifecycle machine's Configuring state. Not a machine.
- Explains findings: `daemon-lifecycle/test-seams-in-production-struct`, `admission-core/slice-high-above-max`, `watchdog-killers/slice-effective-config-drift`, `install-release/live-limit-verify-blocks-daemon-upgrade`, `runner-aitest/env-parsing-triplicated`, `core-entry-app/config-invalid-umbrella`, `deps-portability/watchdog-absolute-thresholds`
- Should be: **derive**. These are constants, not states. One immutable `Config` value built by one function from (environment, install record), including the shim overrides and refusals, so the effective configuration is computed in one place, logged once, exposed by a daemon verb, and identical for tests (tests pass a Config instead of poking fields). Uniform rule for malformed values. The ad-hoc spawn passes an explicit environment. Test setters move behind a build tag or into a deps struct.

### daemon-process/13: 13. Project scope cache entry and eject exclusion

- Governs: The daemon's in-memory handle on one project worktree's store, and the project-level exclusion while a project is being ejected. Purpose: build each scope once, never use a project that is being removed, and let background passes and discovery share the same handles.
- Today: implicit; spans packages: no
- States: absent; building (entry published, ready channel open); ready (view set, ready closed); failed (err set, entry deleted, ready closed); covered (worktree id recorded for discovery); discovery-quarantined (construction failed once; never retried until restart); discovery-skipped (reason remembered for log de-duplication); project in use (use count > 0); project ejecting (exclusion set; waits for use count 0); tombstoned (durable, in state.db)
- Transitions: storeForScope (server.go:1537-1622): absent -> building -> ready | failed; bootstrap (:1396-1510) builds or joins; beginEject (eject.go:103-139) deletes entries, clears covered and quarantine marks, waits on the use count; endEject (:141-145); beginProjectUse / endProjectUse (:147-173); discovery (discovery.go:33-111) reads covered and failed, writes failed and skip-logged; readyProjectViewsForUse (server.go:863-888) takes use references for the reaper and flusher.
- State lives in: Server maps under s.mu: scopes (key = root, common dir, git dir, worktree id, client-supplied config digest), ejecting, projectUses, coveredWorktrees, discoveryFailed, discoverySkipLogged, discoveryLastSummary (server.go:92-116); scopeEntry{view, err, ready} nil-ness; durable: the registry file, the tombstone and registration rows in state.db.
- Writers: internal/daemon/server.go, eject.go, discovery.go, storeops.go (:177-183), rant_target.go (not opened): one package, at least four files.
- Validation: No state type. An entry's state is the combination (in map?, ready closed?, view nil?, err nil?). A panic inside store.NewScope leaves the entry published with ready never closed, so every later request for that worktree blocks (server.go:1584-1617; the existing test at server_test.go:671 covers a panic in the later reap only). Entries are never evicted except by eject or failed construction. The quarantine mark has no exit except restart or eject. Any agent can drive the eject transition for any project.
- Crash or restart: All in-memory state is rebuilt lazily after restart (first request or the 30 s discovery pass). Eject is ordered so that a crash leaves either no change or a committed tombstone with possibly untrimmed registry / unpurged files, reported as E_EJECT_UNVERIFIED (eject.go:84-93).
- Tests: server_test.go:514, :581, :650, :671; eject_test.go:66, :146, :569, :604, :657; discovery_test.go:87, :101, :285, :345, :454, :811. Good scenario coverage; no transition table.
- Overlaps: coveredWorktrees duplicates 'a scopes entry exists for this worktree' because the registry cannot reconstruct the cache key (comment at server.go:101-104). The registry file, the state.db registration and the in-memory cache are three records of 'this worktree is known'.
- Hierarchy: Child of the daemon lifecycle. Called by connection handlers, store-ops, the reaper, the flusher and discovery through storeForScope / beginProjectUse.
- Explains findings: `daemon-lifecycle/recover-swallows-panic-wedges-admission`, `daemon-lifecycle/registry-discovery-unbounded-rescan`, `performance/registry-append-only-reparsed`, `security/eject-cross-project-over-mcp`, `store/no-gc-unbounded-growth`
- Should be: **make-explicit**. One `scopeRegistry` type in one file owning all seven maps, with per-worktree state {Building, Ready, Failed(retry policy)} and per-project state {Active(uses), Ejecting}. `Ensure`, `Use`, `BeginEject` are its only entry points; the ready barrier is closed by a defer registered at publication. covered and quarantined are derived from the registry, keyed by worktree id. Discovery becomes a plain caller.

### daemon-process/14: 14. Watch long-poll exchange

- Governs: One `watch` request on the daemon: admit against a concurrency cap, scan for events, wait, and answer events, timeout, terminal drain or cancellation.
- Today: implicit; spans packages: no
- States: admitting (slot or E_DAEMON_BUSY); initial scan / from-now sample; minimum-duration wait; waiting (poll timer, deadline, stopping, peer cancel); scan loop; terminal drain (daemon stopping, eof=true); replying; cancelled by peer
- Transitions: internal/daemon/watch.go:32-140: slot (:33-38) -> scope lookup -> from_now branch (:69-82) or loop (:84-139) with a four-way select (:112-121) mapped to a watchWake enum (:142-149); waitWatchMinimum (:151-172); watchStopping (:174-181); terminalDrain (:183-191). The reply is written by serveConnection under watch's own write deadline (server.go:1135-1139).
- State lives in: Call stack and locals (from, deadline, wake); the watchSlots semaphore; the peer-cancel goroutine in serveConnection (server.go:1127-1131).
- Writers: internal/daemon/watch.go and the watch arm of server.go:1124-1140.
- Validation: No state type; the same lifecycle is implemented explicitly, with validated transitions, by WaitExchangeSM for the board (msg_wait_sm.go:16-27, :95-124: Admitting, InitialScan, Waiting, ScanLoop, TerminalDrain, Replying, Closed). watchStopping is re-checked by hand at six points to get the priority the explicit machine states once.
- Crash or restart: Ephemeral. Client reconnects with its cursor; nothing is lost because events are durable rows.
- Tests: watch_test.go: 12 tests (:78, :131, :158, :180, :199, :247, :260, :313, :355, :377, :397, :412), including coincident-shutdown priority. Behavioural, thorough.
- Overlaps: WaitExchangeSM (same machine, second implementation) and confine-wait's hub wait (third long-poll with its own stopping rule).
- Hierarchy: Child of the connection machine (6); reads the lifecycle's stopping phase; calls the project scope registry (13).
- Explains findings: `mcp-skill-msg/board-overbuilt`, `daemon-lifecycle/confine-wait-not-restart-safe`, `test-quality/deadline-discipline-not-enforced`
- Should be: **merge**. One generic long-poll exchange machine (the existing WaitExchangeSM shape, parameterised by a scan function and a timeout mode) used by watch, board wait and confine-wait. watch.go keeps only its scan and filter. This is the natural first consumer of a shared helper.

Left out by the reader: Found but not reported as separate machines:
- Registry discovery per-worktree marks (covered, quarantined, skip-logged): folded into machine 13.
- Store-op handling (internal/daemon/storeops.go:177-218): a one-shot handler with two timeout classes, no state of its own.
- Deadline policy (internal/daemon/deadlines.go): a constant convention used by machines 4 and 6, not a machine.
- confine-wait hub (scopeWaiters, recentScopeRuns, settle grace; internal/daemon/confine_wait.go) and its client (cmd/aira/confine_wait.go:70-120): a third long-poll, named in machines 11 and 14; its job-outcome states belong to the confine/admission area.
- The cancelled-scope record (server.go:186-196), session-tier table (nil = unevaluated), VRAM 'ever requested' latch and slice-ceiling snapshot: admission-area state held on Server.
- The ten background loops' running/parked states: covered as constants in machine 12; their own off/observe/enforce logic (watchdog, slice ceiling, oom steer, auto-resize, scope reaper) belongs to other areas.
- RunSystemctl's two-attempt fallback and the managed-service identity probe (internal/daemon/service.go): treated as inputs to machine 2.
- The verb pre-routing chain in cmd/aira/dispatcher.go:151-225 and core.ClassifyRequest: a static dispatch table, not a machine.
- TUI palette dispatch attempts (dispatcher.go:554-635), the worker-admit broker process, and the board's explicit machines (msg_*_sm.go): other areas; only msg_wait_sm.go was opened, as the reference pattern.

Limits of this pass: read-only, nothing was run. The stale-PID case in machine 2 (Status reporting Running with a dead daemon's PID while a client or probe holds the lock, and Stop signalling it) is reasoned from the code and not reproduced. In machine 9 the runner admission tests and the terminal-refusal lines (admission_linux.go:669-685) are cited from the review, not opened. internal/core contains no dial site; the client connection code is in internal/daemon, internal/runner and cmd/aira. Intel code and the Gemini worktree were not opened.

## killers

Intended stack for this area, as the reader saw it: Based on what this area is supposed to do, six machines, nested, none sharing a fact.

1. Host memory pressure (one sampler, daemon). Reads MemAvailable once per tick and publishes it. Two consumers: the slice ceiling (admission area) and the watchdog episode. Thresholds come from MemTotal and the live slice cap, not fixed bytes.

2. Watchdog episode (daemon, one file) contains process teardown (one instance per victim: SIGTERM, grace, SIGKILL, outcome). Victims are uncapped cgroups only. A confine supervisor found in a victim subtree is handed to scope teardown with cause=watchdog instead of being signalled.

3. Job / lease machine (admission area, daemon) is the single owner of 'this job is queued, running, closing, gone'. It contains:
   - Scope teardown (runner, one file): Observed, Empty or Populated, KillWritten, ConfirmedEmpty or Unconfirmed, Removed, with a cause. The only code that writes cgroup.kill or rmdirs a scope.
   - Kill request (daemon, one file): Resolve, Authorise, then Cancel (lease transition) or Teardown(cause=operator).
   - Lease closed, for every scope-bearing lease: anchor lost and daemon not stopping, re-declare grace, Teardown(cause=lease-closed). The lease is released when teardown reports ConfirmedEmpty or Removed.
   - Queue admission state (open, draining, held, restart-frozen, failfast-tripped) as one enum; fail-fast is one value.

4. Scope status: a pure function in runner from kernel readings and lease presence to one enum. Read by list, top, kill and the reaper. Not a machine.

5. Reaper: a stateless reconciliation pass over scope status, for every slice with a queue. Empty and unowned: remove. Populated and unowned past the grace: Teardown(cause=lease-closed). The stale-lease pass becomes an invariant check with a diagnostic log.

6. Subsystem mode: one type and one resolver giving {configured, effective, reason} per subsystem, published by the daemon. No interlock.

Outside the daemon, install holds no state: slice limits and /etc policy are each a declared / effective / live comparison with a status enum. The oomd user-slice kill policy is removed. oom-steer is deleted, or made stateless if the headroom spec still needs it.

Where two killers act on one victim today without knowing of each other:
- Watchdog SIGTERM/SIGKILL to an uncapped `aira confine` supervisor vs that supervisor's own scope teardown (watchdog.go:397, :540-560).
- Operator `confine --kill` (daemon writes cgroup.kill) vs the supervisor's cleanup and deadline kill; the supervisor reports unattributed-sigkill.
- Stale-lease pass rmdir vs a finishing supervisor's usage read (confine_reaper.go:160-175).
- Daemon worker peer-EOF kill vs aitest supervisor.py rmdir vs orphan reaper, on one worker scope.
- systemd-oomd vs everything: it kills confine scopes directly, or the tmux scope holding their supervisors, and no aira machine is told.
- Re-declare frame vs the job's real owner: the kill decision uses frame-supplied fields (server.go:1332).
- Kernel memcg OOM (oom.group per scope) vs oom-steer's raised scores vs slice-level collateral; arbitration is left to the kernel.

### killers/1: Watchdog pressure episode

- Governs: The host memory-pressure episode seen by the daemon's memory watchdog. Purpose: decide when the watchdog may act (debounce of 3 polls, one action every other poll while critical, one 'recovered' event per episode).
- Today: implicit; spans packages: no
- States: idle (armCount=0, nothing latched); arming (1..debounce-1 consecutive polls below 8 GiB); critical-acting (criticalRun=true, cooldown counts polls to the next action); hold band (8 GiB <= MemAvailable < 16 GiB: actions stop, latched kept); latched-awaiting-recovery (acted once, waiting for >= 16 GiB); sample unevaluated (MemAvailable unreadable: arm/critical reset, latched kept)
- Transitions: One poll = one call of evaluateWatchdog (internal/daemon/watchdog.go:207-292). mem unreadable -> reset arm/critical/cooldown, emit 'unevaluated'. avail >= 16 GiB -> full reset, emit 'recovered' if latched. 8 <= avail < 16 -> reset arm/critical/cooldown, keep latched. avail < 8 and not criticalRun -> armCount++; at 3 -> emit 'trip', snapshot /proc, call handleArmed; acted -> latched=criticalRun=true, cooldown=1; not acted (no offender: 'defer') -> criticalRun=false. avail < 8 and criticalRun -> cooldown-- or act again. Snapshot error -> armCount=0, emit 'unevaluated'.
- State lives in: A local `watchdogState{armCount, latched, criticalRun, cooldown}` (watchdog.go:103-108) on the runWatchdog goroutine stack (watchdog.go:171). Nothing persisted. Thresholds are compile-time constants 8 GiB / 16 GiB / 2 GiB victim (watchdog.go:22-25). Audit trail: one SQLite row per ready project plus journald (watchdog.go:921-941).
- Writers: One file, one package: evaluateWatchdog and its `act` closure (watchdog.go:222-291). Tests build the struct directly.
- Validation: No. Four independent fields set by plain assignment. Representable but meaningless: criticalRun=true with latched=false, cooldown>0 with criticalRun=false, armCount>0 with criticalRun=true. Unreached today only because there is a single writer.
- Crash or restart: State is lost: the new daemon starts idle and needs 3 fresh polls (6 s at the 2 s interval) before acting; a latched episode never emits its 'recovered'. While handleArmed runs (5 s grace + 1 s settle) the loop is blocked, so no sample is taken during a kill.
- Tests: Transition-level, against the struct fields: watchdog_test.go:146-486 (debounce, hold band, cooldown cadence, mem-read failure, defer does not latch). Good coverage, but keyed on counters and booleans, not named states.
- Overlaps: 'How much memory pressure is the host under' is decided four times with unrelated thresholds: this machine (MemAvailable 8/16 GiB); the slice ceiling (sliceceiling.go, freeMin, tied to the watchdog only by a constant comparison at sliceceiling.go:322-328); oom-steer fullness (slice anon 90%/80%, oomsteer.go:76-88); systemd-oomd (PSI 40% for 10 s, assets/oomd/oomd-overrides.conf). They disagree in practice: oomd made 15 kills with at least 25.8 GiB MemAvailable while this machine stayed idle. The thresholds are absolute, so the pending WSL RAM-size change alters what they mean without any code change.
- Hierarchy: Parent of 'Watchdog per-target signal escalation'. Gated by 'Subsystem mode / effective authority'. Sibling consumer of the same MemAvailable reading as the slice-ceiling machine (admission area).
- Explains findings: `watchdog-killers/watchdog-thresholds-absolute`, `deps-portability/watchdog-absolute-thresholds`, `watchdog-killers/oomd-kills-agent-sessions`, `watchdog-killers/watchdog-kill-path-coupling`
- Should be: **make-explicit**. A named state type (Idle, Arming(n), Critical(cooldown), Hold, with Latched as one flag of the episode) and a single `Sample(available, ok) -> action` transition function in one file; the act side-effects stay outside it. Thresholds derived from MemTotal at start, or enforce refused when MemTotal <= the recover threshold (the slice-ceiling policy already refuses bad parameters this way). One MemAvailable sampler publishes; the watchdog and the slice ceiling consume the same reading.

### killers/2: Watchdog per-target signal escalation

- Governs: One selected offender process subtree during one watchdog action. Purpose: SIGTERM, wait 5 s, SIGKILL if still alive and pressure persists, record what happened to each target.
- Today: implicit; spans packages: no
- States: offender selected (largest uncapped, claude-descended, >= 2 GiB, not protected); would_signal (observe mode, or interlock refused: 'degraded_to_observe'); pidfd opened; skipped (revalidation failed: start-time mismatch, now capped, now protected); intent: about_to_sigterm; signal_sent,delivered; already_exited; signal_failed (kept as a survivor); degraded_no_signal (pidfd ENOSYS); grace elapsed, pressure cleared -> outcome exited|unresolved; intent: about_to_sigkill; escalated_sigkill; final outcome after 1 s settle: exited | unresolved
- Transitions: All inside handleArmed (watchdog.go:360-515): selectOffender -> mode check -> interlock -> offenderSubtree (:397, every descendant) -> pidfd_open each -> revalidate -> emit intent -> SIGTERM -> sleep grace -> re-read MemAvailable -> revalidate -> emit intent -> SIGKILL -> sleep settle -> targetStateAfterGrace.
- State lives in: Goroutine position in handleArmed plus local slices (`opened`, `survivors`, `escalated`) and counters (`terminalTargets`, `delivered`, `unsupported`). Outcomes exist only as free-text strings in watchdogEvent.Outcome. Kernel side: pidfds held for the duration.
- Writers: One function in one file (watchdog.go:360-515). Outcome strings are composed inline at 12 places.
- Validation: No state type. targetStateAfterGrace returns "unresolved" from both non-exited branches (watchdog.go:524-533), so 'still alive after SIGKILL' cannot be said. A target whose SIGTERM failed stays in `survivors` and is SIGKILLed later. Return value `acted` mixes delivered, all-exited and unsupported.
- Crash or restart: Daemon dies between SIGTERM and SIGKILL: the victim has had SIGTERM only, the audit ends at 'about_to_sigterm' or 'signal_sent' with no final outcome, pidfds are gone, and the new daemon starts idle.
- Tests: Sequence-level with fake deps: watchdog_test.go:752-1033 (TestEnforceOrdersTermGraceKillAndSettle, TestEnforceRevalidatesEveryTargetAndReportsHonestFacets, TestSignalErrorsAreHonest). No test names the outcome set as a closed vocabulary.
- Overlaps: (1) Third copy of 'signal, grace, kill, confirm': the ci-shim supervisor (runner/confine_shim_linux.go:505-527) and the fail-fast sweep (daemon/confine_failfast.go:154-161, no start-time check) do the same with different rules. (2) Victim overlap with the scope-teardown machine: the subtree includes `aira confine` supervisors, which sit in the session's uncapped cgroup; revalidation checks only the pid's own cgroup (watchdog.go:540-560). SIGTERM makes the supervisor cgroup.kill its capped job, reported as supervisor-signal:SIGTERM with no watchdog attribution; the SIGKILL 5 s later can kill the supervisor mid-cleanup and leave a populated scope with no lease. Neither the supervisor nor the lease table is told the watchdog acted.
- Hierarchy: Child of the pressure episode. Should call the scope-teardown machine through its API when a target is a confine supervisor.
- Explains findings: `watchdog-killers/watchdog-outcome-always-unresolved`, `watchdog-killers/watchdog-subtree-hits-supervisors`, `watchdog-killers/watchdog-attribution-claude-only`, `watchdog-killers/watchdog-kill-path-coupling`
- Should be: **make-explicit**. A small process-teardown machine, one instance per target: Selected -> Termed -> (Exited | Killed -> Exited | Survived) with Skipped and Unresolved as explicit terminals; exit observed by polling the pidfd already held. The same helper serves fail-fast and shim. Victims chosen by cgroup (uncapped, outside the protected set), ranked by subtree RSS; a confine supervisor in the subtree is routed to scope teardown with cause=watchdog instead of being signalled. Audit written after the signal, from a buffered channel, once.

### killers/3: Subsystem mode and effective authority (off / observe / enforce)

- Governs: For each daemon subsystem that can act on other processes (watchdog, slice ceiling, oom-steer, auto-resize, pin-charge): whether it is off, only reports, or acts. Includes the watchdog's per-action 'interlock' that downgrades enforce to observe.
- Today: implicit; spans packages: yes
- States: configured: off; configured: observe; configured: enforce; effective: forced off (ci-shim); effective: disabled (invalid deps or refused policy); effective: degraded_to_observe (interlock not obtained); effective: degraded_no_signal (pidfd unsupported)
- Transitions: Start-up only for the configured value: env -> parser -> local variable in Serve. Overrides: shim mode sets four modes off (daemon/server.go:443-447); slice-ceiling policy refusal sets off (server.go:652-654); invalid watchdog deps log and return (watchdog.go:166-169); invalid oom-steer config parks (oomsteer.go:274-279). Per action: interlock = flock on $XDG_RUNTIME_DIR/aira-memory-watchdog.lock plus `systemctl --user is-active whale-watchdog` with a 2 s timeout (watchdog.go:851-910); any failure -> would_signal only (watchdog.go:381-392).
- State lives in: Environment= lines in the installed unit (internal/install/assets/aira-daemon.service.in:9-13); the live process environment; local variables in Serve (server.go:387-404); a lock file in XDG_RUNTIME_DIR; the state of an external unit (whale-watchdog) that no longer exists on this box. oom-steer and auto-resize have no unit line at all.
- Writers: More than one package and five copies of one enum: daemon/paths.go:111-130 (watchdogMode, default off), paths.go:157-168 (sliceCeilingMode, default off), paths.go:241-252 (oomSteerMode, default ENFORCE although the comment at :236-240 says default-OFF), daemon/auto_resize.go:24-55 (default enforce), daemon/pin_charge.go:28-36. Install side: install.go:42-64 (defaults), :690-812 (resolveDaemonModes, regex over the installed unit text), :1765-1804 (render), install/mode.go:329-336 and :761-765 (shim and real env lists).
- Validation: Each env value is validated, but the effective mode is not a value anywhere: nothing can ask the daemon what a subsystem is actually doing. `aira install --status` prints the configured variable (install.go:639-663, :2645-2652). oom-steer and auto-resize run in enforce on an installed box with no flag and no status line; install.go:53 still describes oom-steer as 'forced off'.
- Crash or restart: Re-read from the environment on restart. A hand-edited or unparsable unit line silently falls back to the per-subsystem default, which differs by subsystem (install.go:665-690).
- Tests: Per subsystem and incidental: TestOOMSteerConfigFromEnv (oomsteer_test.go:638), TestRunWatchdogOffParksAndDrains and TestRunWatchdogInvalidDepsFailsLoudWithoutActing (watchdog_test.go:1058-1104), TestMachineInterlockCannotConfirmAndHeldLock (:1218), install mode-preservation tests. No test covers effective mode as one thing.
- Overlaps: Unit file text, live Environment, in-process variable and shim override are four records of one setting. The interlock duplicates the 'one daemon per state dir' guarantee (v0.34) and depends on a retired external machine.
- Hierarchy: Parent gate of the watchdog episode, oom-steer, the slice ceiling and auto-resize; child of the daemon lifecycle and the install mode record.
- Explains findings: `watchdog-killers/watchdog-kill-path-coupling`, `watchdog-killers/oomsteer-never-exercised`, `capability-product/no-health-verdict`, `install-release/install-size-and-minimum`
- Should be: **merge**. One `subsystemMode` type and one resolver that returns {configured, effective, reason} per subsystem, built once at start and published on a daemon status call that `aira install --status` reads. Every subsystem takes the effective value; 'observe' wording ('would_X') comes from one wrapper. Delete the interlock entirely (about 95 lines plus tests) and all whale references in the daemon.

### killers/4: OOM-steer: slice fullness and per-scope oom_score_adj

- Governs: Which confine scopes have their processes' oom_score_adj raised from the class baseline (500) to 1000 while the slice is nearly full and the scope is over its booking. Purpose: bias the kernel OOM killer toward over-budget jobs.
- Today: implicit; spans packages: yes
- States: slice not full; slice full (entered at 90% anon of memory.max, left below 80%); scope at baseline; scope steered to 1000; scope 'would be steered' (observe mode, recorded as if applied); unevaluated (slice unresolvable or unreadable; log rate-limited)
- Transitions: Every 250 ms, evaluateOOMSteer (internal/daemon/oomsteer.go:131-246): resolve slice -> read slice parts -> hysteresis -> early return when not full and nothing applied (:147) -> per ledger scope: anon minus booking > 64 MiB -> want 1000, else baseline -> write every pid in the subtree -> record in `applied`; scopes that left the ledger are restored and forgotten.
- State lives in: `oomSteerState{path, full, applied map[scopeID]int}` on the goroutine stack (oomsteer.go:57-63, :280) and, as the real state, /proc/<pid>/oom_score_adj of every process in the scope (runner/oomsteer_linux.go:37-55). The baseline is also written by the confined child itself at exec, from AIRA_CONFINE_OOM_SCORE_ADJ read in the launcher's environment; the daemon reads the same variable from its own (runner/oomsteer.go:53-76).
- Writers: Two packages and two processes: daemon/oomsteer.go:131-246 (decision and shadow map), runner/oomsteer_linux.go (kernel writes), the confine setup child (kernel write of the baseline).
- Validation: No. `applied` is a shadow of kernel state: observe mode stores values that were never written (oomsteer.go:227); a partial write (Failed > 0) is stored as applied (:239); a baseline that differs between daemon and launcher environments is undetected.
- Crash or restart: Daemon restart empties `applied`. If the slice is no longer full the pass returns at :147 and a steered scope keeps 1000 for the rest of its life. A changed slice path drops the map the same way (:137-139).
- Tests: 23 behavioural tests through fakes (oomsteer_test.go:144-703) and a real-cgroup file. None for restart with a steered scope.
- Overlaps: Bookings come from the admission ledger (admitScopeBudgets, oomsteer.go:329-352; its comment says worker scopes are included, the code skips sub-reservations). It competes with memory.oom.group on each scope and with systemd-oomd over who dies. It has produced no log line since 2026-12-16.
- Hierarchy: Child of subsystem mode; reads the lease machine (admission) and the scope cgroup; contains nothing.
- Explains findings: `watchdog-killers/oomsteer-never-exercised`, `performance/slice-path-reresolved-4hz`
- Should be: **delete**. Delete the subsystem (about 540 code and 1,200 test lines), keeping the class-baseline constants. This reverses a recorded dependency (docs/superpowers/specs/2026-11-15-cap-headroom-design.md:41-46 makes steering a precondition for headroom k > 1), so it needs the owner's word. If kept: make it stateless. Each pass computes the wanted value from kernel readings and the ledger and writes it, with no `applied` map, so a restart cannot strand a raised scope.

### killers/5: Confine scope teardown (kill, confirm empty, remove)

- Governs: One cgroup scope `<slice>/.aira-<scopeID>` being ended. Purpose: deliver SIGKILL to the whole subtree, establish that it is empty, remove the directory, and say honestly which of those happened.
- Today: implicit; spans packages: no
- States: population not established; empty: nothing to kill; populated; kill written (SIGKILL delivered); confirmed empty; unconfirmed (timeout or read error after the write); removed (rmdir ok or already gone); remove failed
- Transitions: gate read (leaf cgroup.procs and/or subtree cgroup.events) -> write cgroup.kill -> waitEmpty (2 s, or 5 s for workers) -> rmdir. Triggers: job exit, supervisor SIGINT/SIGTERM, --timeout / --cpu-timeout, launch abort, teardown attestation, operator `confine --kill`, worker relay EOF, reaper pass.
- State lives in: The cgroup directory itself: its existence, cgroup.procs, cgroup.events `populated`, the cgroup.kill write. No stored state. In the supervisor: `cleanupOnce`, `started`, `interrupted`, `runEnded` (runner/confine_linux.go:1276-1340).
- Writers: One package (runner), four files, at least seven sites, run from two processes (supervisor and daemon) plus Python: confine_linux.go:3737-3761 cleanupConfineScopeWithWait; :3076-3104 killConfineScope (deadline); :1667-1672 abortStarted; scope_monitor_linux.go:387-425 attestScopeTeardown; confine_manage_linux.go:762-897 killConfineWithDeps (daemon --kill); :562-603 KillAndRemoveWorkerScope (daemon); :465-535 reap paths (daemon); primitive cgroup_linux.go:373-386. The ci-shim analogue is confine_shim_linux.go:505-527; aitest's supervisor.py also rmdirs worker scopes (not opened).
- Validation: Each site has its own gate, timeout and result type: confineKillResult{Empty,Started,Completed} (confine_linux.go:3004-3008); ConfineKillResult{Status,Phase} with ErrConfineKillDelivered and three error codes (confine_manage_linux.go:869-897); scopeTeardownResult{Observed,Empty,Waited,Gap,Escape,DescendantKilled}; a bare bool; the deadline strings fired-kill-completed / -unconfirmed / fired-not-executed / fired-unevaluated. Deadline uses a two-read gate, --kill the subtree read only, cleanup kills unconditionally, the worker kill has no gate. Nothing serialises two actors on one scope; correctness rests on cgroup.kill being idempotent and ENOENT/ENODEV being tolerated.
- Crash or restart: Supervisor dies by anything other than SIGINT/SIGTERM (SIGKILL, SIGHUP, SIGPIPE, an oomd kill of its tmux scope): the scope stays populated, its lease is dropped on socket EOF, and nothing finishes the teardown, because the reaper only removes empty scopes. Daemon dies after writing cgroup.kill for --kill: the kill happened, the explicit lease release at daemon/confine_manage.go:513 is skipped, socket EOF covers it.
- Tests: Per site: confine_manage_linux_test.go, confine_deadline_linux_test.go, confine_deadline_danger_linux_test.go, nested_scope_cleanup_linux_test.go, external_cgroup_kill_probe_linux_test.go, worker_scope_convergence_linux_test.go. Real-cgroup tests can skip and still record a pass. No test has two actors on one scope.
- Overlaps: 'This scope is being or has been torn down' is known separately by the supervisor, the daemon kill handler and the reaper. Lease release is decoupled from it and inconsistent: the supervisor releases even when emptiness was not confirmed (confine_linux.go:1928-1929 then the unconditional defer at :1184); the daemon releases only on a confirmed kill (confine_manage.go:513); the stale-lease pass releases on a successful rmdir. Collisions where two killers act on one scope unaware of each other: operator --kill vs the supervisor's own cleanup (supervisor reports 'unattributed-sigkill'); reaper rmdir vs the supervisor's exit window (confine_reaper.go:160-175); daemon worker kill vs supervisor.py rmdir vs orphan reaper; systemd-oomd killing a scope or the session that holds its supervisor; the watchdog via supervisors.
- Hierarchy: Child of the job/lease machine (admission) and of the scope lifecycle. Called by kill request, deadline, signal handler, lease-close and reaper. Contains nothing.
- Explains findings: `watchdog-killers/orphan-populated-scope`, `runner-confine/supervisor-death-orphans-job`, `runner-confine/no-grace-real-mode`, `runner-confine/kill-verb-unattributed`, `runner-confine/lease-released-before-scope-empty`, `deps-portability/gates-skip-real-cgroup`, `honesty-errors/confine-runs-ledger-collapses-unknowns`
- Should be: **merge**. One teardown machine in runner, one file: Observed -> Empty | Populated -> KillWritten -> ConfirmedEmpty | Unconfirmed -> Removed, with inputs cause (operator:<owner>, deadline:wall|cpu, signal:<name>, lease-closed, watchdog, reaper), optional grace before the kill, and confirm timeout; one result type that every surface renders. All seven sites call it; the reaper enters at Empty. The cause is carried to the lease so the trailer and the confine_runs row read it instead of guessing. Lease release follows ConfirmedEmpty/Removed and has one owner.

### killers/6: Kill request (confine --kill / --steal, including queued cancel)

- Governs: One operator or agent request to stop one job by name, supervisor PID or scope id. Purpose: resolve the selector, check ownership, cancel a queued job or kill a running one, audit it, release its reservation.
- Today: implicit; spans packages: yes
- States: received; owner argument invalid; slice path resolved; queued match -> owner check -> cancelled (phase=queued); ci-shim running job: refused; no match (E_CONFINE_NOT_FOUND); admitted but not launched (retry); ambiguous selector; ownership refused; scope empty: not launched / supervisor gone; kill written; killed and confirmed (audit, lease released); kill delivered but unconfirmed (audit confirmed=false, lease kept)
- Transitions: daemon/confine_manage.go:461-514: cancelQueuedConfine first (confine_kill_queued.go:106-140: waiter admitQueued -> admitRejected with outcome cancelled, scope id added to a tombstone map) -> shim refusal -> runner.KillConfine (confine_manage_linux.go:762-897: list, select, CheckConfineOwner, open, subtree-empty gate, cgroup.kill, waitEmpty 2 s) -> logConfineKill -> releaseActiveConfine.
- State lives in: Request-scoped goroutine. Tombstones: Server.cancelledScopes map plus cancelledScopeOrder slice, 30 min, memory only (confine_kill_queued.go:47-104). Audit: one journald line (confine_kill_queued.go:242-245).
- Writers: Three packages: daemon/confine_manage.go:461-514, daemon/confine_kill_queued.go, runner/confine_manage_linux.go:762-897, runner/confine_manage.go:94-115 (owner guard). The TUI applies a different steal policy per key (cmd/aira/tui_inline.go:153-248, per the review).
- Validation: Outcome is a (result, error code) pair assembled across two packages; there is no request state type. Ownership is caller-declared. After 'delivered but unconfirmed' the processes are dead and the lease stays booked until the supervisor's socket closes. The tombstone is lost on daemon restart, so a cancelled client that reconnects can queue again (stated at confine_kill_queued.go:52-53).
- Crash or restart: Daemon restart mid-request: a queued cancel already applied is forgotten with the tombstone; a running kill already written is not audited.
- Tests: Outcome-level: daemon/confine_manage_test.go:39-130 (retained outcomes do not release; exactly-once release), queued-cancel tests, runner/confine_kill_wording_linux_test.go.
- Overlaps: 'Cancelled' is stored twice (waiter state and tombstone map). 'Who killed it' is in the daemon journal only: the supervisor prints unattributed-sigkill and the confine_runs row has no cause. Scope status is re-derived here (grantedConfineMatch, confine_manage.go:489) separately from the listing and the reaper.
- Hierarchy: Parent caller of scope teardown; acts on the lease machine (admission); uses the scope-status derivation.
- Explains findings: `runner-confine/kill-verb-unattributed`, `watchdog-killers/self-steal-habit`, `security/ownership-controls-are-advisory`, `tui-top-board/top-mutation-policy-inconsistent`, `cli-face/confine-ten-modes-one-verb`
- Should be: **make-explicit**. A thin request machine in one daemon file: Resolve (through the one scope-status function) -> Authorise -> either Cancel (lease machine transition) or Teardown(cause=operator:<owner>) -> Record. 'Cancelled' becomes a terminal lease state retained for N minutes inside the lease machine, replacing the side map. One authorisation rule shared by CLI, MCP and TUI; the audit line carries peer pid and a self/foreign flag.

### killers/7: Orphan-scope reaper

- Governs: Scope directories under the default slice that no live job owns. Purpose: remove empty leftovers after their supervisor is gone.
- Today: implicit; spans packages: yes
- States: not a candidate: leaf-populated; not a candidate: supervisor alive or unknown; not a candidate: younger than 2 min; not a candidate: pending; not a candidate: live lease; candidate; proven empty (subtree, fd-anchored); removed; skipped
- Transitions: Every 5 min (daemon/confine_reaper.go:12-33): list scopes -> predicate orphanedConfineScopeCandidates (runner/confine_manage.go:1248-1265) -> open tree by fd -> subtree-empty proof -> rmdir bottom-up (runner/confine_manage_linux.go:465-501, :620-700). Never kills.
- State lives in: Nothing stored. Inputs: the cgroup directory, cgroup.procs, age, kill(pid,0) on the PID decoded from the scope id, and the daemon's lease table (hasLiveLease, daemon/confine_manage.go:83-104).
- Writers: Two packages: daemon/confine_reaper.go:35-64 (pass, default slice only, :36) and runner (predicate and rmdir).
- Validation: A positive-proof chain; the kernel refuses rmdir of a non-empty cgroup. The predicate uses leaf `Populated` while every other consumer uses the subtree reading. The state 'populated, supervisor dead, no lease' is recognised by the listing as 'unsupervised' (cmd/aira/main.go:3971-4018) but no machine has an edge out of it.
- Crash or restart: Stateless; the next pass repeats the work.
- Tests: runner/confine_manage_linux_test.go (reap, repopulated-after-proof), daemon/scan_removed_test.go; the predicate is table-tested.
- Overlaps: 'The supervisor is dead' is decided three ways: here by pidIsDead (bool), by the listing's probeSupervisorLive (tri-state, same syscall, confine_manage_linux.go:711-744), and by the lease machine through socket EOF. Worker scope directories have three removers (this pass, the daemon peer-EOF kill, supervisor.py).
- Hierarchy: Caller of scope teardown at its 'empty' entry; reader of the lease machine; sibling of the stale-lease pass in one goroutine.
- Explains findings: `watchdog-killers/orphan-populated-scope`, `runner-confine/supervisor-death-orphans-job`, `capability-product/unserved-contention`
- Should be: **derive**. Keep as a stateless reconciliation pass over the single scope-status function, for every slice the daemon has a queue for. Add the missing edge: Unsupervised (populated, lease closed, supervisor dead, past the re-declare grace) -> Teardown(cause=lease-closed). Once lease-close triggers teardown directly, this pass is only the backstop for scopes left by a daemon that was down.

### killers/8: Stale granted-lease reclaim

- Governs: A reservation that has been 'granted' for 15 minutes or more while its scope is empty. Purpose: free the booking when the connection that should have released it is somehow still open.
- Today: implicit; spans packages: no
- States: granted, younger than 15 min (ignored); candidate (granted >= 15 min, has scope id and grantedAt); still actionable (same waiter pointer, still granted and accounted); scope physically removed as empty; re-validated; discharged from the ledger; abandoned (any check failed)
- Transitions: Same 5-min goroutine as the orphan reaper. staleGrantedLeases (daemon/confine_reaper.go:176-197) -> staleLeaseStillActionable (:287-295) -> runner.ReapScopeIfEmpty -> dischargeReapedStaleLease (:266-282) -> releaseAdmitWaiterLocked.
- State lives in: admitWaiter fields in daemon memory (state, accounted, scopeID, grantedAt) and the scope directory.
- Writers: This pass: one file (daemon/confine_reaper.go:170-333). The lease state it changes is also written by admit.go release paths, the kill-drop release (confine_manage.go:106-127), socket-EOF release and auto-resize.
- Validation: Validated twice under the queue lock with pointer identity (ABA-safe). It exists for a state nobody has explained: 'lease granted, connection open, scope empty for 15 min' (seen 2026-12-20 at 18m7s and 18m23s). It can rmdir a scope in a finishing supervisor's own exit window, which turns that job's usage read into unevaluated (documented at :160-175). Scope-less reservations are excluded.
- Crash or restart: Stateless.
- Tests: 12 tests, close to transition-level: confine_reaper_linux_test.go:161-310, confine_reaper_reap_linux_test.go:49-241 (replacement with the same scope id, already-released lease, escaped leader).
- Overlaps: The lease and the scope directory are two records of 'this job is running'; this pass exists only because they can disagree. It has the opposite gate to the orphan reaper (that one refuses on a live lease; this one requires it).
- Hierarchy: Acts on the lease machine; calls scope teardown at 'empty'.
- Explains findings: `watchdog-killers/stale-lease-unexplained`, `runner-confine/lease-released-before-scope-empty`
- Should be: **merge**. Fold into the lease machine as an invariant check: a lease is held exactly while its scope has not been confirmed removed, and the daemon owns teardown at lease close. Until the cause is known keep the pass, and at reclaim log the supervisor's liveness, cmdline and wait state. Cut the 120-line comment block to the invariant.

### killers/9: Lease close triggers scope kill (worker peer-EOF)

- Governs: An aitest worker's reservation whose relay connection closed. Purpose: kill and remove the worker's sibling scope, since nothing above it will.
- Today: implicit; spans packages: yes
- States: lease anchored to a connection; peer EOF seen; released: this connection was the anchor (discharged); released nothing (a newer connection is the anchor); daemon stopping (never kill); scope killed and removed (5 s bound); kill failed (logged only)
- Transitions: select on peer context vs s.stopping -> release() -> re-check stopping -> if discharged -> killWorkerScope (daemon/server.go:1200-1212) -> runner.KillAndRemoveWorkerScope.
- State lives in: The waiter's anchor connection, the `s.stopping` channel, a local `discharged` bool, and in the re-declare path the ParentScopeID taken from the client's frame.
- Writers: Two inline copies in two files: daemon/worker_admit.go:575-597 and daemon/server.go:1325-1348; kill helper server.go:1200-1212; runner/confine_manage_linux.go:562-603.
- Validation: Gates are inline and duplicated. The re-declare copy decides 'this is a worker' from the frame's ParentScopeID (server.go:1332), not from the stored lease, so a same-user client can re-anchor another job's lease and have the daemon cgroup.kill an ordinary job's scope with no audit line. Ordinary job scopes have no lease-close edge at all.
- Crash or restart: Graceful restart: connections close under s.stopping, nothing is killed, workers re-declare. Daemon SIGKILLed: no kill, the new ledger starts empty, workers keep running until they re-declare or their parent ends.
- Tests: TestReDeclareOrdinaryScopedAdmitPeerEOFDoesNotKill (empty frame parent only); TestReDeclareReanchorParentMismatchNotGated pins the gap; runner/worker_scope_convergence_linux_test.go.
- Overlaps: supervisor.py removes the same directory; the orphan reaper sweeps what both leave. It is the only place where 'lease closed' and 'scope torn down' are tied together, and only for workers.
- Hierarchy: A transition of the lease machine (admission) that calls scope teardown.
- Explains findings: `security/ardr-redeclare-takeover`, `watchdog-killers/orphan-populated-scope`, `runner-confine/supervisor-death-orphans-job`
- Should be: **merge**. Make it one 'lease closed' transition in the lease machine for every scope-bearing lease: Closed (anchor lost, daemon not stopping) -> re-declare grace -> Teardown(cause=lease-closed), decided from stored lease fields only and audited. This removes the accepted orphan gap, the 'never kill -9 the supervisor' rule, the frame-trust hole, and most of the need for the stale-lease pass.

### killers/10: Fail-fast latch and sweep (ci-shim only)

- Governs: One slice queue after a --fail-fast job failed. Purpose: refuse all further admissions and signal every running job except the one that failed.
- Today: implicit; spans packages: yes
- States: open; tripped (latched for the daemon's life); real-cgroup daemon: no-op (Applied=false); per running job: SIGUSR1 sent, not confirmed; trigger job: exempt
- Transitions: confine-failfast request -> shim check (daemon/confine_failfast.go:26-32) -> tripFailfast: set queue.failfastTripped, collect granted waiters' supervisor PIDs under lock, signal outside it (:86-134) -> evaluator rejects every queued waiter with E_ADMIT_FAILFAST_TRIPPED (daemon/admit.go:2913, :2935). Supervisor side: maybeSendFailfastTrip after runEnded (runner/confine_linux.go:2026-2047).
- State lives in: `sliceQueue.failfastTripped` bool in daemon memory (admit.go:997); the supervisor's signal source registered only in shim mode; trailer value failfast-cancelled.
- Writers: Set at confine_failfast.go:97 only; read in admit.go. Two files in one package, plus the runner half.
- Validation: Set-only bool. Signals a PID decoded from the scope id with no start-time check (weaker than the watchdog; documented at :140-155).
- Crash or restart: A shim daemon restart loses the latch, so later legs of the CI run are admitted.
- Tests: 10 tests: confine_failfast_test.go:59-445 (latch survives queue prune, real mode no-op, trigger skipped, best-effort sweep).
- Overlaps: A fourth 'this queue is not admitting' condition beside exclusive drain/held, the restart freeze and the fairness freeze, each stored differently on sliceQueue. Its signalling duplicates the watchdog's pidfd path.
- Hierarchy: A state of the slice-queue admission machine; its sweep should call the shared process-teardown helper.
- Explains findings: `admission-core/booking-stack-collapse`, `cli-face/confine-ten-modes-one-verb`
- Should be: **merge**. Make 'tripped' one value of a single queue-admission state enum (open, draining, held, restart-frozen, failfast-tripped) owned by the admission queue machine; the sweep uses the shared signal helper with start-time revalidation.

### killers/11: Scope liveness status (derived for list, top, kill and reaper)

- Governs: What a confine scope is doing right now, as shown to operators and used to pick reaper and kill behaviour.
- Today: implicit; spans packages: yes
- States: admitted, not launched (lease, no directory); pending; running (subtree populated); unsupervised (populated, supervisor dead); idle (empty, supervisor alive); orphaned (empty, supervisor dead); no (empty, supervisor unknown); unevaluated; gone
- Transitions: None stored; recomputed from (leaf count, subtree populated, supervisor probe, lease presence, age) at each reader.
- State lives in: cgroup directory and cgroup.events, a kill(pid,0) probe, the daemon lease table.
- Writers: No writer; derived in three packages: cmd/aira/main.go:4009-4027 (LIVE column, six values); cmd/aira/tui_top.go:931-934 (its own shorter rule); cmd/aira/tui_board_viewmodel.go:246; runner/confine_manage.go:1254-1263 (reaper candidacy, leaf count); runner/confine_manage_linux.go:865-872 (kill reply wording); daemon/confine_manage.go:156-175 and :489 (queued-vs-running dedupe, admitted-not-launched).
- Validation: Not applicable to a derivation, but the copies differ: two population sources, bool vs tri-state supervisor liveness, and the lease veto applied in some copies only. Two surfaces can name one scope differently.
- Crash or restart: None; recomputed.
- Tests: One test references confineLiveStatus; the reaper predicate and kill wording are tested separately. No shared table.
- Overlaps: Every machine above that asks 'is this scope alive, empty, owned'.
- Hierarchy: Read-only view over the scope lifecycle and the lease machine; input to kill request, reaper and both TUIs.
- Explains findings: `watchdog-killers/orphan-populated-scope`, `runner-confine/scope-integrity-mostly-unverified`, `tui-top-board/top-mutation-policy-inconsistent`
- Should be: **derive**. One `ScopeStatus(observation) -> enum` function in runner with an exhaustive table test, returned on the list wire so the CLI, both TUIs, the kill reply and the reaper all read the same value.

### killers/12: Slice memory limits: declared vs effective vs live

- Governs: The memory cap and soft limit of aira.slice. Purpose: make the cap real (controller delegated, live value equals what install declared) and report it.
- Today: implicit; spans packages: no
- States: not installed; pending re-login (delegation drop-in present, controller not delegated or live value differs); active (live memory.max equals declared); drifted by an out-of-band drop-in (not representable today); soft limit inert: memory.high above memory.max (not representable today)
- Transitions: `aira install`: compute limits (internal/install/install.go:1640-1662, refuses high > max only for the values it renders) -> publish unit -> verifyLiveLimits exact equality (:2455-2478, called at :1360, before the daemon unit is published and restarted) -> status via memoryEnforcementState (:2139-2160). Outside aira: `systemctl set-property` writes user.control drop-ins.
- State lives in: The managed unit (assets/aira.slice.in rendered into ~/.config/systemd/user/), drop-ins under user.control/aira.slice.d/, the live cgroup files memory.max and memory.high, and the daemon's own per-pass read of the slice maximum.
- Writers: install.go (several functions in one large file); systemd on behalf of anyone who runs set-property; the daemon only reads.
- Validation: Install validates its own rendering only. Live state on this box is memory.high 60 GiB above memory.max 50 GiB with two user.control drop-ins; status prints both and calls delegation 'active'. A mismatch maps to 'pending re-login', the wrong name. A verify failure aborts install part-way and leaves the new client talking to the old daemon.
- Crash or restart: Install is a multi-step sequence with no progress record; a failure leaves a partial install and re-running is the only recovery.
- Tests: TestMemoryEnforcementTriStateRequiresControllerAndCapReadback and TestStatusReportsHonestMemoryEnforcementTriState (internal/install/oomd_delegation_test.go:257-335). None for out-of-band drop-ins or high > max.
- Overlaps: Three records of one cap (unit, drop-ins, live cgroup) and a fourth unrelated sizing in the daemon: watchdog thresholds and slice-ceiling policy in absolute bytes. The owner's pending change to slice limits and WSL RAM size lands on exactly this disagreement.
- Hierarchy: Parent configuration of the slice-ceiling and admission machines; child of install.
- Explains findings: `install-release/live-limit-verify-blocks-daemon-upgrade`, `watchdog-killers/slice-effective-config-drift`, `admission-core/slice-high-above-max`, `operational-evidence/live-slice-misconfigured`, `capability-product/no-health-verdict`
- Should be: **derive**. One reconciliation function returning {declared, effective (systemctl show incl. DropInPaths), live} and a status enum (absent, pending-relogin, active, drifted(by which file), high-inert). Used by install, --status and daemon start. Slice verification failure is reported but does not block the daemon leg. Consider deleting MemoryHigh and MemorySwapMax from the slice template.

### killers/13: /etc system policy: oomd, delegation and sysctl drop-ins

- Governs: Six root-owned files that turn on memory delegation, tune systemd-oomd and raise an inotify limit. Purpose: make the slice cap enforceable and have oomd act before the kernel.
- Today: implicit; spans packages: no
- States: per file: absent; per file: stale (content, mode or owner differs); per file: current; sysctl value live / not live; systemd-oomd active / inactive; summary healthy / not healthy; partial /etc install
- Transitions: `sudo aira install`: preflight all targets -> publish stale files -> daemon-reload if a unit changed -> `sysctl --system` and read-back -> `systemctl restart systemd-oomd` if an oomd file changed or oomd is inactive (internal/install/install.go:1895-2057).
- State lives in: /etc/systemd/oomd.conf.d, /etc/systemd/system/user@.service.d, /etc/systemd/system/user-<uid>.slice.d, /etc/systemd/user/session.slice.d, /etc/sysctl.d (list at install.go:1880-1887); the kernel sysctl; and systemd-oomd's running policy, which is the actual killer: ManagedOOMMemoryPressure=kill on the whole user slice at 40% for 10 s.
- Writers: install.go root leg only. Nothing removes an obsolete managed file.
- Validation: Byte comparison per file. The summary is one bool over four unrelated facets (install.go:2111-2113, status line :2551-2556); a one-line comment difference in the sysctl file currently makes the whole line read unhealthy on this box.
- Crash or restart: Partial installs are reported as such and re-running is idempotent. A host without systemd-oomd fails every root run.
- Tests: 20 tests in internal/install/oomd_delegation_test.go (render, idempotence, retry of failed activation, symlink refusal, TestOomdDesktopSafetyInvariantsArePinned).
- Overlaps: systemd-oomd is a second killer over the same victims as the watchdog and the slice cap, with no shared knowledge: it killed nine tmux scopes (taking the confine supervisors inside them and orphaning their jobs), agentmux three times and two confine scopes directly. Nothing in aira reads oomd's kills; a supervisor reports them as unattributed-sigkill.
- Hierarchy: External to the daemon; its kills enter the scope and lease machines only as unexplained deaths.
- Explains findings: `watchdog-killers/oomd-kills-agent-sessions`, `install-release/etc-policy-not-portable-status-lumped`, `install-release/no-uninstall`, `watchdog-killers/orphan-populated-scope`
- Should be: **delete**. Delete the user-slice kill policy and the two threshold overrides (keep SwapUsedLimit=100% and the delegation drop-in), and add removal of obsolete managed files. Report three facets (delegation, sysctl, oomd tuning), each present / stale / not-live / not-applicable. If an oomd backstop is kept, put it on aira.slice only, so its victims are scopes whose death the lease machine already handles.

### killers/14: VRAM sample: source and freshness

- Governs: The daemon's view of total and free GPU memory used by VRAM admission and the `aira top` VRAM bar. Not a killer.
- Today: implicit; spans packages: no
- States: no GPU work yet (sampler not armed); unevaluated / no GPU; set (fresh); stale (older than 10 s); source: sysmon file (fresh within 6 s); source: nvidia-smi fallback
- Transitions: First VRAM request sets vramEverRequested (never cleared) -> every 2 s vramSampleOnce (internal/daemon/vram.go:150-158): read up to three sysmon paths, newest valid wins (sysmon_vram.go:58-157), else fork nvidia-smi (vram.go:107-126) -> swap the atomic snapshot -> kick the admission queue on change.
- State lives in: Server.vramSnap (atomic pointer) and Server.vramEverRequested (atomic bool); an external JSON file at $SYSMON_FILE, $XDG_RUNTIME_DIR/sysmon/metrics.json or /run/sysmon/metrics.json written by another program.
- Writers: One writer (vram.go:150-158). The state is derived twice: vramCurrent for admission (vram.go:160-169) and fillVRAMFrame for display (:213-235).
- Validation: Derived. The two derivations use the same thresholds today but are separate code. The snapshot does not record which source produced it.
- Crash or restart: Re-sampled after restart once a job asks for VRAM again.
- Tests: sysmon_vram_test.go (432 lines: freshness, schema, path order) and the VRAM admission tests.
- Overlaps: Two sources for one fact, both summed across GPUs.
- Hierarchy: Input to the admission machine's VRAM dimension.
- Explains findings: `watchdog-killers/vram-sysmon-second-source`
- Should be: **derive**. One `vramState(snapshot, now)` function used by both admission and display, with the source named in the snapshot. Keep or drop the sysmon path as a separate simplification decision; it is in use on this box.

Left out by the reader: Not reported as machines, with the reason:
- internal/daemon/outside_rss.go: a stateless /proc scan with no state of its own. Its trigger and cached result live in the slice-ceiling machine (sliceceiling.go:549, :593, :790), which is the admission area. Explains performance/outside-rss-scan-every-2s.
- Termination-cause attribution (`terminated-by`, internal/runner/confine.go:541-593 and the precedence logic in confine_linux.go): the read side of every kill in this area, and it gets no input from daemon kills, the watchdog or oomd. It belongs to the runner-confine reviewer; noted here only as an overlap.
- The supervisor's own run state (supervisorSignal, runEnded, interrupted, started, cleanupOnce; confine_linux.go:1276-1365) and the deadline arbitration (:2990-3104): treated as call sites of scope teardown, not analysed as machines.
- Slice ceiling (unevaluated / unthrottled / throttled, plus hold), auto-resize, pin-charge, the admission waiter states (admit.go:169-172), exclusive drain and the restart freeze: admission area; referenced as parents or overlaps only.
- Kernel memcg OOM with memory.oom.group and systemd-oomd's own decision logic: external machines AIRA does not model.
- ci-shim process-group teardown (confine_shim_linux.go) beyond noting it is another copy of signal, grace, kill.
- aitest supervisor.py worker-scope removal: cited from Go comments, the Python was not opened.
- Install's slice anchor/keepalive unit, linger, and daemon-unit publish and restart sequencing: install-release area.

Not verified by me, taken from the review: cmd/aira/tui_inline.go line ranges; the live journal, cgroup and systemctl readings (oomd kill counts, memory.high 60 GiB above memory.max 50 GiB, stale-lease reclaim times); test line totals for oom-steer. Everything else cited was opened in this session. No builds, tests or daemon calls were run.

## tickets-claims

Intended stack for this area, as the reader saw it: Target for the coordination domain (five machines, strictly nested, plus three stateless projections):

Project registration (staged/adopted/ejected; one state column, one file)
  -> Worktree (identity + existence derived from `git worktree list`; only an explicit 'removed' edge is stored)
  -> WorkItem / TicketSM (ONE model for schema 1 and entry-v1: status with an optional per-class transition table; `held` is a substate of planned, not a free bool; exports IsClosed/IsWorkable used by everyone)
       -> WorkClaim (ONE record replacing lease + lease token file + worktree binding + area hints + the dead assignee field: unclaimed -> claimed(owner, worktree) -> released | abandoned(worktree removed) | closed(ticket closed). It is the only store of 'someone is working on X'; ticket status no longer implies it, and the start transition requires or creates a claim.)
       -> Review finding (only if the family is kept: open -> fixed | waived, consulted by the accept transition)
  -> ID allocation (allocated -> materialised | retired; one allocator for both schemas; counter derived from files inside the allocating transaction)
  -> File-write intent (pending -> written -> journaled | conflicted -> retired), the lowest layer; the machines above call it through one Begin/Complete/Retire API and DB-only events (claims) do not pass through it.

Stateless projections, each computed in exactly one function and never stored: Readiness (closed reason enum: ready | claimed-by | in-progress | held | blocked | closed | fail | unevaluated), Worktree audit recommendation, FlakyState. Requirement status is a label, not a machine.

Where one fact is recorded several times today:
- 'Someone is working on ticket X': leases row (15 min TTL, internal/store/lease.go), worktree_bindings row (never expires, store/worktree_binding.go), ticket status in-progress (per branch file), area_hints rows, lease token file, `assignee` field (never written, domain/ticket.go:132), branch-name inference in worktree audit, live-lease lookup for spend attribution (store/compute.go:299). `aira ready` reads none of them (store/relation_ready.go:567).
- 'Ticket X is done/closed': the file on each branch (N copies), tickets.status SQL index, and four separate predicate definitions (store/relation_ready.go:466, worktree/classify.go:15, store/insights.go:282, cmd/aira/tui_board_viewmodel.go:72); for held tickets the code in master can also say 'built' while the file says planned+hold.
- 'Lease is live': nine predicate sites with three different answers when the clock sample precedes the last heartbeat (domain/ticket.go:500; store/lease.go:139, 399, 573, 664, 736, 780, 812; store/lifecycle.go:236).
- 'ID N is used': allocations row, receipts.jsonl line, journal event, id_counters, file name, git refs; entry-v1 has its own high-water file.

### tickets-claims/1: TicketStatus (schema-1 workflow)

- Governs: One schema-1 ticket's workflow position: draft/planned/in-progress/in-review/done/retired/superseded. Purpose: say what stage the work is at and (via 'satisfied') unblock dependants.
- Today: explicit-leaky; spans packages: yes
- States: draft; planned; in-progress; in-review; done; retired; superseded
- Transitions: Table in domain.ValidateTransition (internal/domain/ticket.go:172-184): draft->planned|retired|superseded; planned->in-progress|retired|superseded; in-progress->in-review|planned|retired|superseded; in-review->in-progress|done|retired|superseded; done->in-progress|retired|superseded; retired/superseded terminal. Triggers: `aira mv` (store/mutate.go:67 MoveTicket) and `aira set X status=` (mutate.go:28), both via UpdateTicketContent (store/store.go:2031-2035). Create always writes planned (store.go:1880). No trigger from claim/release/lease lapse/merge.
- State lives in: Canonical: `status` key in the JSON front matter of .aira/tickets/<ID>.md, one copy PER CHECKOUT/BRANCH (git file). Derived copy: SQLite tickets.status keyed (project, worktree, id) (store.go:1360-1366).
- Writers: store/mutate.go:28,67 -> store/store.go:2006 UpdateTicketContent (validated); store/store.go:1880 create; store/import_tickets.go:479 (force-set, header comment line 31 says it bypasses the transition graph); Rebuild re-indexes whatever the file says; any hand edit or git merge of the file. Validation table is in package domain, the only enforcement call sites are in package store (2 packages).
- Validation: Partly. Status is an exported string field on an exported struct (ticket.go:129); ValidateTransition is a free function callers must remember to call; MoveTicket validates twice (mutate.go:69 and store.go:2032). Import and file edits set any status. Ticket.Validate only checks enum membership. Representable-but-unreachable: draft (no edge into it, create never writes it; only import). Representable illegal combinations: done+hold=true, retired with open blocks relations, in-progress with no claim, planned while code is merged.
- Crash or restart: Transition is one outbox intent: SQLite row -> atomic file rename -> journal. Crash between is replayed by reconcile (store.go:2302) via classifyPendingIntent; an external edit in the window leaves a pending intent and E_PATH_INTENT_BUSY until `aira intent-retire`.
- Tests: Transition-level: internal/domain/ticket_test.go:272 TestStatusTransitionGraph and :493 (refusal text). No test that every writer goes through the table; import bypass is intentional and tested.
- Overlaps: (1) tickets.status SQL index: second copy, read only to emit W_STALE_INDEX. (2) N per-branch copies of the file: each worktree answers differently (finding readiness-is-per-checkout). (3) 'in-progress' duplicates the fact 'someone is working on X' also held by the lease row, worktree_bindings row and area_hints; nothing links them (809 of 864 updates had no lease, reported in claims-do-not-hold-or-gate). (4) 'done/closed' predicate re-declared in 4 places: store/relation_ready.go:466 satisfied(), worktree/classify.go:15 closedStatuses, store/insights.go:282, cmd/aira/tui_board_viewmodel.go:72 boardSatisfied; 'workable' in relation_ready.go:462 and tui_board_viewmodel.go:80. (5) entry-v1 status is a parallel implementation of the same concept.
- Hierarchy: Should be the parent of Hold (gate substate of planned) and of the WorkClaim (child live only while status is planned/in-progress/in-review). Sits on top of the OutboxIntent write protocol (uses its API).
- Explains findings: `domain/readiness-is-per-checkout`, `domain/dead-fields-and-states`, `operational-evidence/held-tickets-built`, `domain/derived-index-write-only`, `store/ticket-index-unused`, `domain/two-work-item-models`, `simplify-challenge/own-development-bypasses-tracker`
- Should be: **make-explicit**. One file internal/domain/ticket_sm.go: unexported status inside a TicketSM with Restore (from file) and Transition(event) where events are start/submit/accept/reopen/retire/supersede/import-force; export the classification predicates IsClosed/IsWorkable/IsOpen from the same file and delete the four re-declarations. Delete draft or give it an entry edge. Store keeps only persistence. Decide explicitly whether status authority is per-branch (git file) or project-wide; if per-branch stays, the claim (project-wide) must be the cross-worktree answer and status must not be used for it.

### tickets-claims/2: Hold / milestone gate

- Governs: Whether a ticket may be started: hold=true captures backlog without building; milestone is a release label that by convention (CLAUDE.md) drives who gets held.
- Today: implicit; spans packages: no
- States: unheld; held; (milestone: absent | label string)
- Transitions: unheld<->held by `aira create --hold` (store.go:1882) and `aira set X hold=true|false` (store/mutate.go:39-44). Milestone set/cleared by `set milestone=` (mutate.go:30-37). No actor check, no reason, no event payload; the rule 'clear only on owner's word' and 'held until its release opens' exist only in prose.
- State lives in: `hold` bool and `milestone` *string in the ticket file front matter (ticket.go:133,135), per checkout; tickets.hold SQL index column. Milestone is not indexed.
- Writers: store/mutate.go:30-44 (one file), create at store/store.go:1880-1885, import_tickets.go, hand edits.
- Validation: No. Any caller flips it in any status; held+done, held+in-progress, held+retired are all representable. Nothing refuses `mv X in-progress` or `claim` on a held ticket: hold is only an input to Ready (relation_ready.go:567).
- Crash or restart: Same outbox intent replay as any ticket edit.
- Tests: internal/store/backlog_discipline_test.go (4 tests) cover ready excluding held; no transition tests because there are no transitions.
- Overlaps: Orthogonal bool next to Status, so 'may be started' is decided by two fields plus prose. Milestone and hold both encode 'not this release' (finding stale-backlog-labels: half the held tickets carry shipped milestones).
- Hierarchy: Should be a substate of TicketStatus.planned (planned/held vs planned/open), not a free boolean.
- Explains findings: `operational-evidence/held-tickets-built`, `operational-evidence/stale-backlog-labels`, `simplify-challenge/own-development-bypasses-tracker`
- Should be: **merge**. Merge into TicketSM as a gate on the planned state: events hold(by, reason)/unhold(by); the start transition (planned->in-progress) and claim refuse while held; leaving planned to a closed state clears it. Milestone stays a plain label (not a machine) and stops being a hidden input to hold.

### tickets-claims/3: Readiness (derived verdict)

- Governs: Per ticket in the current checkout: may an agent start it now. Output is ready bool + verdict pass/fail/unevaluated + blockers.
- Today: implicit; spans packages: yes
- States: ready; not-ready: status not workable; not-ready: held; not-ready: blocked; fail (relation/file finding); unevaluated (scan incomplete)
- Transitions: None stored; recomputed on every `aira ready` in Store.Ready (store/relation_ready.go:470-603): ready = workable(status) && !hold && no unsatisfied `blocks` prerequisite && no fail/unevaluated finding (line 567).
- State lives in: Nowhere (pure function). Inputs: ticket files of the CURRENT worktree only, their relations, scan findings, SQL index (warnings only).
- Writers: n/a (derived). Computed in internal/store/relation_ready.go; predicate pieces re-implemented in cmd/aira/tui_board_viewmodel.go:72-92 (boardSatisfied/boardWorkable/boardNonTerminalStatus) for the board's own columns.
- Validation: n/a. Defects in the definition: in-progress counts as ready (relation_ready.go:462-464), so a ticket already being worked is offered again; leases, bindings and other worktrees' status are not inputs; a blocks cycle makes both tickets silently never ready.
- Crash or restart: Stateless; one unparseable ticket file turns the whole graph unevaluated (relation_ready.go:586-600).
- Tests: Good behavioural coverage of the verdict (store/backlog_discipline_test.go, v034_relation_test.go, m3_test.go) but against the current definition; none assert exclusion of claimed or in-progress tickets.
- Overlaps: Disagrees by construction with Lease ('held by someone') and Binding; board TUI re-derives workable/satisfied separately; worktree audit derives 'closed' separately.
- Hierarchy: A read-only projection over TicketSM + relation graph + WorkClaim; owns no state.
- Explains findings: `capability-product/ready-ignores-leases`, `domain/claims-do-not-hold-or-gate`, `domain/readiness-is-per-checkout`, `domain/blocks-cycle-undetected`, `domain/ticket-file-format-fragile`
- Should be: **derive**. Keep as the single derived projection, in one function taking (ticket state, blockers, live claim) and returning a closed reason enum (ready | claimed-by | in-progress | held | blocked | closed | fail | unevaluated). ready only for planned+unheld+unblocked+unclaimed. Faces render the enum; delete the TUI copies.

### tickets-claims/4: Ticket lease (claim) incl. token file

- Governs: Exclusive, time-limited announcement that (actor, worktree) is working ticket X. Gates heartbeat/release/touch by token; read by worktree audit, area warnings, spend attribution, eject guard.
- Today: explicit-leaky; spans packages: yes
- States: absent (no row); free(generation); held-live; held-expired (ttl passed); held-prior-boot; held-liveness-unevaluated (clock sample precedes heartbeat)
- Transitions: absent|free -> held: claim (store/lease.go:311, INSERT :354 / UPDATE :401). held-live -> held-live: heartbeat (:616, SQL :662). held-live -> free: release with token (:520, SQL :569). held-expired|prior-boot -> held (new holder): claim --steal (:396-399), event lease.steal. held-expired|prior-boot -> free: daemon reaper every 30 s (lease.go:759 ReapExpiredLeases, called internal/daemon/server.go:779; interval daemon/paths.go:44), event lease.lapse. held-live -> held-expired: passage of time, no heartbeat (no writer; nothing auto-renews). Generation increments on every edge.
- State lives in: SQLite `leases` row (store.go:1393-1407, CHECK enforces free/held shape); liveness is NOT stored: derived from boot_id + last_heartbeat_mono_ns + ttl_ns against CLOCK_MONOTONIC and the kernel boot id; clear token in a file ~/.local/state/aira/leases/<project>/<worktree>/<id>.token (lease.go:217); in-memory sum type domain.Lease{FreeLease|HeldLease} (domain/ticket.go:379-405).
- Writers: internal/store/lease.go:354,396,401 (claim), :569 (release), :662 (heartbeat), :807 (reap); token file lease.go:470-517 (write/rename) and :607 (remove on release). Eject cascades the rows (store/lifecycle.go:248). One package for writes, but the state type is in domain and every transition is hand-written SQL in store: the domain type has constructors only, no Transition methods.
- Validation: Structure yes (sealed sum type ticket.go:432-449; SQL CHECK). Transitions are CAS'd in SQL but not defined in one place: the liveness predicate is written 9 times with 3 different answers for 'clock sample precedes last heartbeat': domain.IsLive says not live (ticket.go:500-505); steal/reap SQL say not expired (lease.go:399, :780, :812) so it is neither heartbeat-able nor stealable; ejectLiveHolders says live (lifecycle.go:236); ListLeases says Expired=false 'concurrently renewed' (lease.go:736); leaseNotLiveError says liveness-unevaluated (lease.go:146). Release/heartbeat SQL at :573/:664 are further copies. 'Stolen' is an event verb, not a state.
- Crash or restart: Claim: token temp file written before the DB commit, renamed after (lease.go:~336, :458); crash after commit and before rename leaves a held lease whose holder has no token (cannot heartbeat/release; lapses after 15 min). Reaped/lapsed leases never delete their token file (stale tokens accumulate; finding no-gc). Reboot flips every held lease to prior-boot at once. lease.lapse events are inserted with materialised=1 and journaled later by replay.
- Tests: Structure: domain/ticket_test.go:13-141. Behaviour: store/lease_expired_test.go (12), lease_list_test.go, core/lease_test.go, m3_test.go CAS races. No table-driven transition test and none pinning the divergent 'sample precedes heartbeat' answers.
- Overlaps: 'Someone is working on X' is also recorded by worktree_bindings (never expires), ticket status in-progress (per branch), area_hints, the dead `assignee` field (ticket.go:132), and inferred again by worktree audit from branch names. resolveLiveLeaseTicket (store/compute.go:299) and worktree audit (core/worktree.go:157-166) each re-read liveness their own way. Token file presence is a second copy of 'I hold it'.
- Hierarchy: Should be the single WorkClaim child of TicketSM; parent of AreaHints. Currently free-standing: lease can be held on a done/retired/held ticket and status can move with no lease.
- Explains findings: `domain/claims-do-not-hold-or-gate`, `coordination-worktree/lease-is-15min-announcement`, `capability-product/ready-ignores-leases`, `simplify-challenge/leases-never-contended`, `operational-evidence/unused-coordination-features`, `domain/dead-fields-and-states`, `coordination-worktree/mcp-default-scope-main-checkout`, `store/no-gc-unbounded-growth`, `domain/config-invalid-catch-all`
- Should be: **merge**. Merge lease + worktree binding into one explicit WorkClaim machine (states: unclaimed, claimed(owner, worktree, since), released, abandoned(worktree gone)) in one domain file with Transition(claim|release|takeover|worktree-removed|ticket-closed), persisted by one store file. Liveness = worktree still exists (git, already recomputed by audit) instead of TTL+heartbeat+boot-id; if a TTL is kept, one Resolve(now) method is the only liveness reader (the MessageSM.Resolve pattern, domain/msg_lifecycle_sm.go:126) and SQL guards only on generation. Deletes token files, heartbeat verb/config, reaper, --steal, 6 predicate copies.

### tickets-claims/5: Area hints (touch)

- Governs: Declared file globs a lease holder says it is editing; purpose: warn two live claims that overlap.
- Today: implicit; spans packages: no
- States: absent; current (row generation == live lease generation and same worktree); stale (lease released/lapsed/re-claimed; row remains)
- Transitions: absent->current: `aira touch` with a live lease token (store/area.go:374-435, INSERT :421). current->stale: any lease generation change (no write; implicit). stale rows are filtered at read (area.go:487) and never deleted except by eject cascade.
- State lives in: SQLite area_hints(project, ticket, worktree, generation, glob) (store.go:1408-1413). Currency is derived by joining to leases at read time.
- Writers: internal/store/area.go:421 only.
- Validation: Write requires a live lease + token (area.go:408). No removal transition; stale rows representable and permanent.
- Crash or restart: Single transaction; nothing to recover. Touches are not journaled.
- Tests: store/area_test.go (glob overlap and stale filtering); no lifecycle test.
- Overlaps: Its validity is a hidden function of the lease machine (generation equality) rather than a child the lease clears; inherits every lease defect.
- Hierarchy: Child of the lease/WorkClaim.
- Explains findings: `coordination-worktree/area-hints-overbuilt`, `coordination-worktree/coordination-state-never-pruned`, `simplify-challenge/leases-never-contended`
- Should be: **merge**. Either delete (0 measured use, 573 lines) or make it data owned by WorkClaim: stored with the claim and cleared by the claim's release/abandon transition, so no generation join and no stale state.

### tickets-claims/6: Worktree binding (worktree register)

- Governs: Agent-declared 'this checkout is for ticket X', with owner and attestation strength; outlives the lease.
- Today: implicit; spans packages: yes
- States: absent; declared (row present); orphan (row present, git no longer lists the checkout); inherited-by-reuse (row present, a different checkout now has the same git-dir path hash)
- Transitions: absent->declared and declared->declared (overwrite branch/base/owner): `aira worktree register` (store/worktree_binding.go:40-73 upsert). declared->orphan: `git worktree remove` outside aira (no write). No unregister, no close on ticket done; only `aira eject` cascade deletes.
- State lives in: SQLite worktree_bindings (store.go:1414-1424), authoritative (not rebuildable from git). Orphan-ness derived per audit run from `git worktree list` (internal/worktree/audit.go).
- Writers: internal/store/worktree_binding.go:61 only; orchestrated by internal/core/worktree.go:~90-107; classification read in internal/worktree.
- Validation: Input shape only (domain/worktree_binding.go:65-73; SQL CHECKs). No lifecycle: a binding to a done ticket, to a nonexistent ticket, or several tickets per worktree are all representable; a re-used worktree directory name silently inherits the old row as 'explicit'.
- Crash or restart: Single upsert transaction. Lost state.db loses all bindings (not journaled, not in git).
- Tests: store/worktree_binding_test.go (7), worktree/audit_test.go for orphan reporting; no end-of-life tests because there is none.
- Overlaps: Same fact as the lease ('who works X, where') with opposite expiry (never vs 15 min), so the two disagree almost always; spend attribution deliberately ignores bindings (store/compute.go:298) and audit ignores expired leases. Also overlaps the worktrees registry row (existence/location of the checkout).
- Hierarchy: Should be the same record as the WorkClaim (child of TicketSM), keyed (ticket, worktree).
- Explains findings: `coordination-worktree/binding-inherited-by-reused-worktree-name`, `coordination-worktree/coordination-state-never-pruned`, `domain/claims-do-not-hold-or-gate`, `store/sqlite-only-authoritative`, `domain/identity-is-a-path-hash`
- Should be: **merge**. Merge into WorkClaim: `claim` records worktree+branch+owner; `worktree register` becomes an alias. The claim ends on release, ticket closed, or audit proving the checkout gone (explicit abandoned transition, row kept as history or deleted).

### tickets-claims/7: Worktree registry / activity

- Governs: Which checkouts of a project AIRA knows, where they are, and whether they still exist.
- Today: implicit; spans packages: no
- States: unknown; registered-active (worktrees.active=1); inactive (active=0, root invalid at last Rebuild); gone-but-active (dir removed, no Rebuild since)
- Transitions: unknown->active: any scoped command (Register, store.go:1636/1694; RegisterWorktree :1765) plus an appended breadcrumb line in registry.jsonl; StageAdoption (lifecycle.go:184). active<->inactive: only during Rebuild (store.go:2605 markWorktreeActive). Never deleted except eject.
- State lives in: SQLite worktrees(active, root, updated_at) (store.go:1314); append-only registry.jsonl breadcrumbs (store.go:406, 3862); git's own worktree list; the worktree id itself is sha256 of the git-dir path (store.go:845-862).
- Writers: internal/store/store.go:1694-1785, 2605, 2927; internal/store/lifecycle.go:191. Daemon discovery re-parses the registry every 30 s (reported in performance/registry-append-only-reparsed).
- Validation: No. active is a cached observation refreshed only by Rebuild; three sources (SQL row, JSONL, git) can each say something different; identity collides on directory-name reuse.
- Crash or restart: Registry append is tolerant of a torn tail (store.go:3917). A crash between SQL insert and breadcrumb append leaves them inconsistent until next Register.
- Tests: store/registry_list_test.go, scope_test.go, namespacing_test.go: incidental, no state-level tests.
- Overlaps: `git worktree list` is the truth; worktree audit recomputes existence from git every run and ignores `active`; leaseFileOrphanWarnings reads `active` + stat (relation_ready.go:793-797); bindings rely on it for LastKnownRoot.
- Hierarchy: Parent context for WorkClaim/binding (a claim lives in a worktree). Child of Project registration.
- Explains findings: `coordination-worktree/coordination-state-never-pruned`, `operational-evidence/own-check-fails`, `performance/registry-append-only-reparsed`, `domain/identity-is-a-path-hash`, `store/no-gc-unbounded-growth`, `coordination-worktree/binding-inherited-by-reused-worktree-name`
- Should be: **derive**. Derive existence from `git worktree list` at read time (as audit already does); keep only an identity->last-root map with an explicit removed transition that also abandons the worktree's claims. Drop the `active` flag and compact or replace the append-only registry.

### tickets-claims/8: Worktree audit recommendation

- Governs: Per checkout: active / recover / nothing-to-lose / merged / superseded / main-worktree / none; purpose: say whether removing the checkout loses work.
- Today: explicit-clean; spans packages: no
- States: main-worktree; active; recover; merged; nothing-to-lose; superseded; none
- Transitions: None: pure function recommend(entry) (internal/worktree/classify.go:~60-160) over tri-state facts recomputed from git each run (facts.go) plus live leases and bound ticket status passed in from core/worktree.go:157-183.
- State lives in: Nowhere; deliberately uncached (worktree/types.go:1-16).
- Writers: n/a.
- Validation: Fail-closed on unevaluated facts (classify.go removalPreconditions). Weak inputs: 'active' depends on the 15-minute lease, so a worktree in active use with a lapsed lease is classified by git facts only; closedStatuses (classify.go:15-19) is a private copy of the ticket 'closed' predicate; TicketStatus comes from the auditing checkout's copy of the ticket file, not the audited one.
- Crash or restart: Stateless.
- Tests: internal/worktree/audit_test.go (768 lines), realgit_test.go: bucket-level tests, strongest in this area.
- Overlaps: Re-derives 'is someone working here' (lease + binding + branch-name inference) and 'is the ticket closed' independently of Readiness and the board.
- Hierarchy: Read-only projection over git + WorkClaim + TicketSM.
- Explains findings: `coordination-worktree/audit-no-verdict-in-home-repo`, `coordination-worktree/audit-missing-cheap-protective-facts`, `coordination-worktree/audit-blind-to-submodules`, `coordination-worktree/lease-is-15min-announcement`
- Should be: **keep**. Keep as a derived classifier in one package; replace its private closedStatuses with TicketSM.IsClosed and its lease input with WorkClaim.Resolve; add the missing facts (locked, running confined jobs, submodules) as inputs.

### tickets-claims/9: ID allocation (schema 1)

- Governs: One minted ID (prefix-number[suffix]): reserved, then backed by a file, or abandoned. Plus the per-prefix counter.
- Today: implicit; spans packages: no
- States: unallocated; allocated (reserved, no file yet); materialised (file written); retired (reservation abandoned via intent-retire); recovered (file found by scan with no allocation row)
- Transitions: unallocated->allocated: `aira id` (store/store.go:1786-1838) or create (prepareCreate :1860-1919), requirement add (store/requirement.go:243), imports (import_tickets.go:559, import_requirements.go:375). allocated->materialised: markTicketMaterialised (store.go:2127) / requirement.go:281. allocated->retired: RetireIntent (store/outbox_retire.go:304) and journal replay in Rebuild (store.go:2825). (no row)->recovered: Rebuild scan (store.go:2959, 3030-3070). Counter: id_counters.next_number bumped in nextNumber (store.go:3187), raised from files/refs only by Rebuild (:2875) and imports.
- State lives in: SQLite allocations.state TEXT with no CHECK (store.go:1334-1340); id_counters (and a second, separate project_counters table for other kinds, store.go:1425, 1601); common-dir receipts.jsonl whose `state` field uses a different vocabulary (only 'allocated'/'recovered', store.go:1823, 3038; never 'materialised'); the ticket file's existence; outbox row with allocation_id; journal id.allocate/intent.retire events.
- Writers: internal/store/store.go:1810,1902,2127,2825,2959,3030,3063; store/requirement.go:243,281; store/import_tickets.go:559; store/import_requirements.go:375; store/outbox_retire.go:304. Seven sites in five files, one package; state is a bare string literal at each.
- Validation: No state type, no table. Guards are ad-hoc SQL (`AND state='allocated'` at outbox_retire.go:305, CASE at store.go:2128). Any string is storable. Counter authority is split from the ledger it numbers (machine-wide DB vs per-repo files): a new state dir seeds next_number=1 over existing files (store.go:1732).
- Crash or restart: DB commit, then receipt append, then markReceiptOnly, then journal (store.go:1829-1836): each gap is repaired by reconcile (store.go:2343-2349 re-appends the receipt). `aira id` with no later create leaves 'allocated' forever, reported by check as E_ID_UNRESOLVED until intent-retire. Create onto an existing path burns the number and leaves a pending intent that blocks the path.
- Tests: Heavy but scenario-based: store/ledger_integrity*_test.go, outbox_retire_test.go (27), allocation_kind_test.go, split_suffix_test.go. No single transition-table test.
- Overlaps: 'ID N is used' is recorded by the allocation row, the receipt line, the journal event, the counter, the file name, and git refs (scanRefMax store.go:4257); Rebuild exists to reconcile them. entry-v1 has a second allocator for the same concept (high-water file + worktree scan, internal/entry/write.go:528-560).
- Hierarchy: Child of the OutboxIntent for the create case (allocation_id on the outbox row); should be an independent small machine the intent calls.
- Explains findings: `domain/id-counter-seeds-at-one`, `store/split-counter-authority`, `process-overhead/entry-v1-fix-volume`, `core-entry-app/entry-conformance-codec-only`, `store/write-protocol-refuses`
- Should be: **make-explicit**. One file (store/allocation_sm.go): typed AllocationState, one transition function used by all seven writers, SQL CHECK on the column, receipt vocabulary aligned or reduced to 'allocated' only. Counter derived as max(counter, highest file/ref number) inside the allocating transaction. One allocator shared by schema 1 and entry-v1 (the entry high-water approach is the simpler base).

### tickets-claims/10: Outbox intent (file write protocol)

- Governs: One pending mutation of a git-tracked file (ticket/finding/requirement) or a receipt-only event: SQLite intent -> file -> journal.
- Today: implicit; spans packages: no
- States: pending (materialised=0); materialised-unjournaled (materialised=1, journaled=0); complete (1,1, intended_bytes NULL); conflicted (pending + reconciliation finding row); retired (row deleted + intent.retire event); receipt-only (no bytes; born materialised=1 for lease events)
- Transitions: insert pending: preparePathMutationEventKind (store/store.go:1940-1994), prepareCreate (:1907), AllocateID (:1814). pending->materialised: markTicketMaterialised (:2113), markFindingMaterialised (store/finding.go:41), markRequirementMaterialised (requirement.go:~275), markReceiptOnly (:2160). materialised->complete: journalEvent / journalEventBounded (:2168-2209, duplicated bodies). pending->conflicted: reconcile (:2396-2401). conflicted->retired: RetireIntent (outbox_retire.go:141-345). Disposition decided by classifyPendingIntent (outbox_retire.go:78), the one shared classifier.
- State lives in: outbox columns materialised, journaled, intended_bytes NULL-ness, path ''-ness, allocation_id ''-ness (store.go:1341-1352); events.journaled (a second copy of the journaled bit, store.go:1357); findings row keyed reconcile:<wt>:<seq>; the file's digest on disk; journal.jsonl.
- Writers: internal/store/store.go (:1814,1907,1977,2113,2162,2181-2185,2203-2207), store/lease.go:440,587,827 (insert rows already materialised=1), store/finding.go:41, store/requirement.go, store/outbox_retire.go:280, store/import_*.go. 6+ files, one package.
- Validation: No state type; the state is a tuple of two ints plus NULL-ness. Unique index only prevents two pending rows per path. Representable illegal states: journaled=1 with materialised=0; events.journaled != outbox.journaled; intended_bytes present on a complete row. Lease code inserts rows in a non-initial state directly.
- Crash or restart: This is the crash-recovery machine: reconcile (store.go:2302-2406) resumes at the first incomplete stage; a third-party edit in the window yields conflicted, which wedges the path (E_PATH_INTENT_BUSY) until manual intent-retire.
- Tests: store/outbox_retire_test.go (27), outbox_resolution_test.go, relay_atomicity_test.go, d2_journal_flush_test.go, stale_precondition_test.go: thorough crash-point scenarios, but organised by incident, not by transition table.
- Overlaps: events.journaled duplicates outbox.journaled; the reconciliation finding duplicates 'this intent is conflicted'; allocation.state duplicates 'file written' for creates; SQL index digest duplicates the file.
- Hierarchy: Lowest layer of this area: TicketSM, finding and requirement edits and the allocator sit on it and should call it through one API (Begin/Complete/Retire).
- Explains findings: `store/write-protocol-refuses`, `domain/event-log-says-nothing`, `store/journal-low-value`, `domain/derived-index-write-only`, `store/ticket-index-unused`, `performance/ticket-index-write-only`
- Should be: **make-explicit**. Belongs to the store area's plan; from this area's view: one file with a typed intent stage (pending/written/journaled/conflicted/retired) and one Advance function; lease and other DB-only events must stop using the outbox (they have no file) and write events directly; drop events.journaled or outbox.journaled so the bit exists once.

### tickets-claims/11: Finding disposition (review + reconciliation findings)

- Governs: A review finding's handling state (open/fixed/waived) and, separately, the existence of system-generated reconciliation findings.
- Today: implicit; spans packages: no
- States: review: open; review: fixed; review: waived(reason, actor); reconciliation: present (always 'open'); reconciliation: cleared (row deleted)
- Transitions: Review: created open|any via `finding add` (store/finding.go:74); any->any via `finding set` (finding.go:126-171; only rule: waived needs a reason). Reconciliation: upserted by reconcile conflict (store.go:2296), compute conservation and flaky checks; deleted by RetireIntent (outbox_retire.go:321), Rebuild (store.go:2711-2715), store/compute.go:565, store/testreport.go:506.
- State lives in: Review: file under .aira/findings/ (front matter `disposition`) + SQL findings row. Reconciliation: SQL findings row only (same table, subtype column, store.go:1381-1392).
- Writers: internal/store/finding.go:74,126,561,568; store/store.go:2296,2711,2715; store/outbox_retire.go:321; store/compute.go:565; store/testreport.go:506. Five files, one package.
- Validation: Shape only (domain/finding.go:175-212: waived requires reason+actor). No transition rules: fixed->open, waived->fixed all allowed and unrecorded as such. Finding key = reviewer+category+locus, so a second finding overwrites the first. One table and one Go struct carry two unrelated entities distinguished by a subtype string (finding.go:147-172 validates the union by hand).
- Crash or restart: Review: outbox intent replay. Reconciliation rows: transactional with the event that creates/clears them.
- Tests: domain/finding_test.go (constructor/illegal-shape), store/finding_test.go; no disposition transition tests.
- Overlaps: A reconciliation finding is a second record of an outbox intent's conflicted state and of flaky/compute check results that are recomputable.
- Hierarchy: Review finding: child of a ticket (ticket_id) but not tied to its status (a ticket can go done with open confirmed findings). Reconciliation finding: a projection of other machines' states.
- Explains findings: `domain/finding-key-overwrites`, `capability-product/unused-feature-families`, `simplify-challenge/findings-requirements-unused-and-broken`, `operational-evidence/unused-coordination-features`, `capability-product/check-false-fail-masked`
- Should be: **make-explicit**. Split the two entities. Review finding: either delete the family (measured unused) or a small FindingSM (open->fixed|waived, reopen) in one domain file, consulted by TicketSM's accept transition. Reconciliation findings: derive from the owning machine (conflicted intent, flaky cell) at read time instead of storing a copy.

### tickets-claims/12: Requirement status

- Governs: A requirement's implementation label: built/partial/designed/planned/boundary/retired/superseded; consumed by the traceability check.
- Today: implicit; spans packages: no
- States: planned; designed; partial; built; boundary; retired; superseded
- Transitions: Any->any via `req set` (store/requirement.go:160-200); created planned by default (requirement.go:210-212) or any via import. No graph.
- State lives in: .aira/requirements/<ID>.md front matter `status`; SQL requirements.status index (store.go:1367-1372).
- Writers: internal/store/requirement.go:160,243-289; store/import_requirements.go.
- Validation: Enum membership only (domain/requirement.go:24-31). retired->built is legal.
- Crash or restart: Outbox intent replay.
- Tests: domain/requirement_test.go (shape), store/requirement*_test.go; none on transitions (there are none).
- Overlaps: 'built' duplicates what covers:/verifies: traceability scanning derives (store/traceability.go:456 treats built specially); the SQL column duplicates the file.
- Hierarchy: Stand-alone; sits on OutboxIntent.
- Explains findings: `capability-product/unused-feature-families`, `simplify-challenge/findings-requirements-unused-and-broken`
- Should be: **keep**. Not a machine: it is a label. State that in the type's doc comment (a classification attribute with no transition rules), keep enum validation, and do not build a state machine for it. If the family is deleted per the review, it goes entirely.

### tickets-claims/13: Entry-v1 store (schema 2): entry status + ID high-water

- Governs: The second ticket store: per-class status vocabulary for an entry file, and per-prefix ID allocation without SQLite.
- Today: implicit; spans packages: yes
- States: status: any member of the class's configured `statuses`, partitioned live vs `dead`; id: unissued | issued (number <= high-water)
- Transitions: Status: any->any within the class vocabulary via `aira mv`/`set` (internal/entry/write.go:1005-1030 -> applyAtomicEntryEdit :1101); validity = membership (domain/entry.go:554; entry_config.go:74-90); `superseded` additionally requires superseded_by pointing at a non-dead target (domain/entry.go:893). ID: create takes max(scan of every worktree's store dir, <common-dir>/aira/high-water/<PREFIX>, config floor)+1 under a common-dir lock (write.go:108, 528-560, 624).
- State lives in: Entry file front matter (git, per checkout); high-water file per clone; config floors in .aira/config; an flock for mutual exclusion.
- Writers: internal/entry/write.go (runCreate :287, runSet :887, runMv :1005, runNote :1033, writeHighWaterFile :624); validation rules in internal/domain/entry.go and entry_config.go (2 packages).
- Validation: Status: vocabulary only, no transition graph, by design. Allocation: fail-closed on a malformed high-water file (write.go:566). No claim/lease/ready on schema 2: guard.go:60-122 refuses or passes verbs by table, and `lease` still passes through as a 'machine verb' (guard.go:72) although claim is an entry-refused verb.
- Crash or restart: Atomic temp-file write + rename, stale temp sweep (write.go:170); high-water written under the lock; deleting the high-water file after worktrees are gone reissues numbers (documented at write.go:~562).
- Tests: internal/entry/write_test.go, contract_test.go, entry_test.go, domain/entry_test.go + fuzz: codec and verb behaviour; conformance suite is codec-only (finding).
- Overlaps: Duplicates TicketStatus (work item stage) and ID allocation with different rules, sharing verb names (mv/set/create). The project's `schema` number (internal/app/project.go:483) is a mode switch selecting which machine set exists; internal/entry/guard.go's four verb tables are a hand-kept copy of core's dispatch partition.
- Hierarchy: Parallel to, not nested with, the schema-1 stack.
- Explains findings: `domain/two-work-item-models`, `capability-product/two-ticket-stores`, `core-entry-app/two-ticket-systems-same-verbs`, `simplify-challenge/two-ticket-stores`, `arch-layering/three-engines-same-verbs`, `process-overhead/entry-v1-fix-volume`, `core-entry-app/entry-conformance-codec-only`
- Should be: **merge**. One work-item model. Lean (assumption, not verified against the largest adopter's needs): keep entry-v1's stateless file store and allocator as the base, give a class an optional transition table so schema-1's graph is one configured class, and attach the single WorkClaim + Readiness projection to it so schema-2 projects get coordination. Then schema is no longer a mode that swaps machine sets and guard.go's tables go.

### tickets-claims/14: Project registration lifecycle

- Governs: A repository's adoption by the machine-wide AIRA state: prefix ownership, counters, ejection tombstone.
- Today: implicit; spans packages: yes
- States: unadopted (no projects row); staged (projects+worktrees rows, no prefix_ownership); adopted (prefix_ownership rows + breadcrumb); ejected (ejections tombstone, rows dropped, files kept); reconcile-required (state DB has not read this repo's audit log)
- Transitions: unadopted->staged: StageAdoption (store/lifecycle.go:184); staged->unadopted: RollbackStagedAdoption (:195, refuses if any prefix claimed); staged->adopted: Rebuild + registerPrefixes during `aira init` (store.go:1694, 3364); adopted->ejected: Eject (lifecycle.go:248, refused on live leases via ejectLiveHolders :217 or pending outbox :266); ejected->adopted: re-init clears the tombstone; any->reconcile-required: counter row missing (store.go:3214).
- State lives in: Presence/absence of rows across projects, prefix_ownership, event_counters, ejections (store.go:1310-1333, 1532); registry.jsonl breadcrumb; audit-owner marker in the common dir (store/audit_owner.go); .aira/config in the repo.
- Writers: internal/store/lifecycle.go:184-349; store/store.go:1636-1763, 3364; store/audit_owner.go; orchestrated from internal/core/core.go (init/eject verbs) and internal/app/project.go.
- Validation: No state value exists; each function infers the state from row counts (e.g. lifecycle.go:158-163 'existing != 0', :197-202 'claimed != 0'). Half-adopted states are representable after a crash between StageAdoption and prefix claim.
- Crash or restart: Staged adoption that crashes before rollback leaves a projects row with no prefixes; next init reports E_ALREADY_INITIALIZED (lifecycle.go:162) although nothing is usable (not executed; read from code).
- Tests: store/store_test.go, scope_test.go, schema2_scope_test.go, ledger_integrity tests: scenario coverage of init/eject; no state-level test.
- Overlaps: Ownership of the ledger is decided twice: prefix_ownership in the machine DB and the audit-owner marker in the repo (finding split-counter-authority). Eject re-implements lease liveness (lifecycle.go:236).
- Hierarchy: Root of this area: contains Worktree registry, tickets, claims, allocations.
- Explains findings: `store/split-counter-authority`, `domain/id-counter-seeds-at-one`, `domain/identity-is-a-path-hash`, `core-entry-app/config-walks-above-git-root`, `coordination-worktree/config-walks-above-repo-root`, `install-release/no-uninstall`
- Should be: **make-explicit**. A `state` column on projects (staged/adopted/ejected) with one transition function in store/lifecycle.go; init resumes or rolls back a staged row instead of refusing; eject asks WorkClaim for live holders instead of its own predicate. Moving counters into the repo's common dir (entry-v1 style) removes reconcile-required and the audit-owner marker.

Left out by the reader: Not reported as separate machines: (1) FlakyState (internal/domain/testreport.go:168-173; derived in store/testreport.go:454-470; a pure classification, keep derived; its stored E_TESTREPORT_FLAKY reconciliation finding is covered under findings). (2) Rant review status unreviewed/reviewed and outcome (domain/rant.go:47-55, 116-118; append-only reviews, latest outcome wins; not examined beyond the type list). (3) Ticket index freshness clean/stale/missing (store/query.go:428-469, W_STALE_INDEX at check.go:429-451): a cache-validity state of the SQL index, covered under TicketStatus overlap and the outbox machine. (4) events.journaled flag and journal replay (store.go:2415-2500), folded into the outbox intent. (5) Relations/blocks graph: data, not a machine; only its cycle and canonical-owner defects are cited. (6) Schema mode (config schema 1 vs 2) and internal/entry/guard.go verb tables: treated as part of the entry-v1 entry. (7) Compute/quota/test-report ingestion rows and the message-board machines (other areas). Limits: read-only code reading, nothing executed; internal/entry/write.go applyAtomicEntryEdit (lines 1101-1250) and store/audit_owner.go were not read line by line; the staged-adoption crash outcome and the lease 'clock sample precedes heartbeat' divergence are derived from the code, not reproduced; journal counts and usage figures quoted are reported by ~/tmp/aira-review/findings.md, not re-measured. No intel code or tools were opened.

## store

Intended stack for this area, as the reader saw it: How it is supposed to work (spec: git files are content, SQLite is a rebuildable index plus coordination): there is ONE fact per layer, and each layer derives from the one below.

Intended stack for internal/store, top-down:

Project (explicit, stored state: Staged / Registered / Ejected; one file project_sm.go; owns adoption and eject as methods, so app and daemon stop sequencing the steps themselves)
  - Ledger binding (which state may allocate for this repo): either merged into Project as a sub-state, or deleted by making the per-repo ledger self-allocating under its own file lock. Replaces today's counter-trust machine (4) and owner.json machine (5), which record the same fact twice.
  - Worktree (derived from `git worktree list`; no stored active flag; rows for vanished worktrees deleted)
      - Entity file write (one protocol for schema 1 and 2: lock -> read -> write temp -> rename; no persisted state for updates)
      - Create saga (the only real persisted machine with recovery: Reserved -> Written -> Logged, plus Conflicted and Retired as stored states; one file, one Transition function; replaces the outbox booleans)
  - Allocation ledger (receipts.jsonl: Issued / Retired; 'has a file' derived by stat). allocations table becomes a cache or goes.
  - Event stream (DB-local `events` for `aira watch`; no journaled flags). journal.jsonl either deleted or a single explicit Pending/Appended/Exempt state on the events row with one driver.
  - Projections (relations, requirements, findings index): Present/Absent only, delete-then-rebuild per worktree; tickets table deleted. No freshness state.
  - Rant (Live -> Redacted -> Purged, purge_pending stored; shared redaction helper with the board)
Procedures, not machines: Rebuild (pure Scan + one Apply transaction, per-project lock), Reconcile (drives the create saga only), Check (ephemeral dimension status, already nearly explicit).
Helpers, not machines: ranked file locks; schema-version ladder.

Which steps are a real machine and which exist because one fact is stored three times:
- Real, needs recovery: create (an ID is reserved before the file exists) and the retire of a conflicted create. Project adoption/eject. Rant physical purge.
- Exists only because of duplication: 'materialised' (outbox flag + allocations.state + tickets row + the file); 'journaled' (events flag + outbox flag + the journal line); 'this state has read the log' (counter sentinel 0 + owner.json + holdsAuditLog rescan); 'worktree exists' (registry line + worktrees row + git + daemon map); 'index is fresh' (digest copy vs file); 'conflicted' (recomputed classification + a findings row). Each of these produces a repair path (reconcile branches, FlushDeferredJournal, demotion, Rebuild lifts, W_STALE_INDEX, intent-retire) whose only job is to bring the copies back into agreement.
- Update of an existing file needs no persisted intent at all once the lock is taken before the read; today's pending row is what creates the E_PATH_INTENT_BUSY wedge.

Cross-package leaks to close: adoption saga duplicated in internal/app/project.go:382-420 and internal/daemon/server.go:1436-1480; 'Rebuild before Reconcile when unmarked' duplicated in store/check.go:158-170 and core/core.go:1946-1959; eject gate matching check dimension strings in daemon/eject.go:247-262; second lock and allocator implementation in internal/entry/write.go.

### store/1: 1. Write intent (outbox row) saga

- Governs: One durable mutation of a canonical file (ticket, finding, requirement) or a file-less event (id.allocate, lease.*, intent.retire). Purpose: crash-safe SQLite -> receipt -> file -> index -> journal ordering.
- Today: implicit; spans packages: no
- States: prepared (materialised=0, intended_bytes set); receipt-appended (not stored; inferred by rescanning receipts.jsonl); file-written (not stored; inferred from on-disk digest == intended digest); materialised (materialised=1, journaled=0); journaled / complete (materialised=1, journaled=1, intended_bytes NULL); conflicted (not stored; on-disk digest matches neither precondition nor intended); retired (row DELETED, plus a new 'intent.retire' row born materialised=1); receipt-only shape (intended_bytes NULL, path may be '')
- Transitions: prepare: INSERT in BEGIN IMMEDIATE (store.go:1814,1906,1978; requirement.go:247; import_tickets.go:570; import_requirements.go:379,428). receipt: appendReceiptIfMissing (store.go:2211). write: writeAtomic under search+path flock (store.go:2047-2088). mark materialised: three per-kind copies (store.go:2112, finding.go:50, requirement.go:278) plus markReceiptOnly (store.go:2162). journal: journalEvent / journalEventBounded (store.go:2168-2209, two near-identical bodies). replay: reconcile (store.go:2302-2407) re-derives the stage per row via classifyPendingIntent (outbox_retire.go:78). retire: RetireIntent (outbox_retire.go:141-343). Lease rows are inserted already materialised=1 (lease.go:436,591,834); Rebuild fabricates rows with INSERT OR IGNORE (store.go:3119).
- State lives in: state.db outbox(materialised, journaled, intended_bytes, allocation_id, path, kind) + partial unique index unresolved_path_intent; the file on disk; receipts.jsonl; findings row 'reconcile:<wt>:<seq>'; temp file .<name>.aira-tmp-<seq>.
- Writers: One package (internal/store) but 9 files: store.go, finding.go, requirement.go, lease.go, outbox_retire.go, import_tickets.go, import_requirements.go (INSERT/UPDATE/DELETE sites listed above). Raw SQL at 18 sites; no single transition function.
- Validation: Not validated. Only guard is `AND materialised=0` in UPDATEs and the unique index. Representable illegal states: materialised=0 with journaled=1; materialised=1 with intended_bytes still set; outbox.kind='ticket-file' for a requirement allocation (AllocateID never sets kind: outbox_retire.go:94-103 documents it); an 'intent.retire' row that must keep allocation_id='' or the next Rebuild fails wholesale (outbox_retire.go:266-273). The pending/conflicted distinction is never stored, so reconcile, RetireIntent, eject (lifecycle.go:267) and the two importers (import_tickets.go:487-492, import_requirements.go:346-365) each re-derive it.
- Crash or restart: Designed for: reconcile resumes at the first incomplete stage. Gaps: (a) an external edit between the prepare commit and the rename leaves the row pending for good; every later write is E_PATH_INTENT_BUSY and eject is refused until manual `aira intent-retire`; the window is as long as a Rebuild holds the search lock. (b) an auto-resolved conflict (file reverted, reconcile replays) never deletes the 'reconcile:' finding: only RetireIntent deletes it (outbox_retire.go:321) and Rebuild deletes only 'scan:' keys (store.go:2715). (c) a malformed journal line makes the op return E_JOURNAL_CORRUPT after file and index are already committed.
- Tests: Good scenario coverage, not transition-level: store_test.go (TestReconcileResumesReceiptBeforeMaterialisation, TestReconcileRefusesPostCrashUserEdit, TestReconcileRedrivesJournalAfterMaterialisation), outbox_retire_test.go (1,440 lines), outbox_resolution_test.go, d2_journal_flush_test.go. No test enumerates the state x event table, because no such table exists.
- Overlaps: allocations.state (machine 2) records 'materialised' again in the same txn; tickets/requirements/findings index rows record it a third time; events.journaled records 'journaled' again (machine 3); the reconcile finding records 'conflicted' again; the file itself is the fourth witness.
- Hierarchy: Child of Project (machine 6). Parent of nothing; calls the ledger (machine 3) and allocation (machine 2).
- Explains findings: `store/write-protocol-refuses`, `store/journal-low-value`, `store/single-conn-wedge`, `core-entry-app/config-invalid-umbrella`
- Should be: **make-explicit**. Preferred: shrink it first. Take the path lock BEFORE reading (lock -> read -> compute -> write temp -> rename -> one DB txn), as schema 2 already does (entry/write.go:1101-1240). Then plain updates need no persisted intent at all: the only durable saga left is create (ID reserved before file exists). Make that one an explicit type in one file (store/intent_sm.go): states Reserved -> Written -> Indexed -> Logged, plus Conflicted and Retired as stored values; one Transition method that owns every outbox UPDATE/DELETE; reconcile, retire, eject and import call it instead of re-deriving. Delete the 'reconcile:' finding (derive from state), the three markXMaterialised copies' outbox UPDATE, and the duplicate journalEventBounded body.

### store/2: 2. ID allocation lifecycle

- Governs: One issued ID (ticket or requirement number, with optional split suffix). Purpose: never reissue an ID; tell 'issued but no file' from 'has file'.
- Today: implicit; spans packages: no
- States: allocated; materialised; recovered (file found with no row); retired (intent abandoned); any other string (receipt.State is inserted unchecked)
- Transitions: allocated: AllocateID/prepareCreate/requirement/import (store.go:1810,1902; requirement.go:243; import_requirements.go:375; import_tickets.go:559). allocated->materialised: store.go:2127, requirement.go:281 (also rewrites path/worktree for cross-worktree adoption). allocated->retired: outbox_retire.go:304 and journal replay store.go:2825. none->recovered: Rebuild scan store.go:3030. Rebuild from receipts: INSERT with state copied from the receipt (store.go:2959).
- State lives in: state.db allocations.state (TEXT, no CHECK); receipts.jsonl field State ('allocated'|'recovered'); journal.jsonl 'intent.retire' lines; existence of the entity file.
- Writers: store.go, requirement.go, outbox_retire.go, import_tickets.go, import_requirements.go (5 files, one package). String literals, no type.
- Validation: Partly, by `AND state='allocated'` guards on two UPDATEs. No enum type, no CHECK constraint; store.go:2959 writes whatever string the receipts file holds. 'materialised' is not rebuildable: after a database loss every such ID comes back as 'allocated' (receipts only say 'allocated') and nothing promotes it, so check falls back to stat-ing the file (check.go:255-300). So 'materialised' and 'allocated + file exists' are two encodings of one state. Kind is stored five times (allocations.kind, outbox.kind, receipt.Kind, path directory, prefix_ownership.kind) and reconciled by reconcileAllocationKind (store.go:2981).
- Crash or restart: Crash after the allocation commit and before the receipt append: repaired by reconcile/retire from the outbox row. Database loss: states collapse as above; retirement survives only through the journal line, which the code admits is forgeable (store.go:2808-2820).
- Tests: allocation_kind_test.go, split_suffix_test.go, ledger_integrity_test.go (TestRebuildOnARecreatedStateMintsRecoveredAllocations), store_test.go rebuild tests. Scenario tests, no transition table.
- Overlaps: Machine 1 (outbox.materialised set in the same txn), receipts.jsonl State, journal retire lines, file existence, id_counters high water (machine 4), and schema 2's high-water file (machine 14).
- Hierarchy: Child of Project. Used by the write saga's create path.
- Explains findings: `store/split-counter-authority`, `domain/id-counter-seeds-at-one`, `operational-evidence/own-check-fails`, `capability-product/check-false-fail-masked`
- Should be: **merge**. Merge into the receipts ledger as the single authority: a receipt line IS the allocation (states Issued, Retired; 'has a file' is derived by stat, as check already does). Delete allocations.state values 'materialised' and 'recovered' as stored facts, delete the kind copies except the path, and keep the allocations table at most as a rebuildable cache with a CHECK constraint. If the table stays authoritative instead, give it a Go enum, a CHECK, and one transition function.

### store/3: 3. Event journalling (events row -> journal.jsonl line)

- Governs: One sequence-numbered event. Purpose: get a DB event durably into the per-repo journal.jsonl exactly once.
- Today: implicit; spans packages: no
- States: DB-only pending (events.journaled=0, outbox.journaled=0); appended to file but not marked (crash window); journaled (both flags 1); never-journal by design (watchdog rows, journaled=0 for ever); DB-only with no replay driver (rant.create / rant.reviewed / rant.redacted: events row, no outbox row); poison (key conflict or orphan row; skipped each flush); torn tail (file ends mid-line; repaired on next append)
- Transitions: insertEvent* in the mutation txn (store.go:3229-3270, 14 call sites). append + mark: journalEvent (store.go:2168) or journalEventBounded (:2190). replay: replayUnjournaledEvents (:2415) and FlushDeferredJournal (:2448), both driven by OUTBOX rows only. Rebuild re-imports file lines as journaled=1 (:2771) and fabricates journaled=0 rows (:3105). .hwm sidecar caches (size, maxSeq) to skip the dedup scan (:3718-3752).
- State lives in: events.journaled; outbox.journaled; presence of the line in <common>/aira/journal.jsonl; journal.jsonl.hwm and receipts.jsonl.hwm sidecars; journal.lock.
- Writers: store.go, lease.go, rant.go, watch.go, outbox_retire.go, requirement.go, import_*.go insert; store.go marks. Daemon flusher triggers it (daemon/server.go:816) through the store API.
- Validation: No. 'journaled' is stored twice (events and outbox) and the replay reads only the outbox copy. Three populations share one flag with different meanings: outbox-backed (replayed), rant events (inline only: a crash between the commit at rant.go:176/370/434 and journalEvent leaves journaled=0 with nothing that will ever retry), and watchdog rows (never, by design, watch.go:12-40). events.journaled is written and never read by non-test code.
- Crash or restart: Outbox-backed: replayed by reconcile, Rebuild or the daemon flusher; append is idempotent by full-file scan or hwm fast path. Rant events: lost from the journal silently. Watchdog rows: their seq numbers are reissued after a DB loss (watch.go:33-40). A malformed mid-file line blocks every later mutation with E_JOURNAL_CORRUPT.
- Tests: d2_journal_flush_test.go (13 tests), store_test.go journal dedup/torn-tail tests, watch_test.go, m3_test.go TestLeaseEventRebuildRecoversAfterJournalAppendFailure. No test for the rant crash window.
- Overlaps: Machine 1 (outbox.journaled is the saga's last stage), receipts.jsonl (an allocation is recorded in both files and cross-checked by ensureAllocationEvent store.go:3081), events table itself (the journal is a second copy of it).
- Hierarchy: Should be a leaf service used by machines 1, 2 and leases. Today it is entangled with the outbox.
- Explains findings: `store/journal-low-value`, `domain/event-log-says-nothing`, `store/split-counter-authority`
- Should be: **delete**. Decide per the journal finding. Recommended: delete journal.jsonl and both journaled columns; keep receipts.jsonl as the only per-repo ledger (with a 'retired' line kind) and keep `events` as a DB-local watch stream with no cross-store meaning. That removes this machine, FlushDeferredJournal, replayUnjournaledEvents, the hwm sidecars for the journal and E_JOURNAL_CORRUPT on the write path. If the journal is kept as an audit log, make it one machine: a single `journal_state` on the events row (Pending, Appended, Exempt), one driver that reads events not outbox, and rants either get the same driver or are declared Exempt.

### store/4: 4. Counter trust (ledger absorbed or not)

- Governs: Per project: whether this state.db may hand out sequence numbers and IDs. Purpose: never issue a number the per-repo log already holds.
- Today: implicit; spans packages: no
- States: no row (refused); next_seq=0 demoted / 'not yet read the log' (refused, E_RECONCILE_REQUIRED); next_seq>=1 trusted; trusted but burned (counter above log high water without holding the log's lines)
- Transitions: seed 1 or 0 at first registration via counterSeed (audit_owner.go:191, store.go:1745). demote to 0 on registration that could not claim (store.go:1757). lift by Rebuild from max(log, own tables, scans) (store.go:2742-2757, 2876-2890). refuse in nextSequence (store.go:3206-3223). id_counters: seeded 1 (store.go:1729), lifted by Rebuild.
- State lives in: state.db event_counters.next_seq (the integer 0 is a sentinel state) and id_counters.next_number; implicitly compared with the high water of receipts.jsonl and journal.jsonl.
- Writers: store.go (registerDB, Rebuild, nextSequence, nextNumber), audit_owner.go (decision). One package, two files.
- Validation: A magic value of an integer column is the state; any UPDATE can change it. 'Trusted' cannot be told from 'burned' by the counter alone, which is why holdsAuditLog (audit_owner.go:210) re-reads the whole log and DB. Races between registration demotion and Rebuild lift are argued in a 20-line comment as 'reasoned, not reproduced' (audit_owner.go:343-354). id_counters has no equivalent guard: a first registration seeds 1 even when ticket files exist.
- Crash or restart: Fail-closed: a demoted counter refuses all mints until `aira check` / `reconcile --rebuild`, which costs a full Rebuild (machine 9).
- Tests: ledger_integrity_test.go, ledger_integrity_round4_test.go, ledger_integrity_review_test.go (about 1,800 lines, five review rounds). Scenario tests.
- Overlaps: Machine 5 (owner marker asserts the same fact: 'this state has absorbed the log'); receipts/journal high water; schema 2's high-water file.
- Hierarchy: Child of Project; sibling of machine 5 recording the same fact.
- Explains findings: `store/split-counter-authority`, `domain/id-counter-seeds-at-one`
- Should be: **merge**. Merge with machine 5 into one 'ledger binding' fact, or delete both by moving allocation into the ledger: lock receipts.jsonl, read its high water, append, return the ID (what schema 2 does with aira/high-water/<PREFIX>). Then no counter in state.db is authoritative, there is nothing to demote, and E_RECONCILE_REQUIRED and synchronous=FULL-for-counters go away. This reverses the recorded 'SQLite is the coordination authority' decision and must say so in the plan.

### store/5: 5. Audit-log ownership (owner.json)

- Governs: Per repository: which machine-wide AIRA state may append to <common>/aira/receipts.jsonl and journal.jsonl.
- Today: explicit-leaky; spans packages: yes
- States: absent; ours; other; unreadable; torn claim (zero-length marker after retries)
- Transitions: absent->ours only by claimAuditOwnerIfEligible (O_EXCL create, audit_owner.go:268-331), called from registration (:363) and from Rebuild's tail (store.go:2896-2910). No transition out of ours/other: nothing ever removes or rewrites the marker (eject and purge do not touch it).
- State lives in: File <git-common-dir>/aira/owner.json naming a state directory; classified on every append by readAuditOwner.
- Writers: audit_owner.go only (one creation site). Readers: store.go (Rebuild, journalEvent, appendReceiptIfMissing), check.go:158-170, and core/core.go:1946-1959.
- Validation: The read side is a clean enum (auditOwnerKind). The lifecycle is not encapsulated: the rule 'when unmarked, run Rebuild before Reconcile' is implemented twice, in store.Check (check.go:158-170) and in the reconcile verb handler in another package (core/core.go:1946-1959, by matching the error code E_STATE_NOT_OWNER). There is no release transition, so an ejected or moved state dir leaves a repository owned by a dead state with no verb to recover.
- Crash or restart: Crash between create and write leaves a zero-length marker = 'unreadable' = every write refused until a human deletes the file.
- Tests: ledger_integrity*_test.go (TestAForeignStateIsRefusedAtRegistration, TestConcurrentRegistrationsLeaveOneOwnerAndOneRegistration, etc.).
- Overlaps: Machine 4 (same fact), and Project registration (machine 6): 'registered in this state' and 'owned by this state' are two records of one binding.
- Hierarchy: Child of Project registration.
- Explains findings: `store/split-counter-authority`
- Should be: **merge**. Merge into the Project machine as its 'ledger bound' sub-state, or delete with machine 4 if allocation moves into the ledger (then any state can append under the file lock and no owner is needed). If kept: move the 'claim before replay' sequencing out of core.go into one store function, and add the missing release/re-claim transition to eject.

### store/6: 6. Project registration lifecycle

- Governs: One project (hash of the git common dir) in the machine-wide state. Purpose: adopt, serve, eject, re-adopt.
- Today: implicit; spans packages: yes
- States: unknown (no config, no row); configured-not-registered (.aira/config exists, no projects row); staged (projects + worktrees row, no prefix_ownership); registered; ejecting (daemon in-memory set); ejected (ejections tombstone, no projects row); staged over a tombstone (both rows present)
- Transitions: init: Preflight -> Stage -> Rebuild or CommitInit -> Register(bootstrap clears tombstone), deferred rollback on error. Implemented twice: app/project.go:382-420 and daemon/server.go:1436-1480. Ordinary verbs: Register upserts on every scope open (store.go:1636-1763). eject: daemon beginEject (daemon/eject.go:132) -> db.Eject txn (lifecycle.go:248-349) -> TrimRegistryProject -> purge.
- State lives in: state.db projects, prefix_ownership, ejections, event_counters rows; registry.jsonl breadcrumb lines; <root>/.aira/config; owner.json; daemon maps ejecting/scopes/projectUses.
- Writers: store/store.go, store/lifecycle.go, app/project.go, daemon/server.go, daemon/eject.go.
- Validation: No state type. State is the combination of row presence across four tables plus two files. 'Staged' is distinguishable from 'registered' only by counting prefix_ownership rows (lifecycle.go:197-203). Representable illegal state, reasoned from code and not executed: a kill between StageAdoption and RegisterBootstrap while re-adopting an ejected project leaves projects row + tombstone; ordinary Register then says E_NOT_ADOPTED 'run aira init' (store.go:1640-1644), init says E_ALREADY_INITIALIZED (lifecycle.go:161), and eject fails on the ejections primary key (lifecycle.go:321). The rollback is a Go defer, so it does not run on a kill.
- Crash or restart: Register: breadcrumb before DB row, tolerated as stale evidence. Eject: crash after the DB txn and before the registry trim leaves breadcrumbs for a tombstoned project (harmless, refused on rediscovery). Init: see wedge above.
- Tests: ledger_integrity_test.go TestInitAdoptionLeavesTheCounterSet, schema2_scope_test.go, daemon eject_test.go. No test kills between stage and register.
- Overlaps: Machine 5 (ownership), machine 4 (counter seeded at registration), machine 7 (worktree rows created in the same txn), the daemon scope cache, and the schema field in .aira/config (schema 2 projects are registered through the same rows but none of the ticket machinery applies).
- Hierarchy: Root of this area. Contains worktrees (7), ledger binding (4, 5), allocations (2), write intents (1), index (8).
- Explains findings: `capability-product/two-ticket-stores`, `domain/two-work-item-models`, `core-entry-app/two-ticket-systems-same-verbs`, `domain/identity-is-a-path-hash`, `store/sqlite-only-authoritative`
- Should be: **make-explicit**. One ProjectSM in internal/store (project_sm.go) with a stored `state` column on projects: Staged, Registered, Ejected (tombstone becomes a state of the same row instead of a second table). All transitions through one method; init and eject in app and daemon call Adopt()/Eject() instead of sequencing Preflight/Stage/Rebuild/Register themselves, which removes the duplicated saga. Startup recovery rule: a Staged row older than its creator is rolled back. The daemon's 'ejecting' set stays as a lock, not a state.

### store/7: 7. Worktree registration and activity

- Governs: One checkout of a project. Purpose: know which roots to scan and attribute index rows to.
- Today: implicit; spans packages: yes
- States: unknown; breadcrumbed only (registry.jsonl line, no row); active (row, active=1); inactive (row, active=0: root not a valid git root at last Rebuild); discovered-only (git worktree list, no line or row); bound to ticket(s) (worktree_bindings rows)
- Transitions: register: append line + upsert active=1 on every scope open (store.go:1663,1708,1776-1780). active<->inactive: only inside Rebuild, one autocommit UPDATE per entry (store.go:2605, 2927-2933). discovery: discoverWorktrees merges git's list each Rebuild (store.go:3933). No delete path for rows or lines except project eject.
- State lives in: state.db worktrees.active/root/updated_at; registry.jsonl (append-only, last line wins); git's own worktree list; worktree_bindings; daemon maps coveredWorktrees and discoveryFailed.
- Writers: store/store.go (Register, RegisterWorktree, markWorktreeActive), store/worktree_binding.go, store/lifecycle.go (trim); daemon discovery reads the registry and keeps its own maps.
- Validation: A boolean recomputed as a side effect of an unrelated operation. 'Active' is stale between Rebuilds and is written outside the Rebuild transaction, so a Rebuild that fails later has still flipped it. There is no 'removed' state: 617 rows / 6,302 registry lines for a handful of live roots (reported as measured in the review, not re-measured here). Identity is a hash of the path, so a new worktree at a reused path inherits rows and bindings.
- Crash or restart: Benign: stale breadcrumbs are kept on purpose (AIRA-88). Cost is unbounded growth and Rebuild walking dead roots.
- Tests: store_test.go TestRebuildSkipsStaleRegistryWorktree, TestRebuildIncludesUnregisteredGitWorktree; worktree_binding_test.go. Incidental.
- Overlaps: Four records of 'this worktree exists': registry.jsonl, worktrees row, git worktree list, daemon coveredWorktrees. They disagree routinely (that is what active=0 papers over).
- Hierarchy: Child of Project. Parent of per-worktree index rows and bindings.
- Explains findings: `store/no-gc-unbounded-growth`, `coordination-worktree/coordination-state-never-pruned`, `performance/registry-append-only-reparsed`, `daemon-lifecycle/registry-discovery-unbounded-rescan`, `coordination-worktree/binding-inherited-by-reused-worktree-name`, `operational-evidence/own-check-fails`, `domain/identity-is-a-path-hash`
- Should be: **derive**. Derive existence from `git worktree list` at use (git is the authority for which checkouts exist) and delete worktrees.active. Keep registry.jsonl only as the cross-project list of common dirs (one line per project, compacted), not per worktree. Rows keyed by a vanished worktree are deleted when discovery no longer lists it. Bindings key on git's worktree identity plus creation time so a reused path does not inherit.

### store/8: 8. Derived index freshness (tickets / relations / requirements / findings projections)

- Governs: Per (project, worktree, entity): whether the SQLite projection matches the file. Purpose: fast queries and divergence warnings.
- Today: implicit; spans packages: yes
- States: fresh (row digest == file digest); stale (digest differs, or row with no file); missing (file with no row); unestablished (scan inconclusive: U_INDEX_UNESTABLISHED); orphan row (worktree gone)
- Transitions: upsert on each mutation (store.go:2134, finding.go:50-53, requirement.go:284) and in Rebuild (store.go:2832, 2855). Rebuild deletes relations, requirements and review findings wholesale (store.go:2701-2711) but only upserts tickets. Freshness is never stored: recomputed on every list/show/check by comparing digests (query.go:304-327, 662-677; check.go checkStaleIndex; relationIndexDivergence; findingIndexDivergence).
- State lives in: state.db tickets, relations, requirements, findings(subtype='review') rows with digest columns; the files; the W_STALE_INDEX warning and the check 'stale-index' dimension are the recomputed status.
- Writers: store.go, finding.go, requirement.go, import_*.go. Status recomputed in query.go, check.go, relation_ready.go; consumed in daemon/eject.go:247-262 (refuses eject unless stale-index passes) and cmd/aira/tui_data.go.
- Validation: Not a stored state, so nothing to validate; but one state is absorbing: a row whose file was deleted stays 'stale' for ever because no code deletes ticket rows, and that blocks eject. The projection is not the read path: list and ready scan the files and use the index only to attach a warning.
- Crash or restart: A crash between file rename and the index txn leaves stale; reconcile's dispositionAlreadyWritten branch repairs it. External edits (git checkout, merge) make everything stale until Rebuild.
- Tests: m3_test.go TestRelationsDerivedIndexMaterialisesAndRebuilds, schema_version_test.go TestStoreGetIncomingRelationsDetectsStaleEdit, query_test.go, check_dimension_seed_test.go. No test for the deleted-file absorbing state.
- Overlaps: The files themselves (every column is a copy), machine 1's 'materialised', machine 2's 'materialised'.
- Hierarchy: Child of Worktree. Rebuilt by machine 9.
- Explains findings: `store/ticket-index-unused`, `domain/derived-index-write-only`, `performance/ticket-index-write-only`, `operational-evidence/own-check-fails`, `capability-product/check-false-fail-masked`, `domain/readiness-is-per-checkout`
- Should be: **delete**. Delete the tickets table, W_STALE_INDEX, indexStale, checkStaleIndex and the stale-index eject gate; answer from one file scan as ready and grep already do (FTS was already converted to a private per-query index, search.go:28-57, which is the model). Keep relations only if `show` needs it, and then delete rows by scanned set in Rebuild. Replace rant.go:652's ticket-existence lookup with a file stat. If any projection stays, its only states are Present/Absent and it is deleted-then-rebuilt per worktree, never upsert-only.

### store/9: 9. Rebuild run

- Governs: One execution of Store.Rebuild for a project. Purpose: recompute counters, allocations, events and projections from files, refs and the ledger; claim an unmarked ledger.
- Today: implicit; spans packages: no
- States: owner pre-check; holding rebuild.lock (machine-wide); replayed deferred journal (only if owner is ours); scanning worktrees and refs (worktrees.active already mutated); holding finding + requirement + search locks; index transaction open; committed, claim pending; claimed; post-claim replay; recovered receipts appended
- Transitions: Straight-line code in one 425-line function (store.go:2501-2925); state is the program counter plus two locals (`replayed`, `owner`). Triggers: `aira check` (twice in one Check when unmarked: check.go:164 and :228), `reconcile --rebuild`, init adoption, eject durability check via Check.
- State lives in: Goroutine position; four flock files; side effects already committed at each point (worktrees.active per entry, then the big txn, then owner.json, then journal and receipts appends).
- Writers: store.go only. Callers in core/core.go, daemon/storeops.go:258, daemon/server.go:1468, app/project.go:415, store/check.go.
- Validation: No phases are recorded, so an interrupted Rebuild is indistinguishable from none. Each phase is individually idempotent, which is what makes that tolerable, except: worktrees.active is flipped before the scan can fail; and a kill after the index txn and before the claim leaves a lifted counter with no marker, which the next registration may demote again (audit_owner.go:343-354).
- Crash or restart: Re-run from the top. No partial-progress reuse; cost is the full git fan-out each time (one `git ls-tree` per ref per worktree, store.go:4257-4291) under a machine-wide lock taken with an uncancellable blocking flock (store.go:3533-3545).
- Tests: About 20 TestRebuild* in store_test.go plus ledger_integrity tests; rebuildPhaseBHook and beforeRebuildFindingReconstruct test seams show the phases are real but unnamed.
- Overlaps: reconcile (machine 1's replay) does part of the same repair; Check sequences both; the two overlap on journal replay (replayUnjournaledEvents is called from Rebuild and the same rows are handled by reconcile).
- Hierarchy: A procedure over Project; drives machines 2, 3, 4, 5, 7, 8.
- Explains findings: `store/rebuild-git-storm`, `performance/check-rebuild-git-fanout`, `store/write-protocol-refuses`, `operational-evidence/own-check-fails`
- Should be: **make-explicit**. Keep as a procedure, not a persisted machine, but shrink until it is obviously one: split into Scan (pure, no locks, no writes, returns a snapshot) and Apply (one transaction, under a per-project lock, not the machine-wide rebuild.lock). With machines 3, 4, 5 and 8 deleted or merged, Apply reduces to 'load receipts into the allocation cache'. Move the active flag out (machine 7), take locks with a context, and make replay belong to exactly one of reconcile or Rebuild.

### store/10: 10. Check report dimension status

- Governs: One honesty dimension of one `aira check` run. Purpose: never report a dimension as pass unless its checker ran.
- Today: explicit-leaky; spans packages: no
- States: absent (not yet evaluated); pass; fail; unevaluated
- Transitions: establishDimension absent->pass (check.go:55), unevaluateDimension any-but-fail->unevaluated (:67), addFinding ->fail, finaliseDimensions absent->unevaluated (:80).
- State lives in: In-memory map CheckReport.Dimensions (string -> string) for the duration of one call.
- Writers: check.go helpers, plus direct map writes that bypass them at check.go:273 and :293 (`report.Dimensions["allocated-id-file"] = "fail"`) and :116.
- Validation: Helpers enforce 'fail is sticky' and 'absent is not pass'. The map is exported and string-typed, so the direct writes and any caller can set anything. Readers match on strings in another package (daemon/eject.go:247-262).
- Crash or restart: None; ephemeral.
- Tests: check_dimension_seed_test.go (406 lines) tests the seed/finalise rules directly: the closest thing to transition-level tests in this area.
- Overlaps: None for the status itself; the facts it reports are the recomputed statuses of machines 1, 2 and 8.
- Hierarchy: Leaf, ephemeral.
- Explains findings: `capability-product/check-false-fail-masked`
- Should be: **keep**. Keep; tighten to the board convention: an unexported dimension status type with the three helpers as the only writers (replace the three direct map writes), and export a read-only view. Small, about 20 lines.

### store/11: 11. Rant redaction

- Governs: One rant's free text. Purpose: erase a pasted secret logically and physically.
- Today: implicit; spans packages: no
- States: live (redacted=0); logically redacted (redacted=1, body = sentinel); physically purged (WAL truncated); purge incomplete (E_RANT_REDACTION_INCOMPLETE returned, not stored)
- Transitions: live->redacted in one txn that also scrubs review notes and drops legacy search_fts (rant.go:385-432); ->purged by wal_checkpoint(TRUNCATE) (rant.go:446-467). Re-running redact retries the purge.
- State lives in: rants.redacted column; body sentinel; the append-only trigger's single exception (store.go:1626-1633); WAL file contents. 'Purged' is not recorded anywhere.
- Writers: rant.go only.
- Validation: redacted is a one-way boolean enforced only by the absence of any un-redact code. The purged/incomplete distinction lives only in the return value of one call: after an incomplete purge nothing remembers that a retry is owed. The board has a second, independent redaction that is logical only.
- Crash or restart: Crash after the commit and before the checkpoint: logically redacted, bytes may remain in the WAL, nothing retries. Also the rant.redacted event may never reach the journal (machine 3).
- Tests: rant_test.go TestRantRedactErasesEveryProseSurfaceKeepsProvenance, TestRantRedactReportsIncompletePhysicalErasureWhenWALHeld.
- Overlaps: Board message redaction (store/board.go) is a second implementation of 'redact text held in state.db' without the WAL step.
- Hierarchy: Leaf under Project (rants are DB-only content).
- Explains findings: `security/board-redact-not-physical`, `store/sqlite-only-authoritative`, `store/legacy-migration-code`
- Should be: **make-explicit**. One small redaction helper used by both rants and board: states Live -> Redacted -> Purged with `purge_pending` stored (a column or a one-row table), so a daemon pass or the next open retries the checkpoint. Delete the search_fts drop with the rest of the legacy migration code.

### store/12: 12. Schema version (state.db and confine.db)

- Governs: The on-disk database format. Purpose: create or upgrade tables once.
- Today: implicit; spans packages: no
- States: 0/1 (fresh or legacy); 2; 3 (current); newer than supported (refused for state.db only)
- Transitions: initDB (store.go:910-952): <2 runs all DDL + two legacy migrations; <3 runs migrateBoardV3; then sets user_version. initConfineDB (store.go:1283-1306) sets its version with no newer-version refusal.
- State lives in: PRAGMA user_version in each file; table existence (CREATE TABLE IF NOT EXISTS).
- Writers: store.go, board_schema.go.
- Validation: state.db: guarded. confine.db: a newer file is silently stamped back down. A column added only to stateSchemaDDL is skipped on existing databases because the table already exists and the version gate passes. Legacy branches for versions that cannot exist under the zero-migration policy remain.
- Crash or restart: Upgrade runs in one BEGIN IMMEDIATE, so it is atomic for state.db. The cross-database confine copy is made retryable by multiset de-duplication (store.go:1023-1187).
- Tests: schema_version_test.go (468 lines), mostly testing the legacy migrations.
- Overlaps: Table existence duplicates the version number as the record of 'schema applied'.
- Hierarchy: Below everything; per database file.
- Explains findings: `store/legacy-migration-code`
- Should be: **keep**. Keep as a tiny explicit ladder: an ordered list of (version, step) applied in one transaction, same code for both databases, refusal of newer versions in both. Delete store.go:987-1281. State the policy once: a bump either carries an ALTER step or declares state.db disposable.

### store/13: 13. File locks (rebuild, search, finding, requirement, path, journal, receipts, registry, lease-token, entry-write)

- Governs: Mutual exclusion between AIRA processes over files in the state dir and the git common dir.
- Today: implicit; spans packages: yes
- States: free; held (by an open fd)
- Transitions: acquireLock (blocking, no context, store.go:3533) or acquireLockBounded (2 s, store.go:3548); released by fd close or unlockFile. Lock order is a convention stated in comments (outbox_retire.go:183-186: finding -> search -> path -> DB); Rebuild takes rebuild -> finding -> requirement -> search (store.go:2513-2561); requirement mutations take requirement first.
- State lives in: Kernel flock on files: <state>/rebuild.lock (machine-wide), <state>/search-rebuild.<project>.lock, <common>/aira/locks/{finding-rebuild,requirement-rebuild,path-<hash>,entry-write}.lock, journal.lock, receipts.jsonl.lock, registry.jsonl.lock.
- Writers: store.go, search.go, finding.go, requirement.go, outbox_retire.go, lease.go, lifecycle.go, import_requirements.go; a separate implementation in entry/write.go:108.
- Validation: No ownership state is persisted (the kernel releases on death), so this is not a state machine and has no crash state. What is implicit is the ORDER: it exists only in comments, the names say 'rebuild' for locks that guard ordinary mutations, release is inconsistent (`defer lock.Close()` vs unlockFile), most acquisitions cannot be cancelled, and path lock files are created per path and never removed.
- Crash or restart: Process death releases every lock. No stale-lock recovery needed.
- Tests: d2_journal_flush_test.go bounded-lock tests; lock ordering is untested (the deadlock found in PR #74 was caught by review).
- Overlaps: The unique index unresolved_path_intent is a second, persistent 'path is busy' lock that DOES survive a crash; it and the path flock guard the same thing and are the source of E_PATH_INTENT_BUSY wedges.
- Hierarchy: Helper used by machines 1, 3, 8, 9, 14. Not a machine.
- Explains findings: `store/rebuild-git-storm`, `store/write-protocol-refuses`, `store/no-gc-unbounded-growth`
- Should be: **keep**. Keep as a helper, not a machine. One lock type with a declared rank (acquire panics or errors on out-of-order), context-aware acquisition everywhere, one release function, per-project scope instead of the machine-wide rebuild.lock, and a fixed set of hashed path-lock files. Share it with internal/entry. Drop the persistent busy index once the write saga locks before reading.

### store/14: 14. Schema-2 entry write and allocator (internal/entry)

- Governs: One create or edit of an entry file in a schema-2 project, and its per-prefix ID high water. Purpose: the same job as machines 1, 2 and 4, without SQLite.
- Today: implicit; spans packages: no
- States: idle; holding entry-write.lock; high water advanced (aira/high-water/<PREFIX> written); temp file written (.aira-entry-*.tmp); linked/renamed into place; stale temp left by a killed writer
- Transitions: runCreate: lock -> compute high water from file + worktree scan -> write high-water file -> sweep stale temps -> temp -> fsync -> link (O_EXCL semantics) (entry/write.go:428-510). Edits: lock -> read -> validate whole store -> temp -> rename (entry/write.go:1101-1240).
- State lives in: <common>/aira/locks/entry-write.lock; <common>/aira/high-water/<PREFIX>; temp files in the store dir; the entry file. Selected by `schema: 2` in .aira/config (daemon/scope.go:30-45), with verbs refused or rerouted by entry/guard.go.
- Writers: internal/entry/write.go only.
- Validation: Straight-line under one lock; no persisted intermediate state except a burned number (high water written before the link) and stale temps, both handled. A malformed high-water file refuses with E_ALLOCATION_UNSAFE and a manual recovery text.
- Crash or restart: Killed after the high-water write: one ID is skipped, never reused. Killed with a temp: swept by the next writer under the lock. No wedge state.
- Tests: internal/entry tests (not opened in detail here).
- Overlaps: Product-level duplicate of machines 1, 2, 4 and 13: two write protocols, two ID allocators, two lock helpers, selected by a config integer. A project can only be in one, so they do not disagree at run time, but every invariant is implemented twice.
- Hierarchy: Parallel to the schema-1 stack under Project; should be the same stack.
- Explains findings: `capability-product/two-ticket-stores`, `simplify-challenge/two-ticket-stores`, `domain/two-work-item-models`, `core-entry-app/two-ticket-systems-same-verbs`
- Should be: **merge**. This is the from-scratch minimum and has no recovery states. Make it the single file-write and allocation protocol for both schemas: move lock + high-water + temp/rename into one store-level writer (one file), have schema-1 ticket/finding/requirement writes call it, and layer the ledger receipt on top only where a cross-clone record is wanted. That deletes machine 1's persisted intent for updates, machine 4's counters and most of machine 2.

Left out by the reader: Not covered, or only touched:
- Lease machine (leases table free/held with CHECK constraints, token files under the lease state dir, lapse reaper, lease.go 850 lines). Only its outbox/journal rows are covered (machines 1 and 3). It has a real two-step saga (DB commit then token file commit, lease.go:455-466) that another area should own.
- Message board tables and their explicit machines (store/board.go, board_schema.go): persistence side not reviewed.
- confine.db tables (confine_runs, peak history, resource budget, session tiers): run-history state belongs to the runner/admission area. Not reviewed.
- Store handle modes: writable vs OpenReadOnly (query_only), `bootstrap` and `register` constructor flags, lazy confine DB handles (store.go:158-251), open retry on transient disk I/O. These are small mode flags, not reviewed as a machine.
- Daemon scope cache (scopeEntry ready channel, coveredWorktrees, discoveryFailed, projectUses/ejecting in internal/daemon/server.go and eject.go): mentioned as an overlap with machines 6 and 7 only.
- Findings (review findings disposition open/waived etc.) and requirements status as domain machines; test-report flaky and compute-conservation reconciliation findings (delete-and-recompute rows, testreport.go:506, compute.go:565).
- Import batch progress (import_tickets.go, import_requirements.go) beyond their re-reading of outbox state.
- JSONL torn-tail repair and .hwm sidecars are folded into machine 3, not listed separately.
- FTS: no machine remains (grep builds a private in-memory index per query, search.go:28-57); only the legacy search_fts drop in rant redaction is left.

Caveats on evidence: row counts and sizes quoted from the review are reported as measured there, not re-measured. The staged-over-tombstone wedge (machine 6) and the rant journal crash window (machine 3) are reasoned from the code paths cited, not executed. internal/entry tests were not opened. Nothing in rust/aira-intel, internal/intelclient or the Gemini worktree was read.

## message-board

Intended stack for this area, as the reader saw it: Based on how the board is supposed to work (spec docs/specs/aira-board-protocol-v1.md section 6, and the code), the board needs four machines and three plain types, nested as follows.

Event log (plain type, root, not a state machine): owns the sequence counter, the retention floor and the message id counter; operations Append (allocate seq and write the event row together), Compact, CheckCursor. Everything durable below takes its sequence numbers from here.

- Message machine (durable, one per message): open, closed, redacted, with expired derived from expires_at, and a stated terminal edge 'deleted by retention'. One file in internal/domain, one save function in the store.
  - Receipt machine (durable leaf, one per message and recipient): none, seen, ack, nack, done. Reads the parent message state read-only.
- Agent position machine (durable, one per agent): the current CursorSM extended to own all three positions committed, delivered and nudged in one board_cursors row, with the state derived from the numbers and the poll policy inside it, keyed by an explicit PollMode value.
- Wait protocol (ephemeral, two ends of one wire contract, not overlapping if they share the contract):
  - Daemon wait exchange machine: a pure step function that drives a small loop; uses the notifier and the slot semaphore as primitives.
  - Client wait machine: as today, with the driver handling refusals.

Plain types and functions, not machines: subscription filter record (optional value plus matching functions); idempotency lookup (one function over a unique key); board notifier (primitive); PollMode (value computed once in domain); session identity resolver (one function shared with confine).

Outside the board, in the install area: hook installation state per harness, derived from the harness files.

Removed: IdempotencyGateSM and SubscriptionSM as machines, the stored 'expired' state, the cursor state column, the hook watermark file and its lock, WaitExchangeSM's shadow fields, the SubscriberRootSM named only in comments.

Net: eight declared machines become four real ones (message, receipt, agent position, and the wait pair counted as two ends), each in one file in one package, with persistence behind one load/save pair per machine in internal/store.

### message-board/1: MessageSM (message lifecycle)

- Governs: One board message: whether it can still be receipted, closed or redacted.
- Today: explicit-leaky; spans packages: yes
- States: open; closed; expired; redacted
- Transitions: open->closed (Close by sender, or anyone with Force); open->expired (MaterializeExpiry when now >= expires_at, or Transition(Expire)); open|closed|expired->redacted (Redact, any agent, no guard); closed->closed, expired->expired, redacted->redacted are no-ops; everything else is refused with E_MSG_TRANSITION_INVALID. internal/domain/msg_lifecycle_sm.go:186-354.
- State lives in: SQLite board_messages.state, expires_at, closed_at, closed_by, body (internal/store/board_schema.go:20-36); in memory domain.MessageSM (unexported fields).
- Writers: Transition logic in internal/domain/msg_lifecycle_sm.go only. Persistence is hand-written in a second package with no save helper: INSERT at internal/store/board.go:~800-806, UPDATE state in materializeExpiryInTx :382-392, UPDATE state/closed_at/closed_by in CloseMessage :~1706-1712, UPDATE state/body in RedactMessage :~1778-1784. Two packages, four SQL write sites.
- Validation: Transitions are validated and the fields are unexported. Three leaks. (1) Expiry is stored twice: as state='expired' and as state='open' with expires_at in the past; Resolve(now) hides the difference, but SQL reads the raw column (ListMessages 'expired' filter uses state IN ('open','expired') at board.go:1544-1552). (2) RestoreMessageSM (:73-102) checks no cross-field invariant, so open with closed_by set, closed with empty closed_by, or expired with no expires_at all load. (3) 'redacted implies body is [redacted]' is enforced only by the store UPDATE, not by the machine. Transition(Expire) has no production caller (grep finds MessageEventExpire only in the SM file and tests); MaterializeExpiry is a second, unvalidated entry to the same edge.
- Crash or restart: Each mutation runs in one IMMEDIATE transaction, so there is no torn state. Expiry is materialised lazily: a crash leaves state='open' and Resolve still reports expired. Expiry emits no board event and no notify, so a sender waiting on a message that expires is never woken.
- Tests: Transition-level matrix: TestMessageSM_Matrix and TestMessageSM_ResolveAndMaterializeExpiry (internal/domain/msg_sm_test.go:397, 647). Restore invariants are untested because none exist.
- Overlaps: Itself: stored 'expired' versus expiry derived from expires_at. Receipt summaries and TicketThreadSummary read raw message and receipt state strings in SQL (board.go:~1885-1890), bypassing Resolve.
- Hierarchy: Parent of ReceiptSM, which reads Resolve(now) read-only. Allocates sequence numbers from BoardLogSM through the store. Contained by the row-retention lifecycle (compaction deletes the row).
- Explains findings: `security/board-redact-not-physical`, `mcp-skill-msg/board-hook-injection (redact has no actor guard, close needs only force)`, `mcp-skill-msg/board-overbuilt`
- Should be: **keep**. Keep as the one real durable machine. Stop storing 'expired': keep open/closed/redacted in the column and derive expired from expires_at only, which removes MaterializeExpiry, materializeExpiryInTx, the Expire event and the dual SQL filter. Add cross-field checks to Restore. Give it one save function so the four SQL write sites become one, and return the redacted body as a transition effect.

### message-board/2: ReceiptSM (per-recipient receipt)

- Governs: One (message, recipient) pair: how far the recipient has acknowledged the message.
- Today: explicit-clean; spans packages: no
- States: none; seen; ack; nack; done
- Transitions: none->seen|ack|nack|done; seen->ack|nack|done; ack->nack|done; nack and done are terminal. Same state with the same reason is a no-op; same state with a different reason is E_MSG_RECEIPT_CONFLICT; backward moves are E_MSG_TRANSITION_INVALID. Guards run first: parent message must resolve to open, no self-receipt, addressed-recipient only, nack needs a reason, seen forbids one. internal/domain/msg_receipt_sm.go:199-398.
- State lives in: SQLite board_receipts (msg_id, by_agent, state, reason, seq, updated_at); 'none' is the absence of a row. In memory domain.ReceiptSM.
- Writers: internal/domain/msg_receipt_sm.go (Transition, AttachSeq); persisted by saveReceiptSM at internal/store/board.go:422. Rows are also deleted by compactBoardInTx (board.go:~712), outside the machine.
- Validation: Yes. Fields are unexported and Restore checks state against reason and seq (:81-128). AttachSeq is a second mutator needed because the sequence number is allocated after the transition; between the two calls the machine holds a changed state with a stale seq.
- Crash or restart: Single IMMEDIATE transaction per receipt or per batch; a batch rolls back whole. No torn state.
- Tests: Transition-level: TestReceiptSM_Matrix and TestReceiptSM_GuardsAndWireProjection (msg_sm_test.go:694, 815), plus store-level guards at internal/store/board_test.go:328.
- Overlaps: The legal-next table is written twice (LegalNextStates :141 and receiptLegalNextStrings :156) and again implicitly in the Transition switch. Raw receipt states are re-read in SQL for summaries (board.go:527-581 and the 'ack','nack','done' list in TicketThreadSummary).
- Hierarchy: Leaf under MessageSM. Uses BoardLogSM for its event seq.
- Explains findings: `mcp-skill-msg/board-overbuilt ('seen' receipts as a deletion candidate)`, `mcp-skill-msg/board-guide-recipe-refused (receipt wait recipe)`
- Should be: **keep**. Keep; it is the cleanest of the eight. Collapse the three copies of the edge table into one declared table. Pass the allocated seq into Transition (or return it as an effect) so AttachSeq disappears.

### message-board/3: CursorSM (per-agent delivery cursor)

- Governs: One agent's read position in the event log: what has been handed to it and what it has confirmed.
- Today: explicit-leaky; spans packages: yes
- States: uninitialized; clean; pending
- Transitions: Deliver(d): uninitialized->pending or clean; clean->pending when d > committed; pending extends delivered. Commit(s): any->clean when s >= delivered, pending stays pending when committed < s < delivered; s below committed is E_MSG_CURSOR_REGRESSION. DeliverAndCommit(d): any->clean. Reset(s): any->clean, may rewind. Every operation refuses seq above log.NextSeq with E_MSG_CURSOR_AHEAD. internal/domain/msg_cursor_sm.go:90-255.
- State lives in: SQLite board_cursors (agent, state, committed_seq, delivered_seq); 'uninitialized' is the absence of a row (saveCursorSM skips it, internal/store/board.go:456-459).
- Writers: Edges in internal/domain/msg_cursor_sm.go. The choice of which edge to fire lives in another package: the switch in PollBoard at internal/store/board.go:1276-1320 and the inline commit at :1079-1085. CommitCursor at :1360-1400. Two packages decide cursor behaviour.
- Validation: Edges are validated. The state column is fully redundant: clean is delivered == committed, pending is delivered > committed, uninitialized is no row. Restore (:42-71) exists mainly to reject disagreement between the column and the two numbers, so a disagreeing row makes every poll for that agent fail. The policy (peek and scoped views never advance, auto-commit, the empty-poll skip-ahead) is not in the machine at all.
- Crash or restart: This is its purpose: a crash while pending redelivers from committed_seq (EffectiveSince :83). Works within one transaction per poll.
- Tests: Transition-level: TestCursorSM_Matrix (msg_sm_test.go:886). The policy switch is tested only through store tests (internal/store/board_test.go:452) and e2e TestBoardE2E_CrashBeforeCommitRecovery.
- Overlaps: The hook watermark file is a third per-agent position (last_nudged_seq) recording 'the agent has been told about seq N', the same fact as delivered_seq, kept in a different store that is wiped on reboot. BoardLogSM.CheckCursor and CursorSM.validateSeqAgainstLog both decide 'cursor ahead' (msg_log_sm.go:118 and msg_cursor_sm.go:257). The stored state column overlaps the two sequence numbers.
- Hierarchy: Child of the board log (reads NextSeq). The plan names a SubscriberRootSM parent that does not exist in code (only in comments at msg_cursor_sm.go:13 and msg_subscription_sm.go:14).
- Explains findings: `mcp-skill-msg/board-overbuilt (recipes bypass the two-phase cursor; watermark is a second cursor)`, `mcp-skill-msg/board-guide-recipe-refused (scoped views never advance, so a repeated scoped wait returns the same receipt)`, `mcp-skill-msg/hook-scan-unbounded`
- Should be: **merge**. Make it the single per-agent position machine. Drop the stored state column and derive the state from the two numbers. Move the hook's nudged position in as a third number in the same row, so one machine owns committed <= nudged/delivered. Move the poll policy switch out of the store into one method on this machine that takes the explicit poll mode. Remove the duplicate 'ahead' check by having the cursor call the log's CheckCursor.

### message-board/4: BoardLogSM (sequence space and retention floor)

- Governs: The board's global event numbering and the oldest retained event.
- Today: explicit-leaky; spans packages: no
- States: (nextSeq, floorSeq) with 0 <= floorSeq <= nextSeq; not a finite state set
- Transitions: AllocateSeq: nextSeq+1, unconditional (internal/domain/msg_log_sm.go:68-71, no nil guard, no error). Compact(newFloor): floor moves forward only, never above nextSeq (:76-108). CheckCursor is a pure classifier into in_window, retention_gap, cursor_ahead (:115-140).
- State lives in: SQLite board_meta rows next_seq and floor_seq. The same facts are implied by the rows in board_events (max and min seq). A third counter, next_msg_num (message id allocator), lives in the same table but outside the machine and is threaded through loadBoardLogSM/saveBoardLogSM as a loose int64 (internal/store/board.go:182-236).
- Writers: internal/domain/msg_log_sm.go; loaded and saved at six call sites in internal/store/board.go (PostMessage, RecordReceipt, RecordReceiptBatch, CloseMessage, RedactMessage, compactBoardInTx).
- Validation: The invariant is checked on Restore and Compact. It is a pair of monotone counters with an invariant, not a state machine: there are no named states and no event is refused by state. Callers must remember to save after AllocateSeq; nothing ties allocation to the event append.
- Crash or restart: Counters and event rows change in the same transaction. Sequence numbers are not reused after compaction.
- Tests: TestBoardLogSM (msg_sm_test.go:239) covers Compact bounds and CheckCursor; retention via internal/store/board_test.go:620.
- Overlaps: board_events row extent (same transaction, so they cannot diverge short of manual edits). CursorSM repeats the 'ahead of next_seq' check.
- Hierarchy: Root: every other durable board machine takes sequence numbers from it. Contains the retention pass.
- Explains findings: `mcp-skill-msg/board-overbuilt`
- Should be: **derive**. Stop calling it a state machine. Keep a small 'event log' type with Append (allocates the seq and writes the event row together), Compact and CheckCursor, and fold next_msg_num into it. Either derive next/floor from board_events or keep the two meta rows as the only source and treat the table as the log body; do not model it with the state-machine helper.

### message-board/5: IdempotencyGateSM (post de-duplication key)

- Governs: One idempotency key: whether a post with this key has already created a message.
- Today: explicit-leaky; spans packages: no
- States: absent; committed
- Transitions: absent->committed (Commit); committed + same digest = replay; committed + different digest = E_MSG_IDEMPOTENCY_CONFLICT (internal/domain/msg_idempotency_sm.go:93-158). Unmodelled edge: committed->absent when compaction deletes the row (internal/store/board.go:~715), after which the key can create a second message.
- State lives in: SQLite board_idempotency row (key, digest, msg_id); absent is no row.
- Writers: internal/domain/msg_idempotency_sm.go; persisted by saveIdempotencyGateSM (board.go:252); deleted by compactBoardInTx.
- Validation: Validated, but it is a write-once latch: one edge, no event refused by state alone. Evaluate and Commit repeat the same comparison. Six nil-receiver guards for a value type that is never nil in use.
- Crash or restart: Row is inserted in the PostMessage transaction with the message; atomic.
- Tests: TestIdempotencyGateSM (msg_sm_test.go:330); store test at internal/store/board_test.go:182.
- Overlaps: None for the fact itself. The reverse edge is owned by the retention pass, not by this type.
- Hierarchy: Used only inside PostMessage, beside MessageSM creation.
- Explains findings: `mcp-skill-msg/board-overbuilt (idempotency table named as a deletion candidate)`
- Should be: **delete**. Not a machine. Replace the 173-line type with one function in the post path: look up the key, compare digests, return replay or conflict, else insert (a UNIQUE key already gives the latch). Document that a key is forgotten when its message is compacted. If the challenge pass drops idempotency, delete the table too.

### message-board/6: SubscriptionSM (saved filter preset)

- Governs: One agent's optional saved inbox filter.
- Today: explicit-leaky; spans packages: no
- States: absent; active
- Transitions: Subscribe: absent|active->active with new filters; Unsubscribe: active->absent. Both are always legal from every state (internal/domain/msg_subscription_sm.go:66-93).
- State lives in: SQLite board_subscriptions row (agent, filters_json); absent is no row (saveSubscriptionSM deletes it, internal/store/board.go:498-502).
- Writers: internal/domain/msg_subscription_sm.go; internal/store/board.go Subscribe :1406 and Unsubscribe :1444.
- Validation: Nothing to validate: no transition is ever refused. It is an optional value with a setter and a clearer, named as a machine. Most of the file is the filter-matching predicates, which are pure functions.
- Crash or restart: Single-row upsert or delete in one transaction.
- Tests: TestSubscriptionSM (msg_sm_test.go:1014), mostly testing filter matching.
- Overlaps: Ad-hoc poll filters (PollInput.Filters) replace it per call; the choice is made in PollBoard at board.go:1098-1112.
- Hierarchy: Read by PollBoard. Comments place it under a SubscriberRootSM that does not exist.
- Explains findings: `mcp-skill-msg/board-overbuilt`, `mcp-skill-msg/board-addressing (subscriptions are the only delivery that does not need a name)`
- Should be: **delete**. Renamed enum. Replace with a plain optional SubscriptionFilters record (get, put, delete) and keep MatchMessageWithFilters and MatchReceiptWithFilters as functions. Removes the type, its New/Restore pair and the state constants.

### message-board/7: WaitExchangeSM (daemon long-poll exchange)

- Governs: One blocking msg-wait or waiting msg-poll request inside the daemon.
- Today: explicit-leaky; spans packages: no
- States: admitting; initial_scan; waiting; scan_loop; terminal_drain; replying; closed
- Transitions: admitting->initial_scan (slot got) or ->replying (E_DAEMON_BUSY); initial_scan|scan_loop->replying (payload, scan error or scan timeout) or ->waiting (empty); waiting->scan_loop (notified), ->replying (timeout), ->terminal_drain (daemon stopping); terminal_drain->replying; any active->closed (peer EOF); replying->closed. internal/daemon/msg_wait_sm.go:122-325.
- State lives in: In-memory struct per request (state, slotHeld, hasResponse, response, eof, scans, lastResult). The real state is the position of the goroutine in runBoardWait (:345-535) plus the Server.msgWaitSlots channel and the notifier channel.
- Writers: internal/daemon/msg_wait_sm.go only. State type and its constants are exported, the fields are not.
- Validation: Edges are validated, but the machine does not drive anything: runBoardWait decides each step from its own control flow and then reports it to the machine, so every refusal branch is unreachable code returning boardStoreErrorResponse (about ten sites). Shadow fields can disagree with reality: slotHeld mirrors the semaphore that the deferred receive at :372 releases regardless; hasResponse is the same fact as state in {replying, closed}; eof repeats response.Data.EOF. Most transition methods mainly build the response.
- Crash or restart: Ephemeral. Daemon stop goes through terminal_drain with a 250 ms budget and replies eof:true; a daemon kill drops the socket and the client machine reconnects. The inline commit is cleared after the first scan (scanInput.CommitSeq = nil, :447) so re-scans do not replay it.
- Tests: Transition-level including illegal edges: TestWaitExchangeSMTransitions (internal/daemon/board_test.go:846, illegal cases :1066-1110), plus behaviour tests for lost wakeup, timeout, drain, peer disconnect and slot exhaustion (:1149-1552).
- Overlaps: The goroutine's control flow (same fact twice in one file). The slot semaphore (slotHeld). WaitClientSM: the 'has payload' rule is written three times (hasWaitPayload :333, client :225 and the empty-OK check near the end of runMsgWaitLoop), result normalisation twice, the wire type twice (MsgWaitResponse and msgWaitWireResult), and 'inline commit already applied' is tracked on both sides.
- Hierarchy: Server side of the wait protocol; peer of WaitClientSM across the socket. Uses the board notifier, the wait-slot semaphore and the daemon stopping signal; calls PollBoard.
- Explains findings: `mcp-skill-msg/board-overbuilt (559 lines for one blocking wait)`, `mcp-skill-msg/mcp-poll-blocks-server`, `daemon-lifecycle/shutdown-neither-cancels-nor-waits (board waits are one of the few handlers that do observe stopping)`
- Should be: **make-explicit**. Either make the machine the driver or delete it. Preferred: turn it into a pure step function in the same shape as the client machine (event in, next action out: scan, wait, drain, reply), with a small loop that only performs the returned action, and drop slotHeld, hasResponse and eof. If the challenge pass shrinks the board, the alternative is a plain loop of roughly 80 lines with the capture-before-scan rule kept. Share one payload predicate and one wire type with the client through a small package both import.

### message-board/8: WaitClientSM (CLI wait reconnect loop)

- Governs: One `aira msg wait` invocation: exchange with the daemon, back off and reconnect, finish with an exit code.
- Today: explicit-leaky; spans packages: no
- States: init; exchanging; backoff; done
- Transitions: init->exchanging (start) or ->done (budget already spent); exchanging->done (events, timeout, fatal); exchanging->backoff (daemon EOF with no payload, transient error); backoff->exchanging (elapsed) or ->done (budget spent); any non-terminal->done exit 130 (signal). cmd/aira/msg_wait_client_sm.go:190-298.
- State lives in: In-memory struct (state, deadline, backoff, attempts, seenDaemon, lastError). State type is unexported.
- Writers: cmd/aira/msg_wait_client_sm.go only (Transition, finishDone, advanceBackoff). The 250-line driver runMsgWaitLoop in the same file classifies outcomes into events.
- Validation: Yes, and this is the one machine that really drives: Transition returns the next action. Leak: the driver discards the error at about 20 call sites (`action, _ = sm.Transition(...)`), and the zero action value is waitActionExchange with no budget, so any refused transition would start an unbounded exchange instead of stopping. Not reachable today because every event the driver sends is legal in the state it is sent from. The classification into transient versus fatal, including the rule that a mutating wait (auto-commit or inline commit) must not be retried, lives in the driver, not the machine.
- Crash or restart: Ephemeral. On daemon restart it gets eof or a transport error and reconnects within the deadline. An unknown outcome on a mutating wait is reported as U_DAEMON_OUTCOME_UNKNOWN and not retried.
- Tests: Transition-level: TestWaitClientSMTransitions (cmd/aira/msg_test.go:51), illegal edges at :75 and :93; driver tests at :160; e2e TestBoardE2E_DaemonRestartDuringWait (cmd/aira/msg_e2e_test.go:341). Not every illegal cell is enumerated.
- Overlaps: WaitExchangeSM: duplicated payload predicate, normalisation and wire type; both hold the deadline (the client adds a 2 s grace); both clear the inline commit after it has been applied.
- Hierarchy: Client side of the wait protocol. The MCP poll path has no client machine and relies on the daemon's bounded wait_ms.
- Explains findings: `mcp-skill-msg/board-overbuilt (601 lines)`, `mcp-skill-msg/mcp-poll-blocks-server`
- Should be: **keep**. Keep as the reference shape for a driving machine (pure step returning an action). Make the zero action value a stop, not an exchange, and handle the transition error at one place in the loop. Move the outcome classification (transient, fatal, mutating wait) into one function that produces the event.

### message-board/9: Poll mode (implicit)

- Governs: What a poll or wait is allowed to do to the cursor: read only, deliver, deliver and commit, or scoped view.
- Today: implicit; spans packages: yes
- States: peek; scoped view (ad-hoc filters, receipts-for or explicit since); deliver (two-phase); auto-commit; each optionally with an inline commit of an earlier batch
- Transitions: None over time; it is a mode chosen per request from six optional fields of PollInput (Peek, AutoCommit, Filters, ReceiptsFor, Since, CommitSeq).
- State lives in: Combination of booleans and nil pointers on domain.PollInput, re-derived at each use.
- Writers: Derived in three packages: legality in PollInput.Validate (internal/domain/msg_types.go:763-797); scopedView and the cursor policy in PollBoard (internal/store/board.go:1062, 1276-1320) and the read-versus-write transaction choice at :1346; 'mutating wait' in the client (pollIn.AutoCommit || pollIn.CommitSeq != nil, two sites in cmd/aira/msg_wait_client_sm.go); boardVerbNeedsPeerCancel (internal/daemon/board.go:32-42) reads wait_ms for a related mode.
- Validation: Illegal combinations are refused in Validate, but each consumer recomputes the mode with its own expression, so they can drift. Scoped views silently never advance the cursor.
- Crash or restart: Not applicable (per request).
- Tests: Only incidental, through store poll-mode tests (internal/store/board_test.go:452) and CLI tests.
- Overlaps: CursorSM: the mode decides which cursor edge fires, in a different package from the cursor.
- Hierarchy: Input to CursorSM and to both wait machines.
- Explains findings: `mcp-skill-msg/board-guide-recipe-refused`, `mcp-skill-msg/board-overbuilt`
- Should be: **make-explicit**. Add one PollMode value computed once by a domain function from PollInput (also returning whether it mutates). Validate, PollBoard, the client retry rule and the transaction choice all read that value. The cursor policy becomes a CursorSM method keyed by PollMode.

### message-board/10: Hook nudge watermark and turn guard (implicit)

- Governs: Per agent: which board events the Stop hook has already announced, and whether this hook run may announce anything.
- Today: implicit; spans packages: no
- States: skipped (continuation turn: stop_hook_active, or agy guard); daemon absent (socket missing); locked by another hook run; nothing above watermark; nudged up to seq N; watermark stale (above board head) -> reset to 0
- Transitions: Each hook run: guard -> stat socket -> resolve identity -> take flock -> read watermark -> peek poll (up to 5 follow-up pages) -> write watermark -> print nudge. Watermark only moves forward except the reset when it is above next_seq or the poll returns E_MSG_CURSOR_AHEAD. cmd/aira/msg_hook_check.go:106-385.
- State lives in: File <XDG_RUNTIME_DIR>/aira/board-hook-watermarks/<sha256(agent)>.json with last_nudged_seq, plus a .lock file (flock); stdin fields stop_hook_active / continuationActive / terminationReason from the harness.
- Writers: cmd/aira/msg_hook_check.go only: writeHookWatermarkAtomic is called from five places (resetWatermark :~292, follow-up error :~334, no-new-events :~361, before nudge :~373).
- Validation: No machine: one 280-line function with five inline write sites. Representable bad states: watermark above the daemon's delivered or committed position, watermark for a different board after a DB reset (handled by a heuristic), watermark lost on reboot because it sits in the runtime dir (every uncommitted item is announced again).
- Crash or restart: The watermark is written before the nudge is printed, so a crash or a failed print loses that announcement for good (at most once). With stop_hook_active the hook returns before polling, so an event arriving during a nudged continuation is not checked at the next stop. Every failure exits 0 silently.
- Tests: Behaviour tests only: TestMsgHookCheckAllHarnessesAndGuards (cmd/aira/msg_test.go:447), TestBoardE2E_HookCheckAgainstRealDaemon (msg_e2e_test.go:580). The skip on stop_hook_active is pinned by tests.
- Overlaps: CursorSM: last_nudged_seq, delivered_seq and committed_seq are three records of how far one agent has got, in two stores with different lifetimes. The stop_hook_active guard and the watermark both exist to prevent a nudge loop.
- Hierarchy: Client of the daemon poll (peek). Depends on identity resolution and on the hook being installed.
- Explains findings: `mcp-skill-msg/hook-lost-wakeup`, `mcp-skill-msg/board-overbuilt (second cursor in a watermark file)`, `mcp-skill-msg/hook-scan-unbounded`, `mcp-skill-msg/board-hook-injection`, `security/board-hook-injects-peer-text`
- Should be: **merge**. Merge into CursorSM: add nudged_seq to board_cursors with one validated edge Nudge(seq) and one daemon verb that returns the items above nudged_seq and advances it in the same transaction. This deletes the watermark file, the flock, the stale-watermark heuristics, the follow-up paging and the five write sites. Then drop the stop_hook_active guard for claude and codex, since the single position already gives at most one nudge per event.

### message-board/11: Board hook installation (implicit)

- Governs: Per harness (claude, agy, codex, opencode): whether the post-turn board hook is installed and still as aira wrote it.
- Today: implicit; spans packages: no
- States: absent; ok; modified (reported by status); installed but untracked (files written, manifest not); tracked but files gone; preserved after removal (user-edited plugin kept, record retained)
- Transitions: install: preflight all targets -> write each harness config -> save manifest last (internal/install/board_hooks.go:165-227). remove: per-harness cleanup -> rewrite or delete manifest (:290-345). status: recomputed from manifest plus file contents (:348-411).
- State lives in: Manifest board-hooks.json under the XDG config home (Installed flag, command, sha256, file hashes per harness) and the harness files themselves: the Stop-hook entry inside Claude settings.json and Codex hooks.json, and plugin files for agy and opencode.
- Writers: internal/install/board_hooks.go, board_hooks_json.go and board_hooks_plugins.go: one package, three files. The harness files are also edited by the user and by the harness.
- Validation: No state type. The status string ('ok', 'modified', 'absent') is computed in four status functions and never stored; the Installed boolean in the manifest can disagree with the files. Removal falls back to pattern-matching managed commands when the manifest is missing or unreadable.
- Crash or restart: Harness files are written before the manifest, so a crash in between leaves a live hook that the manifest does not record; status then depends on the per-harness detector. An unreadable manifest blocks install and reports all four harnesses as modified.
- Tests: internal/install/board_hooks_test.go (1,123 lines), scenario style; no transition table.
- Overlaps: 'Hook is installed' is recorded in the manifest and in each harness config. The hook-check command at run time has no view of either and fails open.
- Hierarchy: Part of the install area's machines; parent of nothing in the board. The hook nudge machine only runs if this one is in 'ok'.
- Explains findings: `simplify-challenge/messageboard-scope (hook installers the plan ruled out)`, `install-release/install-size-and-minimum`, `install-release/no-uninstall`, `capability-product/messageboard-unproven (hooks run every turn in four harnesses)`
- Should be: **derive**. Make the harness files the only source of truth: give every managed entry a recognisable marker and derive absent/ok/modified by reading the files, with one function per harness. Keep the manifest only as a hash record for 'modified' detection, or delete it. Cut agy and opencode installers until those harnesses are used. Belongs to the install area's plan, with the same pattern as its other managed-file states.

### message-board/12: Board notifier and wait slots (implicit)

- Governs: Daemon-wide: the current wake-up generation for board waiters, and how many long-polls are in flight.
- Today: implicit; spans packages: no
- States: notifier: current channel open / closed-and-replaced (generation); slots: 0..64 held
- Transitions: Notify closes the current channel and installs a new one (internal/daemon/board_notify.go:35-41). A slot is taken by a non-blocking send and released by a deferred receive (internal/daemon/msg_wait_sm.go:354-372).
- State lives in: Server.boardNotifier (mutex and channel) and Server.msgWaitSlots (buffered channel), internal/daemon/server.go:122-123, 336.
- Writers: Notify is called from nine handler sites in internal/daemon/board.go (post, receipt, receipt batch, commit with reset, subscribe, unsubscribe, close, redact), each deciding from the result's Idempotent flag whether a wake is due. The store, which knows whether an event was appended, does not signal.
- Validation: The notifier is small and correct under the capture-before-scan rule. The rule 'which mutations wake waiters' is spread over nine call sites; a new mutating verb that forgets Notify leaves waiters asleep until their timeout. Subscribe and unsubscribe notify unconditionally, a commit only on reset, lazy expiry never.
- Crash or restart: In-memory; gone on restart, and waiters reconnect and rescan. Nothing durable.
- Tests: TestBoardNotifierBasicAndConcurrent, TestBoardLostWakeupDeterministicWindow, TestBoardLostWakeupRaceStress, TestBoardWaitSlotExhaustionReturnsBusy (internal/daemon/board_test.go:800, 1149, 1196, 1552).
- Overlaps: WaitExchangeSM.slotHeld shadows the semaphore. 'An event was appended' is known to the store (seq allocated) and re-inferred by the handler from Idempotent.
- Hierarchy: Used by WaitExchangeSM.
- Explains findings: `mcp-skill-msg/board-overbuilt (verifier: keep the notifier and capture-before-scan)`
- Should be: **keep**. Keep the 41-line notifier as a primitive, not a machine. Move the wake decision to one place: the store's write path returns 'events appended' (or the next_seq before and after), and one wrapper in the daemon notifies when it grew. That removes the nine call sites and the Idempotent inference.

### message-board/13: Board identity resolution (implicit mode from environment)

- Governs: Which name a caller acts as on the board.
- Today: implicit; spans packages: yes
- States: explicit --as / MCP agent; AIRA_AGENT; AIRA_CONFINE_OWNER; attested harness session id (cc-, agy-, codex-, oc-); worktree id (CLI only); unresolved (E_MSG_AGENT_REQUIRED)
- Transitions: None; a precedence chain evaluated per call (internal/core/msg.go:118-172).
- State lives in: Process environment, hook stdin (session_id and friends), git worktree discovery. Nothing is stored; the daemon accepts whatever name the request carries.
- Writers: No writer. Resolved in internal/core/msg.go and called from cmd/aira/msg.go:171, cmd/aira/mcp_msg.go:226 and twice in cmd/aira/msg_hook_check.go (:~212 and :~228, the second after a lazy worktree lookup). A separate chain with different order and an extra @cwd step resolves the confine owner at cmd/aira/main.go:2441.
- Validation: Shape check only. The same session can resolve to different names on different faces (hook with stdin id, MCP without worktree step, CLI with it), and sub-agents share the parent's environment and therefore its cursor. No record of which names have ever polled.
- Crash or restart: Not applicable.
- Tests: TestMCPMsgToolOperationsAndIdentityEnforcement (cmd/aira/msg_test.go:734) and hook-check tests; no table over the full chain across faces.
- Overlaps: The confine owner chain (resolveConfineOwner / resolveOwnerIn) answers the same question 'who is this session' with different rules.
- Hierarchy: Input to every board machine keyed by agent (cursor, subscription, receipt actor, message sender).
- Explains findings: `mcp-skill-msg/board-addressing`, `mcp-skill-msg/board-hook-injection`, `coordination-worktree/mcp-default-scope-main-checkout`, `domain/identity-is-a-path-hash`
- Should be: **merge**. Not a state machine, but it must be one function. Merge the board chain and the confine owner chain into a single session-identity resolver that returns the name and its source (explicit, env, attested, inferred), used by every face. If recipient discovery is wanted, record last_seen on the cursor row instead of adding a presence machine.

### message-board/14: Row retention and compaction (implicit)

- Governs: Whether a message and its dependent rows (events, receipts, idempotency key) still exist.
- Today: implicit; spans packages: no
- States: retained; events compacted, message kept (still has a later event); fully compacted (message, receipts and key deleted)
- Transitions: On each successful non-replay PostMessage, one bounded pass deletes events at or below a new floor (older than MinAge and beyond MinEvents, at most 200 rows) and then deletes messages with no remaining event, with their receipts and idempotency rows. internal/store/board.go:627-727, called at :826.
- State lives in: Presence of rows in board_events, board_messages, board_receipts, board_idempotency, plus board_meta.floor_seq. Policy from env AIRA_BOARD_RETENTION_EVENTS, AIRA_BOARD_RETENTION_DAYS, AIRA_BOARD_COMPACT_BATCH read on every call (board.go:30-54).
- Writers: internal/store/board.go compactBoardInTx only. It ends the life of MessageSM, ReceiptSM and IdempotencyGateSM instances by deleting rows, without going through those machines.
- Validation: The floor move is validated by BoardLogSM.Compact. The deletions are not modelled anywhere: an open, unexpired, unreceipted message older than the window is deleted like any other; an idempotency key becomes reusable; a cursor below the floor sees an honest gap flag. Compaction runs only when someone posts, so a quiet board never compacts.
- Crash or restart: Inside the post transaction; all or nothing.
- Tests: TestBoardRetentionCompactionAndGapHonesty (internal/store/board_test.go:620), e2e TestBoardE2E_RetentionGapHonesty (msg_e2e_test.go:455). No test of the idempotency-key reuse edge was found by grep of the test names.
- Overlaps: It is the hidden terminal edge of three explicit machines. floor_seq and min(board_events.seq) record the same boundary.
- Hierarchy: Child operation of the event log; ends the life of message, receipt and idempotency rows.
- Explains findings: `mcp-skill-msg/board-overbuilt`, `security/board-redact-not-physical (deletion and redaction are both logical row operations with no WAL truncate)`
- Should be: **make-explicit**. Make it an operation of the event log type (Compact returns the set of message ids whose last event was removed) and state the terminal edge in the message machine's table: any state -> deleted by retention. Decide in the plan whether open messages may be compacted. Read the retention config once at daemon start.

Left out by the reader: Read-only study; nothing was built or run. Not examined in detail: internal/install/board_hooks_json.go and board_hooks_plugins.go (only the orchestration in board_hooks.go was read, so the per-harness status detectors are described from their call sites); cmd/aira/mcp_msg.go beyond its function list (treated as a stateless pass-through that validates wait_ms and resolves identity); cmd/aira/msg.go subcommand bodies; the e2e and store test bodies (test coverage is judged from test names and spot reads, so 'not every illegal cell is enumerated' for the client machine and 'no test for idempotency-key reuse after compaction' are from names and greps, not a full read). Lines 1130-1240 of internal/store/board.go (the PollBoard row loop) were not read. Line numbers marked with ~ are approximate to within a few lines. Machines deliberately not reported separately: the `aira show` ticket badge (a read projection, TicketThreadSummary), the daemon stopping lifecycle (belongs to the daemon area; the board only observes s.stopping), and the board_events row set (covered under the event log). The claim that Transition(Expire) has no production caller rests on one grep for MessageEventExpire.

## aitest

Intended stack for this area, as the reader saw it: Intended nesting for this area (one owner per fact; parents call children through their API only):

1. Confine job (Go, owned by the confine reader): the `aira confine --delegate-ram` supervisor with its own lease and scope. It decides the launch mode once and hands the child ONE structured coordinate.

2. SuiteRun (Python, one file): phases COLLECTED -> BOOTSTRAPPED -> RUNNING -> STOPPING(reason) -> DRAINING -> REPORTED, plus the admission-mode enum {ENFORCED, LEDGER_ONLY, UNCONFINED_FALLBACK, TERMINAL} as a sub-state with one degrade() edge. Stop reasons (complete, fail-fast, maxfail, admission-terminal, stall) are edges here; M13 merges in. Terminal verdict is three-valued and maps to distinct exit codes.
   2a. BrokerSession (Python client class + Go broker, one file each): NEW / STARTING / READY / FAILED / CLOSED. Carries requests and lease events. No silent restart, no relay fallback (M11 deleted).
       - AdmissionRequest (per probe/claim): SENT / GRANTED / DENIED / CANCELLING / ABANDONED, with one generated outcome enum shared by Go and Python.
   2b. Worker (Python, one file): ACQUIRING / PLACING / IDLE / RUNNING / STALLED / STOPPING / RETIRING / KILLED / FINALIZED. Owns its pipes, pidfd, its Assignment and exactly one lease handle. The worker child loop (worker.py) is its protocol peer, sharing one wire module.
       - Lease (Go, one small package, e.g. internal/lease, built from today's leaseKeeper): HELD / RECONNECTING / REDECLARING / LOST / CLOSED with a change callback surfaced to Python through the broker. The daemon ledger row is the single source of truth for 'capacity is reserved'; everything else is a handle.
       - Worker scope (cgroup): derived, not a separate machine. Created and removed by the daemon as part of the lease lifetime; Python only enters it and reads counters. Final peak and OOM flag return on the release acknowledgement.
   2c. TestRecord (Python, one file): COLLECTED / QUEUED / ASSIGNED / PASSED / FAILED / SKIPPED / ERROR / UNEVALUATED(reason), with attempts and reservation as fields. Queue, results, attempts, reasons and replayed-set become views. Chunks (M6) become Assignments: ordered lists of TestRecords owned by a Worker while assigned, by the queue otherwise.

3. Extraction cache (Go, one file): standalone file-marker machine with added prune and repair edges, or deleted if aitest is split out.

Cross-language rule: each machine with halves in Go and Python has exactly one wire definition (tokens, enums, version) generated from one table into both languages and checked at session hello; today that is a regex pin test over Python source (internal/pylib/worker_admit_channel_test.go) covering states, classes, containments, grades and one reason.

Facts and their single owner: reserved capacity -> daemon ledger; worker process alive -> kernel (pidfd), mirrored only by Worker; test outcome -> TestRecord (pytest reports and junit are renderings of it, with unevaluated first-class through to internal/store); admission mode -> SuiteRun; plugin version -> session hello.

### aitest/1: M1 Suite run lifecycle (aitest Supervisor.run)

- Governs: One `pytest --aitest-workers` session: collect, bootstrap admission, start pool, dispatch loop, abort or drain, report, exit status.
- Today: implicit; spans packages: no
- States: constructed; collected (queue + chunks cut); bootstrapped (admission mode chosen); pool-starting; running (select loop); aborting (fail-fast); draining-retiring; reporting (confine-report, measurement, synthesized reports); finished (results returned, exit status set)
- Transitions: constructed->collected: Supervisor.collect (supervisor.py:202-250). collected->bootstrapped: run() calls bootstrap() (917, 177-185). ->pool-starting: _try_grow_batch / _bootstrap_from_empty_pool / fallback spawns (921-929). ->running: `while self.workers or self._retiring` (930). running->aborting: failfast_triggered set (932-934, 959-961). running->draining: loop exit, finally _drain_retiring (964-967). ->reporting: 968-972. ->finished: __init__.py:100-114 computes counts, sets session.testsfailed; pytest_sessionfinish overrides exit to 42 only for fail-fast (117-119). No state variable: position in run() plus `_in_run_loop` bool (919, 966) which changes how _retire_worker behaves (540).
- State lives in: Python call-stack position in Supervisor.run; `_in_run_loop`, `failfast_triggered`, `_queue_empty_wall_us`, `_run_start_wall_us/_run_end_wall_us`; pytest stash keys _UNEVALUATED_COUNT_KEY/_FAILFAST_TRIGGERED_KEY (__init__.py:7,110-113); session.testsfailed / session.exitstatus.
- Writers: internal/pylib/aitest/supervisor.py:910-973 and internal/pylib/aitest/__init__.py:90-119 (2 files, one Python package). Exit status is then re-read by the Go confine supervisor (separate machine).
- Validation: No. Nothing stops collect() after run(), or run() twice (workers/_retiring/results carry over). `-x/--maxfail` have no edge at all (finding maxfail-ignored). No 'hung' state: the loop has no per-dispatch deadline (finding no-hang-detection). The terminal outcome has three representable results but only two exit codes: real failures and unevaluated-only both exit 1 (finding unevaluated-reported-as-failure).
- Crash or restart: Supervisor killed (confine kill, deadline, OOM of the parent scope): no finally runs; results in memory are lost except what pytest already printed; junit is not written. Broker sees stdin EOF and closes all leases (worker_admit_broker_linux.go:129-132), daemon then cgroup.kills each worker scope (daemon/worker_admit.go:575-596). No resumable state by design.
- Tests: Scenario tests in internal/pylib/aitest/test_supervisor.py (258 test functions, e.g. test_persistent_denial_at_last_worker_retirement_never_ends_run_early) and Go e2e internal/pylib/pytest_aitest_*_e2e_test.go. No transition-level tests; the phases are not nameable. The whole Python tier skips unless pytest is on PATH (finding python-tier-not-gated).
- Overlaps: Suite outcome is recorded four times: supervisor.results, pytest's own report stats from replayed reports, session.testsfailed/exitstatus, and the confine job's exit code/terminated-by. __init__.py:126-132 has a branch for the case where pytest's failed count and aitest's unevaluated count disagree.
- Hierarchy: Child of the confine job (the `aira confine --delegate-ram` supervisor in Go). Parent of M2 (admission mode), M3 worker records, M5 tests, M6 chunks, M10 broker session, M13 fail-fast latch.
- Explains findings: `runner-aitest/no-hang-detection`, `runner-aitest/maxfail-ignored`, `runner-aitest/unevaluated-reported-as-failure`, `runner-aitest/synchronous-admission-stalls-dispatch`, `runner-aitest/python-tier-not-gated`
- Should be: **make-explicit**. One SuiteRun class in one file (split out of the 973-line Supervisor) with an enum phase and a single `_enter(phase)`; stop conditions become edges with a named reason: complete, fail-fast, maxfail/shouldstop, admission-terminal, stall. The terminal state carries a three-valued verdict (pass / fail / unevaluated-only) that maps to distinct exit codes (0 / 1 / 42 fail-fast / new code for unevaluated-only). Admission calls leave the loop body (claim response becomes one more selector fd) so 'running' has no hidden blocking sub-state.

### aitest/2: M2 Suite admission mode (containment grade)

- Governs: Which backend admits and contains workers for this suite: enforced cgroup sub-scopes, ledger-only (ci-shim), or unconfined bare-fork fallback.
- Today: implicit; spans packages: yes
- States: sub-scope (enforced); ledger-only (advisory, ci-shim); fallback-unconfined (daemon_available False); admission-terminal (queue failed, _admission_terminal_warned); (plus plain launch: no aitest coordinates at all)
- Transitions: Launcher decides and encodes in env strings: real path confine_linux.go:1594-1609 (AitestAdmissionSubScope, parentCapFinite -> fallback pool 1), shim path confine_shim_linux.go:403-412 (ledger-only, sentinel outer scope 'ci-shim'); gate AitestBackendCanFunction confine.go:231-239; env written by pylib/env.go:78-112. Supervisor re-derives in bootstrap() supervisor.py:177-185: missing/unknown value -> _disable_daemon. Later one-way edges: any->fallback via _disable_daemon (187-191) from admission-unusable with an empty pool (641), placement failure (643, 688); any->admission-terminal via _fail_queue_terminal (193-200) from WorkerAdmitTerminal (668, 686, 711). Each grant is re-checked against the mode (admit.py:92-99).
- State lives in: Go: ConfineRequest.DelegateRAM bool, install-mode record (confine_mode.go), env vars AIRA_AITEST_ADMISSION / AIRA_AITEST_OUTER_SCOPE / AIRA_AITEST_MAX_WORKERS_FALLBACK / AIRA_AITEST_WORKER_ADMIT_BROKER / AIRA_AITEST_LIB. Python: Supervisor.daemon_available, admission_mode, outer_scope, _fallback_warned, _admission_terminal_warned, max_workers_fallback (supervisor.py:52-54).
- Writers: internal/runner/confine_linux.go:1566-1622, internal/runner/confine_shim_linux.go:403-419, internal/pylib/env.go:78-131 (Go, 2 packages) and internal/pylib/aitest/supervisor.py:177-200 (Python). Four files, three packages, two languages.
- Validation: Partly: the grade vocabulary is pinned Go<->Python by internal/pylib/worker_admit_channel_test.go, and a grant of the wrong grade is refused. But daemon_available is a bare bool any method flips; there is no edge back. Representable illegal combinations: daemon_available False while self.workers still holds scoped workers with live leases (mixed confined/unconfined pool, 723-724); admission_mode sub-scope with outer_scope == 'ci-shim'; consumer conftest activates on the PRESENCE of AIRA_AITEST_LIB alone, a second gate on the same fact (confine.go:209-213).
- Crash or restart: Mode is recomputed per launch from env; nothing persisted. A daemon restart with a protocol bump mid-suite is classified admission-unusable (worker_admit_client_linux.go:433-439); with an empty pool that takes the fallback edge and the rest of the suite runs unconfined, capped at 1 worker when the parent cap is finite.
- Tests: test_supervisor.py: test_bootstrap_*, test_daemon_down_fallback_*, test_persistent_denial_never_disables_daemon_or_falls_back, test_ci_shim_*; Go: internal/pylib/env_test.go, worker_admit_channel_test.go. Scenario-level only.
- Overlaps: The same fact (real vs shim) is held by the install-mode record, the daemon's own resolved mode, the launcher env, and each grant's containment field; the code comments at confine_mode.go:20-23 name the divergence risk. Overlaps M10: the broker's `_disabled` latch is a second, independent 'admission path degraded' flag.
- Hierarchy: Child of M1. Parent constraint on M7/M8 (every request and grant is checked against it). Derived from the confine job's mode (owned by the install/confine reader).
- Explains findings: `daemon-lifecycle/global-proto-exact-match-kills-queued-and-suites`, `runner-aitest/legacy-admit-relay`, `runner-aitest/dead-code-cluster`
- Should be: **make-explicit**. One enum on SuiteRun {ENFORCED, LEDGER_ONLY, UNCONFINED_FALLBACK, TERMINAL} with a single degrade() method that records the reason and refuses to run while confined workers are still live unless stated. The launcher passes ONE structured coordinate (a single env var holding JSON: mode, outer scope, parent scope id, fallback cap, broker command, protocol version) instead of eight independent env strings whose combinations are unchecked. Delete the broker flag (always 1) and fold the relay fallback out (see M11).

### aitest/3: M3 Worker record (supervisor's view of one worker)

- Governs: One forked pytest worker from admission to reaping: owns its pipes, pidfd, lease handle and current assignment.
- Today: implicit; spans packages: no
- States: acquiring (admission request out); forked-awaiting-placement-ack; idle (in_flight None); running (in_flight = nodeid, chunk_pos n); stop-sent; retiring (in _retiring, killed False); retiring-killed (killed True, second deadline); finalized (lease released, scope rmdir attempted); scope-unremoved (path parked in _unremoved_scopes)
- Transitions: acquiring->forked: spawn_worker (supervisor.py:445-448), _fork_worker_process (410-443). ->idle: placement ack '__placed__' read (450-461), entry added to self.workers (442). Ack timeout -> kill + WorkerAdmitDenied (458-460); early exit -> WorkerPlacementFailed (461). idle->running: _dispatch_to_idle_workers writes the line and sets in_flight (505-515). running->running: chunk member promoted on a result line (766-771). running->idle: 773-774. idle->stop-sent: _stop_and_retire (472-477) for oversized, unfit or surplus workers (491-503, 521-527). any->retiring: _retire_worker pops self.workers, parks in _retiring if not yet exited (535-550). retiring->retiring-killed: deadline, SIGKILL via pidfd (562-567). ->finalized: _finalize_retired_worker (529-533). Crash edges: pidfd readable or pipe EOF or protocol violation -> _handle_worker_exit (859-887); recycle suffix -> retire + replace (781-793); fail-fast -> SIGKILL all (848-857).
- State lives in: An untyped dict per pid in Supervisor.workers with ~20 keys (in_flight, rest, chunk_id, chunk_pos, pending_events, result_eof, read_buffer, read_timeout, pidfd, admit_process, grant, reservation, cpu, dispatch_write, result_fd, _scope_stats, timing keys); membership of Supervisor.workers vs Supervisor._retiring vs neither; `killed` bool and `deadline` in the retiring entry; _unremoved_scopes set; kernel: the process, its pidfd, two pipes.
- Writers: internal/pylib/aitest/supervisor.py only, but from at least 12 methods (lines 432-442, 472-477, 507-518, 535-567, 739-794, 848-887); telemetry.py:74-113 reads and pops keys. One file, one package.
- Validation: No. Any method writes any key. The state is the combination of dict membership and key nil-ness; `st.get('in_flight', _UNKNOWN) is None` (522, 648) exists because a partially built dict is representable. Illegal but representable: in_flight set with result_eof True; entry in both workers and _retiring is prevented only by call order; a pid reused by a replacement while a stale reference is held (guarded ad hoc by `self.workers.get(pid) is st`, 527, 902-906). Double handling of one exit is avoided by the same identity checks.
- Crash or restart: Supervisor crash: children are orphaned in their scopes until the broker's stdin EOF closes the leases and the daemon cgroup.kills the scopes. Worker crash mid-transition: handled as _handle_worker_exit; a failure between fork and ack goes through _cleanup_failed_fork (401-408).
- Tests: Many targeted scenario tests in test_supervisor.py (test_a_pidfd_exit_is_not_handled_twice_when_the_drain_already_retired_it, test_a_stale_map_entry_never_touches_a_replacement_worker_on_the_same_pid, test_retire_worker_does_not_block_forever_on_a_wedged_child, test_placement_ack_timeout_kills_the_child_and_reports_a_denial). They build state dicts by hand, which shows the state is not encapsulated. No transition table.
- Overlaps: 'Worker is alive' is recorded by this dict, the kernel process/pidfd, the cgroup scope's populated flag, the lease (M8) and the worker's own loop (M4). 'Worker is running test X' is recorded here (in_flight, rest, chunk_pos) and inside the worker process (its loop index); they are compared on each result line and a mismatch is treated as a crash (752-753).
- Hierarchy: Child of M1. Parent of exactly one lease handle (M8) and one scope (M9). Peer half of M4 across the pipe.
- Explains findings: `runner-aitest/no-hang-detection`, `runner-aitest/dead-code-cluster`, `runner-aitest/env-parsing-triplicated`
- Should be: **make-explicit**. A Worker class in its own file (worker_record.py) with a state enum, private fields, and transition methods (placed, assign, result, promote, stop, exited, kill_deadline, finalize) that own the pipes, pidfd and the lease handle; the supervisor holds one collection keyed by pid and asks `worker.state`. Add the missing edge running->stalled (dispatch time recorded at assign, deadline in the selector wait). Retiring becomes a state of the same object rather than a second dict.

### aitest/4: M4 Worker child loop (worker.py, the other half of M3)

- Governs: The forked child: place itself in its cgroup, confirm, wait for dispatch, run items, report, decide recycling, exit.
- Today: implicit; spans packages: no
- States: forked; placed (pid written to cgroup.procs); ack-sent; waiting-for-dispatch; running item i of n; reporting; recycle-exit; stopped ('__stop__' or pipe EOF); crashed (exit 70)
- Transitions: forked->placed: fork_worker / place_self (worker.py:133-143); failure -> exit 70. ->ack-sent: child writes '__placed__' (supervisor.py:425-427). ->waiting: `for line in pipe_in` (worker.py:171). ->running: single nodeid or \x01-prefixed JSON chunk (176-182). running->reporting: _send_result after run_one returns (201, 204-216); events and the result line are sent together only at the end. Recycle decided by the child from elapsed time, test count and memory.current/memory.max (72-79, 184, 191) and announced with the ' __recycle_next__' suffix; then return. stop: literal '__stop__' (174). Any exception -> _exit_child(70) (supervisor.py:429).
- State lives in: Code position in run_worker_loop plus locals (completed, started_at, ran_annotated, free_since); kernel: cgroup membership, the two pipes. Module global _fault_after_events is a test fault-injection hook in production code (worker.py:10, 207-211).
- Writers: internal/pylib/aitest/worker.py:133-216 and the child branch of supervisor.py:419-430. Wire tokens are defined in three files: worker.py:8-9 (recycle suffix, dispatch-wait token, \x01 prefix), protocol.py:6 (_STOP_LINE) with the literal repeated at worker.py:174, supervisor.py:45 (_PLACED_LINE).
- Validation: Input is validated (malformed chunk line raises, 178-179). No explicit states. The pipe protocol is unversioned, which is sound only because parent and child are the same forked image. The child emits nothing when a test starts, so the parent cannot distinguish waiting, running and hung (finding no-hang-detection).
- Crash or restart: Child dies: parent sees pidfd readable or pipe EOF and runs _handle_worker_exit. A grandchild holding the result pipe open defeats EOF; pidfd covers it (supervisor.py:388). Staged events before a missing result line are discarded by the parent (764, test_drain_worker_discards_staged_events_on_a_crash_before_the_result_line).
- Tests: internal/pylib/aitest/test_worker.py (1235 lines), test_worker_trace.py, test_junit_fidelity.py; scenario-level.
- Overlaps: Mirrors M3's idle/running/chunk position. The recycle decision is made only here but its effect (requeue the unstarted remainder) is computed in the parent (supervisor.py:781-793); the two must agree on which chunk members were consumed.
- Hierarchy: Kernel child of M1's process; protocol peer of M3. Runs pytest's own per-item protocol inside 'running'.
- Explains findings: `runner-aitest/no-hang-detection`, `runner-aitest/learned-overhead-resting-sample`, `runner-aitest/python-tier-not-gated`
- Should be: **keep**. Keep as a linear loop (code position is an acceptable encoding for a single-threaded child), but give it one wire module: all tokens and both encoders/decoders for the dispatch and result lines in one file imported by both sides, and add a 'started <nodeid>' line so the parent's Worker record (M3) can hold a real running state with a start time. Move the fault-injection hook out of production code.

### aitest/5: M5 Per-test lifecycle

- Governs: One collected test item from collection to its reported outcome, including the one permitted retry.
- Today: implicit; spans packages: yes
- States: collected; queued; assigned-in-flight (attempt 1); requeued (attempt 2, possibly with a doubled reservation after OOM); result-recorded passed/failed/skipped/error; unevaluated (worker died twice, admission refused, fail-fast victim, never dispatched); replayed to pytest (report hooks fired); synthesized (fake failed report, longrepr 'unevaluated: ...'); reported (counted, printed, junit)
- Transitions: collected->queued: collect() (supervisor.py:202-248). queued->assigned: next_nodeid / _largest_fitting / chunk head / promotion each increment attempts in four places (162, 255, 509, 770). assigned->recorded: result line matches in_flight, events validated then replayed, _record_result (752-765, 843-846). assigned->requeued: _handle_worker_exit + requeue_once while attempts < 2 (258-261, 883); OOM doubles reservation_need (880-882). assigned->unevaluated: second death (884-885). queued->unevaluated: _fail_queue_terminal (197-200), exceeds-ceiling (702-710). Fail-fast victims and never-dispatched tests are NOT written to results at all; they become unevaluated by `results.get(nid, 'unevaluated')` defaults (supervisor.py:832, __init__.py:104). ->synthesized: _synthesize_unevaluated_reports (828-841).
- State lives in: Six parallel containers keyed by nodeid: Supervisor.queue, attempts, results, _unevaluated_reasons, _replayed_nodeids, reservation_need; plus the worker dict's in_flight/rest (M3) and the chunk table (M6). Outside the process: pytest's terminalreporter stats, junit XML, later the Go test-report store (internal/store/testreport_parse.go:253-260).
- Writers: internal/pylib/aitest/supervisor.py (lines 162, 197-200, 255-261, 509, 703-709, 765-770, 822, 841-846, 851-854, 880-886), internal/pylib/aitest/__init__.py:102-110 (re-derives outcome and counts), worker.py:146-162 (computes the 'worst' outcome). Three files; then a second package (internal/store) parses the junit result.
- Validation: No. results[nid] accepts any string from the worker's result line (751, 765); __init__.py maps unknown strings to unevaluated (106). 'Unevaluated' has two encodings (explicit value and absence). A test can be in queue and in results at once only by convention. The outcome is carried on two channels that are never cross-checked: the result line's word and the replayed TestReports (_materialize_events checks nodeids only, 796-816). Never-dispatched tests after a fail-fast get the reason 'no worker ever reported a result for it' (833), which misstates the cause.
- Crash or restart: All in memory. Supervisor crash loses every unreported state. Worker crash mid-test: one retry, alone; a chunk's unstarted remainder is requeued without spending an attempt (878-879).
- Tests: test_supervisor.py: test_next_nodeid_and_requeue_once_semantics, test_crash_mid_test_requeues_once_then_reports_unevaluated, test_run_synthesizes_* (3), test_drain_worker_* (about 12); test_junit_fidelity.py. Scenario tests; no single statement of the legal transitions.
- Overlaps: The outcome of one test is recorded by: results[nid]; pytest's replayed report stats; aitest's printed per-test line and counts (__init__.py:103-107); session.testsfailed; junit <failure>; AIRA's test-report rows. They disagree for unevaluated: pytest/junit/Go parser say failed, aitest says unevaluated (finding unevaluated-reported-as-failure; domain.TestOutcome has no unevaluated value).
- Hierarchy: Child of M1; assigned to at most one Worker (M3) at a time; member of at most one chunk (M6). Its reservation feeds M7 requests.
- Explains findings: `runner-aitest/unevaluated-reported-as-failure`, `runner-aitest/no-hang-detection`, `runner-aitest/maxfail-ignored`, `runner-aitest/learned-overhead-resting-sample`
- Should be: **make-explicit**. One TestRecord per nodeid (state enum, attempts, reservation, outcome, reason) in one file; queue, results, attempts, reasons and replayed-set become views of it. Every path to UNEVALUATED goes through one method that requires a reason (fail-fast victim, never dispatched, stalled, died twice, admission refused). The outcome comes from one channel (derive it from the replayed reports, drop the word on the result line, or assert they agree). 'unevaluated' becomes a first-class outcome end to end: junit property + a Go TestOutcome value so internal/store stops reading it as fail.

### aitest/6: M6 Fixture-batch chunk lifecycle

- Governs: A group of consecutive same-module, same-need tests dispatched to one worker so module/class fixtures are shared.
- Today: implicit; spans packages: no
- States: cut; queued (as '\x01chunk:N' entry); dispatched (head in flight, rest deque on the worker); partially run; completed; recycled (remainder re-queued under the same id with a rewritten member list, or as a single nodeid); dissolved (worker died: remainder re-queued as singles); aborted (fail-fast)
- Transitions: cut: _cut_chunks (queue.py:25-51) with cap from _resolve_batch_cap (queue.py:10-22, duplicated at supervisor.py:108-133) and a per-run shrink (supervisor.py:220-232); fail-fast items are never chunked (queue.py:35-40). queued->dispatched: 505-512. partial: promotion per result (766-771). recycled: worker announces recycle, supervisor rewrites self._chunks[cid] = rem and reinserts (781-790). dissolved: _handle_worker_exit reinserts rest as singles (878). aborted: 853-854.
- State lives in: Supervisor._chunks (id -> member list, mutated in place on recycle), queue entries, reservation_need/cpu_need/time_cost entries under the chunk id (246), per-worker rest/chunk_id/chunk_pos, counters _chunk_lengths_cut/_chunk_lengths_run; in the worker: the members list and loop index.
- Writers: internal/pylib/aitest/supervisor.py:233-248, 505-512, 766-790, 852-854, 866, 878; internal/pylib/aitest/queue.py:25-51; worker.py:176-202 (consumes members and decides the recycle cut). Three files.
- Validation: No. A chunk id is a magic-prefixed string sharing the nodeid namespace (dispatched via `nid in self._chunks`, 156, 162, 255). The chunk's need is frozen at cut time from member 0 (246) while a member's own need can later be raised by an OOM (882), so chunk and member can disagree. The run-length histogram is updated from four sites with hand-computed positions (773, 852, 866).
- Crash or restart: Worker death mid-chunk: in-flight member retried alone, earlier members keep their results although shared fixtures died, a warning is printed (862-865).
- Tests: internal/pylib/aitest/test_ready_queue.py, test_efficiency_and_robustness.py, parts of test_supervisor.py and the Go topology e2e (internal/pylib/pytest_aitest_topology_e2e_test.go). Scenario-level.
- Overlaps: Position within a chunk is held by the supervisor (rest, chunk_pos) and by the worker (loop index); which members are unstarted after a recycle is inferred by the supervisor from its own deque rather than stated by the worker.
- Hierarchy: Child of M1; contains M5 tests; assigned to one M3 worker.
- Explains findings: `runner-aitest/env-parsing-triplicated`, `runner-aitest/dead-code-cluster`
- Should be: **merge**. Merge into the assignment owned by the Worker record (M3): an Assignment is an ordered list of TestRecords (length 1 for an unbatched test), so the 'chunk' stops being a second kind of queue entry with its own id namespace and frozen need. The queue holds Assignments; recycle and crash return the unstarted tail as a new Assignment. One batch-cap resolver, in queue.py.

### aitest/7: M7 Worker admission request (probe / claim)

- Governs: One request for worker capacity from the supervisor through the broker to the daemon, until it is granted, denied, timed out, cancelled or failed.
- Today: explicit-leaky; spans packages: yes
- States: sent; queued at daemon (claim); granted; denied (contended); timeout; cancelled; unavailable (admission-unusable); argument-invalid / request-invalid; contract-violation (unevaluated); placement-failed; snapshot (probe answer)
- Transitions: Python sends probe/claim (admit.py:216-245); non-blocking claim sets max_wait_ms and reads for grace+0.5 s, then cancel + WorkerAdmitDenied (236-239). Go broker validates, registers inflight[id] with a cancel func and runs RequestWorkerAdmit in a goroutine (worker_admit_broker_linux.go:185-334); deadline -> timeout, cancel -> denied 'cancelled' (314-325). Client dials the daemon and classifies every failure into state+class+reason (worker_admit_client_linux.go:141-455). Daemon enqueues a waiter, waits for grant / stopping / peer EOF, creates the scope after the grant (daemon/worker_admit.go:483-570). Python maps class -> exception (admit.py:27-34) and the supervisor maps exception -> retry, degrade or terminal (supervisor.py:625-712).
- State lives in: Python: request id counter, WorkerAdmitBroker._buffered (late frames), the blocking read itself. Go broker: inflight map + context per request. Daemon: waiter on the slice queue anchored on the connection. Result value: WorkerAdmitOutcome {State, Class, Reason} strings.
- Writers: internal/pylib/aitest/admit.py:192-256, internal/pylib/aitest/supervisor.py:290-360; internal/runner/worker_admit_broker_linux.go:185-334, 392-413; internal/runner/worker_admit_client_linux.go:141-455; internal/runner/worker_admit_outcome.go (vocabulary); internal/daemon/worker_admit.go:304-570; plus the legacy path cmd/aira/main.go:2259-2400. Three Go packages and one Python package.
- Validation: The RESULT vocabulary is explicit and checked: Go IsWorkerAdmitState/IsWorkerAdmitClass and the grantedness cross-check (worker_admit_client_linux.go:223-234), Python _validate_outcome_state_class (admit.py:58-64), pinned across languages by internal/pylib/worker_admit_channel_test.go. The request's own lifecycle is not a typed state anywhere. State and class are two fields that must agree (7 states x 6 classes; only some pairs are legal, enforced for 'granted' only). Reason strings 'snapshot' and 'dial-failed' drive control flow in Python (supervisor.py:351, 633) and are not in the pin test (only exceeds-ceiling is, channel_test.go:95-99). Dead response field cpu_slots is read by Python and never sent by Go (supervisor.py:333, 364-367; struct at worker_admit_broker_linux.go:55-77).
- Crash or restart: Daemon restart while queued: connection breaks, classified response-interrupted (contended, retried) or dial-failed (bounded retry 4 s, then degrade). Protocol bump: admission-unusable. Timed-out claim that is granted late: daemon has charged the ledger and created a scope; Python releases it only when it next reads the broker pipe (admit.py:210-212); until then the supervisor's view (denied) and the daemon's (granted, scope exists) differ. Non-grant late frames stay in _buffered for the rest of the run (213-214).
- Tests: Go: worker_admit_classify_linux_test.go (531 lines), worker_admit_client_linux_test.go, worker_admit_broker_linux_test.go, worker_admit_outcome_test.go; Python: test_supervisor.py test_acquire_worker_*, test_transport_outcomes_arrive_classified_and_never_strip_containment, test_bounded_growth_claim_*. Classification is well covered; the request lifecycle (cancel/late-grant) has scenario tests only.
- Overlaps: 'This request is pending' is held by the Python reader, the Go inflight map and the daemon waiter; cancellation must reach all three and the late-grant path shows they can disagree. The legacy relay (one `aira worker-admit` process per request, text line protocol) is a second complete implementation of the same machine (finding legacy-admit-relay), plus `aira confine-reserve` as a third entry to the daemon's sub-reservation path with no caller (finding confine-reserve-orphan-verb).
- Hierarchy: Child of M1 (issued by the growth and bootstrap logic); on grant it creates M8 (lease) and M9 (scope). Travels inside M10 (broker session). The daemon half belongs to the admission ledger machine (other reader).
- Explains findings: `runner-aitest/legacy-admit-relay`, `runner-aitest/synchronous-admission-stalls-dispatch`, `runner-aitest/confine-reserve-orphan-verb`, `runner-aitest/dead-code-cluster`, `daemon-lifecycle/global-proto-exact-match-kills-queued-and-suites`, `admission-core/worker-bookings-exempt`
- Should be: **make-explicit**. Keep the outcome catalogue (it is the cleanest part) but collapse state+class into one enum whose values carry their disposition (retry / degrade / terminal), generated into both Go and Python from one table together with the reason constants Python branches on. Make the request an object on the Python side with states SENT/GRANTED/DENIED/CANCELLING/ABANDONED so a late grant has an owner. Delete the relay path and the worker-admit line renderer/parser, and decide confine-reserve explicitly (AIRA-33 kept it).

### aitest/8: M8 Worker lease (granted capacity held for one worker)

- Governs: The reservation of RAM/CPU for one live worker from grant to release; its release is also the daemon's signal to kill the worker scope.
- Today: implicit; spans packages: yes
- States: granted (ledger charged, connection parked); held; daemon-restarting (connection EOF, keeper reconnecting); re-declared (re-anchored on a new connection); gave-up (keeper stopped after 10 no-acks; daemon holds no charge, job still running); released (connection closed by holder); daemon-killed scope after release
- Transitions: granted: daemon writes the grant and parks (daemon/worker_admit.go:566-577); client wraps the connection in a keeper (worker_admit_client_linux.go:264-292); broker stores it in leases[id] (worker_admit_broker_linux.go:268-277); Python wraps the id in BrokerLease (admit.py:245). held->restarting->re-declared: leaseKeeper reconnect loop (lease_keeper_linux.go:213-295), enforced grants only; advisory grants hold only. ->gave-up: 280-288. ->released: Python BrokerLease.release at worker finalization (supervisor.py:531, admit.py:119-125) -> broker handleRelease -> lease.Close (355-381); or broker shutdown/stdin EOF closeAll (421-443); or Python _reset_process on any write error or malformed frame (admit.py:188-207, 265-269) which drops EVERY lease. released->kill: daemon peer-EOF branch, kill only if this connection was still the anchor and the daemon is not stopping (daemon/worker_admit.go:575-596).
- State lives in: Five places: Python BrokerLease._released bool and the worker dict's admit_process key; Go broker leases map; leaseKeeper {conn, stopped, frame nil-ness, goroutine position}; the Unix socket connection itself; the daemon ledger waiter (admitGranted) keyed by scope id.
- Writers: internal/pylib/aitest/admit.py:119-125, 247-269; internal/pylib/aitest/supervisor.py:320-335, 401-408, 529-533; internal/runner/worker_admit_broker_linux.go:268-277, 355-381, 421-443; internal/runner/worker_admit_client_linux.go:264-292; internal/runner/lease_keeper_linux.go:153-295; internal/daemon/worker_admit.go:483-596 and internal/daemon/server.go:1200-1212. Two languages, three Go packages.
- Validation: No state type. Release is idempotent at each layer by a bool (BrokerLease._released, keeper.stopped, daemon `released`). Representable disagreements: keeper gave-up while broker map and Python still say held (documented as an accepted under-count at lease_keeper_linux.go:281-288); broker process died or was reset while Python still lists the workers as live (they are about to be cgroup.killed by the daemon and will surface as generic worker crashes, each burning a test attempt); Python releases against a restarted broker that no longer knows the lease id (released=false, ignored).
- Crash or restart: Daemon restart: enforced leases re-declare with a frozen frame; re-booked at full cap (finding restart-brownout). Broker crash or supervisor crash: connection EOF -> ledger discharge -> scope kill. Keeper give-up: lease silently absent from the ledger for the rest of the worker's life. Advisory (ci-shim) leases are lost on daemon restart with no reconnect.
- Tests: Go: lease_keeper_linux_test.go (keeper driven synchronously), worker_admit_broker_linux_test.go, internal/pylib/restart_merge_gate_worker_e2e_test.go (restart key-set), internal/runner/worker_scope_convergence_linux_test.go; Python: malformed-grant release tests in test_supervisor.py. The keeper is the only part with near transition-level tests.
- Overlaps: 'This worker holds N bytes' is recorded by the daemon ledger, the worker scope's memory.max (M9), the broker map, the keeper and the Python worker dict (reservation, grant.memory_max). Truth is the daemon ledger; the other four are handles that can outlive or predecease it.
- Hierarchy: Child of the M3 worker record (one lease per worker); created by M7; contains the keeper reconnect sub-machine; lives inside M10's process; the daemon half is a row of the slice ledger and a sub-reservation of the parent confine job's lease.
- Explains findings: `admission-core/restart-brownout`, `admission-core/worker-bookings-exempt`, `daemon-lifecycle/global-proto-exact-match-kills-queued-and-suites`, `runner-aitest/legacy-admit-relay`
- Should be: **make-explicit**. One explicit lease machine on the Go side: move leaseKeeper into its own small package (e.g. internal/lease) with named states HELD / RECONNECTING / REDECLARING / LOST / CLOSED and a state-change callback. The broker then forwards a 'lease lost' or 'lease gone' frame to Python, so the Worker record learns it instead of inferring it from a later crash. Python keeps only an opaque handle owned by the Worker record (no separate _released flag: released is a Worker state). Broker reset must be an explicit suite-level event ('all leases lost'), not a side effect of a write error.

### aitest/9: M9 Worker cgroup scope (kernel object)

- Governs: The per-worker cgroup directory .aira-CONFINE-aitest-w<seq>-<parentPid>-... under the slice: the enforcement half of a worker's reservation.
- Today: implicit; spans packages: yes
- States: id minted (no directory); created + capped (memory.max, swap.max=0, oom.group=1); populated (worker placed itself); oom-killed (memory.events oom_group_kill > 0); empty; killed by daemon; removed; unremoved (rmdir failed, retried); orphaned (no lease, directory remains; reaper's job)
- Transitions: minted before enqueue (daemon/worker_admit.go:428-459). created after grant by the daemon via runner.CreateWorkerScope (worker_scope_linux.go:69-142); failure removes it and returns request-invalid (104-109; daemon 545-556). populated by the Python child writing cgroup.procs (worker.py:142-143). oom-killed by the kernel. removed by THREE actors: the Python supervisor's rmdir at finalization or on a failed spawn (supervisor.py:609-623, with a retry set), the daemon's KillAndRemoveWorkerScope on lease EOF (daemon/server.go:1200-1212, runner/confine_manage_linux.go:546), and the daemon's orphan reaper sweep.
- State lives in: cgroupfs: directory existence, cgroup.procs, memory.max, memory.swap.max, memory.events, memory.peak, cgroup.events populated. Python: grant['scope'] path and Supervisor._unremoved_scopes. Daemon: scope id as ledger key.
- Writers: internal/daemon/worker_admit.go:428-556, internal/daemon/server.go:1200-1212, internal/runner/worker_scope_linux.go:69-142, internal/runner/confine_manage_linux.go:546 (Go, 2 packages); internal/pylib/aitest/worker.py:142-143 and supervisor.py:609-623 (Python). The daemon creates it, the client process populates it, both remove it.
- Validation: No. The kernel is the store; each actor infers state by reading files. Python treats FileNotFoundError on rmdir as success because the other remover may have won (612, 621). OOM is read from memory.events at two different times by Python (_handle_worker_exit 869-871 and telemetry.py:83) with a cache key `_scope_stats` to avoid a second read after removal. A created-but-never-populated scope exists whenever a grant is delivered late or the fork fails.
- Crash or restart: Supervisor crash: daemon kills and removes on lease EOF. Daemon crash between grant and create: no directory, client sees a broken connection. Daemon crash after create: scope survives, lease re-declared by the keeper; if the holder is also gone, the reaper removes it. rmdir racing a dying process: Python parks the path and retries on later events.
- Tests: Go: worker_scope_linux_test.go, worker_scope_convergence_linux_test.go, nested_scope_cleanup_linux_test.go, worker_escape_exemption_linux_test.go (real-cgroup tests skip unless AIRA_REAL_CGROUP=1, finding real-tests-silent-skip); Python: test_a_failed_worker_scope_removal_is_retried_not_charged_forever, test_scope_removal_retry_gives_up_cleanly_on_a_vanished_scope.
- Overlaps: Directory existence vs lease existence (M8): the same 'worker reservation is live' fact in the kernel and in the ledger; the reaper and the peer-EOF kill exist to reconcile them. memory.max duplicates the ledger charge and the Python reservation figure.
- Hierarchy: Child of the M8 lease in intent (created because of a grant, destroyed because of a release); sibling of the parent job's scope in the cgroup tree (not nested).
- Explains findings: `runner-aitest/learned-overhead-resting-sample`, `test-quality/real-tests-silent-skip`, `deps-portability/gates-skip-real-cgroup`, `operational-evidence/oom-pins-and-cold-start`
- Should be: **derive**. Single owner: the daemon creates AND removes the scope as part of the lease's lifetime (it already does both on EOF). Delete the Python rmdir path and the _unremoved_scopes retry set; Python only writes its pid into the scope and reads memory.peak/memory.events before releasing. The final peak and OOM flag should come back on the release acknowledgement from the daemon, which removes the read-before-remove ordering dependence and gives the learned-overhead loop the cgroup peak instead of a resting smaps sample.

### aitest/10: M10 Broker session (Go<->Python protocol session)

- Governs: The one long-lived `aira worker-admit-broker` child process and its NDJSON stdin/stdout conversation with the Python supervisor.
- Today: implicit; spans packages: yes
- States: not started; starting (waiting up to 2 s for {op:ready, version:1}); ready; dead (process exited or reset; restarted on next use); disabled (hello missed once: latched for the run, relay path used instead); closed (shutdown sent); Go side: serving / closed
- Transitions: Python: ensure_started spawns and reads the hello (admit.py:163-178); any miss -> _reset_process + _disabled = True. alive is `_process is not None and poll() is None` (161). Write error, EOF or malformed frame -> _reset_process (188-207), and the next _get_broker call starts a NEW broker (supervisor.py:274-280). close() sends shutdown (259-263). Go: emits ready before reading (worker_admit_broker_linux.go:124), serves ops in a loop (149-182), closeAll on shutdown, stdin EOF or context cancel (129-132, 421-443); `closed` bool rejects late grants (233-236, 270-273).
- State lives in: Python: WorkerAdmitBroker._process (None-ness), process poll(), _disabled bool, _read_state buffer, _buffered dict, _seq; Supervisor._broker. Go: workerAdmitBroker.closed bool, leases and inflight maps, contexts. Kernel: the child process and two pipes. Selection of this path at all: env AIRA_AITEST_WORKER_ADMIT_BROKER (always '1', env.go:100) and a production check for a test double (supervisor.py:276).
- Writers: internal/pylib/aitest/admit.py:153-269, internal/pylib/aitest/supervisor.py:274-280, 967; internal/runner/worker_admit_broker_linux.go:106-183, 421-443; cmd/aira/main.go:415-421, 2420 (verb face). Python package + two Go packages.
- Validation: Version is checked once at hello (must equal 1). After that, lockstep relies on both sides shipping from the same commit via the embedded tree, but the broker command is a filesystem path resolved at launch (confine_linux.go:3414), so a binary replaced mid-run can pair an old extracted plugin with a new broker (admit.py:128-133 guards one symptom). No closed state in Python: a broker used after close() is silently restarted. Restart after death discards all leases with no notification to the supervisor (see M8). Unknown ops and bad JSON get an argument-invalid frame with an empty id that Python cannot correlate (worker_admit_broker_linux.go:162).
- Crash or restart: Broker dies: every lease connection closes, the daemon discharges and kills every worker scope of this suite; Python notices only through worker deaths and the next write failing. Python dies: stdin EOF, broker releases everything and exits.
- Tests: Go: worker_admit_broker_linux_test.go (390 lines, uses the requestFn seam); Python: broker cases in test_supervisor.py and test_efficiency_and_robustness.py; Go e2e in internal/pylib. No test names the session states; the one-miss disable latch is covered only indirectly.
- Overlaps: 'Admission path is usable' is recorded here (_disabled, alive) and in M2 (daemon_available); they are independent flags. Lease membership is duplicated between the Go leases map and Python Worker dicts (M8). The legacy relay is a parallel session mechanism for the same purpose.
- Hierarchy: Child of M1; container for all M7 requests and M8 leases of the suite. The Go half sits beside the daemon connection machines.
- Explains findings: `runner-aitest/legacy-admit-relay`, `runner-aitest/aitest-belongs-outside-aira`, `runner-aitest/synchronous-admission-stalls-dispatch`, `daemon-lifecycle/build-skew-invisible-without-proto-bump`
- Should be: **make-explicit**. A BrokerSession class with states NEW / STARTING / READY / FAILED / CLOSED in admit.py; no silent restart: a session that dies while leases are held raises one suite-level event that M1 turns into 'all workers lost' (requeue without spending attempts, or stop). Hello carries the catalogue version as well as the protocol version, and start failure is retried then terminal, not a latch into a second code path. The broker's stdout fd joins the supervisor's selector so responses are events, not blocking reads.

### aitest/11: M11 Legacy admit relay (one process per worker lease)

- Governs: The pre-broker path: one `aira worker-admit` subprocess per request whose lifetime is the lease, speaking a one-line text outcome.
- Today: implicit; spans packages: yes
- States: spawned; outcome line read (granted / other); holding (process alive = lease held); terminated (stdin closed, process reaped)
- Transitions: spawn_legacy_admit_relay (admit.py:272-283); read one line with grace or blocking warn (supervisor.py:285-288, 296-319); on a grant the Popen object is stored as the worker's admit_process and its lifetime is the lease; release_admit_handle closes stdin and terminates (admit.py:285-291). Selected when the broker is disabled or a test overrides _spawn_admit_relay (supervisor.py:274-280).
- State lives in: A subprocess.Popen per worker (process liveness is the lease), its three pipes; `isinstance(handle, BrokerLease)` checks scattered through supervisor.py (322, 332, 396, 399, 423) select the branch.
- Writers: internal/pylib/aitest/admit.py:66-77, 111-116, 272-291; internal/pylib/aitest/supervisor.py:282-332, 343-350; cmd/aira/main.go:2259-2400; internal/runner/worker_admit_outcome.go:431-613 (line renderer and Go mirror parser).
- Validation: The line format is validated (admit.py:66-77) and pinned by worker_admit_channel_test.go. The path itself is reachable in production only through the broker's one-miss latch, so it is the least exercised code on the degraded path.
- Crash or restart: Relay process dies: lease EOF, daemon kills the worker scope. Supervisor dies: relay sees stdin EOF and exits.
- Tests: Still the default double in many Python tests (test_efficiency_and_robustness.py, test_aira_cpu_marker.py:213), which is why the production code detects the override.
- Overlaps: A complete second copy of M7, M8 and M10 for the same facts.
- Hierarchy: Alternative child of M1 replacing M10; never both for one request.
- Explains findings: `runner-aitest/legacy-admit-relay`, `runner-aitest/dead-code-cluster`, `runner-aitest/aitest-belongs-outside-aira`
- Should be: **delete**. Delete the relay branches, the `worker-admit` verb, WorkerAdmitOutcomeLine/ParseWorkerAdmitOutcomeLine and the test-double check at supervisor.py:276; port the tests to a fake broker. This removes every `isinstance(handle, BrokerLease)` branch and leaves one lease handle type.

### aitest/12: M12 Lease keeper reconnect machine (Go, worker view)

- Governs: Holding one granted daemon connection and re-anchoring it across daemon restarts. Shared with the confine job lease; described here for the worker lease only.
- Today: implicit; spans packages: no
- States: hold-only (frame nil: advisory, scope-less or exclusive); holding (blocked in 1-byte read); reconnecting (dial loop, 2/s, unbounded while daemon is down); re-declaring (frame sent, waiting for ack byte, 5 s); gave-up (10 connected no-acks); stopped (Close); exclusive-lost (confine only)
- Transitions: Mode fixed at construction by frame/dial nil-ness (lease_keeper_linux.go:132-149). holding->reconnecting on read return without stop (229-237). reconnecting->re-declaring on dial success + adopt under lock (256-272). re-declaring->holding on ack (273-275, 301-319); ->reconnecting on no-ack with a counter; ->gave-up at maxNoAck (279-289). any->stopped: Close (153-167). The source comment at 76-78 calls it 'the keeper's state machine'.
- State lives in: leaseKeeper fields: conn, stopped bool, done channel, frame nil-ness, exclusiveLost atomic; the goroutine's position in reconnectLoop; a local noAck counter.
- Writers: internal/runner/lease_keeper_linux.go only (one file). Constructed from worker_admit_client_linux.go:290 and the confine admission path.
- Validation: Transitions are in one file and guarded by one mutex with a stated invariant (k.conn is always the connection Close will close, 56-62). But the state is not observable: 'gave-up' and 'reconnecting' are invisible to the owner (WorkerAdmitLease exposes only Close), and three unrelated behaviours share one struct selected by nil-ness.
- Crash or restart: This machine IS the crash handling for daemon restarts. Give-up leaves the ledger under-counting with only a log line (281-288).
- Tests: internal/runner/lease_keeper_linux_test.go drives the keeper synchronously with injected timings; internal/pylib/restart_merge_gate_worker_e2e_test.go covers the worker restart key set. Closest to transition-level testing in this area.
- Overlaps: Its 'held' duplicates the daemon's anchor for the same lease; give-up is the state where they knowingly differ.
- Hierarchy: Child of M8 (one keeper per lease). Used by both the worker lease and the confine job lease.
- Explains findings: `admission-core/restart-brownout`, `daemon-lifecycle/confine-wait-not-restart-safe`, `daemon-lifecycle/global-proto-exact-match-kills-queued-and-suites`
- Should be: **make-explicit**. Already single-file; give it a named state type, a State() accessor and an on-change callback, and split the three construction modes into an explicit policy value (RECONNECT / HOLD_ONLY / EXCLUSIVE_WATCH). Its owner (M8) then reports LOST upward instead of logging. Good first candidate for a shared Go state-machine helper because its tests already drive it step by step.

### aitest/13: M13 Fail-fast latch (suite level) and its relation to confine --fail-fast

- Governs: Stopping the whole pool when a test marked aira_failfast fails or cannot be evaluated; exit code 42.
- Today: implicit; spans packages: no
- States: armed (failfast_triggered None); tripped (nodeid stored); pool aborted (workers SIGKILLed); reported (stash key set, exit 42)
- Transitions: armed->tripped: _record_result when outcome is failed/error and the test is in _failfast (supervisor.py:843-846), or when a fail-fast test goes unevaluated after its retry (886). tripped->aborted: run loop checks at 932-934 and 959-961, _abort_pool (848-857). Dispatch, replacement and growth each re-check the latch (484, 716). ->reported: __init__.py:111-119. Separately, the Go confine supervisor has its own --fail-fast: a non-zero job exit sends a trip to the daemon, which latches queue.failfastTripped for the slice in ci-shim mode only and SIGUSR1s other supervisors (confine_linux.go:2008-2042, daemon/confine_failfast.go:85-135, daemon/admit.go:990-997); that latch is set at confine_failfast.go:97 and never cleared in non-test code (grep shows one writer).
- State lives in: Python: Supervisor.failfast_triggered (None or nodeid), _failfast set, pytest stash _FAILFAST_TRIGGERED_KEY, session.exitstatus. Go/daemon: ConfineRequest.FailFast, sliceQueue.failfastTripped, terminated-by 'failfast-cancelled'.
- Writers: internal/pylib/aitest/supervisor.py:845-846, 886; internal/pylib/aitest/__init__.py:111-119. (Confine-level latch: internal/daemon/confine_failfast.go:97, another reader's area.)
- Validation: One-way by convention; checked in five places rather than being a run-loop edge. `-x/--maxfail` is the same stop condition from pytest and has no edge (finding maxfail-ignored). Victim tests get their reason via _unevaluated_reasons but no results entry; queued tests get no fail-fast reason at all (see M5). Two features share the name 'fail-fast' with different scopes (tests in a suite vs jobs in a slice).
- Crash or restart: In memory; a supervisor crash after the trip yields the confine job's own non-zero exit, which still trips the slice-level latch if --fail-fast was given.
- Tests: internal/pylib/aitest/test_aira_failfast_marker.py (510 lines); Go: confine_failfast_run_linux_test.go, admission_failfast_linux_test.go for the slice latch.
- Overlaps: No direct overlap: the suite latch feeds the job exit code, which feeds the slice latch (a proper hierarchy). The overlap is in naming and in the stop-condition logic duplicated between this latch and M1's loop exits.
- Hierarchy: Child of M1; composes upward through the confine job's exit status to the daemon's slice latch.
- Explains findings: `runner-aitest/maxfail-ignored`, `runner-aitest/unevaluated-reported-as-failure`
- Should be: **merge**. Merge into M1 as one 'stop requested (reason)' edge with reasons fail-fast marker, maxfail/shouldstop, admission-terminal and stall; _abort_pool takes the reason and writes it to every unfinished TestRecord. Keep the confine/daemon slice latch as a separate machine at its own level and rename one of the two in user-facing text.

### aitest/14: M14 Extraction cache (embedded aitest tree on disk)

- Governs: The content-addressed copy of the embedded Python plugin under ~/.local/share/aira/pylib/<sha256>/ that a delegate-RAM child imports.
- Today: implicit; spans packages: no
- States: absent; extracting (.tmp-<pid>-* directory); published (.ready holds the digest); incomplete (target exists, .ready missing or wrong: hard error, never repaired); stale (older digest, unreferenced, never pruned); mutated (files or __pycache__ written after publication; still 'ready'); abandoned temp (left by a killed extractor)
- Transitions: absent->extracting->published: extractPyLibFS, write tree, fsync, write .ready, RENAME_NOREPLACE (extract.go:72-125). Lost race -> re-check ready (118-124). incomplete -> error 'published Python sidecar ... is incomplete' (121-123), after which AppendAitestChildEnvironment disables aitest for the launch with one diagnostic (env.go:83-93). No transition out of stale, mutated or abandoned-temp: nothing deletes (extract.go:77 is the only non-test reference to the path, per finding embed-tests-and-extraction-gc).
- State lives in: Filesystem: directory names (digest, .tmp- prefix), the .ready marker file, file contents. In process: aitestEnvFailureOnce (env.go:15). The path is handed to the child as AIRA_AITEST_LIB.
- Writers: internal/pylib/extract.go:72-125 (single Go file). Python's import system also writes __pycache__ into the published tree afterwards.
- Validation: Publication is atomic and fsynced. readyTree checks only the marker (233-236), so a published tree whose files were later changed or deleted is accepted. The incomplete state is detected but has no recovery edge. A sweeper would need a 'in use by a running suite' state that does not exist.
- Crash or restart: Crash before rename: only a .tmp- directory remains (the deferred RemoveAll does not run on SIGKILL) and is never swept. Crash after rename: published. Rename cannot leave a half tree at the target.
- Tests: internal/pylib/extract_test.go (289 lines) covers publish, race and the tracked-sources equality; no test for stale or abandoned-temp because no such transition exists.
- Overlaps: None for correctness. The plugin version is implied three ways: the digest directory name, the launching binary, and the broker binary path resolved separately (see M10), which is how an old tree can meet a new binary.
- Hierarchy: Standalone; used by the confine launcher when building M2's coordinates.
- Explains findings: `runner-aitest/embed-tests-and-extraction-gc`, `deps-portability/pylib-extract-never-pruned`, `runner-aitest/aitest-belongs-outside-aira`
- Should be: **keep**. Keep the file-based design (the marker file is a sound explicit encoding) and add the two missing edges in the same file: on successful publish, remove .tmp-* older than a day and digest directories older than 30 days other than the current one; treat 'incomplete' as repairable by rename-aside and re-extract. Stop embedding test_*.py so the digest covers only runtime files. If aitest is split into a pip package (finding aitest-belongs-outside-aira) this machine is deleted.

Left out by the reader: Not reported as machines:
- internal/testdeadline: no state machine; one sync.Once-cached scale factor (testdeadline.go:65-80). Nothing to change.
- Daemon-side worker ledger, waiter states, orphan reaper, slice fail-fast latch internals (internal/daemon/admit.go, confine_failfast.go): another reader's area; only the client-visible edges are described under M7-M9 and M13. One fact noted in passing: sliceQueue.failfastTripped has a single non-test writer (confine_failfast.go:97) and no clearing edge.
- Learned worker-overhead feedback loop (worker.py:192-200 -> telemetry.py:138-161 confine-report -> daemon history -> admit.go learned value -> env AIRA_AITEST_LEARNED_OVERHEAD_BYTES -> supervisor.py:135-151 origin set/learned/default): a data loop with a three-valued origin string, not a lifecycle. It explains finding runner-aitest/learned-overhead-resting-sample; the M9 change (peak and OOM returned by the daemon on release) is the design fix for it.
- Ready-queue pick index cache (queue.py:109-133): valid/invalid decided by object identity of the need dictionaries, which is why supervisor.py:882 rebuilds the dict instead of assigning a key. An implicit two-state cache; fold into TestRecord ownership.
- Warn-once latches (_fallback_warned, _admission_terminal_warned, _cpu_slots_warned, _swap_cap_warned, _pidfd_warned, _WARNED_INVALID_ENV_VARS, aitestEnvFailureOnce): trivial one-way flags; they disappear when the transitions that emit the warnings become single edges.
- `aira confine-reserve` verb and its scope-less hold-only lease (internal/runner/confine_reserve*.go): no caller in this repository (finding confine-reserve-orphan-verb); it is a third entry into M7/M8 and should be decided there.
- Install-mode record and ResolveConfineMode cache (internal/runner/confine_mode.go): input to M2, owned by the install/confine reader.
- Measurement and trace accumulators (telemetry.py, AIRA_AITEST_MEASURE_DIR files): append-only observations.
- pytest's own per-item setup/call/teardown protocol and capture-manager state touched through private attributes (worker.py:40-50): third-party machine, relevant only to finding python-tier-not-gated.

Not verified by running anything (read-only brief): all behaviour statements are from reading the code at the cited lines; the late-grant window in M7 and the broker-reset cascade in M8/M10 are derived from the code paths, not reproduced.

## install

Intended stack for this area, as the reader saw it: Top: Box installation (the upgrade machine, one file in internal/install). It is a reconciler, not a lifecycle: Observe -> Plan -> Place (binary by rename, managed files, desired-config record) -> Load (systemd reload) -> SwitchDaemon (restart only if the running daemon's reported build or settings differ from desired) -> ApplyLimits -> Verify -> Extras. `aira install --status` is Observe plus the same classification, with a verdict and exit code; it has no code of its own. The selector above it is Install mode (systemd-slice / direct-slice / shim, one enum in the record), with build and start as two entry points into the same sequence.

Children, each a leaf with one typed state and one classify function, called through its API:
1. Managed artifact (one type for unit files, /etc drop-ins, hook configs, the usage mod, skill targets): absent / current / stale / modified-by-user / foreign / unsafe / unevaluated.
2. Slice limit (per limit): applied / pending-reload / overridden-by <drop-in> / not-enforced / inert / exceeds-machine / unevaluated. This is where the currently half-applied slice and WSL RAM change is represented as a state with a remedy instead of a fatal error.
3. Delegation: not-installed / pending-relogin / active, from delegation facts only.
4. System policy facets (delegation drop-in, inotify sysctl, oomd policy): each an artifact state plus a live-applied state; oomd may be not-applicable.
5. Daemon currency: derived from desired-config record versus what the daemon reports about itself; no stored state.

Outside install, used by it: Daemon authority (typed value owned by internal/daemon), Version skew (typed value computed once per connection from the daemon's hello reply, with one policy table), Build identity (existing value type, extended with protocol and tag).

Single stored fact for the whole area: the desired-configuration record (today's install-mode.json extended with limits, the seven daemon settings, CPU ratio, overcommit acceptance, ceiling source). Units are rendered from it; nothing is parsed back out of unit text. Everything else is observed. No overlap rule: 'which build should run' lives only in the record plus the binary at the fixed path; 'which build is running' only in the daemon's own report; 'what the limit should be' only in the record; 'what the limit is' only in the cgroup, classified by one function.

### install/1: M1 Install/upgrade procedure (real-slice user leg)

- Governs: One `aira install` run on a systemd box: takes the box from 'whatever is there' to 'units placed, loaded, slice limits live, daemon running the new build and settings, verified'. This is the upgrade machine, and today it is a 390-line straight-line function.
- Today: implicit; spans packages: yes
- States: pre-lock read+render (dry-run exits here); locked; slice+anchor units published; mode record written (build stage exits here); daemon-reload done; anchor enabled/active; delegation enabled + live limits verified; socket identity verified; incumbent stopped (first install only); daemon unit published; daemon enabled; daemon restarted or left alone; linger attempted; daemon reachable; registered skill targets/projects refreshed; usage mod + board hooks done
- Transitions: Strictly linear; position in the function is the state. Each step returns E_INSTALL_UNAVAILABLE on failure with no record of how far it got. internal/install/install.go:1088 runUserInstall: read units 1098-1121; compute limits 1152; resolveDaemonModes 1165; flock 1247; re-resolve under lock 1267-1283; publish slice/anchor 1286-1293; mode record 1315; build-stage return 1333-1340; daemon-reload 1343; enable anchor 1346; verifyActive 1349-1354; delegation + verifyLiveLimits 1355-1372; socket identity 1374; stop incumbent 1384-1401; publish daemon unit 1402; reload+enable 1411-1416; restart decision 1422-1451; linger 1452-1456; waitDaemonReachable 1457; refreshRegisteredInstalls 1477. Mod and hooks follow in runInstall 1081-1085. (Line numbers within the function are approximate to a few lines; the order is exact.)
- State lives in: Nowhere durable as a whole. Evidence of progress is scattered: unit files in the user systemd dir, install-mode.json beside state.db, systemd's loaded-unit set, the aira.slice cgroup files, the daemon lock file, linger flag. The installed binary is placed earlier by the Makefile (M14), outside this machine.
- Writers: internal/install/install.go:1088-1478 (single file), but it is preceded by Makefile:187-189 (binary copy) and Makefile:198-226 (a second unit writer), and followed by claude_usage_mod.go:137 and board_hooks.go:124. Root leg runRootInstall install.go:823 re-execs this leg via sudo.
- Validation: No. There is no state type; no step checks 'previous step completed' other than by re-deriving from disk. Illegal combinations are reachable: new client binary + old daemon (verify at step 7 fails before the daemon steps); daemon unit published but daemon never restarted (see M7); slice unit updated and loaded but daemon unit not yet published; mode record written but nothing started.
- Crash or restart: A crash or error mid-run leaves the box at an intermediate step with nothing recording it. The next run recomputes everything from disk and repeats all steps; this converges only where each step is content-idempotent. Two places are not: (a) a failure at verifyLiveLimits (step 7) blocks every later step on every re-run while the cause persists, so the daemon is never upgraded; (b) 'daemon unit changed' is computed from the publish result, so a run that published the unit and then failed before the restart loses the restart on the next run (file now equal, binary equal). The comment at install.go:1342 ('Content equality must never make a prior failed reload permanent') is a hand-written compensation for the missing state, applied to daemon-reload only.
- Tests: Step-level through fake deps, not transition-level: internal/install/install_test.go:81 (dry-run writes nothing), :101 TestInstallReloadFailureConvergesOnNextRun, :123 idempotent and changed cap, :153/:195 foreign targets, plus real_systemd_test.go (2 tests, not opened). No test enumerates 'fail at step k, re-run, expect state'. No test for a restart lost after a failed first attempt (not found by test name; not exhaustively searched).
- Overlaps: M14 (binary placement decides 'which build is installed' before this machine runs). M2 (stage build/start cuts this sequence at a point also encoded in shim and direct paths). M4/M5/M6/M7 each re-derive part of 'is this step done' separately for install and for --status.
- Hierarchy: Should be the parent of M3 (unit artifacts), M4 (slice limits), M6 (system policy), M7 (daemon switch), M11-M13 (extras). Today it inlines all of them.
- Explains findings: `install-release/live-limit-verify-blocks-daemon-upgrade`, `install-release/make-install-skew-window-and-swallowed-failure`, `install-release/install-size-and-minimum`, `install-release/reexec-flag-forwarding-by-hand`, `install-release/no-uninstall`, `operational-evidence/live-slice-misconfigured`, `capability-product/no-health-verdict`
- Should be: **make-explicit**. One explicit upgrade machine in one file: Observe -> Plan -> Place (binary, units, record) -> Load (daemon-reload) -> SwitchDaemon -> ApplyLimits -> Verify -> Extras. Each step is 'observe component, compare to desired, act, observe again', using the SAME observe function that --status uses, so there is no separate verify code and no separate status code. Order the daemon switch before, and independent of, the slice-limit check, so an out-of-band limit override cannot strand a new client on an old daemon. A step that cannot converge reports a named component state (see M4) and the run ends 'degraded' with later independent steps still done. No step journal is needed if every step is derived from observation; the one persisted fact is the desired configuration (see M7).

### install/2: M2 Install mode and stage

- Governs: Which containment the box has (kernel-enforced slice via systemd, kernel-enforced slice via a pre-delegated cgroup, or advisory shim) and which half of the install has run (build = bytes placed, start = things started).
- Today: explicit-leaky; spans packages: yes
- States: no record (treated as real-slice); real-slice via systemd; real-slice direct (cgroup v2 delegated, no systemd); ci-shim; stage: build done, not started; stage: started
- Transitions: Decided once per install by resolveInstallMode (internal/install/mode.go:63-82) from --ci value and the capability probe; written by the build stage; the start stage must only read it and refuses a different home/uid or mode (mode.go:240-258, :622-626). Nothing transitions between modes except a new install overwriting the record.
- State lives in: install-mode.json beside state.db (runner.InstallModeRecord, internal/runner/confine_mode.go:56-84). 'Direct' is not a mode value: it is Mode=real-slice plus a non-empty Capability["direct_slice_path"] map entry (install.go:2496-2497, mode.go:626). Stage is not stored: 'build done' = record exists; 'started' = a daemon holds the lock. Also env AIRA_DAEMON_CONFINE_MODE and AIRA_INSTALL_MODE_FILE.
- Writers: internal/install/mode.go:229 (shim), :435 (real), :612 (direct) via runner.WriteInstallModeRecord (internal/runner/confine_mode.go:247). Readers: internal/daemon/shim.go:507-534 and :549, internal/runner/confine_linux.go:528, confine_mode.go:301, install status. Two packages write/define, three read.
- Validation: The record reader validates shape (shim requires a positive budget). Mode transitions are not validated: a real install over a shim record, or the reverse, just overwrites. The third mode is a string-keyed map lookup, so 'real with a stale direct_slice_path' is representable and makes --status take the direct branch and skip all systemd facets (install.go:2496-2499).
- Crash or restart: Record write is atomic (temp+rename). A crash between build and start leaves 'record present, nothing running', indistinguishable from a deliberately two-stage install; start can be re-run. In shim/direct mode a daemon already running is 'left alone' even when the record changed (mode.go:270-277 prints 'restart required'), so record and live daemon can disagree indefinitely.
- Tests: ci_shim_mode_test.go (17), ci_direct_mode_test.go (4), cpu_slots_per_core_test.go (9): scenario tests per mode; no table of mode x stage transitions (judged by names and counts, files not read line by line).
- Overlaps: The daemon's own mode: AIRA_DAEMON_CONFINE_MODE env overrides the record (internal/daemon/shim.go:507-520), and the shim/direct installer always sets that env (mode.go:329, :761), so the same fact is carried twice to the same process. The record's CPUSlotsPerCore overlaps the daemon lock file's CPUSlotsPerCore (M7).
- Hierarchy: Parent selector for M1: it chooses which install procedure runs (runUserInstall, runDirectInstall, runShimInstall are three parallel copies of the stage logic).
- Explains findings: `install-release/install-size-and-minimum`, `install-release/reexec-flag-forwarding-by-hand`
- Should be: **make-explicit**. Make mode a three-value enum in the record (systemd-slice, direct-slice, shim) instead of two values plus a map key. Keep the record as the single source and delete the env duplicate for production starts (keep it as a test seam only if the daemon refuses env != record). Stage becomes two entry points into the one upgrade machine (Place..., then Load onward) instead of three hand-copied `if stage != start` blocks.

### install/3: M3 Managed artifact state (unit files and /etc drop-ins)

- Governs: Each file aira owns on disk (aira.slice, anchor service, daemon service, six /etc drop-ins): is it absent, ours and current, ours and stale, or someone else's.
- Today: implicit; spans packages: no
- States: absent; managed and current (bytes and mode 0644 equal); managed but stale; foreign (no `# aira-managed:` first line); unsafe (symlink, wrong owner, not regular); unevaluated (read error)
- Transitions: publishManagedUnit (install.go:2270-2325) moves absent/stale -> current by temp file + rename + fsync and returns a 'changed' bool; foreign/unsafe refuse. No removal transition exists.
- State lives in: The files themselves plus the first-line marker (install.go:1830-1838). Classification is recomputed at each use.
- Writers: install.go:2270 is the only writer for Go-managed files. Classification is done in at least four places with different vocabularies: readRegularUnitAt/readManagedUnitAt (2218-2245), runStatus (2520-2531, by `strings.Contains(err.Error(), "marker-less")`), statusDaemonFacet (2627-2636, same string match), managedSystemDropinCurrent (2060-2071, a bool), installSystemDropins' local `stale` bool (around 2000). The Makefile writes two more unit files with no marker (Makefile:198-257).
- Validation: Writes are safe (O_NOFOLLOW, owner checks). The state is never a value: 'foreign' is detected by matching error text, 'stale' is a bool local to one loop, and status never reports 'stale' for the three user units at all (it prints 'present (managed marker ok)' whether or not the bytes match what this binary would render).
- Crash or restart: Atomic per file. A crash between files leaves a mix of old and new units; next run republishes. The 'changed' result is lost on crash, which is the root of the lost-restart case in M7.
- Tests: install_test.go:153, :195, :210 (foreign, unsafe, temp cleanup); oomd_delegation_test.go (21). These test the write path; the classification itself has no direct test because it is not a function.
- Overlaps: M11/M12/M13 implement the same 'file we wrote: absent / ok / modified / foreign' idea three more times with their own markers, hashes and atomic-write helpers (board_hooks.go:603, claude_usage_mod.go:281, registry.go:426, runner confine_mode.go:247).
- Hierarchy: Leaf used by M1, M6, M7.
- Explains findings: `install-release/install-is-two-installers`, `install-release/etc-policy-not-portable-status-lumped`, `install-release/no-uninstall`, `install-release/install-size-and-minimum`
- Should be: **make-explicit**. One small type `ArtifactState` (absent, current, stale, foreign, unsafe, unevaluated) returned by one classify function taking (path, desired bytes), used by install, status and a future remove. Fold the hook/mod/skill file states (M11-M13) onto it. Bring the two Makefile-written units under it or declare them outside aira install.

### install/4: M4 Slice memory limits: declared vs loaded vs live

- Governs: aira.slice MemoryMax and MemoryHigh: what the managed unit declares, what systemd has loaded (unit plus any drop-ins), and what the kernel cgroup enforces. The owner's pending slice-limit and WSL RAM change is exactly an instance of these three disagreeing.
- Today: implicit; spans packages: yes
- States: not installed; declared == loaded == live (applied); declared changed, not yet reloaded (pending apply); loaded differs from declared because a drop-in outside the managed unit overrides it (overridden); live differs from loaded (kernel write refused or delegation missing); high >= max (soft limit inert); declared cap exceeds what the machine now has (RAM size changed under it); unevaluated
- Transitions: declared: computeMemoryLimits (install.go:1623-1660) from flag > installed unit text > MemTotal default; pending->applied: daemon-reload (1343); verification: verifyLiveLimits (2455-2478) demands exact equality of cgroup memory.max and memory.high with declared and otherwise fails the whole install. Out-of-band `systemctl set-property` moves it to 'overridden' with no aira code noticing.
- State lives in: The managed aira.slice unit file (MemoryMax=, MemoryHigh= lines parsed back by regex, install.go:1695-1703); systemd's loaded properties incl. DropInPaths; cgroupfs memory.max / memory.high under the slice; MemTotal in /proc/meminfo; additionally the daemon's own reading of the slice (slice_max_bytes, slice_high_bytes, slice_high_state in confine --list, per the review findings; daemon code not opened here).
- Writers: Declared: install.go:1286 via renderUnits. Live: systemd, on reload. In direct mode aira writes cgroup files itself (internal/install/mode.go:742 applyDirectSliceLimits). Out-of-band writers exist on this box (user.control drop-ins, reported as observed in the review; I did not read that directory).
- Validation: Only declared text is validated (high <= max, install.go:1656-1658). 'declared != live' is not a state, it is an error string ('live memory.high=..., declared=...') that aborts the run at step 7 of M1. --status prints live values (install.go:2541-2542) without comparing them to declared, to each other, or to drop-ins. high > max live is representable and reported as normal.
- Crash or restart: If install dies after publishing the slice unit but before daemon-reload, declared != loaded until the next run (which always reloads). If the mismatch is an override, every re-run fails at the same point, forever, with rc 4.
- Tests: install_test.go:18 (precedence and validation of declared values), :123 (changed cap), :278 (delegation). No test for 'live differs because of a drop-in' and none for high > max live (searched test names only).
- Overlaps: M5 uses 'live memory.max == declared' as its proof that delegation is active (install.go:2139-2148), so an override makes delegation read as 'pending re-login' or 'not installed'. The daemon's admission ceiling and slice-high state are a second reading of the same cgroup files. The install-mode record's ceiling source and the unit's ceiling-source comment (install.go:1560-1600) are a third place describing where the number came from.
- Hierarchy: Child of M1 (ApplyLimits step). Feeds the daemon's admission ceiling (other area).
- Explains findings: `install-release/live-limit-verify-blocks-daemon-upgrade`, `admission-core/slice-high-above-max`, `watchdog-killers/slice-effective-config-drift`, `operational-evidence/live-slice-misconfigured`, `capability-product/no-health-verdict`
- Should be: **make-explicit**. A `LimitState` per limit derived by one function from four observations (desired, unit text, systemd effective value + DropInPaths, cgroup file): applied / pending-reload / overridden-by(<drop-in path>) / not-enforced / inert(high>=max) / exceeds-machine / unevaluated. Install treats 'overridden' and 'inert' as reported states with a named remedy, not as a fatal error before the daemon steps; status and the daemon's slice report read the same function. Consider deleting MemoryHigh from the slice template altogether (the review's watchdog finding argues it only turns kills into stalls), which removes half the states.

### install/5: M5 Memory delegation / enforcement state

- Governs: Whether the user's systemd manager has the memory controller delegated so the slice cap is actually enforced; needs a root-installed drop-in and then a re-login.
- Today: explicit-leaky; spans packages: no
- States: not installed; pending re-login; active
- Transitions: not installed -> pending re-login: `sudo aira install` writes the delegation drop-in (install.go:1911). pending -> active: user re-login or reboot (outside aira). active is then confirmed per run by enableMemoryDelegation + verifyLiveLimits (install.go:1355-1372).
- State lives in: String constants install.go:2133-2137; computed by memoryEnforcementState (2139-2153) from: cgroup.controllers of the user manager (userMemoryControllerDelegated, 1849), the slice's memory.max equalling the declared value, and the /etc drop-in being byte-current.
- Writers: Nothing stores it. Inputs are written by install.go:1911 (drop-in) and install.go:2427 (cgroup.subtree_control). Read by the install summary (1463) and status (2548).
- Validation: Three named values, but derived by a fall-through that mixes facts: if delegation is in fact active and the cap differs from declared (M4 override), the function returns 'pending re-login' (drop-in current) or 'not installed'. So a wrong value is produced for a reachable input. 'Drop-in present but edited' collapses to 'not installed'.
- Crash or restart: Stateless; recomputed. A reboot is the only thing that advances it and nothing prompts after one.
- Tests: oomd_delegation_test.go and install_test.go:278 cover delegation enablement; the three-value classification is exercised through status output (by test names; not opened).
- Overlaps: M4 (uses the limit comparison as evidence) and M6 (the delegation drop-in is one of the six files in the lumped 'drop-ins healthy' boolean).
- Hierarchy: Child of M1; depends on M6's delegation drop-in.
- Explains findings: `install-release/etc-policy-not-portable-status-lumped`, `capability-product/no-health-verdict`
- Should be: **derive**. Keep the three values but derive them only from delegation facts (drop-in artifact state from M3, memory in the user manager's cgroup.controllers). Remove the limit comparison from this function; that belongs to M4.

### install/6: M6 System policy leg (/etc drop-ins, oomd, sysctl, linger)

- Governs: The root-only part of install: six /etc files, then three activations (systemd daemon-reload, sysctl --system, restart systemd-oomd), plus enable-linger; then re-exec of the user leg as the invoking user.
- Today: implicit; spans packages: no
- States: per file: absent / stale / current (M3); unit drop-ins reloaded or not; sysctl value live or not; oomd active or not / not present on this distro; linger on / off / unevaluated; user leg re-exec done or failed; overall: 'healthy' true/false
- Transitions: runRootInstall (install.go:823-877): validate sudo identity -> installSystemDropins (1911-2058: lock, classify all, publish stale ones, then activations chosen by three local bools unitChanged/oomdChanged/sysctlChanged, failures collected and joined) -> enable-linger -> re-exec user leg -> report 'partial /etc installation' if any activation failed.
- State lives in: Files under /etc; kernel sysctl value; systemd-oomd unit state; logind linger flag; env AIRA_INSTALL_REEXEC=1 marks 'I am the re-exec'd user leg' (install.go:1452). Health is one bool: systemDropinsHealthy = all files byte-current AND sysctl live AND oomd active (install.go:2073-2113).
- Writers: install.go:1911-2058 only. Status reads at 2549-2553; user-leg summary at 1463-1474.
- Validation: Partial failure is handled (errors.Join) but not represented: after a failed activation the files are 'current' on the next run, so the activation is retried only where a separate live probe exists (sysctl value, oomd active); a failed `systemctl daemon-reload` for a changed unit drop-in is NOT retried next run because unitChanged is then false. Status collapses every cause into one line (install.go:2552), which the review observed red on this box because of a one-comment-line difference in a sysctl file.
- Crash or restart: Crash between publish and activation: files current, activation not done; next run skips the reload (see above), does redo sysctl/oomd only if their live probes fail.
- Tests: oomd_delegation_test.go (21 tests) covers publish, partial failure and activation ordering through fakes; no test for 'reload failed last time, is it retried' (by names; not opened).
- Overlaps: M5 (delegation drop-in). Linger is reported by three separate code paths: lingerReport (2155), statusDaemonFacet (2665-2671), and the enable call sites (865, 1454).
- Hierarchy: Sibling of the user leg under M1; contains per-file M3.
- Explains findings: `install-release/etc-policy-not-portable-status-lumped`, `watchdog-killers/oomd-kills-agent-sessions`, `install-release/no-uninstall`, `install-release/reexec-flag-forwarding-by-hand`, `capability-product/no-health-verdict`
- Should be: **make-explicit**. Three independent facets (delegation drop-in, inotify sysctl, oomd policy), each a (file artifact state, live-applied state) pair from the shared helper, each with its own status line and 'not applicable' when systemd-oomd does not exist. Activation is decided from 'live != desired', never from 'I changed the file this run'. Whether the oomd policy should be installed at all is the review's critical finding and is a product decision above this machine.

### install/7: M7 Daemon service currency (settings and build declared vs running)

- Governs: Whether the running aira-daemon.service process is running the build and the settings that the install just declared, and therefore whether install must restart the shared daemon.
- Today: implicit; spans packages: yes
- States: no managed unit (first install); unit present, running, current; unit text changed this run; unit unchanged, running binary differs from ExecStart binary; unit unchanged, CPU-slots ratio differs from record; binary comparison unevaluated (treated as stale); settings declared but not applied (unit published, restart did not happen); daemon not reachable after start
- Transitions: Desired settings: resolveDaemonModes (install.go:689-817) = explicit flag > value parsed back from the installed unit text > default, run twice (before and under the lock, 1165 and 1267-1283). Restart: if daemonPresent && daemonChanged -> restart (1422-1426); else if binary stale (binary_stale.go:33) or ratio stale (mode.go:479) -> restart (1427-1451); first install -> stop any incumbent, enable --now (1384-1416). Then waitDaemonReachable (2400) requires ActiveState/SubState and MainPID == lock PID.
- State lives in: Seven daemon settings as Environment= lines in the daemon unit file, read back by regex (installedEnvironmentValue, install.go:124-150) — the unit file doubles as the settings store. CPU ratio in install-mode.json and, for the running process, in the daemon lock file (daemon.LockInfo.CPUSlotsPerCore, internal/daemon/paths.go:456-488). Running build = /proc/<MainPID>/exe bytes. 'Changed this run' = a local bool.
- Writers: install.go:1402 (unit), mode.go:435 (record), internal/daemon/paths.go:488 (lock info, daemon package), systemctl restart at install.go:1424 and 1447. Readers: status reportDaemonMode (install.go:639-662), reportCPUSlotsPerCoreStatus (mode.go:495), cmd/aira/dispatcher.go:1131 (tells the user to restart by hand).
- Validation: No. 'Declared but not applied' is unrepresentable: restart is keyed on daemonChanged from this run's publish, so if the publish succeeded and the restart (or the preceding reload/enable) failed, the next run sees an unchanged file and an identical binary and does not restart; the daemon keeps the old settings. Status then reads settings from `systemctl show -p Environment` (install.go:2644), which reports the loaded unit rather than the running process's environment (assumption about systemctl, not measured), so it would show the new value as live. The settings list is hand-enumerated in five places (flags, resolve, under-lock compare 1273-1276, render with 11 positional parameters 1765, status 2645-2655).
- Crash or restart: As above: a crash between publishing the daemon unit and restarting leaves old process + new unit, and nothing later detects it except for the two facts that have a live probe (binary bytes, CPU ratio). A restart also drops queued admissions and running suites on a protocol bump (other area's finding).
- Tests: binary_stale_test.go (8), daemon_service_test.go (14), cpu_slots_per_core_test.go (9), small_lane_test.go (4), install_test.go:123. No test for a lost restart after a failed first attempt (searched by name only).
- Overlaps: M9 (version skew) answers 'is the daemon older than me' a different way (protocol number, VCS revision), and the dispatcher's remedy text still says install does not restart for a new binary (cmd/aira/dispatcher.go:1133-1138) while install.go:1427-1451 does. M2's record carries the ratio that the lock file also carries. M8 decides whether this daemon is the managed one at all.
- Hierarchy: Child of M1 (SwitchDaemon step). Contains nothing; calls the daemon's status API.
- Explains findings: `daemon-lifecycle/build-skew-invisible-without-proto-bump`, `daemon-lifecycle/stale-version-and-ardr-docs`, `daemon-lifecycle/global-proto-exact-match-kills-queued-and-suites`, `install-release/reexec-flag-forwarding-by-hand`, `install-release/live-limit-verify-blocks-daemon-upgrade`, `tui-top-board/top-version-skew-invisible`
- Should be: **derive**. Store desired daemon settings in one record (extend install-mode.json: mode, limits, the seven settings, ratio, overcommit acceptance, ceiling source) driven by one table of {flag, key, default, validate}; render the unit from it. Have the daemon report its effective settings and build id in its hello/version reply. 'Restart needed' = running(effective settings, build) != desired, computed from observation each run. That deletes: regex read-back of the unit, the under-lock second resolve, the daemonChanged-keyed restart, the /proc exe byte compare, the lock-file ratio field, and the per-setting status code. The restart itself stays an explicit, announced step because the daemon is shared.

### install/8: M8 Daemon authority (managed service vs ad-hoc daemon)

- Governs: Which process is allowed to serve a given state directory: the enabled aira-daemon.service, or a daemon a client forked for itself; and what a client may do to it (start, stop, replace).
- Today: implicit; spans packages: yes
- States: no daemon; ad-hoc daemon (client-forked) running; managed service enabled, same state and same socket; managed service enabled, same state, different socket (unreachable from this caller); managed service exists but probe unevaluated (reads as 'not managed'); lock held but record from another boot / legacy lock only
- Transitions: Decided at each call site from probes: `aira daemon serve` defers to the service unless AIRA_DAEMON_MANAGED is set (cmd/aira/daemon_command.go:37-60); `daemon stop` refuses when the service owns the state (:95-98); client spawn refuses on socket divergence (cmd/aira/dispatcher.go:96-110); replaceOlderDaemon stops an ad-hoc daemon but refuses for the managed one (dispatcher.go:1131-1155); install displaces an incumbent only when no managed unit exists (install.go:1384-1401).
- State lives in: `systemctl --user is-enabled` result, the unit's FragmentPath and baked XDG_STATE_HOME, the user manager's XDG_RUNTIME_DIR, env AIRA_DAEMON_MANAGED and INVOCATION_ID, the state lock file and legacy runtime lock (internal/daemon/paths.go:525-541), socket connectability.
- Writers: No single writer. Deciders: internal/daemon/service.go:85-135 (probes), cmd/aira/daemon_command.go, cmd/aira/dispatcher.go, internal/install/install.go:1384, internal/install/mode.go (shim/direct spawn). Three packages.
- Validation: Each site re-derives the answer; 'unevaluated' collapses to false (ServiceIdentityMatches returns plain false), which the code itself records as an accepted gap that can bounce the shared daemon (dispatcher.go:1118-1130). StatusInfo is two booleans (Running, Ready) giving four combinations, of which Running=false/Ready=true (socket answers, lock record unreadable) is representable and handled differently per caller.
- Crash or restart: A daemon that dies leaves a lock record; Running requires the flock to be held and the boot id to match, so stale records are ignored. Restart=always on the unit brings the managed daemon back.
- Tests: cmd/aira/daemon_service_test.go (9), one_daemon_per_state*_test.go (three files), internal/install/daemon_service_test.go (14): scenario tests for each call site; no single table of authority states.
- Overlaps: The daemon-lifecycle area's process machine (starting/serving/draining) and M7. 'Is the daemon running' is recorded by the lock file, the socket, systemd ActiveState/SubState and MainPID, and install compares all of them (install.go:2369-2398).
- Hierarchy: Belongs under the daemon lifecycle machine (other area); M1 and M9 should call it through one function.
- Explains findings: `daemon-lifecycle/lock-probe-steals-startup-lock`, `daemon-lifecycle/test-seams-in-production-struct`, `daemon-lifecycle/stale-version-and-ardr-docs`
- Should be: **make-explicit**. One function in internal/daemon returning a typed `Authority` (none, adhoc, managed-reachable, managed-unreachable, unevaluated) with the evidence; every call site switches on it. 'unevaluated' must be its own value so the stop-on-doubt path can refuse instead of bouncing the shared daemon.

### install/9: M9 Client/daemon version skew

- Governs: Whether the process making a request and the daemon serving it are compatible, and who is the stale side.
- Today: implicit; spans packages: yes
- States: same protocol, same build; same protocol, different build (invisible in normal use); daemon older (protocol lower); client older (protocol lower; e.g. long-lived MCP server or suite broker); daemon lacks a verb/field (guessed from an unrelated error code); unevaluated (unstamped worktree build, daemon unreachable)
- Transitions: Enter skew by: copying a new binary without restarting the daemon; restarting the daemon under long-lived clients; a failed install (M1). Leave by daemon restart or client restart. Detection: exact protocol match refusal in the daemon (internal/daemon/server.go:954-957 per the review; not opened here), client handling in exchangeWithReplacement (cmd/aira/dispatcher.go:741-764), runner admission treating the refusal as terminal (internal/runner/admission_linux.go:99 and the client paths at 381/926/956/1003), worker-admit classification (internal/runner/worker_admit_client_linux.go:433-437), explicit `aira version` compare (cmd/aira/version.go, buildid.NewReport), per-verb guess withOldDaemonManagementHint (dispatcher.go:803-816).
- State lives in: Two compiled constants that must be equal: daemon.ProtocolVersion (internal/daemon/protocol.go:228) and runner.DaemonProtocolVersion (internal/runner/admission_linux.go:99); the Proto field on a mismatch reply; VCS stamps in each binary (internal/buildid). Nothing persists the result.
- Writers: Not written; decided in cmd/aira/dispatcher.go, cmd/aira/version.go, cmd/aira/mcp.go (buildid use at :607 per the review), internal/runner/admission_linux.go, internal/runner/worker_admit_client_linux.go, internal/daemon/server.go. Three packages, at least six files.
- Validation: Each client path classifies the mismatch itself and reacts differently: the CLI dispatcher tries to replace an older ad-hoc daemon, refuses for the managed one, appends a hint when the daemon is newer; the runner refuses to launch; the worker client marks the suite unevaluated; three confine verbs guess. 'Same protocol, different build' has no detection outside the explicit version verb.
- Crash or restart: Not applicable (derived per exchange). During M14's window between binary copy and daemon restart every new client is in 'daemon older'.
- Tests: cmd/aira/version_test.go (6), internal/buildid/buildid_test.go (5), a pin test that the two constants are equal (TestRunnerDaemonProtocolVersionMatchesTheDaemon, named in the review; not opened). Dispatcher replacement paths tested in dispatcher tests (not opened).
- Overlaps: M7 (install's binary-bytes comparison answers 'is the daemon stale' a third way) and M10.
- Hierarchy: Should be a leaf value produced once per connection and consumed by dispatcher, runner, MCP, top and install.
- Explains findings: `daemon-lifecycle/global-proto-exact-match-kills-queued-and-suites`, `daemon-lifecycle/build-skew-invisible-without-proto-bump`, `install-release/version-has-no-tag-or-protocol`, `tui-top-board/top-version-skew-invisible`, `daemon-lifecycle/stale-version-and-ardr-docs`, `install-release/make-install-skew-window-and-swallowed-failure`
- Should be: **make-explicit**. One `Skew` value (compatible, compatible-build-differs, daemon-older, client-older, unevaluated) computed in one place from a hello reply carrying the daemon's protocol and build id, with one policy table mapping (skew, caller kind) to action (proceed, proceed-with-one-warning, refuse-with-remedy). Deletes the per-verb hint and the divergent classifications. Compatibility ranges per verb family (the review's proposal) are a daemon-side decision that plugs into the same value.

### install/10: M10 Build identity

- Governs: What commit a binary was built from, and whether that is known.
- Today: explicit-clean; spans packages: no
- States: established; established but modified tree; unevaluated (with reason)
- Transitions: None at run time; computed once from debug.ReadBuildInfo (internal/buildid/buildid.go, Current/identityFrom). Report.Diverged is true only when both sides are established and revisions differ.
- State lives in: The binary's embedded VCS settings; `Identity` value type.
- Writers: internal/buildid/buildid.go only. Readers: cmd/aira/version.go, cmd/aira/mcp.go, cmd/aira/dispatcher.go, internal/daemon/server.go (version verb).
- Validation: Yes: unevaluated is a distinct value with a reason, never an empty string treated as equal. A worktree development build is always unevaluated, so skew between a dev client and the daemon cannot be established.
- Crash or restart: Not applicable.
- Tests: internal/buildid/buildid_test.go (5 tests) directly on identityFrom and the report.
- Overlaps: M7's byte comparison of /proc/<pid>/exe against the ExecStart file is a second notion of 'same build' used only by install.
- Hierarchy: Leaf used by M9 and M7.
- Explains findings: `install-release/version-has-no-tag-or-protocol`
- Should be: **keep**. Keep as is; add the protocol number and a build-supplied tag to the identity so M9 and M7 can both derive from it, and so install no longer needs the byte comparison once the daemon reports its identity.

### install/11: M11 Board hook install state (per harness)

- Governs: For each of four coding harnesses (claude, agy, codex, opencode): whether aira's post-turn notification hook is installed in that harness's config, intact, and pointing at an existing binary.
- Today: explicit-leaky; spans packages: no
- States: absent; ok; modified (altered, duplicated, missing while recorded, present while unrecorded, manifest unreadable); binary: ok / absent; harness-side enablement unknown (e.g. codex hooks feature off / untrusted)
- Transitions: install: preflight all targets, then write each harness, then save manifest (internal/install/board_hooks.go:165-227). remove: `--board-hooks=off` prunes managed entries and deletes the manifest (:290-345). status: recomputed per harness (:348-411; JSON merge variant board_hooks_json.go:128-170; plugin variants board_hooks_plugins.go:296 and :509).
- State lives in: Manifest board-hooks.json under the aira config dir with a per-harness record {Kind, Path, Command, SHA256, Files, Binary, Installed bool}; the harness's own config file or plugin directory; an agy marker file; the binary path baked into the hook command.
- Writers: internal/install/board_hooks.go, board_hooks_json.go, board_hooks_plugins.go (one package, three files, about 1,790 lines).
- Validation: State is a bare string in boardHookStatus (board_hooks.go:58-62) produced by three separate status functions. The manifest carries both map-key presence ('tracked') and an Installed bool, giving tracked-but-not-installed as a representable, undefined combination. 'modified' covers five different causes. Whether the harness will actually run the hook (codex features flag, trust prompt) is only a printed warning (board_hooks_json.go:477-493), not a state.
- Crash or restart: Harness files are written one by one and the manifest only at the end (board_hooks.go:206-225). A crash or a later harness failing leaves earlier harnesses with a live hook and no manifest record, which status then reports as 'modified: present without manifest record'; a re-run repairs it.
- Tests: internal/install/board_hooks_test.go (18 tests): install, idempotence, removal, re-exec flag survival; status strings checked through output (by names; not opened).
- Overlaps: M12 is the same machine for a different artifact (marker + per-file hashes + binary path + absent/ok/modified). M3 is the same idea for unit files. The hook's runtime behaviour (watermark file, continuation guard in cmd/aira/msg_hook_check.go) is a separate board-area machine not analysed here.
- Hierarchy: Extra under M1; independent of the daemon.
- Explains findings: `simplify-challenge/messageboard-scope`, `install-release/install-size-and-minimum`, `security/board-hook-injects-peer-text`, `mcp-skill-msg/hook-lost-wakeup`, `install-release/no-uninstall`
- Should be: **merge**. Merge with M12 and M13 onto the shared artifact state from M3: one record schema (path, kind, content hash, binary) and one classify function giving absent / current / stale / modified-by-user / foreign / unevaluated, with the cause as data. Write the manifest record before or with each harness write so no crash point yields 'live but unrecorded'. The review's simplify finding questions whether four harness installers should exist at all; that decision comes first.

### install/12: M12 Claude usage mod install state

- Governs: Whether the aira-usage Claude Code mod directory is installed, intact, and pointing at an existing aira binary.
- Today: implicit; spans packages: no
- States: absent; absent (directory exists without aira marker; not managed); ok; modified (marker unreadable, file bytes differ, file missing); unevaluated; binary ok / absent
- Transitions: `--claude-usage-mod` installs (internal/install/claude_usage_mod.go:137-215: check targets, write each file, write marker); `=off` removes only marked files (:300-380); status recomputed at :386-465.
- State lives in: The mod directory under the Claude config root, a marker file with per-file SHA-256 and the binary path (claudeModMarker, :51).
- Writers: internal/install/claude_usage_mod.go only.
- Validation: No state type; status is a chain of early-return log lines. 'absent' is reported for three different situations including a foreign directory.
- Crash or restart: Files written individually (atomicWriteFile :281) then the marker; a crash before the marker leaves files with no marker, reported as 'absent (exists without an aira marker; not managed)' and, on the next install, subject to the foreign-target checks at :217.
- Tests: internal/install/claude_usage_mod_test.go (23 tests) plus the Makefile claude-mod-check target (Makefile:124-160, reports UNEVALUATED without the claude CLI).
- Overlaps: M11 (same pattern; the agy plugin code at board_hooks_plugins.go:29-160 is a near copy of the marker scheme).
- Hierarchy: Extra under M1.
- Explains findings: `install-release/install-size-and-minimum`, `install-release/no-uninstall`
- Should be: **merge**. Same shared artifact machine as M11; this file reduces to a list of embedded files and a target directory.

### install/13: M13 Skill targets and install registry (and the missing MCP registration)

- Governs: Which directories hold an installed SKILL.md that install must keep current, which projects are registered, and (not implemented) whether the MCP server is registered with any harness.
- Today: implicit; spans packages: yes
- States: skill target: unrecorded; recorded and present; recorded but directory missing (skipped, kept in registry forever); present but differs from shipped (refused without --force on manual install; overwritten unconditionally on refresh); registry unreadable (warning, refresh silently skipped); MCP: no state exists
- Transitions: `aira skill install <dir>` writes two files non-atomically then records the target (cmd/aira/skill.go:58-107; a recording failure is only a warning). Every `aira install` rewrites every recorded target (internal/install/registry.go:215-281).
- State lives in: installs.json under the aira config dir (InstallsRegistry, registry.go:22-43: Dir, SHA256, UpdatedAt) and the SKILL.md / aira.skill.json files in each target.
- Writers: cmd/aira/skill.go:98 (files, os.WriteFile) and internal/install/registry.go:96-136, :244-281 (registry and refresh). Two packages write the same files with different rules.
- Validation: No. The recorded SHA256 is written but never compared with the file on disk (registry.go:244-281 writes regardless), so 'user edited the skill' is not detected on refresh while the manual path refuses to overwrite without --force: two writers, opposite policies. A missing target is never pruned. The registry read-modify-write has no lock.
- Crash or restart: Manual install can leave SKILL.md new and the manifest old (two plain writes). Refresh is atomic per file; the registry is saved once at the end, so a crash leaves files updated and hashes stale, with no consequence because the hash is unused.
- Tests: cmd/aira/skill_test.go, internal/install/registry_test.go (1 test).
- Overlaps: M11/M12/M3 (fourth copy of 'file we wrote plus a hash record').
- Hierarchy: Extra under M1.
- Explains findings: `install-release/mcp-not-installed`, `capability-product/skill-guide-size`, `mcp-skill-msg/skill-md-129kb`, `install-release/install-runs-unconfined-intel-sync`, `install-release/no-uninstall`
- Should be: **merge**. Use the shared artifact machine: one writer (the install package) with one overwrite policy, the hash actually compared (current / stale / modified-by-user), missing targets pruned or reported. If MCP registration is wanted it becomes one more artifact row rather than a new mechanism. Project sync on install is a side effect that does not belong to an install state at all.

### install/14: M14 Binary placement and the shell-side installer (install.sh / Makefile)

- Governs: Getting the new aira binary (and the companion binary and its unit) onto the box before `aira install` runs.
- Today: implicit; spans packages: yes
- States: built in repo; client binary replaced in PATH (old daemon still running: skew window); companion built or build failed (failure ignored); companion unit rewritten and restarted unconditionally; `aira install` run (enters M1)
- Transitions: install.sh:1-32 execs `make install` or `make install-no-intel`; Makefile:262-269: install-aira (Makefile:187-189, `install -m 0755` in place, not a rename) -> optional companion build and unit (Makefile:194-226; one shell line joined with `;`, so a failed build does not fail the recipe) -> `$(BINDIR)/aira install`.
- State lives in: Files in the bin directory, two unit files written by printf with no managed marker (Makefile:198-257), shell control flow.
- Writers: install.sh, Makefile (outside any Go package); ExecStart in the Go-managed units is then rendered from os.Executable of whatever binary ran (install.go:1167-1174), so 'which binary is installed' is decided here and merely observed there.
- Validation: No. No previous binary is kept; the placed binary is not checked against the daemon before the long companion build; the units written here are invisible to `aira install --status`.
- Crash or restart: Interrupt after the copy and before `aira install`: new client, old daemon, until someone runs install again (the review measured about 74 s for the normal case). A failed `aira install` (M1/M4) leaves the same state indefinitely.
- Tests: None for the sequence. internal/install has tests of Makefile fragments (makefile_fmt_scope_test.go) and git hooks, not of install ordering.
- Overlaps: M1 (two installers), M3 (a second unit writer with no marker), M9 (creates the skew state).
- Hierarchy: Should be absorbed as the Place step of M1.
- Explains findings: `install-release/make-install-skew-window-and-swallowed-failure`, `install-release/install-is-two-installers`, `deps-portability/rust-second-toolchain-ungated`, `install-release/release-ungated-unsigned-incomplete`
- Should be: **merge**. Merge into M1: the Makefile only builds; `aira install` run from the freshly built binary copies itself to the fixed location by rename as its first acting step, immediately followed by the daemon switch. The two printf units either become embedded managed artifacts under M3 or leave `make install`.

Left out by the reader: Not analysed as separate machines: (1) capability probe (internal/install/capability.go) - a pure classification feeding M2, with string-prefix states 'unreachable: ...' / 'unusable: ...' that should become typed. (2) Overcommit acceptance with a coexisting capped whale.slice (a marker line in the slice unit, install.go:1840-1847 and status 2579-2596) - a two-value fact stored in unit text; belongs in the desired-config record. (3) Ceiling source (--ci snapshot vs static, install.go:1539-1617) - same. (4) The install lock files (.aira-install.lock in the user unit dir and /etc/systemd) - plain mutual exclusion; note that limits are computed before the lock (the code records this as an accepted gap at install.go:1259-1264). (5) sudo re-exec handshake (AIRA_INSTALL_REEXEC env, install.go:938-1030) - folded into M6. (6) Git hooks and the `make ci` pass marker (.githooks/ci-pass, Makefile:163-165) - a small 'tree passed CI on this machine' record, developer tooling, not opened beyond its header. (7) The board hook's runtime state (watermark and continuation guard, cmd/aira/msg_hook_check.go) - message-board area. (8) The daemon process lifecycle and lock/boot-id record (internal/daemon/paths.go) - daemon area; only its authority aspect is covered as M8. (9) Companion intel binary, its service, the Ollama service and project sync on install - excluded by the brief; mentioned only as the second unit writer in the Makefile. (10) Release workflow states. Limits of this study: read-only; no install, status or systemctl command was run, so every 'live' value quoted comes from the review file, not from my own observation; server.go:954-957 and mcp.go:607 are cited from the review, not opened; test coverage statements are from test names and counts, not from reading test bodies; the statement that `systemctl show -p Environment` reports the loaded unit rather than the running process is an assumption, not measured; the lost-restart case in M7 is derived from reading install.go:1402-1451 and was not reproduced.

## tui

Intended stack for this area, as the reader saw it: Per surface, one root and strictly nested children; nothing below the daemon line is re-decided in the UI.

AUTHORITIES OUTSIDE THIS AREA (UI only renders them): the job machine (queued -> admitted -> running -> ended, detached or not) and the lease machine each export ONE phase enum on their listing record plus one phase->word function; `--list`, top, board and overview all call that function.

SHARED SHELL (one small file each, package-local or a ui sub-package):
1. AppSession lifecycle: Starting -> Running -> Stopping(reason: quit | hop(target) | signal | error) -> Stopped. One instance per process hop.
2. Loader (generic, keyed): NeverLoaded -> Loading -> Ready -> Refreshing -> Stale(last-good, code) / Failed(code); owns generation or sequence, in-flight, trailing-refetch and timer-armed. Instances: every panel/view, board card detail, board search, top log tail, (humanize if kept).
3. LongPollClient: Init -> Exchanging -> Backoff -> Done, with cursor and fatal-code predicate; shared with `aira watch` and msg wait (the existing WaitClientSM shape).
4. Modal: one enum per app saying which overlay owns the keyboard; pages and focus are rendered from it.
5. Action: Collecting(Picker | Form) -> Confirming(policy: none | confirm | typed-id | arm-then-confirm) -> Dispatching(request id) -> Done(applied | rejected | unknown). One per-verb table gives value source, confirm policy and steal policy.

APPS (each its own state struct and key map):
- top: AppSession > { Loader(confine list) > Follow/Frozen ; Modal{None, Filter, Picker, Form, Confirm, Result} > Action ; DetailPane{Closed, Inspector, LogTail} > Loader(log) }.
- board: AppSession > { LongPollClient ; Loader(board) ; Screen{Columns, Detail, SearchInput, SearchResults} > Loader(detail), Loader(search) }.
- overview: AppSession > { Loader(list), Loader(jobs, 1 Hz), Loader(card) per project ; Screen{Table, SearchInput} }.
- dashboard (`aira tui`): delete (owner decision); if kept it is AppSession > { LongPollClient ; Loader per tab ; Modal > Action } and the execute launcher is one Action effect.

Counts today for the same flows: 5 hand-written async loaders (panels, board detail, board search, humanize, top log tail), 3 collect/confirm/run flows (palette form, inline action, execute launcher) plus 3 confirmation styles, 2 modal-stack implementations (dashboard/top vs board), 3 long-poll reconnect loops in cmd/aira (watch.go, tui_executor.go, msg_wait_client_sm.go), 3-4 derivations of job-live wording and 2 of lease state.

### tui/1: PanelFetch (per-view load/refresh)

- Governs: One data view (tickets, ready, leases, findings, insights, events, top, board, overview, overview-jobs, overview-card:<root>): whether its data is loading, shown, failed, and whether a fetch is in flight / a trailing refetch is owed / a timer refresh is pending.
- Today: explicit-leaky; spans packages: no
- States: Status: loading | ready | error (panelStatus, tui_controller.go:46-52); x InFlight bool + InFlightGeneration; x Dirty bool (trailing refetch owed); x PendingRefresh[view] bool (debounce/poll timer armed; lives OUTSIDE panelState in tuiState.PendingRefresh); effective product: idle-ready, idle-error, fetching, fetching+dirty, timer-armed, never-fetched
- Transitions: request (key r, palette result, execute resume, watch batch, timer due, activate top) -> Generation++, InFlight, Status=loading [requestPanelRefresh tui_controller.go:423-436]; request while InFlight -> Dirty; fetch result with matching generation -> ready|error, then Dirty -> re-request [onTUIFetchResult :646-781]; stale generation -> dropped; watch event -> PendingRefresh + cmdScheduleRefresh (250 ms) [:830-861]; top result -> PendingRefresh + 1 s reschedule [:776-779]; overview-jobs likewise [:690-692]; refresh-due -> delete PendingRefresh, request [:863-870].
- State lives in: tuiState.Panels map[tuiView]panelState and tuiState.PendingRefresh map (process memory only); Generation echoed through tuiCmd/tuiJob/fetchResult.
- Writers: cmd/aira/tui_controller.go:226,433,549,660-778 (five per-view branches inside onTUIFetchResult each set Status by hand); cmd/aira/tui.go:451-452 (applyAsync deletes PendingRefresh itself, duplicating onTUIRefreshDue :865), tui.go:464-466 (runtime sets Panels[viewEvents] to error directly). 2 files, 1 package.
- Validation: No. panelStatus is an exported-field string any code assigns. Representable illegal states: InFlight with Status=ready (tui_controller.go:733-734 sets ready while paused and a fetch may be re-requested); Status=ready after a failed fetch (overview-jobs :687 and overview-card :703 always set panelReady, the failure is stored elsewhere); the events panel starts loading (:226) and no code ever sets it ready, and after one watch error (tui.go:465) nothing resets it, so its footer says 'loading…' or 'ERROR <code>' for the life of the process (grep of viewEvents: only writer is tui.go:464-466).
- Crash or restart: In-memory only; lost on exit, rebuilt by run() (tui.go:175-186). A fetch whose worker is cancelled leaves InFlight true, harmless because ctx cancel ends the app. Daemon restart mid-fetch -> error result -> top table blanked (see TopLiveView).
- Tests: Transition-level but partial: tui_controller_test.go:130 (dirty trailing fetch), :152 (late result), :186 (watch coalescing); no test enumerates Status x InFlight x Dirty x PendingRefresh, none covers events-panel status.
- Overlaps: BoardDataFreshness (HasData/Stale/ErrorCode records the same success/failure for viewBoard and viewOverview, tui_controller.go:660-668, 710-718); overviewCardData.Loaded/Code and overviewState.Jobs error row record it for card and jobs views; TopLiveView.lastSnapshot/PausedSnapshot records 'have last-good data' for top.
- Hierarchy: Child of the app/session machine; parent of nothing. Should be the single per-view loader that BoardDataFreshness, card data and top last-good are states of.
- Explains findings: `tui-top-board/runtime-god-struct-and-thin-face`, `tui-top-board/top-poll-cost-and-tmux-fork`
- Should be: **make-explicit**. One loader machine per view in one file: states NeverLoaded, Loading(first), Ready, Refreshing(last-good shown), Failed(no data), Stale(last-good + error code); events Request, Result(gen, ok|code), TimerDue, Invalidate. InFlight/Dirty/PendingRefresh/HasData/Stale/ErrorCode become its fields, written only by its transition methods. onTUIFetchResult shrinks to: loader.Result(...) then a per-view 'apply payload' callback. Events view either gets its own connection-fed status from WatchConnection or stops using panelStatus.

### tui/2: BoardDataFreshness (HasData/Stale/ErrorCode triples)

- Governs: Whether the board, the overview list and each overview card are showing nothing, live data, or last-good data under an error.
- Today: implicit; spans packages: no
- States: board/overview: !HasData & !Stale (first load) | HasData & !Stale (live) | HasData & Stale+ErrorCode (last-good) | !HasData & Stale+ErrorCode (unavailable); overview card: absent from Data map (not fetched) | Loaded | Loaded+Ejected | Loaded+Code | Loaded+LeaseCode | Loaded+Stale; overview project card.State string: "available" | "unavailable"+StateCode
- Transitions: boardApplyModel -> HasData, !Stale (tui_board_controller.go:95-106); boardApplyError -> Stale+code (:130-133); overviewApplyList / overviewApplyError same pair (tui_board_overview_controller.go:60-76, 115-118); overviewApplyCard builds the card record from result code strings (:83-113); map-entry presence decides overviewCardNeedsFetch (:128-134).
- State lives in: boardState.{HasData,Stale,ErrorCode,WatchError}, overviewState.{HasData,Stale,ErrorCode,Data map presence}, overviewCard.State string, overviewCardData bools; process memory.
- Writers: cmd/aira/tui_board_controller.go:96,131; cmd/aira/tui_board_overview_controller.go:62,116,83-113; cmd/aira/tui_board_overview_viewmodel.go (card.State strings); cmd/aira/tui.go:462 (WatchError). 4 files, 1 package.
- Validation: No; plain bool/string fields. Illegal combos representable: Stale without ErrorCode, ErrorCode without Stale (banner only shows when both, tui_board.go:539), Ejected with Distribution set, Loaded=false entries.
- Crash or restart: Memory only. Daemon restart -> boardApplyError keeps last-good under a red banner; next successful fetch clears it.
- Tests: tui_board_controller_test.go and tui_board_overview_controller_test.go assert individual apply functions; no state-table test.
- Overlaps: PanelFetch.Status for the same views (set in the same branch, tui_controller.go:660-668 and 710-718, so the two are written side by side and can drift: overview-jobs and card views report panelReady while the error lives here). TopLiveView does the same job a third way for top (blank model on error).
- Hierarchy: Should be states of PanelFetch, not a sibling.
- Explains findings: `tui-top-board/runtime-god-struct-and-thin-face`
- Should be: **merge**. Merge into the PanelFetch loader (Ready / Stale-with-last-good / Failed). Card 'ejected' and 'identity mismatch' are payload verdicts, not load states: keep them as a typed enum on the card payload. Deletes HasData/Stale/ErrorCode from both structs and the divergent top behaviour.

### tui/3: Overlay/modal stack (dashboard and top)

- Governs: Which one of: dashboard, palette list, palette arg form, palette confirm, palette result, inline picker, inline mini-form, execute list, execute arg form, execute confirm, top filter input is on screen and owns the keyboard.
- Today: implicit; spans packages: no
- States: dashboard; palette-list; palette-form; palette-confirm; palette-dispatching (result page showing 'dispatching…'); palette-result; inline-picker; inline-miniform; execute-list; execute-form; execute-confirm; execute-running (terminal suspended); top-filter-input
- Transitions: Derived by if-chains, not stored: captureInput tests ExecuteOpen, then PaletteOpen, then PaletteConfirm!=nil, then PaletteDispatching, then Top.FilterInputOpen (tui.go:322-355); after a key it re-derives which page to show from InlineError, InlineAction!=nil, PaletteConfirm!=nil, InlineAction.Stage (tui.go:379-398; the same ladder is repeated at tui.go:1090-1098 and 1141-1152). Every top key handler repeats the guard '!PaletteOpen && !PaletteDispatching && !ExecuteOpen' (tui_controller.go:441,447,464-530: 11 copies).
- State lives in: Five places that must agree: tuiState booleans/pointers (PaletteOpen, PaletteConfirm, PaletteDispatching, PaletteDirect, InlineAction, InlineError, ExecuteOpen, ExecuteSelected, ExecuteConfirm, ExecuteRunning, Top.FilterInputOpen; tui_controller.go:107-136); tview page visibility in outerPages (tui.go:872-889); nil-ness of 12 widget/callback fields (paletteSubmit, paletteConfirmAction, executeCancelAction ... tui.go:77-90, reset at :831-841); tview focus; r.topFilterWasOpen edge detector (tui.go:60,1398-1412).
- Writers: cmd/aira/tui_controller.go (onPalette*, onTUIKey), cmd/aira/tui_inline.go (:111,:131-134,:322,:328,:405), cmd/aira/tui_execute.go (:56-61), cmd/aira/tui.go (runtime assigns r.state.PaletteOpen directly at :893,:1063,:1070, bypassing the reducer). 4 files, 1 package.
- Validation: No. Representable illegal states: PaletteOpen && ExecuteOpen; PaletteConfirm set with PaletteOpen false; InlineAction set with no page shown; page visible while state says dashboard (e.g. after dispatchTopAction clears PaletteOpen at tui_inline.go:134 the caller must remember to hide pages, tui.go:1095-1097). ':' and 'x' open the palette and launcher in `aira top`, where neither is meant to exist, because 'which app am I' is not part of the state the key handler consults (tui_controller.go:459-461, 527-530).
- Crash or restart: Memory only; a panic inside a tview callback kills the app (no recover except in the execute callback, tui.go:1303-1307).
- Tests: Incidental: tui_dialog_test.go and tui_smoke_test.go drive keys through a simulation screen; tui_dialog_test.go:555 pins ':' opening the palette inside top. No test of the mode set itself.
- Overlaps: PaletteAction, InlineAction and ExecuteLauncher each store part of 'which modal' as their own stage; BoardBrowse has its own separate modal implementation (second copy); tview pages are a third record.
- Hierarchy: Child of app session; parent of PaletteAction / InlineAction / ExecuteLauncher / TopKillArm / top filter.
- Explains findings: `tui-top-board/top-hidden-palette-reachable`, `tui-top-board/runtime-god-struct-and-thin-face`, `arch-layering/god-objects`
- Should be: **make-explicit**. One Screen/Modal enum per app with a single transition function; page visibility, focus and key routing are rendered FROM it (render sets pages; handlers never call ShowPage). Child flows are entered/left through it. Top gets only the modals it owns (filter, picker, mini-form, confirm, result), which removes ':' and 'x' from top by construction rather than by a guard.

### tui/4: PaletteAction (form -> confirm -> dispatch -> outcome)

- Governs: One user-initiated daemon verb from the palette or from an inline/top action: collecting it, confirming it, exactly-once dispatch, and classifying the outcome.
- Today: implicit; spans packages: no
- States: idle; confirm-pending (PaletteConfirm != nil; destructive variant gated on TypedID == ConfirmIDTarget, or blocked with ConfirmBlockedReason); dispatching (PaletteDispatching, with PaletteDispatchedVerb, PaletteDirect); result: applied | rejected | outcome-unknown (paletteOutcome)
- Transitions: submit read verb -> dispatch immediately WITHOUT setting PaletteDispatching (tui_controller.go:334-336); submit mutate -> confirm-pending (:349-353); confirm -> dispatching (:371-382); cancel -> idle unless dispatching (:384-390); result -> idle + refresh views unless rejected (:396-421); top direct action -> dispatching with PaletteDirect (tui_inline.go:123-137).
- State lives in: tuiState.PaletteConfirm (pointer), PaletteDispatching, PaletteDispatchedVerb, PaletteDirect; the in-flight request lives in the executor queue/jobs channel (tui_executor.go:95-98).
- Writers: cmd/aira/tui_controller.go:328-421; cmd/aira/tui_inline.go:109-137 (setTopConfirm and dispatchTopAction write the same fields); cmd/aira/tui.go:474-481 reads PaletteDirect before the reducer clears it. 3 files, 1 package.
- Validation: Guards only (early returns on PaletteDispatching). Read verbs dispatch with no dispatching state, so onPaletteResult drops their result (:398-400 returns when !PaletteDispatching) and two reads can be in flight; there is no request id, so a result is matched to 'the' dispatch only by the single boolean. PaletteDirect is a second meaning on the same flag set (silent success vs dialog).
- Crash or restart: If the TUI dies after send, the daemon applies the verb and the user never sees the outcome; classification 'outcome-unknown' exists for transport loss (tui_executor.go:342-374) but nothing is persisted. Daemon restart mid-dispatch -> outcome-unknown, views refreshed.
- Tests: Transition-level for the main path: tui_controller_test.go:12,34,60,89; tui_executor_test.go:30,149 (classification). Read-verb path and PaletteDirect matching are not tested as transitions.
- Overlaps: InlineAction.Stage=Confirm duplicates 'confirm-pending' (tui_inline.go:430 sets the stage while PaletteConfirm holds the real state); ExecuteLauncher is a parallel implementation of the same collect/confirm/run shape; daemon-side verb result is the authority for the outcome (no overlap, correctly classified).
- Hierarchy: Child of the modal stack; uses the executor; called by InlineAction and top direct actions.
- Explains findings: `tui-top-board/top-mutation-policy-inconsistent`, `tui-top-board/top-selection-by-row-index`, `arch-layering/verb-routing-in-five-places`
- Should be: **make-explicit**. One 'Action' machine: Collecting(args) -> Confirming(policy) -> Dispatching(requestID) -> Done(outcome). Confirmation policy (none / confirm / typed-id) and steal policy are inputs chosen in one table per verb, not three code paths. Every dispatch, including reads and direct top actions, passes through Dispatching with an id so results are matched and every applied action yields a receipt line.

### tui/5: InlineAction (inlineStage)

- Governs: A row-anchored quick action (ticket status/hold/severity, finding disposition, lease claim/release/heartbeat, top front/resize/tier/kill): value collection before it joins the palette confirm.
- Today: explicit-leaky; spans packages: no
- States: none (InlineAction == nil); picker (inlineStagePicker); mini-form (inlineStageMiniForm); confirm (inlineStageConfirm); error (InlineError != "", usually with InlineAction nil); zero Stage (pending created at tui_inline.go:293-296 before any stage is assigned)
- Transitions: key -> start: enum -> picker; resize -> mini-form; fixed/toggle -> submit -> confirm (tui_inline.go:275-359); pick -> mini-form (finding waived) | submit | tier direct dispatch (:361-380); mini-form submit -> submit | resize direct dispatch (:382-400); cancel -> none (:402-408); palette result -> none (tui_controller.go:403).
- State lives in: tuiState.InlineAction *inlineActionState (Stage, Values, Options, FormArgs, lease token snapshot) and tuiState.InlineError; process memory.
- Writers: cmd/aira/tui_inline.go (Stage assigned at :190,:324,:347,:376,:430 by plain field writes); cmd/aira/tui_controller.go:388,403 (cleared by palette handlers); cmd/aira/tui.go:893 (runtime clears it directly). 3 files, 1 package.
- Validation: Partly: pick and mini-form submit check the current stage (:364,:385). Stage is otherwise set by assignment; three top verbs leave the machine sideways (topFrontDispatch :150, topTierDispatch :215, topResizeDispatch :226 jump straight to dispatch with no confirm stage), and kill enters at Confirm from outside (:188-191). Zero stage is representable.
- Crash or restart: Memory only. Captured lease token/version snapshot can be stale by the time of confirm; the daemon CAS is the authority.
- Tests: tui_inline_test.go (10 tests) cover flows per verb; tui_top_front_test.go, tui_top_resize_test.go cover the bypass paths. No test of illegal stage changes.
- Overlaps: PaletteAction (confirm stage held twice); palette arg form (tui.go:897-945) is a second implementation of 'collect args for a verb'; execute arg form a third. Row.Queued / row kind checks re-read job phase from the row snapshot (see JobRowProjection).
- Hierarchy: Child of the modal stack; feeds PaletteAction.
- Explains findings: `tui-top-board/top-mutation-policy-inconsistent`, `tui-top-board/top-selection-by-row-index`, `tui-top-board/tui-dashboard-vestigial`
- Should be: **merge**. Merge into the single Action machine as its Collecting sub-states (Picker, Form), with the per-verb table declaring source of value, confirm policy and steal policy. Delete the Confirm stage (owned by the Action machine) and the three sideways dispatch functions.

### tui/6: TopKillArm (K K two-step)

- Governs: The armed-kill latch in `aira top`: first K arms a specific scope, second K on the same scope opens the kill confirm.
- Today: implicit; spans packages: no
- States: disarmed (TopKill.ScopeID == ""); armed(scope, ticks 0..4); -> hands off to kill confirm
- Transitions: K on a job row -> armed (tui_inline.go:158-175); K again on same row -> disarm + confirm (:173-174); any other rune key -> disarm (tui_controller.go:443-445); any non-rune key -> disarm (tui.go:358-361); each top refresh -> Ticks++, disarm at 5 ticks or when the scope is no longer listed (tui_controller.go:760-765); top fetch error -> disarm (:769-771); rollup/session row or modal open -> disarm (tui_inline.go:159-167).
- State lives in: tuiState.TopKill (topKillArm struct: ScopeID, Job, Queued, Ticks).
- Writers: cmd/aira/tui_inline.go:158-175,498-502; cmd/aira/tui_controller.go:443-445,760-771; cmd/aira/tui.go:358-361 (via onTopKillDisarm). 3 files, 1 package.
- Validation: State is 'ScopeID empty or not'; timeout is counted in refresh ticks, so it never expires while paused (no ticks) and expires faster on manual refreshes. Queued flag is a snapshot of the row at arm time and can be stale at confirm.
- Crash or restart: Memory only.
- Tests: Good: tui_top_kill_test.go has 17 tests on arm/disarm/confirm.
- Overlaps: A second confirmation mechanism beside PaletteAction's confirm and typed-id gate (three confirmation styles: none, modal, arm+modal).
- Hierarchy: Child of the top screen; hands off to InlineAction/PaletteAction.
- Explains findings: `tui-top-board/top-mutation-policy-inconsistent`
- Should be: **merge**. Becomes one confirm policy ('arm-then-confirm, target pinned by scope id') of the Action machine, with a wall-clock deadline instead of tick counting. Keep its tests, re-pointed.

### tui/7: ExecuteLauncher (x overlay) and execute-running latch

- Governs: The foreground launcher in `aira tui`: choose git/confine, type argv, confirm, suspend the terminal, run, resume.
- Today: implicit; spans packages: no
- States: closed; list (ExecuteOpen, Selected nil); arg-form (ExecuteSelected != nil); confirm (ExecuteConfirm != nil); running (ExecuteRunning; terminal suspended); error text shown (ExecuteError != "")
- Transitions: x -> list (tui_execute.go:63-69); select enabled entry -> arg-form (:71-82); submit parsed line -> confirm (:84-106); confirm -> running, exactly once (:108-116); cancel -> closed unless running (:118-124); complete -> closed (:126-131); resume -> refresh all data views (:133-142).
- State lives in: tuiState.{ExecuteOpen, ExecuteSelected, ExecuteConfirm, ExecuteRunning, ExecuteError, CanExecute} AND tuiRuntime.executeRunning atomic.Bool AND tuiRuntime.canExecute (tui.go:95-96,153-155); the signal goroutine reads the atomic (tui.go:115, tui_execute.go:316-331).
- Writers: cmd/aira/tui_execute.go:56-131; cmd/aira/tui.go:1271-1319 (CompareAndSwap on the atomic, then the reducer flag, then deferred clear of both). 2 files, 1 package.
- Validation: Guards on each handler. 'running' is stored twice (state.ExecuteRunning and atomic executeRunning) and 'can execute' twice (state.CanExecute, runtime.canExecute); order of clearing is hand-sequenced in a defer (tui.go:1294-1300). The launcher has two entries, one of which only prints a command (tui_execute.go:37-54).
- Crash or restart: While running, SIGINT/SIGTERM are swallowed by the TUI (tui_execute.go:322-325) and go to the child via the terminal; a panic in the callback is recovered and the latch cleared (tui.go:1303-1307). If suspension fails nothing is launched and the latch is cleared (:1313-1316).
- Tests: tui_execute_test.go: confirm exactly-once (:104), resume ordering (:132), signal swallow (:227), panic/abort clears guard (:287). Transition-level for the main edges.
- Overlaps: Third implementation of collect -> confirm -> run (after palette form and inline). The launched git run is not tracked as a job anywhere; the TUI's 'running' is the only record (no overlap with the confine job machine: confine is print-only here). The 'detached run tracking' that spec v4 (#58) added is gone: grep finds no detach launch in tui*.go, only the log reader.
- Hierarchy: Child of the modal stack in `aira tui` only; reachable in `aira top` by accident.
- Explains findings: `tui-top-board/tui-dashboard-vestigial`, `tui-top-board/top-hidden-palette-reachable`, `simplify-challenge/human-tuis`
- Should be: **delete**. Delete with the `aira tui` dashboard (owner decision already flagged by the review). If kept, it becomes the same Action machine with an 'exec in suspended terminal' effect, and the two duplicate flags collapse to the one atomic owned by that machine.

### tui/8: TopLiveView (live / paused / manual-refresh, last-good snapshot)

- Governs: Whether `aira top` is following the daemon at 1 Hz, frozen on a snapshot, or doing a one-shot refresh while frozen; and which listing the table is built from.
- Today: implicit; spans packages: no
- States: live-no-data (lastSnapshot nil); live (lastSnapshot set, poll timer armed); paused (Paused, PausedSnapshot set); paused-no-snapshot (Paused, PausedSnapshot nil); paused + manual refresh in flight (manualRefresh); live-after-error (panel error, model blanked, lastSnapshot still set)
- Transitions: Space -> paused, copying lastSnapshot (tui_controller.go:606-617); Space again -> live, rebuild from lastSnapshot and request unless a fetch/timer is pending (:619-628); r while paused -> manualRefresh (:457-461); result while paused and not manual -> discarded (:732-741); manual result -> replaces PausedSnapshot (:756-759); view toggles (sort/filter/pools/rollup/cwd) -> rebuild from snapshot without fetching (refreshOrRebuildTop :554-569); timer due while paused -> dropped, checked twice (tui.go:450-453 and tui_controller.go:865-868); palette result on top while paused -> sets manualRefresh (:410-412).
- State lives in: topTick.{Paused, PausedSnapshot, lastSnapshot, manualRefresh} (tui_top.go:193-212; two of the four are unexported fields inside an otherwise exported struct), plus PendingRefresh[viewTop] and the panel's InFlight.
- Writers: cmd/aira/tui_controller.go:410-412,457-461,606-628,732-759; cmd/aira/tui_top.go:395-396 (topViewModel sets lastSnapshot); cmd/aira/tui.go:451-452,1371-1375,1382-1386 (runtime re-checks Paused and lastSnapshot to decide on a fetch). 3 files, 1 package.
- Validation: No. Representable: Paused with nil PausedSnapshot; manualRefresh while not paused; lastSnapshot older than an error. On a fetch error the model is replaced with an empty panelModel (tui_controller.go:748) but any view toggle then calls rebuildTopFromSnapshot, which sets panelReady and clears ErrorCode from the pre-error snapshot (:546-552), so stale data is shown as current.
- Crash or restart: Memory only. Daemon restart: table and bars blank each second until it returns; a key press in between redraws old data with no stale mark.
- Tests: tui_top_test.go, tui_top_sort_filter_test.go, tui_top_lag_test.go exercise pause and rebuild; no test of the error-then-toggle path.
- Overlaps: PanelFetch (ready/error/last-good for viewTop is decided here a third way); BoardDataFreshness does the same job with a banner.
- Hierarchy: Child of the top screen; should sit on top of the PanelFetch loader, owning only Follow | Frozen.
- Explains findings: `tui-top-board/runtime-god-struct-and-thin-face`, `tui-top-board/top-version-skew-invisible`, `tui-top-board/top-poll-cost-and-tmux-fork`, `daemon-lifecycle/build-skew-invisible-without-proto-bump`
- Should be: **make-explicit**. Two-state Follow/Frozen machine in one file; the snapshot and its age/error come from the PanelFetch loader's Stale state, so 'last-good under a banner' is the same code as the board. manualRefresh becomes a loader request flag ('accept next result even when Frozen'), not a view field.

### tui/9: TopDetailPane and log-tail loader

- Governs: The bottom pane of `aira top`: closed, job inspector, or log tail for a scope; and the one-shot read of that scope's detached log.
- Today: implicit; spans packages: no
- States: closed; inspector (InspectorOpen); log-tail: idle for scope | fetching(scope, seq) | loaded(scope) | 'no detached log' text | error text
- Transitions: i toggles inspector and closes log tail; l toggles log tail and closes inspector (tui_controller.go:501-522: two booleans kept exclusive by hand); selection change -> retarget LogTailScopeID and clear text (:791-794, tui.go:1429-1439); render while open -> maybeFetchTopLogTail starts a goroutine unless fetching/loaded for that scope (tui.go:1511-1554); result applied only if seq matches and pane still open (:1545); r -> clears loaded marker (tui.go:377-379); closing pane -> clears markers (:1422-1424).
- State lives in: topTick.{InspectorOpen, LogTailOpen, LogTailScopeID, LogTailText} (reducer state) AND tuiRuntime.{topLogTailSeq, topLogTailFetching, topLogTailLoaded} (runtime fields, tui.go:61-63). The fetch runs in an ad-hoc goroutine outside the executor.
- Writers: cmd/aira/tui_controller.go:501-522,791-794; cmd/aira/tui.go:377-379,1422-1439,1511-1554 (runtime writes r.state.Top.LogTail* directly). 2 files, 1 package.
- Validation: No. InspectorOpen && LogTailOpen is representable. The loader's state is split between the reducer and the runtime, and its side effect is triggered from render (tui.go:1418-1420). 'Is this job detached' is inferred by string-matching runner.CodeConfineNotFound in an error text (tui.go:1568) and the log is read from the detach directory on disk by the face (runner.ReadConfineLog, tui.go:1529-1535), not via the daemon.
- Crash or restart: Memory only; a fetch outliving the app is dropped via appRunDone/ctx checks (tui.go:1536-1543).
- Tests: tui_controller_test.go:272 (toggle exclusivity); log fetch covered incidentally in tui_top_test.go via the readConfineLog seam.
- Overlaps: Detach record / job machine: the pane decides 'detached or not' and shows chunk.State by its own read of the detach files, a parallel view to the daemon's listing (row.Detached exists in tableRow, tui_controller.go:71, but the pane does not use it). Fourth copy of the 'async load with sequence guard' pattern (PanelFetch, board detail, board search/humanize).
- Hierarchy: Child of the top screen; should use the generic loader and the runner's job/detach API.
- Explains findings: `tui-top-board/runtime-god-struct-and-thin-face`, `runner-confine/detach-split-streams`, `tui-top-board/top-selection-by-row-index`
- Should be: **make-explicit**. Pane = enum {Closed, Inspector, LogTail}; log tail uses one keyed loader instance (key = scope id) run through the executor, not a goroutine started from render. Whether a job has a log comes from the listing record (Detached), not from an error string.

### tui/10: JobRowProjection (queued / pending / live / unsupervised / reserve / lease words)

- Governs: The words each surface prints for a confined job's phase and a lease's phase, computed from daemon-supplied facts.
- Today: implicit; spans packages: yes
- States: job: queued (with blocked-by reason) | pending | live yes | unsupervised | no | idle | orphaned | unevaluated; reserve: set | unevaluated; lease: held | EXPIRED | STALE
- Transitions: None of its own; recomputed from each ConfineListResult / lease row. Derivation sites: CLI confineLiveStatus (main.go:4009-4026); top topLiveCell (tui_top.go:927-935: pending, unsupervised, else yes/no from SubtreePopulated, with no idle/orphaned arm); board and overview job rows print 'live' from SupervisorLive alone (tui_board_viewmodel.go:246); queued wording topQueuedState (tui_top.go:654-671); lease state by comparing AgeNote to the literal "stale (prior boot)" in two files (tui_viewmodel.go:89, tui_board_viewmodel.go:263), the literal being produced in internal/store/lease.go:735; inline actions gate on row.Queued snapshot (tui_inline.go:285-293).
- State lives in: Not stored: inputs are runner.ConfineRecord fields (Pending, SubtreePopulated, SupervisorLive, BlockedBy, HeldByHead, LaneWait, Pushed) and lease rows; outputs are cell strings and tableRow.Queued/Detached.
- Writers: Readers only, but four derivations in cmd/aira/main.go, tui_top.go, tui_board_viewmodel.go, tui_viewmodel.go, keyed on a string produced in internal/store. Crosses packages by string literal.
- Validation: Not applicable (derived), but the derivations disagree: the same job is 'idle' or 'orphaned' in `aira confine --list`, 'no' in top, and 'yes'/'no' by a different field on the board. A change of the store's age-note wording silently turns every stale lease into 'held' on both TUIs.
- Crash or restart: Stateless; after daemon restart shows whatever the daemon reconstructs. An older daemon omits fields and the cells read as absent.
- Tests: tui_top_queued_test.go, tui_top_test.go pin top wording; CLI wording pinned separately; nothing asserts the three surfaces agree.
- Overlaps: The job machine (supervisor / daemon lease / cgroup / detach record) and the lease machine: this is the UI re-deriving their state from raw facts instead of being handed a phase.
- Hierarchy: Should be a pure view of the job and lease machines' exported phase.
- Explains findings: `tui-top-board/top-version-skew-invisible`, `tui-top-board/no-non-tty-surface`, `domain/claims-do-not-hold-or-gate`, `cli-face/output-contract-four-shapes`
- Should be: **derive**. The job machine exports one Phase enum (and the lease machine one LeaseState enum) on the listing record; internal/runner (or wherever the job machine lands) provides the single phase->word function used by `--list`, top, board and overview. Delete topLiveCell, the board's SupervisorLive read and both AgeNote string compares.

### tui/11: WatchConnection (TUI event stream)

- Governs: The long-poll event subscription that drives invalidation in `aira tui` and `aira board`: connected, failed, backing off, reconnecting.
- Today: implicit; spans packages: no
- States: seeking head (from_now); exchanging (long poll open); delivering batch; failed -> waiting for reconnect token; backoff (ReconnectAttempt n, 50 ms doubling to 2 s); stopped (ctx done)
- Transitions: Encoded as goroutine position in runTUIWatchLoop (tui_executor.go:274-315): ok batch -> advance cursor, loop; !OK or decode error -> send msgWatchError + msgEOF, block on reconnect channel; batch.EOF -> msgEOF, block. Reducer side: msgEOF -> ReconnectAttempt++, cmdReconnect with backoff (tui_controller.go:872-880); executor sleeps then posts the reconnect token (tui_executor.go:207-216); a good batch resets ReconnectAttempt and Board.WatchError (:837-840).
- State lives in: Three places: the loop goroutine's program counter and its request args (cursor); tuiState.{Cursor, ReconnectAttempt}; error display in boardState.WatchError or Panels[viewEvents].Status (tui.go:460-467).
- Writers: cmd/aira/tui_executor.go:274-315,207-216; cmd/aira/tui_controller.go:830-880; cmd/aira/tui.go:460-467. 3 files, 1 package.
- Validation: No. All error codes are retried forever, including codes the CLI watch treats as fatal (watch.go:41-43 watchFatal has no counterpart here). The cursor is held twice (loop args and tuiState.Cursor). In the dashboard the error flag is never cleared (see PanelFetch).
- Crash or restart: Daemon restart: EOF or error -> backoff -> resume from cursor; events committed meanwhile are replayed from the cursor. TUI exit drops the cursor (from_now on next start, by design).
- Tests: tui_watch_test.go:13 (seek, advance, reconnect); tui_controller_test.go:244 (EOF backoff). No test for fatal codes or error-flag clearing.
- Overlaps: Two other implementations of the same long-poll/backoff/reconnect flow in the same package: runWatchLoop (watch.go:25-97, inline backoff) and the explicit WaitClientSM (msg_wait_client_sm.go: init/exchanging/backoff/done).
- Hierarchy: Child of the app session; feeds PanelFetch invalidation.
- Explains findings: `daemon-lifecycle/confine-wait-not-restart-safe`, `arch-layering/three-engines-same-verbs`, `tui-top-board/runtime-god-struct-and-thin-face`
- Should be: **merge**. One long-poll client machine (the WaitClientSM shape: Init, Exchanging, Backoff, Done, with a fatal-code predicate and a cursor it owns) parameterised by request and decode, used by `aira watch`, the TUI/board stream and msg wait. The TUI keeps only a derived Connected/Degraded(code) flag from its notifications.

### tui/12: BoardBrowse (focus/modal of the kanban and overview)

- Governs: What the `aira board` screen is showing and where keys go: columns, expanded card overlay, search input, search results list; same for the overview's search box.
- Today: implicit; spans packages: no
- States: columns; detail-overlay (Expanded); search-input (boardUI.inputOpen); search-results (boardUI.resultsOpen && Search.Active); columns with search highlight (Search.Active, results closed); overview: table | search-input
- Transitions: / -> search-input (tui_board.go:525-532); submit -> results or columns (:160,:166); Enter on result -> jump to card or detail-overlay (tui_board_controller.go:535-551); Enter on card -> detail-overlay (:369-380); Esc -> pops detail, else clears search (:381-389); render derives visibility and focus from the four flags (tui_board.go:367-397).
- State lives in: Split across the reducer and the widget struct: boardState.{Expanded, Search.Active, FocusedCol, Selected, FullWidth} (tui_board_controller.go:41-55) and boardWidgets.{inputOpen, resultsOpen} (tui_board.go:45-46); plus tview page visibility and focus.
- Writers: cmd/aira/tui_board_controller.go:351-425,474-559; cmd/aira/tui_board.go:160,166,443,449,527 and direct state edits in the key handler (:451-458 clone and mutate r.state.Board without a reducer function); cmd/aira/tui_board_overview.go / tui_board_overview_controller.go for the overview. 4 files, 1 package.
- Validation: No. Precedence is an if-ladder (inputOpen > Expanded > resultsOpen). Representable: resultsOpen with Search inactive (guarded at read time, :437), Expanded with empty Detail.ID, inputOpen and Expanded together.
- Crash or restart: Memory only.
- Tests: tui_board_controller_test.go (28 tests) on reducer functions; tui_board_smoke_test.go drives keys. The widget-side flags are covered only by smoke tests.
- Overlaps: Second, unrelated implementation of the modal stack that the dashboard/top has (different mechanism, same job). Shares nothing with it except the runtime struct.
- Hierarchy: Child of the board app; parent of BoardCardLoaders.
- Explains findings: `tui-top-board/runtime-god-struct-and-thin-face`, `tui-top-board/board-name-collision-and-undocumented`, `arch-layering/cmd-aira-not-thin`
- Should be: **make-explicit**. One boardScreen enum {Columns, Detail, SearchInput, SearchResults} (and overview {Table, SearchInput}) owned by the reducer; inputOpen/resultsOpen leave the widget struct; render sets pages and focus from the enum. Same Modal helper as top.

### tui/13: BoardCardLoaders (detail, search, plain-English)

- Governs: Three async sub-fetches on the board: the focused card's detail (debounced), the search (client match + daemon grep or get), and the plain-English rewrite.
- Today: implicit; spans packages: no
- States: detail: empty | armed (debounce) | "loading" | "ready" (State is a free string); search: inactive | active-empty | Pending | "ok" | "no-matches" | "not-found" | "unevaluated:<CODE>" (+Truncated); humanize: empty | "loading" | "ready" | "unevaluated:<CODE>", x Shown bool; plus an on-disk cache entry present/absent
- Transitions: cursor move -> boardArmDetail sets loading+Armed and schedules a 250 ms debounce once (tui_board_controller.go:427-440); debounce due -> fetch for current card (:442-458); detail result accepted only if ID matches (tui_controller.go:814-819); search submit -> client results then Pending + cmdBoardSearch/cmdBoardGet (:474-494); result accepted only if query matches (:273-276,:561-567); t -> loading+Shown or toggle Shown (:390-404); translate result accepted if ID matches (:460-472); refresh -> detail and humanize reset (:364-366).
- State lives in: boardState.Detail{ID,State,Armed}, boardState.Search{Active,Pending,State,...}, boardState.Humanize{ID,State,Shown} in memory; humanize results in files under the user cache dir aira/humanized/<key>.json (tui_board_humanize.go:120-148).
- Writers: cmd/aira/tui_board_controller.go (State strings assigned at :238-240,:263,:267,:281,:376-379,:402,:436,:456,:467-470,:549); cmd/aira/tui_controller.go:818; cmd/aira/tui_board_humanize.go (cache). 3 files, 1 package.
- Validation: No: states are string literals with an error code concatenated in ("unevaluated:"+code), compared by equality elsewhere (:376,:398). Staleness guarded by key equality, not a sequence, so an older reply for the same id/query can overwrite a newer one. Detail 'loading' is set before the fetch is even scheduled (armed).
- Crash or restart: Memory only, except the humanize cache, which survives and is keyed by content hash (stale entries never pruned).
- Tests: tui_board_controller_test.go, tui_board_detail_test.go, tui_board_humanize_test.go cover each handler's happy and error path; no shared state-table.
- Overlaps: Three more hand-written copies of the PanelFetch pattern (request, in-flight, stale-reply guard, ready/error), bringing the count in this area to five (panels, log tail, detail, search, humanize).
- Hierarchy: Children of BoardBrowse; should be instances of the one keyed loader.
- Explains findings: `tui-top-board/board-translate-remote-llm`, `security/board-humanize-remote-llm-egress`, `tui-top-board/runtime-god-struct-and-thin-face`
- Should be: **merge**. Replace all three with instances of the keyed loader (key = card id / query / card id), each with typed states and a typed error code field. The humanize one is deleted or made config-declared per the review; its cache then goes with it or becomes the loader's explicit persisted layer.

### tui/14: App session and mode (runtime lifecycle, three apps in one struct, board<->overview hop)

- Governs: The life of one terminal UI process: which app it is (tui dashboard, top, project board, overview), starting, running, shutting down, and for `aira board` the outer loop that swaps between overview and a project board.
- Today: implicit; spans packages: no
- States: mode: dashboard | top | board | overview (isBoard, isOverview, projectless bools + the views slice); lifecycle: built | running | shutting-down (ShuttingDown) | cancelled (ctx) | executor drained | pump done | app stopped; exit reason: quit | hop-to-overview (Board.ToOverview) | open-project (Overview.Chosen != nil) | signal | app.Run error
- Transitions: new*Runtime picks mode by arguments (tui.go:135-173, tui_board.go:126-132); run() -> initial fetches, pump, coordinateShutdown, app.Run (tui.go:175-197); q / hop / open -> ShuttingDown + cmdQuit -> cancel (tui_controller.go:454-456, tui_board_controller.go:357-362, tui_board_overview_controller.go:176-177, tui.go:402-409); signal -> cancel unless an execute is running (tui_execute.go:316-331); ctx done -> executor.wait -> pumpDone -> queued app.Stop unless app already returned (tui.go:493-504); runBoard loop reads ToOverview / Chosen off the dead runtime's state to decide the next hop (tui_board.go:71-124).
- State lives in: tuiRuntime fields isBoard/isOverview/projectless/views/canExecute (tui.go:65-68,95); tuiState.ShuttingDown; context; three done-channels pumpDone/coordDone/appRunDone (tui.go:103-105); Board.ToOverview and Overview.Chosen as exit-reason carriers; loop variable `overview` in runBoard.
- Writers: cmd/aira/tui.go:111-197,402-504; cmd/aira/tui_board.go:71-132; cmd/aira/tui_controller.go:454; cmd/aira/tui_board_controller.go:357-362; cmd/aira/tui_board_overview_controller.go:176; cmd/aira/tui_execute.go:316-331. 6 files, 1 package.
- Validation: No. isBoard && isOverview is representable (render checks overview first, tui.go:514-521). ShuttingDown and ctx cancellation are two records of 'stopping'; async callbacks test ShuttingDown (tui.go:428,1545) while goroutines test ctx, and a signal cancels ctx without setting ShuttingDown. Exit reason is spread over three fields in two sub-states. Mode is not consulted by the shared key handler, which is why dashboard-only keys work in top.
- Crash or restart: Shutdown ordering is hand-sequenced with three channels; app.Run error -> E_INTERNAL exit 4 as plain text, including the no-terminal case (tui.go:127-133). A hop builds a whole new runtime; nothing carries over.
- Tests: tui_cancel_before_run_test.go (cancel before run exits), tui_screen_init_test.go, tui_board_screen_init_test.go, tui_execute_test.go:227 (signal loop). Lifecycle is tested for specific races, not as states.
- Overlaps: Mode flags overlap the Views list (both say which app this is). ShuttingDown overlaps ctx.Done.
- Hierarchy: Root of this area: contains the modal stack, PanelFetch instances, WatchConnection and the per-app screens.
- Explains findings: `tui-top-board/runtime-god-struct-and-thin-face`, `tui-top-board/no-non-tty-surface`, `tui-top-board/top-hidden-palette-reachable`, `arch-layering/god-objects`, `arch-layering/cmd-aira-not-thin`, `simplify-challenge/human-tuis`, `tui-top-board/tui-dashboard-vestigial`
- Should be: **make-explicit**. Split tuiRuntime into a small shared shell (lifecycle machine: Starting, Running, Stopping(reason), Stopped; executor; dialog widgets) and one app type per surface (top, board, overview; dashboard deleted or separate), each with its own state struct and key map. Exit reason is one typed value returned by run(), so runBoard switches on it instead of reading flags off a dead runtime. A terminal check before Starting gives a stable usage error.

Left out by the reader: Not written up as separate machines (all in cmd/aira, all in memory):
- Top row selection: panel.SelectedID versus the tview table's row index, resolved at keypress (tui.go:366-371, tui_controller.go:783-796); it is the cause of tui-top-board/top-selection-by-row-index and belongs to the top screen state (selection by job id, re-pinned after each rebuild).
- Top pool expansion: ExpandAllWorkers plus an ExpandedPools map whose meaning inverts when 'expand all' is turned off (tui_controller.go:571-592).
- Top CPU rate sampler: prevCPU/CPU two-sample state with a same-timestamp special case (tui_top.go:388-395) and slot assignment (assignTopSlots :35).
- Top sort mode: explicit enum with a cycle function (tui_top.go:165-190); fine as is.
- Top filter input: FilterInputOpen plus the runtime's topFilterWasOpen edge detector (tui.go:1398-1412); folded into the modal-stack entry.
- Palette destructive typed-id gate (paletteConfirmEnabled, tui_controller.go:364-369); folded into PaletteAction.
- shellWords lexer (tui_execute.go:149-212): a local, explicit, self-contained scanner; keep.
- tuiExecutor queue/worker pool (tui_executor.go:87-268): a pipeline, not a state machine, apart from the watch loop covered above.
- Dialog widget (tui_dialog.go) and overview project discovery reading the registry file in the client (tui_data.go, already in the review's runtime-god-struct finding): not examined line by line.
- Humanize on-disk cache (present/absent per content key): noted under BoardCardLoaders only.

Not verified: test content beyond test names and counts (no tests were run); the review's line-removal estimates; whether tableRow.Detached is populated (declared at tui_controller.go:71, no reader found in non-test tui*.go). The intel files and the Gemini worktree were not opened.

## outcome-crosscut

Intended stack for this area, as the reader saw it: Values, not machines, at the bottom (leaf package internal/codes, no dependencies):
- codes.Verdict {none, pass, fail, unevaluated} with Worst(), Exit(), Parse().
- codes.Outcome (class + stable code); OK / Exit / isError are methods. core.Response, daemon.ResponseFrame and entry.Result are one type rendered three ways.
- codes.Known[T] (established | none | unevaluated + reason) replacing 17 per-facet vocabularies, nil-pointer and empty-string conventions.

Machines that use them, top down:
1. Install machine (install area) -> writes ConfineMode record {real-systemd, real-direct, shim} and the unit file. Sole writer.
2. Daemon process machine (daemon area): starting -> serving -> draining -> stopped. In 'starting' it loads, once: Origin (unit | install-spawned | ad-hoc | manual), ConfineMode, daemon.Config (one table of env knobs), and effectiveModes (one SubsystemMode type x N subsystems, each with Configured / Effective / DemotionReason). All immutable while serving and readable through one status verb.
   2a. Each background subsystem (watchdog, slice ceiling, OOM steer, and auto-resize / pin charge if they survive the admission rework) is a child machine gated by its SubsystemMode; its own runtime states belong to the killers / admission areas.
3. Job machine (job-client area): ... -> terminal, where the terminal state IS a runner.JobOutcome value (one file). Trailer, never-ran line, summary file, detach record, run-history row, wait result and stats are projections of JobOutcome; none may recompute 'failed' or 'clean'.
   3a. Wait exchange (daemon + client), modelled on msg_wait_sm.go, returns JobOutcome; CLI exit = JobOutcome.ProcessExit().
4. Verb dispatch: handler returns (data, Verdict) or error code -> codes.Outcome -> faces. Check dimensions and ready rows fold with Verdict.Worst.
5. Test layer: aitest per-test outcome (with unevaluated) -> junit/property -> domain.TestOutcome (5 values) -> suite Verdict.
6. Build gate: per-tier ran / skipped / failed, with required tiers; skipped-required = unevaluated exit.

Counts found (non-intel code):
- 'Outcome' has about 25 independent encodings: 13 at operation level (codes.ExitCodes; core.Response; daemon.ResponseFrame; entry.Result; handlerData.Verdict + verdictExit; CheckReport Verdict + Unevaluated bool + Dimensions + Finding.Kind + exitCode; ReadyRecord.Verdict + readyVerdict; runner result structs' 'ok'/'unevaluated' Verdict; MCP isError; TUI paletteOutcome + verdictMeaning; renderHuman lower(Code); runner.neverRanExitCode prefix mapper; store.ErrorCode text parse), 9 at job level (ConfineResult.Exit; TerminatedBy strings; OOMKilled / deadline states; never-ran line; detach record Terminal/Exit/ErrorCode; ConfineRunReport and confine_runs columns; ConfineWaitResult; stats SQL predicates; quiet-trailer predicate), 3 at test level (aitest dict + exit 42; domain.TestOutcome; FlakyState).
- Three-valued fact flattened to two at: confine --wait CLI exit (cmd/aira/confine_wait.go:150-153); MCP isError = !OK (mcp.go:824); verdictExit default 0 for unknown strings (core.go:2655); envelope code UNEVALUATED masking verdict fail (core.go:443-448); confine_runs NOT NULL DEFAULT 0 columns and 'clean' stats (store.go:1575-1578, confine_runs.go:183,237); shim OOMKilled:false (confine_shim_linux.go:687); aitest unevaluated -> failed (pylib/aitest/__init__.py:109, supervisor.py:837) and domain.TestOutcome with no unevaluated; BuildConfineWaitResultFromRun forcing finished + exit (runner/confine_wait.go:131-139); Makefile lint and AIRA_REAL_* skips reported as pass; install --status exit 0 while degraded.
- 'Mode' has 5 identical off/observe/enforce types with 5 parsers and 3 different defaults, plus ConfineMode (2 constants for 3 modes), small-lane off|size, WaitTimeoutMode (clean, inside an explicit machine), install stage and --ci value strings. Proposed: one SubsystemMode + one table in internal/daemon/modes.go; one ConfineMode in internal/runner/confine_mode.go.

### outcome-crosscut/1: Operation verdict (pass / fail / unevaluated)

- Governs: The three-valued result of any check-like verb (check, ready, review, insights, reconcile, stats/list/budget reads). Purpose: carry AIRA's honesty rule 'unevaluated is not a pass and not zero' from the layer that knows it to the exit status.
- Today: implicit; spans packages: yes
- States: pass; fail; unevaluated; (fourth spelling) ok - used by confine stats/list/dump/budget results in place of pass; (empty string) - no verdict, plain OK
- Transitions: No transitions as such: it is a value that is re-derived at each layer. Aggregation rules exist in three hand-written copies: store/check.go:409-411 (fail beats unevaluated in report.Verdict), core.go:2601 readyVerdict (fail beats unevaluated), core.go:443-448 (report.Unevaluated bool OVERWRITES the code to UNEVALUATED even when Verdict is fail). Per-dimension demotion in check.go:59-69, 636-659.
- State lives in: Untyped strings: core.handlerData.Verdict (core.go:208); store.CheckReport.Verdict + separate Unevaluated bool + Dimensions map[string]string + CheckFinding.Kind string (check.go:15-30); store.ReadyRecord.Verdict (relation_ready.go:29); entry read Verdict (entry/read.go:37); runner result structs' Verdict string (confine_runs.go:225, confine_manage.go:639,1224, confine_budget.go:142, confine_dump.go:132); store/import.go:37. Upper-cased into Response.Code as PASS/FAIL/UNEVALUATED (core.go:444,455).
- Writers: More than 5 packages: internal/store (check.go:103-118,409-411; relation_ready.go:574-598; confine_runs.go:254-260), internal/core (core.go:876,928-964,1303,1313,1816,1955,1967), internal/entry, internal/runner (result structs), internal/daemon (confine_runs.go:120 re-reads the string). All by string literal.
- Validation: No. Any code can write any string; 'ok' and 'pass' coexist; verdictExit (core.go:2655) silently maps every unknown string, including a typo or 'ok', to exit 0. Illegal combination representable and live: CheckReport{Verdict:"fail", Unevaluated:true} yields envelope code UNEVALUATED with exit 1.
- Crash or restart: Not persisted; recomputed per request. No crash exposure.
- Tests: Incidental per verb: core/check_test.go:12, core/core_test.go:93 (ready precedence), core/skill_test.go:292-356 (contract vs Do). No test of the value type itself because there is none; no test that an unknown verdict string is refused.
- Overlaps: Response envelope (Code duplicates the verdict; Exit is derived from it by two functions exitCode core.go:2641 and verdictExit core.go:2655 that already differ on the Unevaluated bool); CheckReport.Unevaluated bool vs CheckReport.Verdict (same fact twice, disagree in production); TUI verdictMeaning (cmd/aira/tui_result.go:13-27 contains a special case to repair the fail-shown-as-unevaluated disagreement in the face instead of at the source).
- Hierarchy: Child of the Response envelope. Parent of per-dimension / per-row verdicts (check dimensions, ready rows), which should fold into it with one Worst() function.
- Explains findings: `capability-product/check-false-fail-masked`, `test-quality/traceability-unchecked`, `capability-product/adoption-friction`, `honesty-errors/unknown-code-exits-1`
- Should be: **make-explicit**. One type in the leaf package internal/codes (already dependency-free and already the home of the exit contract): `type Verdict uint8` with VerdictNone, Pass, Fail, Unevaluated; methods Exit() int, Code() string, String(), ParseVerdict (refuses unknown), and `Worst(a, b)` with the single precedence fail > unevaluated > pass. Delete CheckReport.Unevaluated (derive: any dimension unevaluated), delete core.exitCode and core.verdictExit, delete the 'ok' spelling in runner result structs (use pass, or drop Verdict where the verb is not a check). JSON marshals to the existing lower-case words so the wire does not change.

### outcome-crosscut/2: Response envelope outcome (OK / Code / Exit triple)

- Governs: The outcome of one dispatched request as seen by every face (CLI exit status, MCP isError, daemon frame, TUI). Purpose: one published contract for 'did the operation succeed, fail, get refused, or stay unestablished'.
- Today: implicit; spans packages: yes
- States: ok (OK=true, Code=OK, Exit=0); verdict-pass (OK=true, Code=PASS, Exit=0); verdict-fail (OK=true, Code=FAIL, Exit=1); verdict-unevaluated (OK=true, Code=UNEVALUATED, Exit=3); failed (OK=false, E_ code, Exit=1); bad-request (OK=false, E_ code, Exit=2); unevaluated-error (OK=false, U_ or some E_ code, Exit=3); infrastructure (OK=false, Exit=4); warning-only (W_ code, Exit=0)
- Transitions: Constructed once in core.Do (core.go:425-457) or by ad-hoc struct literals in faces (e.g. cmd/aira/confine_wait.go:32-56 builds core.Response by hand four times; dispatcher.go:818 transportErrorResponse; daemon/protocol.go:408 errorFrame). Then copied field-by-field between three struct types.
- State lives in: Three structurally identical structs: core.Response (core.go:38), daemon.ResponseFrame (protocol.go:386), entry.Result (entry/entry.go:47). Three independent fields encode one fact: OK bool, Code string (prefix E_/U_/W_ or verdict word), Exit int. Exit table in codes.ExitCodes (codes.go:59). A second code-to-exit mapper by string prefix in runner.neverRanExitCode (confine_linux.go:3602-3620). Codes are recovered from error text by store.ErrorCode (check.go:715-727) and runner.confineErrorCode.
- Writers: internal/core, internal/daemon, internal/entry, internal/runner, cmd/aira (main.go:250-274, 2644, 3575, 3626, 3912; confine_wait.go; dispatcher.go) - at least 5 packages construct the triple by literal.
- Validation: No constructor. Inconsistent triples are representable and occur: OK=true with Exit=1 (FAIL verdict) so MCP reports isError=false for a failed check (cmd/aira/mcp.go:824, pinned by mcp_test.go:315,341); OK=false with Exit=0 if a face forgets Exit (faces then patch with 'if response.Exit != 0'); OK=true with Code=E_CONFINE_OUTCOME_UNKNOWN (cmd/aira/confine_wait.go:103-107). The prefix convention is not enforced in reverse: 7 E_ codes exit 3, one E_ code exits 0 (per finding codes-convention-broken; produced_test.go:189 checks only U_->3 and W_->0).
- Crash or restart: Per-request value; a daemon death mid-reply becomes a transport error that the client maps through transportErrorResponse (dispatcher.go:818), which rewrites E_INTERNAL to E_DAEMON_UNAVAILABLE. The TUI adds a third state for this (paletteOutcomeUnknown, tui_controller.go:160-166); the CLI does not.
- Tests: internal/codes/produced_test.go is strong on the catalogue (both directions of produced/catalogued, prefix rule, default). No test that OK, Code and Exit agree, because nothing owns the triple.
- Overlaps: Operation verdict (Code and Exit both re-encode it); job outcome (a confined child's exit status shares the numeric space 1-4 with never-ran codes); TUI paletteOutcome applied/rejected/outcome-unknown (cmd/aira/tui_controller.go:160) and panelStatus are a fourth re-encoding; renderHuman prints lower(Code) as 'verdict' (main.go:4327-4333).
- Hierarchy: Parent of Operation verdict. Sits above every verb handler; below the faces.
- Explains findings: `cli-face/output-contract-four-shapes`, `core-entry-app/codes-convention-broken`, `core-entry-app/config-invalid-umbrella`, `domain/config-invalid-catch-all`, `cli-face/never-ran-exit-code`, `arch-layering/three-engines-same-verbs`, `core-entry-app/args-not-validated-in-do`, `honesty-errors/unknown-code-exits-1`
- Should be: **make-explicit**. One `codes.Outcome` value in internal/codes: a closed class {OK, Pass, Fail, Refused(state conflict), BadRequest, Unevaluated, Infrastructure, Warning} plus the stable code string; OK(), Exit() and the MCP isError projection are METHODS, never stored fields. core.Response keeps its JSON shape (ok/code/exit rendered from the Outcome) but is built only by constructors (codes.Success, codes.FromVerdict, codes.FromCode). daemon.ResponseFrame and entry.Result become aliases or embed the same type. Delete neverRanExitCode (use codes.ExitForCode) and the hand-built literals in cmd/aira. Decide once whether a FAIL verdict is isError for MCP and record it in the type.

### outcome-crosscut/3: Confined-job outcome (how a job ended)

- Governs: One confined launch, from the supervisor's point of view after it ends: did it run, what exit status, what ended it (itself, OOM, deadline, supervisor signal, fail-fast, unknown). Purpose: let agents tell a test result from an infrastructure kill.
- Today: implicit; spans packages: yes
- States: never-ran (error return; ran=no; code + admission facet); ran-clean (exit 0, terminated-by=normal); ran-failed (exit != 0, normal); oom-killed; deadline-killed (wall | cpu; with 5 kill-confirmation sub-states); supervisor-signalled; failfast-cancelled; unattributed-sigkill; unevaluated (wait status undecodable or memory.events unreadable); cancelled-in-queue (daemon-side only)
- Transitions: Decided once in classifyConfineTermination (runner/confine_linux.go:3324) from wait status + memory.events + supervisor signal + deadline; then PROJECTED, each time by separate code, into: trailer (FormatConfineStatus), never-ran line (confine.go:981), summary file (confine_summary.go), detach record (confine_detach.go), ConfineRunReport sent to the daemon (confine_linux.go:1160,1976; confine_shim_linux.go:243,683), confine_runs row, wait result, stats.
- State lives in: ConfineResult{Exit int, Status} (confine.go:932); ConfineStatus.TerminatedBy untyped string with prefix-encoded variants (confine.go:538-570), OOMKilled bool, Timeout/CPUTimeout ConfineDeadlineState (confine.go:424), ScopeIntegrity; local vars exitCode/oom/timedOut in the supervisor (confineAttemptOutcome, confine_linux.go:860); detach record.json fields Terminal bool + Exit *int + ErrorCode (file under ConfineDetachDir); SQLite confine_runs columns exit_code INTEGER NOT NULL, oom_killed, timed_out DEFAULT 0, terminated_by, admit_outcome, started_at_ms=0 meaning never-ran (store/store.go:1555-1587).
- Writers: internal/runner (confine_linux.go, confine_shim_linux.go, confine_detach*.go, confine_summary*.go), internal/daemon (confine_report.go, confine_wait.go finalizeWaitCancelled), internal/store (confine_runs.go insert + SQL predicates). 3 packages, at least 8 files.
- Validation: No single type. Representable illegal/lossy states: never-ran row carries a definite exit_code invented by neverRanExitCode (1-4) because the column is NOT NULL; unknown OOM stored as oom_killed=0 (`oom := usage.OOMKill != nil && *usage.OOMKill > 0`, and shim hard-codes OOMKilled:false at confine_shim_linux.go:687); 'clean' in stats = started AND NOT failed AND NOT escaped (store/confine_runs.go:182-183,237) so unevaluated terminations count clean; 'failed' has at least three independent predicates: failedRunSQL (store/confine_runs.go:183), ConfineQuietSuppressesTrailer (runner/confine_runs.go:88-106), SelectConfineWaitLogPath `exit != 0` (confine_wait.go:57).
- Crash or restart: Supervisor SIGKILLed: detach record stays non-terminal and classifyConfineDetachRecord resolves outcome-unknown (confine_detach.go:147-200) - handled. Run report to the daemon is best-effort (reportConfineRunBestEffort), so the SQLite row can be missing while the detach record is terminal, or the reverse for foreground jobs (no detach record). Daemon restart between job end and report loses the row silently.
- Tests: Good unit coverage of classifyConfineTermination and the detach classifier; projections are tested per surface (confine_status_spelling_test.go, confine_summary_cli_test.go, confine_stats_test.go). Nothing tests that the surfaces agree on one job.
- Overlaps: 'Job is finished and how' is held by: supervisor ConfineResult, trailer text, summary file, detach record.json, daemon run report / confine_runs row, daemon lease release, cgroup scope disappearance, ConfineWaitResult. The job-client and admission areas own the live states; this entry is the terminal value only.
- Hierarchy: Terminal state of the job-client (supervisor) machine. Parent of the per-facet establishment values. Its exit status is passed through as the process exit, colliding with the envelope exit buckets.
- Explains findings: `honesty-errors/confine-runs-ledger-collapses-unknowns`, `cli-face/never-ran-exit-code`, `runner-confine/handshake-timeout-fake-127`, `honesty-errors/wait-result-conflates-measures`, `runner-confine/trailer-verbose-no-exit`, `honesty-errors/scope-integrity-facet-mostly-unverified`, `honesty-errors/trailer-and-comment-weight`, `runner-confine/no-signal-handling-before-admission`, `runner-aitest/learned-overhead-resting-sample`
- Should be: **make-explicit**. One `runner.JobOutcome` value type in one file (internal/runner/job_outcome.go): Ran bool; Exit (established int | unevaluated); Cause enum {normal, oom, deadline-wall, deadline-cpu, supervisor-signal(sig), failfast, unattributed-sigkill, cancelled-queued, unevaluated}; NeverRanCode. Methods: Class() -> {clean, failed, infra-killed, never-ran, unevaluated}, ProcessExit(), Verdict(). Every surface (trailer, never-ran line, summary, detach record, run report, wait result, stats) renders FROM this value; the three 'failed' predicates and the SQL CASE become one Class() persisted as a column (exit_code, oom_killed become nullable or are replaced by class + cause). Never-ran gets a reserved process exit distinct from child statuses (see finding never-ran-exit-code).

### outcome-crosscut/4: confine --wait / --status result projection

- Governs: The answer a waiting client gets about another job. Purpose: 'wait on notices, not poll loops', and gate scripts of the form `aira confine --wait gate && merge`.
- Today: implicit; spans packages: yes
- States: waiting; finished (with exit); finished (never ran / cancelled in queue; exit nil); outcome-unknown; timeout; not-found; daemon-unreachable with terminal record on disk
- Transitions: Daemon confine-wait handler resolves from the live ledger, then the run report, then the detach record (internal/daemon/confine_wait.go); client fallback to the on-disk detach record when the daemon is down (cmd/aira/confine_wait.go:94-116). Result built by two different projections: BuildConfineWaitResultFromDetach (runner/confine_wait.go:79) and BuildConfineWaitResultFromRun (:121), the latter forcing State=finished and a non-nil ExitCode for every run row including never-ran ones (:131-139).
- State lives in: ConfineWaitResult{State ConfineDetachState, ExitCode *int, TerminatedBy string, ErrorCode} (runner/confine_wait.go:13) re-using the detach-record state enum for jobs that have no detach record; CLI exit status computed separately in cmd/aira/confine_wait.go:150-153.
- Writers: internal/runner/confine_wait.go, internal/daemon/confine_wait.go, cmd/aira/confine_wait.go - 3 packages.
- Validation: No. The CLI flattens the whole job outcome to two exits: outcome-unknown -> its code, everything else -> 0 (cmd/aira/confine_wait.go:150-153). A failed, OOM-killed, cancelled or never-ran job all exit 0. ExitCode is read only to decide whether to run --diagnose (:130).
- Crash or restart: Daemon restart during a wait fails the wait although the job survives (finding confine-wait-not-restart-safe); the client only falls back to disk when the record is ALREADY terminal.
- Tests: cmd/aira/confine_wait_test.go pins exit 0 with ExitCode=1 in the payload (per finding wait-exit-zero-on-failed-job); cmd/aira/confine_detach_test.go:260 TestConfineStatusExitCodeReportsTheQueryNotTheJob pins the same choice for --status. No transition tests.
- Overlaps: Confined-job outcome (a third projection of it, with its own rules: rusage maxrss shown as peak-rss, elapsed=0ms for unknown); detach-record state machine (borrows its enum); daemon wait registry.
- Hierarchy: Should be a pure projection (child) of JobOutcome plus a small wait-exchange machine in the daemon area; it should hold no outcome logic of its own.
- Explains findings: `honesty-errors/wait-exit-zero-on-failed-job`, `honesty-errors/wait-result-conflates-measures`, `daemon-lifecycle/confine-wait-not-restart-safe`, `honesty-errors/wait-settle-races-run-report`, `honesty-errors/wait-name-reuse-returns-old-result`
- Should be: **derive**. Delete both Build* projections' outcome logic; ConfineWaitResult embeds JobOutcome and the CLI exit is JobOutcome.ProcessExit() when established, exit 3 when unevaluated / cancelled / never-ran, existing codes for timeout and not-found. The wait itself (waiting -> resolved | timeout | daemon-lost -> re-attach) is one explicit machine owned by the daemon/job-client area, modelled on internal/daemon/msg_wait_sm.go.

### outcome-crosscut/5: Facet establishment values (established | unevaluated, per fact)

- Governs: Every individual measured or attested fact that may be unknown: confine trailer facets, slice-ceiling state, git context fields, compute conservation, gauges, budgets. Purpose: never print a fabricated zero.
- Today: implicit; spans packages: yes
- States: established(value); not-applicable / none; unevaluated(reason); (sometimes) mismatch / unverified / unavailable as a fourth word
- Transitions: Set once at measurement; no transitions. The machine-like part is the encoding, which differs per fact.
- State lives in: At least 17 separate vocabularies, each declaring its own 'unevaluated' constant or equivalent: runner.ConfineAdmission, ConfineCap, ConfineScope (placed/unverified), ConfineOOMGroup (set/unverified), ConfineSwapCapUnevaluated, ConfinePriorities (applied/unverified), ConfineCPUWeight (aging/unavailable), ConfineContainment, ConfineCapSourceUnevaluated, ConfineExclusiveUnevaluated, ConfineTerminatedUnevaluated, ConfineDeadlineState (confine.go:121-201,424-570); confineSummaryUnevaluated with `any`-typed fields (confine_summary.go:21,61); daemon sliceCeilingUnevaluated (sliceceiling.go:103); gitcontext.Status value/none/unevaluated/mismatch (resolver.go:23-31); domain.ConservationUnevaluated and TicketStatusUnevaluated (compute.go:31,52); domain.FlakyStateUnevaluated (testreport.go:173); store.ResourceBudgetVerdict.Unevaluated bool + reason (resource_budget.go:66); TUI gaugeTile.Unevaluated bool (tui_controller.go:80); nil-pointer-means-unevaluated for counters (ExitCode *int, PeakRSS *int64); empty-string-means-unevaluated rendered at print time (confine.go:985-1009, 1291-1347).
- Writers: internal/runner, internal/daemon, internal/gitcontext, internal/domain, internal/store, cmd/aira - 6 packages.
- Validation: No. Four physical encodings of 'unknown' are in use at once: a sentinel string, a nil pointer, an empty string defaulted at render time, and a separate bool. Three different words for the same idea (unevaluated / unverified / unavailable). The empty-string form means a forgotten assignment is indistinguishable from 'measured and unknown'.
- Crash or restart: Values are per-run; persisted copies (confine_runs NOT NULL DEFAULT 0 columns) lose the unknown state on write.
- Tests: Per-facet rendering tests only (cmd/aira/confine_status_spelling_test.go, confine_list_reserve_honesty_test.go).
- Overlaps: Confined-job outcome (TerminatedBy unevaluated vs Exit nil vs oom_killed=0 can disagree for one job); confine_runs columns.
- Hierarchy: Leaf values contained by JobOutcome, slice-ceiling snapshot, GitContext, check dimensions.
- Explains findings: `honesty-errors/confine-runs-ledger-collapses-unknowns`, `honesty-errors/scope-integrity-facet-mostly-unverified`, `honesty-errors/trailer-and-comment-weight`, `runner-confine/trailer-verbose-no-exit`, `coordination-worktree/gitcontext-reimplements-git`
- Should be: **merge**. Not a state machine but a shared value type: `codes.Known[T]` (generic: Value T, State {established, none, unevaluated}, Reason string) with one JSON and one text rendering, living beside Verdict in internal/codes. Replace the sentinel strings, the nil-pointer convention and the Unevaluated bools with it; store NULL for unevaluated in SQLite. Before converting, cut the facets nobody reads (finding scope-integrity: unverified on 92% of runs) - removing a facet removes its vocabulary.

### outcome-crosscut/6: Test-result outcome (per test, per report)

- Governs: One test's result as produced by aitest, serialised to junit / go-json, ingested by `aira test-report`, and used for flaky classification.
- Today: explicit-leaky; spans packages: yes
- States: pass; fail; skip; error; unevaluated (exists in aitest only); report-level: complete / incomplete; flaky / clean / unevaluated (FlakyState)
- Transitions: aitest supervisor: test result defaults to 'unevaluated' until a worker reports (pylib/aitest/__init__.py:104; supervisor.py:199,708,884); at session end unevaluated tests are synthesised as pytest outcome 'failed' with longrepr prefix 'unevaluated: ' (supervisor.py:828-837) and added to testsfailed (__init__.py:109). Go ingest maps junit failure -> fail, error -> error (store/testreport_parse.go:253-260).
- State lives in: Python dict self.results (strings) in aitest; pytest exit status (1, or 42 for fail-fast); junit XML; domain.TestOutcome (domain/testreport.go:44-51, four values, no unevaluated); domain.FlakyState (:168-174); SQLite test-report rows.
- Writers: internal/pylib/aitest/{__init__,supervisor}.py, internal/store/testreport_parse.go, internal/domain/testreport.go - Python and 2 Go packages.
- Validation: domain.TestOutcome is a closed Go type and validated on ingest, but the three-valued fact is flattened to two at the Python/junit boundary: unevaluated becomes failed, with only a free-text prefix that no Go code reads. Report-level package failure in go-json is dropped when every test passed; junit 'complete' is true when no count is declared.
- Crash or restart: A worker killed mid-test leaves the test unevaluated in the dict (correct), then reported as failed (lossy). Supervisor death leaves no report.
- Tests: internal/pylib/aitest/test_aira_failfast_marker.py asserts results[...] == 'unevaluated' inside the supervisor; Go parse tests cover the 4-value mapping. No end-to-end test that an infrastructure kill arrives in Go as anything but fail.
- Overlaps: Confined-job outcome (a worker's OOM kill is known to the worker-admit / scope layer as oom, and to the test layer as failed); WorkerAdmitOutcome state granted/denied/timeout/unevaluated (runner/worker_admit_outcome.go:292; pylib/aitest/admit.py:24).
- Hierarchy: Child of the aitest suite machine (aitest area); its aggregate should produce an Operation verdict for the suite.
- Explains findings: `runner-aitest/unevaluated-reported-as-failure`, `honesty-errors/gojson-package-failure-lost`, `honesty-errors/junit-complete-on-undeclared`, `runner-aitest/maxfail-ignored`, `simplify-challenge/telemetry-zero-use`
- Should be: **make-explicit**. Add OutcomeUnevaluated to domain.TestOutcome; aitest emits a junit property (or a reserved message prefix parsed in ONE place) and a distinct exit (e.g. 43) when failed+error == 0 and unevaluated > 0; flaky classification ignores unevaluated cells. Report-level outcome becomes a codes.Verdict. If test-report stays unused (finding telemetry-zero-use), delete the ingest instead and keep only the aitest exit code.

### outcome-crosscut/7: Build/CI gate step outcome (ran / skipped / failed)

- Governs: Each step of `make ci` and each env-gated test tier (AIRA_REAL_CGROUP, AIRA_REAL_SYSTEMD, AIRA_REAL_PYTEST). Purpose: the merge gate.
- Today: implicit; spans packages: yes
- States: ran-pass; ran-fail; skipped (tool missing or env unset); skipped-but-tool-failed (lint)
- Transitions: Makefile lint target prints 'lint skipped' both when golangci-lint is absent and when it runs and fails (Makefile:44-50) and exits 0; Go tests call t.Skip when AIRA_REAL_*=1 is unset (os.Getenv uses counted: AIRA_REAL_CGROUP x3, AIRA_REAL_SYSTEMD, AIRA_REAL_PYTEST), and `go test` reports a skipped test as ok.
- State lives in: Shell exit status of make; presence of env vars; nothing records which tiers ran.
- Writers: Makefile; test files across internal/runner, internal/daemon, internal/install, cmd/aira.
- Validation: No. The three-valued fact (pass / fail / not run) is flattened to two at the make exit status: not-run = pass. This is the same defect AIRA's own contract forbids for product checks.
- Crash or restart: n/a
- Tests: None.
- Overlaps: Confined-job outcome of the `make ci` job (exit 0 = clean) and the agentic merge rule 'tests green'.
- Hierarchy: Outside the Go product; consumer of Operation verdict semantics.
- Explains findings: `deps-portability/gates-skip-real-cgroup`, `deps-portability/lint-target-never-lints`, `test-quality/real-tests-silent-skip`, `runner-aitest/python-tier-not-gated`, `deps-portability/no-premerge-nocgo-arm64-gate`
- Should be: **make-explicit**. No Go machine needed. `make ci` prints one line per tier with ran / skipped(reason) and exits 3 (unevaluated) when a tier the gate REQUIRES was skipped; a `CI_REQUIRE=real-cgroup,real-pytest` list makes the requirement explicit. Lint: failure is failure, absence is skipped. Roughly 30 lines of Makefile plus a small Go test helper `requireOrSkip(t, tier)` that records skips to a file the Makefile reads.

### outcome-crosscut/8: Daemon subsystem mode (off / observe / enforce) x5

- Governs: Whether each daemon background subsystem acts, only logs what it would do, or is parked: watchdog, slice ceiling, OOM steering, auto-resize, pinned-job charge discount.
- Today: explicit-leaky; spans packages: yes
- States: off; observe; enforce; (runtime) parked-by-refusal: configured on, demoted to off at start; (runtime) parked-by-invalid-deps: loop returns after a log line; (zero value) empty string, treated as off by four of five loops
- Transitions: Read once from env at daemon start (server.go:387-403); then demoted in place: ci-shim forces all five off (server.go:422-446, 470-475); slice-ceiling policy refusal sets mode off (server.go:638-651); each run loop independently re-checks `mode == off || mode == ""` and validates deps (watchdog.go:163-168, sliceceiling.go:663, oomsteer.go:270, auto_resize.go:424). No transition after start; a mode change needs a daemon restart.
- State lives in: Five identical string types with identical constants and five copy-pasted parsers: watchdogMode (daemon/paths.go:111-130), sliceCeilingMode (sliceceiling.go:91-97; parser paths.go:157), oomSteerMode (oomsteer.go:23-29; parser paths.go:241), autoResizeMode (auto_resize.go:24-56), pinChargeMode (pin_charge.go:16-38). Effective value: local variables in Server.Serve plus s.pinChargeMode; watchdog/steer/resize modes are held only as goroutine arguments. Declared value: `Environment=` lines in the installed unit (install/assets/aira-daemon.service.in:9-15) for three of the five; install defaults as separate string constants (install/install.go:45-60).
- Writers: internal/daemon/paths.go, sliceceiling.go, oomsteer.go, auto_resize.go, pin_charge.go, server.go; internal/install/install.go, mode.go (render + preserve + report). 2 packages, 8 files.
- Validation: Parsing is validated (unknown word -> E_CONFIG_INVALID). Defaults are inconsistent and partly undocumented: env-unset default is off for watchdog, slice ceiling and pin charge, but ENFORCE for OOM steering (paths.go:243-244) and auto-resize (auto_resize.go:47-48). The comment above oomSteerModeFromEnv says 'default-OFF' (paths.go:236-240) and install.go:53 says it is 'forced off' - both contradict the code. The real-mode unit template renders no line for OOM steering or auto-resize, so both run in enforce with no install flag, and `aira install --status` reports neither (install.go:2645-2656 lists watchdog, slice ceiling, pin charge, small lane only). Configured vs effective can differ silently: a demoted or deps-invalid subsystem is reported by --status as its configured word because reportDaemonMode reads /proc environ or the unit text (install.go:639-663), not the daemon.
- Crash or restart: Stateless across restart (re-read from env). Risk is an ad-hoc daemon (dispatcher spawn or `aira daemon serve`) inheriting the spawning client's AIRA_DAEMON_* env and so running different modes from the unit (finding test-seams-in-production-struct).
- Tests: Parser tests per type: daemon/paths_test.go:197, oomsteer_test.go:638, auto_resize_test.go:13, admit_pin_charge_test.go:96, sliceceiling_test.go:363; install preservation: install/daemon_service_test.go:87-515. No test covers configured-vs-effective or the demotion paths as transitions.
- Overlaps: Unit-file Environment lines, live process environ, install defaults and the daemon's effective value all record 'what mode is subsystem X in'. sliceCeiling exposes its effective mode on the wire as a bare string (runner/confine_manage.go:864 CeilingMode; compared as "enforce" literals in cmd/aira/tui_top.go:1070, main.go:3840-3853, runner/confine_queue_position_linux.go:682); the other four expose nothing.
- Hierarchy: Child of the daemon process lifecycle (set during starting, fixed while serving). Each subsystem's own runtime machine (watchdog arm/latch/cooldown, ceiling throttled/unthrottled/held, steer raised/baseline) is a child of its mode.
- Explains findings: `process-overhead/process-ends-at-merge-aira-324`, `admission-core/model-contradicts-specs`, `admission-core/booking-stack-collapse`, `capability-product/no-health-verdict`, `daemon-lifecycle/test-seams-in-production-struct`, `daemon-lifecycle/build-skew-invisible-without-proto-bump`, `admission-core/stale-design-comments`, `install-release/reexec-flag-forwarding-by-hand`, `deps-portability/watchdog-absolute-thresholds`
- Should be: **merge**. One type `SubsystemMode` (off, observe, enforce) with one parser `ParseSubsystemMode(envName, default)` in a single file internal/daemon/modes.go, and one table declaring each subsystem: env name, env default, install default, whether ci-shim forces it off. Server holds one `effectiveModes` struct recording, per subsystem, Configured, Effective and DemotionReason; it is logged once at start and returned by a status verb so `aira install --status` and `aira top` ask the daemon instead of parsing /proc environ. The five types, five parsers and the per-loop `mode == ""` checks are deleted. Every observe mode gets an owner and an expiry in the table (finding process-ends-at-merge-aira-324: pin charge left in observe for weeks). Challenge first: with the pending admission rework, pin charge and auto-resize may be deleted outright, which removes two modes.

### outcome-crosscut/9: Daemon start-up configuration (env knobs, declared vs effective)

- Governs: Everything the daemon reads from its environment at start besides the five modes: intervals, small-lane size, VRAM budget, admit wait ceilings, board retention, shim budget. Purpose: operator tuning and test seams. Relevant to the pending slice-limit / WSL RAM change, which must pass through this chain.
- Today: implicit; spans packages: yes
- States: unset -> built-in default; set, valid; set, invalid -> refuse to start (E_CONFIG_INVALID); set, invalid -> log and use default; set, invalid -> silently ignored; set but not read because the owning mode is off
- Transitions: install flag -> resolveDaemonModes (flag > installed unit value > ship default, install.go:665-680) -> rendered Environment= line -> systemd -> process env -> 20+ *FromEnv functions (daemon/paths.go:119-398, small_lane.go:37, pin_charge.go:27-40, shim.go:561, sysmon_vram.go:43, auto_resize.go:45) -> locals in Serve -> possible demotion. Independent path for slice limits: unit MemoryMax/MemoryHigh + drop-ins -> live cgroup values -> daemon reads cgroup.
- State lives in: Installed unit file text; drop-in files; live process environ; ~35 AIRA_* env names read by os.Getenv/LookupEnv in non-intel code; Server fields; the install-mode record for cpu_slots_per_core.
- Writers: internal/install (render, preserve, report), internal/daemon (parse), cmd/aira/dispatcher.go:118 (ad-hoc spawn passes no Env so inherits the client's), internal/store/board.go:29-41 (retention env read in the store layer), internal/runner (AIRA_CONFINE_* client knobs).
- Validation: Three different bad-value policies coexist: refuse start (all *FromEnv in paths.go), log-and-default (AIRA_ADMIT_EXCLUSIVE_WAIT_CEILING, admit.go:119-131), silent ignore (AIRA_BOARD_RETENTION_*, store/board.go:29-41 'when valid'). Mode-off skips validation of dependent values for slice ceiling, OOM steer and pin charge but not for the watchdog (paths.go:171-177 documents the divergence). No single place lists the knobs or shows the effective values.
- Crash or restart: Restart re-reads; an install that fails after rewriting the unit but before restart leaves declared != live (finding live-limit-verify-blocks-daemon-upgrade); a restart by a different launcher changes the effective config.
- Tests: Per-function parse tests. No test of the whole chain flag -> unit -> daemon effective value.
- Overlaps: Subsystem mode (same chain); install machine (unit file state, slice limits); daemon process machine (managed vs ad-hoc launch).
- Hierarchy: Input to the daemon process 'starting' state; parent of Subsystem mode.
- Explains findings: `install-release/live-limit-verify-blocks-daemon-upgrade`, `operational-evidence/live-slice-misconfigured`, `watchdog-killers/slice-effective-config-drift`, `admission-core/slice-high-above-max`, `capability-product/no-health-verdict`, `daemon-lifecycle/test-seams-in-production-struct`, `runner-aitest/env-parsing-triplicated`, `core-entry-app/config-invalid-umbrella`, `install-release/reexec-flag-forwarding-by-hand`
- Should be: **make-explicit**. One `daemon.Config` struct built by one `LoadConfig(env)` in one file, from a declarative table (name, type, default, bounds, bad-value policy = refuse, always). It is immutable after start, logged once, and served by a `daemon-config` status read so install --status compares declared (unit) against effective (daemon) and reports a verdict. The ad-hoc spawn passes an explicit, filtered Env. Slice limits: the daemon reports live memory.max / memory.high and flags high > max as a fail finding. Not a state machine; no helper package needed beyond the table.

### outcome-crosscut/10: Confine / install mode (real-slice, ci-shim, direct)

- Governs: What kind of containment this machine has. Purpose: client, daemon, aitest and install must agree, or a job launches uncontained while the ledger books a scope for it.
- Today: explicit-leaky; spans packages: yes
- States: real-slice (systemd); real-slice (direct: pre-delegated cgroup, no systemd); ci-shim (advisory ledger, no cgroup); no record (treated as real-slice); record unreadable / malformed (treated as real-slice)
- Transitions: Written once by `aira install` (install/mode.go:215-229 shim, :430-435 real, :591-612 direct) after resolveInstallMode (--ci, --ci=shim|direct|auto + capability probe, mode.go:63). Read by the client (runner.ResolveConfineMode, confine_mode.go:293-312, process-cached), the daemon (resolveDaemonConfineMode, daemon/shim.go:506-533, env override first) and aitest (pylib/aitest/admit.py:21 sentinel).
- State lives in: File install-mode record beside state.db (InstallModeRecord.Mode string, confine_mode.go:55-86); env override AIRA_DAEMON_CONFINE_MODE and AIRA_INSTALL_MODE_FILE; Server.confineMode string; sentinel slice name 'ci-shim' (confine_mode.go:39) which doubles as a mode signal; 'direct' has NO state of its own - it is inferred from Capability["direct_slice_path"] != "" (install/mode.go:626, install.go:2497) or from `strings.Contains(record.ResolvedBy, "direct")` and Capability["systemd_user_manager"] (runner/confine_linux.go:538).
- Writers: internal/install/mode.go (sole writer of the file); internal/runner/confine_mode.go (type, read/write helpers); internal/daemon/shim.go (override). Readers in 4 packages plus Python.
- Validation: The record is validated on read (a shim record without a budget is refused). But Mode is an untyped string with two constants while three modes exist; the third is detected by substring match on a free-text provenance field. Absent, malformed and real all collapse to real-slice (shim.go:523-526), so a corrupted shim record flips a container to the real path. The daemon env override returns before reading the record, which is why cpu_slots_per_core needs its own second read (shim.go:535-551).
- Crash or restart: Record written by atomic rename (WriteInstallModeRecord). Install crash between record write and daemon start leaves a record with no daemon; next client spawn reads the record, so it converges. Daemon started by hand with a stale env override disagrees with clients until restart; worker-admit detects this as confine-mode-mismatch (runner/worker_admit_outcome.go:186).
- Tests: install/ci_direct_mode_test.go:214 (resolution precedence), daemon/shim_test.go:412 (daemon reads the record), daemon/worker_admit_test.go:554 (mismatch refusal). Direct-mode detection by substring has no dedicated test found.
- Overlaps: Client cache, daemon field, env override and the file all record the mode; ConfineContainment facet on each job (enforced / advisory) re-states it per run; Subsystem modes are forced off by it.
- Hierarchy: Child of the install machine (written there). Parent of Subsystem mode demotion and of the job-client's choice of launch path (real supervisor vs shim supervisor).
- Explains findings: `runner-confine/no-grace-real-mode`, `install-release/install-size-and-minimum`, `daemon-lifecycle/test-seams-in-production-struct`, `install-release/install-is-two-installers`, `deps-portability/gates-skip-real-cgroup`
- Should be: **make-explicit**. `type ConfineMode` with three values (RealSystemd, RealDirect, Shim) stored in the record's mode field; delete the substring and capability-map inference. One `LoadConfineMode(stateHome) (ConfineMode, Known)` used by client and daemon alike; unreadable is an error (unevaluated), not a silent real. Keep the env override as a test seam only behind a build tag or an explicit `--mode` flag on `daemon serve`. Type and loader stay in one file (internal/runner/confine_mode.go); install remains the only writer.

### outcome-crosscut/11: Daemon launch provenance (managed unit / ad-hoc spawn / hand-run)

- Governs: How this daemon process came to exist and therefore which configuration and restart policy it has.
- Today: implicit; spans packages: yes
- States: managed by systemd unit (AIRA_DAEMON_MANAGED=1, INVOCATION_ID set); shim/direct daemon spawned by install (AIRA_DAEMON_MANAGED=1, no systemd); ad-hoc spawn by a client that found no socket; hand-run `aira daemon serve`; refused: a managed service owns this state
- Transitions: cmd/aira/daemon_command.go:38-60: if AIRA_DAEMON_MANAGED is unset, ask systemctl whether a managed service owns the state and defer/refuse; :65 INVOCATION_ID decides whether to log on lock loss. cmd/aira/dispatcher.go spawns `/proc/self/exe daemon` with inherited env.
- State lives in: Presence of env vars AIRA_DAEMON_MANAGED and INVOCATION_ID; systemd unit enablement; daemon lock file; socket path.
- Writers: internal/install (unit template line 8; mode.go:328,760 for shim/direct spawns), cmd/aira/daemon_command.go, cmd/aira/dispatcher.go.
- Validation: No type; two env vars read at two points mean slightly different things (managed-by-anything vs under-systemd). An ad-hoc daemon is indistinguishable afterwards from a managed one except by reading its environ.
- Crash or restart: Managed: systemd restarts. Ad-hoc: next client respawns with THAT client's env, so config can change across a crash.
- Tests: cmd/aira/daemon_service_test.go, one_daemon_per_state_*_test.go cover the refuse/defer rules.
- Overlaps: Daemon process lifecycle machine (daemon area) - this is its 'origin' attribute; start-up configuration.
- Hierarchy: Attribute of the daemon process machine; should be decided once in its 'starting' state.
- Explains findings: `daemon-lifecycle/test-seams-in-production-struct`, `daemon-lifecycle/lock-probe-steals-startup-lock`, `daemon-lifecycle/build-skew-invisible-without-proto-bump`
- Should be: **merge**. Merge into the daemon process machine as an explicit `Origin` enum computed once at start (unit, install-spawned, ad-hoc, manual) and reported by daemon status. Simplest design fix: delete the ad-hoc client spawn in real mode (the unit is always installed there), leaving two origins.

### outcome-crosscut/12: Project schema mode (none / schema 1 / schema 2)

- Governs: Which engine serves a verb for the current directory: core.Do over the SQLite-indexed ticket store, entry.Run over the stateless entry store, or project-less verbs.
- Today: implicit; spans packages: yes
- States: no project; schema 1; schema 2 with store; config invalid; config found above git root (phantom project)
- Transitions: Discovered per invocation by walking up for .aira/config (internal/app/project.go:483-654); branch points in cmd/aira/main.go:237 and :616 (`Config.Schema == 2`).
- State lives in: .aira/config file field `schema`; discoveredProject in the CLI; raw-JSON peeks at the schema number in three places in app/project.go (:606, :613, :644-654).
- Writers: internal/app/project.go (init writes config); readers cmd/aira/main.go, internal/core/routing.go, internal/entry, cmd/aira/mcp*.go.
- Validation: Integer compared to literal 2 at each branch; no enum; a verb's availability per schema is decided at several call sites.
- Crash or restart: File-based; no mid-transition state (no migration path between schemas).
- Tests: cmd/aira/schema2_guard_test.go, confine_owner_schema2_test.go.
- Overlaps: Verb routing tables (finding verb-routing-in-five-places); ticket and store machines.
- Hierarchy: Parent of the ticket-lifecycle machine choice; input to the dispatcher.
- Explains findings: `arch-layering/three-engines-same-verbs`, `capability-product/two-ticket-stores`, `domain/two-work-item-models`, `core-entry-app/two-ticket-systems-same-verbs`, `core-entry-app/config-walks-above-git-root`, `coordination-worktree/config-walks-above-repo-root`, `arch-layering/verb-routing-in-five-places`
- Should be: **merge**. Preferred: delete by unifying the two work-item models (owner decision already raised by the review). Until then: one `app.ProjectKind` enum resolved once per invocation and one routing table keyed on (verb, kind); discovery stops at the git toplevel.

Left out by the reader: Seen but not analysed in depth, because they belong to other areas or are UI-only:
- Per-subsystem runtime machines under the modes: watchdogState armCount / latched / criticalRun / cooldown (internal/daemon/watchdog.go:103-108, four fields encoding one implicit machine), slice-ceiling unevaluated / unthrottled / throttled plus held snapshot (sliceceiling.go:99-190), oomSteerState, autoResizeState (killers / admission areas).
- ConfineDetachState starting / admitting / running / finished / outcome-unknown and the record.json Terminal flag (internal/runner/confine_detach.go:147-200) - job-client area; only its terminal projection is covered here.
- admitWaiterState (daemon/admit.go:166), admitFastClass (small_lane.go:30), reDeclareOutcome (runner/lease_keeper_linux.go:239), WorkerAdmitOutcome (runner/worker_admit_outcome.go:292), fail-fast trip state - admission area.
- ConfineDeadlineState's six values (runner/confine.go:424-455): listed as a facet vocabulary only; its fire / kill / confirm sequence is a small machine for the killers area.
- store.scanReadOutcome stable / inconclusive (store/scan_read.go:17) and check-dimension map - store area.
- domain finding Verdict confirmed / refuted / plausible, Disposition, RantOutcome, RequirementStatus, ticket Status - tickets area (note the name clash: domain.Verdict is a different concept from the pass/fail/unevaluated verdict; rename one).
- TUI panelStatus loading / ready / error, paletteOutcome, topSortMode, inlineActionState, board search/detail states (cmd/aira/tui_*.go) - TUI area; paletteOutcome is cited above only as a re-encoding of the envelope.
- Client-side AIRA_CONFINE_* switches (AIRA_CONFINE_OWNER, _SLICE, _RESERVE, _CPUWEIGHT_SCHEDULE, no-hints) and identity env (AIRA_SESSION, AIRA_ACTOR, CLAUDE_CODE_SESSION_ID): counted as env knobs, not analysed as machines.
- intel status values (intelclient.StatusUnevaluated is referenced from cmd/aira/confine_wait.go:141) - excluded by the brief; it is a further encoding of 'unevaluated' that should adopt codes.Verdict later.

Not verified (stated as assumptions): the daemon-side confine-wait handler internals (internal/daemon/confine_wait.go) were taken from the review finding, not re-read; the claim that no dedicated test covers 'direct' mode detection by substring is from a name grep only; the encoding counts are a floor from grep, not an exhaustive audit. Stale comments confirmed by reading: internal/daemon/paths.go:236-240 ('default-OFF') and internal/install/install.go:53 ('forced off') versus the enforce default at paths.go:243-244.
