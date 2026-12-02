"""Forked worker loop, cgroup placement, pytest report serialization, and recycling."""

import json, os, sys, time

_DEFAULT_MAX_SECONDS, _DEFAULT_MAX_TESTS, _DEFAULT_MEMORY_WATERMARK_PCT = 600, 200, 64
_ANON_SAMPLE_EVERY = 8
_WARNED_INVALID_ENV_VARS = set()
_RECYCLE_SUFFIX, _DISPATCH_WAIT_TOKEN = " __recycle_next__", " __dispatch_wait_us__="
_EVENT_LINE_PREFIX = _CHUNK_LINE_PREFIX = "\x01"
_fault_after_events = None
_TUPLE_MARKER, _ESCAPED_MARKER = "__aitest_tuple__", "__aitest_escaped__"
_FIXTURE_RECORDER_NAME = "aitest-fixture-setup-recorder"


def _tag_tuples(obj):
    if isinstance(obj, tuple): return {_TUPLE_MARKER: [_tag_tuples(x) for x in obj]}
    if isinstance(obj, list): return [_tag_tuples(x) for x in obj]
    if isinstance(obj, dict):
        t = {k: _tag_tuples(v) for k, v in obj.items()}
        return {_ESCAPED_MARKER: t} if (_TUPLE_MARKER in obj or _ESCAPED_MARKER in obj) else t
    return obj

def _untag_tuples(obj):
    if isinstance(obj, dict):
        if _ESCAPED_MARKER in obj and len(obj) == 1: return {k: _untag_tuples(v) for k, v in obj[_ESCAPED_MARKER].items()}
        if _TUPLE_MARKER in obj and len(obj) == 1: return tuple(_untag_tuples(x) for x in obj[_TUPLE_MARKER])
        return {k: _untag_tuples(v) for k, v in obj.items()}
    return [_untag_tuples(x) for x in obj] if isinstance(obj, list) else obj

def _exit_child(code):
    try:
        import coverage
        cur = coverage.Coverage.current()
        if cur is not None:
            cur.stop()
            if cur.get_option("run:parallel"): cur.save()
    except BaseException: pass
    finally: os._exit(code)

def _init_forked_child(config):
    pm = config.pluginmanager
    writer = getattr(pm.get_plugin("terminalreporter"), "_tw", None)
    if writer is not None: writer._file = open(os.devnull, "w", encoding="utf-8")
    capman = pm.get_plugin("capturemanager")
    if capman is not None:
        if capman._global_capturing is not None:
            old, capman._global_capturing = capman._global_capturing, None
            old.stop_capturing()
        capman.start_global_capturing()
        capman.suspend_global_capture()

def _read_cgroup_int(scope_path, filename):
    with open(os.path.join(scope_path, filename), encoding="ascii") as f:
        raw = f.read().strip()
    return None if raw == "max" else int(raw)

def _warn_invalid_env(name, raw, default):
    if name not in _WARNED_INVALID_ENV_VARS:
        _WARNED_INVALID_ENV_VARS.add(name)
        sys.stderr.write("aira aitest: %s has invalid value %r; using default %r\n" % (name, raw, default))

def _env_num(name, default, cast):
    raw = os.environ.get(name, str(default))
    try: return cast(raw)
    except ValueError:
        _warn_invalid_env(name, raw, default)
        return default

def _env_int(name, default): return _env_num(name, default, int)
def _env_float(name, default): return _env_num(name, default, float)

def _should_recycle(scope_path, started_at, completed_count):
    if time.monotonic() - started_at > _env_int("AIRA_AITEST_WORKER_MAX_SECONDS", _DEFAULT_MAX_SECONDS): return True
    if completed_count >= _env_int("AIRA_AITEST_WORKER_MAX_TESTS", _DEFAULT_MAX_TESTS): return True
    if scope_path is None: return False
    pct = _env_float("AIRA_AITEST_WORKER_MEMORY_WATERMARK_PCT", _DEFAULT_MEMORY_WATERMARK_PCT)
    try: cur, lim = _read_cgroup_int(scope_path, "memory.current"), _read_cgroup_int(scope_path, "memory.max")
    except (OSError, ValueError): return False
    return cur is not None and lim is not None and lim > 0 and (cur * 100.0 / lim) > pct

def _append_measure_tsv(filename, row):
    mdir = os.environ.get("AIRA_AITEST_MEASURE_DIR", "").strip()
    if mdir:
        try:
            with open(os.path.join(mdir, filename), "a", encoding="utf-8") as f: f.write(row)
        except OSError: pass

def _record_memory_sample(scope_path, nodeid, completed_count):
    if not os.environ.get("AIRA_AITEST_MEASURE_DIR", "").strip(): return
    cur = None
    if scope_path is not None:
        try: cur = _read_cgroup_int(scope_path, "memory.current")
        except (OSError, ValueError): pass
    priv = _private_memory_bytes()
    _append_measure_tsv("worker-%d.tsv" % os.getpid(), "%s\t%s\t%d\t%s\n" % (nodeid, "unevaluated" if cur is None else cur, completed_count, "unevaluated" if priv is None else priv))

def _private_memory_bytes():
    try:
        total = seen = 0
        with open("/proc/self/smaps_rollup", encoding="ascii", errors="replace") as f:
            for line in f:
                if line.startswith(("Private_Clean:", "Private_Dirty:")):
                    total += int(line.split()[1]) * 1024
                    seen += 1
        return total if seen == 2 else None
    except (OSError, ValueError, IndexError):
        return None

def _ensure_measure_dir():
    mdir = os.environ.get("AIRA_AITEST_MEASURE_DIR", "").strip()
    if mdir:
        try: os.makedirs(mdir, exist_ok=True)
        except OSError: pass

def _register_fixture_setup_recorder(config):
    if not os.environ.get("AIRA_AITEST_MEASURE_DIR", "").strip() or config.pluginmanager.get_plugin(_FIXTURE_RECORDER_NAME) is not None:
        return
    import pytest
    fname = "fixture-setup-%d.tsv" % os.getpid()

    class _FixtureSetupRecorder:
        @pytest.hookimpl(hookwrapper=True)
        def pytest_fixture_setup(self, fixturedef, request):
            started = time.monotonic()
            yield
            try:
                node = getattr(request, "node", None)
                _append_measure_tsv(fname, "%s\t%s\t%s\t%.6f\n" % (fixturedef.scope, fixturedef.argname, getattr(node, "nodeid", ""), time.monotonic() - started))
            except Exception: pass

    config.pluginmanager.register(_FixtureSetupRecorder(), name=_FIXTURE_RECORDER_NAME)

def fork_worker(scope_path):
    pid = os.fork()
    if pid == 0:
        try:
            if scope_path is not None: place_self(scope_path)
        except BaseException: _exit_child(70)
        return 0, True
    return pid, False

def place_self(scope_path):
    with open(os.path.join(scope_path, "cgroup.procs"), "w") as f: f.write(str(os.getpid()))


class _OutcomeCollector:
    _RANK = {"passed": 0, "skipped": 1, "failed": 2, "error": 3}
    def __init__(self, config): self.worst, self.events, self._config = "passed", [], config
    def pytest_runtest_logstart(self, nodeid, location): self.events.append({"kind": "logstart", "nodeid": nodeid, "location": location})
    def pytest_runtest_logfinish(self, nodeid, location): self.events.append({"kind": "logfinish", "nodeid": nodeid, "location": location})
    def pytest_runtest_logreport(self, report):
        self.events.append({"kind": "report", "nodeid": report.nodeid, "data": self._config.hook.pytest_report_to_serializable(config=self._config, report=report)})
        outcome = report.outcome if report.outcome in self._RANK else "failed"
        if outcome == "failed" and report.when in ("setup", "teardown"): outcome = "error"
        if self._RANK[outcome] > self._RANK.get(self.worst, 0): self.worst = outcome

def run_one(item, nextitem=None):
    col, pm = _OutcomeCollector(item.config), item.config.pluginmanager
    pm.register(col, name="aitest-outcome-collector")
    try: item.ihook.pytest_runtest_protocol(item=item, nextitem=nextitem)
    finally: pm.unregister(col)
    return (col.worst if col.worst in ("passed", "skipped", "failed") else "error"), col.events


def run_worker_loop(scope_path, items_by_nodeid, pipe_in, pipe_out):
    for item in items_by_nodeid.values():
        _init_forked_child(item.config)
        _register_fixture_setup_recorder(item.config)
        break
    started_at, completed, ran_annotated, free_since = time.monotonic(), 0, False, time.monotonic()
    for line in pipe_in:
        text = line.rstrip("\n")
        if not text: continue
        if text == "__stop__": break
        waited_us = max(0, int((time.monotonic() - free_since) * 1_000_000))
        if text.startswith(_CHUNK_LINE_PREFIX):
            members = json.loads(text[len(_CHUNK_LINE_PREFIX):])
            if not isinstance(members, list) or len(members) < 2 or not all(isinstance(m, str) for m in members):
                raise ValueError("malformed chunk dispatch line: %r" % (text,))
        else:
            members = [text]
        chunk_items, n = [items_by_nodeid[m] for m in members], len(members)
        for i, nodeid in enumerate(members):
            recycling = n >= 2 and _should_recycle(scope_path, started_at, completed + 1)
            nextitem = None if (recycling or i == n - 1) else chunk_items[i + 1]
            get_marker = getattr(chunk_items[i], "get_closest_marker", None)
            if callable(get_marker) and get_marker("aira_mem") is not None: ran_annotated = True
            outcome, events = run_one(chunk_items[i], nextitem=nextitem)
            completed += 1
            _record_memory_sample(scope_path, nodeid, completed)
            if not recycling and i == n - 1: recycling = _should_recycle(scope_path, started_at, completed)
            if not ran_annotated and callable(get_marker) and (
                recycling or (n >= 2 and i == n - 1) or (n == 1 and (completed == 1 or completed % _ANON_SAMPLE_EVERY == 0))
            ):
                anon = _private_memory_bytes()
                if anon is not None and anon > 0:
                    for ev in reversed(events):
                        if isinstance(ev, dict) and ev.get("kind") == "logfinish":
                            ev["unannotated_anon_peak"] = anon
                            break
            free_since = _send_result(pipe_out, nodeid, outcome, events, waited_us if i == 0 else None, recycling)
            if recycling: return

def _send_result(pipe_out, nodeid, outcome, events, waited_us, recycling):
    payload = [_EVENT_LINE_PREFIX + json.dumps(_tag_tuples(ev), default=str) + "\n" for ev in events]
    line = "%s %s" % (nodeid, outcome) + (("%s%d" % (_DISPATCH_WAIT_TOKEN, waited_us)) if waited_us is not None else "") + (_RECYCLE_SUFFIX if recycling else "")
    if _fault_after_events is not None:
        pipe_out.write("".join(payload))
        pipe_out.flush()
        _fault_after_events(nodeid)
        payload = []
    payload.append(line + "\n")
    free_since = time.monotonic()
    pipe_out.write("".join(payload))
    pipe_out.flush()
    return free_since
