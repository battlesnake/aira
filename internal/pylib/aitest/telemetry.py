"""Consolidated pool summary, measurement report, Chrome trace, and confine-report telemetry."""

import json, os, subprocess, sys
from aitest.admit import _OUTER_SCOPE_SHIM_SENTINEL
from aitest.protocol import _POOL_REPORT_TIMEOUT_SECONDS, _cap_bytes, _now_wall_us, _read_cgroup_int, _read_scope_stats


def _sup_env(sup, key, default=""):
    getter = getattr(sup, "_env", None)
    if callable(getter):
        return getter(key, default)
    return os.environ.get(key, default)


def _histogram(counter): return {str(k): counter[k] for k in sorted(counter)}


def _pool_occupancy(spans, run_start_us, run_end_us):
    live = peak = 0
    for _, delta in sorted([(s, 1) for s, _ in spans] + [(e, -1) for _, e in spans]):
        live += delta
        peak = max(peak, live)
    if run_start_us is None or run_end_us is None or run_end_us <= run_start_us:
        return peak, None, None
    busy_us = sum(max(0, min(e, run_end_us) - max(s, run_start_us)) for s, e in spans)
    return peak, busy_us / (run_end_us - run_start_us), (run_end_us - run_start_us) / 1e6


def format_pool_summary(spans, run_start_us, run_end_us, cpu_s, wait_us, measured, completed):
    peak, mean, wall_s = _pool_occupancy(spans, run_start_us, run_end_us)
    workers = "live workers peak %d, mean %.2f over %.1f s" % (peak, mean, wall_s) if mean is not None else "live workers peak %d, mean unevaluated" % peak
    if cpu_s is None:
        cpu = "supervisor CPU unevaluated"
    elif wall_s:
        cpu = "supervisor CPU %.1f s (%.0f%% of one core)" % (cpu_s, 100.0 * cpu_s / wall_s)
    else:
        cpu = "supervisor CPU %.1f s" % cpu_s
    wait = (
        "workers idle waiting for dispatch %.1f s, %.1f ms per test (measured on %d of %d tests)" % (wait_us / 1e6, wait_us / 1e3 / measured, measured, completed)
        if measured else "workers idle waiting for dispatch unevaluated (measured on 0 of %d tests)" % completed
    )
    return "aitest: pool: %s; %s; %s" % (workers, cpu, wait)


def _trace_span_start(r): return r.get("start_wall_us") if r.get("request_wall_us") is None else r.get("request_wall_us")


def build_worker_trace_events(records, pid, process_label):
    events = [{"ph": "M", "name": "process_name", "pid": pid, "args": {"name": process_label}}] if process_label else []
    placeable = sorted((r for r in records if _trace_span_start(r) is not None and r.get("end_wall_us") is not None), key=_trace_span_start)
    lane_last_end, named = [], set()
    arg_keys = ("pid", "declared_rss_bytes", "peak_rss_bytes", "cgroup_peak_bytes", "cpu_user_s", "cpu_system_s", "io_read_bytes", "io_write_bytes", "scope_path", "oom", "dispatch_wait_s", "dispatches_measured")
    for rec in placeable:
        start, end = _trace_span_start(rec), rec["end_wall_us"]
        lane = next((i for i, last in enumerate(lane_last_end) if last <= start), None)
        if lane is None:
            lane = len(lane_last_end)
            lane_last_end.append(end)
        else:
            lane_last_end[lane] = end
        if lane not in named:
            named.add(lane)
            events.append({"ph": "M", "name": "thread_name", "pid": pid, "tid": lane, "args": {"name": "worker lane %d" % lane}})
        req, granted, ready = rec.get("request_wall_us"), rec.get("granted_wall_us"), rec.get("start_wall_us")
        if req is not None and granted is not None and granted > req:
            events.append({"ph": "X", "pid": pid, "tid": lane, "name": "admission wait", "ts": req, "dur": granted - req, "cname": "grey"})
        if granted is not None and ready is not None and ready > granted:
            events.append({"ph": "X", "pid": pid, "tid": lane, "name": "startup", "ts": granted, "dur": ready - granted, "cname": "light_grey"})
        active_start = ready if ready is not None else start
        events.append({"ph": "X", "pid": pid, "tid": lane, "name": "worker", "ts": active_start, "dur": max(0, end - active_start), "args": {k: rec[k] for k in arg_keys if rec.get(k) is not None}})
    return events


def observe_worker_retirement(sup, pid, state, rusage, pre_read_stats=None):
    """Single-pass retirement telemetry: reads memory.peak and memory.events at most once."""
    end_wall_us, ready_us = _now_wall_us(), state.get("start_wall_us")
    if ready_us is not None:
        sup._worker_spans.append((ready_us, end_wall_us))
    grant = state.get("grant")
    scope = grant.get("scope") if grant else None
    measure_enabled = bool(_sup_env(sup, "AIRA_AITEST_MEASURE_DIR", "").strip())
    if scope:
        peak, scope_oom = pre_read_stats if pre_read_stats is not None else _read_scope_stats(scope)
        sup._pool_scoped_workers += 1
        memory_max = _cap_bytes(grant.get("memory_max"))
        if memory_max is not None and memory_max > 0 and (sup._pool_budget is None or memory_max > sup._pool_budget):
            sup._pool_budget = memory_max
        if peak and peak > 0:
            sup._pool_peak_samples += 1
            if sup._pool_peak_max is None or peak > sup._pool_peak_max:
                sup._pool_peak_max = peak
        if scope_oom:
            sup._pool_peak_oom = True
        if scope_oom is None:
            sup._oom_group_kills = None
        elif scope_oom and sup._oom_group_kills is not None:
            sup._oom_group_kills += 1
        if measure_enabled:
            sup._pool_peak_records.append({"peak": peak, "memory_max": memory_max, "oom": scope_oom, "scope_path": scope})
    else:
        peak = scope_oom = None
        sup._oom_group_kills = None
    if measure_enabled:
        rec = {
            "pid": pid, "request_wall_us": state.get("request_wall_us"), "granted_wall_us": state.get("granted_wall_us"),
            "start_wall_us": ready_us, "end_wall_us": end_wall_us, "declared_rss_bytes": state.get("reservation"),
            "scope_path": scope, "cgroup_peak_bytes": peak, "oom": scope_oom,
            "dispatch_wait_s": state["dispatch_wait_us"] / 1e6 if state.get("dispatches_measured") else None,
            "dispatches_measured": state.get("dispatches_measured", 0),
        }
        if rusage is not None:
            rec.update({"peak_rss_bytes": rusage.ru_maxrss * 1024, "cpu_user_s": rusage.ru_utime, "cpu_system_s": rusage.ru_stime, "io_read_bytes": rusage.ru_inblock * 512, "io_write_bytes": rusage.ru_oublock * 512})
        sup._worker_trace_records.append(rec)


def pool_summary_fields(sup, honest):
    peak, mean, wall_s = _pool_occupancy(sup._worker_spans, sup._run_start_wall_us, sup._run_end_wall_us)
    drain_s = max(0, sup._run_end_wall_us - sup._queue_empty_wall_us) / 1e6 if (sup._queue_empty_wall_us is not None and sup._run_end_wall_us is not None) else None
    return {
        "live_workers_peak": peak, "live_workers_mean": honest(mean), "run_wall_s": honest(wall_s),
        "supervisor_cpu_s": honest(sup._run_cpu_s),
        "dispatch_wait_s": honest(sup._dispatch_wait_us / 1e6 if sup._dispatches_measured else None),
        "dispatches_measured": sup._dispatches_measured, "tests_completed": sup._tests_completed,
        "batch_cap": sup._batch_cap, "chunk_lengths_cut": _histogram(sup._chunk_lengths_cut),
        "chunk_lengths_run": _histogram(sup._chunk_lengths_run), "drain_s": honest(drain_s),
        "worker_crashes": sup._worker_crashes, "mid_chunk_crashes": sup._mid_chunk_crashes,
        "oom_group_kills": honest(sup._oom_group_kills), "unstarted_requeued": sup._unstarted_requeued,
    }


def _run_confine_report(argv):
    try:
        subprocess.run(argv, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=_POOL_REPORT_TIMEOUT_SECONDS, close_fds=True)
    except (OSError, subprocess.SubprocessError):
        pass


def report_pool_usage(sup, command=None):
    anon_peak = sup._pool_unannotated_anon_peak
    has_anon = anon_peak is not None and anon_peak > 0
    if command is None:
        command = _sup_env(sup, "AIRA_AITEST_WORKER_ADMIT_CMD", "")
    if not command or command.strip() == "/proc/self/exe" or (sup._pool_scoped_workers == 0 and not has_anon):
        return
    sig, root_key = sup._pool_subject_key(), sup._pool_rootdir_key()
    repo = _sup_env(sup, "AIRA_AITEST_REPO", "").strip()
    base = [command, "confine-report", "--kind", "pytest-worker"]
    repo_args = ["--repo", repo] if repo else []
    budget_args = []
    if sup._pool_budget is not None:
        origin = getattr(sup, "_worker_overhead_origin", None) or ("set" if _sup_env(sup, "AIRA_AITEST_WORKER_OVERHEAD_BYTES") else "default")
        budget_args = ["--budget", str(sup._pool_budget), "--budget-basis", "cap:aitest:overhead-env:" + origin]
    if sup._pool_scoped_workers > 0 and sig:
        argv = base + ["--signature", sig] + repo_args
        if sup._pool_peak_max is not None:
            argv += ["--peak-rss", str(sup._pool_peak_max)]
        if has_anon and sig == root_key:
            argv += ["--anon-peak", str(anon_peak)]
        _run_confine_report(argv + budget_args + (["--oom"] if sup._pool_peak_oom else []))
    if has_anon and root_key and (sup._pool_scoped_workers == 0 or sig != root_key):
        _run_confine_report(base + ["--signature", root_key] + repo_args + ["--anon-peak", str(anon_peak)] + budget_args)


def _write_measure_json(filename, payload, label, measure_dir=None):
    if measure_dir is None:
        measure_dir = os.environ.get("AIRA_AITEST_MEASURE_DIR", "").strip()
    if not measure_dir:
        return
    try:
        os.makedirs(measure_dir, exist_ok=True)
        with open(os.path.join(measure_dir, filename), "w", encoding="utf-8") as handle:
            json.dump(payload, handle, indent=2, sort_keys=True)
            handle.write("\n")
    except OSError as exc:
        sys.stderr.write("aira aitest: could not write %s under %s: %s\n" % (label, measure_dir, exc))


def emit_measurement_report(sup):
    measure_dir = _sup_env(sup, "AIRA_AITEST_MEASURE_DIR", "").strip()
    if not measure_dir:
        return
    honest = lambda v: v if v is not None else "unevaluated"
    sup_peak = _read_cgroup_int(os.path.join(sup.outer_scope, "memory.peak")) if (sup.outer_scope and sup.outer_scope != _OUTER_SCOPE_SHIM_SENTINEL) else None
    report = {
        "supervisor_peak_rss": honest(sup_peak), "worker_peak_rss_max": honest(sup._pool_peak_max),
        "worker_peak_rss_samples": [{"peak": honest(r["peak"]), "memory_max": honest(r["memory_max"]), "oom": honest(r["oom"]), "scope_path": r["scope_path"]} for r in sup._pool_peak_records],
        "worker_peak_rss_sample_count": sup._pool_peak_samples, "scoped_workers": sup._pool_scoped_workers,
        "worker_budget": honest(sup._pool_budget), "oom_group_killed": sup._pool_peak_oom,
        **pool_summary_fields(sup, honest),
    }
    _write_measure_json("pool-report-%d.json" % os.getpid(), report, "measurement report", measure_dir=measure_dir)


def emit_worker_trace(sup):
    measure_dir = _sup_env(sup, "AIRA_AITEST_MEASURE_DIR", "").strip()
    if not measure_dir:
        return
    suffix = ", %s" % os.path.basename(sup.outer_scope.rstrip("/")) if (sup.outer_scope and sup.outer_scope != _OUTER_SCOPE_SHIM_SENTINEL) else ""
    events = build_worker_trace_events(sup._worker_trace_records, os.getpid(), "aitest pool (pid %d%s)" % (os.getpid(), suffix))
    _write_measure_json("aitest-trace-%d.json" % os.getpid(), {"traceEvents": events, "displayTimeUnit": "ms"}, "worker trace", measure_dir=measure_dir)
