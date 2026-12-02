"""Tests for ws5 multi-session throughput, broker protocol, and crash/robustness fixes."""

import errno
import json
import os
import subprocess
import sys
import time

import pytest

import aitest.protocol as protocol_module
import aitest.supervisor as supervisor_module
import aitest.worker as worker_module
from aitest.admit import BrokerLease, WorkerAdmitBroker, WorkerAdmitDenied, WorkerAdmitUnavailable
from aitest.queue import _DEFAULT_BATCH_MAX_TESTS, _resolve_batch_cap
from aitest.supervisor import Supervisor
from aitest.test_supervisor import _write_stub


def _mock_broker_script(path, outer_dir, log_path):
    return _write_stub(path, f"""
import json, os, sys
log = {str(log_path)!r}
outer = {str(outer_dir)!r}
def record(entry):
    with open(log, "a", encoding="utf-8") as f:
        f.write(json.dumps(entry) + "\\n")
if len(sys.argv) < 2 or sys.argv[1] != "worker-admit-broker":
    sys.exit(2)
sys.stdout.write(json.dumps({{"op": "ready", "version": 1}}) + "\\n")
sys.stdout.flush()
leases = {{}}
seq = 0
for raw in sys.stdin:
    raw = raw.strip()
    if not raw:
        continue
    req = json.loads(raw)
    record(req)
    op = req.get("op")
    rid = req.get("id", "")
    if op == "probe":
        resp = {{"id": rid, "op": "probe", "state": "denied", "class": "contended", "reason": "snapshot",
                "available_bytes": 2 * (1 << 30), "available_cpu": 4}}
    elif op == "claim":
        seq += 1
        lid = "lease-%d" % seq
        scope = os.path.join(outer, "worker-scope-%d" % seq)
        os.makedirs(scope, exist_ok=True)
        leases[lid] = scope
        resp = {{"id": rid, "op": "claim", "lease_id": lid, "state": "granted", "class": "granted",
                "containment": "enforced", "worker_id": str(seq), "scope_path": scope,
                "memory_max": int(req.get("estimated_bytes", 1 << 20))}}
    elif op == "release":
        lid = req.get("lease_id", "")
        released = lid in leases
        leases.pop(lid, None)
        resp = {{"id": rid, "op": "release", "ok": True, "released": released}}
    elif op == "cancel":
        resp = {{"id": rid, "op": "cancel", "ok": True, "cancelled": True}}
    elif op == "shutdown":
        leases.clear()
        resp = {{"id": rid, "op": "shutdown", "ok": True}}
        sys.stdout.write(json.dumps(resp) + "\\n")
        sys.stdout.flush()
        break
    else:
        resp = {{"id": rid, "op": op, "state": "argument-invalid", "class": "request-invalid", "reason": "arguments-invalid"}}
    sys.stdout.write(json.dumps(resp) + "\\n")
    sys.stdout.flush()
""")


def test_broker_end_to_end_probe_claim_release_and_shutdown(tmp_path, monkeypatch, pytester):
    outer = tmp_path / "outer"
    outer.mkdir()
    log_path = tmp_path / "broker.jsonl"
    broker_cmd = _mock_broker_script(tmp_path / "fake-aira", outer, log_path)

    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", str(outer))
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "cgroup-sub-scope")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", broker_cmd)
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_BROKER", "1")
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")
    monkeypatch.setenv("AIRA_AITEST_WORKER_OVERHEAD_BYTES", "128M")

    # Skip real cgroup.procs write in the mock scope dir.
    monkeypatch.setattr(worker_module, "place_self", lambda _scope: None)

    items = pytester.getitems("""
        def test_one(): assert True
        def test_two(): assert True
        def test_three(): assert True
    """)
    sup = Supervisor()
    sup.collect(items)
    results = sup.run(estimated_bytes=128 << 20, worker_count=2)

    assert results == {item.nodeid: "passed" for item in items}
    ops = [json.loads(line) for line in log_path.read_text().splitlines()]
    op_names = [o["op"] for o in ops]
    assert op_names[0] == "probe"
    assert op_names.count("probe") == 1, "batch-grow must spawn both workers from ONE probe"
    assert op_names.count("claim") == 2
    assert op_names.count("release") == 2, "every granted lease must be explicitly released"
    assert op_names[-1] == "shutdown"


def test_broker_falls_back_to_legacy_cli_when_binary_lacks_broker(tmp_path, monkeypatch):
    outer = tmp_path / "outer"
    outer.mkdir()
    legacy = _write_stub(tmp_path / "legacy-aira", f"""
import os, sys
if len(sys.argv) >= 2 and sys.argv[1] == "worker-admit-broker":
    sys.stderr.write("unknown command worker-admit-broker\\n")
    sys.exit(2)
scope = os.path.join({str(outer)!r}, "worker-scope-1")
os.makedirs(scope, exist_ok=True)
print("aira-worker-admit state=granted class=granted containment=enforced scope=%s worker_id=1 memory_max=1048576" % scope)
sys.stdout.flush()
sys.stdin.buffer.read()
""")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", legacy)
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_BROKER", "1")
    sup = Supervisor()
    sup.outer_scope = str(outer)
    grant, proc = sup.acquire_worker(1 << 20)
    try:
        assert grant["worker_id"] == "1"
        assert not isinstance(proc, BrokerLease)
        assert sup._broker is not None and sup._broker._disabled is True
    finally:
        proc.stdin.close()
        proc.wait(timeout=5)


def test_surplus_idle_workers_retire_immediately_during_drain_tail(monkeypatch):
    sup = Supervisor()
    retired = []
    monkeypatch.setattr(sup, "_stop_and_retire", lambda pid, st: (retired.append(pid), sup.workers.pop(pid, None)))
    sup.queue = []
    sup.workers = {
        1: {"in_flight": "slow_test", "reservation": 512 << 20, "cpu": 1},
        2: {"in_flight": None, "reservation": 512 << 20, "cpu": 1},
        3: {"in_flight": None, "reservation": 1024 << 20, "cpu": 2},
    }
    sup._retire_surplus_idle_workers()
    assert retired == [3, 2], "largest surplus idle workers must retire immediately when queue empties"
    assert list(sup.workers) == [1]


def test_surplus_idle_workers_keeps_needed_count_when_queue_non_empty(monkeypatch):
    sup = Supervisor()
    retired = []
    monkeypatch.setattr(sup, "_stop_and_retire", lambda pid, st: (retired.append(pid), sup.workers.pop(pid, None)))
    sup.queue = ["t1"]
    sup.workers = {
        1: {"in_flight": None, "reservation": 512 << 20, "cpu": 1},
        2: {"in_flight": None, "reservation": 2048 << 20, "cpu": 4},
        3: {"in_flight": None, "reservation": 1024 << 20, "cpu": 2},
    }
    sup._retire_surplus_idle_workers()
    assert retired == [2, 3]
    assert list(sup.workers) == [1]


def test_oversized_worker_retires_and_replaces_for_tiny_queue(monkeypatch):
    sup = Supervisor()
    sup._worker_overhead_bytes = 512 << 20
    sup.queue = ["tiny1", "tiny2"]
    sup.reservation_need = {"tiny1": 512 << 20, "tiny2": 512 << 20}
    sup.cpu_need = {"tiny1": 1, "tiny2": 1}

    retired, replaced = [], []
    sup.workers = {
        10: {"in_flight": None, "reservation": 4 << 30, "cpu": 1},
        11: {"in_flight": None, "reservation": 512 << 20, "cpu": 8},
    }
    monkeypatch.setattr(sup, "_stop_and_retire", lambda pid, st: (retired.append(pid), sup.workers.pop(pid, None)))
    monkeypatch.setattr(sup, "_replace_worker", lambda: replaced.append(True))

    sup._dispatch_to_idle_workers()
    assert retired == [10, 11], "both RAM-oversized and CPU-oversized workers must retire instead of squatting"
    assert len(replaced) == 2
    assert list(sup.queue) == ["tiny1", "tiny2"], "tiny tests stay queued for properly sized replacements"


def test_non_oversized_worker_is_not_churned():
    sup = Supervisor()
    sup._worker_overhead_bytes = 512 << 20
    sup.queue = ["mid"]
    sup.reservation_need = {"mid": 512 << 20}
    sup.cpu_need = {"mid": 1}
    # 768M: 512M >= 768M/2 (384M) -> NOT oversized.
    assert sup._is_oversized_for_queue(768 << 20, 1) is False
    # 4G worker when a 3G test still sits in queue -> NOT oversized.
    sup.queue = ["tiny", "big"]
    sup.reservation_need = {"tiny": 512 << 20, "big": 3 << 30}
    assert sup._is_oversized_for_queue(4 << 30, 1) is False


def test_spawn_worker_cleans_up_fds_lease_and_scope_on_pipe_or_fork_oserror(tmp_path, monkeypatch):
    scope = tmp_path / "worker-scope-leak-check"
    scope.mkdir()
    released = []

    class FakeLease(BrokerLease):
        def __init__(self):
            self._released = False
            self.lease_id = "L1"
        def release(self):
            released.append(self.lease_id)
            self._released = True

    sup = Supervisor()
    sup.acquire_worker = lambda b, c, blocking=True: (
        {"scope": str(scope), "worker_id": "1", "memory_max": str(b)}, FakeLease()
    )

    # Case 1: second os.pipe() raises EMFILE -> first pipe's FDs must be closed and lease released.
    created_fds = []
    real_pipe = os.pipe
    calls = [0]

    def fail_second_pipe():
        calls[0] += 1
        if calls[0] == 2:
            raise OSError(errno.EMFILE, "Too many open files")
        pair = real_pipe()
        created_fds.extend(pair)
        return pair

    monkeypatch.setattr(os, "pipe", fail_second_pipe)
    with pytest.raises(OSError) as excinfo:
        sup.spawn_worker(1 << 20)
    assert excinfo.value.errno == errno.EMFILE
    assert released == ["L1"], "lease must be released on EMFILE"
    assert not scope.exists(), "granted scope directory must be removed on EMFILE"
    for fd in created_fds:
        with pytest.raises(OSError):
            os.fstat(fd)

    # Case 2: fork_worker raises EAGAIN -> all 4 pipe FDs closed, lease released, scope removed.
    scope.mkdir()
    released.clear()
    created_fds.clear()
    monkeypatch.setattr(os, "pipe", lambda: (lambda p: (created_fds.extend(p), p)[1])(real_pipe()))
    monkeypatch.setattr(supervisor_module, "fork_worker", lambda _s: (_ for _ in ()).throw(OSError(errno.EAGAIN, "EAGAIN")))
    with pytest.raises(OSError) as excinfo2:
        sup.spawn_worker(1 << 20)
    assert excinfo2.value.errno == errno.EAGAIN
    assert released == ["L1"]
    assert not scope.exists()
    for fd in created_fds:
        with pytest.raises(OSError):
            os.fstat(fd)


def test_granted_legacy_relay_large_stderr_never_deadlocks(tmp_path, monkeypatch):
    outer = tmp_path / "outer"
    outer.mkdir()
    relay = _write_stub(tmp_path / "noisy-relay", f"""
import os, sys
scope = os.path.join({str(outer)!r}, "worker-scope-noisy")
os.makedirs(scope, exist_ok=True)
print("aira-worker-admit state=granted class=granted containment=enforced scope=%s worker_id=1 memory_max=1048576" % scope)
sys.stdout.flush()
try:
    sys.stderr.write("E" * (256 * 1024))
    sys.stderr.flush()
except BrokenPipeError:
    pass
sys.stdin.buffer.read()
""")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", relay)
    sup = Supervisor()
    sup.outer_scope = str(outer)
    grant, proc = sup.acquire_worker(1 << 20)
    try:
        assert proc.stderr.closed, "parent must close stderr read end upon grant to prevent 64 KiB pipe deadlock"
    finally:
        proc.stdin.close()
        assert proc.wait(timeout=3) == 0


def test_bootstrap_retries_transient_dial_failed_before_disabling(monkeypatch):
    sup = Supervisor()
    monkeypatch.setenv("AIRA_AITEST_BOOTSTRAP_RETRY_SECONDS", "0.5")
    attempts = [0]

    def transient_then_ok():
        attempts[0] += 1
        if attempts[0] < 3:
            exc = WorkerAdmitUnavailable("worker-admit state=unavailable class=admission-unusable reason=dial-failed")
            exc.reason = "dial-failed"
            raise exc

    monkeypatch.setattr(supervisor_module.time, "sleep", lambda _: None)
    sup._wait_for_admission_or_disable(transient_then_ok)
    assert attempts[0] == 3
    assert sup.daemon_available is True, "transient dial-failed within retry window must not disable daemon"

    # Persistent dial-failed past deadline DOES disable daemon.
    sup2 = Supervisor()
    clock = [0.0]
    monkeypatch.setattr(supervisor_module.time, "monotonic", lambda: clock[0])
    monkeypatch.setattr(supervisor_module.time, "sleep", lambda dt: clock.__setitem__(0, clock[0] + dt))

    def always_refused():
        exc = WorkerAdmitUnavailable("worker-admit state=unavailable class=admission-unusable reason=dial-failed")
        exc.reason = "dial-failed"
        raise exc

    sup2._wait_for_admission_or_disable(always_refused)
    assert sup2.daemon_available is False
    assert clock[0] >= 0.5


def test_smaps_rollup_sampled_periodically_not_every_test(monkeypatch, pytester):
    items = pytester.getitems("\n".join("def test_t%d(): assert True" % i for i in range(16)))
    samples = []
    monkeypatch.setattr(worker_module, "_private_memory_bytes", lambda: (samples.append(1), 10 << 20)[1])
    monkeypatch.setattr(worker_module, "_init_forked_child", lambda cfg: None)

    # Single-item mode (16 tests): sampled on test 1, 8, 16 -> 3 reads instead of 16.
    d_r, d_w = os.pipe()
    r_r, r_w = os.pipe()
    with os.fdopen(d_w, "w") as out:
        for item in items:
            out.write(item.nodeid + "\n")
    with os.fdopen(d_r, "r") as pin, os.fdopen(r_w, "w") as pout:
        worker_module.run_worker_loop(None, {it.nodeid: it for it in items}, pin, pout)
    os.close(r_r)
    assert len(samples) == 3, "expected periodic sampling (1, 8, 16), got %d reads" % len(samples)

    # Batched mode (2 chunks of 8): sampled once per chunk -> 2 reads instead of 16.
    samples.clear()
    d_r, d_w = os.pipe()
    r_r, r_w = os.pipe()
    with os.fdopen(d_w, "w") as out:
        out.write("\x01" + json.dumps([it.nodeid for it in items[:8]]) + "\n")
        out.write("\x01" + json.dumps([it.nodeid for it in items[8:]]) + "\n")
    with os.fdopen(d_r, "r") as pin, os.fdopen(r_w, "w") as pout:
        worker_module.run_worker_loop(None, {it.nodeid: it for it in items}, pin, pout)
    os.close(r_r)
    assert len(samples) == 2, "expected 1 smaps_rollup read per 8-test chunk, got %d" % len(samples)


def test_crash_retirement_reads_cgroup_files_once(tmp_path, monkeypatch):
    scope = tmp_path / "worker-once"
    scope.mkdir()
    (scope / "memory.peak").write_text("123456\n")
    (scope / "memory.events").write_text("oom_group_kill 1\n")

    reads = []
    real_read_stats = protocol_module._read_scope_stats

    def counting_stats(s):
        reads.append(s)
        return real_read_stats(s)

    monkeypatch.setattr(supervisor_module, "_read_scope_stats", counting_stats)
    monkeypatch.setattr("aitest.telemetry._read_scope_stats", counting_stats)
    monkeypatch.setattr(supervisor_module, "_reap_child", lambda _pid: None)

    sup = Supervisor()
    monkeypatch.setattr(sup, "_replace_worker", lambda: None)
    d_r, d_w = os.pipe()
    r_r, r_w = os.pipe()
    os.close(r_w)
    state = {
        "grant": {"scope": str(scope), "memory_max": str(512 << 20)},
        "admit_process": None, "dispatch_write": os.fdopen(d_w, "w"),
        "result_fd": r_r, "in_flight": "t1", "reservation": 512 << 20, "start_wall_us": 1,
    }
    sup.workers[99999] = state
    sup.attempts["t1"] = 2
    try:
        sup._handle_worker_exit(99999, state)
    finally:
        os.close(d_r)
    assert reads == [str(scope)], "memory.peak/memory.events must be read once per retirement, got %r" % (reads,)
    assert sup._pool_peak_max == 123456
    assert sup._pool_peak_oom is True


def test_supervisor_does_not_use_select_select():
    src = open(supervisor_module.__file__, encoding="utf-8").read()
    assert "select.select" not in src
    assert "selectors.DefaultSelector" in src
    assert _DEFAULT_BATCH_MAX_TESTS == 8


def test_await_placement_ack_emfile_cleans_up_pid_fds_and_lease(monkeypatch):
    sup = Supervisor()
    cleaned = []
    monkeypatch.setattr(sup, "_cleanup_failed_fork", lambda pid, fds, handle, scope, kill=False: cleaned.append((pid, fds, handle, scope, kill)))
    monkeypatch.setattr(supervisor_module, "read_line_fd", lambda *_a, **_kw: (_ for _ in ()).throw(OSError(errno.EMFILE, "Too many open files")))
    lease = object()
    with pytest.raises(OSError):
        sup._await_placement_ack(4242, {"scope": "/slice/.aira-w1"}, lease, {}, 10, 11)
    assert cleaned == [(4242, (10, 11), lease, "/slice/.aira-w1", True)]
