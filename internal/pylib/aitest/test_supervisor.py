import contextlib
import errno
import json
import os
import select
import signal
import subprocess
import threading
import time
import urllib.parse

import pytest

import aitest.supervisor as supervisor_module
from aitest.supervisor import (
    Supervisor,
    WorkerAdmitContractViolation,
    WorkerAdmitDenied,
    WorkerAdmitRequestInvalid,
    WorkerAdmitTerminal,
    WorkerAdmitUnavailable,
    WorkerPlacementFailed,
)
from aitest.supervisor import _OUTCOME_CLASS_EXCEPTIONS, _parse_worker_admit_outcome
from aitest.worker import _EVENT_LINE_PREFIX, _tag_tuples, run_one


# S16: a worker-admit relay is now called in two modes. A CLAIM (no --max-wait) is
# what these stubs answer with a grant/denial; a PROBE (--max-wait 0s) is the
# non-blocking snapshot the supervisor issues to SIZE pool growth, and it never
# grants. A stub written to grant a CLAIM would, if it also granted the PROBE, look
# to the supervisor like a daemon that granted a snapshot -- a contract violation
# that drains the queue. So any stub that grants (contains "state=granted") is
# auto-wrapped to answer a probe with a plentiful-headroom SNAPSHOT instead, which
# lets startup fill the pool exactly as before (the growth guards cap it at
# worker_count) without a probe ever being mistaken for a grant. Stubs that do NOT
# grant -- the dedicated snapshot / freeze / unavailable / wedged-probe fixtures --
# are left untouched so they can drive the probe path themselves.
_PROBE_SNAPSHOT_WRAPPER = (
    "import sys as _probe_sys\n"
    "if '--max-wait' in _probe_sys.argv and '0s' in _probe_sys.argv:\n"
    "    print('aira-worker-admit state=denied class=contended reason=snapshot "
    "available_bytes=1099511627776 available_cpu=1024')\n"
    "    _probe_sys.stdout.flush()\n"
    "    _probe_sys.exit(1)\n"
)


def _write_stub(path, body):
    if "state=granted" in body:
        body = _PROBE_SNAPSHOT_WRAPPER + body
    path.write_text("#!/usr/bin/env python3\n" + body)
    os.chmod(path, 0o700)
    return str(path)


def test_bootstrap_reads_the_launcher_coordinates(tmp_path, monkeypatch):
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", "/outer")
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "cgroup-sub-scope")
    supervisor = Supervisor()
    supervisor.bootstrap()
    assert supervisor.outer_scope == "/outer"
    assert supervisor.admission_mode == "cgroup-sub-scope"
    # S2a/T8: the supervisor runs in the outer scope's own leaf; there is no
    # relocated .aira-supervisor child scope any more (the attribute is gone).
    assert supervisor.daemon_available is True


def test_bootstrap_disables_daemon_when_outer_scope_unset(monkeypatch):
    monkeypatch.delenv("AIRA_AITEST_OUTER_SCOPE", raising=False)
    supervisor = Supervisor()
    supervisor.bootstrap()
    assert supervisor.daemon_available is False
    assert not supervisor.outer_scope


def _outcome_stub(tmp_path, monkeypatch, name, line, stderr="", hold_stdin=False, exit_code=1):
    """A relay stub that writes one outcome LINE on stdout (the only channel
    acquire_worker reads) plus optional stderr diagnostics (which it must
    never classify from)."""
    body = "import sys\n"
    if line is not None:
        body += "print(%r)\nsys.stdout.flush()\n" % line
    if stderr:
        body += "sys.stderr.write(%r)\nsys.stderr.flush()\n" % stderr
    if hold_stdin:
        body += "sys.stdin.buffer.read()\n"
    body += "sys.exit(%d)\n" % exit_code
    stub = _write_stub(tmp_path / name, body)
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", stub)
    return stub


def _outcome_line(state, klass, reason="", detail=""):
    line = "aira-worker-admit state=%s class=%s" % (state, klass)
    if reason:
        line += " reason=" + urllib.parse.quote_plus(reason)
    if detail:
        line += " detail=" + urllib.parse.quote_plus(detail)
    return line


def test_acquire_worker_parses_grant_and_holds_process(tmp_path, monkeypatch):
    _outcome_stub(
        tmp_path, monkeypatch, "worker-admit-ok",
        "aira-worker-admit state=granted class=granted containment=enforced "
        "scope=%2Fouter%2F.aira-worker-1 worker_id=1 memory_max=400",
        hold_stdin=True, exit_code=0,
    )
    supervisor = Supervisor()
    supervisor.outer_scope = "/outer"
    grant, process = supervisor.acquire_worker(400)
    try:
        assert grant == {
            "scope": "/outer/.aira-worker-1", "worker_id": "1", "memory_max": "400",
            "containment": "enforced",
        }
    finally:
        process.stdin.close()
        process.wait(timeout=5)


def test_acquire_worker_accepts_a_grant_still_carrying_the_retired_memory_high(tmp_path, monkeypatch):
    """AIRA-35: memory_high left the contract, so a line that still carries it
    must be ACCEPTED, not rejected.

    This is the direction that matters. Every rejection in this parser ends in
    WorkerAdmitContractViolation, which is terminal for the whole run -- so a
    validator that still demanded, or still choked on, a field this protocol no
    longer defines would turn every grant from a mismatched daemon into a dead
    suite. The extra key is simply ignored, exactly as any unknown key is."""
    _outcome_stub(
        tmp_path, monkeypatch, "worker-admit-stale-memory-high",
        "aira-worker-admit state=granted class=granted containment=enforced "
        "scope=%2Fouter%2F.aira-worker-1 worker_id=1 memory_max=400 memory_high=320",
        hold_stdin=True, exit_code=0,
    )
    supervisor = Supervisor()
    supervisor.outer_scope = "/outer"
    grant, process = supervisor.acquire_worker(400)
    try:
        assert grant == {
            "scope": "/outer/.aira-worker-1", "worker_id": "1", "memory_max": "400",
            "containment": "enforced",
        }
    finally:
        process.stdin.close()
        process.wait(timeout=5)


def test_acquire_worker_forwards_aira_confine_scope_id_as_parent_scope_id(tmp_path, monkeypatch):
    """S2a §16d: in REAL mode the supervisor forwards its own AIRA_CONFINE_SCOPE_ID
    (the confine scope id `aira confine` published to it -- an id, not a path) as the
    worker-admit --parent-scope-id, from which the daemon copies the PARENT supervisor
    pid into the worker scope name and marks the lease a sub-reservation. The stub
    records the value it actually received so the forwarding is asserted directly,
    not merely inferred from the grant succeeding."""
    seen = tmp_path / "seen-parent-scope-id"
    stub = _write_stub(tmp_path / "worker-admit-parent", """
import sys
argv = sys.argv
assert "--parent-scope-id" in argv, argv
with open({seen!r}, "w") as handle:
    handle.write(argv[argv.index("--parent-scope-id") + 1])
print("aira-worker-admit state=granted class=granted containment=enforced "
      "scope=%2Fouter%2F.aira-worker-1 worker_id=1 memory_max=400")
sys.stdout.flush()
sys.stdin.buffer.read()
""".format(seen=str(seen)))
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", stub)
    monkeypatch.setenv("AIRA_CONFINE_SCOPE_ID", "CONFINE-suite-222222-1")
    supervisor = Supervisor()
    supervisor.outer_scope = "/outer"  # a real path, NOT the ci-shim sentinel
    grant, process = supervisor.acquire_worker(400)
    try:
        assert grant["scope"] == "/outer/.aira-worker-1", grant
        assert seen.read_text() == "CONFINE-suite-222222-1", (
            "the supervisor must forward its own AIRA_CONFINE_SCOPE_ID (the id, not "
            "self.outer_scope which is a path) as --parent-scope-id"
        )
    finally:
        process.stdin.close()
        process.wait(timeout=5)


def _acquire_with_swap_cap(tmp_path, monkeypatch, name, token, supervisor=None):
    line = (
        "aira-worker-admit state=granted class=granted containment=enforced "
        "scope=%2Fouter%2F.aira-worker-1 worker_id=1 memory_max=400"
    )
    if token:
        line += " swap_cap=" + token
    _outcome_stub(tmp_path, monkeypatch, name, line, hold_stdin=True, exit_code=0)
    if supervisor is None:
        supervisor = Supervisor()
    supervisor.outer_scope = "/outer"
    grant, process = supervisor.acquire_worker(400)
    process.stdin.close()
    process.wait(timeout=5)
    return supervisor, grant


def test_swap_cap_unavailable_warns_once_on_the_runs_own_output(tmp_path, monkeypatch, capsys):
    """AIRA-35: a run whose worker swap could not be bounded is TOLD, once.

    Without a swap cap, cgroup-v2's memory.max bounds memory but not
    memory+swap, so a worker that exceeds its cap is reclaimed into swap and
    runs to completion instead of being killed -- the per-worker containment
    this run believes it has does not happen. The grant still proceeds
    (refusing would stall every aitest run on such a host), which is precisely
    why the loss must be visible on the output of the run it affects rather
    than only in the daemon journal."""
    supervisor, _ = _acquire_with_swap_cap(tmp_path, monkeypatch, "swap-cap-unavailable", "unavailable")
    stderr = capsys.readouterr().err
    assert "swap_cap=unavailable" in stderr
    assert "NOT in force" in stderr
    assert "falling back to" not in stderr, "a lost swap cap must never strip containment wholesale"

    # Once PER RUN, not once per worker: a suite spawning dozens of workers
    # would otherwise bury the rest of its output under an unchanging notice.
    # The same Supervisor is reused deliberately -- the flag is per-run state,
    # exactly like _cpu_slots_warned, so a fresh Supervisor would (correctly)
    # warn again and prove nothing about the deduplication.
    _acquire_with_swap_cap(tmp_path, monkeypatch, "swap-cap-unavailable-2", "unavailable", supervisor)
    assert capsys.readouterr().err == ""


def test_swap_cap_enforced_not_applicable_and_absent_are_all_silent(tmp_path, monkeypatch, capsys):
    """AIRA-35: only `unavailable` warns.

    `enforced` means the cap was written and verified. `not-applicable` means
    this kernel proved it cannot swap at all, so memory.max already bounds
    everything. An ABSENT token means a daemon predating the field, not "ok" --
    and inventing a warning for a daemon that never claimed anything would be a
    fabricated diagnosis, the mirror image of the silent failure above."""
    for index, token in enumerate(["enforced", "not-applicable", "", "wat"]):
        _acquire_with_swap_cap(tmp_path, monkeypatch, "swap-cap-quiet-%d" % index, token)
        assert capsys.readouterr().err == "", "swap_cap=%r must not warn" % token


def test_acquire_worker_raises_unavailable_when_daemon_unavailable():
    supervisor = Supervisor()
    supervisor.daemon_available = False
    try:
        supervisor.acquire_worker(100)
        assert False, "expected WorkerAdmitUnavailable"
    except WorkerAdmitUnavailable:
        pass


def test_acquire_worker_raises_unavailable_when_command_unset():
    supervisor = Supervisor()
    supervisor.outer_scope = "/outer"
    try:
        supervisor.acquire_worker(100)
        assert False, "expected WorkerAdmitUnavailable"
    except WorkerAdmitUnavailable:
        pass


# Every class the relay can report, and the exception each MUST produce. This
# one table replaces eleven separate substring-probe tests (AIRA-42): the
# classification is now the relay's, and this side only maps class -> exception
# by exact value, so the whole surface is a table rather than an or-chain whose
# every new branch needed its own regression test.
#
# The `reason` column deliberately uses tokens that would have been
# MISCLASSIFIED by the retired substring cascade -- e.g. a contended reason
# spelled like a permanent rejection, and a permanent one spelled like nothing
# in particular -- so a regression that reintroduces prose matching fails here.
CLASS_TO_EXCEPTION = [
    ("contended", "insufficient-headroom", "denied", WorkerAdmitDenied),
    ("contended", "reject:looks-permanent-but-is-not", "timeout", WorkerAdmitDenied),
    ("contended", "outer-scope-unreadable", "unevaluated", WorkerAdmitDenied),
    ("request-invalid", "exceeds-ceiling", "denied", WorkerAdmitRequestInvalid),
    # AIRA-39/S2a daemon-side request-invalid verdicts: request-invalid is the
    # terminal-but-daemon-healthy disposition, not a diagnosis (see the exception's
    # own docstring), whatever the underlying reason. worker-scope-create-failed is a
    # daemon-side infrastructure fact; parent-scope-unparseable (S2a §16d) is the
    # request carrying a bad parent_scope_id. (worker-id-space-exhausted was retired
    # with the S2a id-reseed -- worker ids are now unique by construction.)
    ("request-invalid", "worker-scope-create-failed", "denied", WorkerAdmitRequestInvalid),
    ("request-invalid", "parent-scope-unparseable", "denied", WorkerAdmitRequestInvalid),
    ("request-invalid", "some-future-permanent-condition", "denied", WorkerAdmitRequestInvalid),
    ("request-invalid", "estimated-bytes-out-of-range", "argument-invalid", WorkerAdmitRequestInvalid),
    ("admission-unusable", "dial-failed", "unavailable", WorkerAdmitUnavailable),
    ("admission-unusable", "outer-scope-unbounded", "unevaluated", WorkerAdmitUnavailable),
    ("admission-unusable", "protocol-version-mismatch", "unavailable", WorkerAdmitUnavailable),
    # No Go producer emits this pair any more (AIRA-39 moved scope creation
    # into the daemon), but the MAPPING must stay correct: the supervisor's own
    # fork/placement-ack path raises WorkerPlacementFailed, and if a relay ever
    # reports the class the disposition must not silently change.
    ("placement-failed", "worker-placement-ack-timeout", "placement-failed", WorkerPlacementFailed),
    ("contract-violation", "unknown-daemon-outcome", "unevaluated", WorkerAdmitContractViolation),
    ("contract-violation", "daemon-error", "unevaluated", WorkerAdmitContractViolation),
]


@pytest.mark.parametrize("klass,reason,state,expected", CLASS_TO_EXCEPTION)
def test_acquire_worker_maps_every_class_to_its_exception(tmp_path, monkeypatch, klass, reason, state, expected):
    _outcome_stub(
        tmp_path, monkeypatch, "worker-admit-" + reason,
        _outcome_line(state, klass, reason, "a human sentence nothing may parse"),
        stderr="E_CONFINE_UNAVAILABLE: worker-admit %s (%s)\n" % (state, reason),
    )
    supervisor = Supervisor()
    supervisor.outer_scope = "/outer"
    try:
        supervisor.acquire_worker(100)
        assert False, "expected %s" % expected.__name__
    except expected as exc:
        assert reason in str(exc), str(exc)
        # AIRA-235: the outcome's reason token is carried as a plain ATTRIBUTE set
        # after construction (never a constructor kwarg -- the map yields bare
        # Exception subclasses with no reason param, so a kwarg would TypeError the
        # common contended tick). Asserted here, through the REAL relay path, for
        # every class -- this mutation-kills a kwarg regression and proves the
        # exceeds-ceiling branch in the empty-pool bootstrap has a token to read.
        assert getattr(exc, "reason", None) == reason, (
            "the exception must carry the outcome's reason as .reason: got %r"
            % getattr(exc, "reason", None)
        )
    assert supervisor.daemon_available is True, "acquire_worker must not disable the daemon itself"


def test_only_two_classes_are_containment_stripping():
    """The containment-stripping set is exactly {admission-unusable,
    placement-failed}: those are the two whose exceptions _replace_worker and
    run() route into _disable_daemon. Widening it silently is the failure this
    whole fix exists to prevent, so it is pinned here rather than left implicit
    in three separate except clauses."""
    stripping = {WorkerAdmitUnavailable, WorkerPlacementFailed}
    for klass, exception in supervisor_module._OUTCOME_CLASS_EXCEPTIONS.items():
        if klass in ("admission-unusable", "placement-failed"):
            assert exception in stripping, klass
        elif klass == "granted":
            assert exception is None
        else:
            assert exception not in stripping, (
                "%s must not strip RAM containment for the rest of the run" % klass
            )


@pytest.mark.parametrize("line", [
    "",
    "granted scope=/outer/.aira-worker-1 worker_id=1 memory_max=400",
    "aira-worker-admit state=denied contended",
    "aira-worker-admit class=contended",
    "aira-worker-admit state=denied",
    "aira-worker-admit state=wat class=contended",
    "aira-worker-admit state=denied class=wat",
    "aira-worker-admit state=granted class=contended",
])
def test_acquire_worker_refuses_an_unparseable_or_uncatalogued_outcome(tmp_path, monkeypatch, line):
    """An outcome this supervisor cannot understand is the two sides of the
    channel being out of lockstep. It must be TERMINAL and loud, never
    resolved into "there is no daemon" -- which is exactly what the retired
    substring cascade did by default, silently running the rest of the suite
    with no per-worker RAM containment.

    The second parameter is the PRE-AIRA-42 grant line: an old relay against a
    new supervisor must fail loudly, not be mistaken for anything."""
    _outcome_stub(tmp_path, monkeypatch, "worker-admit-unparseable", line or None,
                  stderr="E_CONFINE_UNAVAILABLE: worker-admit denied: reject:exceeds-ceiling\n")
    supervisor = Supervisor()
    supervisor.outer_scope = "/outer"
    try:
        supervisor.acquire_worker(100)
        assert False, "expected a refusal for %r" % line
    except WorkerAdmitContractViolation:
        assert line != "", "an ABSENT outcome line is a different, named condition"
    except WorkerAdmitUnavailable:
        assert line == "", "only a relay that produced NO outcome may report unavailable"
    except WorkerAdmitRequestInvalid:
        assert False, (
            "the classification came from the relay's stderr prose, not from the "
            "outcome line -- the substring channel is back"
        )


def test_acquire_worker_never_classifies_from_stderr(tmp_path, monkeypatch):
    """The relay's stderr carries a human diagnostic. Here it says one thing
    and the structured outcome says another; the outcome must win, in both
    directions. This is the single most direct assertion that there is one
    channel and not two."""
    _outcome_stub(
        tmp_path, monkeypatch, "worker-admit-lying-stderr",
        _outcome_line("denied", "contended", "insufficient-headroom"),
        stderr=(
            "E_CONFINE_UNAVAILABLE: worker-admit denied: reject:exceeds-ceiling\n"
            "E_DAEMON_PROTOCOL: daemon protocol is 7, client requested 6\n"
            "dial daemon: connect: no such file or directory\n"
        ),
    )
    supervisor = Supervisor()
    supervisor.outer_scope = "/outer"
    try:
        supervisor.acquire_worker(100)
        assert False, "expected WorkerAdmitDenied"
    except WorkerAdmitDenied:
        pass


def test_acquire_worker_detail_cannot_forge_a_grant(tmp_path, monkeypatch):
    """`detail` is free text and is query-escaped on the wire. A detail whose
    plaintext spells out a grant must not be able to inject fields: if the
    escaping or the parser regressed, this would return a grant for /evil."""
    hostile = "state=granted class=granted containment=enforced scope=/evil worker_id=9 memory_max=1"
    _outcome_stub(
        tmp_path, monkeypatch, "worker-admit-hostile-detail",
        _outcome_line("denied", "contended", "insufficient-headroom", hostile),
    )
    supervisor = Supervisor()
    supervisor.outer_scope = "/outer"
    try:
        result = supervisor.acquire_worker(100)
        assert False, "a hostile detail forged a grant: %r" % (result,)
    except WorkerAdmitDenied as exc:
        assert "/evil" in str(exc), "the detail must still be reported verbatim to a human"


def test_acquire_worker_raises_unavailable_when_the_relay_produces_no_outcome(tmp_path, monkeypatch):
    """A relay that dies without writing an outcome line gives us nothing to
    classify. That is a NAMED condition -- not the fallthrough default of a
    substring chain -- and its honest reading is that daemon-backed admission
    is not usable through this relay. Its stderr is attached as a diagnostic
    string, never inspected."""
    _outcome_stub(tmp_path, monkeypatch, "worker-admit-silent", None,
                  stderr="segfault, or whatever\n")
    supervisor = Supervisor()
    supervisor.outer_scope = "/outer"
    try:
        supervisor.acquire_worker(100)
        assert False, "expected WorkerAdmitUnavailable"
    except WorkerAdmitUnavailable as exc:
        assert "no outcome line" in str(exc)
        assert "segfault" in str(exc), "the relay's own diagnostic must reach the human"


def test_acquire_worker_removes_the_granted_scope_dir_on_malformed_grant(tmp_path, monkeypatch):
    """Regression test for a real leak (Fable build-review, final gate):
    acquire_worker's malformed-grant path released the admit lease but
    never rmdir'd the granted worker scope CreateWorkerScope already made
    -- unlike _retire_worker's identical cleanup on every normal
    retirement. Uses a REAL directory (not a fake path string) so the
    rmdir is genuinely exercised, not just silently swallowed as an
    OSError on a nonexistent path."""
    scope_dir = tmp_path / "granted-scope"
    scope_dir.mkdir()
    _outcome_stub(
        tmp_path, monkeypatch, "worker-admit-malformed-real-scope",
        "aira-worker-admit state=granted class=granted containment=enforced scope=%s worker_id=1 "
        "memory_max=notanumber" % urllib.parse.quote_plus(str(scope_dir)),
        exit_code=0,
    )
    supervisor = Supervisor()
    supervisor.outer_scope = "/outer"
    try:
        supervisor.acquire_worker(400)
        assert False, "expected WorkerAdmitContractViolation"
    except WorkerAdmitContractViolation:
        pass

    assert not scope_dir.exists(), "the malformed grant's own scope directory must be removed, not leaked"


def test_acquire_worker_releases_malformed_grant_missing_required_field(tmp_path, monkeypatch):
    # AIRA-35: memory_high is no longer a required field (nor a field at all),
    # so this test now omits memory_max -- one that IS still required. Had it
    # kept omitting memory_high it would have asserted that a PERFECTLY VALID
    # grant is a contract violation, which is worse than not testing at all:
    # every rejection here is terminal for the run.
    pid_path = tmp_path / "malformed-grant-pid"
    stub = _write_stub(tmp_path / "worker-admit-missing-memory-max", f"""
import os, sys
open({str(pid_path)!r}, "w").write(str(os.getpid()))
print("aira-worker-admit state=granted class=granted containment=enforced scope=%2Fouter%2F.aira-worker-1 worker_id=1")
sys.stdout.flush()
sys.exit(0)
""")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", stub)
    supervisor = Supervisor()
    supervisor.outer_scope = "/outer"
    try:
        supervisor.acquire_worker(400)
        assert False, "expected WorkerAdmitContractViolation"
    except WorkerAdmitContractViolation as exc:
        assert "memory_max" in str(exc)

    assert not os.path.exists("/proc/%s" % pid_path.read_text()), "malformed grant relay must be reaped"


def test_acquire_worker_releases_malformed_grant_invalid_memory_limit(tmp_path, monkeypatch):
    pid_path = tmp_path / "malformed-grant-pid"
    stub = _write_stub(tmp_path / "worker-admit-invalid-memory-max", f"""
import os, sys
open({str(pid_path)!r}, "w").write(str(os.getpid()))
print("aira-worker-admit state=granted class=granted containment=enforced scope=%2Fouter%2F.aira-worker-1 worker_id=1 memory_max=notanumber")
sys.stdout.flush()
sys.exit(0)
""")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", stub)
    supervisor = Supervisor()
    supervisor.outer_scope = "/outer"
    try:
        supervisor.acquire_worker(400)
        assert False, "expected WorkerAdmitContractViolation"
    except WorkerAdmitContractViolation as exc:
        assert "memory_max" in str(exc)
        assert "notanumber" in str(exc)

    assert not os.path.exists("/proc/%s" % pid_path.read_text()), "malformed grant relay must be reaped"


def test_acquire_worker_malformed_grant_does_not_deadlock_on_a_relay_holding_stdin_open(tmp_path, monkeypatch):
    """Regression test for a real DEADLOCK (Sol build-review, AIRA-38
    review wave): acquire_worker's malformed-grant cleanup path used to
    read process.stderr to EOF BEFORE ever closing process.stdin. Per
    runWorkerAdmitCommand's own confirmed contract (cmd/aira/main.go),
    once a granted outcome is printed the REAL relay blocks on its OWN
    stdin reaching EOF before it exits or writes anything further to
    stderr -- unlike the sibling test above, whose stub calls sys.exit(0)
    right after printing (never reproducing this). This stub instead
    blocks on stdin exactly like the real CLI does, writing nothing
    further to stderr -- reading stderr first here deadlocks
    unconditionally. Run acquire_worker in a background thread with a
    bounded join so a regression hangs only this ONE test, never the
    whole suite."""
    _outcome_stub(
        tmp_path, monkeypatch, "worker-admit-malformed-grant-holds-stdin",
        "aira-worker-admit state=granted class=granted containment=enforced scope=%2Fouter%2F.aira-worker-1 "
        "worker_id=1 memory_max=notanumber",
        hold_stdin=True, exit_code=0,
    )
    supervisor = Supervisor()
    supervisor.outer_scope = "/outer"

    outcome = {}

    def call():
        try:
            supervisor.acquire_worker(400)
        except BaseException as exc:
            outcome["exc"] = exc

    thread = threading.Thread(target=call, daemon=True)
    thread.start()
    thread.join(timeout=10)
    assert not thread.is_alive(), "acquire_worker deadlocked on the malformed-grant cleanup path"
    assert isinstance(outcome.get("exc"), WorkerAdmitContractViolation), outcome.get("exc")
    assert "memory_max" in str(outcome["exc"])


def test_probe_available_parses_a_real_snapshot_line(tmp_path, monkeypatch):
    """S16 wire path: _probe_available parses the daemon's SNAPSHOT
    (state=denied class=contended reason=snapshot available_bytes=N
    available_cpu=M) into the (bytes, cpu) headroom the growth policy sizes from.
    This is the Python half of the S15->S16 handoff; the Go half is
    TestRequestWorkerAdmitProbeCarriesSnapshotHeadroom /
    TestWorkerAdmitOutcomeLineCarriesProbeSnapshotHeadroom."""
    _outcome_stub(
        tmp_path, monkeypatch, "worker-admit-snapshot",
        "aira-worker-admit state=denied class=contended reason=snapshot "
        "available_bytes=419430400 available_cpu=6",
    )
    supervisor = Supervisor()
    supervisor.outer_scope = "/outer"
    supervisor._run_estimated_bytes = 1 << 20
    assert supervisor._probe_available() == (419430400, 6)
    assert supervisor.daemon_available is True


def test_probe_available_freeze_snapshot_returns_none(tmp_path, monkeypatch):
    """The restart-freeze snapshot is state=unevaluated with NO figures (the slice
    is frozen, not saturated -- the S11 honesty pin). _probe_available must read it
    as headroom transiently unestablished (None), never as a fabricated 0 that would
    read as "no room" and wrongly suppress growth for the rest of the freeze."""
    _outcome_stub(
        tmp_path, monkeypatch, "worker-admit-freeze",
        "aira-worker-admit state=unevaluated class=contended reason=snapshot "
        "detail=restart+freeze",
    )
    supervisor = Supervisor()
    supervisor.outer_scope = "/outer"
    supervisor._run_estimated_bytes = 1 << 20
    assert supervisor._probe_available() is None
    assert supervisor.daemon_available is True


def test_growth_probe_unavailable_line_skips_without_disabling(tmp_path, monkeypatch, capsys):
    """S16 load-bearing property through the REAL parse path: a probe that returns a
    dial-failed admission-unusable line (the sub-second window of a daemon RESTART)
    must make the live-pool growth tick SKIP, never disable the daemon. This is the
    end-to-end mutation target: making _try_grow_one disable on WorkerAdmitUnavailable
    reds this."""
    _outcome_stub(
        tmp_path, monkeypatch, "worker-admit-restart-window",
        "aira-worker-admit state=unavailable class=admission-unusable reason=dial-failed",
    )
    supervisor = Supervisor()
    supervisor.outer_scope = "/outer"
    supervisor._run_worker_count = 4
    supervisor._run_estimated_bytes = 1 << 20
    supervisor.queue = ["t0", "t1"]
    supervisor.workers[111] = {"in_flight": None}  # a live pool
    assert supervisor._try_grow_one() is False
    assert supervisor.daemon_available is True, (
        "a dial failure during a daemon restart must not disable the daemon on the live path"
    )
    assert "falling back" not in capsys.readouterr().err


def test_next_nodeid_and_requeue_once_semantics():
    supervisor = Supervisor()
    supervisor.queue = ["test_a.py::test_one", "test_b.py::test_two"]
    first = supervisor.next_nodeid()
    assert first == "test_a.py::test_one"
    assert supervisor.attempts[first] == 1
    assert supervisor.requeue_once(first) is True
    assert supervisor.attempts[first] == 1
    again = supervisor.next_nodeid()
    assert again == first
    assert supervisor.attempts[first] == 2
    assert supervisor.requeue_once(first) is False


def test_recycle_after_max_tests_respawns_a_fresh_worker(tmp_path, monkeypatch, pytester):
    outer = tmp_path / "outer"
    outer.mkdir()
    admit_calls = tmp_path / "admit-calls"
    admit = _write_stub(tmp_path / "worker-admit", f"""
import os, sys
open({str(admit_calls)!r}, "a").write("x")
scope = os.path.join({str(outer)!r}, "worker-scope-%d" % os.getpid())
os.makedirs(scope, exist_ok=True)
print("aira-worker-admit state=granted class=granted containment=enforced scope=%s worker_id=1 memory_max=104857600" % scope)
sys.stdout.flush()
sys.stdin.buffer.read()
""")
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", str(outer))
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "cgroup-sub-scope")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")
    monkeypatch.setenv("AIRA_AITEST_WORKER_MAX_TESTS", "1")

    items = pytester.getitems("""
        def test_one():
            assert True

        def test_two():
            assert True
    """)
    supervisor = Supervisor()
    supervisor.collect(items)
    results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=1)

    assert len(results) == 2
    assert all(outcome == "passed" for outcome in results.values())
    # One worker per test proves exactly one recycle event fired between them.
    assert admit_calls.read_text().count("x") == 2


def test_recycle_with_two_concurrent_workers_does_not_hang_on_retirement(tmp_path, monkeypatch, pytester):
    """A forked child inherits DUPLICATES of every already-open fd in the
    parent's fd table (fork() copies the whole table; there is no exec()
    here for CLOEXEC to ever fire) -- without closing every OTHER
    already-known worker's fds before entering its own loop, a
    later-forked worker (here, worker 2) keeps a live copy of an EARLIER
    worker's (worker 1's) admit-lease pipe write end. When the supervisor
    then closes ITS OWN copy of worker 1's admit_process.stdin to retire it
    (recycle, at AIRA_AITEST_WORKER_MAX_TESTS=1), the daemon-side stub's
    stdin-read never sees EOF unless worker 2 ALSO closed its inherited
    duplicate -- admit_process.wait(timeout=5) would then hang/raise. This
    test needs TWO concurrent workers specifically to make that
    fd-inheritance bug observable: Task 13's own test and this file's other
    recycle test above both use worker_count=1, which cannot exercise it at
    all (worker_count=1's startup loop never has two workers registered in
    self.workers at the same time)."""
    outer = tmp_path / "outer"
    outer.mkdir()
    admit_calls = tmp_path / "admit-calls-2"
    admit = _write_stub(tmp_path / "worker-admit-2", f"""
import os, sys
open({str(admit_calls)!r}, "a").write("x")
scope = os.path.join({str(outer)!r}, "worker-scope-%d" % os.getpid())
os.makedirs(scope, exist_ok=True)
print("aira-worker-admit state=granted class=granted containment=enforced scope=%s worker_id=%d memory_max=104857600" % (scope, os.getpid()))
sys.stdout.flush()
sys.stdin.buffer.read()
""")
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", str(outer))
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "cgroup-sub-scope")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")
    monkeypatch.setenv("AIRA_AITEST_WORKER_MAX_TESTS", "1")

    timed_out_waits = []
    original_wait = subprocess.Popen.wait

    def observe_wait(process, *args, **kwargs):
        try:
            return original_wait(process, *args, **kwargs)
        except subprocess.TimeoutExpired:
            timed_out_waits.append(process.args)
            raise

    monkeypatch.setattr(subprocess.Popen, "wait", observe_wait)

    items = pytester.getitems("""
        def test_one():
            assert True

        def test_two():
            assert True

        def test_three():
            assert True

        def test_four():
            assert True
    """)
    supervisor = Supervisor()
    supervisor.collect(items)
    results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=2)

    assert len(results) == 4
    assert all(outcome == "passed" for outcome in results.values())
    # _retire_worker deliberately swallows a TimeoutExpired from this
    # best-effort wait, so observe that actual event directly instead of
    # inferring it from a wall-clock completion bound on a loaded host.
    assert timed_out_waits == [], "retirement timed out waiting for admit relay(s): %r" % timed_out_waits


def test_spawn_worker_child_closes_its_admit_stderr_fd(tmp_path, monkeypatch):
    """A worker is forked without exec(), so it inherits the admit relay's
    stderr pipe read end as well as stdin/stdout. Once the parent closes
    its copy, the relay must immediately see EPIPE on stderr while that
    worker is still alive; otherwise the child is an invisible reader and
    a large relay diagnostic blocks forever. This exercises spawn_worker
    directly because closing the dispatch pipe first (normal retirement)
    lets the worker exit and masks its still-live duplicate."""
    outer = tmp_path / "outer"
    outer.mkdir()
    admit = _write_stub(tmp_path / "worker-admit-stderr-fd", f"""
import os, sys
scope = os.path.join({str(outer)!r}, "worker-scope-%d" % os.getpid())
os.makedirs(scope, exist_ok=True)
print("aira-worker-admit state=granted class=granted containment=enforced scope=%s worker_id=1 memory_max=104857600" % scope)
sys.stdout.flush()
sys.stdin.buffer.read()
try:
    sys.stderr.write("x" * (1 << 20))
    sys.stderr.flush()
except BrokenPipeError:
    pass
""")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)

    supervisor = Supervisor()
    supervisor.outer_scope = str(outer)
    pid = supervisor.spawn_worker(100 * (1 << 20))
    state = supervisor.workers[pid]
    admit_process = state["admit_process"]
    # Drop the parent's reader while the worker is still alive. The child
    # must already have closed its inherited duplicate for the relay's
    # diagnostic write above to fail rather than fill a pipe and hang.
    admit_process.stderr.close()
    admit_process.stdin.close()
    try:
        admit_process.wait(timeout=2)
    finally:
        # stdin has already released this relay, so leave ordinary worker
        # retirement to clean its pipes and child without closing it again.
        state["admit_process"] = None
        supervisor._retire_worker(pid, state)


def test_spawn_worker_closes_dispatch_write_when_placement_ack_is_missing(monkeypatch):
    """The placement-ack failure happens before dispatch_write is wrapped
    into state, so it needs an explicit raw-fd close. A child that exits
    before sending __placed__ makes that branch deterministic without any
    cgroup setup or worker loop."""
    class Stream:
        def close(self):
            pass

    class AdmitProcess:
        def __init__(self):
            self.stdin = Stream()
            self.stdout = Stream()
            self.stderr = Stream()

        def wait(self, timeout):
            pass

    pipes = []
    real_pipe = os.pipe

    def recording_pipe():
        pair = real_pipe()
        pipes.append(pair)
        return pair

    def child_that_never_acks(scope):
        pid = os.fork()
        if pid == 0:
            os._exit(0)
        return pid, False

    supervisor = Supervisor()
    supervisor.acquire_worker = lambda estimated_bytes, estimated_cpu, blocking: (
        {"scope": "/unused", "worker_id": "1", "memory_max": "1"}, AdmitProcess()
    )
    monkeypatch.setattr(supervisor_module.os, "pipe", recording_pipe)
    monkeypatch.setattr(supervisor_module, "fork_worker", child_that_never_acks)

    try:
        supervisor.spawn_worker(1)
        assert False, "expected WorkerPlacementFailed"
    except WorkerPlacementFailed:
        pass

    dispatch_write = pipes[0][1]
    try:
        os.fstat(dispatch_write)
        still_open = True
    except OSError:
        still_open = False
    if still_open:
        os.close(dispatch_write)
    assert still_open is False, "placement failure must not leak the raw dispatch write fd"


def test_spawn_worker_removes_the_granted_scope_dir_on_placement_failure(tmp_path, monkeypatch):
    """Regression test for a real leak (Fable build-review, final gate):
    spawn_worker's placement-failure path released the admit lease but
    never rmdir'd the granted worker scope CreateWorkerScope already
    made -- unlike _retire_worker's identical cleanup on every normal
    retirement. Uses a REAL directory so the rmdir is genuinely
    exercised. Mirrors the fixture pattern of the sibling test above,
    which pins the same failure branch's dispatch-fd cleanup."""
    class Stream:
        def close(self):
            pass

    class AdmitProcess:
        def __init__(self):
            self.stdin = Stream()
            self.stdout = Stream()
            self.stderr = Stream()

        def wait(self, timeout):
            pass

    def child_that_never_acks(scope):
        pid = os.fork()
        if pid == 0:
            os._exit(0)
        return pid, False

    scope_dir = tmp_path / "granted-scope"
    scope_dir.mkdir()
    supervisor = Supervisor()
    supervisor.acquire_worker = lambda estimated_bytes, estimated_cpu, blocking: (
        {"scope": str(scope_dir), "worker_id": "1", "memory_max": "1"}, AdmitProcess()
    )
    monkeypatch.setattr(supervisor_module, "fork_worker", child_that_never_acks)

    try:
        supervisor.spawn_worker(1)
        assert False, "expected WorkerPlacementFailed"
    except WorkerPlacementFailed:
        pass

    assert not scope_dir.exists(), "the placement-failed worker's own scope directory must be removed, not leaked"


def test_crash_mid_test_requeues_once_then_reports_unevaluated(tmp_path, monkeypatch, pytester):
    outer = tmp_path / "outer"
    outer.mkdir()
    admit = _write_stub(tmp_path / "worker-admit", f"""
import os, sys
scope = os.path.join({str(outer)!r}, "worker-scope-%d" % os.getpid())
os.makedirs(scope, exist_ok=True)
print("aira-worker-admit state=granted class=granted containment=enforced scope=%s worker_id=1 memory_max=104857600" % scope)
sys.stdout.flush()
sys.stdin.buffer.read()
""")
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", str(outer))
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "cgroup-sub-scope")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")

    items = pytester.getitems("""
        import os
        def test_crashes():
            os._exit(137)
    """)
    supervisor = Supervisor()
    supervisor.collect(items)
    nodeid = items[0].nodeid
    results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=1)

    assert results[nodeid] == "unevaluated"
    assert supervisor.attempts[nodeid] == 2


def test_crash_on_one_worker_does_not_corrupt_sibling_worker_results(tmp_path, monkeypatch, pytester):
    """A worker crash is expected containment machinery, but handling its
    EOF/requeue path must touch only that worker's in-flight nodeid: a live
    sibling can be reporting ordinary results at the same time, and those
    results must never be lost, duplicated, or relabelled unevaluated.
    Two workers and three non-crashing items make the single-worker crash
    test above insufficient for this regression."""
    outer = tmp_path / "outer"
    outer.mkdir()
    admit = _write_stub(tmp_path / "worker-admit", f"""
import os, sys
scope = os.path.join({str(outer)!r}, "worker-scope-%d" % os.getpid())
os.makedirs(scope, exist_ok=True)
print("aira-worker-admit state=granted class=granted containment=enforced scope=%s worker_id=%d memory_max=104857600" % (scope, os.getpid()))
sys.stdout.flush()
sys.stdin.buffer.read()
""")
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", str(outer))
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "cgroup-sub-scope")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")

    items = pytester.getitems("""
        import os

        def test_crashes():
            os._exit(137)

        def test_one():
            assert True

        def test_two():
            assert True

        def test_three():
            assert True
    """)
    by_name = {item.name: item for item in items}
    supervisor = Supervisor()
    supervisor.collect(items)
    results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=2)

    crashed = by_name["test_crashes"].nodeid
    assert results[crashed] == "unevaluated"
    assert supervisor.attempts[crashed] == 2
    for name in ("test_one", "test_two", "test_three"):
        assert results[by_name[name].nodeid] == "passed"
    assert len(results) == 4
    assert list(results.values()).count("passed") == 3
    assert list(results.values()).count("unevaluated") == 1


def test_drain_worker_handles_eof_arriving_with_final_result_in_one_pass():
    """Regression test for a real bug build-review found: a worker that
    flushes its LAST result and then crashes immediately afterward (spec
    3.4 calls an OOM-between-tests exactly this: "a normal, expected
    event") can deliver that result line AND EOF together in a single
    _drain_available_lines call. The original code only ran crash
    handling when NO lines were read at all, so this case fell through:
    the result got recorded correctly, in_flight was cleared (the worker
    now looks idle), and the very next dispatch into its dead pipe would
    raise an unguarded BrokenPipeError, crashing the whole run and losing
    every remaining result -- on an event class the spec explicitly
    requires this loop to tolerate. Exercises _drain_worker directly
    (not through a real fork) so the EOF-with-trailing-result timing is
    deterministic rather than racy."""
    result_read, result_write = os.pipe()
    os.write(result_write, b"pkg/test_mod.py::test_x passed\n")
    os.close(result_write)  # EOF immediately after the final result.
    os.set_blocking(result_read, False)
    dispatch_read, dispatch_write = os.pipe()

    supervisor = Supervisor()
    pid = 999999  # Not a real child -- os.waitpid raises ChildProcessError,
    # which _retire_worker already catches; no real subprocess is needed
    # to exercise this parsing/bookkeeping path in isolation.
    state = {
        "result_fd": result_read, "read_buffer": b"", "result_eof": False,
        "in_flight": "pkg/test_mod.py::test_x",
        "dispatch_write": os.fdopen(dispatch_write, "w"),
        "admit_process": None, "grant": None,
    }
    supervisor.workers[pid] = state

    supervisor._drain_worker(pid, state)

    assert supervisor.results == {"pkg/test_mod.py::test_x": "passed"}
    assert pid not in supervisor.workers, "worker must be retired, not left registered as idle"
    os.close(dispatch_read)


def test_drain_worker_requeues_real_nodeid_when_result_nodeid_is_wrong(monkeypatch, capsys):
    """A result record for the wrong nodeid is a worker protocol failure,
    not an outcome for that garbage key. _handle_worker_exit owns the
    established first-crash retry bookkeeping, so exercise its direct
    pipe path with a first attempt while stubbing replacement spawning."""
    result_read, result_write = os.pipe()
    real_nodeid = "pkg/test_mod.py::test_real"
    wrong_nodeid = "pkg/test_mod.py::test_WRONG"
    os.write(result_write, (wrong_nodeid + " passed\n").encode("utf-8"))
    os.close(result_write)
    os.set_blocking(result_read, False)
    dispatch_read, dispatch_write = os.pipe()

    supervisor = Supervisor()
    supervisor.attempts[real_nodeid] = 1
    monkeypatch.setattr(supervisor, "_replace_worker", lambda: None)
    pid = 999997
    state = {
        "result_fd": result_read, "read_buffer": b"", "result_eof": False,
        "in_flight": real_nodeid,
        "dispatch_write": os.fdopen(dispatch_write, "w"),
        "admit_process": None, "grant": None,
    }
    supervisor.workers[pid] = state

    supervisor._drain_worker(pid, state)

    assert wrong_nodeid not in supervisor.results
    assert supervisor.queue == [real_nodeid], "the real first-attempt nodeid must be requeued"
    assert supervisor.attempts[real_nodeid] == 1
    assert pid not in supervisor.workers, "protocol-violating worker must be retired"
    stderr = capsys.readouterr().err
    assert real_nodeid in stderr and wrong_nodeid in stderr
    os.close(dispatch_read)


def test_drain_worker_treats_invalid_utf8_on_the_result_pipe_as_a_crash_not_a_process_crash(monkeypatch):
    """Regression test for a real bug (Fable build-review, final gate): a
    stray non-UTF-8 byte on a worker's result pipe used to raise an
    uncaught UnicodeDecodeError (errors="strict") straight out of
    _drain_worker, crashing the WHOLE pytest process and losing every
    result. With errors="replace" the garbage line instead decodes to
    something that fails the existing nodeid-mismatch guard and is
    handled as an ordinary worker crash: requeue-once, not an
    unhandled exception."""
    result_read, result_write = os.pipe()
    real_nodeid = "pkg/test_mod.py::test_real"
    os.write(result_write, b"\xff\xfe not valid utf-8 passed\n")
    os.close(result_write)
    os.set_blocking(result_read, False)
    dispatch_read, dispatch_write = os.pipe()

    supervisor = Supervisor()
    supervisor.attempts[real_nodeid] = 1
    monkeypatch.setattr(supervisor, "_replace_worker", lambda: None)
    pid = 999996
    state = {
        "result_fd": result_read, "read_buffer": b"", "result_eof": False,
        "in_flight": real_nodeid,
        "dispatch_write": os.fdopen(dispatch_write, "w"),
        "admit_process": None, "grant": None,
    }
    supervisor.workers[pid] = state

    supervisor._drain_worker(pid, state)  # must not raise UnicodeDecodeError

    assert supervisor.queue == [real_nodeid], "the real in-flight nodeid must be requeued, not lost"
    assert pid not in supervisor.workers, "the worker reporting garbage must be retired"
    os.close(dispatch_read)


def test_drain_worker_marks_real_nodeid_unevaluated_on_second_wrong_result(monkeypatch):
    """The second malformed result for the same in-flight nodeid consumes
    its one retry just like a second crash: it is honestly unevaluated and
    never recorded under the wrong protocol value."""
    result_read, result_write = os.pipe()
    real_nodeid = "pkg/test_mod.py::test_real"
    wrong_nodeid = "pkg/test_mod.py::test_WRONG"
    os.write(result_write, (wrong_nodeid + " passed\n").encode("utf-8"))
    os.close(result_write)
    os.set_blocking(result_read, False)
    dispatch_read, dispatch_write = os.pipe()

    supervisor = Supervisor()
    supervisor.attempts[real_nodeid] = 2
    monkeypatch.setattr(supervisor, "_replace_worker", lambda: None)
    pid = 999996
    state = {
        "result_fd": result_read, "read_buffer": b"", "result_eof": False,
        "in_flight": real_nodeid,
        "dispatch_write": os.fdopen(dispatch_write, "w"),
        "admit_process": None, "grant": None,
    }
    supervisor.workers[pid] = state

    supervisor._drain_worker(pid, state)

    assert wrong_nodeid not in supervisor.results
    assert supervisor.results[real_nodeid] == "unevaluated"
    assert supervisor.queue == []
    assert pid not in supervisor.workers, "protocol-violating worker must be retired"
    os.close(dispatch_read)


def test_dispatch_to_idle_workers_dispatches_to_a_same_pass_replacement(monkeypatch):
    """Regression test for a real HANG (Sol build-review, AIRA-38 review
    wave), distinct from the "worker that died since last drain" test
    below: that test deliberately stubs _replace_worker to a no-op
    specifically to isolate crash-detection from replacement, which meant
    nothing ever exercised what happens to a replacement worker spawned
    DURING this same _dispatch_to_idle_workers pass. A worker's write pipe
    breaking here triggers _handle_worker_exit -> _replace_worker ->
    spawn_worker, adding a fresh worker to self.workers AFTER this same
    call's list(...) snapshot was already taken -- without the fix, that
    replacement never gets a nodeid THIS pass, and if it is the only
    worker left, nothing else will ever make run()'s select() loop
    re-invoke this method: the run hangs forever with queue work still
    pending. spawn_worker (not _replace_worker) is mocked here -- the
    narrowest boundary that lets _retire_worker/_handle_worker_exit/
    _replace_worker's REAL requeue-once logic run, without a real
    subprocess/fork."""
    dead_dispatch_read, dead_dispatch_write = os.pipe()
    os.close(dead_dispatch_read)  # the worker (and its read end) is already gone
    dead_result_read, dead_result_write = os.pipe()
    os.set_blocking(dead_result_read, False)

    replacement_dispatch_read, replacement_dispatch_write = os.pipe()
    os.set_blocking(replacement_dispatch_read, False)
    replacement_result_read, replacement_result_write = os.pipe()

    supervisor = Supervisor()
    supervisor.queue = ["pkg/test_mod.py::test_x"]
    dead_pid = 999997
    supervisor.workers[dead_pid] = {
        "result_fd": dead_result_read, "read_buffer": b"", "result_eof": False,
        "in_flight": None,
        "dispatch_write": os.fdopen(dead_dispatch_write, "w"),
        "admit_process": None, "grant": None,
    }
    replacement_pid = 999998

    def fake_spawn_worker(estimated_bytes, estimated_cpu=1, blocking=True):
        supervisor.workers[replacement_pid] = {
            "result_fd": replacement_result_read, "read_buffer": b"", "result_eof": False,
            "in_flight": None,
            "dispatch_write": os.fdopen(replacement_dispatch_write, "w"),
            "admit_process": None, "grant": None,
        }
        return replacement_pid

    monkeypatch.setattr(supervisor, "spawn_worker", fake_spawn_worker)

    supervisor._dispatch_to_idle_workers()  # must not hang or raise

    assert dead_pid not in supervisor.workers, "dead worker must be retired, not left registered"
    assert replacement_pid in supervisor.workers, "spawn_worker's replacement must be registered"
    assert supervisor.workers[replacement_pid]["in_flight"] == "pkg/test_mod.py::test_x", (
        "the requeued nodeid must reach the SAME-PASS replacement worker, not sit stranded in the queue"
    )
    assert supervisor.attempts["pkg/test_mod.py::test_x"] == 2, "one dispatch to the dead worker, one to its replacement"
    dispatched = os.read(replacement_dispatch_read, 4096)
    assert dispatched == b"pkg/test_mod.py::test_x\n", "the replacement's own pipe must carry the nodeid, not just in_flight bookkeeping"
    os.close(dead_result_write)
    os.close(replacement_dispatch_read)
    os.close(replacement_result_read)
    os.close(replacement_result_write)


def test_dispatch_to_idle_workers_handles_worker_that_died_since_last_drain(monkeypatch):
    """Regression test for a real bug a second review round found: a
    worker that reports its result (marked idle by _drain_worker) can
    still die -- crash, OOM -- in the gap BEFORE its next dispatch, one
    select() wakeup later than the same-pass EOF case the earlier fix
    closed. Without a guard, the write below raises an unguarded
    BrokenPipeError straight out of run(), crashing the whole suite and
    losing every remaining result. _replace_worker is stubbed out to
    isolate this test to the dispatch/crash-detection path itself,
    without cascading into a real replacement-worker spawn."""
    dispatch_read, dispatch_write = os.pipe()
    os.close(dispatch_read)  # the worker (and its read end) is already gone

    result_read, result_write = os.pipe()
    os.set_blocking(result_read, False)

    supervisor = Supervisor()
    supervisor.queue = ["pkg/test_mod.py::test_x"]
    monkeypatch.setattr(supervisor, "_replace_worker", lambda: None)
    pid = 999998
    state = {
        "result_fd": result_read, "read_buffer": b"", "result_eof": False,
        "in_flight": None,
        "dispatch_write": os.fdopen(dispatch_write, "w"),
        "admit_process": None, "grant": None,
    }
    supervisor.workers[pid] = state

    supervisor._dispatch_to_idle_workers()  # must not raise BrokenPipeError

    assert pid not in supervisor.workers, "dead worker must be retired, not left registered"
    assert supervisor.queue == ["pkg/test_mod.py::test_x"], "nodeid requeued (attempt 1 of 2), not lost"
    assert "pkg/test_mod.py::test_x" not in supervisor.results
    os.close(result_write)


def test_persistent_denial_at_last_worker_retirement_never_ends_run_early(tmp_path, monkeypatch, pytester):
    """Regression test for a real bug a second review round found: when
    the LAST live worker retires (here, via recycle) and its replacement
    is denied, _replace_worker used to just return without spawning,
    relying on "the next retirement" to try again -- but there IS no next
    retirement when the pool is already empty, so the main loop's
    `while self.workers:` would exit immediately with the queue still
    non-empty, dropping every remaining nodeid to unevaluated. Forces
    exactly this: worker_count=1, recycle after 1 test, and the
    replacement admission call denies several times before granting."""
    outer = tmp_path / "outer"
    outer.mkdir()
    denial_state = tmp_path / "denials-remaining"
    denial_state.write_text("5")
    call_count_path = tmp_path / "admit-call-count"
    call_count_path.write_text("0")
    admit = _write_stub(tmp_path / "worker-admit", f"""
import os, sys
calls = int(open({str(call_count_path)!r}).read()) + 1
open({str(call_count_path)!r}, "w").write(str(calls))
# Only the replacement call (after the first worker recycles) is denied a
# few times -- the very first call must succeed so a worker actually
# starts and can complete a test to trigger recycle.
if calls > 1:
    remaining = int(open({str(denial_state)!r}).read())
    if remaining > 0:
        open({str(denial_state)!r}, "w").write(str(remaining - 1))
        print("aira-worker-admit state=denied class=contended reason=insufficient-headroom")
        sys.exit(1)
scope = os.path.join({str(outer)!r}, "worker-scope-%d-%d" % (os.getpid(), calls))
os.makedirs(scope, exist_ok=True)
print("aira-worker-admit state=granted class=granted containment=enforced scope=%s worker_id=%d memory_max=104857600" % (scope, calls))
sys.stdout.flush()
sys.stdin.buffer.read()
""")
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", str(outer))
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "cgroup-sub-scope")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")
    monkeypatch.setenv("AIRA_AITEST_WORKER_MAX_TESTS", "1")
    monkeypatch.setattr("aitest.supervisor._DENIAL_RETRY_SECONDS", 0.01)

    items = pytester.getitems("""
        def test_one():
            assert True

        def test_two():
            assert True
    """)
    supervisor = Supervisor()
    supervisor.collect(items)
    results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=1)

    assert len(results) == 2
    assert all(outcome == "passed" for outcome in results.values())
    assert supervisor.daemon_available is True


def test_daemon_down_fallback_completes_suite_with_one_warning_no_admit_subprocess(tmp_path, monkeypatch, pytester, capsys):
    monkeypatch.delenv("AIRA_AITEST_OUTER_SCOPE", raising=False)
    monkeypatch.setenv("AIRA_AITEST_MAX_WORKERS_FALLBACK", "2")
    monkeypatch.delenv("AIRA_AITEST_WORKER_ADMIT_CMD", raising=False)

    items = pytester.getitems("""
        def test_one():
            assert True

        def test_two():
            assert True
    """)
    supervisor = Supervisor()
    supervisor.collect(items)
    results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=2)

    assert len(results) == 2
    assert all(outcome == "passed" for outcome in results.values())
    assert supervisor.daemon_available is False
    stderr = capsys.readouterr().err
    assert stderr.count("aira aitest:") == 1


def test_malformed_worker_grant_is_terminal_without_losing_collected_results(tmp_path, monkeypatch, pytester, capsys):
    """A relay that was killed partway through a grant can emit a granted
    outcome and omit fields.

    BEHAVIOUR CHANGED BY AIRA-42, deliberately: this used to be treated as
    daemon unavailability, so run() disabled admission and finished the suite
    with UNCONFINED workers. But the Go side now refuses to render a granted
    line without placement fields, so seeing one means the relay and this
    supervisor are out of lockstep -- a contract violation, not evidence about
    the daemon. Resolving it into "there is no daemon" and silently dropping
    RAM containment is exactly the class this fix closes, so it is terminal
    now: the queue is marked unevaluated, loudly, and the daemon stays
    available. What has NOT changed is that no collected item is lost and no
    KeyError escapes spawn_worker."""
    outer = tmp_path / "outer"
    outer.mkdir()
    admit = _write_stub(tmp_path / "worker-admit-malformed", """
import sys
print("aira-worker-admit state=granted class=granted containment=enforced scope=/outer/.aira-worker-1 worker_id=1")
sys.stdout.flush()
sys.exit(0)
""")
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", str(outer))
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "cgroup-sub-scope")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")

    items = pytester.getitems("""
        def test_one():
            assert True

        def test_two():
            assert True
    """)
    supervisor = Supervisor()
    supervisor.collect(items)
    results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=1)

    assert results == {item.nodeid: "unevaluated" for item in items}, (
        "every collected item must still get an honest verdict, never be dropped"
    )
    assert supervisor.daemon_available is True, (
        "a channel contract violation says nothing about the daemon and must not "
        "strip containment for the rest of the run"
    )
    stderr = capsys.readouterr().err
    assert "memory_max" in stderr
    assert "falling back to" not in stderr, "this must never degrade to unconfined workers"


def test_worker_admit_denied_does_not_disable_daemon_and_still_completes(tmp_path, monkeypatch, pytester, capsys):
    """A "denied" response means the daemon is reachable and just declined
    THIS request right now -- it must NOT disable daemon-backed admission
    or fall back to unconfined workers (the bug this fixes: one saturated
    moment permanently stripping containment for the rest of the run).
    This stub denies the first two admission attempts, then grants; the
    suite must still complete with containment intact throughout (no
    fallback warning emitted at all)."""
    outer = tmp_path / "outer"
    outer.mkdir()
    denial_state = tmp_path / "denials-remaining"
    denial_state.write_text("2")
    admit = _write_stub(tmp_path / "worker-admit", f"""
import os, sys
state_path = {str(denial_state)!r}
remaining = int(open(state_path).read())
if remaining > 0:
    open(state_path, "w").write(str(remaining - 1))
    print("aira-worker-admit state=denied class=contended reason=insufficient-headroom")
    sys.exit(1)
scope = os.path.join({str(outer)!r}, "worker-scope-%d" % os.getpid())
os.makedirs(scope, exist_ok=True)
print("aira-worker-admit state=granted class=granted containment=enforced scope=%s worker_id=1 memory_max=104857600" % scope)
sys.stdout.flush()
sys.stdin.buffer.read()
""")
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", str(outer))
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "cgroup-sub-scope")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")

    items = pytester.getitems("""
        def test_one():
            assert True
    """)
    supervisor = Supervisor()
    supervisor.collect(items)
    results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=1)

    assert len(results) == 1
    assert all(outcome == "passed" for outcome in results.values())
    assert supervisor.daemon_available is True
    # The real invariant this test protects (per its own docstring) is "no
    # fallback warning was emitted" -- not "stderr is byte-for-byte empty".
    # _retire_worker's best-effort rmdir of a worker/supervisor scope
    # legitimately logs a diagnostic line when that rmdir fails (e.g. here,
    # because the test-double worker-admit stub grants a plain tmp_path
    # directory, not a real cgroupfs mount, so place_self()'s
    # cgroup.procs write leaves a stray regular file an ordinary rmdir
    # can't remove) -- that's an orthogonal, already-accepted "cosmetic,
    # backstopped by #72's reaper" cleanup path (see _retire_worker),
    # unrelated to whether admission fell back to unconfined workers.
    stderr = capsys.readouterr().err
    assert "falling back to" not in stderr and "UNCONFINED" not in stderr, stderr


def test_request_too_large_at_last_worker_replacement_marks_queue_unevaluated(tmp_path, monkeypatch, pytester, capsys):
    """Regression test for an untested code path (Sol build-review,
    AIRA-38 review wave): _replace_worker's OWN try/except around
    _wait_for_admission_or_disable -- reached only when this is the LAST
    worker, its replacement is denied a few times, and THEN the daemon
    returns a permanent request-invalid/exceeds-ceiling -- is distinct from both
    (a) the simpler top-level path in run()'s own startup loop (covered
    by the sibling test below, whose very first spawn_worker call raises
    WorkerAdmitRequestInvalid directly) and (b) the transient-denial-
    then-eventual-grant path (test_persistent_denial_at_last_worker_
    retirement_never_ends_run_early, above). _wait_for_admission_or_
    disable's own try/except does not catch WorkerAdmitRequestInvalid at
    all, so it must propagate through THIS nested try/except -- exactly
    the path no other test drives. One worker completes and recycles
    normally first, so its replacement attempt is a genuine "last worker
    retiring" case, not the startup path."""
    outer = tmp_path / "outer"
    outer.mkdir()
    call_state = tmp_path / "admit-calls"
    call_state.write_text("0")
    admit = _write_stub(tmp_path / "worker-admit", f"""
import os, sys
state_path = {str(call_state)!r}
count = int(open(state_path).read())
open(state_path, "w").write(str(count + 1))
if count == 0:
    scope = os.path.join({str(outer)!r}, "worker-scope-%d" % os.getpid())
    os.makedirs(scope, exist_ok=True)
    print("aira-worker-admit state=granted class=granted containment=enforced scope=%s worker_id=1 memory_max=104857600" % scope)
    sys.stdout.flush()
    sys.stdin.buffer.read()
elif count == 1:
    print("aira-worker-admit state=denied class=contended reason=insufficient-headroom")
    sys.exit(1)
else:
    print("aira-worker-admit state=denied class=request-invalid reason=exceeds-ceiling")
    sys.exit(1)
""")
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", str(outer))
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "cgroup-sub-scope")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")
    monkeypatch.setenv("AIRA_AITEST_WORKER_MAX_TESTS", "1")  # force recycle after test_one

    items = pytester.getitems("""
        def test_one():
            assert True

        def test_two():
            assert True
    """)
    by_name = {item.name: item for item in items}
    supervisor = Supervisor()
    supervisor.collect(items)
    results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=1)

    assert results[by_name["test_one"].nodeid] == "passed"
    assert results[by_name["test_two"].nodeid] == "unevaluated"
    assert supervisor.daemon_available is True, "a permanent sizing rejection is not daemon unavailability"
    assert "falling back to" not in capsys.readouterr().err


def test_worker_admit_request_too_large_marks_queue_unevaluated_without_disabling_daemon(tmp_path, monkeypatch, pytester, capsys):
    """An exceeds-ceiling denial (class=request-invalid) is a permanent verdict for
    this run's estimated_bytes -- unlike a plain transient denial, it
    never resolves no matter how long the run waits, so the same
    indefinite-retry loop used for plain denials would hang the whole
    suite forever. Every call to worker-admit here returns
    that permanent denial, never a grant. The suite must still terminate
    promptly, with every queued nodeid honestly reported unevaluated
    (never silently dropped), the daemon left available (this is a sizing
    fact, not daemon unreachability), and no unconfined fallback spawned
    (that would silently strip RAM containment for a condition where
    containment was never actually unavailable)."""
    outer = tmp_path / "outer"
    outer.mkdir()
    admit = _write_stub(tmp_path / "worker-admit", """
import sys
print("aira-worker-admit state=denied class=request-invalid reason=exceeds-ceiling")
sys.exit(1)
""")
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", str(outer))
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "cgroup-sub-scope")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")

    items = pytester.getitems("""
        def test_one():
            assert True

        def test_two():
            assert True
    """)
    supervisor = Supervisor()
    supervisor.collect(items)
    started = time.monotonic()
    results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=1)
    elapsed = time.monotonic() - started

    assert results == {item.nodeid: "unevaluated" for item in items}
    assert supervisor.daemon_available is True
    # A permanent sizing rejection is returned immediately, so this is a
    # generous completion bound that catches accidental entry into the
    # indefinite transient-denial retry loop above.
    assert elapsed < 4.0, "run() took %.1fs -- looks like it retried a permanent sizing rejection" % elapsed
    stderr = capsys.readouterr().err
    assert "falling back to" not in stderr and "UNCONFINED" not in stderr, stderr


def test_persistent_denial_never_disables_daemon_or_falls_back(tmp_path, monkeypatch, pytester):
    """Regression test for a real bug build-review found LIVE (reproduced
    end to end: a persistently `denied` -- never `unavailable` -- daemon
    still ran the rest of the suite unconfined): run()'s startup-retry
    loop must keep polling a plain WorkerAdmitDenied INDEFINITELY, never
    give up and call _disable_daemon on exhaustion. Denies the first 8
    attempts (well past the old bounded-retry count of 5) before
    granting, proving the retry is genuinely unbounded, not just given a
    slightly bigger budget."""
    outer = tmp_path / "outer"
    outer.mkdir()
    denial_state = tmp_path / "denials-remaining"
    denial_state.write_text("8")
    admit = _write_stub(tmp_path / "worker-admit", f"""
import os, sys
state_path = {str(denial_state)!r}
remaining = int(open(state_path).read())
if remaining > 0:
    open(state_path, "w").write(str(remaining - 1))
    print("aira-worker-admit state=denied class=contended reason=insufficient-headroom")
    sys.exit(1)
scope = os.path.join({str(outer)!r}, "worker-scope-%d" % os.getpid())
os.makedirs(scope, exist_ok=True)
print("aira-worker-admit state=granted class=granted containment=enforced scope=%s worker_id=1 memory_max=104857600" % scope)
sys.stdout.flush()
sys.stdin.buffer.read()
""")
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", str(outer))
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "cgroup-sub-scope")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")
    monkeypatch.setattr("aitest.supervisor._DENIAL_RETRY_SECONDS", 0.01)

    items = pytester.getitems("""
        def test_one():
            assert True
    """)
    supervisor = Supervisor()
    supervisor.collect(items)
    results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=1)

    assert len(results) == 1
    assert all(outcome == "passed" for outcome in results.values())
    assert supervisor.daemon_available is True


def test_dispatch_handles_parametrized_nodeid_containing_a_space(tmp_path, monkeypatch, pytester):
    """Regression test for a real bug build-review found via live repro
    against real pytest (both review lineages independently, same root
    cause): a parametrized nodeid like test_p[a b] legitimately contains a
    space. _drain_worker's result-line parsing used to split on the FIRST
    space (str.partition), truncating the nodeid and losing the real
    result under a wrong key -- a genuinely passing test was reported
    unevaluated. Fixed by splitting on the LAST space (rpartition)
    instead, since outcome never contains one."""
    outer = tmp_path / "outer"
    outer.mkdir()
    admit = _write_stub(tmp_path / "worker-admit", f"""
import os, sys
scope = os.path.join({str(outer)!r}, "worker-scope-%d" % os.getpid())
os.makedirs(scope, exist_ok=True)
print("aira-worker-admit state=granted class=granted containment=enforced scope=%s worker_id=1 memory_max=104857600" % scope)
sys.stdout.flush()
sys.stdin.buffer.read()
""")
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", str(outer))
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "cgroup-sub-scope")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")

    items = pytester.getitems("""
        import pytest

        @pytest.mark.parametrize("value", ["a b"])
        def test_parametrized(value):
            assert value == "a b"
    """)
    assert " " in items[0].nodeid, "fixture setup did not produce a space-bearing nodeid: %r" % items[0].nodeid
    supervisor = Supervisor()
    supervisor.collect(items)
    results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=1)

    assert results == {items[0].nodeid: "passed"}


def test_replace_worker_transient_unavailable_with_live_sibling_does_not_disable(monkeypatch, capsys):
    """S16 load-bearing property, at the replacement path: with a sibling worker
    still alive, a transient WorkerAdmitUnavailable (the sub-second dial window of a
    daemon RESTART) must be a SKIPPED tick, NEVER a disable. Disabling here would
    strip RAM containment from the rest of the run over a restart the surviving pool
    rode out transparently (the Go relay re-anchors every held lease). A replacement
    made while others are alive is speculative -- it goes through the probe, so the
    probe's own Unavailable is what this exercises.

    The pool-cap gate this test used to cover (don't converge to N unconfined
    workers) now only applies on the empty-pool path and is covered by
    test_replace_worker_still_spawns_fallback_when_under_the_pool_cap and
    test_fallback_worker_count_capped_at_pool_size_not_added_on_top."""
    supervisor = Supervisor()
    supervisor.queue = ["test_a.py::test_one"]
    supervisor._run_worker_count = 2
    supervisor._run_estimated_bytes = 1 << 20
    supervisor.max_workers_fallback = 1
    supervisor.daemon_available = True
    # A sibling worker is still live and dispatching.
    supervisor.workers[111] = {"in_flight": None}
    monkeypatch.setattr(
        supervisor, "_probe_available",
        lambda: (_ for _ in ()).throw(WorkerAdmitUnavailable("dial refused: daemon restarting")),
    )
    fallback_calls = []
    monkeypatch.setattr(supervisor, "_spawn_fallback_worker", lambda: fallback_calls.append(1))

    supervisor._replace_worker()

    assert supervisor.daemon_available is True, (
        "a transient Unavailable on the live-pool replacement path must NOT disable the daemon"
    )
    assert fallback_calls == [], "no fallback: the daemon is still available and the pool is intact"
    assert "falling back" not in capsys.readouterr().err


def test_replace_worker_still_spawns_fallback_when_under_the_pool_cap(monkeypatch):
    """Complement to the test above: the cap must not become "never
    spawn a fallback worker at all" -- when the live pool is genuinely
    under min(worker_count, max_workers_fallback), a fallback worker
    must still be spawned so queue work keeps draining."""
    supervisor = Supervisor()
    supervisor.queue = ["test_a.py::test_one"]
    supervisor._run_worker_count = 2
    supervisor.max_workers_fallback = 1
    supervisor.daemon_available = True
    # No sibling worker survives this retirement -- pool is empty, under
    # the min(2, 1)=1 cap.
    monkeypatch.setattr(
        supervisor, "spawn_worker",
        lambda estimated_bytes, estimated_cpu, blocking: (_ for _ in ()).throw(WorkerAdmitUnavailable("daemon gone")),
    )
    fallback_calls = []
    monkeypatch.setattr(supervisor, "_spawn_fallback_worker", lambda: fallback_calls.append(1))

    supervisor._replace_worker()

    assert supervisor.daemon_available is False
    assert fallback_calls == [1], "pool is under the cap -- a fallback worker must still be spawned"


def test_fallback_worker_count_capped_at_pool_size_not_added_on_top(tmp_path, monkeypatch, pytester):
    """Fallback spawning must respect min(requested_worker_count,
    max_workers_fallback) as the TOTAL pool size -- it must NOT ignore
    --aitest-workers by always growing to the (possibly NumCPU-sized) fallback
    cap regardless of what was actually requested.

    S16 note: under the empty-pool/live-pool split, the daemon is only ever
    DISABLED from an empty pool (the growth path skips a transient Unavailable
    rather than disabling with workers still alive -- see
    test_replace_worker_transient_unavailable_with_live_sibling_does_not_disable).
    So the "already admitted a confined worker, then disabled" shape this test
    once used no longer arises: whenever fallback runs, the pool is empty, and the
    cap this pins is min(worker_count, max_workers_fallback) from zero, never
    max_workers_fallback. Here worker_count=3 < max_workers_fallback=5, so the
    fallback pool must be capped at 3, proving --aitest-workers is honoured."""
    # The daemon is unreachable for every request -- probe and claim alike (no
    # "state=granted" in the body, so no probe wrapper is applied): the empty-pool
    # blocking claim is what disables it, and the fallback pool fills from zero.
    admit = _write_stub(tmp_path / "worker-admit", """
import sys
print("aira-worker-admit state=unavailable class=admission-unusable reason=dial-failed")
sys.stdout.flush()
sys.exit(1)
""")
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", "/outer")
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "cgroup-sub-scope")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    monkeypatch.setenv("AIRA_AITEST_MAX_WORKERS_FALLBACK", "5")

    items = pytester.getitems("""
        def test_one():
            assert True

        def test_two():
            assert True

        def test_three():
            assert True
    """)
    supervisor = Supervisor()
    supervisor.collect(items)
    fallback_spawns = []
    original_spawn_fallback = supervisor._spawn_fallback_worker

    def counting_spawn_fallback():
        pid = original_spawn_fallback()
        fallback_spawns.append(pid)
        return pid

    supervisor._spawn_fallback_worker = counting_spawn_fallback

    results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=3)

    assert len(results) == 3
    assert all(outcome == "passed" for outcome in results.values())
    assert supervisor.daemon_available is False
    # The fallback pool is capped at min(worker_count=3, max_workers_fallback=5),
    # NOT grown to max_workers_fallback=5 -- --aitest-workers is honoured.
    assert 1 <= len(fallback_spawns) <= 3


def test_startup_never_admits_more_workers_than_there_is_queued_work(tmp_path, monkeypatch, pytester):
    """AIRA-37 residue #2. run()'s confined startup loop guarded only on
    `if not self.queue: break`, but the queue is not decremented until the
    LATER _dispatch_to_idle_workers() pass -- so with one collected test and
    --aitest-workers=4, all four workers were admitted and forked before a
    single nodeid was dispatched. Three of them then sat idle until the
    end-of-run __stop__ broadcast retired them.

    Not merely wasted fork+admission overhead: each of those workers holds a
    real daemon grant against this run's aggregate memory ledger for its whole
    (useless) lifetime, so needless over-spawn makes hitting the aggregate cap
    -- and therefore stalling in _wait_for_admission_or_disable -- more likely
    than the requested pool size warrants.

    The admit-call counter is the load-bearing assertion: results alone stay
    correct either way, which is exactly why this went unnoticed."""
    outer = tmp_path / "outer"
    outer.mkdir()
    admit_calls = tmp_path / "admit-calls"
    admit = _write_stub(tmp_path / "worker-admit", f"""
import os, sys
open({str(admit_calls)!r}, "a").write("x")
scope = os.path.join({str(outer)!r}, "worker-scope-%d" % os.getpid())
os.makedirs(scope, exist_ok=True)
print("aira-worker-admit state=granted class=granted containment=enforced scope=%s worker_id=1 memory_max=104857600" % scope)
sys.stdout.flush()
sys.stdin.buffer.read()
""")
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", str(outer))
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "cgroup-sub-scope")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")

    items = pytester.getitems("""
        def test_only_one():
            assert True
    """)
    supervisor = Supervisor()
    supervisor.collect(items)

    results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=4)

    assert results == {items[0].nodeid: "passed"}
    assert admit_calls.read_text().count("x") == 1, (
        "one queued test must admit exactly one worker, not worker_count of them"
    )


def test_startup_admits_one_worker_per_queued_test_up_to_the_pool_size(tmp_path, monkeypatch, pytester):
    """The complement of the test above: the over-spawn guard must not become
    "only ever admit one worker". With more queued tests than the requested
    pool size, the full pool is still admitted."""
    outer = tmp_path / "outer"
    outer.mkdir()
    admit_calls = tmp_path / "admit-calls"
    admit = _write_stub(tmp_path / "worker-admit", f"""
import os, sys
open({str(admit_calls)!r}, "a").write("x")
scope = os.path.join({str(outer)!r}, "worker-scope-%d" % os.getpid())
os.makedirs(scope, exist_ok=True)
print("aira-worker-admit state=granted class=granted containment=enforced scope=%s worker_id=1 memory_max=104857600" % scope)
sys.stdout.flush()
sys.stdin.buffer.read()
""")
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", str(outer))
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "cgroup-sub-scope")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")

    items = pytester.getitems("""
        import time

        def test_one():
            time.sleep(0.2)

        def test_two():
            time.sleep(0.2)

        def test_three():
            time.sleep(0.2)

        def test_four():
            time.sleep(0.2)
    """)
    supervisor = Supervisor()
    supervisor.collect(items)

    results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=2)

    assert len(results) == 4
    assert all(outcome == "passed" for outcome in results.values())
    assert admit_calls.read_text().count("x") == 2, (
        "four queued tests and a pool size of two must admit the full pool"
    )


def test_pool_covers_the_queue_counts_only_idle_workers():
    """The property the helper is SHAPED for, which neither startup test can
    see (build-review): at startup nothing is in flight, so counting idle
    workers and counting all workers are indistinguishable there -- a version
    written as `len(self.workers) >= len(self.queue)` passes every other test
    in this file. A busy worker is not cover for a queued nodeid, and this is
    what makes the helper correct at a call site where something IS in flight
    (the docstring claims a future _replace_worker call site would be safe;
    that claim rests entirely on this).

    The missing-key case is directional, not cosmetic: a state dict that has
    not reached its final shape must count as NOT idle, because counting it as
    idle would claim capacity that was never established."""
    supervisor = Supervisor()
    supervisor.queue = ["pkg/test_mod.py::test_a", "pkg/test_mod.py::test_b"]
    supervisor.workers = {
        101: {"in_flight": None},
        102: {"in_flight": "pkg/test_mod.py::test_running"},
    }

    assert supervisor._pool_covers_the_queue() is False, (
        "one idle worker does not cover two queued nodeids -- a busy worker is not cover"
    )

    supervisor.workers[102]["in_flight"] = None
    assert supervisor._pool_covers_the_queue() is True

    supervisor.workers[103] = {}  # registered, but not yet in its final shape
    supervisor.queue.append("pkg/test_mod.py::test_c")
    assert supervisor._pool_covers_the_queue() is False, (
        "a state dict with no in_flight key must not be counted as available capacity"
    )


def test_fallback_startup_never_forks_more_workers_than_there_is_queued_work(tmp_path, monkeypatch, pytester):
    """AIRA-37 residue #2, the daemon-down half. The fallback startup loop
    carried the identical `if not self.queue: break` guard against a queue
    nothing has decremented yet, so one collected test with
    --aitest-workers=4 forked four unconfined workers."""
    monkeypatch.delenv("AIRA_AITEST_OUTER_SCOPE", raising=False)
    monkeypatch.setenv("AIRA_AITEST_MAX_WORKERS_FALLBACK", "5")

    items = pytester.getitems("""
        def test_only_one():
            assert True
    """)
    supervisor = Supervisor()
    supervisor.collect(items)
    fallback_spawns = []
    original_spawn_fallback = supervisor._spawn_fallback_worker

    def counting_spawn_fallback():
        pid = original_spawn_fallback()
        fallback_spawns.append(pid)
        return pid

    supervisor._spawn_fallback_worker = counting_spawn_fallback

    results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=4)

    assert results == {items[0].nodeid: "passed"}
    assert supervisor.daemon_available is False
    assert len(fallback_spawns) == 1, (
        "one queued test must fork exactly one fallback worker, not min(worker_count, cap) of them"
    )


# S2a/T8 removed the supervisor sub-scope entirely: post-T7 the supervisor runs
# directly in the parent confine scope, so there is no .aira-supervisor child for
# aitest to create or rmdir. The `_cleanup_supervisor_scope` method and its three
# unit tests were deleted with it (the outer/parent scope is `aira confine`'s to
# tear down, never aitest's). The supervisor-peak measurement read now targets the
# parent scope -- covered by test_measurement_report.py.


# ---------------------------------------------------------------------------
# Slice 2 (AIRA-31): validate-then-stage-then-replay, and the synthesized
# report for a nodeid that ends the run unevaluated.
# ---------------------------------------------------------------------------


class _ReplaySpy:
    """Records everything the supervisor replays into the REAL pytest hooks."""

    def __init__(self):
        self.reports = []
        self.logstarts = []
        self.logfinishes = []

    def pytest_runtest_logstart(self, nodeid, location):
        self.logstarts.append((nodeid, location))

    def pytest_runtest_logfinish(self, nodeid, location):
        self.logfinishes.append((nodeid, location))

    def pytest_runtest_logreport(self, report):
        self.reports.append(report)


@contextlib.contextmanager
def _replay_spy(config):
    spy = _ReplaySpy()
    config.pluginmanager.register(spy, name="aitest-replay-spy")
    try:
        yield spy
    finally:
        config.pluginmanager.unregister(spy)


def _real_event_lines(item):
    """Produces REAL wire lines for one item by actually running it through
    worker.run_one -- real serialized TestReports, not hand-built stand-ins,
    so these tests exercise the same bytes a real worker writes."""
    outcome, events = run_one(item)
    lines = [
        _EVENT_LINE_PREFIX + json.dumps(_tag_tuples(event), default=str)
        for event in events
    ]
    return outcome, lines


def _fake_worker_state(supervisor, nodeid, lines, close_after=True):
    """Wires a fake worker whose result pipe already holds `lines`.

    Returns (pid, state, cleanup_fds, write_fd) -- write_fd is None when the
    pipe was closed (EOF) immediately, and otherwise stays open so a test can
    _feed() a later line into the SAME worker."""
    result_read, result_write = os.pipe()
    payload = "".join(line + "\n" for line in lines)
    os.write(result_write, payload.encode("utf-8"))
    if close_after:
        os.close(result_write)
        result_write = None
    os.set_blocking(result_read, False)
    dispatch_read, dispatch_write = os.pipe()
    pid = 999000 + len(supervisor.workers)
    state = {
        "result_fd": result_read, "read_buffer": b"", "result_eof": False,
        "in_flight": nodeid,
        "dispatch_write": os.fdopen(dispatch_write, "w"),
        "admit_process": None, "grant": None,
        "pending_events": [],
    }
    supervisor.workers[pid] = state
    return pid, state, dispatch_read, result_write


def _feed(write_fd, line):
    os.write(write_fd, (line + "\n").encode("utf-8"))


def test_drain_worker_stages_and_replays_a_fully_valid_batch_only_after_the_result_line(pytester, monkeypatch):
    """The positive case: logstart, three real reports and logfinish stage
    silently, and replay in order ONLY once the plain result line lands."""
    items = pytester.getitems("""
        def test_ok():
            assert True
    """)
    item = items[0]
    nodeid = item.nodeid
    outcome, event_lines = _real_event_lines(item)
    assert outcome == "passed"

    supervisor = Supervisor(config=item.config)
    supervisor.collect(items)
    monkeypatch.setattr(supervisor, "_replace_worker", lambda: None)

    # First pass: events only, no result line yet.
    pid, state, dispatch_read, write_fd = _fake_worker_state(
        supervisor, nodeid, event_lines, close_after=False
    )
    with _replay_spy(item.config) as spy:
        supervisor._drain_worker(pid, state)
        assert spy.reports == [] and spy.logstarts == [] and spy.logfinishes == [], (
            "nothing may replay before the plain result line confirms the nodeid"
        )
        assert len(state["pending_events"]) == len(event_lines)
        assert nodeid not in supervisor.results

        # Second pass: the plain result line arrives.
        _feed(write_fd, "%s passed" % nodeid)
        supervisor._drain_worker(pid, state)

        assert [report.when for report in spy.reports] == ["setup", "call", "teardown"]
        assert all(report.nodeid == nodeid for report in spy.reports)
        assert [n for n, _ in spy.logstarts] == [nodeid]
        assert [n for n, _ in spy.logfinishes] == [nodeid]
        assert isinstance(spy.logstarts[0][1], tuple), "location must survive as a tuple"
    assert supervisor.results[nodeid] == "passed"
    assert state["pending_events"] == []
    os.close(dispatch_read)
    os.close(write_fd)


def test_drain_worker_validates_the_whole_batch_before_replaying_any_of_it(pytester, monkeypatch, capsys):
    """Sol round-2's precise requirement: a malformed LATER event in an
    otherwise-valid batch must leave ZERO events replayed -- not the two valid
    ones that preceded it, which could never be un-replayed."""
    items = pytester.getitems("""
        def test_ok():
            assert True
    """)
    item = items[0]
    nodeid = item.nodeid
    _outcome, event_lines = _real_event_lines(item)
    # Valid logstart + valid report, then a well-formed JSON event of an
    # unrecognized kind, then the plain result line.
    poisoned = event_lines[:2] + [
        _EVENT_LINE_PREFIX + json.dumps({"kind": "not-a-real-kind", "nodeid": nodeid}),
    ] + ["%s passed" % nodeid]

    supervisor = Supervisor(config=item.config)
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")
    supervisor.collect(items)
    assert supervisor.next_nodeid() == nodeid  # first dispatch, exactly as run() does
    monkeypatch.setattr(supervisor, "_replace_worker", lambda: None)
    pid, state, dispatch_read, _write_fd = _fake_worker_state(supervisor, nodeid, poisoned)

    with _replay_spy(item.config) as spy:
        supervisor._drain_worker(pid, state)

    assert spy.reports == [], "a malformed later event must un-do nothing, by replaying nothing"
    assert spy.logstarts == []
    assert spy.logfinishes == []
    assert nodeid not in supervisor.results, "the poisoned batch must take the crash path"
    assert supervisor.queue == [nodeid], "the crash path's requeue-once must fire"
    assert pid not in supervisor.workers
    assert "aira aitest:" in capsys.readouterr().err
    os.close(dispatch_read)


def test_drain_worker_rejects_a_well_formed_event_for_the_wrong_nodeid(pytester, monkeypatch, capsys):
    """Sol round-2: EVERY staged event's own nodeid must match in_flight, not
    just the plain result line's. A well-formed event for the WRONG nodeid
    (e.g. from the AIRA-40-class inherited-fd surface) is a protocol failure
    and takes the same crash path as a malformed one."""
    items = pytester.getitems("""
        def test_ok():
            assert True

        def test_other():
            assert True
    """)
    by_name = {item.name: item for item in items}
    item = by_name["test_ok"]
    nodeid = item.nodeid
    _outcome, event_lines = _real_event_lines(item)
    _other_outcome, other_lines = _real_event_lines(by_name["test_other"])
    mixed = event_lines[:2] + other_lines[1:2] + ["%s passed" % nodeid]

    supervisor = Supervisor(config=item.config)
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")
    supervisor.collect(items)
    assert supervisor.next_nodeid() == nodeid  # first dispatch, exactly as run() does
    monkeypatch.setattr(supervisor, "_replace_worker", lambda: None)
    pid, state, dispatch_read, _write_fd = _fake_worker_state(supervisor, nodeid, mixed)

    with _replay_spy(item.config) as spy:
        supervisor._drain_worker(pid, state)

    assert spy.reports == []
    assert nodeid not in supervisor.results
    assert supervisor.queue == [nodeid, by_name["test_other"].nodeid], (
        "the real in-flight nodeid must be requeued at the head, ahead of the "
        "still-undispatched queue"
    )
    assert "aira aitest:" in capsys.readouterr().err
    os.close(dispatch_read)


def test_drain_worker_crashes_on_an_event_line_with_nothing_in_flight(pytester, monkeypatch, capsys):
    """v5, Fable's precision fix: an event arriving with in_flight None is
    never staged silently for a later batch check to notice -- it takes the
    crash path immediately, so the diagnostic says where things went wrong."""
    items = pytester.getitems("""
        def test_ok():
            assert True
    """)
    item = items[0]
    _outcome, event_lines = _real_event_lines(item)

    supervisor = Supervisor(config=item.config)
    supervisor.collect(items)
    monkeypatch.setattr(supervisor, "_replace_worker", lambda: None)
    pid, state, dispatch_read, _write_fd = _fake_worker_state(supervisor, None, event_lines[:1])

    with _replay_spy(item.config) as spy:
        supervisor._drain_worker(pid, state)

    assert spy.reports == []
    assert pid not in supervisor.workers
    assert "no test in flight" in capsys.readouterr().err
    os.close(dispatch_read)


def test_drain_worker_discards_staged_events_on_a_crash_before_the_result_line(tmp_path, monkeypatch, pytester):
    """v2's critical crash-atomicity regression test, now at the replay level:
    a crash before the result line must replay NOTHING, and the successful
    retry's OWN events must then replay exactly once -- never the crashed
    attempt's, never twice."""
    outer = tmp_path / "outer"
    outer.mkdir()
    admit = _write_stub(tmp_path / "worker-admit", f"""
import os, sys
scope = os.path.join({str(outer)!r}, "worker-scope-%d" % os.getpid())
os.makedirs(scope, exist_ok=True)
print("aira-worker-admit state=granted class=granted containment=enforced scope=%s worker_id=1 memory_max=104857600" % scope)
sys.stdout.flush()
sys.stdin.buffer.read()
""")
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", str(outer))
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "cgroup-sub-scope")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")

    marker = tmp_path / "attempt-marker"
    items = pytester.getitems(f"""
        import os

        def test_crashes_once_then_passes():
            marker = {str(marker)!r}
            if not os.path.exists(marker):
                open(marker, "w").write("1")
                print("FIRST-ATTEMPT-OUTPUT")
                os._exit(137)
            print("SECOND-ATTEMPT-OUTPUT")
    """)
    item = items[0]
    nodeid = item.nodeid
    supervisor = Supervisor(config=item.config)
    supervisor.collect(items)

    with _replay_spy(item.config) as spy:
        results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=1)

    assert results[nodeid] == "passed"
    assert supervisor.attempts[nodeid] == 2
    call_reports = [r for r in spy.reports if r.when == "call"]
    assert len(call_reports) == 1, (
        "exactly one call report for this nodeid -- the crashed attempt's staged "
        "events must have been discarded: %r" % (spy.reports,)
    )
    assert "SECOND-ATTEMPT-OUTPUT" in call_reports[0].capstdout
    assert "FIRST-ATTEMPT-OUTPUT" not in call_reports[0].capstdout
    assert len(spy.logstarts) == 1 and len(spy.logfinishes) == 1


def test_run_synthesizes_and_replays_an_honest_report_for_a_twice_crashed_nodeid(tmp_path, monkeypatch, pytester):
    """Fable's original finding, Sol round-2's report-shape correction, v5's
    redesign to a post-run final pass: if both attempts crash, both staged
    batches are (correctly) discarded, so junitxml would otherwise have NO
    <testcase> element at all for a test that really ran -- a real result
    silently missing from the report. Exactly one honest synthesized report
    must be replayed instead: not zero, not two."""
    outer = tmp_path / "outer"
    outer.mkdir()
    admit = _write_stub(tmp_path / "worker-admit", f"""
import os, sys
scope = os.path.join({str(outer)!r}, "worker-scope-%d" % os.getpid())
os.makedirs(scope, exist_ok=True)
print("aira-worker-admit state=granted class=granted containment=enforced scope=%s worker_id=1 memory_max=104857600" % scope)
sys.stdout.flush()
sys.stdin.buffer.read()
""")
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", str(outer))
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "cgroup-sub-scope")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")

    items = pytester.getitems("""
        import os
        def test_crashes():
            os._exit(137)
    """)
    item = items[0]
    nodeid = item.nodeid
    supervisor = Supervisor(config=item.config)
    supervisor.collect(items)

    with _replay_spy(item.config) as spy:
        results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=1)

    assert results[nodeid] == "unevaluated"
    assert len(spy.reports) == 1, "exactly one report, never zero and never two: %r" % (spy.reports,)
    report = spy.reports[0]
    assert report.nodeid == nodeid
    # NOT the literal string "unevaluated": junitxml silently IGNORES an
    # outcome it does not recognize, which is exactly the failure this fix
    # exists to prevent.
    assert report.outcome == "failed"
    assert "unevaluated" in str(report.longrepr)
    assert report.start > 0 and report.stop >= report.start, (
        "--durations and junit's own time= attribute read these directly"
    )
    assert [n for n, _ in spy.logstarts] == [nodeid]
    assert [n for n, _ in spy.logfinishes] == [nodeid]


def test_run_synthesizes_a_report_for_every_never_dispatched_nodeid_after_fail_queue_terminal(tmp_path, monkeypatch, pytester):
    """The SAME post-run pass (not a per-site helper) must also cover
    _fail_queue_terminal's own unevaluated-marking: nodes still queued, never
    even dispatched, after a permanent daemon rejection.

    AIRA-235: the refusal here is a NON-ceiling request-invalid
    (worker-scope-create-failed), which still drains the WHOLE queue via
    _fail_queue_terminal. An exceeds-ceiling refusal now takes the per-nodeid
    path instead (test_empty_pool_ceiling_refusal_marks_only_that_nodeid_then_retries
    in test_cpu_growth.py), so this test uses a non-ceiling terminal to keep
    exercising the whole-queue _fail_queue_terminal -> synthesize coverage it exists
    for."""
    outer = tmp_path / "outer"
    outer.mkdir()
    call_state = tmp_path / "admit-calls"
    call_state.write_text("0")
    admit = _write_stub(tmp_path / "worker-admit", f"""
import os, sys
state_path = {str(call_state)!r}
count = int(open(state_path).read())
open(state_path, "w").write(str(count + 1))
if count == 0:
    scope = os.path.join({str(outer)!r}, "worker-scope-%d" % os.getpid())
    os.makedirs(scope, exist_ok=True)
    print("aira-worker-admit state=granted class=granted containment=enforced scope=%s worker_id=1 memory_max=104857600" % scope)
    sys.stdout.flush()
    sys.stdin.buffer.read()
else:
    print("aira-worker-admit state=denied class=request-invalid reason=worker-scope-create-failed")
    sys.exit(1)
""")
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", str(outer))
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "cgroup-sub-scope")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")
    monkeypatch.setenv("AIRA_AITEST_WORKER_MAX_TESTS", "1")  # force recycle after test_one

    items = pytester.getitems("""
        def test_one():
            assert True

        def test_two():
            assert True
    """)
    by_name = {item.name: item for item in items}
    supervisor = Supervisor(config=items[0].config)
    supervisor.collect(items)

    with _replay_spy(items[0].config) as spy:
        results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=1)

    assert results[by_name["test_one"].nodeid] == "passed"
    assert results[by_name["test_two"].nodeid] == "unevaluated"

    synthesized = [r for r in spy.reports if r.nodeid == by_name["test_two"].nodeid]
    assert len(synthesized) == 1
    assert synthesized[0].outcome == "failed"
    assert "unevaluated" in str(synthesized[0].longrepr)
    # The daemon's own permanent-rejection reason must survive into the
    # synthesized message rather than being flattened to a generic string.
    assert "worker-scope-create-failed" in str(synthesized[0].longrepr)
    # test_one really ran, so its own three real reports replayed and it must
    # NOT also get a synthesized one.
    real = [r for r in spy.reports if r.nodeid == by_name["test_one"].nodeid]
    assert [r.when for r in real] == ["setup", "call", "teardown"]


def test_run_synthesizes_a_report_even_for_a_result_defaulted_by_init_pys_own_fallback(tmp_path, monkeypatch, pytester):
    """v5, Fable's third-site finding.

    FINDING (verified by reading every terminal path in Supervisor.run, not
    guessed): __init__.py's `results.get(item.nodeid, "unevaluated")` default
    has NO reachable trigger in today's supervisor -- every path that ends a
    nodeid's life writes into self.results (_drain_worker's own assignment,
    _handle_worker_exit's retry-exhausted branch, and _fail_queue_terminal's
    setdefault drain), and _replace_worker only returns without spawning while
    other workers are still live. It is a DEFENSIVE default.

    That is precisely why the synthesis pass iterates self.items_by_nodeid and
    reads self.results.get(nodeid, "unevaluated") rather than iterating
    self.results' own keys (Sol round-3, mandatory): iterating self.results
    could not possibly see a nodeid missing from it entirely. This test pins
    that structural guarantee by forcing the exact condition the default
    guards against -- run() returning with collected nodeids never recorded --
    via a worker replacement that does not happen, so a future change that
    makes it genuinely reachable cannot silently drop those tests from the
    report."""
    monkeypatch.delenv("AIRA_AITEST_OUTER_SCOPE", raising=False)
    monkeypatch.delenv("AIRA_AITEST_WORKER_ADMIT_CMD", raising=False)

    items = pytester.getitems("""
        import os

        def test_crashes():
            os._exit(137)

        def test_never_dispatched():
            assert True
    """)
    by_name = {item.name: item for item in items}
    supervisor = Supervisor(config=items[0].config)
    supervisor.collect(items)
    # The pool never refills, so run() ends with BOTH nodeids absent from
    # self.results -- the __init__.py-default condition, reproduced exactly.
    monkeypatch.setattr(supervisor, "_replace_worker", lambda: None)

    with _replay_spy(items[0].config) as spy:
        results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=1)

    for name in ("test_crashes", "test_never_dispatched"):
        nodeid = by_name[name].nodeid
        assert nodeid not in results, (
            "precondition: this test only proves anything if run() really did "
            "leave %r absent from results" % nodeid
        )
        synthesized = [r for r in spy.reports if r.nodeid == nodeid]
        assert len(synthesized) == 1, "%s: %r" % (name, spy.reports)
        assert synthesized[0].outcome == "failed"
        assert "unevaluated" in str(synthesized[0].longrepr)


def test_drain_worker_still_handles_the_existing_result_line_format_unmodified(pytester, monkeypatch):
    """Slice 1's plain result line is untouched: with no events staged at all,
    a bare "<nodeid> <outcome>" line still records exactly as it did, and
    replays nothing."""
    items = pytester.getitems("""
        def test_ok():
            assert True
    """)
    item = items[0]
    nodeid = item.nodeid
    supervisor = Supervisor(config=item.config)
    supervisor.collect(items)
    monkeypatch.setattr(supervisor, "_replace_worker", lambda: None)
    pid, state, dispatch_read, _write_fd = _fake_worker_state(supervisor, nodeid, ["%s passed" % nodeid])

    with _replay_spy(item.config) as spy:
        supervisor._drain_worker(pid, state)

    assert supervisor.results == {nodeid: "passed"}
    assert spy.reports == []
    os.close(dispatch_read)


def test_supervisor_without_a_config_replays_nothing_and_still_records_results(pytester, monkeypatch):
    """Supervisor(config=None) stays fully usable (every Slice 1 test builds
    one that way): with no hook caller there is nothing to replay into, and
    the plain result bookkeeping is unchanged."""
    items = pytester.getitems("""
        def test_ok():
            assert True
    """)
    item = items[0]
    nodeid = item.nodeid
    _outcome, event_lines = _real_event_lines(item)

    supervisor = Supervisor()
    assert supervisor.config is None
    supervisor.collect(items)
    monkeypatch.setattr(supervisor, "_replace_worker", lambda: None)
    pid, state, dispatch_read, _write_fd = _fake_worker_state(
        supervisor, nodeid, event_lines + ["%s passed" % nodeid]
    )

    with _replay_spy(item.config) as spy:
        supervisor._drain_worker(pid, state)

    assert supervisor.results == {nodeid: "passed"}
    assert spy.reports == []
    os.close(dispatch_read)


def test_drain_worker_replays_nothing_when_staged_events_are_followed_by_eof(pytester, monkeypatch):
    """Build-review finding 1 (AIRA-31): crash-atomicity in the shape that
    actually happens under memory pressure -- the worker's buffered event
    lines were (partially) flushed to the pipe, then it was group-killed
    BEFORE its plain result line. Staged events + EOF must replay NOTHING and
    take the requeue-once path. The existing crash test os._exit()s inside
    the test body, so its crashed attempt never emits an event and never
    reaches this branch -- a mutant that replays the staged batch from inside
    _handle_worker_exit survived all 102 tests without this one."""
    items = pytester.getitems("""
        def test_ok():
            assert True
    """)
    item = items[0]
    nodeid = item.nodeid
    _outcome, event_lines = _real_event_lines(item)
    supervisor = Supervisor(config=item.config)
    supervisor.collect(items)
    assert supervisor.next_nodeid() == nodeid
    monkeypatch.setattr(supervisor, "_replace_worker", lambda: None)
    pid, state, dispatch_read, _write_fd = _fake_worker_state(supervisor, nodeid, event_lines, close_after=True)

    with _replay_spy(item.config) as spy:
        supervisor._drain_worker(pid, state)

    assert spy.reports == [] and spy.logstarts == [] and spy.logfinishes == [], (
        "staged events were replayed on a crash before the result line: %r" % (spy.reports,)
    )
    assert nodeid not in supervisor.results
    assert supervisor.queue == [nodeid]
    assert pid not in supervisor.workers
    os.close(dispatch_read)


def test_drain_worker_rejects_a_logstart_event_for_the_wrong_nodeid(pytester, monkeypatch, capsys):
    """Build-review finding 2 (AIRA-31), Sol round-2: EVERY event's nodeid
    must match in_flight -- including a logstart/logfinish, whose ONLY nodeid
    is the top-level one. A report event carries a second copy inside its
    serialized data, which is what the existing wrong-nodeid test exercises;
    that second check alone would let a wrong-nodeid logstart be silently
    replayed under the in-flight nodeid (the AIRA-40-class inherited-fd
    surface) -- a mutant deleting the top-level nodeid check survived all
    102 tests without this one."""
    items = pytester.getitems("""
        def test_ok():
            assert True

        def test_other():
            assert True
    """)
    by_name = {item.name: item for item in items}
    item = by_name["test_ok"]
    nodeid = item.nodeid
    _o, event_lines = _real_event_lines(item)
    _o2, other_lines = _real_event_lines(by_name["test_other"])
    mixed = event_lines[:1] + other_lines[:1] + event_lines[1:] + ["%s passed" % nodeid]

    supervisor = Supervisor(config=item.config)
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")
    supervisor.collect(items)
    assert supervisor.next_nodeid() == nodeid
    monkeypatch.setattr(supervisor, "_replace_worker", lambda: None)
    pid, state, dispatch_read, _write_fd = _fake_worker_state(supervisor, nodeid, mixed)

    with _replay_spy(item.config) as spy:
        supervisor._drain_worker(pid, state)

    assert spy.reports == [] and spy.logstarts == [], (
        "a logstart for the WRONG nodeid was accepted and replayed: %r" % (spy.logstarts,)
    )
    assert nodeid not in supervisor.results
    assert "aira aitest:" in capsys.readouterr().err
    os.close(dispatch_read)


# ---------------------------------------------------------------------------
# AIRA-92: no unbounded blocking read may sit on the dispatch loop.
#
# The supervisor is single-threaded. Every one of these reads, while blocked,
# drains no worker result pipe and dispatches no queued nodeid to an already
# idle worker -- so an unbounded one does not merely delay a replacement, it
# freezes the entire pool: process alive, near-zero CPU, output frozen mid-run,
# with no diagnostic. That is AIRA-92's reported signature.
# ---------------------------------------------------------------------------


def test_unresponsive_growth_probe_does_not_wedge_a_live_pool(tmp_path, monkeypatch):
    """S16 retarget of the AIRA-92 whole-pool regression onto the path the property
    now lives on. A relay that answers NOTHING to a growth PROBE must cost at most
    one BOUNDED attempt: it must not freeze the single-threaded dispatch loop and
    must not disable the daemon.

    The property is now specifically a LIVE-pool one. Under S15 the EMPTY-pool
    blocking claim is deliberately UNBOUNDED -- a run with no workers genuinely waits
    for admission rather than silently falling back to unconfined -- so "don't wedge
    the pool" only means anything where there IS a pool to wedge. This test seeds one
    live worker and wedges the probe (which is the only relay call a live-pool growth
    tick makes before it would claim), proving the growth path stays bounded."""
    admit = _write_stub(tmp_path / "worker-admit-wedged-probe", """
import sys, time
# Wedge ONLY the non-blocking probe (--max-wait 0s). This isolates the live-pool
# growth probe from the empty-pool blocking claim (which passes no --max-wait and
# is deliberately unbounded).
if "0s" in sys.argv:
    time.sleep(600)
""")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    monkeypatch.setenv("AIRA_AITEST_ADMIT_READ_GRACE", "1")
    supervisor = Supervisor()
    supervisor.outer_scope = "/outer"
    supervisor._run_worker_count = 4
    supervisor._run_estimated_bytes = 1 << 20
    supervisor.queue = ["t0", "t1", "t2", "t3"]
    supervisor.workers[111] = {"in_flight": None}  # a live worker: this is a LIVE pool

    started = time.monotonic()
    grew = supervisor._maybe_grow_pool()
    elapsed = time.monotonic() - started

    assert grew is False, "a wedged probe grants nothing"
    assert elapsed < 30, (
        "the growth probe read was not bounded (%.1fs) -- a wedged probe wedged the loop" % elapsed
    )
    assert supervisor.daemon_available is True, "a wedged probe must not disable the daemon"


def test_bounded_growth_claim_that_never_grants_is_a_denial_not_daemon_unavailable(tmp_path, monkeypatch, capsys):
    """Classification, isolated from the dispatch loop. A bounded (blocking=False)
    growth claim whose relay never grants inside the read grace -- the daemon
    accepted the claim but another job took the room the probe saw, so the claim now
    blocks -- must be reported as a DENIAL (containment preserved), NEVER
    WorkerAdmitUnavailable, which would _disable_daemon and run the REST of the suite
    unconfined on a daemon that was never shown to be unreachable."""
    relay_pidfile = tmp_path / "relay-pid"
    admit = _write_stub(tmp_path / "worker-admit-silent", f"""
import os, time
with open({str(relay_pidfile)!r}, "w") as handle:
    handle.write(str(os.getpid()))
time.sleep(600)
""")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    monkeypatch.setenv("AIRA_AITEST_ADMIT_READ_GRACE", "1")
    supervisor = Supervisor()
    supervisor.outer_scope = "/outer"

    started = time.monotonic()
    try:
        supervisor.acquire_worker(1 << 20, blocking=False)
        assert False, "expected WorkerAdmitDenied"
    except WorkerAdmitUnavailable as exc:
        assert False, "a claim that never granted must not be reported as an absent daemon: %s" % exc
    except WorkerAdmitDenied as exc:
        assert "growth-claim-lost-race" in str(exc)
    elapsed = time.monotonic() - started
    assert elapsed < 60, "the read was not actually bounded (%.1fs)" % elapsed
    assert supervisor.daemon_available is True
    assert "did not grant within the read grace" in capsys.readouterr().err
    # The wedged relay must be KILLED, not abandoned: it is the process holding
    # this job's daemon-side worker grant open, and the daemon releases that
    # grant on peer disconnect. Abandoning it leaks a ledger entry for the rest
    # of the run, on top of leaving a live process behind per timed-out attempt.
    relay_pid = int(relay_pidfile.read_text())
    for _ in range(100):
        try:
            os.kill(relay_pid, 0)
        except OSError:
            break
        time.sleep(0.05)
    else:
        os.kill(relay_pid, 9)
        assert False, "the unresponsive relay was left alive, still holding its grant"


def test_retire_worker_does_not_block_forever_on_a_wedged_child(monkeypatch):
    """_retire_worker sits directly on the dispatch loop -- retirement, recycle
    and the end-of-run __stop__ broadcast all reach it. Its waitpid was
    unbounded, so a child that reported its last result and then wedged on the
    way out (a coverage save, a wedged atexit, an uninterruptible page-fault
    wait under memory pressure) froze the whole supervisor exactly as a wedged
    relay did. The child's results are already recorded by then, so escalating
    to SIGKILL cannot lose data."""
    monkeypatch.setenv("AIRA_AITEST_REAP_TIMEOUT", "1")
    read_fd, write_fd = os.pipe()
    pid = os.fork()
    if pid == 0:
        try:
            # Ignore SIGTERM so only an actual SIGKILL can end this: the test
            # must prove escalation, not merely that something was signalled.
            signal.signal(signal.SIGTERM, signal.SIG_IGN)
            time.sleep(600)
        finally:
            os._exit(0)

    class DispatchWrite:
        def close(self):
            pass

    supervisor = Supervisor()
    state = {
        "dispatch_write": DispatchWrite(),
        "result_fd": read_fd,
        "admit_process": None,
        "grant": None,
        "in_flight": None,
    }
    supervisor.workers[pid] = state
    started = time.monotonic()
    supervisor._retire_worker(pid, state)
    elapsed = time.monotonic() - started

    os.close(write_fd)
    assert elapsed < 30, "_retire_worker blocked %.1fs on a wedged child" % elapsed
    assert pid not in supervisor.workers
    try:
        os.kill(pid, 0)
        os.kill(pid, 9)
        assert False, "a wedged child must be SIGKILLed, not waited on forever"
    except OSError:
        pass


def test_transport_outcomes_arrive_classified_and_never_strip_containment(tmp_path, monkeypatch):
    """A socket-deadline overrun, or a connection cut before the reply, proves
    only that the reply was late or lost -- the daemon was dialled and the
    request WAS sent. Treating either as "no daemon at all" permanently
    stripped RAM containment for the rest of the run.

    THE DISCRIMINATION ITSELF NOW LIVES IN GO. Before AIRA-42 this test had a
    sibling ("the conjunction guard") that fed eleven different wrapped error
    SENTENCES through the relay's stderr and asserted this side sorted them
    into retriable transport failures and terminal protocol skew by substring.
    That sorting is now classifyWorkerAdmitReadFailure's, keyed on the error
    TYPE, and is covered exhaustively by
    TestClassifyWorkerAdmitReadFailureSortsByType
    (internal/runner/worker_admit_client_linux_test.go). What remains this
    side's job -- and what this test covers -- is that each resulting class
    arrives intact and produces the right disposition."""
    for state, klass, reason, expected in (
        ("timeout", "contended", "response-timeout", WorkerAdmitDenied),
        ("unevaluated", "contended", "response-interrupted", WorkerAdmitDenied),
        ("unevaluated", "contract-violation", "malformed-response", WorkerAdmitContractViolation),
        ("unavailable", "admission-unusable", "dial-failed", WorkerAdmitUnavailable),
    ):
        _outcome_stub(tmp_path, monkeypatch, "worker-admit-transport-" + reason,
                      _outcome_line(state, klass, reason), exit_code=4)
        supervisor = Supervisor()
        supervisor.outer_scope = "/outer"
        try:
            supervisor.acquire_worker(1 << 20)
            assert False, "expected %s for %s" % (expected.__name__, reason)
        except expected:
            pass
        assert supervisor.daemon_available is True, "acquire_worker never disables the daemon itself"


def test_fork_resource_failure_is_a_denial_not_daemon_unavailable(monkeypatch):
    """EAGAIN/ENOMEM launching the relay is a transient LOCAL fork failure that
    peaks under exactly the contention this path exists for. It says nothing
    about the daemon, so it must not permanently strip containment. A permanent
    local fact (ENOENT on the binary) still must."""
    supervisor = Supervisor()
    supervisor.outer_scope = "/outer"
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", "/bin/true")

    def refuse(*args, **kwargs):
        raise OSError(errno.EAGAIN, "Resource temporarily unavailable")

    monkeypatch.setattr(supervisor_module.subprocess, "Popen", refuse)
    try:
        supervisor.acquire_worker(1 << 20)
        assert False, "expected WorkerAdmitDenied"
    except WorkerAdmitUnavailable as exc:
        assert False, "a transient fork failure must not be an absent daemon: %s" % exc
    except WorkerAdmitDenied:
        pass
    assert supervisor.daemon_available is True

    def permanent(*args, **kwargs):
        raise OSError(errno.ENOENT, "No such file or directory")

    monkeypatch.setattr(supervisor_module.subprocess, "Popen", permanent)
    try:
        supervisor.acquire_worker(1 << 20)
        assert False, "expected WorkerAdmitUnavailable"
    except WorkerAdmitUnavailable:
        pass


def test_placement_ack_timeout_kills_the_child_and_reports_a_denial(monkeypatch):
    """A forked child that is ALIVE but wedged before writing __placed__ is not
    covered by the EOF path (which only catches a child that DIED). Left
    untimed, it held the dispatch loop open indefinitely.

    A timeout is not evidence the local cgroup mechanism is broken, so it must
    NOT raise WorkerPlacementFailed -- that is what makes _replace_worker strip
    containment for the rest of the run."""
    class Stream:
        def close(self):
            pass

    class AdmitProcess:
        def __init__(self):
            self.stdin = Stream()
            self.stdout = Stream()
            self.stderr = Stream()

        def wait(self, timeout=None):
            return 0

    wedged = {}

    def child_that_never_acks(scope):
        pid = os.fork()
        if pid == 0:
            try:
                time.sleep(600)
            finally:
                os._exit(0)
        wedged["pid"] = pid
        return pid, False

    monkeypatch.setenv("AIRA_AITEST_PLACEMENT_ACK_TIMEOUT", "1")
    supervisor = Supervisor()
    supervisor.acquire_worker = lambda estimated_bytes, estimated_cpu, blocking: (
        {"scope": "/unused", "worker_id": "1", "memory_max": "1"}, AdmitProcess()
    )
    monkeypatch.setattr(supervisor_module, "fork_worker", child_that_never_acks)

    started = time.monotonic()
    try:
        supervisor.spawn_worker(1)
        assert False, "expected WorkerAdmitDenied"
    except WorkerPlacementFailed as exc:
        assert False, "an ack TIMEOUT must not assert a broken cgroup mechanism: %s" % exc
    except WorkerAdmitDenied as exc:
        assert "placement-ack-timeout" in str(exc)
    assert time.monotonic() - started < 60, "the placement-ack read was not bounded"
    assert supervisor.daemon_available is True
    # The wedged child must be gone, not orphaned holding a placed grant.
    try:
        os.kill(wedged["pid"], 0)
        alive = True
    except OSError:
        alive = False
    assert alive is False, "a wedged, un-acked child must be killed, not leaked"


def test_env_seconds_never_disables_a_bound(monkeypatch, capsys):
    """A malformed or non-positive override falls back to the pinned default.
    No operator typo may turn a bounded read back into an unbounded one."""
    monkeypatch.setenv("AIRA_AITEST_PROBE_SECONDS", "not-a-number")
    assert supervisor_module._env_seconds("AIRA_AITEST_PROBE_SECONDS", 7.0) == 7.0
    monkeypatch.setenv("AIRA_AITEST_PROBE_SECONDS", "0")
    assert supervisor_module._env_seconds("AIRA_AITEST_PROBE_SECONDS", 7.0) == 7.0
    monkeypatch.setenv("AIRA_AITEST_PROBE_SECONDS", "-1")
    assert supervisor_module._env_seconds("AIRA_AITEST_PROBE_SECONDS", 7.0) == 7.0
    monkeypatch.delenv("AIRA_AITEST_PROBE_SECONDS")
    assert supervisor_module._env_seconds("AIRA_AITEST_PROBE_SECONDS", 7.0) == 7.0
    assert "invalid value" in capsys.readouterr().err


def test_a_failed_worker_scope_removal_is_retried_not_charged_forever(tmp_path):
    """AIRA-39 made an unremoved worker scope a PERMANENT charge.

    The daemon's ledger is now SUM(memory.max) over the outer scope's real
    .aira-worker-* children, so a scope whose rmdir fails keeps consuming this
    run's budget for the rest of the run -- where the previous in-memory ledger
    released the grant when the relay closed. _retire_worker did a ONE-SHOT
    rmdir and only warned, so a single EBUSY (a reaped worker that left a
    short-lived descendant behind) permanently shrank the worker pool, and in
    the worst case left _wait_for_admission_or_disable retrying forever against
    capacity that was never coming back. Found by Sol build-review round 2.
    """
    scope = tmp_path / ".aira-worker-1"
    scope.mkdir()
    # Non-empty, so rmdir fails with ENOTEMPTY -- standing in for the EBUSY a
    # still-populated cgroup returns.
    (scope / "occupant").write_text("")

    supervisor = Supervisor()

    class DispatchWrite:
        def close(self):
            pass

    read_fd, write_fd = os.pipe()
    os.close(write_fd)
    state = {
        "dispatch_write": DispatchWrite(),
        "result_fd": read_fd,
        "admit_process": None,
        "grant": {"scope": str(scope)},
        "in_flight": None,
    }
    pid = os.fork()
    if pid == 0:
        os._exit(0)
    supervisor.workers[pid] = state
    supervisor._retire_worker(pid, state)

    assert str(scope) in supervisor._unremoved_scopes, (
        "a failed worker-scope removal must be remembered for retry: under the "
        "tree-derived ledger it is still charging this run's own budget"
    )
    assert scope.exists()

    # The obstruction clears (the stray descendant exits). The next sweep must
    # actually free that budget rather than leave it charged for the whole run.
    (scope / "occupant").unlink()
    supervisor._sweep_unremoved_scopes()
    assert not scope.exists(), "the retry never removed the now-empty scope"
    assert supervisor._unremoved_scopes == set()


def test_scope_removal_retry_gives_up_cleanly_on_a_vanished_scope(tmp_path):
    """A scope removed by something else (the daemon's orphan reaper, or the
    outer job's own teardown) must drop out of the retry set rather than
    accumulate in it for the life of the run."""
    scope = tmp_path / ".aira-worker-2"
    supervisor = Supervisor()
    supervisor._unremoved_scopes.add(str(scope))
    supervisor._sweep_unremoved_scopes()
    assert supervisor._unremoved_scopes == set()


# ---------------------------------------------------------------------------
# AIRA-40: worker liveness watched by pidfd, not inferred from pipe EOF.
# ---------------------------------------------------------------------------


def _exited_child_pidfd(supervisor):
    """A real, already-exited (zombie, unreaped) child and a pidfd for it.

    Unreaped on purpose: the pid stays valid, so it cannot be reused under the
    test, and the pidfd is immediately select()-ready -- which is precisely the
    state run()'s loop sees for a worker that has just died."""
    pid = os.fork()
    if pid == 0:
        os._exit(0)
    pidfd = supervisor._open_pidfd(pid)
    assert pidfd is not None, "this host must support pidfds for these tests to mean anything"
    # Wait for the exit to actually register, so the test is not racing it.
    ready, _, _ = select.select([pidfd], [], [], 10.0)
    assert ready, "pidfd never became ready for an exited child"
    return pid, pidfd


def test_pidfd_exit_is_handled_as_a_crash_when_the_pipe_never_reaches_eof():
    """AIRA-40, at unit level and with no timing in it. A test that forks
    without closing inherited fds leaves a grandchild holding a DUPLICATE of
    the worker's result-pipe write end; if that grandchild outlives the worker,
    the kernel never delivers EOF on the supervisor's read end. Here the test
    process itself plays the grandchild by keeping result_write open.

    Before this fix the supervisor had no other liveness signal at all, so the
    in-flight nodeid was never cleared, _handle_worker_exit never fired, and
    run()'s stop condition was never satisfiable -- the run hung, alive and
    silent. The pidfd is the independent signal that closes it."""
    result_read, result_write = os.pipe()
    os.set_blocking(result_read, False)
    dispatch_read, dispatch_write = os.pipe()
    nodeid = "pkg/test_mod.py::test_forked_a_survivor"

    supervisor = Supervisor()
    supervisor.attempts[nodeid] = 1  # first attempt, so requeue-once applies
    pid, pidfd = _exited_child_pidfd(supervisor)
    state = {
        "result_fd": result_read, "read_buffer": b"", "result_eof": False,
        "in_flight": nodeid, "pidfd": pidfd,
        "dispatch_write": os.fdopen(dispatch_write, "w"),
        "admit_process": None, "grant": None,
    }
    supervisor.workers[pid] = state

    # Exactly what run()'s select() reports in this situation, verified
    # directly against the kernel: the pidfd is ready and the pipe is NOT.
    ready, _, _ = select.select([result_read, pidfd], [], [], 0)
    assert ready == [pidfd], "the held-open pipe must not be readable -- that is the whole bug"

    supervisor._service_ready_workers(
        ready, {result_read: (pid, state)}, {pidfd: (pid, state)}
    )

    assert pid not in supervisor.workers, "a dead worker must be retired, not left holding a nodeid"
    assert supervisor.queue == [nodeid], "the in-flight nodeid must be requeued exactly as on the EOF path"
    assert supervisor.results == {}
    os.close(result_write)
    os.close(dispatch_read)


@pytest.mark.parametrize("result_fd_in_ready", [True, False])
def test_a_final_result_is_recorded_before_the_pidfd_exit_is_acted_on(result_fd_in_ready):
    """A worker that flushes its last result and dies immediately after leaves
    a real, already-established outcome that must be recorded, not discarded in
    favour of a crash verdict. Concluding death before draining would leave
    in_flight set, requeue the nodeid, and record no result -- which is what
    the assertions below discriminate against.

    Both parametrizations matter, and the second is the sharper one.
    `result_fd_in_ready=True` is the worker whose pipe select() did report:
    the first pass drains it. `False` is the commoner race and the one only
    the exit branch's own drain can cover -- select()'s answer is a SNAPSHOT,
    so the worker's last bytes can land after it returned, leaving that fd out
    of `ready` altogether. Draining only what select() named would lose the
    result there."""
    result_read, result_write = os.pipe()
    nodeid = "pkg/test_mod.py::test_last_one"
    os.write(result_write, (nodeid + " passed\n").encode("utf-8"))
    # Deliberately NOT closed: the grandchild still holds it, so there is no
    # EOF -- only the pidfd says the worker is gone.
    os.set_blocking(result_read, False)
    dispatch_read, dispatch_write = os.pipe()

    supervisor = Supervisor()
    supervisor.attempts[nodeid] = 1
    pid, pidfd = _exited_child_pidfd(supervisor)
    state = {
        "result_fd": result_read, "read_buffer": b"", "result_eof": False,
        "in_flight": nodeid, "pidfd": pidfd,
        "dispatch_write": os.fdopen(dispatch_write, "w"),
        "admit_process": None, "grant": None,
    }
    supervisor.workers[pid] = state

    ready = [result_read, pidfd] if result_fd_in_ready else [pidfd]
    supervisor._service_ready_workers(
        ready, {result_read: (pid, state)}, {pidfd: (pid, state)}
    )

    assert supervisor.results == {nodeid: "passed"}, "the flushed result must not be lost to the crash path"
    assert supervisor.queue == [], "a nodeid that DID report must not also be requeued"
    assert pid not in supervisor.workers, "the dead worker must still be retired"
    os.close(result_write)
    os.close(dispatch_read)


def test_a_pidfd_exit_is_not_handled_twice_when_the_drain_already_retired_it():
    """The exit branch's own drain can itself retire the worker (it finds EOF
    and takes the crash path), and _handle_worker_exit then replaces it -- so
    what follows must re-check by state-dict IDENTITY, not by "is this pid
    still known". If the replacement lands on the same pid, a pid check reads
    as "still here" and crash-handles the worker a SECOND time: it retires the
    brand-new replacement and burns the nodeid's one retry, turning a
    recoverable crash into `unevaluated`.

    The result fd is deliberately absent from `ready`: select()'s answer is a
    snapshot, and these bytes are modelled as landing after it returned, which
    is what routes the retirement through the exit branch's drain rather than
    the first pass."""
    supervisor = Supervisor()
    nodeid = "pkg/test_mod.py::test_x"
    supervisor.attempts[nodeid] = 1
    result_read, result_write = os.pipe()
    os.close(result_write)  # EOF: draining this retires the worker
    os.set_blocking(result_read, False)
    dispatch_read, dispatch_write = os.pipe()
    pid, pidfd = _exited_child_pidfd(supervisor)
    state = {
        "result_fd": result_read, "read_buffer": b"", "result_eof": False,
        "in_flight": nodeid, "pidfd": pidfd,
        "dispatch_write": os.fdopen(dispatch_write, "w"),
        "admit_process": None, "grant": None,
    }
    supervisor.workers[pid] = state

    replacement_read, replacement_write = os.pipe()
    os.set_blocking(replacement_read, False)
    replacement_dispatch_read, replacement_dispatch_write = os.pipe()
    replacement = {
        "result_fd": replacement_read, "read_buffer": b"", "result_eof": False,
        "in_flight": None, "pidfd": None,
        "dispatch_write": os.fdopen(replacement_dispatch_write, "w"),
        "admit_process": None, "grant": None,
    }

    def replacement_lands_on_the_same_pid():
        supervisor.workers[pid] = replacement

    supervisor._replace_worker = replacement_lands_on_the_same_pid

    supervisor._service_ready_workers(
        [pidfd], {result_read: (pid, state)}, {pidfd: (pid, state)}
    )

    assert supervisor.workers.get(pid) is replacement, "the replacement must not be retired"
    assert supervisor.queue == [nodeid], "the nodeid gets its ONE retry, not zero"
    assert supervisor.results == {}, "one crash must not spend the retry budget and land on unevaluated"
    for fd in (replacement_write, replacement_dispatch_read, dispatch_read):
        with contextlib.suppress(OSError):
            os.close(fd)


def test_a_stale_map_entry_never_touches_a_replacement_worker_on_the_same_pid():
    """run() takes its fd->owner maps before servicing anything, and servicing
    one entry can retire a worker and fork a replacement -- which can land on
    the same pid, and will very ordinarily land on the same fd NUMBER. So the
    re-check has to be state-dict IDENTITY, not "is this pid still known": an
    equality check would service, and here crash-handle, a brand-new healthy
    worker on the strength of a dead one's map entry."""
    supervisor = Supervisor()
    pid, pidfd = _exited_child_pidfd(supervisor)
    # The replacement's fds are allocated FIRST, so the numbers the retirement
    # below frees cannot be handed straight back out and silently make a
    # use-after-close look like a valid read.
    live_read, live_write = os.pipe()
    os.set_blocking(live_read, False)
    live_dispatch_read, live_dispatch_write = os.pipe()
    live_state = {
        "result_fd": live_read, "read_buffer": b"", "result_eof": False,
        "in_flight": "pkg/test_mod.py::test_live", "pidfd": None,
        "dispatch_write": os.fdopen(live_dispatch_write, "w"),
        "admit_process": None, "grant": None,
    }
    stale_read, stale_write = os.pipe()
    os.set_blocking(stale_read, False)
    stale_dispatch_read, stale_dispatch_write = os.pipe()
    stale_state = {
        "result_fd": stale_read, "read_buffer": b"", "result_eof": False,
        "in_flight": "pkg/test_mod.py::test_dead", "pidfd": pidfd,
        "dispatch_write": os.fdopen(stale_dispatch_write, "w"),
        "admit_process": None, "grant": None,
    }
    supervisor.workers[pid] = stale_state
    # Exactly what an earlier entry in this same wakeup would have done: the
    # worker was retired (its result fd and pidfd are now CLOSED) and a
    # replacement forked onto the same pid. Only run()'s captured map still
    # names the dead one.
    supervisor._retire_worker(pid, stale_state)
    supervisor.workers[pid] = live_state

    supervisor._service_ready_workers([pidfd], {}, {pidfd: (pid, stale_state)})

    assert supervisor.workers.get(pid) is live_state, "the replacement must not be retired"
    assert live_state["in_flight"] == "pkg/test_mod.py::test_live", "its nodeid must be untouched"
    assert supervisor.queue == [], "nothing belonging to the replacement may be requeued"
    for fd in (live_write, live_dispatch_read, stale_write, stale_dispatch_read):
        with contextlib.suppress(OSError):
            os.close(fd)


def test_retire_worker_closes_the_pidfd():
    """A pidfd is LEVEL-triggered and stays readable for as long as it is open,
    even after the child has been reaped -- so one left open for a retired
    worker would make every subsequent select() in run() return instantly and
    spin the dispatch loop at 100% CPU. Retirement is the single point where a
    worker leaves self.workers, so it is the single point that must drop it."""
    result_read, result_write = os.pipe()
    dispatch_read, dispatch_write = os.pipe()
    supervisor = Supervisor()
    pid, pidfd = _exited_child_pidfd(supervisor)
    state = {
        "result_fd": result_read, "read_buffer": b"", "result_eof": False,
        "in_flight": None, "pidfd": pidfd,
        "dispatch_write": os.fdopen(dispatch_write, "w"),
        "admit_process": None, "grant": None,
    }
    supervisor.workers[pid] = state

    supervisor._retire_worker(pid, state)

    with pytest.raises(OSError) as caught:
        os.fstat(pidfd)
    assert caught.value.errno == errno.EBADF
    assert state["pidfd"] is None, "the state must not keep naming a closed fd"
    os.close(result_write)
    os.close(dispatch_read)


def test_the_pidfd_degradation_warns_once_per_distinct_reason_not_once_per_process(capsys):
    """The two ways a pidfd can be unavailable have different SCOPE: a missing
    os.pidfd_open affects every worker for the whole run, a per-call OSError
    affects only that one. A single one-shot flag (the first version of this)
    let one transient ESRCH on the first worker permanently suppress a later
    report of the permanent condition -- a silence about a real loss of
    capability, which is the thing this warning exists to prevent.

    The repeat within one reason still collapses to a single line: the worker
    number is stripped from the key, so a per-call failure recurring across a
    whole pool cannot turn the log into spam."""
    supervisor = Supervisor()

    supervisor._warn_no_pidfd("os.pidfd_open failed for worker 101: [Errno 3] no such process")
    supervisor._warn_no_pidfd("os.pidfd_open failed for worker 102: [Errno 3] no such process")
    supervisor._warn_no_pidfd("this Python has no os.pidfd_open (needs 3.9+ on Linux 5.3+)")

    stderr = capsys.readouterr().err
    assert stderr.count("crash detection falls back to result-pipe EOF alone") == 2, (
        "two DISTINCT reasons must both be reported, and the repeated one only once"
    )
    assert "for worker 101" in stderr
    assert "for worker 102" not in stderr, "the same reason must not repeat per worker"
    assert "this Python has no os.pidfd_open" in stderr


def test_a_forked_child_closes_every_other_workers_inherited_pidfd():
    """fork() copies the whole fd table and there is no exec() here for CLOEXEC
    to ever fire, so a newly forked worker inherits a duplicate of every
    already-running worker's pidfd. Unlike an inherited PIPE write end that
    one cannot wedge the parent's detection -- pidfd readiness follows the
    tracked process's exit, not the fd's reference count -- but it is dead
    weight the child accumulates once per already-running worker, so the same
    fd-table hygiene the rest of this method enforces applies.

    Exercised by calling the child-side helper directly rather than through a
    fork, which is what makes the assertion possible at all: after a real fork
    the closes happen in a process this test cannot inspect."""
    supervisor = Supervisor()
    pid, pidfd = _exited_child_pidfd(supervisor)
    result_read, result_write = os.pipe()
    dispatch_read, dispatch_write = os.pipe()
    supervisor.workers[pid] = {
        "result_fd": result_read, "read_buffer": b"", "result_eof": False,
        "in_flight": None, "pidfd": pidfd,
        "dispatch_write": os.fdopen(dispatch_write, "w"),
        "admit_process": None, "grant": None,
    }

    supervisor._child_close_other_workers_fds()

    with pytest.raises(OSError) as caught:
        os.fstat(pidfd)
    assert caught.value.errno == errno.EBADF, "the inherited pidfd must be closed, not carried"
    os.waitpid(pid, 0)
    for fd in (result_write, dispatch_read):
        with contextlib.suppress(OSError):
            os.close(fd)


@pytest.mark.parametrize("break_it", ["missing", "raises"])
def test_a_host_without_pidfds_degrades_to_eof_detection_and_says_so_once(
    tmp_path, monkeypatch, capsys, pytester, break_it
):
    """os.pidfd_open needs Python 3.9+ on Linux 5.3+ and can also fail
    per-call. Neither may raise out of a spawn, and neither may be silent: the
    run keeps working on EOF detection alone (exactly today's behaviour), and
    says once that the independent liveness check is unavailable -- AIRA's own
    "never report a capability you do not have" rule."""
    if break_it == "missing":
        monkeypatch.delattr(os, "pidfd_open", raising=False)
    else:
        def refuse(pid):
            raise OSError(errno.ESRCH, "no such process")
        monkeypatch.setattr(os, "pidfd_open", refuse, raising=False)
    monkeypatch.delenv("AIRA_AITEST_OUTER_SCOPE", raising=False)
    monkeypatch.setenv("AIRA_AITEST_MAX_WORKERS_FALLBACK", "2")

    items = pytester.getitems("""
        def test_one():
            assert True

        def test_two():
            assert True
    """)
    supervisor = Supervisor()
    supervisor.collect(items)
    # Recorded as each worker is spawned. Asserting on supervisor.workers after
    # the run instead would be VACUOUS (build-review): run()'s loop is
    # `while self.workers:`, so it can only ever return with that dict empty,
    # and `all(...)` over nothing is true no matter what the code does.
    opened = []
    original_open_pidfd = supervisor._open_pidfd

    def recording_open_pidfd(pid):
        fd = original_open_pidfd(pid)
        opened.append(fd)
        return fd

    supervisor._open_pidfd = recording_open_pidfd

    results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=2)

    assert len(results) == 2
    assert all(outcome == "passed" for outcome in results.values())
    assert opened, "the spawn path must still ask for a pidfd, so the fallback is reached"
    assert all(fd is None for fd in opened), "a broken os.pidfd_open must yield None, never a raise"
    stderr = capsys.readouterr().err
    assert stderr.count("crash detection falls back to result-pipe EOF alone") == 1, (
        "the degradation must be stated exactly once, not per worker and not never"
    )


def test_worker_killed_behind_a_forked_grandchild_is_detected_and_the_run_finishes(
    tmp_path, monkeypatch, pytester
):
    """The end-to-end shape of AIRA-40, with a REAL worker, a REAL grandchild
    holding the inherited result-pipe write end, and a REAL SIGKILL.

    The SIGALRM failsafe is not a timing assertion -- the fixed path completes
    in well under a second -- it exists so that a future regression FAILS this
    test instead of hanging the whole suite until the grandchild exits. Its
    message hedges accordingly: on a heavily loaded box the alarm could in
    principle beat a supervisor that is merely slow.

    The grandchild is reaped in the `finally` (build-review): it is a fork of
    the PYTEST process, so it holds duplicates of pytest's own stdout and
    stderr, and leaving it sleeping means anything piping this suite's output
    sees no EOF until it exits -- and under `aira confine` it keeps the cgroup
    scope populated. It writes its pid where the test can find it, and sleeps
    only a little longer than the alarm rather than far longer."""
    outer = tmp_path / "outer"
    outer.mkdir()
    admit = _write_stub(tmp_path / "worker-admit", f"""
import os, sys
scope = os.path.join({str(outer)!r}, "worker-scope-%d" % os.getpid())
os.makedirs(scope, exist_ok=True)
print("aira-worker-admit state=granted class=granted containment=enforced scope=%s worker_id=1 memory_max=104857600" % scope)
sys.stdout.flush()
sys.stdin.buffer.read()
""")
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", str(outer))
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "cgroup-sub-scope")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")

    attempts = tmp_path / "attempts"
    grandchild_pid_path = tmp_path / "grandchild-pid"
    items = pytester.getitems(f"""
        import os, signal, time

        def test_forks_a_survivor_then_dies():
            attempts_path = {str(attempts)!r}
            try:
                seen = len(open(attempts_path).read())
            except FileNotFoundError:
                seen = 0
            open(attempts_path, "a").write("x")
            if seen == 0:
                grandchild = os.fork()
                if grandchild == 0:
                    # The grandchild. It inherits a duplicate of this worker's
                    # result-pipe write end and outlives the worker, so the
                    # supervisor's read end never reaches EOF.
                    time.sleep(15)
                    os._exit(0)
                # Written BEFORE the SIGKILL so the test can always reap it.
                open({str(grandchild_pid_path)!r}, "w").write(str(grandchild))
                os.kill(os.getpid(), signal.SIGKILL)
    """)
    supervisor = Supervisor()
    supervisor.collect(items)

    def _too_slow(signum, frame):
        raise AssertionError(
            "the supervisor did not notice the killed worker within the failsafe "
            "-- it is waiting on a pipe EOF the surviving grandchild is holding off "
            "(or, far less likely, this box is loaded enough to beat the alarm)"
        )

    previous = signal.signal(signal.SIGALRM, _too_slow)
    signal.alarm(10)
    try:
        results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=1)
    finally:
        signal.alarm(0)
        signal.signal(signal.SIGALRM, previous)
        for stuck_pid in list(supervisor.workers):
            with contextlib.suppress(OSError):
                os.kill(stuck_pid, signal.SIGKILL)
        # The grandchild is a fork of THIS pytest process and holds duplicates
        # of its stdout/stderr; leaving it asleep would withhold EOF from
        # anything consuming this suite's output.
        try:
            grandchild = int(grandchild_pid_path.read_text())
        except (FileNotFoundError, ValueError):
            grandchild = None
        if grandchild is not None:
            with contextlib.suppress(OSError):
                os.kill(grandchild, signal.SIGKILL)
            # It is a grandchild, not a child of this process, so it is
            # reparented to init and reaped there -- nothing to waitpid here.

    assert results == {items[0].nodeid: "passed"}, (
        "the crash must be detected, requeued once, and the retry must run"
    )
    assert attempts.read_text().count("x") == 2, "exactly one crash and one retry"


def _death_state(scope=None, memory_max="33554432"):
    grant = None
    if scope is not None:
        grant = {"scope": str(scope), "worker_id": "1", "memory_max": memory_max}
    return {"in_flight": "t.py::test_one", "grant": grant}


def test_worker_death_names_the_memory_cap_and_the_knob_when_the_scope_was_oom_killed(tmp_path):
    """AIRA-35: an OOM-killed worker must say WHICH limit killed it and WHICH
    knob raises it.

    This is required by the change, not decorative. Until AIRA-35 nothing
    capped a worker's swap, so a worker over its memory.max was reclaimed into
    swap and its test PASSED; with memory.swap.max=0 that same worker is now
    group-killed, requeued once, and reported unevaluated. Turning a silent
    pass into an unevaluated is correct -- it is the containment this product
    claims -- but only if the report says what to change. Since S2b the cap is
    per-test (overhead + @aira_mem), so the remedy depends on annotation: an
    unannotated test's cap is the AIRA_AITEST_WORKER_OVERHEAD_BYTES overhead, and
    the message must name the knob that actually helps -- never the dead
    AIRA_AITEST_ESTIMATED_BYTES."""
    scope = tmp_path / "oom-killed-scope"
    scope.mkdir()
    (scope / "memory.events").write_text(
        "low 0\nhigh 0\nmax 35\noom 1\noom_kill 2\noom_group_kill 1\n"
    )
    supervisor = Supervisor()
    reason = supervisor._describe_worker_death(4321, _death_state(scope))
    assert "memory.max=33554432" in reason
    assert "AIRA_AITEST_WORKER_OVERHEAD_BYTES" in reason
    assert "AIRA_AITEST_ESTIMATED_BYTES" not in reason
    assert "4321" in reason


def test_worker_death_falls_back_to_the_generic_reason_rather_than_guessing(tmp_path):
    """AIRA-35: every uncertainty produces the vague TRUE sentence, never a
    fabricated OOM claim.

    memory.events counters are per-scope and propagate only upward, so
    oom_group_kill > 0 really does mean this scope's own oom.group fired. But
    the evidence is not always there: a containment-stripped fallback worker
    has no grant at all, a scope can already be gone, and a kernel may not
    report oom_group_kill. Naming a cap that did not kill this worker would
    send an operator to raise a limit that was never the problem."""
    supervisor = Supervisor()

    no_kill = tmp_path / "alive-scope"
    no_kill.mkdir()
    (no_kill / "memory.events").write_text("low 0\nhigh 0\nmax 0\noom 0\noom_kill 0\noom_group_kill 0\n")

    no_counter = tmp_path / "old-kernel-scope"
    no_counter.mkdir()
    (no_counter / "memory.events").write_text("low 0\nhigh 0\nmax 0\noom 0\noom_kill 0\n")

    bad_counter = tmp_path / "garbage-scope"
    bad_counter.mkdir()
    (bad_counter / "memory.events").write_text("oom_group_kill notanumber\n")

    for name, state in [
        ("no grant (fallback worker)", _death_state(None)),
        ("grant without a scope", {"in_flight": "t.py::test_one", "grant": {"worker_id": "1"}}),
        ("scope already removed", _death_state(tmp_path / "does-not-exist")),
        ("scope was not oom-killed", _death_state(no_kill)),
        ("kernel reports no oom_group_kill counter", _death_state(no_counter)),
        ("unparseable counter", _death_state(bad_counter)),
    ]:
        reason = supervisor._describe_worker_death(4321, state)
        assert reason == (
            "worker 4321 stopped reporting while running it, and the one retry did too"
        ), "%s must not produce a fabricated OOM diagnosis, got %r" % (name, reason)


# The advisory containment grade as it appears ON THE WIRE: query-escaped, since
# WorkerAdmitOutcomeLine escapes every value. Written once here so a stub cannot
# quietly hand the parser a differently-escaped spelling that happens to work.
_ADVISORY_TOKEN = urllib.parse.quote_plus("advisory(ci-shim,no-cgroup,no-kill-backstop)")


def test_ci_shim_ledger_only_admission_governs_the_whole_suite_without_a_cgroup(
    tmp_path, monkeypatch, pytester, capsys
):
    """AIRA-123, the headline behaviour end to end.

    In ci-shim mode the launcher publishes the ci-shim outer-scope sentinel with
    admission=ledger-only and no cgroup scope, and every worker is admitted
    by a real daemon-side ledger
    grant that carries containment=advisory and no cgroup coordinates. The run
    must therefore stay DAEMON-BACKED -- daemon_available True, every worker
    admitted -- while skipping every cgroup-dependent step.

    THE COUNTEREXAMPLE THIS PINS is AIRA-121's shipped behaviour, which this
    ticket supersedes: a bootstrap that fails and a worker-admit that answers
    admission-unusable both call _disable_daemon and drop the whole suite to the
    UNGOVERNED bare-fork pool. That implementation passes "all three tests
    passed" and fails `daemon_available is True` and the admitted-worker count.

    The relay counts its own invocations into a file, so "workers were really
    admitted" is proved by the admission path having RUN, not inferred from the
    suite merely finishing -- a fallback pool finishes too.
    """
    admits = tmp_path / "admit-count"
    admit = _write_stub(tmp_path / "worker-admit-ledger", """
import os, sys
assert "--outer-scope" in sys.argv, sys.argv
scope = sys.argv[sys.argv.index("--outer-scope") + 1]
assert scope == "ci-shim", "the relay must be asked about the ci-shim sentinel, got " + repr(scope)
# S2a §16d: parent_scope_id is a REQUIRED explicit field, and in shim mode (no
# AIRA_CONFINE_SCOPE_ID, no cgroup) the supervisor forwards the ci-shim sentinel
# verbatim -- the daemon refuses an empty one, so a missing/empty value would red.
assert "--parent-scope-id" in sys.argv, sys.argv
parent = sys.argv[sys.argv.index("--parent-scope-id") + 1]
assert parent == "ci-shim", "shim mode forwards the ci-shim sentinel as parent_scope_id, got " + repr(parent)
with open({counter!r}, "a") as handle:
    handle.write("1\\n")
print("aira-worker-admit state=granted class=granted containment=" + {advisory!r} +
      " worker_id=" + str(os.getpid()) + " reserved=104857600 cpu_slots=unevaluated")
sys.stdout.flush()
sys.stdin.read()
""".format(counter=str(admits), advisory=_ADVISORY_TOKEN))
    # Exercise the REAL pure-shim path: a --ci=shim deploy has no confine slice and
    # no AIRA_CONFINE_SCOPE_ID, so _parent_scope_id() returns the ci-shim sentinel.
    # Without this the ambient AIRA_CONFINE_SCOPE_ID (set when this suite itself runs
    # under `aira confine`) would leak in and the stub's parent-scope-id assert would
    # see it instead of the sentinel.
    monkeypatch.delenv("AIRA_CONFINE_SCOPE_ID", raising=False)
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", "ci-shim")
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "ledger-only")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    monkeypatch.setenv("AIRA_AITEST_MAX_WORKERS_FALLBACK", "2")

    items = pytester.getitems("""
        def test_one():
            assert True

        def test_two():
            assert True

        def test_three():
            assert True
    """)
    supervisor = Supervisor()
    supervisor.bootstrap()
    assert supervisor.admission_mode == "ledger-only"
    # S2a/T8: ci-shim publishes the sentinel as the outer scope; there is no cgroup
    # and no supervisor sub-scope at all (that machinery is gone). The sentinel is
    # what the supervisor-peak measurement read skips, staying honestly unevaluated.
    assert supervisor.outer_scope == "ci-shim"
    supervisor.collect(items)

    deadline = time.monotonic() + 60.0
    results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=2)
    assert time.monotonic() < deadline, "the ledger-only run did not finish inside its budget"

    assert len(results) == 3
    assert all(outcome == "passed" for outcome in results.values()), results
    assert supervisor.daemon_available is True, (
        "ledger-only admission FUNCTIONS: disabling the daemon here throws away the "
        "whole point of AIRA-123 and runs the suite ungoverned"
    )
    assert admits.exists() and admits.read_text().count("1") >= 1, (
        "no worker was ever admitted through the relay: the suite ran on the "
        "fallback pool, which is exactly the outcome this ticket replaces"
    )
    stderr = capsys.readouterr().err
    assert "LEDGER-ONLY" in stderr and "no kill backstop" in stderr, (
        "the run must be told ONCE that its governance is admission-only: %r" % stderr
    )
    assert "falling back to n_workers" not in stderr, (
        "the unconfined-fallback warning must not fire: %r" % stderr
    )


def test_ci_shim_grant_carries_no_scope_and_skips_every_cgroup_step(tmp_path, monkeypatch):
    """The advisory grant parses into an explicit `scope: None`, which is what
    makes spawn_worker skip place_self, the placement ack and the memory
    watermark while still holding the admit lease."""
    _outcome_stub(
        tmp_path, monkeypatch, "worker-admit-advisory",
        "aira-worker-admit state=granted class=granted "
        "containment=advisory%28ci-shim%2Cno-cgroup%2Cno-kill-backstop%29 "
        "worker_id=7 reserved=104857600",
        hold_stdin=True, exit_code=0,
    )
    supervisor = Supervisor()
    supervisor.outer_scope = "ci-shim"
    supervisor.admission_mode = "ledger-only"
    grant, process = supervisor.acquire_worker(400)
    try:
        assert grant["scope"] is None, (
            "a ledger-only grant must present an explicit absence of scope, not a "
            "missing key and never a path: %r" % grant
        )
        assert grant["containment"] == "advisory(ci-shim,no-cgroup,no-kill-backstop)"
        assert grant["reserved"] == "104857600"
    finally:
        process.stdin.close()
        process.wait(timeout=5)


def test_a_grant_whose_grade_disagrees_with_the_bootstrapped_backend_is_refused(tmp_path, monkeypatch):
    """BOTH directions, and the second is the safety-critical one.

    A run that bootstrapped into the enforced cgroup backend receiving an
    ADVISORY grant is containment being silently downgraded mid-suite -- the one
    outcome AIRA-123's honesty requirement must make impossible. It is refused as
    a WorkerAdmitContractViolation: terminal and loud, never a silent fallback.
    """
    _outcome_stub(
        tmp_path, monkeypatch, "worker-admit-advisory-to-enforced-run",
        "aira-worker-admit state=granted class=granted "
        "containment=advisory%28ci-shim%2Cno-cgroup%2Cno-kill-backstop%29 "
        "worker_id=7 reserved=104857600",
        exit_code=0,
    )
    supervisor = Supervisor()
    supervisor.outer_scope = "/outer"
    assert supervisor.admission_mode == "cgroup-sub-scope", (
        "a supervisor that has not bootstrapped must expect the ENFORCED backend: "
        "the opposite default would accept an advisory grant into a run that never "
        "learned it was advisory"
    )
    with pytest.raises(WorkerAdmitContractViolation):
        supervisor.acquire_worker(400)

    _outcome_stub(
        tmp_path, monkeypatch, "worker-admit-enforced-to-ledger-run",
        "aira-worker-admit state=granted class=granted containment=enforced "
        "scope=%2Fouter%2F.aira-worker-1 worker_id=1 memory_max=400",
        exit_code=0,
    )
    ledger_run = Supervisor()
    ledger_run.outer_scope = "ci-shim"
    ledger_run.admission_mode = "ledger-only"
    with pytest.raises(WorkerAdmitContractViolation):
        ledger_run.acquire_worker(400)


def test_a_grant_with_no_containment_grade_is_refused(tmp_path, monkeypatch):
    """An ABSENT grade must never be read as enforced. This is the shape every
    pre-AIRA-123 daemon emits, and treating its silence as the strong claim is
    precisely the reading the token exists to prevent."""
    _outcome_stub(
        tmp_path, monkeypatch, "worker-admit-no-grade",
        "aira-worker-admit state=granted class=granted "
        "scope=%2Fouter%2F.aira-worker-1 worker_id=1 memory_max=400",
        exit_code=0,
    )
    supervisor = Supervisor()
    supervisor.outer_scope = "/outer"
    with pytest.raises(WorkerAdmitContractViolation):
        supervisor.acquire_worker(400)


def test_an_advisory_grant_naming_a_cgroup_scope_is_refused(tmp_path, monkeypatch):
    """The forbidden-key half. A ledger-only grant that also named a scope would
    be read as placed by every consumer that tests `scope` first -- which is all
    of them, since that is what the field was for."""
    _outcome_stub(
        tmp_path, monkeypatch, "worker-admit-advisory-with-scope",
        "aira-worker-admit state=granted class=granted "
        "containment=advisory%28ci-shim%2Cno-cgroup%2Cno-kill-backstop%29 "
        "scope=%2Fouter%2F.aira-worker-1 worker_id=7 reserved=104857600",
        exit_code=0,
    )
    supervisor = Supervisor()
    supervisor.outer_scope = "ci-shim"
    supervisor.admission_mode = "ledger-only"
    with pytest.raises(WorkerAdmitContractViolation):
        supervisor.acquire_worker(400)


def test_bootstrap_without_an_admission_grade_disables_the_daemon(tmp_path, monkeypatch, capsys):
    """The backend grade is required, never defaulted. A bootstrap that does not
    state one is out of lockstep with this supervisor, and guessing the enforced
    backend would surface as a mismatch far later, mid-suite."""
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", "/outer")
    monkeypatch.delenv("AIRA_AITEST_ADMISSION", raising=False)
    supervisor = Supervisor()
    supervisor.bootstrap()
    assert supervisor.daemon_available is False
    assert "out of lockstep" in capsys.readouterr().err


def test_ci_shim_worker_registers_with_no_placement_handshake(tmp_path, monkeypatch, pytester):
    """A ledger-only worker registers WITHOUT any placement handshake.

    Named for what it proves, and no more (build-review: it previously claimed a
    startup death it never exercised -- that case is the test directly below).
    There is no cgroup to join in ledger-only mode, so there is nothing for an
    ack to confirm; keeping the ack would give this path a failure surface whose
    only meaning is WorkerPlacementFailed, "the local cgroup mechanism is
    broken", which strips containment for the rest of the run.

    Non-porous: against the shipped pre-AIRA-123 behaviour this fails at
    spawn_worker, which calls place_self(None) and raises WorkerPlacementFailed
    before any assertion below is reached.
    """
    admit = _write_stub(tmp_path / "worker-admit-ledger-die", """
import os, sys
print("aira-worker-admit state=granted class=granted containment=" + {advisory!r} +
      " worker_id=" + str(os.getpid()) + " reserved=104857600")
sys.stdout.flush()
sys.stdin.read()
""".format(advisory=_ADVISORY_TOKEN))
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    items = pytester.getitems("""
        def test_one():
            assert True
    """)
    supervisor = Supervisor()
    supervisor.outer_scope = "ci-shim"
    supervisor.admission_mode = "ledger-only"
    supervisor.collect(items)
    pid = supervisor.spawn_worker(100 * (1 << 20))
    assert pid in supervisor.workers, (
        "a ledger-only worker must register without any placement handshake"
    )
    assert supervisor.workers[pid]["grant"]["scope"] is None
    assert supervisor.daemon_available is True
    for state in list(supervisor.workers.values()):
        state["dispatch_write"].write("__stop__\n")
        state["dispatch_write"].flush()
    for worker_pid, state in list(supervisor.workers.items()):
        supervisor._retire_worker(worker_pid, state)


def test_ci_shim_worker_killed_before_any_result_takes_the_mid_run_death_path(
    tmp_path, monkeypatch, pytester
):
    """A ledger-only worker that dies before reporting anything is handled where
    every other mid-run death is, with a REAL SIGKILL of a REAL forked worker.

    This is the case the test above used to claim and never exercised
    (build-review). It is not a formality: a scope-less grant reaches
    _describe_worker_death and _forget_worker_scope on this path, and both read
    grant["scope"] -- so an implementation that assumed a scope is always a path
    raises TypeError out of the dispatch loop instead of retiring the worker.
    The assertions pin the whole disposition: retired, no WorkerPlacementFailed,
    containment NOT stripped for the rest of the run (daemon_available stays
    True, which is what WorkerPlacementFailed's _replace_worker path would
    destroy), the undispatched nodeid still queued, and a replacement asked for.
    _describe_worker_death is not asserted on beyond running without raising --
    it is reached with scope=None, which is the TypeError above.

    _replace_worker is stubbed so the spawned replacement does not outlive the
    test; whether it is CALLED is itself part of what a mid-run death means.
    """
    admit = _write_stub(tmp_path / "worker-admit-ledger-killed", """
import os, sys
print("aira-worker-admit state=granted class=granted containment=" + {advisory!r} +
      " worker_id=" + str(os.getpid()) + " reserved=104857600")
sys.stdout.flush()
sys.stdin.read()
""".format(advisory=_ADVISORY_TOKEN))
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    items = pytester.getitems("""
        def test_one():
            assert True
    """)
    supervisor = Supervisor()
    supervisor.outer_scope = "ci-shim"
    supervisor.admission_mode = "ledger-only"
    supervisor.collect(items)
    pid = supervisor.spawn_worker(100 * (1 << 20))
    state = supervisor.workers[pid]
    assert state["grant"]["scope"] is None

    replacements = []
    supervisor._replace_worker = lambda: replacements.append(True)

    # Nothing has been dispatched, so in_flight is None: this worker died before
    # producing any result at all.
    assert state["in_flight"] is None
    os.kill(pid, signal.SIGKILL)
    watched = [fd for fd in (state["result_fd"], state.get("pidfd")) if fd is not None]
    deadline = time.monotonic() + 10
    ready = []
    while not ready and time.monotonic() < deadline:
        ready, _, _ = select.select(watched, [], [], 0.1)
    assert ready, "the killed worker's death was never observable on its own fds"

    supervisor._service_ready_workers(
        ready,
        {state["result_fd"]: (pid, state)},
        {state["pidfd"]: (pid, state)} if state.get("pidfd") is not None else {},
    )

    assert pid not in supervisor.workers, "a dead ledger-only worker must be retired"
    assert supervisor.daemon_available is True, (
        "a ledger-only worker's death is not evidence that admission is unusable; "
        "stripping containment here would ungovern the rest of the suite"
    )
    assert supervisor.results == {}, "no nodeid was in flight, so nothing may be recorded"
    assert len(supervisor.queue) == 1, (
        "the collected nodeid was never dispatched, so it must still be queued -- "
        "neither consumed by this death nor requeued twice"
    )
    assert replacements == [True], "a mid-run death asks for a replacement worker"


# --------------------------------------------------------------------------
# AIRA-180: pool-usage capture. The load-bearing scoping decision is that the
# fold lives in _retire_worker, which EVERY retirement path funnels through, and
# not beside _describe_worker_death, which only the crash path reaches.
# --------------------------------------------------------------------------


def _worker_scope(tmp_path, name, peak=None, oom_group_kill=None):
    """A fake worker cgroup scope directory, with only the files under test."""
    scope = tmp_path / name
    scope.mkdir()
    if peak is not None:
        (scope / "memory.peak").write_text("%d\n" % peak)
    if oom_group_kill is not None:
        (scope / "memory.events").write_text(
            "low 0\nhigh 0\nmax 3\noom 1\noom_kill 1\noom_group_kill %d\n" % oom_group_kill
        )
    return scope


def _retirable_state(scope, memory_max="104857600"):
    """The narrowest worker state _retire_worker will accept, with a grant."""
    dispatch_read, dispatch_write = os.pipe()
    result_read, result_write = os.pipe()
    os.close(result_write)
    return dispatch_read, {
        "result_fd": result_read, "read_buffer": b"", "result_eof": True,
        "in_flight": None, "dispatch_write": os.fdopen(dispatch_write, "w"),
        "admit_process": None,
        "grant": {"scope": str(scope), "memory_max": memory_max, "worker_id": "1"},
    }


def test_retire_worker_records_pool_peak_before_the_scope_is_removed(tmp_path):
    """The peak read must PRECEDE _forget_worker_scope: that call rmdirs the
    scope, and memory.peak goes with it.

    Asserted by observing the accumulator AT THE MOMENT _forget_worker_scope is
    entered, rather than by checking the directory afterwards. A real worker
    scope is a cgroup directory, whose control files do not block rmdir; an
    ordinary temp directory holding a memory.peak file does, so an
    after-the-fact existence check would test the fixture rather than the
    ordering."""
    scope = _worker_scope(tmp_path, "worker-1", peak=700 * 1024 * 1024)
    supervisor = Supervisor()
    pid = 999990
    dispatch_read, state = _retirable_state(scope)
    supervisor.workers[pid] = state

    observed_at_removal = []
    real_forget = supervisor._forget_worker_scope

    def recording_forget(path):
        observed_at_removal.append(supervisor._pool_peak_max)
        return real_forget(path)

    supervisor._forget_worker_scope = recording_forget
    supervisor._retire_worker(pid, state)

    assert observed_at_removal == [700 * 1024 * 1024], (
        "the peak must already be folded in by the time the scope is torn down"
    )
    assert supervisor._pool_peak_samples == 1
    assert supervisor._pool_budget == 104857600
    os.close(dispatch_read)


def test_a_scope_already_gone_records_nothing(tmp_path):
    """The other half of the ordering: reading AFTER the rmdir would capture
    nothing at all, and nothing is exactly what a removed scope must yield --
    not a zero."""
    scope = tmp_path / "already-gone"
    supervisor = Supervisor()
    supervisor._observe_worker_usage({"scope": str(scope), "memory_max": "104857600"})
    assert supervisor._pool_peak_max is None
    assert supervisor._pool_peak_samples == 0


def test_string_memory_max_from_a_real_grant_sets_the_pool_budget(tmp_path):
    """AIRA-231. A REAL enforced grant carries memory_max as a STRING (the
    worker-admit outcome parser stores every field as a string). The gauge used to
    check isinstance(..., int), so on a real run _pool_budget stayed None and the
    budget never reached confine-report. The fixtures were int, which is why no
    test noticed."""
    scope = _worker_scope(tmp_path, "worker-string", peak=300 * 1024 * 1024)
    supervisor = Supervisor()
    supervisor._observe_worker_usage({"scope": str(scope), "memory_max": "104857600"})
    assert supervisor._pool_budget == 104857600
    # Padding is tolerated, and the LARGEST per-worker cap still wins.
    supervisor._observe_worker_usage({"scope": str(scope), "memory_max": " 209715200\n"})
    supervisor._observe_worker_usage({"scope": str(scope), "memory_max": "52428800"})
    assert supervisor._pool_budget == 209715200
    # An int (some fixtures) still converts.
    supervisor._observe_worker_usage({"scope": str(scope), "memory_max": 314572800})
    assert supervisor._pool_budget == 314572800


def test_unparseable_or_non_positive_memory_max_never_fabricates_a_budget(tmp_path, monkeypatch):
    """AIRA-231. None means "could not be established": an unreadable cap leaves
    the gauge absent (never a fabricated 0) and the measurement record's cap None."""
    measure_dir = tmp_path / "measure"
    measure_dir.mkdir()
    monkeypatch.setenv("AIRA_AITEST_MEASURE_DIR", str(measure_dir))
    scope = _worker_scope(tmp_path, "worker-bad-cap", peak=300 * 1024 * 1024)
    supervisor = Supervisor()
    for bad in ("abc", "", None, "0", "-5"):
        supervisor._observe_worker_usage({"scope": str(scope), "memory_max": bad})
    assert supervisor._pool_budget is None
    caps = [record["memory_max"] for record in supervisor._pool_peak_records]
    assert caps == [None, None, None, 0, -5]
    supervisor._observe_worker_usage({"scope": str(scope), "memory_max": "104857600"})
    assert supervisor._pool_budget == 104857600
    assert supervisor._pool_peak_records[-1]["memory_max"] == 104857600


def test_retire_worker_records_pool_peak_on_the_recycle_and_stop_paths_too(tmp_path):
    """AIRA-180 §5s.1, the plan-gate's own blocking finding. Capture scoped to
    _handle_worker_exit would fire ONLY on a crash, so a clean run -- the common
    case, and the only one that can ever show over-provisioning -- would record
    nothing at all. Every retirement path reaches _retire_worker, so exercising
    it three times with three different worker scopes proves the fold is
    path-independent, which is exactly the property the wrong call site lacked.
    """
    supervisor = Supervisor()
    peaks = [100 * 1024 * 1024, 900 * 1024 * 1024, 300 * 1024 * 1024]
    for index, peak in enumerate(peaks):
        scope = _worker_scope(tmp_path, "worker-%d" % index, peak=peak)
        pid = 999980 + index
        dispatch_read, state = _retirable_state(scope)
        supervisor.workers[pid] = state
        supervisor._retire_worker(pid, state)
        os.close(dispatch_read)

    assert supervisor._pool_peak_samples == 3
    assert supervisor._pool_peak_max == 900 * 1024 * 1024, (
        "the pool sample is the LARGEST peak any worker reached, because the "
        "budget it is compared against is per-worker"
    )
    assert supervisor._pool_scoped_workers == 3


def test_unreadable_pool_peak_records_nothing_rather_than_zero(tmp_path):
    """An absent or unparseable memory.peak must leave the accumulator absent.
    A fabricated zero would make the pool look infinitely over-provisioned to
    the classifier, whose recommendation is 'lower it' -- the one direction
    whose failure mode is a dead job."""
    missing = _worker_scope(tmp_path, "worker-missing")
    garbage = _worker_scope(tmp_path, "worker-garbage")
    (garbage / "memory.peak").write_text("not-a-number\n")
    supervisor = Supervisor()
    for index, scope in enumerate((missing, garbage)):
        pid = 999970 + index
        dispatch_read, state = _retirable_state(scope)
        supervisor.workers[pid] = state
        supervisor._retire_worker(pid, state)
        os.close(dispatch_read)

    assert supervisor._pool_peak_max is None
    assert supervisor._pool_peak_samples == 0
    assert supervisor._pool_scoped_workers == 2, "the retirements themselves still happened"


def test_retire_worker_records_a_per_worker_oom(tmp_path):
    """oom_group_kill on the worker's OWN scope is realised harm at the granted
    cap, and the classifier bypasses its evidence gate for it. It must survive
    retirement, not be thrown away with the scope."""
    killed = _worker_scope(tmp_path, "worker-oom", peak=104857600, oom_group_kill=1)
    survived = _worker_scope(tmp_path, "worker-ok", peak=1024, oom_group_kill=0)
    supervisor = Supervisor()
    for index, scope in enumerate((survived, killed)):
        pid = 999960 + index
        dispatch_read, state = _retirable_state(scope)
        supervisor.workers[pid] = state
        supervisor._retire_worker(pid, state)
        os.close(dispatch_read)

    assert supervisor._pool_peak_oom is True

    # False-pass direction: a pool where nothing was OOM-killed must not claim
    # one, and a scope whose memory.events cannot be read must not either.
    clean = Supervisor()
    for index, scope in enumerate(
        (_worker_scope(tmp_path, "clean-1", peak=1024, oom_group_kill=0),
         _worker_scope(tmp_path, "clean-2", peak=1024))
    ):
        pid = 999950 + index
        dispatch_read, state = _retirable_state(scope)
        clean.workers[pid] = state
        clean._retire_worker(pid, state)
        os.close(dispatch_read)
    assert clean._pool_peak_oom is False


def test_worker_without_a_cgroup_scope_contributes_no_pool_evidence(tmp_path):
    """A ledger-only (ci-shim) grant has no scope, so there is no kernel-enforced
    budget and no peak to compare against one. It must contribute nothing at all
    rather than a budget with no bound behind it."""
    supervisor = Supervisor()
    supervisor._observe_worker_usage({"scope": "", "memory_max": 104857600})
    assert supervisor._pool_budget is None
    assert supervisor._pool_scoped_workers == 0


def test_pool_subject_key_leads_with_the_rootdir_and_is_argv_safe():
    """The aitest key leads with the pytest rootdir -- which is what stops it
    colliding across projects the way an argv-only confine signature does -- and
    joins with a separator that survives argv. A NUL would be truncated at the
    first separator by execve, collapsing every pool in a repository into one
    subject."""
    class Invocation:
        args = ("tests", "--aitest-workers=auto")

    class Config:
        rootpath = "/repo/one"
        invocation_params = Invocation()

    supervisor = Supervisor(config=Config())
    key = supervisor._pool_subject_key()

    assert "\x00" not in key, "a NUL separator would be truncated in argv"
    assert key.split(supervisor_module._POOL_KEY_SEPARATOR) == [
        "/repo/one", "tests", "--aitest-workers=auto"
    ]
    # Two repositories running the same pytest arguments are DIFFERENT subjects.
    class OtherConfig(Config):
        rootpath = "/repo/two"

    assert Supervisor(config=OtherConfig())._pool_subject_key() != key
    # No config at all suppresses the report rather than inventing a key.
    assert Supervisor()._pool_subject_key() == ""


def test_pool_usage_report_is_fail_open_and_sends_the_whole_sample(tmp_path, monkeypatch):
    """One relay invocation per RUN, carrying every established term and no
    fabricated one; and every failure of that relay is silent.

    S17: the relay verb is `confine-report` (this test file is go:embedded into
    the production binary, so its own docstrings avoid naming the deleted,
    separately-named CLI relay verbatim) -- same wire frame, same daemon
    handler (internal/daemon/confine_report.go), unchanged."""
    class Invocation:
        args = ("tests",)

    class Config:
        rootpath = str(tmp_path)
        invocation_params = Invocation()

    recorded = []

    def fake_run(argv, **kwargs):
        recorded.append(argv)
        raise OSError("relay is not installed here")

    monkeypatch.setattr(supervisor_module.subprocess, "run", fake_run)
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", "/usr/bin/aira")
    monkeypatch.setenv("AIRA_AITEST_WORKER_OVERHEAD_BYTES", "104857600")

    supervisor = Supervisor(config=Config())
    supervisor._pool_scoped_workers = 2
    supervisor._pool_peak_max = 700 * 1024 * 1024
    supervisor._pool_budget = 104857600
    supervisor._pool_peak_oom = True

    supervisor._report_pool_usage()  # An OSError here must not escape.

    assert len(recorded) == 1, "one relay invocation per run, not per worker"
    argv = recorded[0]
    assert argv[:2] == ["/usr/bin/aira", "confine-report"]
    assert "--peak-rss" in argv and str(700 * 1024 * 1024) in argv
    assert "--budget" in argv and "104857600" in argv
    assert "cap:aitest:overhead-env:set" in argv
    assert "--oom" in argv

    # An absent peak is simply not sent -- never sent as a zero.
    recorded.clear()
    quiet = Supervisor(config=Config())
    quiet._pool_scoped_workers = 1
    quiet._report_pool_usage()
    assert "--peak-rss" not in recorded[0]
    assert "--budget" not in recorded[0]

    # A pool where no worker ever had a cgroup scope reports nothing at all.
    recorded.clear()
    Supervisor(config=Config())._report_pool_usage()
    assert recorded == []


class _ReachedAcquire(Exception):
    """Sentinel raised by a stubbed acquire_worker to prove spawn_worker
    PROCEEDED to the real worker-granting admission call — i.e. no client-side
    outer-cap guard blocked it first."""


def test_pool_spawns_past_the_excised_outer_cap_guard(tmp_path, monkeypatch):
    """v0.7 S2a Task 6 (spec §10): with workers now created as siblings under the
    slice (Task 3), the v7-1 client-side aggregate outer-cap guard is not a harmless
    leftover — it becomes ACTIVELY HARMFUL. Its first spawn reads the now-small
    parent cap, sees Sigma_live==0, and refuses TERMINALLY, dropping the whole queue
    to unevaluated with no crash and no error. After excision spawn_worker must
    PROCEED to the real worker-granting admission call regardless of the (now
    irrelevant) outer-scope cap; the only RAM bounds are the daemon's one slice
    ledger and each worker's own memory.max.

    RED at HEAD (guard present): under a 300 MiB outer cap with a 256 MiB request
    and an empty pool, spawn_worker raises WorkerAdmitOuterCapExceeded BEFORE it ever
    reaches acquire_worker (64 MiB base allowance + 256 MiB > 300 MiB - 32 MiB
    margin, Sigma_live==0). GREEN after excision: it reaches acquire_worker (the
    _ReachedAcquire sentinel). This test imports NO guard symbol, so it keeps
    compiling and asserting after the excision removes them."""
    outer = tmp_path / "outer"
    os.makedirs(str(outer))
    # A faithful cgroup2 stand-in: cgroup.controllers (present on every cgroup dir)
    # plus a finite memory.max, the two files the old guard's ancestry walk read.
    with open(str(outer / "cgroup.controllers"), "w") as handle:
        handle.write("cpuset cpu memory pids\n")
    with open(str(outer / "memory.max"), "w") as handle:
        handle.write("%d\n" % (300 << 20))
    sup = Supervisor()
    sup.admission_mode = supervisor_module._ADMISSION_SUB_SCOPE
    sup.daemon_available = True
    sup.outer_scope = str(outer)  # empty self.workers -> Sigma_live == 0

    def _reach(*_args, **_kwargs):
        raise _ReachedAcquire()

    monkeypatch.setattr(sup, "acquire_worker", _reach)
    with pytest.raises(_ReachedAcquire):
        sup.spawn_worker(256 << 20)


# ---------------------------------------------------------------------------
# AIRA-235 (v0.7 S2b) — per-test reservation model, largest-first sizing.
# ---------------------------------------------------------------------------


def test_reservation_need_unannotated_is_the_overhead_default(pytester):
    """An UNANNOTATED test reserves exactly the overhead (512 MiB) == today's
    flat per-worker reserve: provably no regression."""
    items = pytester.getitems("def test_x(): pass")
    supervisor = Supervisor()
    supervisor.collect(items)
    assert supervisor.reservation_need[items[0].nodeid] == 512 << 20
    assert items[0].nodeid not in supervisor._annotated


def test_reservation_need_annotated_adds_incremental_to_overhead(pytester):
    items = pytester.getitems("""
        import pytest
        @pytest.mark.aira_mem("2G")
        def test_big(): pass
    """)
    supervisor = Supervisor()
    supervisor.collect(items)
    nid = items[0].nodeid
    assert nid in supervisor._annotated
    assert supervisor.reservation_need[nid] == (2 << 30) + (512 << 20)


def test_reservation_need_explicit_256M_is_annotated_not_mistaken_for_default(pytester):
    """A marker whose value EQUALS the 256M measurement default must still be
    ANNOTATED: presence comes from the marker object, never from comparing the
    byte value to the default."""
    items = pytester.getitems("""
        import pytest
        @pytest.mark.aira_mem("256M")
        def test_mid(): pass
    """)
    supervisor = Supervisor()
    supervisor.collect(items)
    nid = items[0].nodeid
    assert nid in supervisor._annotated
    assert supervisor.reservation_need[nid] == (256 << 20) + (512 << 20)


def test_reservation_need_malformed_marker_is_unannotated_512(pytester, capsys):
    """A MALFORMED marker (present but unparseable) is NOT annotated: its byte
    value is a fabricated default, so it reserves the overhead only (512), never
    overhead+256."""
    items = pytester.getitems("""
        import pytest
        @pytest.mark.aira_mem("not-a-size")
        def test_bad(): pass
    """)
    supervisor = Supervisor()
    supervisor.collect(items)
    nid = items[0].nodeid
    assert nid not in supervisor._annotated
    assert supervisor.reservation_need[nid] == 512 << 20
    assert "not a valid size" in capsys.readouterr().err


def test_all_unannotated_queue_reserves_exactly_512_each(pytester):
    items = pytester.getitems("""
        def test_a(): pass
        def test_b(): pass
        def test_c(): pass
    """)
    supervisor = Supervisor()
    supervisor.collect(items)
    assert all(supervisor.reservation_need[i.nodeid] == 512 << 20 for i in items)


def test_worker_overhead_env_override(monkeypatch, pytester):
    monkeypatch.setenv("AIRA_AITEST_WORKER_OVERHEAD_BYTES", "1G")
    items = pytester.getitems("def test_x(): pass")
    supervisor = Supervisor()
    assert supervisor._worker_overhead_bytes == 1 << 30
    supervisor.collect(items)
    assert supervisor.reservation_need[items[0].nodeid] == 1 << 30


def test_worker_overhead_non_positive_floors_to_default(monkeypatch, capsys, pytester):
    """A 0 (or negative) override must warn and floor to the default, never size
    a worker to 0 bytes -- an unannotated claim of --estimated-bytes 0 is a
    terminal argument-invalid that would drain the whole queue."""
    monkeypatch.setenv("AIRA_AITEST_WORKER_OVERHEAD_BYTES", "0")
    supervisor = Supervisor()
    assert supervisor._worker_overhead_bytes == 512 << 20
    assert "AIRA_AITEST_WORKER_OVERHEAD_BYTES" in capsys.readouterr().err
    items = pytester.getitems("def test_x(): pass")
    supervisor.collect(items)
    assert supervisor.reservation_need[items[0].nodeid] == 512 << 20


def test_largest_fitting_picks_greatest_need_within_budget():
    supervisor = Supervisor()
    supervisor.reservation_need = {"a": 100, "b": 300, "c": 200}
    supervisor.queue = ["a", "b", "c"]
    assert supervisor._largest_fitting(250, 4, pop=False) == "c"
    assert supervisor.queue == ["a", "b", "c"], "peek must not modify the queue"
    assert supervisor.attempts == {}, "peek must not increment attempts"


def test_largest_fitting_returns_none_when_smallest_exceeds_budget():
    supervisor = Supervisor()
    supervisor.reservation_need = {"a": 100, "b": 300}
    supervisor.queue = ["a", "b"]
    assert supervisor._largest_fitting(50, 4, pop=False) is None


def test_largest_fitting_pop_removes_and_increments_attempts():
    supervisor = Supervisor()
    supervisor.reservation_need = {"a": 100, "b": 300, "c": 200}
    supervisor.queue = ["a", "b", "c"]
    assert supervisor._largest_fitting(1000, 4, pop=True) == "b"
    assert supervisor.queue == ["a", "c"]
    assert supervisor.attempts["b"] == 1, (
        "pop must apply next_nodeid's attempts increment or the crash-retry-once "
        "cap breaks (infinite requeue)"
    )


def test_smallest_ready_returns_nodeid_and_need():
    supervisor = Supervisor()
    supervisor.reservation_need = {"a": 300, "b": 100, "c": 200}
    supervisor.queue = ["a", "b", "c"]
    assert supervisor._smallest_ready() == ("b", 100, 1)
    assert supervisor.queue == ["a", "b", "c"], "peek must not modify the queue"


# ---------------------------------------------------------------------------
# AIRA-235 — fit-filtered dispatch + retire-and-replace (Task 3).
# ---------------------------------------------------------------------------


def _confined_worker_state(reservation, dispatch_write_fd, result_fd):
    return {
        "result_fd": result_fd, "read_buffer": b"", "result_eof": False, "in_flight": None,
        "dispatch_write": os.fdopen(dispatch_write_fd, "w"), "admit_process": None,
        "grant": None, "reservation": reservation, "pidfd": None,
    }


def test_dispatch_hands_confined_worker_the_largest_fitting_test():
    """A confined worker is handed the LARGEST ready test that fits its reservation;
    an over-cap test stays queued."""
    dispatch_read, dispatch_write = os.pipe()
    os.set_blocking(dispatch_read, False)
    result_read, result_write = os.pipe()
    os.set_blocking(result_read, False)

    supervisor = Supervisor()
    supervisor.queue = ["small", "mid", "big"]
    supervisor.reservation_need = {"small": 100 << 20, "mid": 300 << 20, "big": 4 << 30}
    # A worker sized to 500 MiB fits small (100M) and mid (300M), not big (4G).
    supervisor.workers[777] = _confined_worker_state(500 << 20, dispatch_write, result_read)

    supervisor._dispatch_to_idle_workers()

    assert supervisor.workers[777]["in_flight"] == "mid", "the LARGEST FITTING test (mid), not big"
    assert "mid" not in supervisor.queue
    assert "big" in supervisor.queue, "the over-cap test stays queued for a bigger worker"
    assert os.read(dispatch_read, 4096) == b"mid\n", "the worker's own pipe must carry the nodeid"
    os.close(dispatch_read)
    os.close(result_read)
    os.close(result_write)


def test_dispatch_retires_and_replaces_a_confined_worker_that_fits_nothing(monkeypatch):
    """A confined worker that fits NO ready test, with work still queued, is
    _retire_worker'd AND immediately _replace_worker'd so the freed quota is
    repacked, not lost. The pool must not empty-and-exit with runnable work queued."""
    dispatch_read, dispatch_write = os.pipe()
    os.set_blocking(dispatch_read, False)
    result_read, result_write = os.pipe()
    os.set_blocking(result_read, False)

    supervisor = Supervisor()
    supervisor.queue = ["big"]
    supervisor.reservation_need = {"big": 4 << 30}
    supervisor.workers[778] = _confined_worker_state(500 << 20, dispatch_write, result_read)

    retired = []
    replaced = []
    monkeypatch.setattr(
        supervisor, "_retire_worker",
        lambda pid, state: (retired.append(pid), supervisor.workers.pop(pid, None)),
    )
    monkeypatch.setattr(supervisor, "_replace_worker", lambda: replaced.append(1))

    supervisor._dispatch_to_idle_workers()

    assert retired == [778], "a worker that fits no ready test must be retired"
    assert replaced == [1], "and immediately replaced so the freed quota is repacked"
    assert supervisor.queue == ["big"], "the too-big test stays queued for the replacement"
    os.close(dispatch_read)
    os.close(result_read)
    os.close(result_write)


def test_confined_dispatch_crash_twice_marks_unevaluated_after_one_requeue(monkeypatch):
    """Proves _largest_fitting(pop=True) keeps next_nodeid's attempts increment: a
    confined worker whose dispatch pipe is broken requeues the nodeid ONCE; its
    replacement (also broken) marks it unevaluated on the SECOND attempt -- exactly
    one requeue, never an infinite loop."""
    nodeid = "pkg/test_mod.py::test_x"
    dead_dr, dead_dw = os.pipe()
    os.close(dead_dr)  # write -> BrokenPipe
    dead_rr, dead_rw = os.pipe()
    os.set_blocking(dead_rr, False)
    repl_dr, repl_dw = os.pipe()
    os.close(repl_dr)  # the replacement's pipe is broken too
    repl_rr, repl_rw = os.pipe()
    os.set_blocking(repl_rr, False)

    supervisor = Supervisor()
    supervisor.queue = [nodeid]
    supervisor.reservation_need = {nodeid: 100 << 20}
    dead_pid = 999801
    supervisor.workers[dead_pid] = _confined_worker_state(500 << 20, dead_dw, dead_rr)
    repl_pid = 999802

    def fake_spawn_worker(estimated_bytes, estimated_cpu=1, blocking=True):
        supervisor.workers[repl_pid] = _confined_worker_state(500 << 20, repl_dw, repl_rr)
        return repl_pid

    monkeypatch.setattr(supervisor, "spawn_worker", fake_spawn_worker)

    supervisor._dispatch_to_idle_workers()  # must not hang

    assert supervisor.attempts[nodeid] == 2, (
        "one dispatch to the dead worker, one to its replacement -- if _largest_fitting(pop=True) "
        "skipped the attempts increment this would requeue forever"
    )
    assert supervisor.results.get(nodeid) == "unevaluated"
    assert nodeid not in supervisor.queue
    # _retire_worker already closed each worker's result_fd and dispatch_write; only
    # the result WRITE ends are still ours, and closing an already-closed fd is EBADF.
    for fd in (dead_rr, dead_rw, repl_rr, repl_rw):
        with contextlib.suppress(OSError):
            os.close(fd)


def test_retired_confined_idle_worker_child_exits_on_dispatch_pipe_eof(monkeypatch):
    """Retire-on-no-fit must actually make the idle worker EXIT: _retire_worker closes
    its dispatch pipe and run_worker_loop's `for line in pipe_in` EOFs and returns.
    Otherwise a retired worker orphans, holding a phantom lease. Forks a REAL worker
    and confirms it is reaped PROMPTLY (an EOF-exit), well under the 30s
    SIGKILL-after-timeout backstop."""
    from aitest.worker import run_worker_loop

    monkeypatch.setenv("AIRA_AITEST_REAP_TIMEOUT", "30")  # a prompt reap then PROVES EOF-exit
    dispatch_read, dispatch_write = os.pipe()
    result_read, result_write = os.pipe()
    pid = os.fork()
    if pid == 0:
        try:
            os.close(dispatch_write)
            os.close(result_read)
            pipe_in = os.fdopen(dispatch_read, "r")
            pipe_out = os.fdopen(result_write, "w")
            run_worker_loop(None, {}, pipe_in, pipe_out)
        except BaseException:
            os._exit(70)
        os._exit(0)
    os.close(dispatch_read)
    os.close(result_write)
    os.set_blocking(result_read, False)

    supervisor = Supervisor()
    supervisor.queue = ["big"]
    supervisor.reservation_need = {"big": 4 << 30}
    supervisor.workers[pid] = _confined_worker_state(500 << 20, dispatch_write, result_read)
    monkeypatch.setattr(supervisor, "_replace_worker", lambda: None)  # isolate the retired worker

    started = time.monotonic()
    supervisor._dispatch_to_idle_workers()
    elapsed = time.monotonic() - started

    assert pid not in supervisor.workers, "the no-fit worker must be retired"
    assert elapsed < 10, (
        "the child must EOF-exit promptly on dispatch-pipe close, not be SIGKILLed after the "
        "30s reap timeout (%.1fs elapsed)" % elapsed
    )
    with pytest.raises(ChildProcessError):
        os.waitpid(pid, 0)  # _retire_worker already reaped it
    with contextlib.suppress(OSError):
        os.close(result_read)  # _retire_worker already closed it


def test_daemon_down_fallback_dispatches_an_annotated_test_without_fit_filtering(tmp_path, monkeypatch, pytester):
    """A daemon-down fallback worker has reservation=None ("fits everything"): dispatch
    must bypass the fit filter (no _largest_fitting, no KeyError, no retire loop), so
    even a @aira_mem(4G) test whose reservation_need dwarfs any real worker still drains."""
    monkeypatch.delenv("AIRA_AITEST_OUTER_SCOPE", raising=False)
    monkeypatch.delenv("AIRA_AITEST_WORKER_ADMIT_CMD", raising=False)
    items = pytester.getitems("""
        import pytest

        @pytest.mark.aira_mem("4G")
        def test_big():
            assert True

        def test_small():
            assert True
    """)
    supervisor = Supervisor()
    supervisor.collect(items)
    results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=1)
    assert len(results) == 2
    assert all(outcome == "passed" for outcome in results.values())
    assert supervisor.daemon_available is False


def test_mixed_size_suite_all_pass_under_fit_filtered_dispatch(tmp_path, monkeypatch, pytester):
    """End-to-end: a mixed-size annotated suite drains completely under fit-filtered
    dispatch -- no test (large or small) is stranded unevaluated. The admit stub
    grants each worker the size it requests."""
    outer = tmp_path / "outer"
    outer.mkdir()
    admit = _write_stub(tmp_path / "worker-admit", f"""
import os, sys
scope = os.path.join({str(outer)!r}, "worker-scope-%d" % os.getpid())
os.makedirs(scope, exist_ok=True)
print("aira-worker-admit state=granted class=granted containment=enforced scope=%s worker_id=1 memory_max=104857600" % scope)
sys.stdout.flush()
sys.stdin.buffer.read()
""")
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", str(outer))
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "cgroup-sub-scope")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")

    items = pytester.getitems("""
        import pytest

        @pytest.mark.aira_mem("2G")
        def test_big():
            assert True

        @pytest.mark.aira_mem("512M")
        def test_mid():
            assert True

        def test_small_a():
            assert True

        def test_small_b():
            assert True
    """)
    supervisor = Supervisor()
    supervisor.collect(items)
    results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=2)

    assert len(results) == 4
    assert all(outcome == "passed" for outcome in results.values()), results


# ---------------------------------------------------------------------------
# AIRA-235 — fit-aware growth gate (_pool_covers_the_queue), Task 4.
# ---------------------------------------------------------------------------


def test_pool_covers_the_queue_too_small_worker_is_not_cover_for_a_big_test():
    """The whole point: an idle 512 MiB worker does NOT cover a queued @aira_mem(4G)
    test, so growth must not be blocked while the big test starves."""
    supervisor = Supervisor()
    supervisor.reservation_need = {"big": 4 << 30}
    supervisor.queue = ["big"]
    supervisor.workers = {1: {"in_flight": None, "reservation": 512 << 20}}
    assert supervisor._pool_covers_the_queue() is False


def test_pool_covers_the_queue_worker_that_fits_is_cover():
    supervisor = Supervisor()
    supervisor.reservation_need = {"mid": 256 << 20}
    supervisor.queue = ["mid"]
    supervisor.workers = {1: {"in_flight": None, "reservation": 512 << 20}}
    assert supervisor._pool_covers_the_queue() is True


def test_pool_covers_the_queue_unconfined_worker_covers_anything():
    """A reservation=None (unconfined) worker has no memory.max, so it covers ANY
    queued nodeid, however large."""
    supervisor = Supervisor()
    supervisor.reservation_need = {"big": 4 << 30}
    supervisor.queue = ["big"]
    supervisor.workers = {1: {"in_flight": None, "reservation": None}}
    assert supervisor._pool_covers_the_queue() is True


def test_pool_covers_the_queue_unknown_state_is_not_cover():
    """The directional _UNKNOWN guard is kept: a worker whose state dict has not
    reached its final shape (no in_flight key) must NOT be counted as cover."""
    supervisor = Supervisor()
    supervisor.reservation_need = {"a": 100 << 20}
    supervisor.queue = ["a"]
    supervisor.workers = {1: {}}
    assert supervisor._pool_covers_the_queue() is False


def test_pool_covers_the_queue_matches_biggest_test_to_biggest_worker():
    """Two idle workers of different sizes and two queued tests: covered only when a
    distinct FITTING worker exists for each (Hall's condition), not by raw count."""
    supervisor = Supervisor()
    supervisor.reservation_need = {"big": 4 << 30, "small": 100 << 20}
    supervisor.queue = ["small", "big"]
    # A 4G worker and a 512M worker: the 4G test needs the 4G worker, the small test
    # takes the 512M worker -> covered.
    supervisor.workers = {
        1: {"in_flight": None, "reservation": 4 << 30},
        2: {"in_flight": None, "reservation": 512 << 20},
    }
    assert supervisor._pool_covers_the_queue() is True
    # But two 512M workers cannot cover the 4G test, even though the count matches.
    supervisor.workers = {
        1: {"in_flight": None, "reservation": 512 << 20},
        2: {"in_flight": None, "reservation": 512 << 20},
    }
    assert supervisor._pool_covers_the_queue() is False


# ---------------------------------------------------------------------------
# AIRA-235 — turnover coexistence: the count/age recycle cap and the new
# retire-on-no-fit path must coexist (neither double-frees a lease nor hangs),
# under fit-filtered largest-first dispatch (Task 5).
# ---------------------------------------------------------------------------


def test_recycle_cap_coexists_with_fit_filtered_dispatch_mixed_sizes(tmp_path, monkeypatch, pytester):
    """MAX_TESTS=1 forces a recycle after every test, so every worker goes through
    _retire_worker + _replace_worker repeatedly, WHILE dispatch is fit-filtered and
    workers are sized largest-first. If the age/count recycle path and retire-on-no-fit
    double-freed a lease or stranded a test, this mixed-size suite would hang or leave a
    test unevaluated. It must drain completely."""
    outer = tmp_path / "outer"
    outer.mkdir()
    admit = _write_stub(tmp_path / "worker-admit", f"""
import os, sys
scope = os.path.join({str(outer)!r}, "worker-scope-%d-%d" % (os.getpid(), os.getppid()))
os.makedirs(scope, exist_ok=True)
print("aira-worker-admit state=granted class=granted containment=enforced scope=%s worker_id=1 memory_max=104857600" % scope)
sys.stdout.flush()
sys.stdin.buffer.read()
""")
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", str(outer))
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "cgroup-sub-scope")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")
    monkeypatch.setenv("AIRA_AITEST_WORKER_MAX_TESTS", "1")  # recycle after every test

    items = pytester.getitems("""
        import pytest

        @pytest.mark.aira_mem("2G")
        def test_big():
            assert True

        @pytest.mark.aira_mem("512M")
        def test_mid():
            assert True

        def test_small_a():
            assert True

        def test_small_b():
            assert True
    """)
    supervisor = Supervisor()
    supervisor.collect(items)
    results = supervisor.run(estimated_bytes=100 * (1 << 20), worker_count=2)

    assert len(results) == 4
    assert all(outcome == "passed" for outcome in results.values()), results
    assert supervisor.daemon_available is True


# ---------------------------------------------------------------------------
# AIRA-372: consecutive-chunk batching, the supervisor side (spec section 10).
# ---------------------------------------------------------------------------

import collections
import io
import xml.etree.ElementTree as ET
from types import SimpleNamespace

from _pytest.junitxml import LogXML

import aitest.worker as worker_module
from aitest.supervisor import _cut_chunks, _resolve_batch_cap
from aitest.worker import _CHUNK_LINE_PREFIX, run_worker_loop

_BATCH = "AIRA_AITEST_BATCH_MAX_TESTS"


def _fake_item(module, index):
    return SimpleNamespace(nodeid="%s::t%d" % (module, index), path=module)


def _cut(spec, cap):
    """spec: [(module, key-tuple-without-failfast, failfast)], one per item, in order.
    Returns the chunks as lists of nodeids."""
    items, keys = [], {}
    for index, (module, key, failfast) in enumerate(spec):
        item = _fake_item(module, index)
        items.append(item)
        keys[item.nodeid] = tuple(key) + (failfast,)
    return _cut_chunks(items, lambda item: keys[item.nodeid], cap)


def _lengths(chunks):
    return [len(chunk) for chunk in chunks]


K = (512, 1, 1)
J = (1024, 1, 1)


@pytest.mark.parametrize("spec, cap, expected", [
    # one module, one key, under the cap: one chunk
    ([("a", K, False)] * 5, 10, [5]),
    # a tuple change cuts, even inside one module
    ([("a", K, False)] * 2 + [("a", J, False)] * 2, 10, [2, 2]),
    # module-aware packing: a whole segment that does not fit starts a new chunk
    # (never split across chunks below the cap)
    ([("a", K, False)] * 3 + [("b", K, False)] * 3, 4, [3, 3]),
    # segments of equal key pack across modules while the whole segment fits
    ([("a", K, False)] * 2 + [("b", K, False)] * 2, 4, [4]),
    # exactly at the cap packs (<=, not <)
    ([("a", K, False)] * 2 + [("b", K, False)] * 1, 3, [3]),
    # a segment longer than the cap splits at the cap ...
    ([("a", K, False)] * 7, 3, [3, 3, 1]),
    # ... and its last, shorter piece absorbs following segments
    ([("a", K, False)] * 7 + [("b", K, False)] * 2, 3, [3, 3, 3]),
    # a fail-fast item is always a chunk of one, never continued from or into
    ([("a", K, False), ("a", K, True), ("a", K, True), ("a", K, False)], 10, [1, 1, 1, 1]),
    # cap 1: every item alone
    ([("a", K, False)] * 4, 1, [1, 1, 1, 1]),
])
def test_chunk_cut_rules(spec, cap, expected):
    """S1, table-driven over spec 4.2's rules. Mutants: a rule removed or off by one."""
    chunks = _cut(spec, cap)
    assert _lengths(chunks) == expected
    # never reorders
    assert [n for chunk in chunks for n in chunk] == ["%s::t%d" % (m, i) for i, (m, _k, _f) in enumerate(spec)]


@pytest.fixture
def clear_batch_warnings():
    worker_module._WARNED_INVALID_ENV_VARS.clear()
    yield
    worker_module._WARNED_INVALID_ENV_VARS.clear()


@pytest.mark.parametrize("raw, worker_max, expected, warns", [
    (None, None, 8, False),        # default batch cap is 8
    (None, "4", 4, False),         # default clamped to AIRA_AITEST_WORKER_MAX_TESTS
    ("1", None, 1, False),
    ("5", None, 5, False),
    ("500", None, 200, False),   # clamped to the default worker count limit
    ("10", "4", 4, False),       # clamped to AIRA_AITEST_WORKER_MAX_TESTS
    ("10", "0", 1, False),       # a worker limit <= 0 runs one test: batching off
    ("abc", None, 1, True),
    ("0", None, 1, True),
    ("-3", None, 1, True),
])
def test_batch_cap_resolution(monkeypatch, capsys, clear_batch_warnings, raw, worker_max, expected, warns):
    """S1 (configuration, spec 7)."""
    if raw is None:
        monkeypatch.delenv(_BATCH, raising=False)
    else:
        monkeypatch.setenv(_BATCH, raw)
    if worker_max is None:
        monkeypatch.delenv("AIRA_AITEST_WORKER_MAX_TESTS", raising=False)
    else:
        monkeypatch.setenv("AIRA_AITEST_WORKER_MAX_TESTS", worker_max)
    assert _resolve_batch_cap() == expected
    err = capsys.readouterr().err
    assert (_BATCH + " has invalid value" in err) is warns, err


_FOUR_SHARERS = """
    import pytest

    @pytest.fixture(scope="module")
    def shared():
        yield

    def test_a(shared): pass
    def test_b(shared): pass
    def test_c(shared): pass
    def test_d(shared): pass
"""


def test_collect_cuts_on_markers_and_registers_chunk_ids_with_shared_needs(pytester, monkeypatch, capsys):
    """S1 at collect(): a differing aira_mem cuts; a chunk id carries its members'
    shared need/cpu/time, never appears as a nodeid, and the run-start line says so."""
    monkeypatch.setenv(_BATCH, "10")
    items = pytester.getitems("""
        import pytest

        def test_a(): pass
        def test_b(): pass

        @pytest.mark.aira_mem("1G")
        def test_c(): pass

        @pytest.mark.aira_failfast
        def test_d(): pass
        def test_e(): pass
    """)
    sup = Supervisor()
    sup.collect(items)
    ids = [item.nodeid for item in items]
    assert len(sup._chunks) == 1
    (chunk_id, members), = sup._chunks.items()
    assert members == ids[:2]
    assert list(sup.queue) == [chunk_id, ids[2], ids[3], ids[4]]
    assert sup._need_for(chunk_id) == sup._need_for(ids[0])
    assert sup._cpu_need_for(chunk_id) == sup._cpu_need_for(ids[0])
    assert sup._time_for(chunk_id) == sup._time_for(ids[0])
    assert chunk_id not in sup.items_by_nodeid and chunk_id.startswith("\x01")
    assert "aitest: batching: 5 tests in 4 chunks, cap 10 (AIRA_AITEST_BATCH_MAX_TESTS)" in capsys.readouterr().out


@pytest.mark.parametrize("marker, need_reader, value", [
    ("aira_cpu(2)", "_cpu_need_for", 2),
    ("aira_time(5)", "_time_for", 10),   # summed over the pair (AIRA-432)
])
def test_collect_cuts_where_only_the_cpu_or_time_mark_changes(pytester, monkeypatch, marker, need_reader, value):
    """S1 at collect(): two pairs in one module that differ ONLY in aira_cpu (or only in
    aira_time) are two chunks, and the second chunk carries its members' mark (cpu) or
    their sum (time). A chunk's reservation is its head's, so a merged chunk would run a 2-core member under a 1-core
    reservation. Mutant: cpu (or time) replaced by a constant in collect()'s cut key."""
    monkeypatch.setenv(_BATCH, "10")
    items = pytester.getitems("""
        import pytest

        def test_a(): pass
        def test_b(): pass

        @pytest.mark.%s
        def test_c(): pass

        @pytest.mark.%s
        def test_d(): pass
    """ % (marker, marker))
    sup = Supervisor()
    sup.collect(items)
    ids = [item.nodeid for item in items]
    assert list(sup._chunks.values()) == [ids[:2], ids[2:]]
    first, second = list(sup.queue)
    assert getattr(sup, need_reader)(first) == 1
    assert getattr(sup, need_reader)(second) == value


def _cases(name, count, mark=None):
    """One parametrised test of `count` cases; its cases are neighbours, so they batch."""
    return (["@pytest.mark.%s" % mark] if mark else []) + [
        "@pytest.mark.parametrize('n', range(%d))" % count, "def %s(n): pass" % name, ""]


@pytest.mark.parametrize("cap, source, expected", [
    # 36 cases marked 20, cut 20 + 16: worth 400 and 320, so both start before a 300.
    (20, _cases("test_lone", 1, "aira_time(300)") + _cases("test_many", 36, "aira_time(20)"),
     [("test_many", 20, 400), ("test_many", 16, 320), ("test_lone", 1, 300)]),
    # a 20-case batch marked 26 starts before one test marked 60.
    (20, _cases("test_lone", 1, "aira_time(60)") + _cases("test_many", 20, "aira_time(26)"),
     [("test_many", 20, 520), ("test_lone", 1, 60)]),
    # 23 unmarked cases declare no time: the batch keeps the default cost and its place
    # in the queue, so it does not pass the fail-fast test collected before it.
    (23, _cases("test_ff", 1, "aira_failfast") + _cases("test_many", 23),
     [("test_ff", 1, 1), ("test_many", 23, 1)]),
    # fail-fast tests and single-member chunks keep their own cost.
    (20, _cases("test_ff", 2, "aira_failfast") + _cases("test_one", 1, "aira_time(7)"),
     [("test_one", 1, 7), ("test_ff", 1, 1), ("test_ff", 1, 1)]),
])
def test_a_batch_is_picked_by_the_sum_of_its_members_declared_time_costs(pytester, monkeypatch, cap, source, expected):
    """AIRA-432: a batch holds one worker for all its members, so it ranks by the sum of
    the costs they declare. Mutants: the chunk takes its head's cost (it then starts after
    the longer single); the default cost added up too (the batch passes the fail-fast test)."""
    monkeypatch.setenv(_BATCH, str(cap))
    monkeypatch.delenv("AIRA_AITEST_WORKER_MAX_TESTS", raising=False)
    sup = Supervisor()
    sup.collect(pytester.getitems("\n".join(["import pytest", ""] + source)))
    picked = []
    while sup.queue:
        entry = sup._largest_fitting(1 << 40, 64, pop=True)
        members = sup._members(entry)
        picked.append((members[0].split("::")[1].split("[")[0], len(members), sup._time_for(entry)))
    assert picked == expected


def _idle_worker(sup):
    """A fake idle worker: dispatch lines can be read back, results fed in."""
    result_read, result_write = os.pipe()
    os.set_blocking(result_read, False)
    dispatch_read, dispatch_write = os.pipe()
    os.set_blocking(dispatch_read, False)
    pid = 999100 + len(sup.workers) + len(sup.results) * 7
    while pid in sup.workers:
        pid += 1
    state = {
        "result_fd": result_read, "read_buffer": b"", "result_eof": False,
        "in_flight": None, "dispatch_write": os.fdopen(dispatch_write, "w"),
        "admit_process": None, "grant": None, "reservation": None,
        "pending_events": [], "start_wall_us": None,
    }
    sup.workers[pid] = state
    return SimpleNamespace(pid=pid, state=state, dispatch_read=dispatch_read, result_write=result_write)


def _dispatched(worker):
    try:
        return os.read(worker.dispatch_read, 1 << 16).decode("utf-8")
    except BlockingIOError:
        return ""


def _send(sup, worker, *lines, eof=False):
    for line in lines:
        os.write(worker.result_write, (line + "\n").encode("utf-8"))
    if eof:
        os.close(worker.result_write)
    sup._drain_worker(worker.pid, worker.state)


def _batched_sup(pytester, monkeypatch, cap, source=_FOUR_SHARERS, config=False):
    monkeypatch.setenv(_BATCH, str(cap))
    monkeypatch.delenv("AIRA_AITEST_WORKER_MAX_TESTS", raising=False)
    items = pytester.getitems(source)
    sup = Supervisor(config=items[0].config if config else None)
    sup.collect(items)
    replaced = []
    monkeypatch.setattr(sup, "_replace_worker", lambda: replaced.append(True))
    return sup, [item.nodeid for item in items], replaced


def test_an_exported_batch_cap_never_reaches_a_test(pytester, monkeypatch):
    """conftest.py's autouse scrub: a pytest run with AIRA_AITEST_BATCH_MAX_TESTS
    exported sees it unset inside every test, so aira's own suite is hermetic to an
    A/B shell. Mutant: the scrub removed (the inner test sees "10")."""
    import pathlib

    monkeypatch.setenv(_BATCH, "10")
    pytester.makeconftest(pathlib.Path(__file__).with_name("conftest.py").read_text())
    pytester.makepyfile("""
        import os

        def test_sees_no_cap():
            assert os.environ.get("AIRA_AITEST_BATCH_MAX_TESTS") is None
    """)
    pytester.runpytest().assert_outcomes(passed=1)


@pytest.mark.parametrize("raw", ["1"])
def test_batching_off_keeps_the_queue_and_the_wire_byte_identical(pytester, monkeypatch, capsys, raw):
    """S2, default byte-identity. Unset or 1: the queue is exactly the nodeid list,
    no chunk exists, no batching line prints, and every dispatch line is a bare
    nodeid. The queue is built without the cutter at all. Mutants: a JSON chunk line
    always (even for one item); cap 1 routed through _cut_chunks."""
    if raw is None:
        monkeypatch.delenv(_BATCH, raising=False)
    else:
        monkeypatch.setenv(_BATCH, raw)
    items = pytester.getitems(_FOUR_SHARERS)
    ids = [item.nodeid for item in items]

    def no_cutter(*_args):
        raise AssertionError("batching off must not cut")

    monkeypatch.setattr(supervisor_module, "_cut_chunks", no_cutter)
    sup = Supervisor()
    sup.collect(items)
    assert list(sup.queue) == ids
    assert sup._chunks == {}
    assert sup._chunk_lengths_cut == collections.Counter({1: 4})
    assert set(sup.reservation_need) == set(ids) == set(sup.cpu_need) == set(sup.time_cost)
    assert "aitest: batching" not in capsys.readouterr().out
    monkeypatch.setattr(sup, "_replace_worker", lambda: None)
    sent = []
    worker = _idle_worker(sup)
    for nodeid in ids:
        sup._dispatch_to_idle_workers()
        sent.append(_dispatched(worker))
        _send(sup, worker, "%s passed" % nodeid)
    os.close(worker.dispatch_read)
    assert sent == [nodeid + "\n" for nodeid in ids]
    assert sup.attempts == {nodeid: 1 for nodeid in ids}


def test_chunk_attempts_are_charged_on_promotion_not_pop(pytester, monkeypatch):
    """S3. Dispatching [a,b,c] charges a only; a's result promotes and charges b;
    c is never charged while unstarted. Mutant: charge every member at pop."""
    sup, ids, _replaced = _batched_sup(pytester, monkeypatch, 3, source=_FOUR_SHARERS.replace("    def test_d(shared): pass\n", ""))
    a, b, c = ids
    worker = _idle_worker(sup)
    sup._dispatch_to_idle_workers()
    assert _dispatched(worker) == _CHUNK_LINE_PREFIX + json.dumps([a, b, c]) + "\n"
    assert sup.attempts == {a: 1}
    assert worker.state["in_flight"] == a
    _send(sup, worker, "%s passed __dispatch_wait_us__=5" % a)
    assert sup.attempts == {a: 1, b: 1}
    assert worker.state["in_flight"] == b and list(worker.state["rest"]) == [c]


def test_a_crash_mid_chunk_requeues_the_rest_as_uncharged_singles(pytester, monkeypatch):
    """S4. Crash while b (item 2 of [a,b,c,d]) is in flight: the queue head reads
    [b, c, d], all bare nodeids, b at 1 attempt and c, d at 0; a's result stands. A
    second crash on b makes b unevaluated and c still runs. Mutants: rest requeued as
    a chunk, charged, or dropped."""
    sup, ids, _replaced = _batched_sup(pytester, monkeypatch, 4)
    a, b, c, d = ids
    worker = _idle_worker(sup)
    sup._dispatch_to_idle_workers()
    _send(sup, worker, "%s passed" % a)
    _send(sup, worker, eof=True)
    assert list(sup.queue) == [b, c, d]
    assert sup.attempts == {a: 1, b: 1}
    assert sup.results == {a: "passed"}

    retry = _idle_worker(sup)
    sup._dispatch_to_idle_workers()
    assert _dispatched(retry) == b + "\n"
    _send(sup, retry, eof=True)
    assert sup.results[b] == "unevaluated"
    last = _idle_worker(sup)
    sup._dispatch_to_idle_workers()
    assert _dispatched(last) == c + "\n"
    _send(sup, last, "%s passed" % c)
    assert sup.results == {a: "passed", b: "unevaluated", c: "passed"}
    assert sup.attempts == {a: 1, b: 2, c: 1}
    assert list(sup.queue) == [d]
    assert sup._unstarted_requeued == 2


def test_a_recycle_mid_chunk_requeues_the_rest_as_one_chunk_reusing_its_id(pytester, monkeypatch):
    """S5. [a,b,c,d] with the recycle suffix on b: the queue head is ONE entry, the
    same chunk id now mapping to [c, d], both uncharged; the worker retired and a
    replacement was requested. A recycle on c instead requeues the bare d. Mutant:
    rest requeued as singles."""
    sup, ids, replaced = _batched_sup(pytester, monkeypatch, 4)
    a, b, c, d = ids
    (chunk_id,) = sup._chunks
    worker = _idle_worker(sup)
    sup._dispatch_to_idle_workers()
    _send(sup, worker, "%s passed" % a, "%s passed __recycle_next__" % b)
    assert list(sup.queue) == [chunk_id]
    assert sup._chunks[chunk_id] == [c, d]
    assert sup.attempts == {a: 1, b: 1}
    assert worker.pid not in sup.workers and replaced == [True]
    assert sup._unstarted_requeued == 2

    again = _idle_worker(sup)
    sup._dispatch_to_idle_workers()
    assert _dispatched(again) == _CHUNK_LINE_PREFIX + json.dumps([c, d]) + "\n"
    _send(sup, again, "%s passed __recycle_next__" % c)
    assert list(sup.queue) == [d]
    assert sup.attempts == {a: 1, b: 1, c: 1}


def test_the_requeued_rest_of_a_recycled_batch_ranks_by_what_is_left(pytester, monkeypatch):
    """AIRA-432. Four tests marked 5, recycled after the second: the rest costs 10, so an
    aira_time(12) test starts first. Mutant: the rest keeps the whole chunk's 20."""
    sup, ids, _replaced = _batched_sup(pytester, monkeypatch, 4, source="\n".join(
        ["import pytest", ""] + _cases("test_many", 4, "aira_time(5)") + _cases("test_lone", 1, "aira_time(12)")))
    (chunk_id,) = sup._chunks
    worker = _idle_worker(sup)
    sup._dispatch_to_idle_workers()
    _send(sup, worker, "%s passed" % ids[0], "%s passed __recycle_next__" % ids[1])
    assert sup._chunks[chunk_id] == ids[2:4]
    assert [sup._largest_fitting(1 << 40, 64, pop=True) for _ in range(2)] == [ids[4], chunk_id]


def _crash_line_count(err):
    return err.count("of a chunk (")


def test_a_mid_chunk_loss_says_so_before_the_retry_and_counts_it(pytester, monkeypatch, capsys):
    """S6. A crash while b (item 2) is in flight writes exactly one stderr line --
    worker, "item 2 of a chunk", b's nodeid -- before the retry, not containing the
    death reason's "the one retry"; the pool summary's mid-chunk count is 1 after b's
    retry passes. Mutants: the clause only on the death reason (no line, since the
    retry passes); _describe_worker_death's text embedded."""
    sup, ids, _replaced = _batched_sup(pytester, monkeypatch, 3, source=_FOUR_SHARERS.replace("    def test_d(shared): pass\n", ""))
    a, b, c = ids
    worker = _idle_worker(sup)
    sup._dispatch_to_idle_workers()
    _send(sup, worker, "%s passed" % a)
    capsys.readouterr()
    _send(sup, worker, eof=True)
    err = capsys.readouterr().err
    assert _crash_line_count(err) == 1, err
    assert (
        "aira aitest: worker %d was lost while running item 2 of a chunk (%s); "
        "1 earlier item had run with shared fixtures alive; retrying it alone" % (worker.pid, b)
    ) in err
    assert "the one retry" not in err
    retry = _idle_worker(sup)
    sup._dispatch_to_idle_workers()
    _send(sup, retry, "%s passed" % b)
    assert sup.results[b] == "passed"
    fields = sup._pool_summary_fields(lambda value: value)
    assert fields["mid_chunk_crashes"] == 1 and fields["worker_crashes"] == 1
    assert _crash_line_count(capsys.readouterr().err) == 0


def test_a_mid_chunk_loss_after_a_fail_fast_trip_does_not_promise_a_retry(pytester, monkeypatch, capsys):
    """AIRA-376. A mid-chunk loss serviced after a fail-fast leg tripped in the same
    drain pass: the pool is about to be aborted, so the line says the member is not
    retried and names the trip, never "retrying it alone". Mutant: the old fixed
    "retrying it alone" ending."""
    sup, ids, _replaced = _batched_sup(pytester, monkeypatch, 3, source=_FOUR_SHARERS.replace("    def test_d(shared): pass\n", ""))
    a, b, _c = ids
    worker = _idle_worker(sup)
    sup._dispatch_to_idle_workers()
    _send(sup, worker, "%s passed" % a)
    capsys.readouterr()
    sup.failfast_triggered = "tests/test_marked.py::test_leg"
    _send(sup, worker, eof=True)
    err = capsys.readouterr().err
    assert _crash_line_count(err) == 1, err
    assert (
        "aira aitest: worker %d was lost while running item 2 of a chunk (%s); "
        "1 earlier item had run with shared fixtures alive; not retrying it: the fail-fast "
        "abort (tripped by tests/test_marked.py::test_leg) stops the pool" % (worker.pid, b)
    ) in err, err
    assert "retrying it alone" not in err


def test_no_mid_chunk_line_for_a_crash_on_item_one_or_an_idle_worker(pytester, monkeypatch, capsys):
    """S6, the negative cases: a crash on item 1 of a chunk, and a worker that dies
    idle after its chunk completed, print no line and count nothing. Mutant:
    chunk_pos not reset when in_flight is cleared (the idle death then prints)."""
    sup, ids, _replaced = _batched_sup(pytester, monkeypatch, 2, source=_FOUR_SHARERS)
    a, b, c, d = ids
    first = _idle_worker(sup)
    sup._dispatch_to_idle_workers()
    _send(sup, first, "%s passed" % a, "%s passed" % b)
    assert first.state["in_flight"] is None
    _send(sup, first, eof=True)  # idle death after a completed chunk
    second = _idle_worker(sup)
    sup._dispatch_to_idle_workers()
    assert second.state["in_flight"] == c
    _send(sup, second, eof=True)  # crash on item 1
    err = capsys.readouterr().err
    assert _crash_line_count(err) == 0, err
    assert sup._mid_chunk_crashes == 0 and sup._worker_crashes == 2
    assert list(sup.queue) == [c, d]


def test_exceeds_ceiling_on_a_chunk_marks_every_member_and_never_leaks_the_id(pytester, monkeypatch):
    """S7. The empty-pool bootstrap refuses a chunk id as exceeds-ceiling: every
    member is unevaluated with the ceiling reason, and no chunk id appears in results
    or in any synthesized report."""
    sup, ids, _replaced = _batched_sup(pytester, monkeypatch, 4, config=True)

    def refuse(*_args, **_kwargs):
        exc = WorkerAdmitRequestInvalid("worker-admit state=denied class=request-invalid reason=exceeds-ceiling")
        exc.reason = supervisor_module.WORKER_ADMIT_REASON_EXCEEDS_CEILING
        raise exc

    monkeypatch.setattr(sup, "_wait_for_admission_or_disable", refuse)
    sup._bootstrap_from_empty_pool()
    assert list(sup.queue) == []
    assert sup.results == {nodeid: "unevaluated" for nodeid in ids}
    assert all("exceeds the slice ceiling" in sup._unevaluated_reasons[n] for n in ids)
    with _replay_spy(sup.config) as spy:
        sup._synthesize_unevaluated_reports()
    assert sorted(r.nodeid for r in spy.reports) == sorted(ids)
    assert not any("\x01" in key for key in list(sup.results) + list(sup._unevaluated_reasons))


def test_fail_queue_terminal_expands_a_chunk_into_its_members(pytester, monkeypatch, capsys):
    """S8."""
    sup, ids, _replaced = _batched_sup(pytester, monkeypatch, 4)
    sup._fail_queue_terminal("worker-admit state=denied class=contract-violation reason=x")
    assert sup.results == {nodeid: "unevaluated" for nodeid in ids}
    assert all(sup._unevaluated_reasons[n].endswith("reason=x") for n in ids)
    assert not any("\x01" in key for key in sup.results)


def test_a_fail_fast_abort_names_the_unstarted_rest_of_another_workers_chunk(pytester, monkeypatch):
    """S9. A fail-fast leg trips while another worker is mid-chunk: its in-flight
    member is "killed by the fail-fast abort", its unstarted rest "not started"."""
    monkeypatch.setenv(_BATCH, "3")
    items = pytester.getitems("""
        import pytest

        @pytest.mark.aira_failfast
        def test_leg(): pass

        def test_a(): pass
        def test_b(): pass
        def test_c(): pass
    """)
    leg, a, b, c = [item.nodeid for item in items]
    sup = Supervisor()
    sup.collect(items)
    monkeypatch.setattr(sup, "_replace_worker", lambda: None)
    monkeypatch.setattr(os, "kill", lambda pid, sig: None)  # fake pids: never signal anything real
    leg_worker = _idle_worker(sup)
    chunk_worker = _idle_worker(sup)
    sup._dispatch_to_idle_workers()
    assert leg_worker.state["in_flight"] == leg
    assert chunk_worker.state["in_flight"] == a
    _send(sup, leg_worker, "%s failed" % leg)
    assert sup.failfast_triggered == leg
    sup._abort_pool()
    assert sup._unevaluated_reasons[a] == "killed by the fail-fast abort (tripped by %s)" % leg
    for member in (b, c):
        assert sup._unevaluated_reasons[member] == (
            "no result before the fail-fast abort (tripped by %s) stopped the pool" % leg
        )
    # The leg's unit ran 1; the killed chunk returned no result, so it counts as 0.
    # Mutant: the abort leaves the killed unit out of the run-length histogram.
    assert sup._chunk_lengths_run == collections.Counter({1: 1, 0: 1})


def test_a_chunk_with_a_space_in_a_parametrised_nodeid_round_trips(pytester, monkeypatch):
    """S10. The supervisor's chunk line, fed to a real worker loop, names every member
    exactly, spaces included. Mutant: a space-split wire."""
    sup, ids, _replaced = _batched_sup(pytester, monkeypatch, 5, source="""
        import pytest

        @pytest.mark.parametrize("value", ["a b", "c  d", "plain"])
        def test_param(value): pass
    """)
    assert any(" " in nodeid for nodeid in ids)
    worker = _idle_worker(sup)
    sup._dispatch_to_idle_workers()
    line = _dispatched(worker)
    pipe_out = io.StringIO()
    run_worker_loop(None, sup.items_by_nodeid, io.StringIO(line + "__stop__\n"), pipe_out)
    result_lines = [l for l in pipe_out.getvalue().splitlines() if not l.startswith(_EVENT_LINE_PREFIX)]
    _send(sup, worker, *result_lines)
    assert sup.results == {nodeid: "passed" for nodeid in ids}


def test_only_a_chunk_head_carries_a_dispatch_wait_measurement(pytester, monkeypatch):
    """S11. Members 2..n carry no wait token, so the summary reads "measured on 1 of 3"."""
    sup, ids, _replaced = _batched_sup(pytester, monkeypatch, 3, source=_FOUR_SHARERS.replace("    def test_d(shared): pass\n", ""))
    a, b, c = ids
    worker = _idle_worker(sup)
    sup._dispatch_to_idle_workers()
    _send(sup, worker, "%s passed __dispatch_wait_us__=7" % a, "%s passed" % b, "%s passed" % c)
    assert sup._dispatches_measured == 1 and sup._tests_completed == 3
    assert "(measured on 1 of 3 tests)" in sup.pool_summary()
    assert sup._chunk_lengths_run == collections.Counter({3: 1})


def test_the_run_length_histogram_counts_singles_and_crashed_units(pytester, monkeypatch):
    """Spec 8: the run lengths actually executed, one entry per dispatched unit, chunk or
    single: [a,b,c] runs whole (3), the single d is lost before its result (0 ran),
    and d's retry runs alone (1). At cap 1 every test is a unit of 1. Mutant: count
    only units that carry a chunk id (singles and single retries vanish)."""
    sup, ids, _replaced = _batched_sup(pytester, monkeypatch, 3)
    a, b, c, d = ids
    assert list(sup._chunks.values()) == [[a, b, c]]
    worker = _idle_worker(sup)
    sup._dispatch_to_idle_workers()
    _send(sup, worker, "%s passed" % a, "%s passed" % b, "%s passed" % c)
    sup._dispatch_to_idle_workers()
    assert worker.state["in_flight"] == d
    _send(sup, worker, eof=True)
    retry = _idle_worker(sup)
    sup._dispatch_to_idle_workers()
    _send(sup, retry, "%s passed" % d)
    assert sup.results == {n: "passed" for n in ids}
    assert sup._chunk_lengths_run == collections.Counter({3: 1, 0: 1, 1: 1})

    off, ids, _replaced = _batched_sup(pytester, monkeypatch, 1)
    worker = _idle_worker(off)
    for nodeid in ids:
        off._dispatch_to_idle_workers()
        _send(off, worker, "%s passed" % nodeid)
    os.close(worker.dispatch_read)
    assert off._chunk_lengths_run == collections.Counter({1: 4})


def _oom_group_kills_reported(tmp_path, monkeypatch, grants):
    """Retire one worker per grant through the real _retire_worker, emit the
    measurement report, and return its oom_group_kills field."""
    measure = tmp_path / ("measure-%d" % len(list(tmp_path.glob("measure-*"))))
    monkeypatch.setenv("AIRA_AITEST_MEASURE_DIR", str(measure))
    sup = Supervisor()
    for index, grant in enumerate(grants):
        pid = 999930 + index
        dispatch_read, state = _retirable_state(tmp_path)
        state["grant"] = grant
        sup.workers[pid] = state
        sup._retire_worker(pid, state)
        os.close(dispatch_read)
    sup._emit_measurement_report()
    with open(str(measure / ("pool-report-%d.json" % os.getpid())), encoding="utf-8") as handle:
        return json.load(handle)["oom_group_kills"]


def test_the_oom_group_kill_count_is_unevaluated_unless_every_worker_settled_it(tmp_path, monkeypatch):
    """Spec 8's OOM count feeds the default-flip rule (spec 9), so a worker whose
    memory.events could not settle it -- no scope (ledger-only ci-shim grant), no grant
    (daemon-down fallback), or an unreadable file -- makes the count "unevaluated",
    never a fabricated 0. Mutants: the increment deleted (the counted kill reads 0);
    the unsettled flag never set (the scope-less pools read 0)."""
    def scoped(name, kill):
        return {"scope": str(_worker_scope(tmp_path, name, peak=1024, oom_group_kill=kill)),
                "memory_max": "104857600", "worker_id": "1"}

    assert _oom_group_kills_reported(tmp_path, monkeypatch, [scoped("k1", 1), scoped("k0", 0)]) == 1
    assert _oom_group_kills_reported(tmp_path, monkeypatch, [scoped("z0", 0)]) == 0
    assert _oom_group_kills_reported(
        tmp_path, monkeypatch, [scoped("s0", 0), {"scope": "", "memory_max": "104857600", "worker_id": "2"}]
    ) == "unevaluated"
    assert _oom_group_kills_reported(tmp_path, monkeypatch, [scoped("f0", 0), None]) == "unevaluated"
    unreadable = {"scope": str(_worker_scope(tmp_path, "no-events", peak=1024)), "memory_max": "104857600"}
    assert _oom_group_kills_reported(tmp_path, monkeypatch, [scoped("u1", 1), unreadable]) == "unevaluated"


# --- end to end, real forked workers ------------------------------------------------

def _stub_admission(tmp_path, monkeypatch):
    outer = tmp_path / "outer"
    outer.mkdir()
    admit = _write_stub(tmp_path / "worker-admit", f"""
import os, sys
scope = os.path.join({str(outer)!r}, "worker-scope-%d" % os.getpid())
os.makedirs(scope, exist_ok=True)
print("aira-worker-admit state=granted class=granted containment=enforced scope=%s worker_id=%d memory_max=104857600" % (scope, os.getpid()))
sys.stdout.flush()
sys.stdin.buffer.read()
""")
    monkeypatch.setenv("AIRA_AITEST_OUTER_SCOPE", str(outer))
    monkeypatch.setenv("AIRA_AITEST_ADMISSION", "cgroup-sub-scope")
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", admit)
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")


def _counting_module(tmp_path, count):
    log = tmp_path / "events.log"
    body = f"""
        import os
        import pytest

        LOG = {str(log)!r}

        def _note(kind, name):
            with open(LOG, "a") as handle:
                handle.write("%s %s %d\\n" % (kind, name, os.getpid()))

        @pytest.fixture(scope="module")
        def shared():
            _note("setup", "module")
            yield
    """
    for index in range(1, count + 1):
        body += f"""
        def test_m{index}(shared, request):
            _note("ran", request.node.name)
            # The attempt's own mark, carried in its reports (and JUnit properties).
            request.node.user_properties.append(("ran_pid", os.getpid()))
    """
    return log, body


def _events(log):
    return [line.split() for line in log.read_text().splitlines()]


@pytest.mark.parametrize("cap, setups", [("5", 2), ("1", 10)])
def test_real_workers_set_a_module_fixture_up_once_per_chunk(tmp_path, monkeypatch, pytester, cap, setups):
    """E1. A 10-test module with a module fixture: cap 5 sets it up twice, cap 1 ten
    times. Mutant: the worker ignores nextitem."""
    _stub_admission(tmp_path, monkeypatch)
    monkeypatch.setenv(_BATCH, cap)
    monkeypatch.delenv("AIRA_AITEST_WORKER_MAX_TESTS", raising=False)
    log, body = _counting_module(tmp_path, 10)
    items = pytester.getitems(body)
    sup = Supervisor()
    sup.collect(items)
    results = sup.run(estimated_bytes=100 * (1 << 20), worker_count=2)
    assert results == {item.nodeid: "passed" for item in items}
    assert sum(1 for kind, *_ in _events(log) if kind == "setup") == setups


def test_a_real_worker_lost_mid_chunk_reruns_only_the_lost_member_and_replays_each_once(tmp_path, monkeypatch, pytester, capsys):
    """E4. One worker, a chunk of 5 whose member 3 dies on its first run AFTER its
    event lines reached the supervisor (the test-only _fault_after_events seam), so
    m3's events sit staged with no result to confirm them. Every nodeid ends with one
    passing result; m1, m2, m4, m5 ran once and m3 twice; attempts are
    {m1:1, m2:1, m3:2, m4:1, m5:1}; the replayed reports (what junitxml receives)
    hold exactly one testcase's worth per nodeid, m3's from its retry only; the S6
    line appears. Each attempt marks its reports with its pid, so m3's replayed reports
    and its JUnit testcase must carry the retry's mark. Mutants: staged events replayed
    on arrival or on crash (m3 twice); promotion off by one; rest dropped; m1/m2
    replayed twice; m3's staged first-attempt reports replayed in place of its retry's
    (right count, wrong attempt)."""
    _stub_admission(tmp_path, monkeypatch)
    monkeypatch.setenv(_BATCH, "5")
    monkeypatch.delenv("AIRA_AITEST_WORKER_MAX_TESTS", raising=False)
    log, body = _counting_module(tmp_path, 5)
    body += """
        def test_zz_marker_holder():
            pass
    """
    items = pytester.getitems(body)[:5]
    ids = [item.nodeid for item in items]
    m3 = ids[2]
    marker = tmp_path / "m3-died-once"

    def fault(nodeid):
        if nodeid == m3 and not marker.exists():
            marker.write_text("1")
            os._exit(137)

    monkeypatch.setattr(worker_module, "_fault_after_events", fault)
    measure = tmp_path / "e4-measure"
    monkeypatch.setenv("AIRA_AITEST_MEASURE_DIR", str(measure))
    config = items[0].config
    sup = Supervisor(config=config)
    sup.collect(items)
    # The precondition, asserted rather than assumed: when m3's loss is handled, its
    # event lines are already staged with no result to confirm them.
    staged_at_loss = []
    real_handle_worker_exit = sup._handle_worker_exit

    def handle_worker_exit(pid, state):
        staged_at_loss.append((state["in_flight"], len(state["pending_events"])))
        return real_handle_worker_exit(pid, state)

    monkeypatch.setattr(sup, "_handle_worker_exit", handle_worker_exit)
    # A real junitxml plugin on the same hooks, so the XML itself is checked too.
    junit_path = tmp_path / "junit.xml"
    junit = LogXML(str(junit_path), None)
    config.pluginmanager.register(junit, name="aitest-e4-junit")
    junit.pytest_sessionstart()
    try:
        with _replay_spy(config) as spy:
            results = sup.run(estimated_bytes=100 * (1 << 20), worker_count=1)
        junit.pytest_sessionfinish()
    finally:
        config.pluginmanager.unregister(junit)
    assert results == {nodeid: "passed" for nodeid in ids}
    ran = collections.Counter(name for kind, name, _pid in _events(log) if kind == "ran")
    assert ran == {"test_m1": 1, "test_m2": 1, "test_m3": 2, "test_m4": 1, "test_m5": 1}
    assert sup.attempts == {ids[0]: 1, ids[1]: 1, m3: 2, ids[3]: 1, ids[4]: 1}
    per_node = collections.Counter((r.nodeid, r.when) for r in spy.reports)
    assert per_node == {(n, w): 1 for n in ids for w in ("setup", "call", "teardown")}
    assert collections.Counter(n for n, _loc in spy.logstarts) == {n: 1 for n in ids}
    m3_pids = [pid for kind, name, pid in _events(log) if kind == "ran" and name == "test_m3"]
    assert len(set(m3_pids)) == 2, "m3's retry ran in a fresh worker"
    # Provenance, not just cardinality: each attempt marks its reports with its own
    # pid, so m3's replayed reports and its JUnit testcase must carry the RETRY's pid
    # (the log's second m3 line) and never the lost first attempt's.
    first_pid, retry_pid = int(m3_pids[0]), int(m3_pids[1])
    m3_marks = {
        r.when: [value for name, value in r.user_properties if name == "ran_pid"]
        for r in spy.reports if r.nodeid == m3
    }
    assert m3_marks == {"setup": [], "call": [retry_pid], "teardown": [retry_pid]}, (first_pid, m3_marks)
    cases = {case.get("name"): case for case in ET.parse(str(junit_path)).getroot().iter("testcase")}
    assert sorted(cases) == ["test_m%d" % i for i in range(1, 6)]
    m3_props = [(p.get("name"), p.get("value")) for p in cases["test_m3"].iter("property")]
    assert m3_props == [("ran_pid", str(retry_pid))], (first_pid, m3_props)
    err = capsys.readouterr().err
    assert "was lost while running item 3 of a chunk (%s)" % m3 in err, err
    assert [(nodeid, staged > 0) for nodeid, staged in staged_at_loss] == [(m3, True)], staged_at_loss
    report = _pool_report(measure)
    assert report["batch_cap"] == 5
    assert report["chunk_lengths_cut"] == {"5": 1}
    # The chunk ran 2 before the loss; m3's retry and the requeued m4, m5 ran alone.
    assert report["chunk_lengths_run"] == {"1": 3, "2": 1}
    _assert_batching_report_honest(report)


def _pool_report(measure):
    (path,) = list(measure.glob("pool-report-*.json"))
    with open(str(path), encoding="utf-8") as handle:
        return json.load(handle)


def _assert_batching_report_honest(report):
    """drain_s is a real reading; the stub's worker scopes are plain directories with no
    memory.events, so the OOM count cannot be established and must not read 0."""
    assert isinstance(report["drain_s"], (int, float)) and report["drain_s"] >= 0, report["drain_s"]
    # Indexed, not .get(): a report missing the key must fail, not read unevaluated.
    assert report["oom_group_kills"] == "unevaluated", report["oom_group_kills"]


def test_a_real_count_recycle_mid_chunk_requeues_the_rest_as_one_chunk(tmp_path, monkeypatch, pytester):
    """E5. AIRA_AITEST_WORKER_MAX_TESTS=4, cap 3, six tests in one module, so chunks
    [1,2,3] and [4,5,6]: six passes, each run once, no worker runs more than 4 tests,
    and the module fixture is set up 3 times (chunk A; test 4 alone as the tripping
    member; [5,6] requeued as one chunk). Mutants: rest requeued as singles (4
    setups); member 1 not pre-checked (a worker runs 5)."""
    _stub_admission(tmp_path, monkeypatch)
    monkeypatch.setenv(_BATCH, "3")
    monkeypatch.setenv("AIRA_AITEST_WORKER_MAX_TESTS", "4")
    log, body = _counting_module(tmp_path, 6)
    measure = tmp_path / "e5-measure"
    monkeypatch.setenv("AIRA_AITEST_MEASURE_DIR", str(measure))
    items = pytester.getitems(body)
    sup = Supervisor()
    sup.collect(items)
    assert [len(m) for m in sup._chunks.values()] == [3, 3]
    results = sup.run(estimated_bytes=100 * (1 << 20), worker_count=1)
    assert results == {item.nodeid: "passed" for item in items}
    events = _events(log)
    ran = collections.Counter(name for kind, name, _pid in events if kind == "ran")
    assert ran == {"test_m%d" % i: 1 for i in range(1, 7)}
    per_pid = collections.Counter(pid for kind, _name, pid in events if kind == "ran")
    assert max(per_pid.values()) <= 4, per_pid
    assert sum(1 for kind, *_ in events if kind == "setup") == 3
    report = _pool_report(measure)
    assert report["batch_cap"] == 3
    assert report["chunk_lengths_cut"] == {"3": 2}
    # Chunk A whole; test 4 alone as the tripping member; [5, 6] requeued as one.
    assert report["chunk_lengths_run"] == {"1": 1, "2": 1, "3": 1}
    _assert_batching_report_honest(report)


def test_a_fresh_measurement_directory_keeps_every_workers_fixture_and_memory_samples(tmp_path, monkeypatch, pytester):
    """AIRA_AITEST_MEASURE_DIR naming a directory that does not exist yet: the
    supervisor creates it before forking, so the workers' fixture-setup and memory
    TSVs are written (their recorders swallow a missing directory silently). Daemon-
    less fallback pool, real forked workers, batching off: three module setups and
    three memory rows. Mutant: the pre-fork creation removed (no TSV at all)."""
    monkeypatch.delenv("AIRA_AITEST_OUTER_SCOPE", raising=False)
    monkeypatch.setenv("AIRA_AITEST_MAX_WORKERS_FALLBACK", "2")
    monkeypatch.setenv("AIRA_AITEST_BATCH_MAX_TESTS", "1")
    measure = tmp_path / "not" / "yet" / "there"
    monkeypatch.setenv("AIRA_AITEST_MEASURE_DIR", str(measure))
    _log, body = _counting_module(tmp_path, 3)
    items = pytester.getitems(body)
    sup = Supervisor()
    sup.collect(items)
    results = sup.run(estimated_bytes=1 << 20, worker_count=2)
    assert results == {item.nodeid: "passed" for item in items}
    fixture_rows = [
        line.split("\t")
        for path in measure.glob("fixture-setup-*.tsv")
        for line in path.read_text().splitlines()
    ]
    assert sum(1 for row in fixture_rows if row[1] == "shared") == 3, fixture_rows
    memory_rows = [
        line for path in measure.glob("worker-*.tsv") for line in path.read_text().splitlines()
    ]
    assert len(memory_rows) == 3, memory_rows


def test_a_worker_lost_while_alive_is_killed_before_the_reap_wait(tmp_path, monkeypatch):
    """A worker can be lost while still running (an invalid report batch, a mid-chunk
    loss): _handle_worker_exit SIGKILLs it through its pidfd before retiring it, so
    the single-threaded supervisor does not wait out the reap timeout while the
    worker runs on. Mutant: no kill (the handler takes the full 30 s timeout)."""
    monkeypatch.setenv("AIRA_AITEST_REAP_TIMEOUT", "30")
    pid = os.fork()
    if pid == 0:  # a live worker busy in a long test
        try:
            time.sleep(60)
        finally:
            os._exit(0)
    sup = Supervisor()
    monkeypatch.setattr(sup, "_replace_worker", lambda: None)
    dispatch_read, state = _retirable_state(tmp_path)
    state["grant"] = None
    state["in_flight"] = "test_x.py::test_lost"
    state["pidfd"] = os.pidfd_open(pid)
    sup.workers[pid] = state
    # Cleanup through a pidfd of our own: never a bare kill of a pid that may have
    # been reaped (and reused) already.
    guard = os.pidfd_open(pid)
    started = time.monotonic()
    try:
        sup._handle_worker_exit(pid, state)
        elapsed = time.monotonic() - started
    finally:
        os.close(dispatch_read)
        try:
            signal.pidfd_send_signal(guard, signal.SIGKILL)
        except OSError:
            pass
        try:
            os.waitpid(pid, 0)
        except ChildProcessError:
            pass
        os.close(guard)
    assert pid not in sup.workers
    assert elapsed < 10, "the lost worker was not killed: %.1f s in the reap wait" % elapsed
    assert sup.queue == ["test_x.py::test_lost"], "requeued once for its retry"


def test_learned_worker_overhead_precedes_collect_and_yields_to_explicit_override(monkeypatch):
    monkeypatch.delenv("AIRA_AITEST_WORKER_OVERHEAD_BYTES", raising=False)
    monkeypatch.setenv("AIRA_AITEST_LEARNED_OVERHEAD_BYTES", "768M")
    sup = Supervisor()
    assert sup._worker_overhead_bytes == 768 << 20
    assert sup._worker_overhead_origin == "learned"

    monkeypatch.setenv("AIRA_AITEST_WORKER_OVERHEAD_BYTES", "1G")
    sup_explicit = Supervisor()
    assert sup_explicit._worker_overhead_bytes == 1 << 30
    assert sup_explicit._worker_overhead_origin == "set"


def test_handle_worker_exit_doubles_reservation_need_on_scope_oom_before_rmdir(tmp_path, monkeypatch):
    scope_dir = tmp_path / "worker-oom.scope"
    scope_dir.mkdir()
    events_file = scope_dir / "memory.events"
    events_file.write_text("oom 1\noom_kill 1\noom_group_kill 1\n")

    sup = Supervisor()
    monkeypatch.setattr(sup, "_replace_worker", lambda: None)
    real_forget = sup._forget_worker_scope
    forgotten = []

    def forget_and_destroy_events(path):
        forgotten.append(path)
        if events_file.exists():
            events_file.unlink()
        real_forget(path)

    monkeypatch.setattr(sup, "_forget_worker_scope", forget_and_destroy_events)
    nodeid = "test_heavy.py::test_unannotated_spike"
    sup.reservation_need = {nodeid: 512 << 20}
    sup.attempts[nodeid] = 1

    dispatch_read, state = _retirable_state(tmp_path)
    state["grant"] = {"scope": str(scope_dir), "memory_max": str(512 << 20)}
    state["reservation"] = 512 << 20
    state["in_flight"] = nodeid
    sup.workers[99999] = state

    old_dict = sup.reservation_need
    try:
        sup._handle_worker_exit(99999, state)
    finally:
        os.close(dispatch_read)

    assert forgotten == [str(scope_dir)]
    assert not scope_dir.exists(), "_retire_worker must have removed the scope directory"
    assert sup.reservation_need is not old_dict, "new dict object required for _ReadyQueue cache invalidation"
    assert sup.reservation_need[nodeid] == 1024 << 20
    assert sup.queue == [nodeid]


def test_pool_usage_reports_unannotated_anon_peak_keyed_by_rootdir(tmp_path, monkeypatch):
    class Invocation:
        args = ("-k", "subset")

    class Config:
        rootpath = str(tmp_path)
        invocation_params = Invocation()

    recorded = []
    monkeypatch.setattr(supervisor_module.subprocess, "run", lambda argv, **kw: recorded.append(argv))
    monkeypatch.setenv("AIRA_AITEST_WORKER_ADMIT_CMD", "/usr/bin/aira")
    monkeypatch.setenv("AIRA_AITEST_REPO", "0123456789abcdef")

    sup = Supervisor(config=Config())
    sup._pool_scoped_workers = 1
    sup._pool_peak_max = 600 << 20
    sup._pool_budget = 1024 << 20
    sup._pool_unannotated_anon_peak = 320 << 20
    sup._report_pool_usage()

    assert len(recorded) == 2, recorded
    for argv in recorded:
        assert "--repo" in argv
        assert argv[argv.index("--repo") + 1] == "0123456789abcdef"

    rootdir_reports = [
        argv for argv in recorded
        if "--signature" in argv and argv[argv.index("--signature") + 1] == str(tmp_path)
    ]
    assert len(rootdir_reports) == 1, recorded
    secondary = rootdir_reports[0]
    assert "--anon-peak" in secondary
    assert argv_val(secondary, "--anon-peak") == str(320 << 20)
    assert "--peak-rss" not in secondary, "secondary rootdir report must not pass @aira_mem/OOM-contaminated _pool_peak_max"
    assert argv_val(secondary, "--budget") == str(1024 << 20)
    assert argv_val(secondary, "--budget-basis").startswith("cap:aitest:")

    # When _pool_unannotated_anon_peak is None, secondary rootdir report is skipped completely.
    recorded.clear()
    sup2 = Supervisor(config=Config())
    sup2._pool_scoped_workers = 1
    sup2._pool_peak_max = 600 << 20
    sup2._pool_unannotated_anon_peak = None
    sup2._report_pool_usage()
    assert len(recorded) == 1, recorded
    assert argv_val(recorded[0], "--signature") != str(tmp_path)


def argv_val(argv, flag):
    idx = argv.index(flag)
    return argv[idx + 1]


def test_worker_loop_ran_annotated_stops_sampling_unannotated_anon_peak(monkeypatch, pytester):
    import aitest.worker as worker_module

    items = pytester.getitems("""
        import pytest

        def test_before():
            assert True

        @pytest.mark.aira_mem("256M")
        def test_annotated():
            assert True

        def test_after():
            assert True
    """)
    monkeypatch.setattr(worker_module, "_private_memory_bytes", lambda: 42 * (1 << 20))
    monkeypatch.setattr(worker_module, "_init_forked_child", lambda cfg: None)

    # In-memory streams, not os.pipe(): nothing reads the result pipe while the worker writes.
    # The kernel shrinks new pipes to 1-2 pages past fs.pipe-user-pages-soft; this test's output
    # was measured at 5.5-8.8 KB (varies with paths), more than a 1-page pipe and, on some runs,
    # more than a 2-page one, so the hang risk is real but marginal.
    result_out = io.StringIO()
    worker_module.run_worker_loop(
        None, {item.nodeid: item for item in items},
        io.StringIO("".join(item.nodeid + "\n" for item in items)), result_out,
    )
    batches = [
        json.loads(line[len(_EVENT_LINE_PREFIX):])
        for line in result_out.getvalue().splitlines()
        if line.startswith(_EVENT_LINE_PREFIX)
    ]

    by_node = {b["nodeid"]: b for b in batches if "nodeid" in b}
    assert by_node[items[0].nodeid].get("unannotated_anon_peak") == 42 * (1 << 20)
    assert "unannotated_anon_peak" not in by_node[items[1].nodeid]
    assert "unannotated_anon_peak" not in by_node[items[2].nodeid], (
        "post-@aira_mem dirty arenas must not be sampled as unannotated worker overhead"
    )


def test_second_oom_lands_in_unevaluated_without_third_retry(tmp_path, monkeypatch):
    sup = Supervisor()
    monkeypatch.setattr(sup, "_replace_worker", lambda: None)
    nodeid = "test_heavy.py::test_double_oom"
    sup.reservation_need = {nodeid: 512 << 20}

    # 1st OOM (attempt 1): requeued once, reservation_need doubled to 1 GiB.
    scope1 = tmp_path / "worker-oom-1.scope"
    scope1.mkdir()
    (scope1 / "memory.events").write_text("oom 1\noom_kill 1\noom_group_kill 1\n")
    sup.queue = [nodeid]
    assert sup.next_nodeid() == nodeid
    assert sup.attempts[nodeid] == 1
    d1, st1 = _retirable_state(tmp_path / "s1")
    st1["grant"] = {"scope": str(scope1), "memory_max": str(512 << 20)}
    st1["reservation"] = 512 << 20
    st1["in_flight"] = nodeid
    sup.workers[90001] = st1
    try:
        sup._handle_worker_exit(90001, st1)
    finally:
        os.close(d1)
    assert sup.queue == [nodeid]
    assert sup.reservation_need[nodeid] == 1024 << 20
    assert nodeid not in sup.results

    # 2nd OOM (attempt 2): requeue_once returns False -> lands in "unevaluated" with NO 3rd retry!
    scope2 = tmp_path / "worker-oom-2.scope"
    scope2.mkdir()
    (scope2 / "memory.events").write_text("oom 1\noom_kill 1\noom_group_kill 1\n")
    assert sup.next_nodeid() == nodeid
    assert sup.attempts[nodeid] == 2
    d2, st2 = _retirable_state(tmp_path / "s2")
    st2["grant"] = {"scope": str(scope2), "memory_max": str(1024 << 20)}
    st2["reservation"] = 1024 << 20
    st2["in_flight"] = nodeid
    sup.workers[90002] = st2
    try:
        sup._handle_worker_exit(90002, st2)
    finally:
        os.close(d2)
    assert sup.queue == [], "must not enqueue a 3rd attempt after 2nd OOM"
    assert sup.results.get(nodeid) == "unevaluated"
