"""aitest -- fork+admission pytest worker pool plugin for AIRA-governed suites."""

import os, re, sys
import pytest

_AIRA_FAILFAST_EXIT_CODE = 42
_UNEVALUATED_COUNT_KEY, _FAILFAST_TRIGGERED_KEY = pytest.StashKey(), pytest.StashKey()
_ESTIMATED_BYTES_MIN, _ESTIMATED_BYTES_MAX = 1 << 20, 1 << 50

_UNEVALUATED_SUMMARY_DETAIL = (
    "Unevaluated means aitest never established a result for that test: the worker running",
    "it died (an OOM kill, say) and its one retry died too, or admission was refused before",
    'it ever ran. Each one is REPORTED as a failure because "unevaluated" is not a pytest',
    "outcome and junitxml silently drops an unrecognised one -- so every such report's",
    'longrepr begins "unevaluated: ", and aitest\'s own per-test lines earlier in this run',
    'say "unevaluated" rather than "failed".',
    "Re-run those tests to get a real result. They are not evidence that the code under",
    "test is broken.",
)

_SIZE_UNITS = {
    "": 1, "B": 1, "K": 1 << 10, "KB": 1 << 10, "KIB": 1 << 10,
    "M": 1 << 20, "MB": 1 << 20, "MIB": 1 << 20, "G": 1 << 30, "GB": 1 << 30, "GIB": 1 << 30,
    "T": 1 << 40, "TB": 1 << 40, "TIB": 1 << 40,
}
_SIZE_RE = re.compile(r"\A(\d+)(?:\.(\d+))?([A-Za-z]*)\Z")


def pytest_addoption(parser):
    parser.getgroup("aitest").addoption("--aitest-workers", action="store", default=None, help="N or 'auto': run tests under aitest's admission-gated worker pool.")


def pytest_configure(config):
    for spec in (
        "aira_mem(size): declares the test's incremental peak RSS on top of the worker warm-import baseline",
        "aira_cpu(cores): declares the test's CPU-core reservation (positive integer cores)",
        "aira_time(cost): declares the test's relative scheduling-cost rank for LPT ordering",
        "aira_failfast: marks a test as a fail-fast leg that aborts the pool on failure",
    ):
        config.addinivalue_line("markers", spec)
    if config.getoption("aitest_workers") is not None:
        _resolve_worker_count(config.getoption("aitest_workers"))


def _aira_mem_bytes_for_item(item, default):
    marker = item.get_closest_marker("aira_mem")
    if marker is None:
        return default, None
    if len(marker.args) != 1:
        kw = " (aira_mem takes a single positional size, not keyword arguments)" if marker.kwargs else ""
        return default, 'aira aitest: %s has @pytest.mark.aira_mem with %d positional argument(s)%s; it takes exactly one size string or byte count (e.g. aira_mem("512M")). Using the %d-byte default.\n' % (item.nodeid, len(marker.args), kw, default)
    raw = marker.args[0]
    val, ok = _parse_estimated_bytes(str(raw))
    if not ok or val <= 0:
        return default, "aira aitest: %s has @pytest.mark.aira_mem(%r), which is not a valid size; use a byte count or a 1024-based size like 512M / 1.5G / 512MiB (K/M/G/T are powers of 1024). Using the %d-byte default.\n" % (item.nodeid, raw, default)
    return val, None


def _parse_pos_int_marker(item, name, default, noun, example):
    marker = item.get_closest_marker(name)
    if marker is None:
        return default, None
    if len(marker.args) != 1:
        kw = " (%s takes a single positional %s, not keyword arguments)" % (name, noun) if marker.kwargs else ""
        return default, "aira aitest: %s has @pytest.mark.%s with %d positional argument(s)%s; it takes exactly one positive integer %s (e.g. %s). Using the default of %d.\n" % (item.nodeid, name, len(marker.args), kw, noun, example, default)
    raw = marker.args[0]
    try:
        val = int(raw)
        ok = not isinstance(raw, bool) and val >= 1 and float(raw) == val
    except (TypeError, ValueError, OverflowError):
        val, ok = default, False
    if not ok:
        return default, "aira aitest: %s has @pytest.mark.%s(%r), which is not a positive integer %s; use e.g. %s. Using the default of %d.\n" % (item.nodeid, name, raw, noun, example, default)
    return val, None


def _aira_cpu_cores_for_item(item, default): return _parse_pos_int_marker(item, "aira_cpu", default, "core count", "aira_cpu(4)")
def _aira_time_for_item(item, default): return _parse_pos_int_marker(item, "aira_time", default, "cost rank", "aira_time(50)")
def _aira_failfast_for_item(item): return item.get_closest_marker("aira_failfast") is not None


def pytest_runtestloop(session):
    workers_opt = session.config.getoption("aitest_workers")
    opt = session.config.option
    if workers_opt is None or opt.collectonly or (session.testsfailed and not opt.continue_on_collection_errors):
        return None
    collection_errors = session.testsfailed
    from aitest.supervisor import Supervisor
    sup = Supervisor(config=session.config)
    sup.collect(session.items)
    results = sup.run(estimated_bytes=_resolve_estimated_bytes(), worker_count=_resolve_worker_count(workers_opt))
    print("")
    counts = {"passed": 0, "failed": 0, "skipped": 0, "error": 0, "unevaluated": 0}
    for item in session.items:
        outcome = results.get(item.nodeid, "unevaluated")
        print("%s %s" % (item.nodeid, outcome))
        counts[outcome if outcome in counts else "unevaluated"] += 1
    print("aitest: %(passed)d passed, %(failed)d failed, %(skipped)d skipped, %(error)d error, %(unevaluated)d unevaluated" % counts)
    print(sup.pool_summary())
    session.testsfailed = collection_errors + counts["failed"] + counts["error"] + counts["unevaluated"]
    session.config.stash[_UNEVALUATED_COUNT_KEY] = counts["unevaluated"]
    if sup.failfast_triggered is not None:
        print("aitest: fail-fast abort by %s; %d test(s) unevaluated" % (sup.failfast_triggered, counts["unevaluated"]))
        session.config.stash[_FAILFAST_TRIGGERED_KEY] = sup.failfast_triggered
    return True


def pytest_sessionfinish(session):
    if session.config.stash.get(_FAILFAST_TRIGGERED_KEY, None) is not None:
        session.exitstatus = _AIRA_FAILFAST_EXIT_CODE


def pytest_terminal_summary(terminalreporter, exitstatus, config):
    unev = config.stash.get(_UNEVALUATED_COUNT_KEY, 0)
    if not unev:
        return
    rep = len([r for r in terminalreporter.stats.get("failed", ()) if getattr(r, "count_towards_summary", True)])
    pl, verb, real = ("" if unev == 1 else "s"), ("is" if unev == 1 else "are"), ("a real" if unev == 1 else "real")
    headline = (
        "aitest: %d of the %d failures pytest counted %s UNEVALUATED, not %s test failure%s." % (unev, rep, verb, real, pl)
        if rep >= unev else
        "aitest: %d result%s this run %s UNEVALUATED, not %s test failure%s (pytest counted %d failed)." % (unev, pl, verb, real, pl, rep)
    )
    terminalreporter.write_sep("=", "aitest unevaluated results", yellow=True)
    terminalreporter.write_line(headline, yellow=True)
    for line in _UNEVALUATED_SUMMARY_DETAIL:
        terminalreporter.write_line(line)


def _resolve_worker_count(workers_option):
    if workers_option == "auto":
        return max(1, os.cpu_count() or 1)
    try:
        count = int(workers_option)
    except ValueError:
        count = 0
    if count < 1:
        raise pytest.UsageError("--aitest-workers must be a positive integer or 'auto', got %r" % workers_option)
    return count


def _parse_estimated_bytes(raw):
    s = raw.strip()
    if not s:
        return 0, True
    m = _SIZE_RE.match(s)
    if m is None:
        return 0, False
    mult = _SIZE_UNITS.get(m.group(3).upper())
    if mult is None:
        return 0, False
    val = int(m.group(1)) * mult
    if m.group(2):
        val += (int(m.group(2)) * mult) // (10 ** len(m.group(2)))
    return val, True


def _resolve_estimated_bytes():
    raw = os.environ.get("AIRA_AITEST_ESTIMATED_BYTES", "")
    val, ok = _parse_estimated_bytes(raw)
    if not ok:
        sys.stderr.write("aira aitest: AIRA_AITEST_ESTIMATED_BYTES=%r is not a valid size; use a byte count or a 1024-based size like 4G / 512M / 1GiB (K/M/G/T are powers of 1024). Using the %d-byte default.\n" % (raw, 512 << 20))
        return 512 << 20
    if val <= 0:
        return 512 << 20
    if val < _ESTIMATED_BYTES_MIN:
        sys.stderr.write("aira aitest: AIRA_AITEST_ESTIMATED_BYTES=%d is below the %d-byte minimum; using %d\n" % (val, _ESTIMATED_BYTES_MIN, _ESTIMATED_BYTES_MIN))
        return _ESTIMATED_BYTES_MIN
    if val > _ESTIMATED_BYTES_MAX:
        sys.stderr.write("aira aitest: AIRA_AITEST_ESTIMATED_BYTES=%d is above the %d-byte maximum; using %d\n" % (val, _ESTIMATED_BYTES_MAX, _ESTIMATED_BYTES_MAX))
        return _ESTIMATED_BYTES_MAX
    return val
