"""Worker admission outcome vocabulary, grant validation, and broker/legacy clients."""

import errno, json, os, subprocess, sys, urllib.parse
from aitest.protocol import (
    _ADMIT_BLOCKING_WARN_SECONDS, _ADMIT_READ_GRACE_SECONDS, _DEFAULT_CPU_CORES,
    _close_proc_streams, _close_stream, _env_seconds, _terminate_process, read_line_fd,
)

_SPECULATIVE_MAX_WAIT, _BROKER_READY_TIMEOUT_SECONDS = "0s", 2.0

class WorkerAdmitUnavailable(Exception): pass
class WorkerAdmitDenied(Exception): pass
class WorkerAdmitTerminal(Exception): pass
class WorkerAdmitRequestInvalid(WorkerAdmitTerminal): pass
class WorkerAdmitContractViolation(WorkerAdmitTerminal): pass
class WorkerPlacementFailed(Exception): pass

# Pinned against Go internal/runner/worker_admit_outcome.go by worker_admit_channel_test.go.
_OUTCOME_MARKER = "aira-worker-admit"
WORKER_ADMIT_REASON_EXCEEDS_CEILING = "exceeds-ceiling"
_OUTER_SCOPE_SHIM_SENTINEL = "ci-shim"

_OUTCOME_STATES = frozenset((
    "granted", "denied", "timeout", "unevaluated",
    "unavailable", "argument-invalid", "placement-failed",
))
_OUTCOME_CLASS_EXCEPTIONS = {
    "granted": None,
    "contended": WorkerAdmitDenied,
    "request-invalid": WorkerAdmitRequestInvalid,
    "admission-unusable": WorkerAdmitUnavailable,
    "placement-failed": WorkerPlacementFailed,
    "contract-violation": WorkerAdmitContractViolation,
}
_OUTCOME_CONTAINMENTS = frozenset((
    "enforced", "advisory(ci-shim,no-cgroup,no-kill-backstop)",
))
_ADVISORY = "advisory(ci-shim,no-cgroup,no-kill-backstop)"
_OUTCOME_GRANT_REQUIRED = {"enforced": ("scope", "worker_id", "memory_max"), _ADVISORY: ("worker_id", "reserved")}
_OUTCOME_GRANT_FORBIDDEN = {"enforced": ("reserved",), _ADVISORY: ("scope", "memory_max")}
_OUTCOME_GRANT_POSITIVE_INTS = {"enforced": ("memory_max",), _ADVISORY: ("reserved",)}
_ADMISSION_SUB_SCOPE, _ADMISSION_LEDGER_ONLY = "cgroup-sub-scope", "ledger-only"
_ADMISSION_GRADES = frozenset((
    "cgroup-sub-scope", "ledger-only",
))
_ADMISSION_FOR_CONTAINMENT = {
    "enforced": _ADMISSION_SUB_SCOPE,
    "advisory(ci-shim,no-cgroup,no-kill-backstop)": _ADMISSION_LEDGER_ONLY,
}


def _describe_outcome(fields, diagnostic=""):
    text = "worker-admit state=%s class=%s reason=%s" % (fields.get("state", "?"), fields.get("class", "?"), fields.get("reason", "?"))
    if fields.get("detail"): text += ": " + fields["detail"]
    diag = (diagnostic or "").strip()
    return text + (" [relay stderr: %s]" % diag if diag else "")

def _validate_outcome_state_class(state, klass):
    if state not in _OUTCOME_STATES:
        raise WorkerAdmitContractViolation("worker-admit outcome state %r is not in this supervisor's catalogue" % state)
    if klass not in _OUTCOME_CLASS_EXCEPTIONS:
        raise WorkerAdmitContractViolation("worker-admit outcome class %r is not in this supervisor's catalogue" % klass)
    if (state == "granted") != (klass == "granted"):
        raise WorkerAdmitContractViolation("worker-admit outcome state %r and class %r disagree about grantedness" % (state, klass))

def _parse_worker_admit_outcome(line):
    tokens = line.split()
    if not tokens or tokens[0] != _OUTCOME_MARKER:
        raise WorkerAdmitContractViolation("worker-admit outcome line is not a worker-admit outcome: %r" % line)
    fields = {}
    for token in tokens[1:]:
        key, sep, raw = token.partition("=")
        if not sep or not key:
            raise WorkerAdmitContractViolation("worker-admit outcome token %r is not key=value" % token)
        fields[key] = urllib.parse.unquote_plus(raw)
    _validate_outcome_state_class(fields.get("state"), fields.get("class"))
    return fields

def outcome_from_broker_json(obj):
    if not isinstance(obj, dict):
        raise WorkerAdmitContractViolation("broker response is not a JSON object: %r" % (obj,))
    _validate_outcome_state_class(obj.get("state"), obj.get("class"))
    fields = {"state": obj["state"], "class": obj["class"]}
    for src, dst in (("reason", "reason"), ("detail", "detail"), ("worker_id", "worker_id"), ("scope_path", "scope"), ("containment", "containment"), ("swap_cap", "swap_cap"), ("cpu_slots", "cpu_slots"), ("parent_scope_id", "parent_scope_id"), ("lease_id", "lease_id")):
        if obj.get(src) not in (None, ""): fields[dst] = str(obj[src])
    for k in ("memory_max", "reserved"):
        if obj.get(k) not in (None, 0): fields[k] = str(obj[k])
    for k in ("available_bytes", "available_cpu"):
        if obj.get(k) is not None: fields[k] = str(obj[k])
    return fields

def validate_grant(outcome, containment, admission_mode):
    if containment not in _OUTCOME_CONTAINMENTS:
        return {"scope": outcome.get("scope")}, "containment %r is not in this supervisor's catalogue" % (containment,)
    grant = {k: outcome[k] for k in _OUTCOME_GRANT_REQUIRED[containment] if k in outcome}
    grant["containment"], grant["scope"] = containment, (outcome.get("scope") if containment == "enforced" else None)
    expected = _ADMISSION_FOR_CONTAINMENT[containment]
    if expected != admission_mode:
        return grant, "grant containment %r implies %r backend, but bootstrapped into %r" % (containment, expected, admission_mode)
    forbidden = [k for k in _OUTCOME_GRANT_FORBIDDEN[containment] if k in outcome]
    if forbidden: return grant, "containment %r must not carry %s" % (containment, ", ".join(sorted(forbidden)))
    missing = [k for k in _OUTCOME_GRANT_REQUIRED[containment] if k not in outcome]
    if missing: return grant, "missing required field%s: %s" % ("s" if len(missing) != 1 else "", ", ".join(missing))
    for key in _OUTCOME_GRANT_POSITIVE_INTS[containment]:
        try:
            if int(grant[key]) <= 0: return grant, "%s must be a positive integer (got %r)" % (key, grant[key])
        except ValueError as exc:
            return grant, "%s must be a positive integer (got %r: %s)" % (key, grant[key], exc)
    return grant, None

def read_relay_stderr_bounded(process, limit=4096):
    err = getattr(process, "stderr", None)
    if err is None or getattr(err, "closed", False): return ""
    try: return err.read(limit).decode("utf-8", "replace")
    except Exception: return ""
    finally: _close_stream(err)


class BrokerLease:
    __slots__ = ("_broker", "lease_id", "_released")
    def __init__(self, broker, lease_id): self._broker, self.lease_id, self._released = broker, lease_id, False
    def release(self):
        if not self._released:
            self._released = True
            self._broker.release(self.lease_id)


def _reject_proc_self_exe(command):
    if (command or "").strip() == "/proc/self/exe":
        raise WorkerAdmitContractViolation(
            "AIRA_AITEST_WORKER_ADMIT_CMD is '/proc/self/exe', which resolves to the Python "
            "interpreter instead of aira (launcher binary was likely replaced while queued)"
        )


def _env_seconds_with(name, default, env_getter=None):
    if env_getter is None or name in os.environ:
        return _env_seconds(name, default)
    raw = env_getter(name, "")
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


class WorkerAdmitBroker:
    """Multiplexed NDJSON client for `aira worker-admit-broker`."""

    def __init__(self, command, env_getter=None):
        self._command, self._process, self._env_getter = command, None, env_getter
        self._read_state, self._buffered, self._seq, self._disabled = {"read_buffer": b"", "result_eof": False}, {}, 0, False

    @property
    def alive(self): return self._process is not None and self._process.poll() is None

    def ensure_started(self):
        _reject_proc_self_exe(self._command)
        if self._disabled: return False
        if self.alive: return True
        self._reset_process()
        try:
            proc = subprocess.Popen([self._command, "worker-admit-broker"], stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, close_fds=True)
            self._process, self._read_state, self._buffered = proc, {"read_buffer": b"", "result_eof": False}, {}
            line, timed_out = read_line_fd(proc.stdout.fileno(), self._read_state, timeout=_BROKER_READY_TIMEOUT_SECONDS)
            hello = json.loads(line) if (line and not timed_out) else None
            if isinstance(hello, dict) and hello.get("op") == "ready" and hello.get("version") == 1:
                return True
        except (OSError, ValueError): pass
        self._reset_process()
        self._disabled = True
        return False

    def _next_id(self):
        self._seq += 1
        return str(self._seq)

    def _send(self, payload):
        try:
            self._process.stdin.write((json.dumps(payload, separators=(",", ":")) + "\n").encode("utf-8"))
            self._process.stdin.flush()
        except OSError as exc:
            self._reset_process()
            raise WorkerAdmitUnavailable("worker-admit-broker write failed: %s" % exc) from exc

    def _read_response(self, req_id, timeout=None, warn_every=None):
        if req_id in self._buffered: return self._buffered.pop(req_id), False
        fd = self._process.stdout.fileno()
        while True:
            line, timed_out = read_line_fd(fd, self._read_state, timeout=timeout, warn_every=warn_every)
            if timed_out: return None, True
            if not line:
                self._reset_process()
                raise WorkerAdmitUnavailable("worker-admit-broker exited unexpectedly")
            try: obj = json.loads(line)
            except ValueError as exc:
                self._reset_process()
                raise WorkerAdmitContractViolation("worker-admit-broker malformed JSON: %r" % line) from exc
            if not isinstance(obj, dict):
                self._reset_process()
                raise WorkerAdmitContractViolation("worker-admit-broker non-object frame: %r" % line)
            resp_id = obj.get("id")
            if resp_id == req_id: return obj, False
            if obj.get("op") == "claim" and obj.get("state") == "granted" and obj.get("lease_id") and self.alive:
                try: self._send({"id": self._next_id(), "op": "release", "lease_id": obj["lease_id"]})
                except WorkerAdmitUnavailable: pass
            elif resp_id is not None:
                self._buffered[resp_id] = obj

    def _admit_req(self, op, outer_scope, parent_scope_id, estimated_bytes, estimated_cpu, **extra):
        req_id = self._next_id()
        self._send({"id": req_id, "op": op, "job_id": str(os.getpid()), "outer_scope": outer_scope, "parent_scope_id": parent_scope_id, "estimated_bytes": estimated_bytes, "estimated_cpu": estimated_cpu, **extra})
        return req_id

    def probe(self, outer_scope, parent_scope_id, estimated_bytes, estimated_cpu=_DEFAULT_CPU_CORES):
        grace = _env_seconds_with("AIRA_AITEST_ADMIT_READ_GRACE", _ADMIT_READ_GRACE_SECONDS, self._env_getter)
        req_id = self._admit_req("probe", outer_scope, parent_scope_id, estimated_bytes, estimated_cpu)
        resp, timed_out = self._read_response(req_id, timeout=grace)
        if timed_out:
            self.cancel(req_id)
            return None
        return outcome_from_broker_json(resp)

    def claim(self, outer_scope, parent_scope_id, estimated_bytes, estimated_cpu, blocking):
        grace = _env_seconds_with("AIRA_AITEST_ADMIT_READ_GRACE", _ADMIT_READ_GRACE_SECONDS, self._env_getter)
        req_id = self._admit_req("claim", outer_scope, parent_scope_id, estimated_bytes, estimated_cpu, **({} if blocking else {"max_wait_ms": max(1, int(grace * 1000))}))
        if blocking:
            resp, _ = self._read_response(req_id, warn_every=_env_seconds_with("AIRA_AITEST_ADMIT_WARN_EVERY", _ADMIT_BLOCKING_WARN_SECONDS, self._env_getter))
        else:
            resp, timed_out = self._read_response(req_id, timeout=grace + 0.5)
            if timed_out:
                self.cancel(req_id)
                raise WorkerAdmitDenied("worker-admit state=denied class=contended reason=growth-claim-lost-race")
        outcome = outcome_from_broker_json(resp)
        if outcome["state"] != "granted":
            exc = _OUTCOME_CLASS_EXCEPTIONS[outcome["class"]](_describe_outcome(outcome))
            exc.reason = outcome.get("reason")
            raise exc
        return outcome, BrokerLease(self, outcome.get("lease_id") or outcome.get("worker_id") or req_id)

    def _control(self, op, **fields):
        if self.alive:
            req_id = self._next_id()
            try:
                self._send({"id": req_id, "op": op, **fields})
                self._read_response(req_id, timeout=1.0)
            except Exception: pass

    def release(self, lease_id): self._control("release", lease_id=lease_id)
    def cancel(self, target_id): self._control("cancel", target_id=target_id)
    def close_fds_in_child(self): _close_proc_streams(self._process)

    def close(self):
        if self.alive:
            try: self._send({"id": self._next_id(), "op": "shutdown"})
            except Exception: pass
        self._reset_process()

    def _reset_process(self):
        proc, self._process = self._process, None
        if proc is not None:
            _close_proc_streams(proc)
            _terminate_process(proc)


def spawn_legacy_admit_relay(outer_scope, parent_scope_id, estimated_bytes, estimated_cpu, probe, command=None):
    if command is None:
        command = os.environ.get("AIRA_AITEST_WORKER_ADMIT_CMD", "")
    if not command: raise WorkerAdmitUnavailable("AIRA_AITEST_WORKER_ADMIT_CMD is unset")
    _reject_proc_self_exe(command)
    argv = [command, "worker-admit", "--job-id", str(os.getpid()), "--outer-scope", outer_scope, "--estimated-bytes", str(estimated_bytes), "--estimated-cpu", str(estimated_cpu), "--parent-scope-id", parent_scope_id] + (["--max-wait", _SPECULATIVE_MAX_WAIT] if probe else [])
    try:
        return subprocess.Popen(argv, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL if probe else subprocess.PIPE, close_fds=True)
    except OSError as exc:
        if exc.errno in (errno.EAGAIN, errno.ENOMEM):
            raise WorkerAdmitDenied("worker-admit state=denied class=contended reason=fork-unavailable: %s" % exc)
        raise WorkerAdmitUnavailable(str(exc))

def release_admit_handle(handle):
    if handle is None: return
    if isinstance(handle, BrokerLease): return handle.release()
    _close_stream(getattr(handle, "stdin", None))
    _terminate_process(handle)
    _close_stream(getattr(handle, "stdout", None))
    _close_stream(getattr(handle, "stderr", None))
