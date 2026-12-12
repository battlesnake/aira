"""Tests for ws5 multi-session throughput, broker protocol, and crash/robustness fixes."""

import errno
import io
import json
import os
import subprocess
import sys
import time

import pytest

import aitest.protocol as protocol_module
import aitest.supervisor as supervisor_module
import aitest.worker as worker_module
from aitest.admit import (
    BrokerLease,
    WorkerAdmitBroker,
    WorkerAdmitContractViolation,
    WorkerAdmitDenied,
    WorkerAdmitUnavailable,
    spawn_legacy_admit_relay,
)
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


def _run_worker_loop_in_memory(items, dispatch_text):
    """Run the worker loop over in-memory streams and return the result stream (an io.StringIO).

    Must stay in-memory: with an os.pipe() as the result stream nobody reads, the worker blocks in
    write() once the pipe is full. The default pipe holds 64 KiB, which these runs do not reach
    (about 28-41 KB of events for 16 tests, measured), but the kernel shrinks new pipes to 1-2 pages
    once the user's pipe pages pass fs.pipe-user-pages-soft (F_GETPIPE_SZ was 8192 on a busy box),
    and then the worker hangs forever.
    """
    pout = io.StringIO()
    worker_module.run_worker_loop(None, {it.nodeid: it for it in items}, io.StringIO(dispatch_text), pout)
    return pout


def test_smaps_rollup_sampled_periodically_not_every_test(monkeypatch, pytester):
    items = pytester.getitems("\n".join("def test_t%d(): assert True" % i for i in range(16)))
    samples = []
    monkeypatch.setattr(worker_module, "_private_memory_bytes", lambda: (samples.append(1), 10 << 20)[1])
    monkeypatch.setattr(worker_module, "_init_forked_child", lambda cfg: None)

    # Single-item mode (16 tests): sampled on test 1, 8, 16 -> 3 reads instead of 16.
    _run_worker_loop_in_memory(items, "".join(item.nodeid + "\n" for item in items))
    assert len(samples) == 3, "expected periodic sampling (1, 8, 16), got %d reads" % len(samples)

    # Batched mode (2 chunks of 8): sampled once per chunk -> 2 reads instead of 16.
    samples.clear()
    chunks = (items[:8], items[8:])
    _run_worker_loop_in_memory(items, "".join("\x01" + json.dumps([it.nodeid for it in chunk]) + "\n" for chunk in chunks))
    assert len(samples) == 2, "expected 1 smaps_rollup read per 8-test chunk, got %d" % len(samples)


def test_in_memory_worker_loop_stays_in_memory_and_exceeds_a_one_page_pipe(monkeypatch, pytester):
    """The result stream must stay an in-memory io.StringIO (no fd, so no pipe to fill), and the
    16 results are larger than a one-page pipe, the size the kernel can shrink new pipes to."""
    items = pytester.getitems("\n".join("def test_t%d(): assert True" % i for i in range(16)))
    monkeypatch.setattr(worker_module, "_init_forked_child", lambda cfg: None)
    pout = _run_worker_loop_in_memory(items, "".join(item.nodeid + "\n" for item in items))
    assert isinstance(pout, io.StringIO), "the result stream must stay in-memory"
    out = pout.getvalue()
    assert len(out.encode("utf-8")) > os.sysconf("SC_PAGE_SIZE")
    assert [line.split(" ")[1] for line in out.splitlines() if not line.startswith("\x01")] == ["passed"] * 16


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


def test_parent_scope_id_shim_sentinel_snapshot_and_outer_scope_fallback(monkeypatch):
    """WP-3: _parent_scope_id checks shim sentinel first, then live/snapshotted
    AIRA_CONFINE_SCOPE_ID, then .aira-CONFINE-* outer_scope basename fallback."""
    # 1. Shim sentinel wins even if ambient AIRA_CONFINE_SCOPE_ID is set in env or snapshot.
    monkeypatch.setenv("AIRA_CONFINE_SCOPE_ID", "CONFINE-ambient-live-1")
    sup_shim = Supervisor(initial_env={"AIRA_CONFINE_SCOPE_ID": "CONFINE-ambient-snap-1"})
    sup_shim.outer_scope = "ci-shim"
    assert sup_shim._parent_scope_id() == "ci-shim"

    # 2. Live os.environ wins over snapshot when non-shim.
    sup_live = Supervisor(initial_env={"AIRA_CONFINE_SCOPE_ID": "CONFINE-snap-1"})
    sup_live.outer_scope = "/sys/fs/cgroup/user.slice/.aira-CONFINE-outer-1"
    assert sup_live._parent_scope_id() == "CONFINE-ambient-live-1"

    # 3. When live os.environ is scrubbed, falls back to initial_env snapshot.
    monkeypatch.delenv("AIRA_CONFINE_SCOPE_ID", raising=False)
    assert sup_live._parent_scope_id() == "CONFINE-snap-1"

    # 4. When both live env and snapshot lack AIRA_CONFINE_SCOPE_ID, parses .aira-CONFINE-* basename.
    sup_fb = Supervisor()
    sup_fb.outer_scope = "/sys/fs/cgroup/user.slice/.aira-CONFINE-suite-42-1/"
    assert sup_fb._parent_scope_id() == "CONFINE-suite-42-1"

    # 5. Non-.aira-CONFINE-* outer_scope (e.g. unit-test mock dir) returns empty string.
    sup_mock = Supervisor()
    sup_mock.outer_scope = "/tmp/pytest-unit/outer"
    assert sup_mock._parent_scope_id() == ""


def test_conftest_scrubbing_aira_env_preserves_broker_and_telemetry_via_snapshot(tmp_path, monkeypatch, pytester):
    """WP-3 (RANT-208..217): when a repo's conftest.py deletes AIRA_CONFINE_SCOPE_ID
    and AIRA_AITEST_* at import time (like fastest-ee scrub_product_env), aitest's
    pre-conftest snapshot preserves every launch coordinate for broker, telemetry,
    and measurement output."""
    outer = tmp_path / ".aira-CONFINE-suite-999-1"
    outer.mkdir()
    measure_dir = tmp_path / "measure"
    broker_log = tmp_path / "broker.jsonl"
    report_log = tmp_path / "report.jsonl"

    fake_aira = _write_stub(tmp_path / "fake-aira-scrub", f"""
import json, os, sys
broker_log = {str(broker_log)!r}
report_log = {str(report_log)!r}
outer = {str(outer)!r}
if len(sys.argv) >= 2 and sys.argv[1] == "confine-report":
    with open(report_log, "a", encoding="utf-8") as f:
        f.write(json.dumps(sys.argv[1:]) + "\\n")
    sys.exit(0)
if len(sys.argv) < 2 or sys.argv[1] != "worker-admit-broker":
    sys.exit(2)
sys.stdout.write(json.dumps({{"op": "ready", "version": 1}}) + "\\n")
sys.stdout.flush()
seq = 0
for raw in sys.stdin:
    raw = raw.strip()
    if not raw:
        continue
    req = json.loads(raw)
    with open(broker_log, "a", encoding="utf-8") as f:
        f.write(json.dumps(req) + "\\n")
    op, rid = req.get("op"), req.get("id", "")
    if op in ("probe", "claim") and not req.get("parent_scope_id"):
        resp = {{"id": rid, "op": op, "state": "argument-invalid", "class": "request-invalid",
                 "reason": "arguments-invalid", "detail": "job_id, outer_scope, and parent_scope_id are required"}}
    elif op == "probe":
        resp = {{"id": rid, "op": "probe", "state": "denied", "class": "contended", "reason": "snapshot",
                 "available_bytes": 2 * (1 << 30), "available_cpu": 4}}
    elif op == "claim":
        seq += 1
        scope = os.path.join(outer, "worker-scope-%d" % seq)
        os.makedirs(scope, exist_ok=True)
        resp = {{"id": rid, "op": "claim", "lease_id": "lease-%d" % seq, "state": "granted", "class": "granted",
                 "containment": "enforced", "worker_id": str(seq), "scope_path": scope,
                 "memory_max": int(req.get("estimated_bytes", 1 << 20))}}
    elif op == "release":
        resp = {{"id": rid, "op": "release", "ok": True, "released": True}}
    elif op == "shutdown":
        resp = {{"id": rid, "op": "shutdown", "ok": True}}
        sys.stdout.write(json.dumps(resp) + "\\n")
        sys.stdout.flush()
        break
    else:
        resp = {{"id": rid, "op": op, "ok": True}}
    sys.stdout.write(json.dumps(resp) + "\\n")
    sys.stdout.flush()
""")

    env_vars = {
        "AIRA_CONFINE_SCOPE_ID": "CONFINE-suite-999-1",
        "AIRA_AITEST_OUTER_SCOPE": str(outer),
        "AIRA_AITEST_ADMISSION": "cgroup-sub-scope",
        "AIRA_AITEST_WORKER_ADMIT_CMD": fake_aira,
        "AIRA_AITEST_WORKER_ADMIT_BROKER": "1",
        "AIRA_AITEST_WORKER_OVERHEAD_BYTES": "128M",
        "AIRA_AITEST_ESTIMATED_BYTES": "128M",
        "AIRA_AITEST_REPO": "scrub-test-repo",
        "AIRA_AITEST_MEASURE_DIR": str(measure_dir),
        "AIRA_AITEST_BATCH_MAX_TESTS": "1",
    }
    for k, v in env_vars.items():
        monkeypatch.setenv(k, v)
    monkeypatch.setattr(worker_module, "place_self", lambda _scope: None)

    pytester.makeconftest("""
import os
for k in list(os.environ):
    if k.startswith(("AIRA_CONFINE_", "AIRA_AITEST_")):
        os.environ.pop(k, None)
""")
    pytester.makepyfile("""
def test_alpha():
    assert True

def test_beta():
    assert True
""")

    result = pytester.runpytest("-p", "aitest", "--aitest-workers=2")
    assert result.ret == 0, result.stdout.str() + "\n" + result.stderr.str()

    # Broker received the snapshotted parent_scope_id and outer_scope despite scrubbing.
    ops = [json.loads(line) for line in broker_log.read_text().splitlines()]
    admit_ops = [o for o in ops if o["op"] in ("probe", "claim")]
    assert admit_ops, "expected probe/claim requests through broker"
    for op in admit_ops:
        assert op["parent_scope_id"] == "CONFINE-suite-999-1"
        assert op["outer_scope"] == str(outer)

    # Telemetry confine-report still ran with snapshotted command & repo.
    reports = [json.loads(line) for line in report_log.read_text().splitlines()]
    assert reports, "expected confine-report invocation via snapshotted command"
    assert "--repo" in reports[0] and "scrub-test-repo" in reports[0]

    # Measurement report and trace still emitted to snapshotted measure_dir.
    assert list(measure_dir.glob("pool-report-*.json")), "expected pool-report json in snapshotted measure_dir"
    assert list(measure_dir.glob("aitest-trace-*.json")), "expected aitest-trace json in snapshotted measure_dir"


def test_conftest_scrubbing_aira_env_preserves_legacy_relay_via_snapshot(tmp_path, monkeypatch, pytester):
    """WP-3: legacy worker-admit relay path also receives snapshotted command and
    parent_scope_id when conftest.py deletes AIRA_* env vars."""
    outer = tmp_path / "outer-legacy"
    outer.mkdir()
    seen_log = tmp_path / "legacy-seen.jsonl"

    legacy_cmd = _write_stub(tmp_path / "fake-legacy-aira", f"""
import json, os, sys
if len(sys.argv) >= 2 and sys.argv[1] == "confine-report":
    sys.exit(0)
outer = {str(outer)!r}
argv = sys.argv
parent = argv[argv.index("--parent-scope-id") + 1] if "--parent-scope-id" in argv else ""
with open({str(seen_log)!r}, "a", encoding="utf-8") as f:
    f.write(json.dumps({{"parent": parent, "probe": "--max-wait" in argv}}) + "\\n")
if "--max-wait" in argv:
    print("aira-worker-admit state=denied class=contended reason=snapshot available_bytes=2147483648 available_cpu=2")
    sys.stdout.flush()
    sys.exit(0)
scope = os.path.join(outer, "worker-legacy-%d" % os.getpid())
os.makedirs(scope, exist_ok=True)
print("aira-worker-admit state=granted class=granted containment=enforced scope=%s worker_id=%d memory_max=134217728" % (scope, os.getpid()))
sys.stdout.flush()
sys.stdin.buffer.read()
""")

    monkeypatch.setenv("AIRA_CONFINE_SCOPE_ID", "CONFINE-legacy-777-1")
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", str(outer))
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "cgroup-sub-scope")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", legacy_cmd)
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_BROKER", "0")
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")
    monkeypatch.setattr(worker_module, "place_self", lambda _scope: None)

    pytester.makeconftest("""
import os
for k in list(os.environ):
    if k.startswith(("AIRA_CONFINE_", "AIRA_AITEST_")):
        os.environ.pop(k, None)
""")
    pytester.makepyfile("def test_legacy_ok(): assert True\n")

    result = pytester.runpytest("-p", "aitest", "--aitest-workers=1")
    assert result.ret == 0, result.stdout.str() + "\n" + result.stderr.str()
    seen = [json.loads(line) for line in seen_log.read_text().splitlines()]
    assert seen and all(entry["parent"] == "CONFINE-legacy-777-1" for entry in seen), seen


@pytest.mark.parametrize("broker_flag", ["1", "0"])
def test_proc_self_exe_admit_cmd_fails_closed_instead_of_running_unconfined(tmp_path, monkeypatch, pytester, capsys, broker_flag):
    """WP-5 (RANT-147/149/185): AIRA_AITEST_WORKER_ADMIT_CMD=/proc/self/exe must
    raise WorkerAdmitContractViolation and mark all tests unevaluated rather than
    exec'ing Python or silently falling open to unconfined execution."""
    # Direct unit guards on both broker and legacy relay entrypoints.
    with pytest.raises(WorkerAdmitContractViolation, match="/proc/self/exe"):
        WorkerAdmitBroker("/proc/self/exe").ensure_started()
    with pytest.raises(WorkerAdmitContractViolation, match="/proc/self/exe"):
        WorkerAdmitBroker("  /proc/self/exe  ").ensure_started()
    with pytest.raises(WorkerAdmitContractViolation, match="/proc/self/exe"):
        spawn_legacy_admit_relay("/outer", "CONFINE-1", 1 << 20, 1, False, command="/proc/self/exe")

    outer = tmp_path / "outer"
    outer.mkdir()
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", str(outer))
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "cgroup-sub-scope")
    monkeypatch.setenv("AIRA_CONFINE_SCOPE_ID", "CONFINE-proc-self-1")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", "/proc/self/exe")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_BROKER", broker_flag)
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")

    items = pytester.getitems("""
        def test_one(): assert True
        def test_two(): assert True
    """)
    sup = Supervisor()
    sup.collect(items)
    results = sup.run(estimated_bytes=128 << 20, worker_count=2)

    assert results == {item.nodeid: "unevaluated" for item in items}, results
    assert sup.daemon_available is True, "must fail closed (unevaluated), never fall open to unconfined"
    err = capsys.readouterr().err
    assert "/proc/self/exe" in err
    assert "unevaluated" in err
