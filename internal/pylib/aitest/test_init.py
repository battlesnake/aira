import os
import types

import pytest

from aitest import (
    _ESTIMATED_BYTES_MAX,
    _ESTIMATED_BYTES_MIN,
    _UNEVALUATED_COUNT_KEY,
    _aira_revision_line,
    _parse_cpu_list,
    _physical_cpu_count,
    _resolve_estimated_bytes,
    _resolve_worker_count,
    pytest_terminal_summary,
)


def test_resolve_worker_count_accepts_auto_and_positive_integer():
    assert _resolve_worker_count("auto") == _physical_cpu_count()
    assert 1 <= _resolve_worker_count("auto") <= max(1, os.cpu_count() or 1)
    assert _resolve_worker_count("4") == 4


@pytest.mark.parametrize("workers_option", ["banana", "0"])
def test_resolve_worker_count_refuses_invalid_values(workers_option):
    with pytest.raises(pytest.UsageError):
        _resolve_worker_count(workers_option)


def test_aitest_workers_invalid_value_is_rejected_during_configure(pytester):
    pytester.makeconftest('pytest_plugins = ("aitest",)')
    pytester.makepyfile("""
        def test_ok():
            assert True
    """)

    result = pytester.runpytest("--aitest-workers=banana")

    assert result.ret == pytest.ExitCode.USAGE_ERROR
    # pytest's own UsageError handling in wrap_session writes the "ERROR: "
    # line to stderr, not stdout -- confirmed against the real captured
    # output rather than assumed.
    result.stderr.fnmatch_lines(["*--aitest-workers*banana*"])


def test_resolve_estimated_bytes_uses_default_when_unset_or_invalid(monkeypatch):
    monkeypatch.delenv("AIRA_AITEST_ESTIMATED_BYTES", raising=False)
    assert _resolve_estimated_bytes() == 512 << 20
    monkeypatch.setenv("AIRA_AITEST_ESTIMATED_BYTES", "not-a-number")
    assert _resolve_estimated_bytes() == 512 << 20
    monkeypatch.setenv("AIRA_AITEST_ESTIMATED_BYTES", "-5")
    assert _resolve_estimated_bytes() == 512 << 20


def test_resolve_estimated_bytes_passes_through_a_value_at_or_above_the_floor(monkeypatch):
    monkeypatch.setenv("AIRA_AITEST_ESTIMATED_BYTES", str(_ESTIMATED_BYTES_MIN))
    assert _resolve_estimated_bytes() == _ESTIMATED_BYTES_MIN
    monkeypatch.setenv("AIRA_AITEST_ESTIMATED_BYTES", str(200 << 20))
    assert _resolve_estimated_bytes() == 200 << 20


def test_resolve_estimated_bytes_clamps_a_below_floor_value_up_with_a_warning(monkeypatch, capsys):
    """Regression test for a real bug (Fable build-review, final gate): an
    unclamped too-small value used to reach the CLI's own floor rejection
    unchanged, whose prose stderr message matched none of acquire_worker's
    substring probes -- misclassified as WorkerAdmitUnavailable, permanently
    stripping containment for the WHOLE run over a user typo in this one env
    var, on a daemon that was never actually unreachable. (AIRA-42 has since
    removed that substring classifier entirely; the relay now reports a
    request-invalid class the supervisor maps by exact value.) Clamping here,
    before the value ever reaches the wire, is still the correct fix: this is
    a purely local, static mistake, not a daemon condition at all."""
    monkeypatch.setenv("AIRA_AITEST_ESTIMATED_BYTES", "524288")  # 512 KiB, below the 1 MiB floor
    assert _resolve_estimated_bytes() == _ESTIMATED_BYTES_MIN
    stderr = capsys.readouterr().err
    assert "524288" in stderr and str(_ESTIMATED_BYTES_MIN) in stderr


def test_resolve_estimated_bytes_clamps_an_above_ceiling_value_down_with_a_warning(monkeypatch, capsys):
    """Regression test for a real bug (Fable re-gate): the mirror-image of
    the floor-clamp bug above -- an unclamped too-large value (e.g. a
    bytes-vs-MiB units typo the OTHER direction) used to sail past this
    resolver and reach the daemon's own protocol-level argument rejection
    (admitMaxReserve), whose message matched none of acquire_worker's
    substring probes either -- misclassified as WorkerAdmitUnavailable,
    permanently stripping containment for the WHOLE run on a plainly healthy
    daemon. (AIRA-42 removed the substring classifier; AIRA-45 additionally
    split that argument rejection from the protocol-VERSION mismatch it used
    to share a bucket with.)"""
    monkeypatch.setenv("AIRA_AITEST_ESTIMATED_BYTES", str(_ESTIMATED_BYTES_MAX + 1))
    assert _resolve_estimated_bytes() == _ESTIMATED_BYTES_MAX
    stderr = capsys.readouterr().err
    assert str(_ESTIMATED_BYTES_MAX + 1) in stderr and str(_ESTIMATED_BYTES_MAX) in stderr


@pytest.mark.parametrize(
    "raw,expected",
    [
        ("4G", 4 << 30),
        ("512M", 512 << 20),
        ("1GiB", 1 << 30),
        ("2gb", 2 << 30),  # case-insensitive, matching Go runner.parseMemorySize
        ("1048576", 1 << 20),  # a bare integer is still bytes (unchanged contract)
        ("1536M", 1536 << 20),  # 1.5 GiB expressed in MiB
        ("1.5G", (3 << 30) // 2),  # decimal mantissa floored to whole bytes
    ],
)
def test_resolve_estimated_bytes_accepts_a_1024_based_size_suffix(monkeypatch, raw, expected):
    """AIRA-223: every other aira size surface (--memory-reserve, --memory-max)
    accepts a K/M/G/T suffix, so a user who has typed 8G at aira all day should
    not get the 512 MiB default here. Suffixes match Go runner.parseMemorySize:
    1024-based, case-insensitive, a decimal mantissa floored to whole bytes."""
    monkeypatch.setenv("AIRA_AITEST_ESTIMATED_BYTES", raw)
    assert _resolve_estimated_bytes() == expected


@pytest.mark.parametrize("raw", ["4X", "4 G", "1.2.3", "banana", "G", "0x10"])
def test_resolve_estimated_bytes_warns_loudly_on_a_malformed_value(monkeypatch, capsys, raw):
    """AIRA-223: the footgun this ticket removes -- an out-of-range INTEGER
    warned, but a well-formed-LOOKING but unparseable value silently returned
    the 512 MiB default, sending a suite into per-worker OOM churn over a typo
    with no signal. A malformed value must now NAME itself on stderr, exactly
    as the out-of-range cases already do."""
    monkeypatch.setenv("AIRA_AITEST_ESTIMATED_BYTES", raw)
    assert _resolve_estimated_bytes() == 512 << 20
    err = capsys.readouterr().err
    assert raw in err, "a malformed AIRA_AITEST_ESTIMATED_BYTES must not default silently"


def test_resolve_estimated_bytes_unset_defaults_silently(monkeypatch, capsys):
    """Unset is NOT a mistake: no warning, unlike a malformed value. This is the
    asymmetry that keeps the AIRA-223 warning from firing on every ordinary run."""
    monkeypatch.delenv("AIRA_AITEST_ESTIMATED_BYTES", raising=False)
    assert _resolve_estimated_bytes() == 512 << 20
    assert capsys.readouterr().err == ""


def test_unevaluated_outcome_produces_a_nonzero_pytest_exit_code(pytester, monkeypatch):
    """Regression test for a real coverage gap (Fable build-review, final
    gate): pytest_runtestloop's `session.testsfailed = failed + error +
    unevaluated` mapping is what makes a killed-and-lost test show up as
    a nonzero exit code to any automated consumer (CI, a wrapper script)
    -- AIRA's own "never silently dropped" invariant, at the automation
    level. Nothing in the branch pinned this: a regression to
    `= failed` alone would leave every existing default-tier test green,
    since the only end-to-end test that produces a real unevaluated
    outcome is opt-in gated behind AIRA_AITEST_SLOW_E2E=1 (AIRA-35) and
    asserts output text, not the exit code. Stubbing Supervisor.run
    directly (in-process pytester run, so the monkeypatch crosses into
    the inner pytest session) makes this deterministic without any real
    admission/cgroup machinery."""
    pytester.makeconftest('pytest_plugins = ("aitest",)')
    pytester.makepyfile("""
        def test_one():
            assert True
    """)

    from aitest.supervisor import Supervisor

    def fake_run(self, estimated_bytes, worker_count=1, max_wait="30s"):
        nodeid = next(iter(self.items_by_nodeid))
        return {nodeid: "unevaluated"}

    monkeypatch.setattr(Supervisor, "run", fake_run)

    result = pytester.runpytest("--aitest-workers=1")

    assert result.ret != 0, "an unevaluated outcome must produce a nonzero pytest exit code, not a silent green"


class _StubReport:
    """Stands in for a pytest TestReport in terminalreporter.stats -- the hook
    only ever reads count_towards_summary off one, exactly as terminal.py's own
    _get_reports_to_display does."""

    def __init__(self, count_towards_summary=True):
        self.count_towards_summary = count_towards_summary


class _RecordingTerminalReporter:
    """The three pieces of TerminalReporter's surface the summary hook touches:
    the stats dict (category -> list of reports, shaped exactly as
    _pytest/terminal.py builds it) and the two write methods."""

    def __init__(self, failed_reports=()):
        self.stats = {"failed": list(failed_reports)}
        self.lines = []

    def write_sep(self, sep, title=None, **markup):
        self.lines.append("%s %s %s" % (sep * 8, title, sep * 8))

    def write_line(self, line, **markup):
        self.lines.append(line)


def _config_with_unevaluated(count):
    """A Config stand-in carrying only what the hook reads: a real
    pytest.Stash. `count is None` means pytest_runtestloop never ran at all
    (no --aitest-workers), which must leave the hook completely silent."""
    config = types.SimpleNamespace(stash=pytest.Stash())
    if count is not None:
        config.stash[_UNEVALUATED_COUNT_KEY] = count
    return config


def test_terminal_summary_says_nothing_when_the_aitest_pool_never_ran():
    """AIRA-161. A plain pytest run -- no --aitest-workers -- still calls every
    registered plugin's pytest_terminal_summary. Adding noise to a run aitest
    took no part in would be a regression in its own right."""
    reporter = _RecordingTerminalReporter([_StubReport(), _StubReport(), _StubReport()])

    pytest_terminal_summary(reporter, 1, _config_with_unevaluated(None))

    assert reporter.lines == []


def test_terminal_summary_says_nothing_when_every_test_got_a_real_result():
    """AIRA-161: the common case pays nothing. Three genuine failures and zero
    unevaluated results must produce no extra output at all -- the whole point
    of the signal is that its PRESENCE means something."""
    reporter = _RecordingTerminalReporter([_StubReport(), _StubReport(), _StubReport()])

    pytest_terminal_summary(reporter, 1, _config_with_unevaluated(0))

    assert reporter.lines == []


def test_terminal_summary_names_the_unevaluated_share_of_pytests_failure_count():
    """AIRA-161, the gap this closes: nothing used to state, in the aggregate,
    how many of a run's reported failures were synthesized worker-death
    non-results. A consumer had to grep every individual longrepr for the
    "unevaluated: " prefix -- which is precisely what was NOT done when a
    downstream run reporting ~370 failures was nearly recorded as base-red.

    The denominator deliberately mirrors terminal.py's own
    _get_reports_to_display filter: the report with count_towards_summary=False
    is excluded here for exactly the reason pytest excludes it from the "N
    failed" line this sentence refers to."""
    reporter = _RecordingTerminalReporter(
        [_StubReport(), _StubReport(), _StubReport(), _StubReport(), _StubReport(count_towards_summary=False)]
    )

    pytest_terminal_summary(reporter, 1, _config_with_unevaluated(2))

    output = "\n".join(reporter.lines)
    assert "aitest unevaluated results" in output, output
    assert "2 of the 4 failures pytest counted are UNEVALUATED, not real test failures." in output, output
    # The reader is told where to look for the individual ones, and told not to
    # read them as evidence the code under test is broken.
    assert '"unevaluated: "' in output, output
    assert "not evidence that the code under" in output, output


def test_terminal_summary_uses_singular_wording_for_exactly_one_unevaluated_result():
    reporter = _RecordingTerminalReporter([_StubReport(), _StubReport()])

    pytest_terminal_summary(reporter, 1, _config_with_unevaluated(1))

    output = "\n".join(reporter.lines)
    assert "1 of the 2 failures pytest counted is UNEVALUATED, not a real test failure." in output, output


def test_terminal_summary_states_both_numbers_rather_than_claiming_a_subset_it_cannot_prove():
    """The defensive branch. Every unevaluated result normally reaches the
    terminal reporter as a synthesized failure, so "N of M" holds -- but if it
    ever does not (a synthesized report that never reached the reporter), the
    line must not assert a subset relationship that is false. It states both
    numbers and claims nothing about the overlap."""
    reporter = _RecordingTerminalReporter([_StubReport()])

    pytest_terminal_summary(reporter, 1, _config_with_unevaluated(3))

    output = "\n".join(reporter.lines)
    assert "3 results this run are UNEVALUATED, not real test failures (pytest counted 1 failed)." in output, output
    assert "of the 1 failures" not in output, output


def test_unevaluated_count_reaches_the_terminal_summary_from_a_real_session(pytester, monkeypatch):
    """The wiring, end to end in a real (if stubbed-supervisor) pytest session:
    pytest_runtestloop's own unevaluated count is what pytest_terminal_summary
    reports. Stubbing Supervisor.run keeps it deterministic with no admission
    or cgroup machinery -- and because the stub replays no reports at all,
    pytest's own failure count is 0 here, so this exercises the defensive
    both-numbers branch rather than the "N of M" one (the "N of M" wording is
    proven against a REAL mixed run in test_junit_fidelity.py)."""
    pytester.makeconftest('pytest_plugins = ("aitest",)')
    pytester.makepyfile("""
        def test_one():
            assert True
    """)

    from aitest.supervisor import Supervisor

    def fake_run(self, estimated_bytes, worker_count=1, max_wait="30s"):
        nodeid = next(iter(self.items_by_nodeid))
        return {nodeid: "unevaluated"}

    monkeypatch.setattr(Supervisor, "run", fake_run)

    result = pytester.runpytest("--aitest-workers=1")

    result.stdout.fnmatch_lines(["*1 result this run is UNEVALUATED*"])


def _recording_fake_run(monkeypatch, outcome="passed"):
    """Stub Supervisor.run (in-process pytester session, so the monkeypatch
    crosses into it) and record every call: AIRA-315's tests need to know
    whether the pool ran at all, not only what it reported."""
    from aitest.supervisor import Supervisor

    calls = []

    def fake_run(self, estimated_bytes, worker_count=1, max_wait="30s"):
        calls.append(sorted(self.items_by_nodeid))
        return {nodeid: outcome for nodeid in self.items_by_nodeid}

    monkeypatch.setattr(Supervisor, "run", fake_run)
    return calls


_BROKEN_MODULE = """
    import a_module_that_does_not_exist_aira315
    def test_never():
        assert True
"""


def test_collect_only_hands_back_to_pytest_and_never_runs_the_pool(pytester, monkeypatch):
    """AIRA-315 (RANT-41): --collect-only must stay pytest's own collect-only
    under --aitest-workers -- the pool never runs and pytest's listing and exit
    code stand."""
    pytester.makeconftest('pytest_plugins = ("aitest",)')
    pytester.makepyfile(test_ok="""
        def test_one():
            assert True
    """)
    calls = _recording_fake_run(monkeypatch)

    result = pytester.runpytest("--aitest-workers=1", "--collect-only", "-q")

    assert calls == [], "the aitest pool ran under --collect-only"
    assert result.ret == 0, result.stdout.str()
    result.stdout.fnmatch_lines(["*test_ok.py::test_one*"])


def test_collection_error_interrupts_before_the_pool_runs(pytester, monkeypatch):
    """AIRA-315 (RANT-41): a module that fails to import stops the run exactly
    as plain pytest does (Interrupted, exit 2) instead of the pool running
    everything else."""
    pytester.makeconftest('pytest_plugins = ("aitest",)')
    pytester.makepyfile(test_ok="""
        def test_one():
            assert True
    """, test_bad=_BROKEN_MODULE)
    calls = _recording_fake_run(monkeypatch)

    result = pytester.runpytest("--aitest-workers=1")

    assert calls == [], "the aitest pool ran past a collection error"
    assert result.ret == pytest.ExitCode.INTERRUPTED, result.stdout.str()
    result.stdout.fnmatch_lines(["*error during collection*"])


def test_continue_on_collection_errors_runs_the_pool_and_keeps_the_error_in_the_exit_code(pytester, monkeypatch):
    """AIRA-315: with --continue-on-collection-errors the pool runs, and the
    collection error still makes the exit code nonzero. Before the fix aitest
    overwrote session.testsfailed with the pool's own count and a run with a
    broken module and otherwise green tests exited 0 -- a false pass."""
    pytester.makeconftest('pytest_plugins = ("aitest",)')
    pytester.makepyfile(test_ok="""
        def test_one():
            assert True
    """, test_bad=_BROKEN_MODULE)
    calls = _recording_fake_run(monkeypatch, outcome="passed")

    result = pytester.runpytest("--aitest-workers=1", "--continue-on-collection-errors")

    assert calls == [["test_ok.py::test_one"]], calls
    assert result.ret == pytest.ExitCode.TESTS_FAILED, result.stdout.str()
    # AIRA-344: the pool summary line is printed exactly once, right after the count.
    lines = result.stdout.lines
    pool = [i for i, line in enumerate(lines) if line.startswith("aitest: pool: ")]
    count = [i for i, line in enumerate(lines) if line.startswith("aitest: 1 passed, ")]
    assert len(pool) == 1 and len(count) == 1 and pool[0] == count[0] + 1, result.stdout.str()


def _write_cpu_topology(root, mapping, filename="core_cpus_list"):
    for cpu, text in mapping.items():
        topo = root / ("cpu%d" % cpu) / "topology"
        topo.mkdir(parents=True, exist_ok=True)
        (topo / filename).write_text(text + "\n", encoding="ascii")


def test_parse_cpu_list_handles_single_comma_and_ranges():
    assert _parse_cpu_list("0") == {0}
    assert _parse_cpu_list("0,8") == {0, 8}
    assert _parse_cpu_list("0-3,8-11") == {0, 1, 2, 3, 8, 9, 10, 11}
    assert _parse_cpu_list(" 0-1, 4 , 6-7 \n") == {0, 1, 4, 6, 7}
    with pytest.raises(ValueError):
        _parse_cpu_list("5-2")


def test_physical_cpu_count_ht_topology_and_range_syntax(tmp_path, monkeypatch):
    # 8 physical cores, 16 logical HTs via comma syntax (0,8 .. 7,15).
    sysfs = tmp_path / "sysfs_comma"
    comma_map = {}
    for core in range(8):
        comma_map[core] = "%d,%d" % (core, core + 8)
        comma_map[core + 8] = "%d,%d" % (core, core + 8)
    _write_cpu_topology(sysfs, comma_map, "core_cpus_list")
    monkeypatch.setattr(os, "sched_getaffinity", lambda _pid: set(range(16)))
    no_cg = str(tmp_path / "no-cgroup")
    assert _physical_cpu_count(sysfs_cpu_root=str(sysfs), proc_cgroup=no_cg, cgroup_root=no_cg) == 8

    # Range syntax (0-1, 2-3, ..., 14-15) and multi-range (0-3,8-11).
    sysfs_range = tmp_path / "sysfs_range"
    range_map = {}
    for core in range(8):
        s = "%d-%d" % (2 * core, 2 * core + 1)
        range_map[2 * core] = s
        range_map[2 * core + 1] = s
    _write_cpu_topology(sysfs_range, range_map, "core_cpus_list")
    assert _physical_cpu_count(sysfs_cpu_root=str(sysfs_range), proc_cgroup=no_cg, cgroup_root=no_cg) == 8

    # Multi-range 4-way SMT groups + fallback to thread_siblings_list.
    sysfs_sib = tmp_path / "sysfs_sib"
    sib_map = {}
    for cpu in (0, 1, 2, 3, 8, 9, 10, 11):
        sib_map[cpu] = "0-3,8-11"
    for cpu in (4, 5, 6, 7, 12, 13, 14, 15):
        sib_map[cpu] = "4-7,12-15"
    _write_cpu_topology(sysfs_sib, sib_map, "thread_siblings_list")
    assert _physical_cpu_count(sysfs_cpu_root=str(sysfs_sib), proc_cgroup=no_cg, cgroup_root=no_cg) == 2


def test_physical_cpu_count_respects_partial_affinity(tmp_path, monkeypatch):
    sysfs = tmp_path / "sysfs"
    topo = {}
    for core in range(8):
        topo[core] = "%d,%d" % (core, core + 8)
        topo[core + 8] = "%d,%d" % (core, core + 8)
    _write_cpu_topology(sysfs, topo, "core_cpus_list")
    no_cg = str(tmp_path / "no-cgroup")

    # Both HTs of 1 physical core -> 1.
    monkeypatch.setattr(os, "sched_getaffinity", lambda _pid: {0, 8})
    assert _physical_cpu_count(sysfs_cpu_root=str(sysfs), proc_cgroup=no_cg, cgroup_root=no_cg) == 1

    # One HT each from 2 physical cores -> 2.
    monkeypatch.setattr(os, "sched_getaffinity", lambda _pid: {0, 1})
    assert _physical_cpu_count(sysfs_cpu_root=str(sysfs), proc_cgroup=no_cg, cgroup_root=no_cg) == 2

    # Two HTs of core 0 + one HT of core 1 -> 2.
    monkeypatch.setattr(os, "sched_getaffinity", lambda _pid: {0, 1, 8})
    assert _physical_cpu_count(sysfs_cpu_root=str(sysfs), proc_cgroup=no_cg, cgroup_root=no_cg) == 2


def test_physical_cpu_count_caps_by_cgroup_v2_cpu_max(tmp_path, monkeypatch):
    sysfs = tmp_path / "sysfs"
    topo = {}
    for core in range(8):
        topo[core] = "%d,%d" % (core, core + 8)
        topo[core + 8] = "%d,%d" % (core, core + 8)
    _write_cpu_topology(sysfs, topo, "core_cpus_list")
    monkeypatch.setattr(os, "sched_getaffinity", lambda _pid: set(range(16)))

    cg_root = tmp_path / "cgroup"
    leaf = cg_root / "user.slice" / "job.scope"
    leaf.mkdir(parents=True)
    proc_cg = tmp_path / "proc_cgroup"
    proc_cg.write_text("0::/user.slice/job.scope\n", encoding="utf-8")

    # Leaf sets 4 cores, ancestor unlimited -> 4.
    (cg_root / "user.slice" / "cpu.max").write_text("max 100000\n", encoding="ascii")
    (leaf / "cpu.max").write_text("400000 100000\n", encoding="ascii")
    assert _physical_cpu_count(sysfs_cpu_root=str(sysfs), proc_cgroup=str(proc_cg), cgroup_root=str(cg_root)) == 4

    # Ancestor tighter (2 cores) than leaf (4 cores) -> 2.
    (cg_root / "user.slice" / "cpu.max").write_text("200000 100000\n", encoding="ascii")
    assert _physical_cpu_count(sysfs_cpu_root=str(sysfs), proc_cgroup=str(proc_cg), cgroup_root=str(cg_root)) == 2

    # Sub-core quota (0.5 cores) -> floors to 1.
    (leaf / "cpu.max").write_text("50000 100000\n", encoding="ascii")
    assert _physical_cpu_count(sysfs_cpu_root=str(sysfs), proc_cgroup=str(proc_cg), cgroup_root=str(cg_root)) == 1

    # Quota higher than physical cores (16 cores on 8-core box) -> capped at 8 physical cores.
    (cg_root / "user.slice" / "cpu.max").write_text("max 100000\n", encoding="ascii")
    (leaf / "cpu.max").write_text("1600000 100000\n", encoding="ascii")
    assert _physical_cpu_count(sysfs_cpu_root=str(sysfs), proc_cgroup=str(proc_cg), cgroup_root=str(cg_root)) == 8


def test_physical_cpu_count_falls_back_when_sysfs_unavailable(tmp_path, monkeypatch):
    missing_sysfs = str(tmp_path / "no-sysfs")
    no_cg = str(tmp_path / "no-cg")

    monkeypatch.setattr(os, "sched_getaffinity", lambda _pid: {0, 1, 2, 3})
    assert _physical_cpu_count(sysfs_cpu_root=missing_sysfs, proc_cgroup=no_cg, cgroup_root=no_cg) == 4

    # When sched_getaffinity also fails, falls back to os.cpu_count().
    monkeypatch.setattr(os, "sched_getaffinity", lambda _pid: (_ for _ in ()).throw(OSError("unsupported")))
    monkeypatch.setattr(os, "cpu_count", lambda: 6)
    assert _physical_cpu_count(sysfs_cpu_root=missing_sysfs, proc_cgroup=no_cg, cgroup_root=no_cg) == 6


def test_supervisor_collect_auto_batch_clamp_uses_physical_cpu_count(pytester, monkeypatch):
    """RANT-206: supervisor.collect() must use _resolve_worker_count('auto')
    (physical cores) instead of duplicating os.cpu_count() (logical HTs)."""
    import aitest
    from aitest.supervisor import Supervisor

    monkeypatch.delenv("AIRA_AITEST_BATCH_MAX_TESTS", raising=False)
    monkeypatch.setattr(os, "cpu_count", lambda: 16)
    monkeypatch.setattr(aitest, "_physical_cpu_count", lambda: 4)

    items = pytester.getitems("\n".join("def test_t%d(): assert True" % i for i in range(16)))
    cfg = types.SimpleNamespace(getoption=lambda name, default=None: "auto" if name == "aitest_workers" else default)
    sup = Supervisor(config=cfg)
    sup.collect(items)
    # 16 items / 4 physical cores = 4 (would have been 16 // 16 = 1 with os.cpu_count()).
    assert sup._batch_cap == 4


def test_aira_revision_line_names_the_launching_aira_or_says_it_is_unevaluated():
    assert _aira_revision_line({"AIRA_AITEST_AIRA_REVISION": "abc123 (2027-01-01T00:00:00Z)"}) == "aitest: aira abc123 (2027-01-01T00:00:00Z)"
    for environ in ({}, {"AIRA_AITEST_AIRA_REVISION": "  "}):
        assert _aira_revision_line(environ) == "aitest: aira unevaluated (not launched by aira confine --delegate-ram)"
