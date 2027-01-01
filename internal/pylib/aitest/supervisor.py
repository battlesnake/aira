"""Fork+admission pytest worker pool supervisor."""

import collections, errno, json, os, selectors, signal, subprocess, sys, time

from aitest.admit import (
    WORKER_ADMIT_REASON_EXCEEDS_CEILING, BrokerLease, WorkerAdmitBroker,
    WorkerAdmitContractViolation, WorkerAdmitDenied, WorkerAdmitRequestInvalid,
    WorkerAdmitTerminal, WorkerAdmitUnavailable, WorkerPlacementFailed,
    _ADMISSION_GRADES, _ADMISSION_LEDGER_ONLY, _ADMISSION_SUB_SCOPE,
    _OUTCOME_CLASS_EXCEPTIONS, _OUTER_SCOPE_SHIM_SENTINEL,
    _describe_outcome, _parse_worker_admit_outcome, read_relay_stderr_bounded,
    release_admit_handle, spawn_legacy_admit_relay, validate_grant,
)
from aitest.protocol import (
    _ADMIT_BLOCKING_WARN_SECONDS, _ADMIT_READ_GRACE_SECONDS, _BOOTSTRAP_CONNECT_RETRY_SECONDS,
    _DEFAULT_ANNOTATION_BYTES, _DEFAULT_CPU_CORES, _DEFAULT_TIME_COST, _DEFAULT_WORKER_OVERHEAD_BYTES,
    _DENIAL_RETRY_SECONDS, _GROWTH_PROBE_INTERVAL_SECONDS, _PLACEMENT_ACK_TIMEOUT_SECONDS,
    _POOL_KEY_SEPARATOR, _REAP_TIMEOUT_SECONDS, _STOP_LINE, _UNKNOWN,
    _cap_bytes, _close_fd, _close_proc_streams, _close_stream, _count_of, _env_bytes, _env_seconds,
    _now_wall_us, _read_scope_stats, _reap_child, _scope_oom_group_killed, _split_dispatch_wait,
    _terminate_process, drain_available_lines as _drain_available_lines, read_line_fd,
)
from aitest.queue import _BATCH_ENV, _DEFAULT_BATCH_MAX_TESTS, _ReadyQueue, _chunk_time_cost, _cut_chunks, _resolve_batch_cap
from aitest.telemetry import (
    build_worker_trace_events, emit_measurement_report, emit_worker_trace,
    format_pool_summary, observe_worker_retirement, pool_summary_fields, report_pool_usage,
)
from aitest.worker import (
    _CHUNK_LINE_PREFIX, _DEFAULT_MAX_TESTS, _EVENT_LINE_PREFIX, _RECYCLE_SUFFIX,
    _ensure_measure_dir, _exit_child, _untag_tuples, _warn_invalid_env, fork_worker, run_worker_loop,
)


def _try_wait4_now(pid):
    try:
        done, _, rusage = os.wait4(pid, os.WNOHANG)
        return bool(done), rusage
    except ChildProcessError:
        return True, None


class Supervisor:
    """Owns collection, pull dispatch, admission, and worker lifecycle."""

    _PLACED_LINE = "__placed__"

    def __init__(self, config=None, initial_env=None):
        self.config = config
        self._initial_env = dict(initial_env) if initial_env else {}
        self._replayed_nodeids, self._unevaluated_reasons = set(), {}
        self.queue, self.attempts, self.results = [], {}, {}
        self.outer_scope, self.admission_mode, self.daemon_available = None, _ADMISSION_SUB_SCOPE, True
        self.max_workers_fallback = max(1, int(self._env("AIRA_AITEST_MAX_WORKERS_FALLBACK", "1")))
        self._fallback_warned = self._admission_terminal_warned = self._cpu_slots_warned = self._swap_cap_warned = False
        self._pidfd_warned, self.items_by_nodeid, self.aira_mem_bytes = set(), {}, {}
        self._worker_overhead_origin = "default"
        self._worker_overhead_bytes = self._resolve_worker_overhead_bytes()
        self._unannotated_anon_peak_max = None
        self._annotated, self._failfast = set(), set()
        self.reservation_need, self.cpu_need, self.time_cost = {}, {}, {}
        self.failfast_triggered, self._chunks, self._batch_cap = None, {}, 1
        self._chunk_lengths_cut, self._chunk_lengths_run = collections.Counter(), collections.Counter()
        self._worker_crashes = self._mid_chunk_crashes = self._unstarted_requeued = 0
        self._oom_group_kills, self._queue_empty_wall_us = 0, None
        self.workers, self._retiring, self._in_run_loop, self._unremoved_scopes = {}, {}, False, set()
        self._run_estimated_bytes, self._run_worker_count = 0, 1
        self._pool_peak_max = self._pool_budget = None
        self._pool_peak_oom = False
        self._pool_peak_samples = self._pool_scoped_workers = 0
        self._pool_peak_records, self._worker_trace_records, self._worker_spans = [], [], []
        self._tests_completed = self._dispatches_measured = self._dispatch_wait_us = 0
        self._run_start_wall_us = self._run_end_wall_us = self._run_cpu_s = None
        self._last_growth_probe, self._broker = 0.0, None

    def _env(self, key, default=""):
        val = os.environ.get(key)
        return val if val is not None else self._initial_env.get(key, default)

    def _env_bytes(self, name, default):
        if name in os.environ:
            return _env_bytes(name, default)
        raw = self._initial_env.get(name, "")
        if not raw.strip():
            return default
        from aitest import _parse_estimated_bytes
        val, ok = _parse_estimated_bytes(raw)
        if not ok:
            sys.stderr.write("aira aitest: %s=%r is not a valid size; using the %d-byte default (K/M/G/T are powers of 1024)\n" % (name, raw, default))
            return default
        return val

    def _env_seconds(self, name, default):
        if name in os.environ:
            return _env_seconds(name, default)
        raw = self._initial_env.get(name, "")
        if not raw:
            return default
        try:
            val = float(raw)
        except ValueError:
            sys.stderr.write("aira aitest: %s has invalid value %r; using default %r\n" % (name, raw, default))
            return default
        if val <= 0:
            sys.stderr.write("aira aitest: %s must be positive (got %r); using default %r\n" % (name, raw, default))
            return default
        return val

    def _resolve_batch_cap(self):
        raw = self._env(_BATCH_ENV, None)
        if raw is None and "AIRA_AITEST_WORKER_MAX_TESTS" not in self._initial_env:
            return _resolve_batch_cap()
        if raw is None:
            cap = _DEFAULT_BATCH_MAX_TESTS
        else:
            try:
                cap = int(raw)
            except ValueError:
                cap = 0
            if cap < 1:
                _warn_invalid_env(_BATCH_ENV, raw, 1)
                return 1
        if cap == 1:
            return 1
        max_raw = self._env("AIRA_AITEST_WORKER_MAX_TESTS", None)
        if max_raw is None:
            max_tests = _DEFAULT_MAX_TESTS
        else:
            try:
                max_tests = int(max_raw)
            except ValueError:
                _warn_invalid_env("AIRA_AITEST_WORKER_MAX_TESTS", max_raw, _DEFAULT_MAX_TESTS)
                max_tests = _DEFAULT_MAX_TESTS
        return min(cap, max(1, max_tests))

    def _resolve_worker_overhead_bytes(self):
        raw = self._env("AIRA_AITEST_WORKER_OVERHEAD_BYTES", "")
        if raw.strip():
            val = self._env_bytes("AIRA_AITEST_WORKER_OVERHEAD_BYTES", _DEFAULT_WORKER_OVERHEAD_BYTES)
            if val <= 0:
                sys.stderr.write("aira aitest: AIRA_AITEST_WORKER_OVERHEAD_BYTES=%r is not a positive size; using the %d-byte default\n" % (raw, _DEFAULT_WORKER_OVERHEAD_BYTES))
                self._worker_overhead_origin = "default"
                return _DEFAULT_WORKER_OVERHEAD_BYTES
            self._worker_overhead_origin = "set"
            return val
        if self._env("AIRA_AITEST_LEARNED_OVERHEAD_BYTES", "").strip():
            learned = self._env_bytes("AIRA_AITEST_LEARNED_OVERHEAD_BYTES", _DEFAULT_WORKER_OVERHEAD_BYTES)
            if learned > 0:
                self._worker_overhead_origin = "learned"
                return learned
        self._worker_overhead_origin = "default"
        return _DEFAULT_WORKER_OVERHEAD_BYTES

    def _need_for(self, nid): return self.reservation_need.get(nid, self._worker_overhead_bytes)
    def _cpu_need_for(self, nid): return self.cpu_need.get(nid, _DEFAULT_CPU_CORES)
    def _time_for(self, nid): return self.time_cost.get(nid, _DEFAULT_TIME_COST)
    def _members(self, entry): return self._chunks.get(entry, (entry,))
    def _pick_class(self, nid): return self._need_for(nid), self._cpu_need_for(nid), self._time_for(nid)
    def _pick_source(self): return (self.reservation_need, self.cpu_need, self.time_cost, self._worker_overhead_bytes)

    def _largest_fitting(self, budget, cpu_budget, *, pop):
        best = self.queue.pick(budget, cpu_budget, pop)
        if best is not None and pop and best not in self._chunks: self.attempts[best] = self.attempts.get(best, 0) + 1
        return best

    @property
    def queue(self): return self._queue
    @queue.setter
    def queue(self, nodeids): self._queue = _ReadyQueue(nodeids, self._pick_class, self._pick_source)

    def _smallest_ready(self):
        best = best_need = None
        for nid in self.queue:
            need = self._need_for(nid)
            if best_need is None or need < best_need: best, best_need = nid, need
        return (None, 0, _DEFAULT_CPU_CORES) if best is None else (best, best_need, self._cpu_need_for(best))

    def bootstrap(self):
        self.outer_scope = self._env("AIRA_AITEST_OUTER_SCOPE", "").strip()
        if not self.outer_scope: return self._disable_daemon("AIRA_AITEST_OUTER_SCOPE is unset")
        admission = self._env("AIRA_AITEST_ADMISSION", "").strip()
        if admission not in _ADMISSION_GRADES:
            return self._disable_daemon("AIRA_AITEST_ADMISSION is %r, which is not in this supervisor's catalogue (launcher and supervisor are out of lockstep)" % (admission,))
        self.admission_mode = admission
        if admission == _ADMISSION_LEDGER_ONLY:
            sys.stderr.write("aira aitest: per-worker admission is LEDGER-ONLY (advisory): every worker is admitted against the container's RAM budget, but there is NO cgroup sub-scope, no memory.max, no kill backstop and no memory-watermark recycling -- a worker that exceeds what it declared is not killed\n")

    def _disable_daemon(self, reason):
        self.daemon_available = False
        if not self._fallback_warned:
            self._fallback_warned = True
            sys.stderr.write("aira aitest: %s -- falling back to n_workers<=%d, UNCONFINED (no per-worker RAM containment)\n" % (reason, self.max_workers_fallback))

    def _fail_queue_terminal(self, reason):
        if not self._admission_terminal_warned:
            self._admission_terminal_warned = True
            sys.stderr.write("aira aitest: %s -- remaining queued tests cannot be admitted; marking them unevaluated rather than waiting forever or running unconfined\n" % reason)
        while self.queue:
            for nid in self._members(self.queue.pop(0)):
                self.results.setdefault(nid, "unevaluated")
                self._unevaluated_reasons.setdefault(nid, reason)

    def collect(self, items):
        self.items_by_nodeid = {item.nodeid: item for item in items}
        from aitest import _aira_cpu_cores_for_item, _aira_failfast_for_item, _aira_mem_bytes_for_item, _aira_time_for_item, _resolve_worker_count
        default_bytes = self._env_bytes("AIRA_AITEST_DEFAULT_BYTES", _DEFAULT_ANNOTATION_BYTES)
        mem_map, annotated, res_need, cpu_need, time_cost, failfast = {}, set(), {}, {}, {}, set()
        for item in items:
            nid = item.nodeid
            val, warn = _aira_mem_bytes_for_item(item, default_bytes)
            cval, cwarn = _aira_cpu_cores_for_item(item, _DEFAULT_CPU_CORES)
            tval, twarn = _aira_time_for_item(item, _DEFAULT_TIME_COST)
            for w in (warn, cwarn, twarn):
                if w: sys.stderr.write(w)
            is_ann = item.get_closest_marker("aira_mem") is not None and warn is None
            if is_ann: annotated.add(nid)
            mem_map[nid], res_need[nid], cpu_need[nid], time_cost[nid] = val, self._worker_overhead_bytes + (val if is_ann else 0), cval, tval
            if _aira_failfast_for_item(item): failfast.add(nid)
        self.aira_mem_bytes, self._annotated = mem_map, annotated
        cap = self._resolve_batch_cap()
        if self._env(_BATCH_ENV, None) is None and cap > 1 and self.config is not None and items:
            try:
                wopt = self.config.getoption("aitest_workers", default=None)
            except Exception:
                wopt = None
            workers = 0
            if wopt is not None:
                try:
                    workers = _resolve_worker_count(str(wopt))
                except Exception:
                    workers = 0
            if workers > 1:
                cap = min(cap, max(1, len(items) // workers))
        self._batch_cap, self._chunks, self._chunk_lengths_cut = cap, {}, collections.Counter()
        if cap == 1:
            queue = [item.nodeid for item in items]
            if queue: self._chunk_lengths_cut[1] = len(queue)
        else:
            queue = []
            for members in _cut_chunks(items, lambda it: (res_need[it.nodeid], cpu_need[it.nodeid], time_cost[it.nodeid], it.nodeid in failfast), cap):
                self._chunk_lengths_cut[len(members)] += 1
                if len(members) == 1:
                    queue.append(members[0])
                else:
                    cid = "\x01chunk:%d" % len(self._chunks)
                    self._chunks[cid] = members
                    res_need[cid], cpu_need[cid], time_cost[cid] = res_need[members[0]], cpu_need[members[0]], _chunk_time_cost(time_cost[members[0]], len(members))
                    queue.append(cid)
        self.queue, self.reservation_need, self.cpu_need, self.time_cost, self._failfast = queue, res_need, cpu_need, time_cost, failfast
        if cap > 1:
            print("aitest: batching: %s in %s, cap %d (%s)" % (_count_of(len(items), "test"), _count_of(len(queue), "chunk"), cap, _BATCH_ENV))

    def next_nodeid(self):
        if not self.queue: return None
        nid = self.queue.pop(0)
        if nid not in self._chunks: self.attempts[nid] = self.attempts.get(nid, 0) + 1
        return nid

    def requeue_once(self, nid):
        if self.attempts.get(nid, 0) >= 2: return False
        self.queue.insert(0, nid)
        return True

    def _parent_scope_id(self):
        if self.outer_scope == _OUTER_SCOPE_SHIM_SENTINEL:
            return _OUTER_SCOPE_SHIM_SENTINEL
        sid = self._env("AIRA_CONFINE_SCOPE_ID", "").strip()
        if sid:
            return sid
        base = os.path.basename((self.outer_scope or "").rstrip("/"))
        if base.startswith(".aira-CONFINE-"):
            return base[len(".aira-"):]
        return ""

    def _get_broker(self):
        if self._env("AIRA_AITEST_WORKER_ADMIT_BROKER", "").strip() != "1": return None
        if type(self)._spawn_admit_relay is not Supervisor._spawn_admit_relay or "_spawn_admit_relay" in self.__dict__: return None
        cmd = self._env("AIRA_AITEST_WORKER_ADMIT_CMD", "")
        if not cmd: return None
        if self._broker is None: self._broker = WorkerAdmitBroker(cmd, env_getter=self._env)
        return self._broker if self._broker.ensure_started() else None

    def _spawn_admit_relay(self, estimated_bytes, estimated_cpu, probe):
        return spawn_legacy_admit_relay(self.outer_scope, self._parent_scope_id(), estimated_bytes, estimated_cpu, probe, command=self._env("AIRA_AITEST_WORKER_ADMIT_CMD", ""))

    def _read_admit_outcome(self, process, blocking):
        fd = process.stdout.fileno()
        if blocking: return read_line_fd(fd, warn_every=self._env_seconds("AIRA_AITEST_ADMIT_WARN_EVERY", _ADMIT_BLOCKING_WARN_SECONDS))
        return read_line_fd(fd, timeout=self._env_seconds("AIRA_AITEST_ADMIT_READ_GRACE", _ADMIT_READ_GRACE_SECONDS))

    def acquire_worker(self, estimated_bytes, estimated_cpu=_DEFAULT_CPU_CORES, blocking=True):
        """Acquire one worker admission lease via broker when available, else legacy relay."""
        if not self.daemon_available: raise WorkerAdmitUnavailable("daemon unavailable")
        broker = self._get_broker()
        if broker is not None:
            outcome, handle = broker.claim(self.outer_scope, self._parent_scope_id(), estimated_bytes, estimated_cpu, blocking)
        else:
            handle = self._spawn_admit_relay(estimated_bytes, estimated_cpu, probe=False)
            raw_line, timed_out = self._read_admit_outcome(handle, blocking)
            raw_line = raw_line.strip()
            if timed_out:
                _terminate_process(handle)
                _close_stream(getattr(handle, "stderr", None))
                sys.stderr.write("aira aitest: worker-admit growth claim did not grant within the read grace; treating as a transient denial, containment preserved\n")
                raise WorkerAdmitDenied("worker-admit state=denied class=contended reason=growth-claim-lost-race")
            if not raw_line:
                _terminate_process(handle)
                diag = read_relay_stderr_bounded(handle)
                raise WorkerAdmitUnavailable("worker-admit relay produced no outcome line [relay stderr: %s]" % (diag.strip() or "none"))
            try: outcome = _parse_worker_admit_outcome(raw_line)
            except WorkerAdmitContractViolation as exc:
                _terminate_process(handle)
                diag = read_relay_stderr_bounded(handle)
                raise WorkerAdmitContractViolation("%s [relay stderr: %s]" % (exc, diag.strip() or "none")) from exc
            if outcome["state"] != "granted":
                _terminate_process(handle)
                diag = read_relay_stderr_bounded(handle)
                exc = _OUTCOME_CLASS_EXCEPTIONS[outcome["class"]](_describe_outcome(outcome, diag))
                exc.reason = outcome.get("reason")
                raise exc
        grant, malformed = self._validate_grant(outcome, outcome.get("containment"))
        if malformed is not None:
            if isinstance(handle, BrokerLease):
                handle.release()
                diag = ""
            else:
                _close_stream(getattr(handle, "stdin", None))
                _terminate_process(handle)
                diag = read_relay_stderr_bounded(handle)
                _close_stream(getattr(handle, "stdout", None))
            self._forget_worker_scope(grant.get("scope"))
            raise WorkerAdmitContractViolation("worker-admit granted outcome is malformed: %s [relay stderr: %s]" % (malformed, diag.strip() or "none"))
        if not isinstance(handle, BrokerLease): _close_stream(getattr(handle, "stderr", None))
        self._note_cpu_slots_state(outcome.get("cpu_slots", ""))
        self._note_swap_cap_state(outcome.get("swap_cap", ""))
        return grant, handle

    def _probe_available(self):
        if not self.daemon_available: raise WorkerAdmitUnavailable("daemon unavailable")
        broker = self._get_broker()
        if broker is not None:
            outcome = broker.probe(self.outer_scope, self._parent_scope_id(), self._run_estimated_bytes, _DEFAULT_CPU_CORES)
            if outcome is None: return None
        else:
            proc = self._spawn_admit_relay(self._run_estimated_bytes, _DEFAULT_CPU_CORES, probe=True)
            line, timed_out = self._read_admit_outcome(proc, blocking=False)
            _terminate_process(proc)
            if timed_out: return None
            line = line.strip()
            if not line: raise WorkerAdmitUnavailable("worker-admit probe produced no outcome line")
            outcome = _parse_worker_admit_outcome(line)
        if outcome.get("reason") == "snapshot":
            if outcome["state"] == "unevaluated": return None
            ab, ac = outcome.get("available_bytes"), outcome.get("available_cpu")
            try: return (int(ab), int(ac)) if (ab is not None and ac is not None) else None
            except ValueError: return None
        exception = _OUTCOME_CLASS_EXCEPTIONS[outcome["class"]]
        if exception is None: raise WorkerAdmitContractViolation("worker-admit probe returned a grant: %s" % _describe_outcome(outcome))
        exc = exception(_describe_outcome(outcome))
        exc.reason = outcome.get("reason")
        raise exc

    def _validate_grant(self, outcome, containment): return validate_grant(outcome, containment, self.admission_mode)

    def _note_cpu_slots_state(self, state):
        if state == "unevaluated" and not self._cpu_slots_warned:
            self._cpu_slots_warned = True
            sys.stderr.write("aira aitest: the daemon could not establish CPU-concurrency governance for this run (cpu_slots=unevaluated); workers are RAM-governed but NOT bounded against other jobs on this machine\n")

    def _note_swap_cap_state(self, state):
        if state == "unavailable" and not self._swap_cap_warned:
            self._swap_cap_warned = True
            sys.stderr.write("aira aitest: the daemon could not bound this run's worker swap (swap_cap=unavailable); a worker that exceeds its memory.max will be reclaimed into swap rather than killed, so per-worker RAM containment is NOT in force for this run\n")

    def _open_pidfd(self, pid):
        opener = getattr(os, "pidfd_open", None)
        if opener is None:
            self._warn_no_pidfd("this Python has no os.pidfd_open (needs 3.9+ on Linux 5.3+)")
            return None
        try: return opener(pid)
        except OSError as exc:
            self._warn_no_pidfd("os.pidfd_open failed for worker %d: %s" % (pid, exc))
            return None

    def _warn_no_pidfd(self, reason):
        key = reason.split(" for worker ")[0]
        if key not in self._pidfd_warned:
            self._pidfd_warned.add(key)
            sys.stderr.write("aira aitest: %s -- crash detection falls back to result-pipe EOF alone for any worker without one, which a test's own forked grandchild can hold open indefinitely (AIRA-40)\n" % reason)

    def _child_close_other_workers_fds(self):
        if self._broker is not None: self._broker.close_fds_in_child()
        for st in self.workers.values():
            _close_stream(st.get("dispatch_write"))
            _close_fd(st.get("result_fd"))
            _close_fd(st.get("pidfd"))
            if not isinstance(st.get("admit_process"), BrokerLease): _close_proc_streams(st.get("admit_process"))
        for entry in self._retiring.values():
            _close_fd(entry.get("pidfd"))
            if not isinstance(entry["state"].get("admit_process"), BrokerLease): _close_proc_streams(entry["state"].get("admit_process"))

    def _cleanup_failed_fork(self, pid, fds, admit_handle, scope, kill=False):
        if kill and pid is not None:
            try: os.kill(pid, signal.SIGKILL)
            except OSError: pass
        for fd in fds: _close_fd(fd)
        if pid is not None: _reap_child(pid)
        release_admit_handle(admit_handle)
        self._forget_worker_scope(scope)

    def _fork_worker_process(self, scope, grant, admit_handle, reservation, cpu, req_us, grant_us):
        d_read = d_write = r_read = r_write = None
        try:
            d_read, d_write = os.pipe()
            r_read, r_write = os.pipe()
            pid, in_child = fork_worker(scope) if grant is not None else ((p := os.fork()), p == 0)
        except BaseException:
            self._cleanup_failed_fork(None, (d_read, d_write, r_read, r_write), admit_handle, scope)
            raise
        if in_child:
            try:
                self._child_close_other_workers_fds()
                os.close(d_write); os.close(r_read)
                if not isinstance(admit_handle, BrokerLease): _close_proc_streams(admit_handle)
                pipe_in, pipe_out = os.fdopen(d_read, "r"), os.fdopen(r_write, "w")
                if scope is not None:
                    pipe_out.write(self._PLACED_LINE + "\n")
                    pipe_out.flush()
                run_worker_loop(scope, self.items_by_nodeid, pipe_in, pipe_out)
            except BaseException: _exit_child(70)
            _exit_child(0)
        os.close(d_read); os.close(r_write)
        state = {"result_fd": r_read, "read_buffer": b"", "result_eof": False}
        if scope is not None: self._await_placement_ack(pid, grant, admit_handle, state, r_read, d_write)
        try:
            os.set_blocking(r_read, False)
            dispatch_stream = os.fdopen(d_write, "w")
        except BaseException:
            self._cleanup_failed_fork(pid, (r_read, d_write), admit_handle, scope, kill=True)
            raise
        state.update({"grant": grant, "admit_process": admit_handle, "dispatch_write": dispatch_stream, "in_flight": None, "reservation": reservation, "request_wall_us": req_us, "granted_wall_us": grant_us, "start_wall_us": _now_wall_us(), "pidfd": self._open_pidfd(pid)})
        if cpu is not None: state["cpu"] = cpu
        self.workers[pid] = state
        return pid

    def spawn_worker(self, estimated_bytes, estimated_cpu=_DEFAULT_CPU_CORES, blocking=True):
        req_us = _now_wall_us()
        grant, handle = self.acquire_worker(estimated_bytes, estimated_cpu, blocking=blocking)
        return self._fork_worker_process(grant["scope"], grant, handle, estimated_bytes, estimated_cpu, req_us, _now_wall_us())

    def _await_placement_ack(self, pid, grant, admit_handle, state, result_read, dispatch_write):
        try:
            ack, timed_out = read_line_fd(result_read, state=state, timeout=self._env_seconds("AIRA_AITEST_PLACEMENT_ACK_TIMEOUT", _PLACEMENT_ACK_TIMEOUT_SECONDS))
        except BaseException:
            self._cleanup_failed_fork(pid, (result_read, dispatch_write), admit_handle, grant["scope"], kill=True)
            raise
        if ack != self._PLACED_LINE:
            self._cleanup_failed_fork(pid, (result_read, dispatch_write), admit_handle, grant["scope"], kill=timed_out)
            if timed_out:
                sys.stderr.write("aira aitest: worker %d did not confirm cgroup placement within the ack timeout and was killed; treating as a transient denial, containment preserved\n" % pid)
                raise WorkerAdmitDenied("worker-admit state=denied class=contended reason=placement-ack-timeout for worker %d" % pid)
            raise WorkerPlacementFailed("worker %d exited before confirming cgroup placement" % pid)

    def _spawn_fallback_worker(self):
        return self._fork_worker_process(None, None, None, None, None, None, None)

    def _is_oversized_for_queue(self, reservation, cpu):
        over_ram, over_cpu = reservation > self._worker_overhead_bytes, cpu > _DEFAULT_CPU_CORES
        if not (over_ram or over_cpu) or not self.queue: return False
        max_need, max_cpu = self.queue.max_fitting_needs(reservation, cpu)
        return max_need > 0 and ((over_ram and max_need < reservation / 2) or (over_cpu and max_cpu < cpu))

    def _stop_and_retire(self, pid, state):
        try:
            state["dispatch_write"].write(_STOP_LINE + "\n")
            state["dispatch_write"].flush()
        except BrokenPipeError: pass
        self._retire_worker(pid, state)

    def _dispatch_to_idle_workers(self):
        retired_oversized = 0
        while True:
            rescan = False
            for pid, state in list(self.workers.items()):
                if self.failfast_triggered is not None: return
                if state["in_flight"] is not None: continue
                res = state.get("reservation")
                if res is None:
                    nid = self.next_nodeid()
                else:
                    cpu = state.get("cpu", _DEFAULT_CPU_CORES)
                    if self.queue and self._is_oversized_for_queue(res, cpu) and retired_oversized < 64:
                        retired_oversized += 1
                        before = set(self.workers)
                        self._stop_and_retire(pid, state)
                        self._replace_worker()
                        rescan = rescan or bool(set(self.workers) - before)
                        continue
                    nid = self._largest_fitting(res, cpu, pop=True)
                    if nid is None and self.queue:
                        rescan = True
                        self._stop_and_retire(pid, state)
                        self._replace_worker()
                        continue
                if nid is None: continue
                members = self._chunks.get(nid)
                if members is not None:
                    line, state["chunk_id"], state["rest"] = _CHUNK_LINE_PREFIX + json.dumps(members), nid, collections.deque(members[1:])
                    nid = members[0]
                    self.attempts[nid] = self.attempts.get(nid, 0) + 1
                else:
                    line, state["chunk_id"], state["rest"] = nid, None, collections.deque()
                state["chunk_pos"], state["in_flight"], state["pending_events"] = 1, nid, []
                try:
                    state["dispatch_write"].write(line + "\n")
                    state["dispatch_write"].flush()
                except BrokenPipeError:
                    rescan = True
                    self._handle_worker_exit(pid, state)
            if not rescan: return

    def _retire_surplus_idle_workers(self):
        idle = [(pid, st) for pid, st in list(self.workers.items()) if st.get("in_flight", _UNKNOWN) is None]
        surplus = len(idle) - len(self.queue)
        if surplus <= 0: return
        idle.sort(key=lambda item: (item[1].get("reservation") or 0, item[1].get("cpu") or 0), reverse=True)
        for pid, state in idle[:surplus]:
            if self.workers.get(pid) is state: self._stop_and_retire(pid, state)

    def _finalize_retired_worker(self, pid, state, rusage):
        observe_worker_retirement(self, pid, state, rusage, pre_read_stats=state.pop("_scope_stats", None))
        release_admit_handle(state.get("admit_process"))
        if state.get("grant") is not None: self._forget_worker_scope(state["grant"].get("scope"))
        self._sweep_unremoved_scopes()

    def _retire_worker(self, pid, state):
        _close_stream(state.get("dispatch_write"))
        _close_fd(state.get("result_fd"))
        self.workers.pop(pid, None)
        pidfd = state.get("pidfd")
        if self._in_run_loop and pidfd is not None:
            done, rusage = _try_wait4_now(pid)
            if done:
                state["pidfd"] = None
                _close_fd(pidfd)
                return self._finalize_retired_worker(pid, state, rusage)
            self._retiring[pid] = {"pidfd": pidfd, "killed": False, "state": state, "deadline": time.monotonic() + self._env_seconds("AIRA_AITEST_REAP_TIMEOUT", _REAP_TIMEOUT_SECONDS)}
            return
        state["pidfd"] = None
        _close_fd(pidfd)
        self._finalize_retired_worker(pid, state, _reap_child(pid))

    def _service_retiring(self, ready_pids=None):
        now, timeout = time.monotonic(), self._env_seconds("AIRA_AITEST_REAP_TIMEOUT", _REAP_TIMEOUT_SECONDS)
        for pid, entry in list(self._retiring.items()):
            if ready_pids is not None and pid not in ready_pids and now < entry["deadline"]: continue
            done, rusage = _try_wait4_now(pid)
            if done or (now >= entry["deadline"] and entry["killed"]):
                self._retiring.pop(pid, None)
                entry["state"]["pidfd"] = None
                _close_fd(entry["pidfd"])
                self._finalize_retired_worker(pid, entry["state"], rusage if done else None)
            elif now >= entry["deadline"]:
                try: signal.pidfd_send_signal(entry["pidfd"], signal.SIGKILL)
                except (AttributeError, OSError):
                    try: os.kill(pid, signal.SIGKILL)
                    except OSError: pass
                entry["killed"], entry["deadline"] = True, now + timeout

    def _drain_retiring(self):
        while self._retiring:
            self._service_retiring(ready_pids=None)
            if not self._retiring: break
            sel = selectors.DefaultSelector()
            try:
                now, wait_s = time.monotonic(), 0.25
                for pid, entry in self._retiring.items():
                    sel.register(entry["pidfd"], selectors.EVENT_READ, pid)
                    wait_s = min(wait_s, max(0.0, entry["deadline"] - now))
                ready_pids = {k.data for k, _ in sel.select(wait_s)}
            finally: sel.close()
            self._service_retiring(ready_pids=ready_pids)

    def _observe_worker_usage(self, grant): observe_worker_retirement(self, 0, {"grant": grant}, None)
    def _record_worker_trace(self, grant, state, pid, rusage): observe_worker_retirement(self, pid, {**state, "grant": grant}, rusage)
    def _emit_worker_trace(self): emit_worker_trace(self)
    def _report_pool_usage(self): report_pool_usage(self, command=self._env("AIRA_AITEST_WORKER_ADMIT_CMD", ""))
    def _emit_measurement_report(self): emit_measurement_report(self)
    def _pool_summary_fields(self, honest): return pool_summary_fields(self, honest)

    def _pool_rootdir_key(self):
        root = None if self.config is None else (getattr(self.config, "rootpath", None) or getattr(self.config, "rootdir", None))
        return "" if root is None else str(root).replace(_POOL_KEY_SEPARATOR, " ")

    def _pool_subject_key(self):
        root_key = self._pool_rootdir_key()
        if not root_key: return ""
        inv = getattr(self.config, "invocation_params", None)
        args = getattr(inv, "args", ()) if inv is not None else ()
        return _POOL_KEY_SEPARATOR.join([root_key] + [str(a).replace(_POOL_KEY_SEPARATOR, " ") for a in args or ()])

    @property
    def _pool_unannotated_anon_peak(self): return self._unannotated_anon_peak_max
    @_pool_unannotated_anon_peak.setter
    def _pool_unannotated_anon_peak(self, value): self._unannotated_anon_peak_max = value

    def pool_summary(self):
        return format_pool_summary(self._worker_spans, self._run_start_wall_us, self._run_end_wall_us, self._run_cpu_s, self._dispatch_wait_us, self._dispatches_measured, self._tests_completed)

    def _forget_worker_scope(self, scope):
        if not scope: return
        try: os.rmdir(scope)
        except FileNotFoundError: self._unremoved_scopes.discard(scope)
        except OSError as exc:
            self._unremoved_scopes.add(scope)
            sys.stderr.write("aira aitest: could not remove worker scope %s: %s (will retry)\n" % (scope, exc))
        else: self._unremoved_scopes.discard(scope)

    def _sweep_unremoved_scopes(self):
        for scope in sorted(self._unremoved_scopes):
            try: os.rmdir(scope)
            except FileNotFoundError: self._unremoved_scopes.discard(scope)
            except OSError: continue
            else: self._unremoved_scopes.discard(scope)

    def _wait_for_admission_or_disable(self, spawn):
        connect_deadline = None
        while self.daemon_available:
            try:
                spawn()
                return
            except WorkerAdmitDenied: connect_deadline = None
            except WorkerAdmitUnavailable as exc:
                if getattr(exc, "reason", None) == "dial-failed":
                    now = time.monotonic()
                    if connect_deadline is None:
                        connect_deadline = now + self._env_seconds("AIRA_AITEST_BOOTSTRAP_RETRY_SECONDS", _BOOTSTRAP_CONNECT_RETRY_SECONDS)
                    if now < connect_deadline:
                        self._sweep_unremoved_scopes()
                        time.sleep(min(0.25, max(0.01, connect_deadline - now)))
                        continue
                return self._disable_daemon(str(exc))
            except WorkerPlacementFailed as exc:
                return self._disable_daemon(str(exc))
            self._sweep_unremoved_scopes()
            time.sleep(_DENIAL_RETRY_SECONDS)

    def _uncovered_queued_needs(self):
        idle = [(st.get("reservation"), st.get("cpu")) for st in self.workers.values() if st.get("in_flight", _UNKNOWN) is None]
        queued = sorted(((self._need_for(n), self._cpu_need_for(n), self._time_for(n)) for n in self.queue), key=lambda x: (x[0], x[1]), reverse=True)
        used, uncovered = [False] * len(idle), []
        for need, cpu, tcost in queued:
            idx = next((i for i, (cb, cc) in enumerate(idle) if not used[i] and (cb is None or cb >= need) and (cc is None or cc >= cpu)), None)
            if idx is not None: used[idx] = True
            else: uncovered.append((tcost, need, cpu))
        uncovered.sort(key=lambda x: (x[0], x[1]), reverse=True)
        return uncovered

    def _try_grow_one(self): return self._try_grow_batch(max_workers=1) > 0

    def _try_grow_batch(self, max_workers=None):
        if not self.daemon_available or not self.queue: return 0
        slots = self._run_worker_count - len(self.workers)
        if max_workers is not None: slots = min(slots, max_workers)
        uncovered = self._uncovered_queued_needs() if slots > 0 else []
        if not uncovered: return 0
        try: available = self._probe_available()
        except WorkerAdmitTerminal as exc:
            self._fail_queue_terminal(str(exc))
            return 0
        except (WorkerAdmitDenied, WorkerAdmitUnavailable, WorkerPlacementFailed): return 0
        if available is None: return 0
        avail_bytes, avail_cpu = available
        plan = []
        for _tcost, need, cpu in uncovered:
            if len(plan) >= slots: break
            if need <= avail_bytes and cpu <= avail_cpu:
                plan.append((need, cpu))
                avail_bytes -= need
                avail_cpu -= cpu
        grown = 0
        for need, cpu in plan:
            try:
                self.spawn_worker(need, cpu, blocking=False)
                grown += 1
            except WorkerAdmitTerminal as exc:
                self._fail_queue_terminal(str(exc)); break
            except WorkerPlacementFailed as exc:
                self._disable_daemon(str(exc)); break
            except (WorkerAdmitDenied, WorkerAdmitUnavailable): break
            except OSError as exc:
                if exc.errno in (errno.EAGAIN, errno.ENOMEM, errno.EMFILE, errno.ENFILE): break
                raise
        return grown

    def _bootstrap_from_empty_pool(self):
        if self._retiring: self._drain_retiring()
        while self.daemon_available and not self.workers and self.queue:
            nid, need, cpu_need = self._smallest_ready()
            if nid is None: return
            try: self._wait_for_admission_or_disable(lambda: self.spawn_worker(need, cpu_need, blocking=True))
            except WorkerAdmitTerminal as exc:
                if isinstance(exc, WorkerAdmitRequestInvalid) and getattr(exc, "reason", None) == WORKER_ADMIT_REASON_EXCEEDS_CEILING:
                    self.queue.remove(nid)
                    members = self._members(nid)
                    knob = "lower its @aira_mem, lower any @aira_cpu, or raise the slice ceiling" if members[0] in self._annotated else "it declares no @aira_mem, so its memory reservation is the per-worker overhead -- lower AIRA_AITEST_WORKER_OVERHEAD_BYTES, add an @aira_mem marker, lower any @aira_cpu marker, or raise the slice ceiling"
                    reason = "the daemon refused this test's reservation (%d bytes / %d CPU cores): one of them exceeds the slice ceiling. If the slice is busy this may clear with less concurrent load; otherwise %s" % (need, cpu_need, knob)
                    for m in members:
                        self.results.setdefault(m, "unevaluated")
                        self._unevaluated_reasons.setdefault(m, reason)
                    continue
                self._fail_queue_terminal(str(exc))
                return
            return

    def _replace_worker(self):
        if self.failfast_triggered is not None or not self.queue: return
        if self.daemon_available:
            if self.workers:
                if not self._pool_covers_the_queue(): self._try_grow_one()
                return
            self._bootstrap_from_empty_pool()
            if self.daemon_available: return
        if len(self.workers) < min(self._run_worker_count, self.max_workers_fallback):
            self._spawn_fallback_worker()

    def _maybe_grow_pool(self):
        if not self.daemon_available or not self.queue or len(self.workers) >= self._run_worker_count or self._pool_covers_the_queue():
            return False
        now = time.monotonic()
        if now - self._last_growth_probe < _GROWTH_PROBE_INTERVAL_SECONDS: return False
        self._last_growth_probe = now
        return self._try_grow_batch() > 0

    def _crash_worker(self, pid, state, msg):
        sys.stderr.write("aira aitest: " + msg + "; treating worker as crashed\n")
        return self._handle_worker_exit(pid, state)

    def _drain_worker(self, pid, state):
        for line in _drain_available_lines(state["result_fd"], state):
            if line.startswith(_EVENT_LINE_PREFIX):
                if state["in_flight"] is None:
                    return self._crash_worker(pid, state, "worker %d sent a report event with no test in flight" % pid)
                try: event = json.loads(line[len(_EVENT_LINE_PREFIX):])
                except ValueError as exc:
                    return self._crash_worker(pid, state, "worker %d sent an unparseable report event while running %r (%s)" % (pid, state["in_flight"], exc))
                state.setdefault("pending_events", []).append(event)
                continue
            recycling = line.endswith(_RECYCLE_SUFFIX)
            if recycling: line = line[:-len(_RECYCLE_SUFFIX)]
            line, waited_us = _split_dispatch_wait(line)
            nid, _, outcome = line.rpartition(" ")
            if nid != state["in_flight"]:
                return self._crash_worker(pid, state, "worker %d reported result for %r while running %r" % (pid, nid, state["in_flight"]))
            materialized = self._materialize_events(state.get("pending_events", ()), nid)
            if materialized is None:
                return self._crash_worker(pid, state, "worker %d sent an invalid report batch for %r" % (pid, nid))
            if nid not in self._annotated:
                for ev in state.get("pending_events", ()):
                    if isinstance(ev, dict) and ev.get("kind") == "logfinish":
                        val = ev.get("unannotated_anon_peak")
                        if isinstance(val, int) and not isinstance(val, bool) and val > 0 and (self._unannotated_anon_peak_max is None or val > self._unannotated_anon_peak_max):
                            self._unannotated_anon_peak_max = val
            for event in materialized: self._replay_event(event)
            state["pending_events"] = []
            self._record_result(nid, outcome)
            rest = state.get("rest")
            if rest and not recycling:
                promoted = rest.popleft()
                state["in_flight"] = promoted
                self.attempts[promoted] = self.attempts.get(promoted, 0) + 1
                state["chunk_pos"] = state.get("chunk_pos", 1) + 1
            else:
                self._chunk_lengths_run[state.get("chunk_pos", 1)] += 1
                state["in_flight"], state["chunk_pos"] = None, 0
            self._tests_completed += 1
            if waited_us is not None:
                self._dispatches_measured += 1
                self._dispatch_wait_us += waited_us
                state["dispatch_wait_us"] = state.get("dispatch_wait_us", 0) + waited_us
                state["dispatches_measured"] = state.get("dispatches_measured", 0) + 1
            if recycling:
                if rest:
                    rem = list(rest)
                    rest.clear()
                    if len(rem) >= 2:
                        self._chunks[state["chunk_id"]] = rem
                        self.time_cost[state["chunk_id"]] = _chunk_time_cost(self._time_for(rem[0]), len(rem))
                        self.queue.insert(0, state["chunk_id"])
                    else:
                        self.queue.insert(0, rem[0])
                    self._unstarted_requeued += len(rem)
                self._retire_worker(pid, state)
                self._replace_worker()
                return
        if state.get("result_eof"): self._handle_worker_exit(pid, state)

    def _materialize_events(self, raw_events, nid):
        if self.config is None: return []
        out = []
        for raw in raw_events:
            try: ev = _untag_tuples(raw)
            except Exception: return None
            if not isinstance(ev, dict) or ev.get("nodeid") != nid: return None
            kind = ev.get("kind")
            if kind in ("logstart", "logfinish"):
                loc = ev.get("location")
                if not isinstance(loc, tuple): return None
                out.append((kind, (nid, loc)))
            elif kind == "report":
                data = ev.get("data")
                if not isinstance(data, dict) or data.get("$report_type") != "TestReport": return None
                try: rep = self.config.hook.pytest_report_from_serializable(config=self.config, data=data)
                except Exception: return None
                if rep is None or getattr(rep, "nodeid", None) != nid: return None
                out.append(("report", rep))
            else: return None
        return out

    def _replay_event(self, event):
        kind, payload = event
        if kind == "report":
            self.config.hook.pytest_runtest_logreport(report=payload)
            self._replayed_nodeids.add(payload.nodeid)
        elif kind == "logstart":
            self.config.hook.pytest_runtest_logstart(nodeid=payload[0], location=payload[1])
        else:
            self.config.hook.pytest_runtest_logfinish(nodeid=payload[0], location=payload[1])

    def _synthesize_unevaluated_reports(self):
        if self.config is None: return
        from pytest import TestReport
        for nid, item in self.items_by_nodeid.items():
            if self.results.get(nid, "unevaluated") != "unevaluated" or nid in self._replayed_nodeids: continue
            reason = self._unevaluated_reasons.get(nid, "no worker ever reported a result for it")
            loc = getattr(item, "location", None)
            if not isinstance(loc, tuple) or len(loc) != 3: loc = (nid.split("::")[0], None, nid)
            now = time.time()
            rep = TestReport(nodeid=nid, location=loc, keywords={n: 1 for n in getattr(item, "keywords", ())}, outcome="failed", longrepr="unevaluated: %s" % reason, when="call", sections=[], duration=0.0, start=now, stop=now, user_properties=[])
            self.config.hook.pytest_runtest_logstart(nodeid=nid, location=loc)
            self.config.hook.pytest_runtest_logreport(report=rep)
            self.config.hook.pytest_runtest_logfinish(nodeid=nid, location=loc)
            self._replayed_nodeids.add(nid)

    def _record_result(self, nid, outcome):
        self.results[nid] = outcome
        if self.failfast_triggered is None and outcome in ("failed", "error") and nid in self._failfast:
            self.failfast_triggered = nid

    def _abort_pool(self):
        for pid, st in list(self.workers.items()):
            if st.get("in_flight") is not None:
                self._unevaluated_reasons.setdefault(st["in_flight"], "killed by the fail-fast abort (tripped by %s)" % self.failfast_triggered)
                self._chunk_lengths_run[max(st.get("chunk_pos", 0) - 1, 0)] += 1
            for m in st.get("rest") or ():
                self._unevaluated_reasons.setdefault(m, "no result before the fail-fast abort (tripped by %s) stopped the pool" % self.failfast_triggered)
            try: os.kill(pid, signal.SIGKILL)
            except OSError: pass
            self._retire_worker(pid, st)

    def _handle_worker_exit(self, pid, state):
        nid, cpos = state["in_flight"], state.get("chunk_pos", 0)
        self._worker_crashes += 1
        if cpos > 1:
            self._mid_chunk_crashes += 1
            then = "not retrying it: the fail-fast abort (tripped by %s) stops the pool" % self.failfast_triggered if self.failfast_triggered is not None else "retrying it alone"
            sys.stderr.write("aira aitest: worker %d was lost while running item %d of a chunk (%s); %s had run with shared fixtures alive; %s\n" % (pid, cpos, nid, _count_of(cpos - 1, "earlier item"), then))
        if nid is not None: self._chunk_lengths_run[max(cpos - 1, 0)] += 1
        rest, grant = state.get("rest") or (), state.get("grant")
        scope = grant.get("scope") if grant else None
        scope_stats = _read_scope_stats(scope) if scope else None
        if scope_stats is not None: state["_scope_stats"] = scope_stats
        was_oom = bool(scope_stats and scope_stats[1])
        failed_cap = state.get("reservation") or _cap_bytes(grant.get("memory_max") if grant else None) or 0
        death = self._describe_worker_death(pid, state)
        if state.get("pidfd") is not None:
            try: signal.pidfd_send_signal(state["pidfd"], signal.SIGKILL)
            except OSError: pass
        self._retire_worker(pid, state)
        for m in reversed(rest): self.queue.insert(0, m)
        self._unstarted_requeued += len(rest)
        if nid is not None and was_oom and failed_cap > 0:
            raised = max(2 * failed_cap, self._worker_overhead_bytes)
            if raised > self._need_for(nid): self.reservation_need = {**self.reservation_need, nid: raised}
        if nid is not None and not self.requeue_once(nid):
            self.results[nid] = "unevaluated"
            self._unevaluated_reasons.setdefault(nid, death)
            if self.failfast_triggered is None and nid in self._failfast: self.failfast_triggered = nid
        self._replace_worker()

    def _describe_worker_death(self, pid, state):
        generic = "worker %d stopped reporting while running it, and the one retry did too" % pid
        grant = state.get("grant")
        scope = grant.get("scope") if grant else None
        if not scope: return generic
        cached = state.get("_scope_stats")
        if not (cached[1] if cached is not None else _scope_oom_group_killed(scope)): return generic
        remedy = "raise its @aira_mem marker (or the slice ceiling)" if state.get("in_flight") in self._annotated else "this test declares no @aira_mem, so its cap is the per-worker overhead -- raise AIRA_AITEST_WORKER_OVERHEAD_BYTES or add an @aira_mem marker"
        return "worker %d was killed by its own per-worker memory cap (memory.max=%s bytes); %s, and the one retry was too" % (pid, grant.get("memory_max", "unknown"), remedy)

    def _service_ready_workers(self, ready, res_owners, pid_owners):
        ready = set(ready)
        for fd, (pid, st) in res_owners.items():
            if fd in ready and self.workers.get(pid) is st: self._drain_worker(pid, st)
        for fd, (pid, st) in pid_owners.items():
            if fd in ready and self.workers.get(pid) is st:
                self._drain_worker(pid, st)
                if self.workers.get(pid) is st: self._handle_worker_exit(pid, st)

    def _pool_covers_the_queue(self): return not self._uncovered_queued_needs()

    def run(self, estimated_bytes, worker_count=1):
        self._run_start_wall_us, cpu_start = _now_wall_us(), time.process_time()
        _ensure_measure_dir()
        mdir = self._env("AIRA_AITEST_MEASURE_DIR", "").strip()
        if mdir:
            try: os.makedirs(mdir, exist_ok=True)
            except OSError: pass
        self.bootstrap()
        import gc; gc.freeze()
        self._run_estimated_bytes, self._run_worker_count, self._in_run_loop = estimated_bytes, worker_count, True
        try:
            if self.daemon_available:
                if self._try_grow_batch() > 0: self._dispatch_to_idle_workers()
                if self.daemon_available and not self.workers and self.queue: self._bootstrap_from_empty_pool()
            if not self.daemon_available:
                for _ in range(max(0, min(worker_count, self.max_workers_fallback) - len(self.workers))):
                    if self._pool_covers_the_queue(): break
                    self._spawn_fallback_worker()
            self._dispatch_to_idle_workers()
            self._retire_surplus_idle_workers()
            while self.workers or self._retiring:
                if self._queue_empty_wall_us is None and not self.queue: self._queue_empty_wall_us = _now_wall_us()
                if self.failfast_triggered is not None:
                    self._abort_pool()
                    break
                if not self.workers:
                    self._drain_retiring()
                    if self.queue:
                        self._replace_worker()
                        self._dispatch_to_idle_workers()
                    continue
                res_owners = {st["result_fd"]: (pid, st) for pid, st in self.workers.items()}
                pid_owners = {st["pidfd"]: (pid, st) for pid, st in self.workers.items() if st.get("pidfd") is not None}
                sel = selectors.DefaultSelector()
                try:
                    for fd in res_owners: sel.register(fd, selectors.EVENT_READ, ("live", fd))
                    for fd in pid_owners: sel.register(fd, selectors.EVENT_READ, ("live", fd))
                    now, wait_s = time.monotonic(), 1.0
                    for rpid, entry in self._retiring.items():
                        sel.register(entry["pidfd"], selectors.EVENT_READ, ("retiring", rpid))
                        wait_s = min(wait_s, max(0.0, entry["deadline"] - now))
                    events = sel.select(wait_s)
                finally: sel.close()
                ready_live = {ident for k, _ in events for kind, ident in (k.data,) if kind == "live"}
                ready_retiring = {ident for k, _ in events for kind, ident in (k.data,) if kind == "retiring"}
                if self._retiring: self._service_retiring(ready_pids=ready_retiring)
                if self._maybe_grow_pool(): self._dispatch_to_idle_workers()
                if ready_live:
                    self._service_ready_workers(ready_live, res_owners, pid_owners)
                    if self.failfast_triggered is not None:
                        self._abort_pool()
                        break
                    self._dispatch_to_idle_workers()
                self._retire_surplus_idle_workers()
        finally:
            self._drain_retiring()
            self._in_run_loop = False
            if self._broker is not None: self._broker.close()
        self._run_end_wall_us, self._run_cpu_s = _now_wall_us(), time.process_time() - cpu_start
        self._report_pool_usage()
        self._emit_measurement_report()
        self._emit_worker_trace()
        self._synthesize_unevaluated_reports()
        return self.results
