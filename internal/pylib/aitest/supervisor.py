import collections
import errno
import heapq
import json
import os
import select
import selectors
import signal
import subprocess
import sys
import time
import urllib.parse

from aitest.worker import (
    _CHUNK_LINE_PREFIX,
    _DEFAULT_MAX_TESTS,
    _DISPATCH_WAIT_TOKEN,
    _EVENT_LINE_PREFIX,
    _RECYCLE_SUFFIX,
    _ensure_measure_dir,
    _env_int,
    _exit_child,
    _untag_tuples,
    _warn_invalid_env,
    fork_worker,
    run_worker_loop,
)


_STOP_LINE = "__stop__"
# AIRA-372: the chunk cap. Unset or 1 = batching off (queue and wire unchanged).
_BATCH_ENV = "AIRA_AITEST_BATCH_MAX_TESTS"
_DENIAL_RETRY_SECONDS = 1.0
# S15. The non-blocking PROBE's --max-wait. The daemon reads max_wait_ms
# present-and-zero as a SNAPSHOT: it reports the unified ledger's current headroom
# (available_bytes / available_cpu), reserves nothing, and NEVER grants. This
# replaced AIRA-64's try-acquire, which COULD grant a worker speculatively; under
# S15 the supervisor sizes pool growth from the reported headroom instead (see
# _probe_available / _try_grow_one), then issues a real claim only when there is
# room. Issued from this module's SINGLE-THREADED dispatch loop, so it is read with
# a short bounded grace and never waits on another job's critical section.
_SPECULATIVE_MAX_WAIT = "0s"
# How often the dispatch loop may issue one speculative growth probe. Checked on
# EVERY loop iteration rather than only on the select() timeout: a suite whose
# tests complete in well under a second keeps result and pidfd descriptors
# continuously ready, so the timeout branch may never be taken at all and a
# probe attached to it would never fire (Sol plan-review).
_GROWTH_PROBE_INTERVAL_SECONDS = 1.0

# AIRA-180. The pool-usage subject key separator. It is NOT the NUL byte a
# confine ResourceSignature joins with, for one hard reason: this key travels as
# an argv element to the `aira confine-report` CLI face (S17; formerly a
# separately-named relay), and argv strings are NUL-terminated -- a NUL would
# silently truncate the key at the first separator, collapsing every pool in a
# repository into one subject. \x1f (ASCII unit separator) is argv-safe and just
# as absent from real paths and pytest arguments.
_POOL_KEY_SEPARATOR = "\x1f"
# One relay invocation per RUN (not per worker), so this bound is generous
# without ever sitting on the dispatch loop.
_POOL_REPORT_TIMEOUT_SECONDS = 10.0


def _cap_bytes(value):
    """A worker grant's memory cap as an int, or None when it cannot be read.

    The grant carries a STRING in production and an int in some fixtures; both
    convert. None (never 0) means "could not be established"."""
    if isinstance(value, int):
        return value
    try:
        return int(str(value).strip())
    except (TypeError, ValueError):
        return None


def _read_cgroup_int(path):
    """One non-negative integer from a cgroup file, or None.

    None means "could not be established" and is propagated as such: this whole
    capture path records an absence rather than a zero, because a fabricated
    zero peak would make a pool look infinitely over-provisioned to the
    classifier that reads it."""
    try:
        # errors="replace" for the same reason _describe_worker_death uses it: a
        # decode failure is a ValueError, which OSError does not catch, and must
        # not take the dispatch loop down.
        with open(path, encoding="ascii", errors="replace") as handle:
            raw = handle.read()
    except OSError:
        return None
    try:
        value = int(raw.strip())
    except ValueError:
        return None
    return value if value >= 0 else None


def _now_wall_us():
    """Absolute Unix-epoch microseconds — the Gantt's wall-clock axis (AIRA-259).
    Absolute (not monotonic) so aitest's per-worker spans share ONE axis with the
    gate harness's phase/leg spans, which compose in a single Perfetto view."""
    return int(time.time() * 1_000_000)


def _trace_span_start(record):
    """The wall-µs a worker's timeline span begins: its admission request if
    known, else when it became ready. None when neither is established."""
    start = record.get("request_wall_us")
    if start is None:
        start = record.get("start_wall_us")
    return start


def _trace_args(record):
    """The honest arg bag for a worker's active span: every established resource
    field, and NONE that is unevaluated (absent = no-data, never a fabricated 0)."""
    args = {}
    for key in (
        "pid", "declared_rss_bytes", "peak_rss_bytes", "cgroup_peak_bytes",
        "cpu_user_s", "cpu_system_s", "io_read_bytes", "io_write_bytes",
        "scope_path", "oom",
        # AIRA-344 (additive): this worker's measured wait for dispatch.
        "dispatch_wait_s", "dispatches_measured",
    ):
        value = record.get(key)
        if value is not None:
            args[key] = value
    return args


def _split_dispatch_wait(line):
    """(line without the AIRA-344 wait token, the wait in µs or None).

    Only the LAST space-separated field can be the token -- the worker puts it right
    after the outcome -- so the token's text inside a nodeid is never mistaken for it.
    A line without the token (a test double, an older fake) comes back unchanged with
    None: unmeasured, never a 0 wait. A malformed value is stripped (it must not reach
    the outcome field) and also reads None."""
    head, sep, tail = line.rpartition(" ")
    marker = _DISPATCH_WAIT_TOKEN.lstrip(" ")
    if not sep or not tail.startswith(marker):
        return line, None
    value = tail[len(marker):]
    # isascii() too: str.isdigit() accepts digits int() refuses (e.g. "²"), and a
    # ValueError here would escape _drain_worker and end the whole run.
    return head, (int(value) if value.isascii() and value.isdigit() else None)


def _histogram(counter):
    """A Counter of lengths as a JSON object {"<length>": count}, ascending."""
    return {str(length): counter[length] for length in sorted(counter)}


def _pool_occupancy(spans, run_start_us, run_end_us):
    """(peak live workers, time-weighted mean live workers or None, run wall s or None)
    over (start_us, end_us) worker spans. Ends sort before starts at the same instant, so
    a retire-and-replace is one live worker, not two. Spans are clipped to the run window;
    without a positive window the mean and wall are None (unevaluated)."""
    edges = sorted([(start, 1) for start, _ in spans] + [(end, -1) for _, end in spans])
    live = peak = 0
    for _, delta in edges:
        live += delta
        peak = max(peak, live)
    if run_start_us is None or run_end_us is None or run_end_us <= run_start_us:
        return peak, None, None
    busy_us = sum(max(0, min(end, run_end_us) - max(start, run_start_us)) for start, end in spans)
    return peak, busy_us / (run_end_us - run_start_us), (run_end_us - run_start_us) / 1e6


def format_pool_summary(spans, run_start_us, run_end_us, cpu_s, wait_us, measured, completed):
    """The one-line pool summary (AIRA-344), PURE. spans: (start_us, end_us) per worker
    life (ready to retired, wall-clock µs); the run window is [run_start_us, run_end_us];
    cpu_s is the supervisor's own CPU over that window; wait_us/measured: the summed
    worker-measured dispatch wait and how many completed tests carried one.

    Honest: a figure that was not established reads "unevaluated", never 0 -- the mean
    without a run window, the CPU when it was not read, the wait when no test was
    measured. Peak counts a retire and a start at the same instant as a replacement
    (ends sort before starts), not as two live workers."""
    peak, mean, wall_s = _pool_occupancy(spans, run_start_us, run_end_us)
    if mean is not None:
        workers = "live workers peak %d, mean %.2f over %.1f s" % (peak, mean, wall_s)
    else:
        workers = "live workers peak %d, mean unevaluated" % peak
    if cpu_s is None:
        cpu = "supervisor CPU unevaluated"
    elif wall_s:
        cpu = "supervisor CPU %.1f s (%.0f%% of one core)" % (cpu_s, 100.0 * cpu_s / wall_s)
    else:
        cpu = "supervisor CPU %.1f s" % cpu_s
    if measured:
        wait = "workers idle waiting for dispatch %.1f s, %.1f ms per test (measured on %d of %d tests)" % (
            wait_us / 1e6, wait_us / 1e3 / measured, measured, completed,
        )
    else:
        wait = "workers idle waiting for dispatch unevaluated (measured on 0 of %d tests)" % completed
    return "aitest: pool: %s; %s; %s" % (workers, cpu, wait)


def build_worker_trace_events(records, pid, process_label):
    """Chrome Trace Event Format events for the per-worker Gantt (AIRA-259).

    PURE: no clocks, no I/O. Records already carry absolute epoch-µs timestamps.
    Workers are interval-packed into lanes (tid) so a recycled worker stacks into
    a freed lane and the timeline reads as ~concurrency rows — the systemd-analyze
    plot look — rather than one row per fork. Each worker gets up to three spans on
    its lane: "admission wait" (request→granted — the RAM-gated queue, deploy's
    headline insight, which dominates when the slice is contended), "startup"
    (granted→ready — fork + placement ack), and "worker" (ready→retired — active,
    carrying the honest resource args). request/granted are None on a fallback
    worker (ungoverned, no admission step), so it gets only the active span.

    Honest limits of the picture: (1) admission wait exists only where a worker was
    actually acquired through the daemon — an empty-pool blocking claim (run start,
    last-worker replace) or a granted growth claim; where a LIVE-pool growth probe
    finds no room, nothing spawns, so RAM-gated queueing there shows as lane GAPS,
    not a lead-in. (2) ts is an ABSOLUTE wall-clock (to share the gate harness's
    axis); a backwards clock step is clamped to a zero-duration span rather than
    dropping the worker, and can rarely place a span fractionally under a lane-mate."""
    events = []
    if process_label:
        events.append({"ph": "M", "name": "process_name", "pid": pid, "args": {"name": process_label}})
    placeable = [
        r for r in records
        if _trace_span_start(r) is not None and r.get("end_wall_us") is not None
    ]
    placeable.sort(key=_trace_span_start)
    lane_last_end = []
    named_lanes = set()
    for record in placeable:
        start = _trace_span_start(record)
        end = record["end_wall_us"]
        lane = None
        for index, last_end in enumerate(lane_last_end):
            if last_end <= start:
                lane = index
                break
        if lane is None:
            lane = len(lane_last_end)
            lane_last_end.append(end)
        else:
            lane_last_end[lane] = end
        if lane not in named_lanes:
            named_lanes.add(lane)
            events.append({
                "ph": "M", "name": "thread_name", "pid": pid, "tid": lane,
                "args": {"name": "worker lane %d" % lane},
            })
        request = record.get("request_wall_us")
        granted = record.get("granted_wall_us")
        ready = record.get("start_wall_us")
        # admission wait (request→granted): the RAM-gated queue.
        if request is not None and granted is not None and granted > request:
            events.append({
                "ph": "X", "pid": pid, "tid": lane, "name": "admission wait",
                "ts": request, "dur": granted - request, "cname": "grey",
            })
        # startup (granted→ready): fork + placement ack, distinct from the queue.
        if granted is not None and ready is not None and ready > granted:
            events.append({
                "ph": "X", "pid": pid, "tid": lane, "name": "startup",
                "ts": granted, "dur": ready - granted, "cname": "light_grey",
            })
        # active (ready→retired). dur clamped to >= 0 so a backwards clock step
        # never DROPS a worker that ran (it would vanish from the picture);
        # max(0, ...) keeps the span honestly, at worst zero-duration.
        active_start = ready if ready is not None else start
        events.append({
            "ph": "X", "pid": pid, "tid": lane, "name": "worker",
            "ts": active_start, "dur": max(0, end - active_start), "args": _trace_args(record),
        })
    return events


def _scope_oom_group_killed(scope):
    """True/False if this scope's own memory.events settles the question,
    else None.

    Attribution is sound because memory.events counters are per-scope and
    propagate only upward: oom_group_kill > 0 on THIS scope means THIS scope's
    own memory.oom.group fired, not an ancestor's. Factored out of
    _describe_worker_death so the pool-usage capture reads the same file the
    same way rather than growing a second, drifting parser."""
    if not scope:
        return None
    try:
        with open(
            os.path.join(scope, "memory.events"), encoding="ascii", errors="replace"
        ) as handle:
            events = handle.read()
    except OSError:
        return None
    for line in events.splitlines():
        parts = line.split()
        if len(parts) == 2 and parts[0] == "oom_group_kill":
            try:
                return int(parts[1]) > 0
            except ValueError:
                return None
    return None
# AIRA-92 / S16. The supervisor is SINGLE-THREADED: while it is blocked reading a
# worker-admit relay it drains no worker's result pipe and dispatches no queued
# nodeid to an idle worker. The invariant that keeps that safe under S15 is:
# NO read on a LIVE pool is unbounded.
#
#  - A PROBE (--max-wait 0s, non-blocking snapshot) and a GROWTH CLAIM (issued only
#    after a probe showed room) are read with this SHORT grace. A growth claim that
#    loses the race -- another job took the room in the gap between probe and claim,
#    so the daemon now blocks the claim indefinitely (S15 removed the daemon/transport
#    timeout) -- times out here to a denial and skips the tick, so it can never freeze
#    the dispatch loop for more than the grace while live workers wait for nodeids.
#  - An EMPTY-POOL blocking claim (run() startup's first worker, and _replace_worker's
#    last-worker case) is read UNBOUNDED -- there are no live workers to starve, and a
#    saturated-but-reachable daemon genuinely warrants an indefinite wait rather than a
#    silent fall back to unconfined. It is kept non-silent by a periodic stderr notice
#    emitted from inside the read (see _read_line_blocking_with_progress), never by a
#    timeout.
#
# S15 deleted the old max-wait-DERIVED bound (a blocking claim now has no daemon-side or
# transport timeout at all, design §4/§6), and with it _parse_max_wait_seconds and the
# Go-duration parser: the bound is no longer a function of --max-wait, it is this fixed
# grace on the live-pool paths and nothing on the empty-pool path.
#
# It is deliberately SHORT (5s, was 15s): under S15 it is the ONLY bound on a growth
# claim (there is no transport timeout behind it any more), and it is exactly how long a
# lost-race growth claim can freeze the single-threaded dispatch loop -- so it must stay
# small. After a probe just showed room a grant is a millisecond round trip; not getting
# one inside 5s means the room is genuinely gone, and skipping the tick to retry a second
# later is the right answer, not waiting longer.
_ADMIT_READ_GRACE_SECONDS = 5.0
# How often the UNBOUNDED empty-pool claim reminds stderr it is still waiting on a
# reachable-but-saturated daemon (or riding out a daemon restart). A stuck run must
# never be SILENT, even though it must also never fall back to unconfined just because
# the wait is long.
_ADMIT_BLOCKING_WARN_SECONDS = 30.0
# The post-fork placement ack is pure interpreter work in the child -- close
# inherited fds, fdopen two pipes, write one line -- with no test code and no
# daemon round trip in it. A minute is orders of magnitude more than that costs
# even on a thrashing box, so a timeout here means the child is genuinely
# wedged, not merely slow.
_PLACEMENT_ACK_TIMEOUT_SECONDS = 60.0
# Bound on waiting for an already-signalled child or a released relay to
# actually go away, before escalating to SIGKILL. Reaching this is abnormal;
# blocking on it forever is worse.
_REAP_TIMEOUT_SECONDS = 5.0

# A sentinel distinct from None, for dict lookups where "the key is absent" and
# "the value is None" must not be conflated. See _pool_covers_the_queue.
_UNKNOWN = object()

# AIRA-230 (v0.7 S1 / v7-2). The per-test annotation default for a nodeid with no
# aira_mem marker: the *incremental* peak RSS assumed on top of the warm-import
# baseline (spec 4.1). 256 MiB is a STARTING POINT, NOT a measured value -- v7-4
# measures the COW baseline and sets it (spec OD4); do not treat it as load-bearing.
# Overridable via AIRA_AITEST_DEFAULT_BYTES through the shared size grammar.
_DEFAULT_ANNOTATION_BYTES = 256 << 20

# AIRA-235 (v0.7 S2b). The per-worker warm-import OVERHEAD every worker reserves
# on top of a test's declared INCREMENTAL aira_mem (spec 4.1: aira_mem is the peak
# RSS increment above the warm-import baseline). 512 MiB == today's flat per-worker
# reserve (_resolve_estimated_bytes, known not to OOM), so an UNANNOTATED worker
# reserves exactly 512 (== today, provably no regression) and an annotated worker
# reserves aira_mem + 512 >= today's reserve. Overridable via
# AIRA_AITEST_WORKER_OVERHEAD_BYTES through the shared size grammar.
_DEFAULT_WORKER_OVERHEAD_BYTES = 512 << 20

# AIRA-261. The per-test CPU-core reservation an UNANNOTATED worker charges — one core,
# matching the daemon's DefaultConfineCPUCores. An @aira_cpu(N) test charges N (ABSOLUTE,
# not floor+increment: the worker's peak core demand IS N cores). Kept here so the
# supervisor and the daemon agree on the unannotated floor without importing the runner.
_DEFAULT_CPU_CORES = 1

# AIRA-261 Phase B. The relative scheduling-cost rank an UNANNOTATED test gets -- one unit
# (a median test). aira_time is a pure ORDERING key (LPT), never a reservation, so unlike the
# cpu/mem floors this default carries no admission meaning: with every test at 1 the dispatch
# order is byte-identical to before aira_time existed.
_DEFAULT_TIME_COST = 1


def _env_bytes(name, default):
    """A byte-count tunable override using the shared AIRA_AITEST_ESTIMATED_BYTES
    grammar (1024-based units; a bare int is bytes). Unset -> the default,
    SILENTLY (unset is not a mistake). A NON-EMPTY value that does not parse is a
    typo -> WARN and use the default rather than silently swallowing it (the
    AIRA-223 discipline). A parsed non-negative value is used as-is; 0 is a
    legitimate "no band / no charge" setting the branch-exit gate uses to pin the
    admitted-pool count."""
    raw = os.environ.get(name, "")
    if not raw.strip():
        return default
    # Local import: aitest/__init__.py imports Supervisor only inside a function,
    # so the package is fully initialised before this ever runs -- no import cycle.
    from aitest import _parse_estimated_bytes
    value, ok = _parse_estimated_bytes(raw)
    if not ok:
        sys.stderr.write(
            "aira aitest: %s=%r is not a valid size; using the %d-byte default "
            "(K/M/G/T are powers of 1024)\n" % (name, raw, default)
        )
        return default
    return value


def _env_seconds(name, default):
    """A positive float override, or the pinned default. A malformed or
    non-positive value falls back to the default rather than disabling the
    bound: an unbounded read is the bug this exists to prevent, so no operator
    typo may ever reintroduce one."""
    raw = os.environ.get(name, "")
    if not raw:
        return default
    try:
        value = float(raw)
    except ValueError:
        sys.stderr.write(
            "aira aitest: %s has invalid value %r; using default %r\n" % (name, raw, default)
        )
        return default
    if value <= 0:
        sys.stderr.write(
            "aira aitest: %s must be positive (got %r); using default %r\n" % (name, raw, default)
        )
        return default
    return value


def _read_line_deadline(fd, timeout):
    """Read one newline-terminated line from a raw fd, bounded by timeout.

    Returns (line, timed_out). A timeout returns ("", True) -- whatever partial
    bytes arrived are deliberately discarded, because the only caller (the
    worker-admit outcome line) has no use for half a record and must not
    attribute meaning to one.

    Reads the RAW fd rather than a buffered readline for the same reason
    _drain_available_lines does: a buffered wrapper can hold bytes select()
    cannot see. Over-reading past this line's newline is safe here specifically
    because `aira worker-admit` writes exactly one stdout line and then blocks
    on its own stdin reaching EOF (cmd/aira/main.go:1092-1105) -- there is never
    a second line to lose."""
    buf = b""
    deadline = time.monotonic() + timeout
    selector = selectors.DefaultSelector()
    try:
        selector.register(fd, selectors.EVENT_READ)
        while b"\n" not in buf:
            remaining = deadline - time.monotonic()
            if remaining <= 0 or not selector.select(remaining):
                return "", True
            try:
                chunk = os.read(fd, 65536)
            except BlockingIOError:
                continue
            if not chunk:
                break
            buf += chunk
    finally:
        selector.close()
    line, sep, _ = buf.partition(b"\n")
    # "replace", not "strict": a stray non-UTF-8 byte must degrade to an
    # unrecognized line handled by the caller's existing malformed-response
    # guards, never an uncaught UnicodeDecodeError that loses the whole run.
    return (line.decode("utf-8", "replace") if sep else ""), False


def _read_line_blocking_with_progress(fd, warn_every):
    """Read one newline-terminated line from a raw fd, UNBOUNDED, emitting a
    periodic "still waiting" notice to stderr every warn_every seconds.

    Returns (line, False) -- the second element is always False, matching
    _read_line_deadline's shape so a caller can treat both uniformly, but this
    read NEVER reports a timeout: it is used ONLY for the empty-pool blocking
    claim (S16), where a saturated-but-reachable daemon (or one being ridden out
    across a restart) genuinely warrants an indefinite wait rather than a silent
    fall back to unconfined. There are no live workers to starve while it blocks,
    which is the whole reason this path may be unbounded where every live-pool
    read is not.

    An EOF with no newline returns ("", False): the relay exited without a grant
    line, which the caller (acquire_worker) already treats as "no daemon", never
    as a grant. The periodic notice is what keeps a long wait honest and visible
    -- the S13 confine precedent for a bounded-but-slow admission wait -- without
    ever converting the wait into a timeout that would strip containment."""
    buf = b""
    start = time.monotonic()
    next_warn = start + warn_every
    selector = selectors.DefaultSelector()
    try:
        selector.register(fd, selectors.EVENT_READ)
        while b"\n" not in buf:
            now = time.monotonic()
            if not selector.select(max(0.0, next_warn - now)):
                sys.stderr.write(
                    "aira aitest: still waiting for worker admission (daemon reachable, "
                    "waited %.0fs) -- containment preserved, not falling back to unconfined\n"
                    % (time.monotonic() - start)
                )
                next_warn += warn_every
                continue
            try:
                chunk = os.read(fd, 65536)
            except BlockingIOError:
                continue
            if not chunk:
                break
            buf += chunk
    finally:
        selector.close()
    line, sep, _ = buf.partition(b"\n")
    # "replace", not "strict", for the identical reason _read_line_deadline gives.
    return (line.decode("utf-8", "replace") if sep else ""), False


def _terminate_process(process):
    """Release a subprocess we are done with, without ever blocking forever on
    it. Escalates to SIGKILL rather than swallowing a timed-out wait and leaving
    a live process behind."""
    if process is None:
        return
    try:
        process.wait(timeout=_env_seconds("AIRA_AITEST_REAP_TIMEOUT", _REAP_TIMEOUT_SECONDS))
        return
    except Exception:
        pass
    try:
        process.kill()
    except Exception:
        pass
    try:
        process.wait(timeout=_env_seconds("AIRA_AITEST_REAP_TIMEOUT", _REAP_TIMEOUT_SECONDS))
    except Exception:
        # Nothing further is safe or useful here; never abort a run over the
        # cleanup of a process whose work is already finished.
        pass


def _reap_child(pid):
    """Reap (os.wait4) a child we expect to be exiting, bounded, escalating to
    SIGKILL. Returns the reaped child's resource usage (os.wait4's struct_rusage),
    or None when it could not be reaped (a zombie we gave up on, or already reaped).

    The unbounded os.waitpid() this replaces sat directly on the dispatch loop
    (retirement, recycle, shutdown), so a child that reported its result and
    then wedged on the way out -- a coverage save, a wedged atexit, an
    uninterruptible page-fault wait under memory pressure -- froze the whole
    supervisor exactly as a wedged relay does.

    AIRA-259: os.wait4 (same reaping semantics as os.waitpid, plus rusage) is what
    lets the per-worker Gantt trace record real peak RSS / CPU / block-I/O without
    a worker-side self-report. rusage is populated by the kernel even for a
    SIGKILLed or crashed child, so a crashed worker still reports real numbers --
    the case a /proc self-read (the worker is gone by retirement) could not."""
    deadline = time.monotonic() + _env_seconds("AIRA_AITEST_REAP_TIMEOUT", _REAP_TIMEOUT_SECONDS)
    killed = False
    while True:
        try:
            done, _, rusage = os.wait4(pid, os.WNOHANG)
        except ChildProcessError:
            return None
        if done:
            return rusage
        if time.monotonic() >= deadline:
            if killed:
                # It has been SIGKILLed and still is not reapable. Leaving a
                # zombie is strictly better than never returning to the loop.
                return None
            try:
                os.kill(pid, signal.SIGKILL)
            except OSError:
                return None
            killed = True
            deadline = time.monotonic() + _env_seconds("AIRA_AITEST_REAP_TIMEOUT", _REAP_TIMEOUT_SECONDS)
        time.sleep(0.01)


class WorkerAdmitUnavailable(Exception):
    """Daemon-backed admission is not usable FOR THIS RUN: a dial failure,
    a relay the host could not launch, a client/daemon protocol-version
    skew, or an outer scope that is not a real daemon-admitted scope at
    all. Together with WorkerPlacementFailed it is one of exactly two
    classes that CAN disable daemon-backed admission for the rest of the
    run (_disable_daemon).

    S16 refined WHEN it does: only on an EMPTY-POOL blocking claim (run()
    startup, _replace_worker's last worker) is an Unavailable honoured as
    "the daemon is gone" and allowed to disable. On any LIVE-POOL path (a
    growth probe or a growth claim, _try_grow_one) it is treated as a
    transient and the tick is skipped WITHOUT disabling -- because a
    daemon RESTART briefly refuses a dial (a sub-second window), and a
    lease already held is re-anchored transparently by the Go relay across
    that restart, so treating a growth-path Unavailable as fatal would
    strip RAM containment from the rest of the run over a transient the
    rest of the pool never even noticed. (Accepted residual: an empty-pool
    claim whose dial lands exactly in that window still disables; rare, as
    claims happen only at startup / last-worker.)

    The relay reports this as class=admission-unusable. The class names
    the disposition, not a diagnosis of the daemon's health -- the
    unbounded-outer-scope case reaches it with a perfectly healthy daemon
    (design spec section 3.7)."""
    pass


class WorkerAdmitDenied(Exception):
    """The daemon IS reachable and answered, there is simply no room or no
    answer right now: class=contended. Covers "denied" (budget genuinely
    exhausted at this instant), "timeout" (the request waited out its full
    window -- busy, not down), and "unevaluated" (a live memory read could
    not be established on an otherwise-reachable daemon; AIRA-38 and
    AIRA's own "report unevaluated, never a fake pass" rule). Means "don't
    add a worker at this moment", never "abandon containment for the rest
    of the run"."""
    pass


class WorkerAdmitTerminal(Exception):
    """Base class for the two verdicts that are permanent for the affected
    queued work while leaving the daemon available: the queue is marked
    unevaluated, nothing is retried, and nothing runs unconfined. Callers
    catch this base rather than either subclass, so a new terminal class
    can never be silently dropped into the retry path."""
    pass


class WorkerAdmitRequestInvalid(WorkerAdmitTerminal):
    """A verdict that no amount of retrying or waiting can change, from a
    daemon that is answering perfectly well: class=request-invalid.
    Retrying would wait forever against a healthy daemon, while falling back
    to an unconfined worker would silently remove RAM containment for the
    rest of the run -- so this is terminal for the affected queued work and
    nothing else.

    It was called WorkerAdmitRequestTooLarge, which AIRA-45 recorded as an
    actively misleading diagnostic even before AIRA-39: it was already
    raised for protocol-level argument rejections and version skew, neither
    of which is a sizing problem. AIRA-39 then added a member that is
    not about the request at all -- worker-scope-create-failed is a
    daemon-side cgroupfs fact about the outer scope. The name now matches
    the class token exactly, which is the same one-vocabulary rule the rest
    of this channel follows. (S2a deleted worker-id-space-exhausted: worker
    ids are unique by construction, so there is no id space to exhaust.)

    Current members: the daemon's exceeds-ceiling (this request's
    estimated-byte sizing can never fit under the outer scope's cap even
    with zero contention), its worker-scope-create-failed verdict, its
    protocol-level argument rejection, and the CLI's own pre-dial argument
    validation."""
    pass


class WorkerAdmitContractViolation(WorkerAdmitTerminal):
    """The relay and this supervisor disagree about the outcome channel
    itself: class=contract-violation. Raised for an outcome line that does
    not parse, a state or class outside the catalogue, a state/class pair
    that contradicts itself, a granted line missing its placement fields,
    an unintelligible daemon frame, or a daemon error code the relay does
    not know.

    It is deliberately terminal-and-loud rather than a fallback. The whole
    point of the structured channel (AIRA-42) is that an unrecognised
    shape must never be resolved into "the daemon is gone" and used to
    strip RAM containment from the rest of the suite, which is exactly
    what the substring classifier this replaced did by default."""
    pass


class WorkerPlacementFailed(Exception):
    """place_self() never completed (or its child-side placement ack never
    arrived) -- the forked child died before we could confirm it actually
    joined its granted cgroup scope. Distinct from a worker that WAS placed
    and crashed later mid-test (Task 15's _handle_worker_exit path): a
    placement failure means the admitted grant was never even used for a
    test. The second of the two containment-stripping classes.

    AIRA-39 removed the relay's own producer of class=placement-failed: the
    CLI no longer creates the worker scope, so a creation failure is now the
    daemon's worker-scope-create-failed verdict (WorkerAdmitRequestInvalid)
    rather than a local placement failure discovered after a grant. This
    supervisor's own fork/ack path above is therefore the only thing that
    raises this today, and class=placement-failed remains its name on the
    channel."""
    pass


# ---------------------------------------------------------------------------
# The worker-admit outcome channel.
#
# `aira worker-admit` writes exactly ONE machine-readable line to stdout in
# every outcome, grant or not:
#
#   aira-worker-admit state=<enum> class=<enum> reason=<token> [grant fields]
#                     [detail=<query-escaped free text>]
#
# `class` is the load-bearing field and maps to exactly one exception below by
# EXACT dictionary lookup. Nothing here inspects prose. This replaced eleven
# substring probes over the relay's stderr sentence whose fallthrough default
# was WorkerAdmitUnavailable -- i.e. whose default was to abandon RAM
# containment for the rest of the suite whenever the Go side reworded an error
# (AIRA-42; six recorded recurrences of "add one more substring").
#
# The two catalogues below are the Python half of a vocabulary defined once in
# Go (internal/runner/worker_admit_outcome.go).
# TestWorkerAdmitOutcomeVocabularyMatchesTheSupervisor (internal/pylib) holds
# the two equal in both directions, so drift fails the build instead of
# misclassifying at runtime.
# ---------------------------------------------------------------------------

_OUTCOME_MARKER = "aira-worker-admit"

# AIRA-235. The one reason TOKEN the supervisor branches on structurally: the
# empty-pool bootstrap treats a request-invalid carrying this reason as "this ONE
# test cannot fit under the slice ceiling even alone" and marks only that nodeid
# unevaluated, where every other terminal drains the whole queue. Mirrors Go's
# runner.WorkerAdmitReasonExceedsCeiling; the vocabulary-lockstep test holds the two
# equal so a rename on either side fails the build rather than silently disabling the
# per-nodeid path. (ACCEPTED coverage gap, reviewer-signed: the daemon shares this
# token between a static ">ceiling alone" and a jobs-scaled ">ceiling right now given
# other sessions", so a runnable near-whole-slice test MAY be per-nodeid unevaluated
# under cross-session contention -- no worse than today's flat-512 whole-queue drain
# on the same axis, and splitting it would need a daemon change, out of scope.)
WORKER_ADMIT_REASON_EXCEEDS_CEILING = "exceeds-ceiling"

# The ci-shim outer-scope sentinel (runner.ShimConfineSlice). In shim mode there
# is no cgroup and no AIRA_CONFINE_SCOPE_ID, so the bootstrap reports this as the
# "outer" scope and a worker-admit sends it verbatim as parent_scope_id — the one
# value the daemon exempts from canonical-confine-id parsing (S2a §16d).
_OUTER_SCOPE_SHIM_SENTINEL = "ci-shim"

_OUTCOME_STATES = frozenset((
    "granted",
    "denied",
    "timeout",
    "unevaluated",
    "unavailable",
    "argument-invalid",
    "placement-failed",
))

_OUTCOME_CLASS_EXCEPTIONS = {
    "granted": None,
    "contended": WorkerAdmitDenied,
    "request-invalid": WorkerAdmitRequestInvalid,
    "admission-unusable": WorkerAdmitUnavailable,
    "placement-failed": WorkerPlacementFailed,
    "contract-violation": WorkerAdmitContractViolation,
}

# AIRA-35 removed memory_high from this contract along with the memory.high
# write it named: a required wire field named after a cgroup control the daemon
# deliberately no longer writes would be a lie in the protocol.
#
# AIRA-123 made `containment` required on every granted line and made it decide
# which of the remaining keys are required, permitted and FORBIDDEN. The
# forbidden half is the load-bearing half: a ledger-only grant that carried a
# scope path would be read as the real thing by every reader that looks at
# `scope` first -- which is all of them, since that is what the field was for.
#
# An ABSENT containment token is a contract violation, never a default. Making
# absence mean "enforced" would be the same defect one level up: the strong
# claim must be stated, never inferred from silence.
_OUTCOME_CONTAINMENTS = frozenset((
    "enforced",
    "advisory(ci-shim,no-cgroup,no-kill-backstop)",
))

# Which grade requires which coordinates. Mirrors Go's
# workerAdmitGrantShapeProblem (internal/runner/worker_admit_outcome.go), whose
# renderer refuses to produce a line these rules would reject.
_OUTCOME_GRANT_REQUIRED = {
    "enforced": ("scope", "worker_id", "memory_max"),
    "advisory(ci-shim,no-cgroup,no-kill-backstop)": ("worker_id", "reserved"),
}
_OUTCOME_GRANT_FORBIDDEN = {
    "enforced": ("reserved",),
    "advisory(ci-shim,no-cgroup,no-kill-backstop)": ("scope", "memory_max"),
}
_OUTCOME_GRANT_POSITIVE_INTS = {
    "enforced": ("memory_max",),
    "advisory(ci-shim,no-cgroup,no-kill-backstop)": ("reserved",),
}

# The aitest ADMISSION BACKEND grades, published once by the launcher as
# AIRA_AITEST_ADMISSION and pinned against Go's runner.AitestAdmission* catalogue.
_ADMISSION_SUB_SCOPE = "cgroup-sub-scope"
_ADMISSION_LEDGER_ONLY = "ledger-only"
_ADMISSION_GRADES = frozenset((
    "cgroup-sub-scope",
    "ledger-only",
))

# The one mapping from a per-grant containment grade to the backend grade that
# must have produced it. Mirrors runner.AitestAdmissionForContainment.
_ADMISSION_FOR_CONTAINMENT = {
    "enforced": _ADMISSION_SUB_SCOPE,
    "advisory(ci-shim,no-cgroup,no-kill-backstop)": _ADMISSION_LEDGER_ONLY,
}


def _describe_outcome(fields, diagnostic=""):
    """One human-readable rendering of a parsed outcome. Built for stderr
    and for the exception message; never parsed by anything."""
    text = "worker-admit state=%s class=%s reason=%s" % (
        fields.get("state", "?"), fields.get("class", "?"), fields.get("reason", "?"),
    )
    detail = fields.get("detail", "")
    if detail:
        text += ": " + detail
    diagnostic = (diagnostic or "").strip()
    if diagnostic:
        text += " [relay stderr: %s]" % diagnostic
    return text


def _parse_worker_admit_outcome(line):
    """Parse the relay's single outcome line into a field dict.

    Every rejection here raises WorkerAdmitContractViolation, never
    WorkerAdmitUnavailable: a line we cannot understand is the two sides of
    this channel disagreeing, and resolving that into "there is no daemon"
    is precisely how containment used to get stripped silently. The marker
    is compared with ==; it is a frame marker, not a prefix search."""
    tokens = line.split()
    if not tokens or tokens[0] != _OUTCOME_MARKER:
        raise WorkerAdmitContractViolation(
            "worker-admit outcome line is not a worker-admit outcome: %r" % line
        )
    fields = {}
    for token in tokens[1:]:
        key, separator, raw = token.partition("=")
        if not separator or not key:
            raise WorkerAdmitContractViolation(
                "worker-admit outcome token %r is not key=value" % token
            )
        fields[key] = urllib.parse.unquote_plus(raw)
    state = fields.get("state")
    klass = fields.get("class")
    if state not in _OUTCOME_STATES:
        raise WorkerAdmitContractViolation(
            "worker-admit outcome state %r is not in this supervisor's catalogue "
            "(relay and supervisor are out of lockstep)" % state
        )
    if klass not in _OUTCOME_CLASS_EXCEPTIONS:
        raise WorkerAdmitContractViolation(
            "worker-admit outcome class %r is not in this supervisor's catalogue "
            "(relay and supervisor are out of lockstep)" % klass
        )
    if (state == "granted") != (klass == "granted"):
        raise WorkerAdmitContractViolation(
            "worker-admit outcome state %r and class %r disagree about grantedness" % (state, klass)
        )
    return fields


def _read_line_blocking(fd, state, timeout=None):
    """Read exactly one line from a raw fd, used only for the one-time
    post-fork placement-ack wait (spawn_worker/_spawn_fallback_worker).
    Shares state["read_buffer"] with _drain_available_lines below (both
    read the SAME fd over the worker's lifetime) so no byte a single
    os.read() call happens to over-read past this line's newline is ever
    lost to a later caller.

    AIRA-92: bounded by `timeout` when one is given, setting
    state["read_timeout"] and returning "" on expiry. EOF alone was not
    sufficient coverage: it catches a child that DIED before acking, but not
    one that is alive and wedged before its ack. This read sits directly on the
    dispatch loop, so that wedge stopped the entire pool -- no drain, no
    dispatch, no diagnostic. The caller must be able to tell the two apart: a
    dead child is a genuine placement failure, a wedged one is a transient that
    must NOT be converted into an unconfined run."""
    buf = state.get("read_buffer", b"")
    deadline = None if timeout is None else time.monotonic() + timeout
    selector = None
    try:
        while b"\n" not in buf:
            if deadline is not None:
                if selector is None:
                    selector = selectors.DefaultSelector()
                    selector.register(fd, selectors.EVENT_READ)
                remaining = deadline - time.monotonic()
                if remaining <= 0 or not selector.select(remaining):
                    state["read_buffer"] = buf
                    state["read_timeout"] = True
                    return ""
            chunk = os.read(fd, 65536)
            if not chunk:
                state["result_eof"] = True
                break
            buf += chunk
    finally:
        if selector is not None:
            selector.close()
    line, sep, buf = buf.partition(b"\n")
    state["read_buffer"] = buf
    # "replace", not "strict" (Fable build-review, final gate): a stray
    # non-UTF-8 byte from a test that writes garbage onto this fd (e.g. a
    # forked-not-execed child inheriting the write end, the same surface
    # AIRA-40 documents for the pipe being held OPEN, except here the
    # inheritor WRITES) must degrade to an ordinary malformed/unmatched
    # line -- handled by the existing nodeid-mismatch/placement-ack
    # guards below -- rather than raise an uncaught UnicodeDecodeError
    # that crashes the whole pytest process and loses every result.
    return line.decode("utf-8", "replace") if sep else ""


def _drain_available_lines(fd, state):
    """Non-blocking read of everything CURRENTLY available on fd, split
    into complete lines; any trailing partial line is kept in
    state["read_buffer"] for the next call. fd must already be in
    non-blocking mode (spawn_worker sets this right after the placement
    ack is read).

    This exists instead of a select()-after-readline() check on a
    buffered file object because that combination is a real, demonstrated
    race: os.fdopen(fd, "r")'s TextIOWrapper commonly pulls MULTIPLE
    already-flushed lines off the kernel pipe in a single underlying read
    to satisfy one readline() call (a worker writes a result line, then --
    if recycling -- an immediate __recycle__ line, both flushed in rapid
    succession with no intervening syscall for a reader to wake between
    them) -- so by the time readline() returns just the first line, the
    kernel pipe can already be EMPTY while the wrapper's own internal
    buffer silently holds the second. select() only sees kernel-level
    readiness, so it reports "nothing more" even though a complete
    __recycle__ line is sitting unread one layer up -- reproducing the
    exact silently-dropped-dispatch race this whole mechanism exists to
    close (spec 3.6). Reading raw bytes directly off a non-blocking fd
    into one buffer this module fully owns removes that blind spot: there
    is no second, invisible buffering layer between "what select saw" and
    "what the caller can see"."""
    buf = state.get("read_buffer", b"")
    while True:
        try:
            chunk = os.read(fd, 65536)
        except BlockingIOError:
            break
        if not chunk:
            state["result_eof"] = True
            break
        buf += chunk
    lines = []
    while b"\n" in buf:
        line, _, buf = buf.partition(b"\n")
        # "replace", not "strict" -- see _read_line_blocking's identical
        # comment just above (Fable build-review, final gate).
        lines.append(line.decode("utf-8", "replace"))
    state["read_buffer"] = buf
    return lines


def _resolve_batch_cap():
    """AIRA-372: the chunk cap from AIRA_AITEST_BATCH_MAX_TESTS. Unset or 1 is off (1).
    A non-integer or a value below 1 warns once and means 1. A cap of 2 or more is
    clamped to max(1, AIRA_AITEST_WORKER_MAX_TESTS), parsed with the worker's own
    _env_int: a longer chunk is always cut by the count recycle, and a worker limit of
    0 or below runs one test per worker, which turns batching off."""
    raw = os.environ.get(_BATCH_ENV)
    if raw is None:
        return 1
    try:
        cap = int(raw)
    except ValueError:
        cap = 0
    if cap < 1:
        _warn_invalid_env(_BATCH_ENV, raw, 1)
        return 1
    if cap == 1:
        return 1
    return min(cap, max(1, _env_int("AIRA_AITEST_WORKER_MAX_TESTS", _DEFAULT_MAX_TESTS)))


def _count_of(count, noun):
    """'1 chunk', '2 chunks': a count with its noun in the right number."""
    return "%d %s%s" % (count, noun, "" if count == 1 else "s")


def _cut_chunks(items, key_of, cap):
    """AIRA-372 (spec 4.2): cut `items`, in their final order, into lists of
    consecutive nodeids. A segment is a maximal run with equal key_of(item) =
    (need, cpu, time, failfast) and equal module (item.path). Segments pack greedily
    into the current chunk while the key matches and the whole segment fits under the
    cap; a segment longer than the cap is split into cap-sized pieces whose last piece
    may absorb following segments. A fail-fast item is always a chunk of one. Never
    reorders. At cap 1 every chunk is one item."""
    segments = []
    for item in items:
        key = key_of(item)
        module = item.path
        if segments and segments[-1][0] == key and segments[-1][1] == module:
            segments[-1][2].append(item.nodeid)
        else:
            segments.append((key, module, [item.nodeid]))
    chunks = []
    current = []
    current_key = None
    for key, _module, nodeids in segments:
        if key[3]:  # @aira_failfast: never continued from, never continues anything
            if current:
                chunks.append(current)
                current = []
            chunks.extend([nodeid] for nodeid in nodeids)
            continue
        for start in range(0, len(nodeids), cap):
            piece = nodeids[start:start + cap]
            if current and current_key == key and len(current) + len(piece) <= cap:
                current.extend(piece)
            else:
                if current:
                    chunks.append(current)
                current = list(piece)
                current_key = key
    if current:
        chunks.append(current)
    return chunks


class _ReadyQueue:
    """The ready queue (AIRA-343): reads as the plain list of nodeids it replaced (iteration
    in queue order, len, ``in``, ``==`` against a list, append, pop(0)/pop(), insert(0, x),
    remove(x)), and also answers the dispatcher's pick -- the LPT test that fits a worker --
    without scanning the whole queue.

    Order. Every entry gets a sequence number that preserves the list order exactly: append
    counts up from 0 and insert(0, x) (requeue_once's head insert) counts down from -1, so
    a smaller sequence number is always an earlier list position, which is the old pick's
    FIFO tiebreak (-index). ``_order`` (seq -> nodeid, an OrderedDict kept in seq order)
    makes every list operation the dispatcher uses O(1). A nodeid may appear twice, as it
    could in the list; remove(x) then takes its first occurrence, as list.remove did.

    Pick index. Entries are grouped by class = (reservation need, cpu need); a class keeps
    a min-heap of (-aira_time, seq, nodeid), so its top is its best entry under the old key
    (aira_time DESC, then FIFO -- need is constant within a class). A pick visits only the
    classes that FIT both dimensions (the old per-test fit rule, applied once per class)
    and compares their tops under the full old key (aira_time, need, -seq): O(classes +
    log n) per pick instead of O(n). Deletion is lazy: removing an entry drops its seq from
    ``_order``, and a heap entry whose seq is no longer in ``_order`` is discarded when it
    reaches the top. Liveness is judged by seq, never by nodeid, so a nodeid removed and
    requeued cannot revive its stale entry.

    The index is built lazily on the first pick and rebuilt whenever the need/cpu/time maps
    (or the overhead every unsized nodeid falls back to) are REASSIGNED -- compared by
    object identity -- so a test that sets the queue before the maps, or collect(), which
    assigns the queue before them, still picks from the live values. Mutating one of those
    maps in place is not detected; nothing does that (collect() builds fresh dicts)."""

    __slots__ = ("_order", "_seqs", "_head", "_tail", "_classes", "_source", "_classify", "_source_of")

    def __init__(self, nodeids, classify, source_of):
        # classify(nodeid) -> (need, cpu, time); source_of() -> the objects classify reads.
        self._classify = classify
        self._source_of = source_of
        self._order = collections.OrderedDict()  # seq -> nodeid, in list order
        self._seqs = {}  # nodeid -> its live seqs, ascending (len 1 unless duplicated)
        self._head = 0  # the last head-insert seq; the next is self._head - 1
        self._tail = 0  # the next append seq
        self._classes = None  # (need, cpu) -> heap; None until the first pick
        self._source = None
        for nodeid in nodeids:
            self.append(nodeid)

    # -- the list face ------------------------------------------------------------------

    def __len__(self):
        return len(self._order)

    def __iter__(self):
        return iter(self._order.values())

    def __contains__(self, nodeid):
        return nodeid in self._seqs

    def __eq__(self, other):
        if isinstance(other, (list, tuple, _ReadyQueue)):
            return list(self) == list(other)
        return NotImplemented

    __hash__ = None

    def __repr__(self):
        return "_ReadyQueue(%r)" % (list(self),)

    def append(self, nodeid):
        seq = self._tail
        self._tail += 1
        self._order[seq] = nodeid
        self._seqs.setdefault(nodeid, []).append(seq)
        self._index(seq, nodeid)

    def insert(self, index, nodeid):
        if index != 0:
            # The dispatcher only ever inserts at the head (requeue_once); a middle insert
            # has no sequence number between its neighbours.
            raise ValueError("_ReadyQueue.insert supports index 0 only, got %r" % (index,))
        self._head -= 1
        seq = self._head
        self._order[seq] = nodeid
        self._order.move_to_end(seq, last=False)
        self._seqs.setdefault(nodeid, []).insert(0, seq)
        self._index(seq, nodeid)

    def pop(self, index=-1):
        if not self._order:
            raise IndexError("pop from empty list")
        if index == 0:
            seq = next(iter(self._order))
        elif index == -1:
            seq = next(reversed(self._order))
        else:
            raise ValueError("_ReadyQueue.pop supports index 0 or -1 only, got %r" % (index,))
        return self._drop(seq)

    def remove(self, nodeid):
        seqs = self._seqs.get(nodeid)
        if not seqs:
            raise ValueError("list.remove(x): x not in list")
        self._drop(seqs[0])

    def _drop(self, seq):
        # The heap entry is NOT touched: it is stale from here on, discarded at the top.
        nodeid = self._order.pop(seq)
        seqs = self._seqs[nodeid]
        if len(seqs) == 1:
            del self._seqs[nodeid]
        else:
            seqs.remove(seq)
        return nodeid

    # -- the pick index -----------------------------------------------------------------

    def _index(self, seq, nodeid):
        if self._classes is not None:
            need, cpu, time_cost = self._classify(nodeid)
            heapq.heappush(self._classes.setdefault((need, cpu), []), (-time_cost, seq, nodeid))

    def _reindex(self, source):
        classes = {}
        for seq, nodeid in self._order.items():
            need, cpu, time_cost = self._classify(nodeid)
            classes.setdefault((need, cpu), []).append((-time_cost, seq, nodeid))
        for heap in classes.values():
            heapq.heapify(heap)
        self._classes = classes
        self._source = source

    def pick(self, budget, cpu_budget, pop):
        """The nodeid the old full scan picked: among entries whose need <= budget AND cpu
        need <= cpu_budget, the highest (aira_time, need, earliest-queued); None if none
        fits. pop=True also removes it (callers own the attempts increment)."""
        source = self._source_of()
        if self._classes is None or len(source) != len(self._source) or any(
            new is not old for new, old in zip(source, self._source)
        ):
            self._reindex(source)
        order = self._order
        best_key = None
        best_heap = None
        emptied = None
        for cls, heap in self._classes.items():
            need, cpu = cls
            # The old fit rule, per class instead of per test: skip, never block, a class
            # that does not fit either dimension.
            if need > budget or cpu > cpu_budget:
                continue
            while heap and heap[0][1] not in order:
                heapq.heappop(heap)
            if not heap:
                if emptied is None:
                    emptied = []
                emptied.append(cls)
                continue
            neg_time, seq, _ = heap[0]
            key = (-neg_time, need, -seq)
            if best_key is None or key > best_key:
                best_key = key
                best_heap = heap
        if emptied is not None:
            for cls in emptied:
                del self._classes[cls]
        if best_heap is None:
            return None
        _, seq, nodeid = best_heap[0]
        if pop:
            heapq.heappop(best_heap)
            self._drop(seq)
        return nodeid


class Supervisor:
    """Owns collection, the pull dispatch queue, and worker-admit relaying.
    Never runs a test itself -- see worker.py for that."""

    _PLACED_LINE = "__placed__"

    def __init__(self, config=None):
        # config is the supervisor's own pytest.Config -- the hook caller
        # every replayed report/logstart/logfinish goes through (Slice 2).
        # It stays optional: Supervisor(config=None) is fully usable and
        # simply replays nothing, which is what Slice 1's own dispatch/
        # admission tests construct.
        self.config = config
        # Nodeids for which a REAL (worker-produced) report was replayed.
        # Synthesized reports deliberately do NOT go in here at replay time --
        # they are added by the synthesis pass itself, so a synthesized report
        # can never make a nodeid look "already reported" to that same pass.
        self._replayed_nodeids = set()
        # nodeid -> the specific reason it ended up unevaluated, so a
        # synthesized report can say something true and specific instead of a
        # generic string.
        self._unevaluated_reasons = {}
        self.queue = []
        self.attempts = {}  # nodeid -> attempt count (Task 15's retry-once rule)
        self.outer_scope = None
        # AIRA-123. Which per-worker admission backend this run is using.
        # bootstrap() sets it from the verb's own `admission=` token and refuses
        # to start without one, so this initial value is only ever what a
        # supervisor that has NOT bootstrapped believes.
        #
        # It is the ENFORCED backend deliberately, and the direction is the
        # whole point: this value decides which grants are ACCEPTED, so
        # believing "enforced" means an advisory grant arriving here is REFUSED
        # as a contract violation. The opposite default would accept an advisory
        # grant into a run that never learned it was advisory -- containment
        # silently downgraded, which is the one outcome this ticket must make
        # impossible.
        self.admission_mode = _ADMISSION_SUB_SCOPE
        self.daemon_available = True
        self.max_workers_fallback = max(1, int(os.environ.get("AIRA_AITEST_MAX_WORKERS_FALLBACK", "1")))
        self._fallback_warned = False
        self._admission_terminal_warned = False
        self._pidfd_warned = set()
        self.items_by_nodeid = {}
        # AIRA-230 v7-2: nodeid -> incremental-peak-RSS bytes, from each item's
        # aira_mem marker (or the default). Built in collect(); the live consumer is
        # reservation_need below (via _need_for), not this map. Empty until collect() runs.
        self.aira_mem_bytes = {}
        # AIRA-235 (v0.7 S2b): per-nodeid RESERVATION need (overhead + incremental)
        # and the set of nodeids carrying a real, well-formed aira_mem marker, both
        # built in collect(). Empty until collect() runs; a nodeid absent from
        # reservation_need falls back to the bare overhead (only test doubles that
        # set self.queue directly, without collect(), reach that fallback).
        self._worker_overhead_origin = "default"
        self._worker_overhead_bytes = self._resolve_worker_overhead_bytes()
        self._unannotated_anon_peak_max = None
        self._annotated = set()
        self.reservation_need = {}
        # AIRA-261: nodeid -> per-test CPU-core reservation (ABSOLUTE, default 1), built in
        # collect() from each item's aira_cpu marker. The cpu sibling of reservation_need; a
        # nodeid absent here falls back to _DEFAULT_CPU_CORES (only test doubles that set
        # self.queue directly, without collect(), reach that fallback).
        self.cpu_need = {}
        # AIRA-261 Phase B: nodeid -> relative scheduling-cost rank (default 1), built in
        # collect(); used only to order the ready-queue pick (LPT). Empty until collect() runs.
        self.time_cost = {}
        # AIRA-262: nodeids carrying @aira_failfast (built in collect()), and the nodeid of the
        # FIRST such leg that did not pass -- a failed/errored result, or a crash that exhausted
        # its one retry -- which trips the pool abort. failfast_triggered is PUBLIC:
        # pytest_runtestloop reads it to return the distinct fail-fast exit code. None until a
        # marked leg trips.
        self._failfast = set()
        self.failfast_triggered = None
        # AIRA-372: chunk id -> its member nodeids (n >= 2), built in collect(). A chunk
        # id ("\x01chunk:<index>") is a queue entry, never a nodeid: it never reaches
        # results, attempts or a report. Empty when batching is off.
        self._chunks = {}
        # AIRA-372 counters for the measurement report (spec section 8).
        self._batch_cap = 1
        self._chunk_lengths_cut = collections.Counter()
        self._chunk_lengths_run = collections.Counter()
        self._worker_crashes = 0
        self._mid_chunk_crashes = 0
        self._unstarted_requeued = 0
        # None (reported "unevaluated") from the first retired worker whose
        # memory.events could not settle it: no scope, no grant, or no reading.
        self._oom_group_kills = 0
        self._queue_empty_wall_us = None
        self.workers = {}
        # Worker scopes whose rmdir failed, for a later hygiene retry. See
        # _forget_worker_scope: since S15 an unremoved scope is a stray empty
        # directory, NOT a budget charge -- the ledger releases on the relay's
        # connection EOF, not on the scope's removal.
        self._unremoved_scopes = set()
        self.results = {}
        self._run_estimated_bytes = 0
        self._run_worker_count = 1
        # AIRA-180 pool-usage accumulator. One sample per RUN, folded from every
        # worker retirement -- see _observe_worker_usage for why the fold lives
        # in _retire_worker and why the report is emitted once at the end.
        self._pool_peak_max = None
        self._pool_peak_oom = False
        self._pool_budget = None
        self._pool_peak_samples = 0
        self._pool_scoped_workers = 0
        # AIRA-230 v7-4. Per-worker (peak, cap, oom, scope_path) records RETAINED for
        # the measurement report -- a pool MAX alone cannot size per-worker headroom
        # or the S2 ladder, which need the distribution. Same reads as the AIRA-180
        # max above, kept not collapsed, and ONLY materialised when the report is
        # enabled (AIRA_AITEST_MEASURE_DIR) so a normal run pays nothing.
        self._pool_peak_records = []
        # AIRA-259. Per-worker Gantt trace spans (timing + procfs self-report +
        # cgroup peak cross-check), materialised only when AIRA_AITEST_MEASURE_DIR
        # is set. One span per worker (recycles are separate spans), interval-packed
        # into lanes at emit time.
        self._worker_trace_records = []
        # AIRA-344: the default pool summary line's inputs. Kept on every run (they are
        # one tuple per worker life and three counters), not only under the measure dir.
        self._worker_spans = []  # (ready wall-µs, retired wall-µs) per worker life
        self._tests_completed = 0  # result lines accepted
        self._dispatches_measured = 0  # ...of which carried the worker's wait token
        self._dispatch_wait_us = 0  # summed worker-measured wait over those
        self._run_start_wall_us = None
        self._run_end_wall_us = None
        self._run_cpu_s = None
        # AIRA-64 growth probe bookkeeping.
        self._last_growth_probe = 0.0
        self._cpu_slots_warned = False
        self._swap_cap_warned = False

    def _resolve_worker_overhead_bytes(self):
        """The warm-import OVERHEAD every worker reserves on top of a test's
        declared incremental aira_mem. AIRA_AITEST_WORKER_OVERHEAD_BYTES overrides
        AIRA_AITEST_LEARNED_OVERHEAD_BYTES, which in turn overrides the
        _DEFAULT_WORKER_OVERHEAD_BYTES default through the shared size grammar."""
        raw_explicit = os.environ.get("AIRA_AITEST_WORKER_OVERHEAD_BYTES", "")
        if raw_explicit.strip() != "":
            overhead = _env_bytes("AIRA_AITEST_WORKER_OVERHEAD_BYTES", _DEFAULT_WORKER_OVERHEAD_BYTES)
            if overhead <= 0:
                sys.stderr.write(
                    "aira aitest: AIRA_AITEST_WORKER_OVERHEAD_BYTES=%r is not a positive "
                    "size; using the %d-byte default\n"
                    % (raw_explicit, _DEFAULT_WORKER_OVERHEAD_BYTES)
                )
                self._worker_overhead_origin = "default"
                return _DEFAULT_WORKER_OVERHEAD_BYTES
            self._worker_overhead_origin = "set"
            return overhead
        raw_learned = os.environ.get("AIRA_AITEST_LEARNED_OVERHEAD_BYTES", "")
        if raw_learned.strip() != "":
            learned = _env_bytes("AIRA_AITEST_LEARNED_OVERHEAD_BYTES", _DEFAULT_WORKER_OVERHEAD_BYTES)
            if learned > 0:
                self._worker_overhead_origin = "learned"
                return learned
        self._worker_overhead_origin = "default"
        return _DEFAULT_WORKER_OVERHEAD_BYTES

    def _need_for(self, nodeid):
        """Bytes to reserve for a worker that will run `nodeid`: the warm-import
        overhead plus the test's declared incremental aira_mem (0 when
        unannotated). Falls back to the bare overhead for a nodeid collect() never
        sized."""
        return self.reservation_need.get(nodeid, self._worker_overhead_bytes)

    def _cpu_need_for(self, nodeid):
        """CPU cores to reserve for a worker that will run `nodeid`: the test's declared
        aira_cpu (its peak fork width), or _DEFAULT_CPU_CORES when unannotated. The cpu
        sibling of _need_for; falls back to the default for a nodeid collect() never sized."""
        return self.cpu_need.get(nodeid, _DEFAULT_CPU_CORES)

    def _time_for(self, nodeid):
        """The relative scheduling-cost rank of `nodeid` (AIRA-261 Phase B): its declared
        aira_time, or _DEFAULT_TIME_COST (1) when unannotated. Used ONLY to order the ready
        queue longest-first (LPT); it reserves nothing and gates no admission."""
        return self.time_cost.get(nodeid, _DEFAULT_TIME_COST)

    def _largest_fitting(self, budget, cpu_budget, *, pop):
        """The ready (still-queued) nodeid that FITS `budget` bytes AND `cpu_budget` cores and
        ranks HIGHEST under the LPT order (aira_time DESC, then reservation_need DESC, then
        earliest-queued), or None if none fit. The name is historical -- since AIRA-261 Phase B
        the pick is the longest-processing-time fitting test, not merely the largest-RAM one.

        The fit is 2-D (AIRA-261): a worker sized for `cpu_budget` cores must NOT be handed a
        test needing MORE cores, or the daemon's cpu ledger -- charged `cpu_budget` for this
        worker -- would under-count the test's real fork width and oversubscribe the box.

        The fit (bytes AND cpu) is the FILTER; the ORDER among the fitting candidates is LPT
        (AIRA-261 Phase B): the ranking key is (aira_time DESC, reservation_need DESC, FIFO).
        Longest-processing-time-first shortens the drain tail; RAM bin-packing is the secondary
        key (preserving today's largest-first behaviour within an equal-time band); earliest-
        queued breaks final ties. With every aira_time == 1 the primary key is constant and
        this collapses EXACTLY to today's (need DESC, FIFO) order -- a suite with no aira_time
        marks schedules byte-identically to before.

        pop=False PEEKS (queue and attempts untouched). pop=True removes the nodeid from the
        queue AND applies next_nodeid's attempts increment (self.attempts[nodeid] += 1) --
        without that increment the crash-retry-once cap (Task 15) breaks and a
        repeatedly-crashing nodeid requeues forever.

        `budget`/`cpu_budget` are always numeric: a None-reservation (unconfined) worker never
        calls this -- its dispatch bypasses the fit filter entirely (Task 3)."""
        # AIRA-343: the queue's class index answers this in O(classes + log n) with exactly
        # the order the full scan used to compute: fit filter FIRST (both dimensions, so a
        # heavy-time oversized test can never block a fitting lighter one), then LPT primary,
        # RAM bin-pack secondary, FIFO tertiary. See _ReadyQueue.
        best = self.queue.pick(budget, cpu_budget, pop)
        if best is not None and pop and best not in self._chunks:
            # AIRA-372: a chunk id is charged nothing here; its members are charged
            # one by one as each becomes in_flight (dispatch, then promotion).
            self.attempts[best] = self.attempts.get(best, 0) + 1
        return best

    @property
    def queue(self):
        """The ready queue, a _ReadyQueue (AIRA-343). Assigning any iterable of nodeids
        replaces it, in that order -- collect() and test doubles both do."""
        return self._queue

    @queue.setter
    def queue(self, nodeids):
        self._queue = _ReadyQueue(nodeids, self._pick_class, self._pick_source)

    def _pick_class(self, nodeid):
        """(need, cpu need, aira_time) -- what the dispatch pick orders and filters by."""
        return self._need_for(nodeid), self._cpu_need_for(nodeid), self._time_for(nodeid)

    def _pick_source(self):
        """The objects _pick_class reads; the queue re-indexes when any is reassigned."""
        return (self.reservation_need, self.cpu_need, self.time_cost, self._worker_overhead_bytes)

    def _smallest_ready(self):
        """(nodeid, reservation_need, cpu_need) for the ready nodeid with the SMALLEST
        reservation_need (FIFO among ties), or (None, 0, _DEFAULT_CPU_CORES) when the queue
        is empty.

        The empty-pool blocking claim (Task 2) sizes itself to this `need` AND `cpu_need`
        (AIRA-261) -- the smallest ready test is the one most likely to fit minimal free room
        on a saturated box -- and, if the daemon refuses it as exceeds-ceiling (bytes OR cpu),
        marks and pops THIS specific nodeid; a bare byte size would leave that catch site with
        no nodeid to mark. If even the smallest ready test exceeds the ceiling, every ready
        test does."""
        best = None
        best_need = None
        for nodeid in self.queue:
            need = self._need_for(nodeid)
            if best_need is None or need < best_need:
                best = nodeid
                best_need = need
        if best is None:
            return None, 0, _DEFAULT_CPU_CORES
        return best, best_need, self._cpu_need_for(best)

    def bootstrap(self):
        """Read the launcher-published aitest coordinates (S2a). The confine
        launcher places this supervisor DIRECTLY in its outer scope and
        publishes AIRA_AITEST_OUTER_SCOPE and AIRA_AITEST_ADMISSION in the
        environment. There is no subprocess and nothing to relocate: workers are
        first-class SIBLING scopes under the slice, so they fork here in the
        parent leaf and place_self out to their own scope, rather than nesting
        under a drained child scope the way the retired aitest-bootstrap verb set
        up. Must run before any worker is admitted."""
        self.outer_scope = os.environ.get("AIRA_AITEST_OUTER_SCOPE", "").strip()
        if not self.outer_scope:
            # A launcher that did not publish the coordinate (or published it
            # empty) has not given this run a scope to admit workers under. Same
            # disposition as every other bootstrap failure: one honest warning,
            # then the bare-fork fallback pool.
            self._disable_daemon("AIRA_AITEST_OUTER_SCOPE is unset")
            return
        admission = os.environ.get("AIRA_AITEST_ADMISSION", "").strip()
        # AIRA-123. The backend grade is REQUIRED and is not defaulted. A launch
        # that does not state one is out of lockstep with this supervisor, and
        # guessing "cgroup-sub-scope" would be the unsafe guess: this run would
        # then expect enforced grants, and an advisory grant would be refused as a
        # mismatch far later, mid-suite. Disabling daemon-backed admission with
        # one honest warning is the same disposition every other bootstrap
        # failure already takes.
        if admission not in _ADMISSION_GRADES:
            self._disable_daemon(
                "AIRA_AITEST_ADMISSION is %r, which is not in this supervisor's "
                "catalogue (launcher and supervisor are out of lockstep)" % (admission,)
            )
            return
        self.admission_mode = admission
        if admission == _ADMISSION_LEDGER_ONLY:
            # Said ONCE, on the run's own output, exactly like the swap-cap and
            # cpu-slots notices: a governance mechanism that is weaker than it
            # looks must never be silent about it on the run it governs.
            sys.stderr.write(
                "aira aitest: per-worker admission is LEDGER-ONLY (advisory): every worker is "
                "admitted against the container's RAM budget, but there is NO cgroup sub-scope, "
                "no memory.max, no kill backstop and no memory-watermark recycling -- a worker "
                "that exceeds what it declared is not killed\n"
            )

    def _disable_daemon(self, reason):
        self.daemon_available = False
        if not self._fallback_warned:
            self._fallback_warned = True
            sys.stderr.write(
                "aira aitest: %s -- falling back to n_workers<=%d, UNCONFINED (no per-worker RAM containment)\n"
                % (reason, self.max_workers_fallback)
            )

    def _fail_queue_terminal(self, reason):
        """Mark queued work unevaluated after a WorkerAdmitTerminal verdict,
        preserving daemon availability and therefore never triggering an
        unconfined fallback for this condition.

        The message deliberately does NOT assert a sizing problem: the two
        terminal classes are a per-request rejection (which may or may not
        be about sizing) and a channel contract violation (which never is).
        The verdict's own reason token, carried in `reason`, says which."""
        if not self._admission_terminal_warned:
            self._admission_terminal_warned = True
            sys.stderr.write(
                "aira aitest: %s -- remaining queued tests cannot be admitted; "
                "marking them unevaluated rather than waiting forever or running unconfined\n" % reason
            )
        while self.queue:
            entry = self.queue.pop(0)
            for nodeid in self._members(entry):
                self.results.setdefault(nodeid, "unevaluated")
                self._unevaluated_reasons.setdefault(nodeid, reason)

    def _members(self, entry):
        """The nodeids a queue entry stands for: a chunk id's members, else the
        nodeid itself (AIRA-372)."""
        return self._chunks.get(entry, (entry,))

    def collect(self, items):
        """items: the pytest-collected Item objects. Session collection
        already ran in this process before bootstrap; the forked worker
        inherits self.items_by_nodeid by COW, so only nodeids (strings)
        cross the dispatch/result pipes (Task 13)."""
        self.items_by_nodeid = {item.nodeid: item for item in items}
        # AIRA-230 v7-2: read each item's aira_mem annotation into a nodeid->bytes
        # map alongside items_by_nodeid (inherited by forked workers via COW).
        # Worker sizing does NOT read this map: reservation_need (below) = worker
        # overhead (AIRA_AITEST_WORKER_OVERHEAD_BYTES, default 512M) + the aira_mem
        # value when annotated, else 0, consumed by _need_for; AIRA_AITEST_ESTIMATED_BYTES
        # does not size workers. Unannotated (and malformed-marker) nodeids take
        # AIRA_AITEST_DEFAULT_BYTES (256 MiB starting point; v7-4 sets it). Local import mirrors _env_bytes: __init__ imports Supervisor only
        # inside a function, so the package is fully initialised here.
        from aitest import (
            _aira_mem_bytes_for_item,
            _aira_cpu_cores_for_item,
            _aira_time_for_item,
            _aira_failfast_for_item,
        )
        default_bytes = _env_bytes("AIRA_AITEST_DEFAULT_BYTES", _DEFAULT_ANNOTATION_BYTES)
        mem_map = {}
        annotated = set()
        reservation_need = {}
        cpu_need = {}
        time_cost = {}
        failfast = set()
        for item in items:
            value, warning = _aira_mem_bytes_for_item(item, default_bytes)
            mem_map[item.nodeid] = value
            if warning is not None:
                sys.stderr.write(warning)
            # AIRA-235: a nodeid is ANNOTATED iff its item carries a real,
            # WELL-FORMED aira_mem marker -- the marker OBJECT is present
            # (get_closest_marker is not None) AND the reader accepted it
            # (warning is None). Never inferred from the byte value: comparing to
            # the 256 MiB default would misread an explicit @aira_mem(256M) as
            # unannotated, and a MALFORMED marker (present but warning set) carries
            # a fabricated default value, so it counts as UNANNOTATED (reserves the
            # overhead only, 512, not overhead+256).
            is_annotated = item.get_closest_marker("aira_mem") is not None and warning is None
            if is_annotated:
                annotated.add(item.nodeid)
            # reservation = overhead + incremental(nodeid); incremental is the
            # declared aira_mem iff annotated, else 0 (an unannotated worker
            # reserves exactly the 512 MiB overhead == today's flat reserve).
            incremental = value if is_annotated else 0
            reservation_need[item.nodeid] = self._worker_overhead_bytes + incremental
            # AIRA-261: cpu_need is ABSOLUTE (default 1, or the aira_cpu mark's core count),
            # not floor+increment -- a worker's peak CPU demand IS its fork width. A malformed
            # marker warns and falls back to the default, never silently mis-charges.
            cpu_value, cpu_warning = _aira_cpu_cores_for_item(item, _DEFAULT_CPU_CORES)
            if cpu_warning is not None:
                sys.stderr.write(cpu_warning)
            cpu_need[item.nodeid] = cpu_value
            # AIRA-261 Phase B: time_cost is a RELATIVE rank (default 1, or the aira_time
            # mark's value), used ONLY to order the ready queue longest-first (LPT). It
            # reserves nothing and gates no admission, so a malformed value just warns and
            # falls back -- it can never wedge a worker or change a verdict.
            time_value, time_warning = _aira_time_for_item(item, _DEFAULT_TIME_COST)
            if time_warning is not None:
                sys.stderr.write(time_warning)
            time_cost[item.nodeid] = time_value
            # AIRA-262: presence-only -- a marked leg's failure trips the pool abort.
            if _aira_failfast_for_item(item):
                failfast.add(item.nodeid)
        self.aira_mem_bytes = mem_map
        self._annotated = annotated
        # AIRA-372: cut the final order into chunks of consecutive items.
        cap = _resolve_batch_cap()
        self._batch_cap = cap
        self._chunks = {}
        self._chunk_lengths_cut = collections.Counter()
        if cap == 1:
            # Batching off: the queue is exactly the nodeid list, built without the
            # cutter, so the default path is unchanged by construction.
            queue = [item.nodeid for item in items]
            if queue:
                self._chunk_lengths_cut[1] = len(queue)
        else:
            queue = []
            for members in _cut_chunks(
                items,
                lambda item: (
                    reservation_need[item.nodeid], cpu_need[item.nodeid],
                    time_cost[item.nodeid], item.nodeid in failfast,
                ),
                cap,
            ):
                self._chunk_lengths_cut[len(members)] += 1
                if len(members) == 1:
                    queue.append(members[0])
                    continue
                chunk_id = "\x01chunk:%d" % len(self._chunks)
                self._chunks[chunk_id] = members
                # Uniform (need, cpu, time) within a chunk, so the pick, the fit
                # filter, the cover check and growth sizing read a chunk exactly as
                # one test.
                reservation_need[chunk_id] = reservation_need[members[0]]
                cpu_need[chunk_id] = cpu_need[members[0]]
                time_cost[chunk_id] = time_cost[members[0]]
                queue.append(chunk_id)
        self.queue = queue
        self.reservation_need = reservation_need
        self.cpu_need = cpu_need
        self.time_cost = time_cost
        self._failfast = failfast
        if cap > 1:
            print(
                "aitest: batching: %s in %s, cap %d (%s)"
                % (_count_of(len(items), "test"), _count_of(len(queue), "chunk"), cap, _BATCH_ENV)
            )

    def next_nodeid(self):
        if not self.queue:
            return None
        nodeid = self.queue.pop(0)
        if nodeid not in self._chunks:
            self.attempts[nodeid] = self.attempts.get(nodeid, 0) + 1
        return nodeid

    def requeue_once(self, nodeid):
        """A worker died mid-test. Requeue exactly once; the second failure
        is the caller's job to report unevaluated, not this method's."""
        if self.attempts.get(nodeid, 0) >= 2:
            return False
        self.queue.insert(0, nodeid)
        return True

    def _parent_scope_id(self):
        """The suite confine scope id a worker-admit declares as its parent
        (design S2a §16d). It is the supervisor's OWN AIRA_CONFINE_SCOPE_ID -- the
        scope id `aira confine` published to this process -- NOT self.outer_scope,
        which is a PATH. In ci-shim mode there is no cgroup and no scope id, so the
        outer scope is the sentinel and the worker-admit sends the sentinel
        verbatim (the one value the daemon exempts from canonical parsing). Any
        other empty case sends "", which the daemon REFUSES fail-closed: a worker
        must always declare the job it is a sub-reservation of."""
        scope_id = os.environ.get("AIRA_CONFINE_SCOPE_ID", "").strip()
        if not scope_id and self.outer_scope == _OUTER_SCOPE_SHIM_SENTINEL:
            return _OUTER_SCOPE_SHIM_SENTINEL
        return scope_id

    def _spawn_admit_relay(self, estimated_bytes, estimated_cpu, probe):
        """Popen `aira worker-admit` for one worker lease. A CLAIM (probe=False)
        omits --max-wait, which the daemon reads as "block until the ledger fits"
        (S15). A PROBE (probe=True) passes --max-wait 0s, the non-blocking snapshot
        that reserves nothing and never grants. Raises WorkerAdmitDenied for a
        transient local fork failure (EAGAIN/ENOMEM) and WorkerAdmitUnavailable for
        a static one, exactly as the whole admit path documents.

        estimated_cpu (AIRA-261) is the worker's CPU-core reservation, sent as
        --estimated-cpu; the daemon charges it against the per-slice cpu ledger. The probe
        passes the default so its snapshot reflects an ordinary single-core admission."""
        command = os.environ.get("AIRA_AITEST_WORKER_ADMIT_CMD", "")
        if not command:
            raise WorkerAdmitUnavailable("AIRA_AITEST_WORKER_ADMIT_CMD is unset")
        argv = [command, "worker-admit", "--job-id", str(os.getpid()),
                "--outer-scope", self.outer_scope, "--estimated-bytes", str(estimated_bytes),
                "--estimated-cpu", str(estimated_cpu),
                "--parent-scope-id", self._parent_scope_id()]
        if probe:
            argv += ["--max-wait", _SPECULATIVE_MAX_WAIT]
        try:
            return subprocess.Popen(
                argv, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, close_fds=True,
            )
        except OSError as exc:
            # EAGAIN/ENOMEM here mean this HOST could not fork a process right now --
            # a transient resource condition that peaks under exactly the contention
            # this whole path is about (Fable plan-review, P2-4). It says nothing
            # about the daemon, so reporting it as WorkerAdmitUnavailable would strip
            # RAM containment for the rest of the run over a momentary fork failure on
            # a perfectly healthy daemon. Every other OSError (ENOENT, EACCES on the
            # aira binary) IS a static local fact and stays unavailable.
            if exc.errno in (errno.EAGAIN, errno.ENOMEM):
                raise WorkerAdmitDenied(
                    "worker-admit state=denied class=contended reason=fork-unavailable: %s" % exc
                )
            raise WorkerAdmitUnavailable(str(exc))

    def _read_admit_outcome(self, process, blocking):
        """Read the relay's one outcome line. Returns (line, timed_out). blocking
        selects the S16 read-bounding rule: an empty-pool claim is UNBOUNDED (with a
        periodic notice, never a timeout); every live-pool read is SHORT-bounded so
        a lost race cannot freeze the single-threaded dispatch loop. See the
        _ADMIT_READ_GRACE_SECONDS invariant."""
        fd = process.stdout.fileno()
        if blocking:
            return _read_line_blocking_with_progress(
                fd, _env_seconds("AIRA_AITEST_ADMIT_WARN_EVERY", _ADMIT_BLOCKING_WARN_SECONDS)
            )
        return _read_line_deadline(
            fd, _env_seconds("AIRA_AITEST_ADMIT_READ_GRACE", _ADMIT_READ_GRACE_SECONDS)
        )

    def acquire_worker(self, estimated_bytes, estimated_cpu=_DEFAULT_CPU_CORES, blocking=True):
        """Issue a blocking CLAIM for one worker lease and return
        (grant: dict, process: subprocess.Popen). process.stdin stays open as the
        daemon lease -- close it to release. The Go relay holds ONE daemon
        connection per worker and, for an enforced grant, reconnects and re-declares
        it across a daemon restart internally (S15), so a restart is invisible to
        this supervisor for a lease already held.

        `blocking` selects how the supervisor READS the claim's one outcome line:

          - blocking=True (EMPTY-POOL claim: run() startup's first worker, and
            _replace_worker's last-worker case): read UNBOUNDED, with a periodic
            notice. There are no live workers to starve, and a saturated-but-reachable
            daemon warrants an honest indefinite wait, never a silent fall back to
            unconfined.
          - blocking=False (GROWTH claim, issued only after _probe_available showed
            room): read with a SHORT grace. A lost race -- another job took the room
            in the gap, so the daemon now blocks the claim -- times out here to a
            DENIAL and skips the tick, so a growth claim can never freeze the
            single-threaded dispatch loop for more than the grace.

        The relay classifies its own outcome and reports it as one structured stdout
        line; this method's only job is an exact dictionary lookup from that line's
        `class` field to one of the four exception types (_OUTCOME_CLASS_EXCEPTIONS).
        It does NOT inspect the relay's stderr, which carries a human diagnostic only.

        The caller MUST treat the exception types differently: WorkerAdmitUnavailable
        and WorkerPlacementFailed are the only two that may disable daemon-backed
        admission -- and, per S16, an Unavailable is honoured as such ONLY on the
        empty-pool blocking claim; on the live-pool growth path the caller treats it
        as a transient (a daemon-restart dial window), never a disable."""
        if not self.daemon_available:
            raise WorkerAdmitUnavailable("daemon unavailable")
        process = self._spawn_admit_relay(estimated_bytes, estimated_cpu, probe=False)
        # "replace", not "strict", inside both readers (Sol build-review, AIRA-38
        # review wave): a corrupted/truncated write or a stray binary byte degrades
        # to a line that fails to parse (WorkerAdmitContractViolation below) rather
        # than an uncaught UnicodeDecodeError that crashes the whole pytest process.
        line, timed_out = self._read_admit_outcome(process, blocking)
        line = line.strip()
        if timed_out:
            # Reachable only on a bounded (growth) read: the daemon accepted the claim
            # but did not grant inside the grace -- the room the probe saw was taken by
            # another job and the claim is now blocking. Release it and treat this as a
            # DENIAL, never WorkerAdmitUnavailable: we could not establish a grant,
            # which AIRA requires be reported as such rather than resolved into "the
            # daemon is gone" (which would strip RAM containment for the rest of the
            # run). A denial keeps containment, keeps the pool dispatching, and lets the
            # next growth tick try again. Since S15 a closed connection RELEASES the
            # lease on EOF, so a grant that landed between our deadline and this kill is
            # released cleanly by the daemon -- no orphaned charge -- and the empty
            # scope is swept by AIRA-36's reaper.
            _terminate_process(process)
            sys.stderr.write(
                "aira aitest: worker-admit growth claim did not grant within the read "
                "grace; treating as a transient denial, containment preserved\n"
            )
            raise WorkerAdmitDenied(
                "worker-admit state=denied class=contended reason=growth-claim-lost-race"
            )
        if not line:
            # The relay produced NO outcome line at all: it died, was killed,
            # or exited without writing. That is not a classification we can
            # make -- it is the absence of one -- and the honest reading is
            # that daemon-backed admission is not usable through this relay.
            # It is a NAMED condition, not the fallthrough default of a
            # substring chain, and the relay's stderr is attached purely as a
            # human diagnostic: nothing below inspects it.
            #
            # Release BEFORE reading stderr (AIRA-92): no grant was issued, so
            # the relay owes us nothing further and this ordering cannot lose a
            # diagnostic the way it would on the granted path below (whose
            # relay genuinely blocks on stdin EOF first). Reading an unbounded
            # stderr from a relay that has NOT exited was itself an untimed
            # read on the dispatch loop.
            _terminate_process(process)
            diagnostic = process.stderr.read().decode("utf-8", "replace") if process.stderr else ""
            raise WorkerAdmitUnavailable(
                "worker-admit relay produced no outcome line [relay stderr: %s]"
                % (diagnostic.strip() or "none")
            )
        try:
            outcome = _parse_worker_admit_outcome(line)
        except WorkerAdmitContractViolation as exc:
            _terminate_process(process)
            diagnostic = process.stderr.read().decode("utf-8", "replace") if process.stderr else ""
            raise WorkerAdmitContractViolation(
                "%s [relay stderr: %s]" % (exc, diagnostic.strip() or "none")
            ) from exc
        if outcome["state"] != "granted":
            _terminate_process(process)
            diagnostic = process.stderr.read().decode("utf-8", "replace") if process.stderr else ""
            # ONE exact dictionary lookup. The relay owns the classification;
            # this side owns only the mapping from its class to the exception
            # that carries the disposition. _parse_worker_admit_outcome has
            # already refused any class outside the catalogue, so there is no
            # default branch here to fall through to -- which is the whole
            # point: the old default was "abandon RAM containment".
            #
            # The lookup cannot yield the None sentinel here: the only class
            # mapped to None is "granted", and the parser's own
            # grantedness-agreement check guarantees class == "granted" iff
            # state == "granted", which this branch has already excluded.
            # That check is load-bearing for this line, not decorative.
            exc = _OUTCOME_CLASS_EXCEPTIONS[outcome["class"]](
                _describe_outcome(outcome, diagnostic)
            )
            # AIRA-235: carry the outcome's reason token as a plain ATTRIBUTE, set
            # AFTER construction -- NOT a constructor kwarg. The map yields bare
            # Exception subclasses (WorkerAdmitDenied/Unavailable/PlacementFailed)
            # with no reason parameter, so a kwarg would TypeError the common
            # contended tick and crash run(). Callers branch on exc.reason (the
            # empty-pool bootstrap's per-nodeid exceeds-ceiling handling); every
            # exception raised elsewhere simply has no .reason, which reads as None.
            exc.reason = outcome.get("reason")
            raise exc
        containment = outcome.get("containment")
        grant, malformed = self._validate_grant(outcome, containment)
        if malformed is not None:
            # A granted outcome line missing (or corrupting) its placement
            # fields is the relay and this supervisor disagreeing about the
            # channel: the Go side refuses to RENDER such a line
            # (WorkerAdmitOutcomeLine), so seeing one means the two are out
            # of lockstep or the stream was corrupted. Terminal and loud,
            # not a silent unconfined fallback -- see
            # WorkerAdmitContractViolation's own docstring. Release it
            # exactly as for every other non-usable response, rather than
            # leaving its lease and pipes around.
            #
            # ORDER IS LOAD-BEARING, and both halves of it are:
            #
            # stdin MUST close BEFORE any blocking stderr read (Sol
            # build-review, AIRA-38 review wave): per runWorkerAdmitCommand's
            # own confirmed contract, once a granted outcome is printed the
            # CLI relay blocks on ITS OWN stdin reaching EOF before it exits
            # (or writes anything further to stderr) -- reading stderr
            # first deadlocks unconditionally against a process that will
            # never close its own stderr until stdin closes.
            #
            # And _terminate_process MUST come before the read, not after
            # (this revision, second review round): closing stdin makes a
            # WELL-BEHAVED relay exit, but a wedged one that ignores its own
            # stdin EOF left this unbounded read sitting on the
            # single-threaded dispatch loop -- the exact AIRA-92 hazard, and
            # the one remaining untimed read on this path. Terminating first
            # costs nothing in the normal case (a relay that already exited
            # on stdin EOF is reaped, not signalled) and bounds the wedged
            # case; only a relay that was mid-write to stderr AND ignoring
            # stdin can lose part of its diagnostic, and such a relay was not
            # going to finish that write anyway.
            try:
                process.stdin.close()
            except BrokenPipeError:
                pass
            # Bounded, and escalates to SIGKILL rather than leaving a live relay
            # behind (AIRA-92): the previous `process.wait()` after kill() was
            # itself unbounded.
            _terminate_process(process)
            stderr = process.stderr.read().decode("utf-8", "replace") if process.stderr else ""
            # Mirrors _retire_worker's best-effort scope cleanup (Fable
            # build-review, final gate): a malformed grant can still name
            # a real, already-created scope (e.g. a bad memory_max value
            # alongside a fine scope path) -- "scope" itself may be one of
            # the missing fields, so this is guarded, unlike the
            # unconditional rmdir in spawn_worker's placement-failure path
            # where "grant" is always fully well-formed by construction.
            # Hygiene, not budget (S15): the daemon released this lease's reserve
            # on the connection close above, so a scope left behind is a stray
            # directory, not a charge. _forget_worker_scope removes it best-effort
            # and remembers a failed rmdir for the sweep.
            self._forget_worker_scope(grant.get("scope"))
            raise WorkerAdmitContractViolation(
                "worker-admit granted outcome is malformed: %s [relay stderr: %s]"
                % (malformed, stderr.strip() or "none")
            )
        self._note_cpu_slots_state(outcome.get("cpu_slots", ""))
        self._note_swap_cap_state(outcome.get("swap_cap", ""))
        return grant, process

    def _probe_available(self):
        """One non-blocking probe (--max-wait 0s): the daemon reports the unified
        ledger's current headroom (available_bytes / available_cpu) with NO
        reservation taken and NEVER grants (S15). This is what sizes pool growth,
        replacing AIRA-64's speculative grant.

        Returns (available_bytes, available_cpu) on a clean snapshot, or None when
        headroom is transiently UNESTABLISHED -- the restart freeze (state=
        unevaluated: the slice is frozen, not saturated, the S11 honesty pin), or a
        snapshot missing its figures. None is fail-SAFE: a probe never fabricates
        room, so an unestablished tick simply does not grow. For a NON-snapshot
        outcome it raises the SAME exception acquire_worker maps from the class, so
        the growth caller (_try_grow_one) handles terminal / unavailable / denied
        uniformly. It never disables the daemon itself: only a live-pool caller's
        own policy does, and per S16 only the empty-pool blocking claim may."""
        if not self.daemon_available:
            raise WorkerAdmitUnavailable("daemon unavailable")
        process = self._spawn_admit_relay(self._run_estimated_bytes, _DEFAULT_CPU_CORES, probe=True)
        # A probe NEVER grants, so its relay always writes one line and exits; the
        # read is bounded (a live-pool read is never unbounded) and the process is
        # released unconditionally -- no lease is ever held on this path.
        line, timed_out = self._read_admit_outcome(process, blocking=False)
        line = line.strip()
        if timed_out:
            # Accepted but not answered inside the grace: unestablished, not "gone".
            # Skip this tick, containment preserved, daemon left available.
            _terminate_process(process)
            return None
        _terminate_process(process)
        if not line:
            # No outcome line at all -- the relay died/was killed without answering.
            # A NAMED unusable condition (exactly as acquire_worker treats it); the
            # live-pool caller turns it into "skip this tick", never a disable.
            diagnostic = process.stderr.read().decode("utf-8", "replace") if process.stderr else ""
            raise WorkerAdmitUnavailable(
                "worker-admit probe produced no outcome line [relay stderr: %s]"
                % (diagnostic.strip() or "none")
            )
        outcome = _parse_worker_admit_outcome(line)  # raises WorkerAdmitContractViolation on garbage
        if outcome.get("reason") == "snapshot":
            if outcome["state"] == "unevaluated":
                return None  # restart freeze: transiently frozen, not saturated (S11)
            available_bytes = outcome.get("available_bytes")
            available_cpu = outcome.get("available_cpu")
            if available_bytes is None or available_cpu is None:
                # Not produced by an S15 daemon: the protocol-11 pin refuses an older
                # one, and the renderer emits BOTH figures on every denied snapshot.
                # A defensive guard, not dead code (a test stub can still omit them):
                # do NOT fabricate room -- skip the tick.
                return None
            try:
                return int(available_bytes), int(available_cpu)
            except ValueError:
                return None
        # Not a snapshot: reuse acquire_worker's exact class -> exception mapping.
        exception = _OUTCOME_CLASS_EXCEPTIONS[outcome["class"]]
        if exception is None:
            # class=granted from a probe is a contract violation: a non-blocking
            # snapshot must never grant.
            raise WorkerAdmitContractViolation(
                "worker-admit probe returned a grant, which a non-blocking snapshot "
                "must never do: %s" % _describe_outcome(outcome)
            )
        exc = exception(_describe_outcome(outcome))
        exc.reason = outcome.get("reason")  # AIRA-235: reason as an attribute (see acquire_worker)
        raise exc

    def _validate_grant(self, outcome, containment):
        """Return (grant, malformed_reason). malformed_reason is None exactly
        when the grant is usable.

        AIRA-123. The grade decides the shape, in BOTH directions -- required
        keys and FORBIDDEN keys -- and must agree with the backend this run
        bootstrapped into. Every rejection becomes a
        WorkerAdmitContractViolation at the call site: terminal and loud, never
        a silent fallback to unconfined, because a grant this side cannot
        understand is the two ends of the channel disagreeing and the Go
        renderer refuses to PRODUCE any line these rules reject.

        A REJECTED grant still comes back as a best-effort dict rather than
        None, because the caller's cleanup needs `scope` out of it: a malformed
        line can still name a real, already-created cgroup, and AIRA-39 made
        removing it load-bearing (a scope left behind keeps charging the run's
        budget). It carries `scope` only where a scope could legitimately exist
        -- never for an advisory grant, whose whole claim is that there is no
        cgroup, and which must not be able to talk this supervisor into rmdir'ing
        a path it named anyway.

        `grant["scope"]` is None for a ledger-only grant rather than absent, so
        every existing consumer (spawn_worker's fork, _retire_worker's cleanup,
        _forget_worker_scope's rmdir) sees an explicit "there is no scope"
        instead of a KeyError or, worse, a stale value.
        """
        if containment not in _OUTCOME_CONTAINMENTS:
            # Unknown or absent grade: no shape rules apply, so `scope` is
            # passed through for cleanup exactly as the pre-AIRA-123 parser did.
            return {"scope": outcome.get("scope")}, (
                "containment %r is not in this supervisor's catalogue; an absent or "
                "unrecognised grade must never be read as enforced" % (containment,)
            )
        enforced = containment == "enforced"
        grant = {key: outcome[key] for key in _OUTCOME_GRANT_REQUIRED[containment] if key in outcome}
        grant["containment"] = containment
        grant["scope"] = outcome.get("scope") if enforced else None
        expected_backend = _ADMISSION_FOR_CONTAINMENT[containment]
        if expected_backend != self.admission_mode:
            # The bootstrap said one backend and the daemon granted from
            # another: two processes that disagree about what this box is.
            # Neither answer can be trusted, so this is a contract violation
            # rather than something to reconcile silently.
            return grant, (
                "grant containment %r implies the %r backend, but this run bootstrapped "
                "into %r" % (containment, expected_backend, self.admission_mode)
            )
        forbidden = [key for key in _OUTCOME_GRANT_FORBIDDEN[containment] if key in outcome]
        if forbidden:
            return grant, (
                "containment %r must not carry %s" % (containment, ", ".join(sorted(forbidden)))
            )
        missing = [key for key in _OUTCOME_GRANT_REQUIRED[containment] if key not in outcome]
        if missing:
            return grant, "missing required field%s: %s" % (
                "s" if len(missing) != 1 else "", ", ".join(missing)
            )
        for key in _OUTCOME_GRANT_POSITIVE_INTS[containment]:
            try:
                value = int(grant[key])
            except ValueError as exc:
                return grant, "%s must be a positive integer (got %r: %s)" % (key, grant[key], exc)
            if value <= 0:
                return grant, "%s must be a positive integer (got %r)" % (key, grant[key])
        return grant, None

    def _note_cpu_slots_state(self, state):
        """AIRA-64. Say ONCE, on this run's own output, when the daemon could
        not establish CPU governance for it.

        The CPU dimension deliberately fails OPEN (a reading it cannot establish
        must not stall every aitest run on the machine, unlike RAM where an
        unestablished reading risks an outer-scope OOM kill of a whole run). The
        cost of failing open is that a broken gate is INVISIBLE -- which is
        exactly how the AIRA-59 watchdog shipped inert on every real host. So
        the run that is affected gets told, rather than the condition living
        only in the daemon journal.

        An ABSENT token means an older daemon that predates this field, not
        "ok": both are silent here, because inventing a warning for a daemon
        that never claimed anything would be a fabricated diagnosis. The
        real-cgroup test is what proves the gate fires; this is what makes a
        fail-open visible when it does not."""
        if state != "unevaluated" or self._cpu_slots_warned:
            return
        self._cpu_slots_warned = True
        sys.stderr.write(
            "aira aitest: the daemon could not establish CPU-concurrency governance for "
            "this run (cpu_slots=unevaluated); workers are RAM-governed but NOT bounded "
            "against other jobs on this machine, so heavy concurrent runs can still "
            "oversubscribe the CPU\n"
        )

    def _note_swap_cap_state(self, state):
        """AIRA-35. Say ONCE, on this run's own output, when the daemon could
        not bound this run's worker swap.

        cgroup-v2's memory.max bounds MEMORY, not memory+swap. Where swap is
        available and memory.swap.max cannot be set, a worker that exceeds its
        cap is reclaimed into swap and runs to completion instead of being
        killed -- measured: a 512 MiB allocation inside a 32 MiB cap exiting 0
        with half a gigabyte paged out. The per-worker containment this run
        believes it has simply does not happen, and the daemon's aggregate
        sum-over-memory.max guard stops bounding the real footprint too.

        Same shape and same reason as _note_cpu_slots_state: the grant still
        proceeds (refusing would stall every aitest run on such a host), so the
        cost of failing open is that a lost guarantee is invisible -- unless the
        run it affects is told.

        Silent for "enforced" (the cap is set and verified), silent for
        "not-applicable" (this kernel has no swap support at all, proved, so
        memory.max already bounds everything), and silent for an ABSENT token,
        which means a daemon predating this field rather than "ok". Inventing a
        warning for a daemon that never claimed anything would be a fabricated
        diagnosis."""
        if state != "unavailable" or self._swap_cap_warned:
            return
        self._swap_cap_warned = True
        sys.stderr.write(
            "aira aitest: the daemon could not bound this run's worker swap "
            "(swap_cap=unavailable); a worker that exceeds its memory.max will be "
            "reclaimed into swap rather than killed, so per-worker RAM containment "
            "is NOT in force for this run\n"
        )

    def _open_pidfd(self, pid):
        """A pidfd for one forked worker, or None if this host cannot provide
        one.

        AIRA-40. Worker liveness used to be inferred SOLELY from the result
        pipe reaching EOF, and that inference is not sound: a test that itself
        calls os.fork() (or uses multiprocessing's default `fork` start method
        on Linux) without closing inherited fds leaves the grandchild holding a
        DUPLICATE of the worker's result-pipe write end. CLOEXEC cannot help --
        it fires on exec(), not fork() -- so if that grandchild outlives the
        worker (the worker OOM-killed, the grandchild spared), the kernel never
        delivers EOF: one live write end is enough to keep the pipe open. The
        worker's in_flight nodeid was then never cleared, _handle_worker_exit
        never fired, and run()'s stop condition (every worker idle) was never
        satisfiable -- the whole run hung, alive and silent. Verified directly
        on this host: with a grandchild holding the write end, select() reports
        the pidfd ready and the pipe NOT ready.

        A pidfd is the right instrument rather than an os.waitpid(WNOHANG) poll
        on run()'s timeout tick (the ticket's own candidate direction): it goes
        into the SAME select() set as the result pipes, so a death is noticed
        the instant it happens instead of up to a tick later, and -- crucially
        -- observing it does NOT consume the child's exit status, so it cannot
        race _reap_child's own waitpid into a lost or double reap.

        Degrades to None, never to a raised exception: os.pidfd_open needs
        Python 3.9+ and Linux 5.3+, and can fail per-call (ESRCH on a pid
        already reaped by something else). Without it this supervisor keeps
        exactly today's EOF-only behaviour, which is why the loss of the
        independent check is said out loud once rather than left silent."""
        opener = getattr(os, "pidfd_open", None)
        if opener is None:
            self._warn_no_pidfd("this Python has no os.pidfd_open (needs 3.9+ on Linux 5.3+)")
            return None
        try:
            return opener(pid)
        except OSError as exc:
            self._warn_no_pidfd("os.pidfd_open failed for worker %d: %s" % (pid, exc))
            return None

    def _warn_no_pidfd(self, reason):
        # Once per DISTINCT reason, not once per process (build-review): the
        # two conditions have different scope -- a missing os.pidfd_open
        # affects every worker for the whole run, a per-call OSError affects
        # only that one -- so a single flag let one transient ESRCH on the
        # first worker permanently suppress a later report of the permanent
        # condition. Keyed on the reason text with the worker number stripped,
        # so a repeating per-call failure still cannot spam the log.
        key = reason.split(" for worker ")[0]
        if key in self._pidfd_warned:
            return
        self._pidfd_warned.add(key)
        # "for any worker without one", not a flat "crash detection is now
        # EOF-only": the missing-attribute case really does affect every
        # worker, but a per-call OSError affects only that one, and claiming
        # more than was established is the exact habit this project's honesty
        # rules exist to prevent.
        sys.stderr.write(
            "aira aitest: %s -- crash detection falls back to result-pipe EOF alone for any "
            "worker without one, which a test's own forked grandchild can hold open "
            "indefinitely (AIRA-40)\n" % reason
        )

    def _child_close_other_workers_fds(self):
        """A forked child inherits DUPLICATES of every fd already open in
        the parent's fd table -- fork() copies the whole table and there is
        no exec() here for CLOEXEC to ever fire. Without this, a
        later-forked worker keeps a live copy of an EARLIER worker's
        admit-lease pipe (and dispatch/result pipes). So when the
        supervisor later closes ITS OWN copy of an earlier worker's
        admit_process.stdin to retire it, the daemon-side `aira
        worker-admit` CLI's stdin-EOF read never sees EOF (some OTHER fd
        still holds the write end open), and admit_process.wait(timeout=5)
        hangs/raises. Must run before this child does anything else --
        BEFORE closing its own inherited copies of ITS OWN pipes too, so
        order this first in both spawn_worker and _spawn_fallback_worker
        (Task 16)."""
        for state in self.workers.values():
            try:
                state["dispatch_write"].close()
            except Exception:
                pass
            try:
                os.close(state["result_fd"])
            except OSError:
                pass
            # An inherited pidfd (AIRA-40) cannot wedge the parent's own
            # liveness detection the way an inherited pipe write end can --
            # readiness follows the tracked process's exit, not this fd's
            # reference count -- but it is still one more fd this child has no
            # use for, and leaking one per already-running worker into every
            # later fork is exactly the fd-table-copy hygiene the rest of this
            # method exists to enforce.
            pidfd = state.get("pidfd")
            if pidfd is not None:
                try:
                    os.close(pidfd)
                except OSError:
                    pass
            admit_process = state.get("admit_process")
            if admit_process is not None:
                for stream in (admit_process.stdin, admit_process.stdout, admit_process.stderr):
                    if stream is not None:
                        try:
                            stream.close()
                        except Exception:
                            pass

    def spawn_worker(self, estimated_bytes, estimated_cpu=_DEFAULT_CPU_CORES, blocking=True):
        """Admits and forks one worker, returning its pid. Raises
        WorkerAdmitUnavailable/WorkerAdmitDenied if admission fails, a
        WorkerAdmitTerminal subclass (WorkerAdmitRequestInvalid or
        WorkerAdmitContractViolation) if this request can never succeed, or
        WorkerPlacementFailed if the forked child died before confirming it
        joined its granted cgroup scope -- the caller (run()) decides
        fallback/retry/terminal-queue policy for each.

        S2a §10/§11: there is no client-side outer-cap guard any more. With
        workers created as siblings under the slice (not nested under a
        smaller-than-slice outer cap), no aggregate can breach an outer
        oom.group, so AIRA-229's whole-suite kill and AIRA-232's multi-supervisor
        breach dissolve by construction; the daemon's one signed slice ledger and
        each worker's own memory.max are the only RAM bounds, and admission is the
        daemon's alone.

        Safety: the ENTIRE forked-child branch below is wrapped in one
        broad try/except that _exit_child()s (worker.py's coverage-safe
        os._exit wrapper) on ANY exception. A forked child
        must never be allowed to fall through to normal Python control
        flow / interpreter shutdown -- that risks running supervisor-level
        cleanup code fully UNCONFINED. (place_self() itself is separately
        guarded the same way inside fork_worker, Task 12, since it can
        raise before this function's own try even starts.)"""
        # AIRA-259: admission REQUESTED — the start of the light "admission wait"
        # lead-in on the Gantt (the RAM-gated queueing insight). acquire_worker
        # below blocks until the daemon grants.
        request_wall_us = _now_wall_us()
        grant, admit_process = self.acquire_worker(estimated_bytes, estimated_cpu, blocking=blocking)
        # AIRA-259: admission GRANTED. request→granted is the "admission wait" (the
        # RAM-gated queue — deploy's headline insight; it dominates when the slice
        # is contended, which is exactly the scaling case), separated from the
        # granted→ready fork+placement-ack "startup" below, so the wait is not
        # over-attributed to admission.
        granted_wall_us = _now_wall_us()
        # AIRA-123. None here is a LEDGER-ONLY grant: the daemon really admitted
        # this worker against the container's RAM budget, there is simply no
        # cgroup sub-scope to place it in. Every cgroup-dependent step below is
        # skipped for it -- place_self's cgroup.procs write (inside fork_worker),
        # the placement ack that exists solely to PROVE that write happened, and
        # _should_recycle's memory.current/memory.max watermark read (inside
        # run_worker_loop) -- while everything else, admission included, is
        # unchanged. That last clause is the difference from
        # _spawn_fallback_worker, which skips the same steps but is also
        # completely UNGOVERNED and is only ever reached when the daemon itself
        # is unreachable.
        scope = grant["scope"]
        dispatch_read, dispatch_write = os.pipe()
        result_read, result_write = os.pipe()
        pid, in_child = fork_worker(scope)
        if in_child:
            try:
                self._child_close_other_workers_fds()
                os.close(dispatch_write)
                os.close(result_read)
                admit_process.stdin.close()
                admit_process.stdout.close()
                admit_process.stderr.close()
                pipe_in = os.fdopen(dispatch_read, "r")
                pipe_out = os.fdopen(result_write, "w")
                # Placement is already verified by the time we get here --
                # fork_worker's own child branch os._exit()s before ever
                # returning if place_self failed (Task 12) -- so reaching
                # this line already IS the placement proof. One line down
                # the result pipe lets the parent (below) tell "placed
                # fine, died/recycled later" apart from "never even got
                # placed" for its crash-handling logic (spec 4).
                if scope is not None:
                    pipe_out.write(self._PLACED_LINE + "\n")
                    pipe_out.flush()
                run_worker_loop(scope, self.items_by_nodeid, pipe_in, pipe_out)
            except BaseException:
                _exit_child(70)
            _exit_child(0)
        os.close(dispatch_read)
        os.close(result_write)
        # result_read is handled as a RAW fd with manual line-buffering
        # (_read_line_blocking / _drain_available_lines below) for this
        # worker's whole lifetime, never wrapped in os.fdopen()'s buffered
        # TextIOWrapper -- see _drain_available_lines's docstring for why:
        # a buffered readline() can silently pull more than one line off
        # the kernel pipe in a single underlying read, and a later
        # select()-on-the-wrapped-object check cannot see bytes already
        # sitting in the wrapper's own buffer rather than the pipe.
        state = {"result_fd": result_read, "read_buffer": b"", "result_eof": False}
        if scope is not None:
            self._await_placement_ack(pid, grant, admit_process, state, result_read, dispatch_write)
        # AIRA-123. A LEDGER-ONLY worker has no ack, and skipping it is the
        # honest choice rather than a shortcut. The ack exists to PROVE the
        # child joined its granted cgroup (spawn_worker's own comment: "reaching
        # this line already IS the placement proof"); with no cgroup there is
        # nothing to prove, and inventing an "I started" handshake here would
        # give the two paths a shared failure surface whose only real meaning --
        # WorkerPlacementFailed, i.e. "the local cgroup mechanism is broken" and
        # therefore strip containment for the rest of the run -- would be a
        # diagnosis this mode cannot support. A ledger-only child that dies at
        # startup is handled where every other mid-run death already is
        # (_handle_worker_exit), exactly as the daemon-down fallback pool's
        # children are.
        os.set_blocking(result_read, False)
        state.update({
            "grant": grant,
            "admit_process": admit_process,
            "dispatch_write": os.fdopen(dispatch_write, "w"),
            "in_flight": None,
            # AIRA-235: the byte budget this worker was SIZED to (the fit filter
            # in _dispatch_to_idle_workers hands it only tests whose reservation_need
            # fits this). The daemon grants the requested estimated_bytes VERBATIM
            # (worker_admit.go reserves req.estimatedBytes directly), so this IS the
            # worker's real cap; grant["memory_max"] is a STRING (and absent on a
            # ledger-only grant), so estimated_bytes is the numeric authority here.
            "reservation": estimated_bytes,
            # AIRA-261: the CPU-core budget this worker was SIZED to. The fit filter in
            # _dispatch_to_idle_workers hands it only tests whose cpu_need fits this, and the
            # daemon charged exactly this against the cpu ledger, so it is the worker's real
            # cpu allotment; a test needing more cores must go to a differently-sized worker.
            "cpu": estimated_cpu,
            # AIRA-259 Gantt timing: requested (spawn entry) → granted (admission)
            # → ready (now — placement ack already passed for a scoped worker).
            "request_wall_us": request_wall_us,
            "granted_wall_us": granted_wall_us,
            "start_wall_us": _now_wall_us(),
            # Opened only now, on the path where this worker is actually going
            # to be registered: every failure branch above has already reaped
            # the child, and a pidfd for a reaped pid is either invalid or --
            # worse -- refers to whatever process later reuses that pid. The
            # guarantee here is precisely that NOTHING HAS REAPED this one, so
            # its pid cannot be reused underneath us; it is deliberately not a
            # claim that the child is still running (the ack proves it was
            # alive when it wrote, and it may be a zombie by now, which
            # pidfd_open handles).
            "pidfd": self._open_pidfd(pid),
        })
        self.workers[pid] = state
        return pid

    def _await_placement_ack(self, pid, grant, admit_process, state, result_read, dispatch_write):
        """Block until the forked child confirms it joined its granted cgroup
        scope, or fail. Extracted from spawn_worker unchanged (AIRA-123) so the
        ledger-only path, which has no cgroup and therefore nothing to confirm,
        can skip it without duplicating the surrounding fd bookkeeping.

        Raises WorkerAdmitDenied (transient, containment preserved) or
        WorkerPlacementFailed (the local cgroup mechanism is broken)."""
        # AIRA-92: BOUNDED (Sol plan-review, P0). EOF alone covered only a child
        # that DIED before acking; a child alive but wedged before its ack held
        # this untimed read -- and therefore the whole single-threaded dispatch
        # loop -- open indefinitely.
        ack = _read_line_blocking(
            result_read, state,
            timeout=_env_seconds("AIRA_AITEST_PLACEMENT_ACK_TIMEOUT", _PLACEMENT_ACK_TIMEOUT_SECONDS),
        )
        if ack != self._PLACED_LINE:
            ack_timed_out = bool(state.get("read_timeout"))
            # The child died (os._exit'd, above, or from fork_worker's own
            # guard) before ever confirming placement -- it never joined
            # its granted cgroup scope. This is a PLACEMENT failure, not a
            # mid-test crash (Task 15's _handle_worker_exit is for a worker
            # that WAS placed and later died) -- release the now-dead
            # admit lease and raise distinctly so the caller does not
            # spend this nodeid's one-and-only crash-retry budget on it.
            if ack_timed_out:
                # Alive but wedged: it must be killed, or closing our pipe ends
                # below leaves an orphan holding a placed grant, and the scope
                # rmdir below would fail with EBUSY forever.
                try:
                    os.kill(pid, signal.SIGKILL)
                except OSError:
                    pass
            os.close(result_read)
            os.close(dispatch_write)
            _reap_child(pid)
            admit_process.stdin.close()
            _terminate_process(admit_process)
            # Mirrors _retire_worker's best-effort scope cleanup (Fable
            # build-review, final gate): the daemon already granted and
            # CreateWorkerScope already made this directory before the
            # child died -- without this, every placement failure leaks
            # one empty scope directory under the outer scope, and the
            # AIRA-36 reaper cannot sweep it until the whole job's
            # supervisor process is gone (>=2 minutes later).
            self._forget_worker_scope(grant["scope"])
            if ack_timed_out:
                # A TIMEOUT is not proof the local cgroup mechanism is broken,
                # which is exactly what WorkerPlacementFailed asserts and what
                # makes _replace_worker strip containment for the rest of the
                # run. We killed a child that had not yet said anything -- an
                # unestablished result, not a diagnosis. Report it as a denial:
                # containment preserved, the surviving pool keeps dispatching,
                # and the existing retry path tries again. A genuinely broken
                # cgroup mechanism still reaches WorkerPlacementFailed below via
                # the EOF path, which is real evidence.
                sys.stderr.write(
                    "aira aitest: worker %d did not confirm cgroup placement within the "
                    "ack timeout and was killed; treating as a transient denial, "
                    "containment preserved\n" % pid
                )
                raise WorkerAdmitDenied(
                    "worker-admit state=denied class=contended reason=placement-ack-timeout "
                    "for worker %d" % pid
                )
            raise WorkerPlacementFailed("worker %d exited before confirming cgroup placement" % pid)


    def _spawn_fallback_worker(self):
        """No admission, no cgroup placement -- reuses worker.py's own
        execution loop with scope_path=None. The already-emitted
        _disable_daemon warning is the ONLY notice; never warn again per
        worker. Wrapped the same way spawn_worker (Task 13) is: the entire
        forked-child branch _exit_child()s (worker.py's coverage-safe
        os._exit wrapper) on any exception rather than ever
        falling through to normal Python control flow, and every OTHER
        already-known worker's fds are closed before this child does
        anything else (same fd-inheritance hazard as spawn_worker -- this
        is a second, independent os.fork() call site with the identical
        fd-table-copy problem)."""
        dispatch_read, dispatch_write = os.pipe()
        result_read, result_write = os.pipe()
        pid = os.fork()
        if pid == 0:
            try:
                self._child_close_other_workers_fds()
                os.close(dispatch_write)
                os.close(result_read)
                pipe_in = os.fdopen(dispatch_read, "r")
                pipe_out = os.fdopen(result_write, "w")
                run_worker_loop(None, self.items_by_nodeid, pipe_in, pipe_out)
            except BaseException:
                _exit_child(70)
            _exit_child(0)
        os.close(dispatch_read)
        os.close(result_write)
        # Same raw-fd, non-blocking treatment as spawn_worker (Task 13) --
        # no placement ack to wait for here (scope_path=None, nothing to
        # place into), so just flip to non-blocking immediately.
        os.set_blocking(result_read, False)
        self.workers[pid] = {
            "grant": None,
            "admit_process": None,
            "dispatch_write": os.fdopen(dispatch_write, "w"),
            "result_fd": result_read,
            "read_buffer": b"",
            "result_eof": False,
            "in_flight": None,
            # AIRA-235: an UNCONFINED fallback worker has no memory.max, so it
            # "fits everything" -- reservation=None is the sentinel the fit filter,
            # the growth gate and retire-on-no-fit all special-case (Tasks 3/4).
            "reservation": None,
            # AIRA-259 Gantt timing. A fallback worker is ungoverned with NO
            # admission step, so it has no admission-wait lead-in: request is None
            # (build_worker_trace_events then starts the span at ready and emits no
            # "admission wait" span) rather than a second clock read, which would
            # fabricate a spurious few-µs wait that never happened.
            "request_wall_us": None,
            "granted_wall_us": None,
            "start_wall_us": _now_wall_us(),
            # AIRA-40, exactly as on the confined path: this fork site needs
            # the independent liveness signal just as much -- a fallback worker
            # runs the same arbitrary test code, so it inherits the same
            # forked-grandchild-holds-the-pipe hazard. Safe on a child that has
            # already died in the microseconds since the fork: it is a zombie,
            # not reaped, so its pid is still valid and cannot have been reused
            # (verified on this host: pidfd_open on a zombie succeeds and is
            # immediately ready).
            "pidfd": self._open_pidfd(pid),
        }
        return pid

    def _dispatch_to_idle_workers(self):
        """CORRECTED by a second review round: a worker that reports its
        result (cleared to idle by _drain_worker) can still die -- crash,
        OOM -- in the gap between that drain and this dispatch, one
        select() wakeup later than the same-pass EOF case the previous
        fix closed. Without a guard here, the write below raises an
        unguarded BrokenPipeError straight out of run(), crashing the
        whole suite and losing every remaining result. list(...) snapshots
        self.workers since _handle_worker_exit (via _retire_worker) can
        mutate it mid-iteration.

        CORRECTED AGAIN (Sol build-review, AIRA-38 review wave): the
        BrokenPipeError branch's _handle_worker_exit call can itself add a
        FRESH replacement worker to self.workers (via _replace_worker) --
        but that new worker is invisible to a `list(...)` snapshot this
        pass already took, so it would never get a nodeid dispatched to it
        THIS pass. If it is the only live worker left (--aitest-workers=1,
        or simply the last one standing), nothing would ever make its
        result_fd ready in run()'s select() loop, since it has nothing in
        flight to report -- the run hangs forever with queue work still
        pending, since run()'s own select-timeout branch never re-calls
        this method on its own (it only re-dispatches after an actual
        drain). Re-scan whenever a pass crashes a worker, so a same-pass
        replacement gets its first nodeid immediately rather than waiting
        on an event that may never arrive.

        SIMPLIFIED (Fable build-review, final gate): an earlier version of
        this fix re-invoked itself recursively, terminated by comparing
        `set(self.workers)` before and after each pass -- correct in every
        practically reachable case, but with two real (if unlikely) edges
        an iterative loop is immune to: a systemic instantly-dying-worker
        pathology could in principle recurse deep enough to hit CPython's
        default 1000-frame limit (bounded only by requeue_once's own
        per-nodeid cap, roughly 2x the remaining queue), and the pid-set
        diff has a pid-reuse blind spot (astronomically rare, but
        structurally avoidable). Looping on "did this pass crash a
        worker" instead of "did the pid set change" removes both -- no
        recursion depth at all, and no dependence on pid identity."""
        while True:
            crashed_this_pass = False
            for pid, state in list(self.workers.items()):
                # AIRA-262: once a marked leg has tripped the fail-fast abort,
                # dispatch NO further work. Checked INSIDE the loop (not just at
                # entry) because the BrokenPipeError give-up branch below can set
                # the flag mid-pass -- otherwise the remaining idle workers in this
                # same snapshot would still be handed queued nodeids (that the abort
                # is about to kill), and run()'s abort would wait a full select
                # cycle to fire.
                if self.failfast_triggered is not None:
                    return
                if state["in_flight"] is not None:
                    continue
                reservation = state.get("reservation")
                if reservation is None:
                    # AIRA-235: an UNCONFINED fallback worker (no memory.max) fits
                    # everything -- bypass the fit filter and take the next queued
                    # nodeid (next_nodeid keeps its own attempts increment); it is
                    # never retired-on-no-fit. A missing "reservation" key reads as
                    # None here too, but a real idle worker always has it: both
                    # registration sites set it in the same state dict as in_flight,
                    # so any worker idle enough to reach this branch is fully shaped.
                    nodeid = self.next_nodeid()
                else:
                    # AIRA-235: a confined worker is handed the LARGEST ready test
                    # that FITS its reservation (pop=True keeps next_nodeid's attempts
                    # increment, so the crash-retry-once cap survives).
                    nodeid = self._largest_fitting(reservation, state.get("cpu", _DEFAULT_CPU_CORES), pop=True)
                    if nodeid is None and self.queue:
                        # Nothing fits this worker but ready work remains: retire it
                        # and immediately spawn a replacement so the freed quota is
                        # REPACKED, not lost (mirror the recycle path's _retire_worker
                        # + _replace_worker). Flag the pass so the while-True re-scan
                        # dispatches to the fresh replacement THIS pass, exactly as the
                        # BrokenPipe branch below does -- an idle worker holds ONE lease
                        # for life and the ~10s age cap fires only after a completed
                        # test, so a worker waiting for a nodeid it will never fittingly
                        # get would otherwise sit forever.
                        crashed_this_pass = True
                        self._retire_worker(pid, state)
                        self._replace_worker()
                        continue
                if nodeid is None:
                    continue
                members = self._chunks.get(nodeid)
                if members is not None:
                    # AIRA-372: a chunk. Only member 1 becomes in_flight (and is
                    # charged); the supervisor holds the unstarted rest and promotes
                    # the next member on each accepted result. Invariant: rest
                    # non-empty implies in_flight is not None.
                    line = _CHUNK_LINE_PREFIX + json.dumps(members)
                    state["chunk_id"] = nodeid
                    state["rest"] = collections.deque(members[1:])
                    nodeid = members[0]
                    self.attempts[nodeid] = self.attempts.get(nodeid, 0) + 1
                else:
                    line = nodeid
                    state["chunk_id"] = None
                    state["rest"] = collections.deque()
                state["chunk_pos"] = 1
                state["in_flight"] = nodeid
                # Fresh staging buffer per dispatch -- nothing a previous
                # nodeid left behind may ever be replayed against this one.
                state["pending_events"] = []
                try:
                    state["dispatch_write"].write(line + "\n")
                    state["dispatch_write"].flush()
                except BrokenPipeError:
                    # in_flight already correctly holds the nodeid we just
                    # tried to send -- _handle_worker_exit's normal
                    # requeue-once/unevaluated bookkeeping applies exactly
                    # as it does for a worker that dies mid-test.
                    crashed_this_pass = True
                    self._handle_worker_exit(pid, state)
            if not crashed_this_pass:
                return

    def _retire_worker(self, pid, state):
        try:
            state["dispatch_write"].close()
        except BrokenPipeError:
            # close() on a buffered writer flushes first -- if the
            # worker's already dead (found by the same test that caught
            # the dispatch/stop-write gaps above), the flush itself
            # raises. Retirement must proceed regardless; there is
            # nothing left to flush TO.
            pass
        try:
            os.close(state["result_fd"])
        except OSError:
            pass
        # AIRA-40: closing the pidfd here is not mere tidiness. A pidfd is
        # LEVEL-triggered and stays readable for as long as it is open, even
        # after the child has been reaped (verified on this host) -- so a pidfd
        # left open for a retired worker would make every subsequent
        # select() in run() return instantly, spinning the dispatch loop at
        # 100% CPU. Retirement is the single point where a worker leaves
        # self.workers, so it is the single point that must drop this fd.
        pidfd = state.get("pidfd")
        if pidfd is not None:
            state["pidfd"] = None
            try:
                os.close(pidfd)
            except OSError:
                pass
        # AIRA-92 (Sol plan-review, P1): BOUNDED. This sits directly on the
        # dispatch loop -- retirement, recycle and the end-of-run __stop__
        # broadcast all reach it -- so a child that reported its last result and
        # then wedged on the way out (a coverage save, a wedged atexit, an
        # uninterruptible page-fault wait under memory pressure) froze the whole
        # supervisor exactly as a wedged relay did. Its results are already
        # recorded by the time we get here, so escalating to SIGKILL costs
        # nothing and cannot lose data.
        #
        # AIRA-259: this reap is the SINGLE point every retirement (recycle, stop,
        # crash via _handle_worker_exit) funnels through, and os.wait4 returns the
        # child's rusage here — real even for a crashed/SIGKILLed worker — which is
        # the per-worker RSS/CPU/IO the Gantt trace records below.
        rusage = _reap_child(pid)
        # AIRA-344: this worker's live span for the pool summary (ready -> retired).
        ready_us = state.get("start_wall_us")
        if ready_us is not None:
            self._worker_spans.append((ready_us, _now_wall_us()))
        grant = state.get("grant")
        if grant is not None:
            # AIRA-180 §5s.1. The fold happens HERE, not beside
            # _describe_worker_death, and the difference is load-bearing.
            # _describe_worker_death is called only from _handle_worker_exit,
            # which is reached only when a worker CRASHES. _retire_worker is the
            # single point every retirement funnels through -- recycling after a
            # completed test, the end-of-run __stop__ broadcast, and the crash
            # path alike -- so capturing anywhere else would have produced a
            # sample set skewed entirely toward crashes, which can only ever look
            # under-provisioned, never over-provisioned.
            #
            # S2a/T4: this read MUST precede the relay stdin.close() below, not
            # merely _forget_worker_scope. Post-T4 the daemon kill+rmdirs the
            # worker's sibling scope on the relay-EOF that stdin.close() triggers
            # (sub-ms), so a read placed AFTER the close races the daemon's rmdir
            # and loses memory.peak (measured: pool-peak sample_count 1 -> 0). The
            # worker is reaped above, so memory.peak is already final here.
            self._observe_worker_usage(grant)
        else:
            # A daemon-down fallback worker has no scope: its OOM count is unknowable.
            self._oom_group_kills = None
        # AIRA-259: record this worker's Gantt span BEFORE the scope is torn down
        # below (the cgroup peak cross-check needs the still-live scope), and
        # regardless of grant (a fallback/ledger-only worker still gets a span,
        # with cgroup fields absent). No-op unless AIRA_AITEST_MEASURE_DIR is set.
        self._record_worker_trace(grant, state, pid, rusage)
        if state["admit_process"] is not None:
            # Closing the relay's stdin is the lease RELEASE (S15): the relay's
            # io.Copy(stdin) returns, it closes its daemon connection, and the daemon
            # releases this worker's reserve on that EOF. _terminate_process then
            # bounds the wait and escalates to SIGKILL -- a wedged relay that ignored
            # its stdin EOF must never abort the whole run over a best-effort wait, and
            # (equally) must not be left alive HOLDING the connection open, which would
            # keep the reserve charged in the daemon ledger after the worker is gone.
            state["admit_process"].stdin.close()
            _terminate_process(state["admit_process"])
        if grant is not None:
            # _forget_worker_scope rmdirs the scope; post-T4 the daemon may have
            # already removed it on the relay-EOF above, so this is ENOENT-tolerant
            # and merely covers the shim / no-daemon-rmdir path. The peak read above
            # already captured memory.peak while the scope still existed.
            self._forget_worker_scope(grant["scope"])
        # An earlier retirement whose rmdir failed is still charging the ledger;
        # this is the natural moment to try again.
        self._sweep_unremoved_scopes()
        del self.workers[pid]

    def _observe_worker_usage(self, grant):
        """Fold ONE retiring worker's usage into this run's pool sample.

        Pool granularity, deliberately not per-test (spec 3.1): a worker runs
        many tests sequentially inside one cgroup with one memory.max, so the
        budget that is actually granted and actually violated is per-worker. The
        like-for-like observation is therefore the largest peak any worker in
        this pool reached, compared against that per-worker cap. Per-test RSS
        would need sampling inside each test and would reintroduce exactly the
        per-test annotation burden AIRA-33 deliberately removed.

        Every term is independently optional and an absent one stays absent. A
        worker with no cgroup scope (a ledger-only ci-shim grant, or a
        containment-stripped fallback worker) contributes nothing but its
        retirement; an unreadable memory.peak contributes nothing rather than a
        zero.
        """
        scope = grant.get("scope")
        if not scope:
            self._oom_group_kills = None  # no memory.events to read: unsettled
            return
        self._pool_scoped_workers += 1
        # A REAL enforced grant carries the cap as a STRING (the worker-admit outcome
        # parser stores every field as a string), so it is converted ONCE here and the
        # one value feeds both the pool-budget gauge and the measurement record. None
        # where it cannot be read -- never a fabricated 0 (AIRA-231).
        memory_max = _cap_bytes(grant.get("memory_max"))
        # The budget recorded is the cap the daemon actually WROTE on this
        # worker's scope, not what was asked for. Since S2b workers are sized
        # PER-TEST (overhead + @aira_mem), so the pool is heterogeneously capped;
        # this reports the LARGEST per-worker cap in the pool -- a coarse
        # pool-level gauge, not a per-test figure -- because that is the cap an
        # observed peak could actually have grown into.
        if memory_max is not None and memory_max > 0:
            if self._pool_budget is None or memory_max > self._pool_budget:
                self._pool_budget = memory_max
        peak = _read_cgroup_int(os.path.join(scope, "memory.peak"))
        if peak is not None and peak > 0:
            self._pool_peak_samples += 1
            if self._pool_peak_max is None or peak > self._pool_peak_max:
                self._pool_peak_max = peak
        scope_oom = _scope_oom_group_killed(scope)
        if scope_oom:
            self._pool_peak_oom = True
        if scope_oom is None:
            self._oom_group_kills = None
        elif scope_oom and self._oom_group_kills is not None:
            self._oom_group_kills += 1
        # AIRA-230 v7-4: retain this worker's (peak, cap, oom, scope_path) for the
        # measurement report, ONLY when enabled. The cap is the converted memory_max
        # above (None where it cannot be read, NEVER a fabricated 0). The scope_path is
        # the grant's own worker-scope path (S2a/T8): the DETERMINISTIC anchor Task 9's
        # Gate A asserts sibling placement against, so it needs no read and is always a
        # real path here (this method already returned for a scope-less grant).
        if os.environ.get("AIRA_AITEST_MEASURE_DIR", "").strip():
            self._pool_peak_records.append(
                {"peak": peak, "memory_max": memory_max, "oom": scope_oom, "scope_path": scope}
            )

    def _record_worker_trace(self, grant, state, pid, rusage):
        """Append one worker's Gantt span (AIRA-259): supervisor-side timing +
        declared reservation, the cgroup subtree memory.peak/oom where a real
        cgroup exists, and the per-worker RSS / CPU / block-I/O from the reaped
        child's rusage (os.wait4 in _reap_child). rusage is populated by the
        kernel even for a crashed/SIGKILLed worker, so a crash still reports real
        numbers; a worker the reap gave up on (a wedged zombie) yields
        rusage=None and those fields stay absent. Honest: every field the source
        did not expose is absent, never a fabricated 0. No-op unless
        AIRA_AITEST_MEASURE_DIR is set.

        peak_rss_bytes (ru_maxrss) is the largest concurrent RSS of the worker
        PROCESS plus any children it WAITED for -- a MAX, not a sum. It has a FLOOR:
        a worker inherits the supervisor's RSS at fork, so every figure is >= the
        supervisor's own RSS at that moment (a do-nothing worker still reports tens
        of MB) -- read a worker's cost as the DELTA above that floor. It differs
        from cgroup_peak_bytes (the worker SCOPE's subtree peak): COW pages the
        worker inherited from the supervisor are charged to the parent scope, so
        the cgroup figure reads LOWER. The two are DISTINCT measures, NOT a
        cross-check. io_*_bytes are ru_inblock/oublock x512 -- 512-byte BLOCK I/O
        (a disk-pressure signal that undercounts page-cache-satisfied reads),
        not total bytes touched."""
        if not os.environ.get("AIRA_AITEST_MEASURE_DIR", "").strip():
            return
        scope = grant.get("scope") if grant else None
        record = {
            "pid": pid,
            "request_wall_us": state.get("request_wall_us"),
            "granted_wall_us": state.get("granted_wall_us"),
            "start_wall_us": state.get("start_wall_us"),
            "end_wall_us": _now_wall_us(),
            "declared_rss_bytes": state.get("reservation"),
            "scope_path": scope,
            "cgroup_peak_bytes": _read_cgroup_int(os.path.join(scope, "memory.peak")) if scope else None,
            "oom": _scope_oom_group_killed(scope) if scope else None,
            # AIRA-344: this worker's summed measured wait for dispatch (None when no
            # result of its carried one -- absent from the span, never 0) and the count.
            "dispatch_wait_s": (
                state["dispatch_wait_us"] / 1e6 if state.get("dispatches_measured") else None
            ),
            "dispatches_measured": state.get("dispatches_measured", 0),
        }
        if rusage is not None:
            record["peak_rss_bytes"] = rusage.ru_maxrss * 1024  # Linux ru_maxrss is KiB
            record["cpu_user_s"] = rusage.ru_utime
            record["cpu_system_s"] = rusage.ru_stime
            record["io_read_bytes"] = rusage.ru_inblock * 512  # 512-byte block I/O
            record["io_write_bytes"] = rusage.ru_oublock * 512
        self._worker_trace_records.append(record)

    def _emit_worker_trace(self):
        """Write the per-worker Gantt trace as Chrome Trace Event Format
        (AIRA-259), namespaced by supervisor PID so concurrent legs sharing one
        measure dir under the parallel gate never clobber each other. OPT-IN (the
        measure dir) and FAIL-OPEN (advisory telemetry never fails a suite)."""
        measure_dir = os.environ.get("AIRA_AITEST_MEASURE_DIR", "").strip()
        if not measure_dir:
            return
        label = "aitest pool (pid %d" % os.getpid()
        if self.outer_scope and self.outer_scope != _OUTER_SCOPE_SHIM_SENTINEL:
            label += ", %s" % os.path.basename(self.outer_scope.rstrip("/"))
        label += ")"
        events = build_worker_trace_events(self._worker_trace_records, os.getpid(), label)
        try:
            os.makedirs(measure_dir, exist_ok=True)
            path = os.path.join(measure_dir, "aitest-trace-%d.json" % os.getpid())
            with open(path, "w", encoding="utf-8") as handle:
                json.dump({"traceEvents": events, "displayTimeUnit": "ms"}, handle, indent=2, sort_keys=True)
                handle.write("\n")
        except OSError as exc:
            sys.stderr.write(
                "aira aitest: could not write worker trace under %s: %s\n" % (measure_dir, exc)
            )

    def _pool_rootdir_key(self):
        config = self.config
        if config is None:
            return ""
        root = getattr(config, "rootpath", None)
        if root is None:
            root = getattr(config, "rootdir", None)
        if root is None:
            return ""
        return str(root).replace(_POOL_KEY_SEPARATOR, " ")

    def _pool_subject_key(self):
        """This pool's durable subject key: the pytest rootdir followed by the
        invocation arguments, joined by _POOL_KEY_SEPARATOR.

        Leading with the rootdir is what makes an aitest key project-scoped. A
        confine ResourceSignature is argv-only with no cwd term, so `make test`
        in two repositories is ONE subject there; this key is not, and the
        surface that reports both says so rather than implying either.

        Empty when there is no pytest config to read it from (Slice 1's own
        tests construct Supervisor(config=None)), which suppresses the report
        entirely rather than inventing a key."""
        config = self.config
        if config is None:
            return ""
        root = getattr(config, "rootpath", None)
        if root is None:
            root = getattr(config, "rootdir", None)
        if root is None:
            return ""
        invocation = getattr(config, "invocation_params", None)
        args = getattr(invocation, "args", ()) if invocation is not None else ()
        parts = [str(root)] + [str(argument) for argument in args or ()]
        # A separator inside a path or argument would forge a key boundary. It
        # cannot occur in practice; stripping it keeps that true by construction
        # rather than by assumption.
        return _POOL_KEY_SEPARATOR.join(
            part.replace(_POOL_KEY_SEPARATOR, " ") for part in parts
        )

    @property
    def _pool_unannotated_anon_peak(self):
        return self._unannotated_anon_peak_max

    @_pool_unannotated_anon_peak.setter
    def _pool_unannotated_anon_peak(self, value):
        self._unannotated_anon_peak_max = value

    def _report_pool_usage(self):
        """Emit this run's ONE pool sample through the `aira confine-report`
        CLI face (S17: this used to be a separately-named CLI relay; the CLI
        verb is now spelled the same as the wire verb it always sent to the
        daemon -- internal/daemon/confine_report.go, unchanged).

        One subprocess per RUN, not per retirement: _retire_worker fires on
        every recycle, so a relay spawn there would put a fork on the dispatch
        loop's hot path.

        FAIL-OPEN in every direction. A missing relay binary, an unreadable
        peak, no pytest config, a non-zero relay exit and a relay that hangs are
        all silent no-ops on the suite: this is advisory telemetry, and a test
        run must never fail because AIRA could not record how much memory it
        used. Nothing is fabricated to fill a gap -- an absent term is simply
        not sent, and the store records it as unevaluated."""
        anon_peak = self._pool_unannotated_anon_peak
        has_anon = anon_peak is not None and anon_peak > 0
        if self._pool_scoped_workers == 0 and not has_anon:
            # No worker in this run had a cgroup scope at all and no unannotated
            # worker private-memory peak was observed.
            return
        signature = self._pool_subject_key()
        rootdir_key = self._pool_rootdir_key()
        command = os.environ.get("AIRA_AITEST_WORKER_ADMIT_CMD", "")
        if not command:
            return
        repo = os.environ.get("AIRA_AITEST_REPO", "").strip()
        budget_args = []
        if self._pool_budget is not None:
            origin = getattr(self, "_worker_overhead_origin", None)
            if not origin:
                origin = "set" if os.environ.get("AIRA_AITEST_WORKER_OVERHEAD_BYTES") else "default"
            budget_args = ["--budget", str(self._pool_budget), "--budget-basis", "cap:aitest:overhead-env:" + origin]
        if self._pool_scoped_workers > 0 and signature:
            argv = [command, "confine-report", "--kind", "pytest-worker", "--signature", signature]
            if repo:
                argv += ["--repo", repo]
            if self._pool_peak_max is not None:
                argv += ["--peak-rss", str(self._pool_peak_max)]
            if has_anon and signature == rootdir_key:
                argv += ["--anon-peak", str(anon_peak)]
            argv += budget_args
            if self._pool_peak_oom:
                argv.append("--oom")
            try:
                subprocess.run(
                    argv, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                    stderr=subprocess.DEVNULL, timeout=_POOL_REPORT_TIMEOUT_SECONDS,
                    close_fds=True,
                )
            except (OSError, subprocess.SubprocessError):
                pass
        if has_anon and rootdir_key and (self._pool_scoped_workers == 0 or signature != rootdir_key):
            anon_argv = [
                command, "confine-report",
                "--kind", "pytest-worker",
                "--signature", rootdir_key,
            ]
            if repo:
                anon_argv += ["--repo", repo]
            anon_argv += ["--anon-peak", str(anon_peak)]
            anon_argv += budget_args
            try:
                subprocess.run(
                    anon_argv, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                    stderr=subprocess.DEVNULL, timeout=_POOL_REPORT_TIMEOUT_SECONDS,
                    close_fds=True,
                )
            except (OSError, subprocess.SubprocessError):
                pass

    def _emit_measurement_report(self):
        """AIRA-230 v7-4: write this run's structured measurement report when
        AIRA_AITEST_MEASURE_DIR is set, for the committed harness that fixes
        v0.7's tunables (the 256 MiB default, the per-worker headroom, the
        outer-cap allowance base/per_relay + margin, the watermark fraction, the
        MAX_TESTS fork).

        OPT-IN (a no-op unless the env is set; a normal run pays nothing) and
        FAIL-OPEN (advisory telemetry must never fail a suite). HONEST: every
        value the kernel does not expose is written as "unevaluated", NEVER a
        fabricated 0 -- a zero peak would make a pool look infinitely
        over-provisioned to whatever reads this.

        Reuses the reads the pool already makes (the AIRA-180 per-worker
        memory.peak/oom at retirement, retained per-worker in
        _pool_peak_records) and adds exactly ONE new read: the PARENT confine
        scope's memory.peak at full pool, which sets the outer-cap ALLOWANCE.
        Post-S2a the supervisor + framework run DIRECTLY in that parent leaf
        (there is no relocated .aira-supervisor sub-scope any more -- workers are
        first-class siblings under the slice), so the parent scope's own peak IS
        the allowance term. Called after _report_pool_usage; `aira confine` owns
        the parent scope for the life of the launch, so there is nothing of
        aitest's own to tear down after this read."""
        measure_dir = os.environ.get("AIRA_AITEST_MEASURE_DIR", "").strip()
        if not measure_dir:
            return

        def honest(value):
            return value if value is not None else "unevaluated"

        # The supervisor runs in the PARENT confine scope's own leaf (outer_scope
        # is that scope's path), so its memory.peak is that scope's. Skip the
        # ci-shim sentinel (no cgroup) and the unset/fallback case -- both leave
        # the term honestly "unevaluated" rather than opening a bogus path.
        supervisor_peak = None
        if self.outer_scope and self.outer_scope != _OUTER_SCOPE_SHIM_SENTINEL:
            supervisor_peak = _read_cgroup_int(
                os.path.join(self.outer_scope, "memory.peak")
            )

        report = {
            # The ONE new read: sets outer_cap_allowance base + per_relay (§8).
            "supervisor_peak_rss": honest(supervisor_peak),
            # Per-worker peak/cap/oom reads the pool already made at retirement.
            "worker_peak_rss_max": honest(self._pool_peak_max),
            "worker_peak_rss_samples": [
                {
                    "peak": honest(record["peak"]),
                    "memory_max": honest(record["memory_max"]),
                    # honest() here too: _scope_oom_group_killed returns None when
                    # the scope's memory.events could not settle it -- that is
                    # "unevaluated", not a fake "not OOM-killed".
                    "oom": honest(record["oom"]),
                    # The granted worker-scope path (S2a/T8): Gate A's deterministic
                    # sibling-placement anchor. Always a real path in a retained
                    # record (a scope-less grant never reaches _pool_peak_records),
                    # so it is emitted verbatim, not honest()-wrapped.
                    "scope_path": record["scope_path"],
                }
                for record in self._pool_peak_records
            ],
            "worker_peak_rss_sample_count": self._pool_peak_samples,
            "scoped_workers": self._pool_scoped_workers,
            # The AIRA-180 pool budget gauge as-is (AIRA-231 may leave it unset on
            # a real run; reported honestly rather than papered over here).
            "worker_budget": honest(self._pool_budget),
            "oom_group_killed": self._pool_peak_oom,
        }
        # AIRA-344 (additive): the pool summary line's figures, unevaluated when the run
        # window or the measurement was not established.
        report.update(self._pool_summary_fields(honest))
        try:
            os.makedirs(measure_dir, exist_ok=True)
            with open(
                os.path.join(measure_dir, "pool-report-%d.json" % os.getpid()), "w", encoding="utf-8"
            ) as handle:
                json.dump(report, handle, indent=2, sort_keys=True)
                handle.write("\n")
        except OSError as exc:
            # Fail-open: the suite already ran; a report we could not write is a
            # telemetry gap, not a test failure. One honest notice, never a raise.
            sys.stderr.write(
                "aira aitest: could not write measurement report under %s: %s\n"
                % (measure_dir, exc)
            )

    def _pool_summary_fields(self, honest):
        peak, mean, wall_s = _pool_occupancy(self._worker_spans, self._run_start_wall_us, self._run_end_wall_us)
        drain_s = None
        if self._queue_empty_wall_us is not None and self._run_end_wall_us is not None:
            drain_s = max(0, self._run_end_wall_us - self._queue_empty_wall_us) / 1e6
        return {
            "live_workers_peak": peak,
            "live_workers_mean": honest(mean),
            "run_wall_s": honest(wall_s),
            "supervisor_cpu_s": honest(self._run_cpu_s),
            "dispatch_wait_s": honest(self._dispatch_wait_us / 1e6 if self._dispatches_measured else None),
            "dispatches_measured": self._dispatches_measured,
            "tests_completed": self._tests_completed,
            # AIRA-372 (additive): batching's own readings (spec section 8).
            "batch_cap": self._batch_cap,
            "chunk_lengths_cut": _histogram(self._chunk_lengths_cut),
            "chunk_lengths_run": _histogram(self._chunk_lengths_run),
            "drain_s": honest(drain_s),
            "worker_crashes": self._worker_crashes,
            "mid_chunk_crashes": self._mid_chunk_crashes,
            "oom_group_kills": honest(self._oom_group_kills),
            "unstarted_requeued": self._unstarted_requeued,
        }

    def pool_summary(self):
        """The one-line pool summary (AIRA-344) printed after every run; see
        format_pool_summary for what each figure means."""
        return format_pool_summary(
            self._worker_spans, self._run_start_wall_us, self._run_end_wall_us,
            self._run_cpu_s, self._dispatch_wait_us, self._dispatches_measured,
            self._tests_completed,
        )

    def _forget_worker_scope(self, scope):
        """Remove one worker's cgroup scope directory, remembering it for a hygiene
        retry on failure.

        HYGIENE ONLY since S15. AIRA-39's ledger summed memory.max over the outer
        scope's real .aira-worker-* children, so an unremoved scope KEPT CHARGING
        this run's budget and removing it was load-bearing. S15 folded worker
        accounting into the one unified signed ledger, which RELEASES a worker's
        reserve when the relay's connection reaches EOF (the retirement close in
        _retire_worker), NOT when this directory is removed. So a scope left behind
        after an EBUSY no longer shrinks the budget -- it is just a stray empty
        directory, which this best-effort rmdir (and, as the real backstop, the #72
        orphaned-scope reaper) cleans up. Kept rather than dropped because leaking a
        cgroup directory per worker is still untidy, and the retry is nearly free.
        """
        if not scope:
            return
        try:
            os.rmdir(scope)
        except FileNotFoundError:
            self._unremoved_scopes.discard(scope)
        except OSError as exc:
            self._unremoved_scopes.add(scope)
            sys.stderr.write(
                "aira aitest: could not remove worker scope %s: %s (will retry)\n" % (scope, exc)
            )
        else:
            self._unremoved_scopes.discard(scope)

    def _sweep_unremoved_scopes(self):
        """Re-attempt every scope-directory removal that failed earlier.

        At most a handful of rmdir calls, HYGIENE ONLY since S15: a transient EBUSY
        self-heals into a removed directory. It no longer frees budget (S15 releases
        the reserve on the relay's EOF, not on this rmdir), so a scope that stays
        stuck for a while is untidy but not a shrinking pool or a stalled run.
        """
        for scope in sorted(self._unremoved_scopes):
            try:
                os.rmdir(scope)
            except FileNotFoundError:
                self._unremoved_scopes.discard(scope)
            except OSError:
                continue
            else:
                self._unremoved_scopes.discard(scope)

    def _wait_for_admission_or_disable(self, spawn):
        """Retries spawn() (a zero-arg callable performing ONE blocking-claim
        admission attempt) until it succeeds or the daemon is disabled. Returns on
        success, or on WorkerAdmitUnavailable/WorkerPlacementFailed (which
        _disable_daemon and the caller's own fallback handle). WorkerAdmitTerminal
        (either subclass) deliberately propagates to the caller, which marks the
        affected queue unevaluated rather than retrying or silently falling back
        unconfined.

        Under S15 a blocking claim does not POLL to a deadline and then return
        denied -- it BLOCKS in the read until the ledger fits (the read emits the
        periodic "still waiting" notice, so the wait is never silent), so the common
        path here is a single spawn() that returns only once a worker is admitted. A
        WorkerAdmitDenied is now the UNCOMMON case: the relay's connection was
        interrupted by a daemon RESTART (class=contended, reason=response-interrupted)
        before a grant. That is exactly the transient S16 must ride out rather than
        treat as unavailability, so it is retried -- the next claim dials the returned
        daemon and grants. Never returns on saturation, because a daemon that stays
        reachable-but-saturated forever means the run genuinely waits forever, which
        is the honest outcome, not this method's job to silently degrade safety.

        Shared by two EMPTY-POOL callers (run()'s startup, before any worker exists,
        and _replace_worker's last-worker case): with no live worker to starve, a
        blocking claim's unbounded wait is safe here where it would not be on the
        live-pool growth path."""
        while self.daemon_available:
            try:
                spawn()
                return
            except WorkerAdmitDenied:
                # A restart-interrupted claim (or a momentary fork failure): retry.
                # No periodic warning here -- the blocking read already emits one, so
                # this loop stays quiet and just re-issues the claim.
                pass
            except (WorkerAdmitUnavailable, WorkerPlacementFailed) as exc:
                self._disable_daemon(str(exc))
                return
            # A failed rmdir no longer holds budget (S15 released the lease on EOF),
            # but sweeping stray scope directories is free hygiene at the natural
            # retry point; the #72 reaper is the real backstop.
            self._sweep_unremoved_scopes()
            time.sleep(_DENIAL_RETRY_SECONDS)

    def _try_grow_one(self):
        """Probe the ledger's current headroom and, if there is room for one more
        worker, claim and spawn it. Returns True iff a worker was actually added.
        Shared by run()'s startup fill, _maybe_grow_pool, and _replace_worker's
        live-pool case.

        LIVE-POOL SAFE -- this is the load-bearing S16 property. A probe or a bounded
        growth claim NEVER disables the daemon: a transient dial failure during a
        daemon RESTART surfaces here as WorkerAdmitUnavailable, and treating that as
        "daemon gone" would strip RAM containment from the rest of the run over a
        sub-second restart window (the exact fail-open S16 forbids -- and the daemon's
        own restart is ridden out transparently by the Go relay for every lease
        already held). So an Unavailable is "no information this tick": skip, and let
        the next retirement or growth tick try again. Only WorkerPlacementFailed still
        disables (it is LOCAL cgroup evidence, not a transport verdict), and only a
        WorkerAdmitTerminal still drains the queue (a permanent verdict is not made
        less permanent by having been discovered speculatively)."""
        if not self.daemon_available or not self.queue:
            return False
        try:
            available = self._probe_available()
        except WorkerAdmitDenied:
            return False  # a contended snapshot (e.g. the outer-scope lock is busy): skip
        except WorkerAdmitTerminal as exc:
            self._fail_queue_terminal(str(exc))
            return False
        except (WorkerAdmitUnavailable, WorkerPlacementFailed):
            return False  # transient (restart dial window); NEVER disable on the live path
        if available is None:
            return False  # headroom transiently unestablished this tick
        available_bytes, available_cpu = available
        # AIRA-261: no separate available_cpu<1 gate -- the 2-D _largest_fitting below is the
        # SOLE fit authority for BOTH dimensions (it returns None when nothing fits either
        # available_bytes OR available_cpu), so zero cpu headroom falls out as "nothing fits".
        # AIRA-235: largest-first. Size the new worker to the LARGEST ready test that
        # FITS the measured headroom; big tests thus get sized workers as soon as room
        # exists, small tests fill the remaining quota. _largest_fitting is now the
        # SOLE byte-fit authority (it returns None when nothing fits), which is why the
        # old flat `available_bytes < self._run_estimated_bytes` byte-floor gate is
        # GONE: once AIRA_AITEST_WORKER_OVERHEAD_BYTES makes sub-512 needs reachable the
        # old clause would falsely skip a growable tick. pop=False -- the queue is
        # shrunk by the between-spawns dispatch, not here.
        nodeid = self._largest_fitting(available_bytes, available_cpu, pop=False)
        if nodeid is None:
            return False  # no ready test fits the measured headroom (bytes AND cpu) this tick
        # Room a moment ago -> claim it with a BOUNDED read: a lost race (another job
        # took the room in the gap) times out to a denial and skips the tick, so a
        # growth claim can never freeze the single-threaded dispatch loop.
        try:
            self.spawn_worker(self._need_for(nodeid), self._cpu_need_for(nodeid), blocking=False)
            return True
        except WorkerAdmitDenied:
            return False
        except WorkerAdmitTerminal as exc:
            self._fail_queue_terminal(str(exc))
            return False
        except WorkerAdmitUnavailable:
            return False  # transient; do NOT disable on the live path
        except WorkerPlacementFailed as exc:
            self._disable_daemon(str(exc))  # local cgroup mechanism broken -> fall back
            return False

    def _bootstrap_from_empty_pool(self):
        """AIRA-235. Bootstrap progress from an EMPTY pool with a BLOCKING claim sized
        to the SMALLEST ready test -- the one most likely to fit minimal free room on
        a saturated/contended box. Shared by run()'s startup wait and _replace_worker's
        last-worker case: both have no live worker to starve, so an unbounded blocking
        claim is safe here where it would freeze the loop on the live-pool growth path.

        This is the EMERGENCY bootstrap, not the largest-first mechanism: it ALWAYS
        submits (never skips), which is what guarantees forward progress instead of
        blocking forever on the biggest test while smaller runnable ones sit queued.
        Once one worker runs, the growth path (_try_grow_one) takes over largest-first.

        A daemon refusal of exceeds-ceiling means THIS one test cannot fit under the
        slice ceiling even alone: mark only IT unevaluated (a ceiling-specific reason),
        pop it, and retry the next-smallest -- the queue strictly shrinks, so this
        terminates. Every OTHER terminal verdict (a non-ceiling request-invalid, or a
        contract violation) still drains the WHOLE queue, exactly as before. The
        isinstance guard keeps a WorkerAdmitContractViolation whole-queue even in the
        (impossible today) event it carried the token."""
        while self.daemon_available and not self.workers and self.queue:
            nodeid, need, cpu_need = self._smallest_ready()
            if nodeid is None:
                return
            try:
                self._wait_for_admission_or_disable(
                    lambda: self.spawn_worker(need, cpu_need, blocking=True)
                )
            except WorkerAdmitTerminal as exc:
                if isinstance(exc, WorkerAdmitRequestInvalid) and \
                        getattr(exc, "reason", None) == WORKER_ADMIT_REASON_EXCEEDS_CEILING:
                    self.queue.remove(nodeid)
                    # AIRA-372: a chunk id stands for its members; uniform need
                    # implies uniform annotation, so members[0] picks the wording.
                    members = self._members(nodeid)
                    if members[0] in self._annotated:
                        knob = "lower its @aira_mem, lower any @aira_cpu, or raise the slice ceiling"
                    else:
                        knob = (
                            "it declares no @aira_mem, so its memory reservation is the "
                            "per-worker overhead -- lower AIRA_AITEST_WORKER_OVERHEAD_BYTES, "
                            "add an @aira_mem marker, lower any @aira_cpu marker, or raise the "
                            "slice ceiling"
                        )
                    reason = (
                        "the daemon refused this test's reservation (%d bytes / %d CPU cores): "
                        "one of them exceeds the slice ceiling. If the slice is busy this may "
                        "clear with less concurrent load; otherwise %s" % (need, cpu_need, knob)
                    )
                    for member in members:
                        self.results.setdefault(member, "unevaluated")
                        self._unevaluated_reasons.setdefault(member, reason)
                    continue
                self._fail_queue_terminal(str(exc))
                return
            return  # a worker now exists, or the daemon was disabled during the wait

    def _replace_worker(self):
        """Acquire a fresh worker if queue work remains -- shared by the recycle and
        crash/retry paths.

        With OTHER workers still alive, replacement is speculative: probe the ledger
        and grow only if there is room (_try_grow_one), which never blocks the
        single-threaded dispatch loop and never disables the daemon on a transient.
        No room simply means "don't replace yet" -- some other worker's eventual
        retirement calls _replace_worker again, or _maybe_grow_pool does.

        With an EMPTY pool (this was the LAST worker -- the caller always retires
        before replacing), there is no later retirement to hook a retry off of, so
        wait it out with a blocking claim rather than let the run end with queue work
        undone. WorkerAdmitTerminal drains the queue to unevaluated (a permanent
        verdict, daemon left healthy); WorkerAdmitUnavailable/WorkerPlacementFailed
        fall back to an unconfined worker -- the only two classes that mean the
        daemon path is genuinely not going to work."""
        # AIRA-262 fail-fast: the pool is aborting; never spawn a replacement. A
        # recycle/crash in the same _service_ready_workers pass reaches here BEFORE
        # run() regains control to see the flag, and on the LAST worker the
        # empty-pool branch below is a BLOCKING claim -- on a saturated daemon the
        # "fail-fast" would then stall indefinitely admitting a worker it is about
        # to kill. This guard is the seam that makes the run()-level abort prompt.
        if self.failfast_triggered is not None:
            return
        if not self.queue:
            return
        if self.daemon_available:
            if self.workers:
                # Other workers are still dispatching: a speculative probe-then-claim,
                # never a blocking claim that would freeze the loop. Skip the grow if
                # the live pool already covers every ready nodeid -- else several
                # no-fit retirements in one dispatch pass each spawn a replacement for
                # the same oversized test, leaving surplus workers holding reservations
                # with no work (the same cover guard run()'s fill loop uses).
                if self._pool_covers_the_queue():
                    return
                self._try_grow_one()
                return
            # Empty pool: bootstrap progress with a blocking claim sized to the
            # SMALLEST ready test (AIRA-235). The helper marks-and-drains terminals
            # itself, so on return either a worker exists, or the daemon was disabled
            # (fall through to the fallback spawn), or the queue was drained.
            self._bootstrap_from_empty_pool()
            if self.daemon_available:
                return  # a worker now exists, or the queue was drained to unevaluated
            # else: the wait's own WorkerAdmitUnavailable/WorkerPlacementFailed branch
            # already called _disable_daemon -- fall through to the fallback spawn
            # rather than leave the pool empty with queue work still undone.
        # Enforce the SAME min(worker_count, max_workers_fallback) TOTAL pool cap
        # run()'s own startup path enforces (Fable build-review, final gate): a run
        # that had admitted N confined workers before a mid-run daemon crash must
        # drain down to the promised cap, not converge back to N concurrent UNCONFINED
        # workers -- which would contradict _disable_daemon's own warning text.
        if len(self.workers) < min(self._run_worker_count, self.max_workers_fallback):
            self._spawn_fallback_worker()

    def _maybe_grow_pool(self):
        """S15/S16. One attempt to grow the pool back toward its requested size,
        rate-limited to once a second, sizing growth from the probe SNAPSHOT's
        available_bytes/available_cpu rather than a speculative grant (which S15
        removed -- a probe never grants now, see _probe_available / _try_grow_one).

        This exists because the startup fill stops on its first no-room and nothing
        else ever tries to grow again: _replace_worker replaces one worker on a
        retirement, it does not restore a pool to its target size, and run()'s
        follow-up wait only fires when the pool is completely EMPTY. With a
        machine-wide RAM+CPU bound a denial at startup is the NORMAL case on a busy
        box, so without this a run that got 1 of its N workers would keep exactly one
        worker for its whole lifetime. It also makes the bound FAIR rather than
        first-come-first-served: an incumbent that recycles re-requests immediately
        from its own retirement path, so without a periodic probe from everyone else
        it would reclaim its own slot forever while a newcomer sat at its floor.

        Called from every dispatch-loop iteration, not just the idle branch: a suite
        of sub-second tests keeps the loop's descriptors continuously ready, so the
        select() timeout may never be reached at all. Returns True when the pool
        actually grew, so the caller can dispatch to the new worker immediately."""
        if not self.daemon_available or not self.queue:
            return False
        if len(self.workers) >= self._run_worker_count or self._pool_covers_the_queue():
            return False
        now = time.monotonic()
        if now - self._last_growth_probe < _GROWTH_PROBE_INTERVAL_SECONDS:
            return False
        self._last_growth_probe = now
        return self._try_grow_one()

    def _drain_worker(self, pid, state):
        """Handles every line CURRENTLY AVAILABLE for this worker's result
        pipe in one pass via _drain_available_lines (module-level, defined
        alongside WorkerPlacementFailed), not just the first -- multiple
        already-flushed result lines (e.g. from a burst of fast tests) can
        legitimately be available at once by the time select() wakes the
        caller. Must run to completion for a ready worker BEFORE
        _dispatch_to_idle_workers is called for this select() wakeup. See
        _drain_available_lines's own docstring for why this reads a raw fd
        directly rather than select()-checking a buffered file object.

        A result line ending in worker._RECYCLE_SUFFIX means this worker
        is retiring after this test -- worker.py sends that as PART OF the
        same line as the result, never as a separate later message,
        specifically so this method never has a window where it has
        cleared state["in_flight"] (making the worker look idle to
        _dispatch_to_idle_workers) without ALSO already knowing the worker
        is retiring. An earlier design sent a standalone "__recycle__"
        line after the result; that left a real race (not just a buffering
        artifact -- a genuine scheduling gap between the worker sending its
        result and separately checking+sending recycle) where the
        supervisor could dispatch a fresh nodeid to a worker that had
        already decided, but not yet said, that it was retiring --
        silently losing that dispatch with nothing to detect the loss by.

        EOF (_drain_available_lines set state["result_eof"]) means the
        worker's result pipe closed without a terminating record for its
        in-flight nodeid -- a crash (kernel OOM, host watchdog, any
        non-reporting exit).

        CORRECTED by build-review: a worker can flush its LAST result and
        then crash immediately afterward (e.g. an OOM triggered by
        whatever it does right after reporting, between tests -- spec 3.4
        calls exactly this "a normal, expected event"), so a single
        _drain_available_lines call can return that final result line AND
        set result_eof TOGETHER, in one pass. The original version only
        checked result_eof when `lines` was completely empty, so this case
        fell through: the result got recorded, in_flight was cleared
        (making the worker look idle), and the caller's very next
        _dispatch_to_idle_workers (or a __stop__ broadcast) tried to write
        into the dead worker's dispatch pipe -- an unguarded
        BrokenPipeError that propagated out of run() and lost every
        remaining result, on a crash the spec explicitly requires this
        loop to tolerate gracefully. Checking result_eof AFTER the loop,
        unconditionally, closes this: by then in_flight is already None
        (this result's own outcome, correctly recorded), so
        _handle_worker_exit's nodeid = state["in_flight"] is None and it
        skips straight to retiring and replacing the worker -- no
        double-write to results, just cleanup, exactly like a worker that
        crashed with no trailing result at all."""
        lines = _drain_available_lines(state["result_fd"], state)
        for line in lines:
            if line.startswith(_EVENT_LINE_PREFIX):
                # A Slice 2 event line: STAGE it against the current in-flight
                # nodeid, never replay it here. Nothing from this batch may
                # reach a real pytest hook until (a) the whole batch has been
                # validated/deserialized AND (b) this nodeid's plain result
                # line has been confirmed -- both, not either. Staging is what
                # makes replay crash-atomic: a worker that dies before its
                # result line leaves its staged batch discarded with the
                # worker's own state dict, so a later retry's events can never
                # be replayed twice.
                #
                # An event line with NOTHING in flight, or one whose JSON does
                # not even parse, takes the crash path IMMEDIATELY (v5, Fable's
                # precision fix) rather than being staged for the later batch
                # check to catch: it keeps the crash diagnostic accurate about
                # where things actually went wrong.
                if state["in_flight"] is None:
                    sys.stderr.write(
                        "aira aitest: worker %d sent a report event with no test in flight; "
                        "treating worker as crashed\n" % pid
                    )
                    return self._handle_worker_exit(pid, state)
                try:
                    event = json.loads(line[len(_EVENT_LINE_PREFIX):])
                except ValueError as exc:
                    sys.stderr.write(
                        "aira aitest: worker %d sent an unparseable report event while running %r "
                        "(%s); treating worker as crashed\n" % (pid, state["in_flight"], exc)
                    )
                    return self._handle_worker_exit(pid, state)
                state.setdefault("pending_events", []).append(event)
                continue
            recycling = line.endswith(_RECYCLE_SUFFIX)
            if recycling:
                line = line[: -len(_RECYCLE_SUFFIX)]
            # AIRA-344: the worker-measured dispatch wait rides after the outcome.
            line, waited_us = _split_dispatch_wait(line)
            # rpartition, not partition: a parametrized pytest nodeid can
            # legitimately contain a space (e.g. test_p[a b]) -- outcome
            # never does (always one of passed/failed/skipped/error), so
            # splitting on the LAST space is the only correct split.
            # partition() split on the FIRST space instead, truncating any
            # space-bearing nodeid and losing its real result -- found by
            # build-review via live repro against real pytest (both
            # review lineages independently, same root cause and fix).
            nodeid, _, outcome = line.rpartition(" ")
            if nodeid != state["in_flight"]:
                # A corrupted result record must never be attributed to a
                # garbage nodeid. Leave the real in-flight nodeid intact
                # and use the ordinary crash path so it receives its
                # requeue-once/unevaluated treatment instead.
                sys.stderr.write(
                    "aira aitest: worker %d reported result for %r while running %r; treating worker as crashed\n"
                    % (pid, nodeid, state["in_flight"])
                )
                return self._handle_worker_exit(pid, state)
            # BOTH conditions, never either alone: the whole staged batch must
            # validate/deserialize AND this nodeid's plain result line must be
            # confirmed (the check just above) before ANY of it reaches a real
            # pytest hook. Validating the ENTIRE batch first -- rather than
            # dispatching as we parse -- is Sol round-2's requirement: a
            # malformed LATER event in an otherwise-valid batch would otherwise
            # leave earlier events already replayed with no way to un-replay
            # them.
            materialized = self._materialize_events(state.get("pending_events", ()), nodeid)
            if materialized is None:
                sys.stderr.write(
                    "aira aitest: worker %d sent an invalid report batch for %r; "
                    "treating worker as crashed\n" % (pid, nodeid)
                )
                return self._handle_worker_exit(pid, state)
            if nodeid not in self._annotated:
                for raw_ev in state.get("pending_events", ()):
                    if isinstance(raw_ev, dict) and raw_ev.get("kind") == "logfinish":
                        anon_val = raw_ev.get("unannotated_anon_peak")
                        if isinstance(anon_val, int) and not isinstance(anon_val, bool) and anon_val > 0:
                            if self._unannotated_anon_peak_max is None or anon_val > self._unannotated_anon_peak_max:
                                self._unannotated_anon_peak_max = anon_val
            for event in materialized:
                self._replay_event(event)
            state["pending_events"] = []
            # AIRA-262: _record_result also trips the fail-fast abort when this
            # nodeid is a marked leg that did not pass. Set BEFORE the recycle
            # branch below so its _replace_worker sees the flag and declines to
            # spawn; run() checks the flag after this drain and aborts the pool.
            self._record_result(nodeid, outcome)
            rest = state.get("rest")
            if rest and not recycling:
                # AIRA-372: the worker has already started the next member (its
                # nextitem); it becomes in_flight now and is charged now.
                promoted = rest.popleft()
                state["in_flight"] = promoted
                self.attempts[promoted] = self.attempts.get(promoted, 0) + 1
                state["chunk_pos"] = state.get("chunk_pos", 1) + 1
            else:
                # Every dispatched unit, chunk or single (spec 8: what actually ran).
                self._chunk_lengths_run[state.get("chunk_pos", 1)] += 1
                state["in_flight"] = None
                # The one reset that keeps an idle worker's death from reading as a
                # mid-chunk crash (_handle_worker_exit keys on chunk_pos > 1).
                state["chunk_pos"] = 0
            # AIRA-344: counted only once the result is accepted (after the batch check),
            # so a result taking the crash path above never counts as completed.
            self._tests_completed += 1
            if waited_us is not None:
                self._dispatches_measured += 1
                self._dispatch_wait_us += waited_us
                state["dispatch_wait_us"] = state.get("dispatch_wait_us", 0) + waited_us
                state["dispatches_measured"] = state.get("dispatches_measured", 0) + 1
            if recycling:
                if rest:
                    # AIRA-372 (spec 5.3): a recycle mid-chunk is routine, so the
                    # unstarted rest goes back to the queue head as ONE entry, still
                    # uncharged: the reused chunk id for two or more members, else the
                    # bare nodeid.
                    remaining = list(rest)
                    rest.clear()
                    if len(remaining) >= 2:
                        self._chunks[state["chunk_id"]] = remaining
                        self.queue.insert(0, state["chunk_id"])
                    else:
                        self.queue.insert(0, remaining[0])
                    self._unstarted_requeued += len(remaining)
                self._retire_worker(pid, state)
                self._replace_worker()
                return
        if state.get("result_eof"):
            self._handle_worker_exit(pid, state)

    def _materialize_events(self, raw_events, nodeid):
        """Validates and fully deserializes an ENTIRE staged batch, returning
        a list of replayable ("kind", payload) pairs, or None if ANY entry in
        it is unusable. Calls no pytest hook that has an observable effect --
        pytest_report_from_serializable is a pure constructor.

        Returns [] when this Supervisor has no config: with no hook caller
        there is nothing to replay into (Slice 1's own tests construct
        Supervisor() that way), and staging silently degrades to a no-op
        rather than to a fabricated result."""
        if self.config is None:
            return []
        materialized = []
        for raw in raw_events:
            try:
                event = _untag_tuples(raw)
            except Exception:
                return None
            if not isinstance(event, dict):
                return None
            # EVERY event's own nodeid must match in_flight, not just the plain
            # result line's (Sol round-2): a WELL-FORMED event for the WRONG
            # nodeid -- e.g. from the AIRA-40-class inherited-fd surface, where
            # some other forked process holds this pipe's write end -- must go
            # through the same crash path as a malformed one, never be
            # attributed to the test actually running here.
            if event.get("nodeid") != nodeid:
                return None
            kind = event.get("kind")
            if kind in ("logstart", "logfinish"):
                location = event.get("location")
                if not isinstance(location, tuple):
                    return None
                materialized.append((kind, (nodeid, location)))
            elif kind == "report":
                data = event.get("data")
                # pytest's own serialization stamps $report_type
                # (pytest_report_to_serializable). Checking it here catches a
                # malformed or foreign payload earlier and far more precisely
                # than waiting for a downstream AttributeError -- and
                # pytest_report_from_serializable itself returns None for a
                # payload without it, which would be a silent drop.
                if not isinstance(data, dict) or data.get("$report_type") != "TestReport":
                    return None
                try:
                    report = self.config.hook.pytest_report_from_serializable(
                        config=self.config, data=data
                    )
                except Exception:
                    return None
                if report is None or getattr(report, "nodeid", None) != nodeid:
                    return None
                materialized.append(("report", report))
            else:
                return None
        return materialized

    def _replay_event(self, event):
        """Fires ONE already-validated event into the supervisor's own real
        pytest hooks -- the same hooks junitxml and terminalreporter listen on,
        which is the entire point of Slice 2."""
        kind, payload = event
        if kind == "report":
            self.config.hook.pytest_runtest_logreport(report=payload)
            self._replayed_nodeids.add(payload.nodeid)
            return
        nodeid, location = payload
        if kind == "logstart":
            self.config.hook.pytest_runtest_logstart(nodeid=nodeid, location=location)
        else:
            self.config.hook.pytest_runtest_logfinish(nodeid=nodeid, location=location)

    def _synthesize_unevaluated_reports(self):
        """ONE structurally complete final pass, run after the dispatch loop
        finishes -- not a hunt for every call site that can leave a nodeid
        unevaluated (v4's approach, which review found still missed a third
        site).

        Iterating self.items_by_nodeid is MANDATORY, not a style choice (Sol
        round-3): it is the full universe of collected items, so it is the only
        collection that can catch a nodeid missing from self.results ENTIRELY --
        exactly the `results.get(nodeid, "unevaluated")` default case that
        motivated this redesign. Iterating self.results' own keys would leave
        that gap completely intact.

        Report shape: outcome="failed", never the literal string "unevaluated".
        TestReport.outcome is only ever meaningfully passed/failed/skipped to
        junitxml and terminalreporter; an unrecognized outcome is silently
        IGNORED by junitxml's own rendering, which is precisely the
        silently-missing-result failure this exists to prevent. This mirrors
        xdist's own handle_crashitem precedent: a synthetic failure report,
        never a fabricated pass, whenever a real report can never arrive."""
        if self.config is None:
            return
        # pytest.TestReport, the PUBLIC export (verified identical to
        # _pytest.reports.TestReport on the installed version), imported here
        # rather than at module scope so supervisor.py keeps importing cleanly
        # in a context without pytest on the path.
        from pytest import TestReport

        for nodeid, item in self.items_by_nodeid.items():
            if self.results.get(nodeid, "unevaluated") != "unevaluated":
                continue
            if nodeid in self._replayed_nodeids:
                continue
            reason = self._unevaluated_reasons.get(
                nodeid, "no worker ever reported a result for it"
            )
            location = getattr(item, "location", None)
            if not isinstance(location, tuple) or len(location) != 3:
                fspath = nodeid.split("::")[0]
                location = (fspath, None, nodeid)
            now = time.time()
            report = TestReport(
                nodeid=nodeid,
                location=location,
                keywords={name: 1 for name in getattr(item, "keywords", ())},
                outcome="failed",
                longrepr="unevaluated: %s" % reason,
                # when="call" is a deliberate choice, verified against real
                # junitxml output: it renders as <failure message="unevaluated:
                # ..."/>, whereas a synthetic non-call phase renders as
                # <error message='failed on setup with "..."'/> -- text that
                # would be actively untrue here, since setup was never even
                # reached.
                when="call",
                sections=[],
                duration=0.0,
                # --durations and junit's own time= attribute read start/stop
                # directly; leaving them at the constructor's 0 default is a
                # small but real, easily-avoided fidelity gap.
                start=now,
                stop=now,
                user_properties=[],
            )
            self.config.hook.pytest_runtest_logstart(nodeid=nodeid, location=location)
            self.config.hook.pytest_runtest_logreport(report=report)
            self.config.hook.pytest_runtest_logfinish(nodeid=nodeid, location=location)
            self._replayed_nodeids.add(nodeid)

    def _record_result(self, nodeid, outcome):
        """Record a worker's terminating outcome for nodeid, and (AIRA-262) trip
        the fail-fast abort if nodeid is a marked leg that did not pass. "error"
        counts (a setup/teardown failure is still "did not pass"); "passed" and
        "skipped" never trip; an unmarked failure never trips. First-write-wins:
        the FIRST tripping leg names the abort, so a second marked failure in the
        same drain pass never overwrites it."""
        self.results[nodeid] = outcome
        if (
            self.failfast_triggered is None
            and outcome in ("failed", "error")
            and nodeid in self._failfast
        ):
            self.failfast_triggered = nodeid

    def _abort_pool(self):
        """AIRA-262: a fail-fast leg did not pass -- tear the whole pool down at
        once. SIGKILL each live worker UP FRONT: an in-flight worker is busy inside
        a test and never reads its dispatch pipe, so _retire_worker's dispatch-pipe
        close cannot stop it and _reap_child would wait the full reap timeout (and
        hold the lease charged) before escalating to SIGKILL. Killing first makes
        each _retire_worker reap immediately, then release the lease (relay
        stdin.close) via the very crash-funnel every retirement already uses -- so
        this adds no new teardown path, only a prompt kill in front of it. The
        snapshot list() lets _retire_worker's `del self.workers[pid]` run safely
        under iteration."""
        for pid, state in list(self.workers.items()):
            # AIRA-262: give the KILLED in-flight test a self-explaining reason, so
            # its synthesized unevaluated report (junit + terminal) says WHY it has
            # no result rather than the generic "no worker ever reported" default.
            inflight = state.get("in_flight")
            if inflight is not None:
                self._unevaluated_reasons.setdefault(
                    inflight,
                    "killed by the fail-fast abort (tripped by %s)" % self.failfast_triggered,
                )
                # AIRA-372: the killed unit still counts in the run-length histogram,
                # as the members that completed before the kill (as on a crash).
                self._chunk_lengths_run[max(state.get("chunk_pos", 0) - 1, 0)] += 1
            # AIRA-372: the rest of a chunk this worker held. "No result", not "not
            # started": the worker begins the next member as soon as it sends a
            # result, before the supervisor has read it.
            for member in state.get("rest") or ():
                self._unevaluated_reasons.setdefault(
                    member,
                    "no result before the fail-fast abort (tripped by %s) stopped the pool"
                    % self.failfast_triggered,
                )
            try:
                os.kill(pid, signal.SIGKILL)
            except OSError:
                # Already gone (reaped/exited); retirement below still reaps and
                # releases. Never abort the abort over a kill of a dead pid.
                pass
            self._retire_worker(pid, state)

    def _handle_worker_exit(self, pid, state):
        """A worker stopped reporting without a terminating record for its
        in-flight nodeid: a crash (kernel OOM, host watchdog, any non-reporting
        exit). Requeue once; a second failure here is unevaluated -- distinct
        from failed everywhere results are aggregated, never silently folded
        into either outcome.

        Reached from TWO independent detections since AIRA-40, and the second
        is the authoritative one: the result pipe reaching EOF, and the
        worker's own pidfd going ready in run()'s select() set. EOF is an
        INFERENCE about the process from the state of a pipe, and it is
        unsound in one direction -- a grandchild the test itself forked can
        hold a duplicate write end open past the worker's death, so EOF never
        arrives (see _open_pidfd). The pidfd observes the process itself, so it
        cannot be held open by a third party. EOF is kept because it is
        genuinely sufficient in the overwhelmingly common case, arrives at the
        same instant there, and is all there is on a host too old for
        pidfds."""
        nodeid = state["in_flight"]
        self._worker_crashes += 1
        chunk_pos = state.get("chunk_pos", 0)
        if chunk_pos > 1:
            # AIRA-372 (spec 5.4): said here, before the retry, whatever the retry
            # does -- a retried member usually passes alone, and a death caused by
            # what the chunk accumulated would otherwise stay invisible. "lost", not
            # "died": a live worker whose report batch failed validation lands here
            # too. chunk_pos > 1 implies in_flight is set, because chunk_pos is
            # reset to 0 wherever in_flight is cleared.
            self._mid_chunk_crashes += 1
            # AIRA-376: after a fail-fast trip (an earlier result in this same drain
            # pass) the pool is about to be aborted, so the member is not retried.
            if self.failfast_triggered is not None:
                then = "not retrying it: the fail-fast abort (tripped by %s) stops the pool" % (
                    self.failfast_triggered,
                )
            else:
                then = "retrying it alone"
            earlier = chunk_pos - 1
            sys.stderr.write(
                "aira aitest: worker %d was lost while running item %d of a chunk (%s); "
                "%s had run with shared fixtures alive; %s\n"
                % (pid, chunk_pos, nodeid,
                   _count_of(earlier, "earlier item"), then)
            )
        if nodeid is not None:
            # Members of this unit (chunk or single) that completed before the loss.
            self._chunk_lengths_run[max(chunk_pos - 1, 0)] += 1
        rest = state.get("rest") or ()
        # BEFORE _retire_worker, which removes the scope directory
        # (_forget_worker_scope's os.rmdir): once it is gone the evidence for
        # WHY this worker died is gone with it.
        grant = state.get("grant")
        scope = grant.get("scope") if grant else None
        was_oom = bool(scope and _scope_oom_group_killed(scope))
        failed_cap = state.get("reservation") or _cap_bytes(grant.get("memory_max") if grant else None) or 0
        death = self._describe_worker_death(pid, state)
        # AIRA-372: kill before retiring, as _abort_pool does. A worker lost while
        # still alive (an invalid report batch, a mid-chunk loss) would otherwise run
        # on into its next member while _reap_child waits out the reap timeout.
        # Through the pidfd only: it names this exact unreaped child, so the signal
        # can never reach a reused pid. A worker with no pidfd keeps the bounded reap.
        pidfd = state.get("pidfd")
        if pidfd is not None:
            try:
                signal.pidfd_send_signal(pidfd, signal.SIGKILL)
            except OSError:
                pass
        self._retire_worker(pid, state)
        # AIRA-372 (spec 5.2): the unstarted rest of a chunk goes back to the queue
        # head as single items, uncharged, in collection order behind the in-flight
        # member requeued below. Singles because the crash may have been caused by
        # what the chunk accumulated.
        for member in reversed(rest):
            self.queue.insert(0, member)
        self._unstarted_requeued += len(rest)
        if nodeid is not None and was_oom and failed_cap > 0:
            raised_need = max(2 * failed_cap, self._worker_overhead_bytes)
            if raised_need > self._need_for(nodeid):
                self.reservation_need = {**self.reservation_need, nodeid: raised_need}
        if nodeid is not None and not self.requeue_once(nodeid):
            self.results[nodeid] = "unevaluated"
            self._unevaluated_reasons.setdefault(nodeid, death)
            # AIRA-262: a marked leg whose worker crashed out (OOM/segfault) and
            # exhausted its one requeue never emitted a result line, so
            # _record_result never saw it -- but "the leg did not pass" is the
            # fail-fast contract, so trip the abort here too. BEFORE _replace_worker
            # below, which the flag then stops from spawning (a crash of the LAST
            # worker would otherwise hit the blocking empty-pool claim). First-write
            # wins, matching _record_result.
            if self.failfast_triggered is None and nodeid in self._failfast:
                self.failfast_triggered = nodeid
        self._replace_worker()

    def _describe_worker_death(self, pid, state):
        """Why this worker stopped reporting, in the terms an operator can act
        on -- read from the worker scope's own memory.events BEFORE the scope
        is removed.

        AIRA-35 makes this necessary rather than decorative. Until it landed,
        nothing capped a worker's swap, so a worker over its memory.max was
        reclaimed into swap and its test PASSED; with memory.swap.max=0 that
        same worker is now group-killed, requeued once, and reported
        unevaluated. Turning a silent pass into an unevaluated is correct --
        it is the containment this product claims -- but only if the report
        says which limit was hit and which knob raises it. Since S2b the cap is
        per-test: overhead (AIRA_AITEST_WORKER_OVERHEAD_BYTES, 512 MiB default)
        plus the test's own @aira_mem increment. So the remedy depends on whether
        the test is annotated -- raise its @aira_mem marker, else raise the
        overhead knob / add a marker. AIRA_AITEST_ESTIMATED_BYTES no longer sizes
        workers, so the message must never name it.

        Attribution is sound because memory.events counters are per-scope and
        propagate only upward: oom_group_kill > 0 on THIS scope means THIS
        scope's own memory.oom.group fired, not an ancestor's.

        Every uncertainty falls back to the generic sentence rather than
        guessing: a worker with no grant (a containment-stripped fallback
        worker has none), an already-removed or unreadable scope, and a kernel
        whose memory.events omits oom_group_kill all reach it. A fabricated OOM
        claim would be worse than a vague true one."""
        generic = (
            "worker %d stopped reporting while running it, and the one "
            "retry did too" % pid
        )
        grant = state.get("grant")
        if not grant:
            return generic
        scope = grant.get("scope")
        if not scope:
            return generic
        # _scope_oom_group_killed returns None for every uncertainty -- an
        # unreadable or already-removed scope, an undecodable file, a kernel
        # whose memory.events omits the counter -- and None collapses into the
        # generic sentence here exactly as False does. A fabricated OOM claim
        # would be worse than a vague true one.
        if not _scope_oom_group_killed(scope):
            return generic
        if state.get("in_flight") in self._annotated:
            remedy = "raise its @aira_mem marker (or the slice ceiling)"
        else:
            remedy = (
                "this test declares no @aira_mem, so its cap is the per-worker "
                "overhead -- raise AIRA_AITEST_WORKER_OVERHEAD_BYTES or add an "
                "@aira_mem marker"
            )
        return (
            "worker %d was killed by its own per-worker memory cap "
            "(memory.max=%s bytes); %s, and the one retry was too"
            % (pid, grant.get("memory_max", "unknown"), remedy)
        )

    def _service_ready_workers(self, ready, result_fd_owners, pidfd_owners):
        """Service one select() wakeup: drain every ready result pipe, THEN
        handle every worker whose pidfd says it has exited (AIRA-40).

        Both maps are {fd: (pid, state)} as run() built them for its select()
        call, taken before any of this ran.

        What is load-bearing is DRAIN BEFORE CONCLUDING DEATH, not the order of
        the two passes as such. A worker that flushes its final result line and
        dies immediately afterwards produces a real, already-established
        outcome that must be recorded, never overwritten by a crash verdict --
        so the exit branch drains that worker itself before acting, and would
        remain correct even if these two loops were swapped. Splitting them is
        what makes "results first" well defined without depending on select()'s
        ready-list order at all. CPython does in fact return that list in the
        order the fds were passed (selectmodule.c's set2list walks its fd2obj
        array, not the fd_set; measured on this host, 3.12.3, by passing ready
        fds in descending order and getting them back in descending order) --
        but that is an implementation detail POSIX does not promise, and
        iterating the two owner maps rather than `ready` means this code never
        has to care either way. An earlier revision of this docstring asserted
        the opposite ("ascending fd order") and used it as the justification for
        the split; the split is right, that reason was not.

        The exit branch's own drain is therefore not redundant with the first
        pass, and is the only thing covering the commonest version of this
        race: select()'s answer is a SNAPSHOT, so a worker's last bytes can
        land after it returned and before this runs, leaving that fd absent
        from `ready` entirely. _drain_available_lines is non-blocking, so
        draining an fd with nothing on it costs one EAGAIN read. If that drain
        finds EOF it takes the crash path itself, which is why what follows
        re-checks the worker is still registered.

        Every entry is re-checked by state-dict IDENTITY (`is`), never by pid
        or fd equality, because a pass can retire a worker and _replace_worker
        can fork a fresh one within this same call -- and both a pid and an fd
        NUMBER can be reused by that replacement (astronomically unlikely for a
        pid, ordinary for an fd). Identity cannot confuse the two; equality on
        a recycled number can, and would service, or worse crash-handle, a
        brand-new healthy worker. Same pid-reuse blind spot
        _dispatch_to_idle_workers' own docstring records designing out."""
        ready = set(ready)
        for fd, (pid, state) in result_fd_owners.items():
            if fd not in ready or self.workers.get(pid) is not state:
                continue
            self._drain_worker(pid, state)
        for fd, (pid, state) in pidfd_owners.items():
            if fd not in ready or self.workers.get(pid) is not state:
                continue
            self._drain_worker(pid, state)
            if self.workers.get(pid) is state:
                # The tracked pid is gone but its pipe did not say so -- the
                # AIRA-40 case exactly. Treat it as the crash it is, through
                # the ordinary requeue-once/unevaluated path, rather than
                # waiting on an EOF that a surviving grandchild may never let
                # the kernel deliver.
                self._handle_worker_exit(pid, state)

    def _pool_covers_the_queue(self):
        """True when every nodeid still waiting in the queue already has an
        idle worker to run it, so admitting/forking another one would buy
        nothing.

        AIRA-37 residue #2. run()'s two startup spawn loops guarded only on
        `if not self.queue`, but nothing decrements the queue until the LATER
        _dispatch_to_idle_workers() pass -- the pool is spawned first and
        dispatched to second. So one collected test with --aitest-workers=4
        admitted and forked four workers, three of which never received a
        nodeid and simply sat there until the end-of-run __stop__ broadcast.

        That is not only wasted fork+admission overhead. On the confined path
        each of those surplus workers holds a real daemon lease against this
        run's budget for its entire useless lifetime (S15 replaced AIRA-39's
        children-memory.max scan with a signed scope-id LEASE COUNTER, so the
        daemon bounds Σ(leases) <= the slice ceiling — and S2a §10 removed the
        client-side outer-cap guard entirely, since sibling worker scopes have no
        shared outer cap to aggregate against), so needless over-spawn makes
        hitting that ceiling -- and stalling in _wait_for_admission_or_disable
        waiting for capacity this run is itself holding -- more likely than the
        requested pool size warrants.

        Counting IDLE workers rather than all of them (or keeping a local
        counter decremented per spawn, the other shape AIRA-37 suggested) makes
        this correct at any call site rather than only in a context where
        nothing is in flight yet: a busy worker is not cover for a queued
        nodeid, and derived-from-live-state cannot drift out of step with the
        queue the way a separate counter can.

        The `_UNKNOWN` default is deliberate and directional (build-review): a
        state dict that has not reached its final shape must count as NOT idle.
        A plain `.get("in_flight")` would return None for a missing key and
        therefore count such a worker as cover for a queued nodeid -- claiming
        capacity that was never established, which is the one direction this
        function must not fail in. Inert today (both registration sites set
        in_flight before publishing the state), and it stays inert by
        construction rather than by convention."""
        # AIRA-235: fit-aware. "Every ready nodeid can be run by some idle worker that
        # FITS it" is a bipartite matching -- a distinct fitting idle worker per queued
        # nodeid. A too-small idle worker used to count as cover for a big queued test
        # (a pure count), blocking growth while that test starved. The `_UNKNOWN`
        # directional guard stays: a state not in its final shape is NOT idle.
        # AIRA-261: fit is 2-D (bytes AND cpu). A worker covers a queued nodeid iff its byte
        # reservation fits the test's need AND its cpu reservation fits the test's cpu_need.
        # This is a bipartite matching -- a distinct fitting idle worker per queued nodeid --
        # which no single sort captures across two dimensions, so use greedy largest-first
        # first-fit: when it matches EVERY queued nodeid the assignment IS a valid cover (so
        # True is always correct), and when it cannot, growth is not pointless (return False).
        # Greedy can only err toward False (allow growth, at worst one wasted spawn), never
        # toward wrongly claiming cover, so it can never block growth for a starving queued
        # test. Reduces to the old byte-only Hall's matching when every cpu_need is 1. The
        # `_UNKNOWN` directional guard stays: a state not in its final shape is NOT idle.
        idle = [
            (state.get("reservation"), state.get("cpu"))
            for state in self.workers.values()
            if state.get("in_flight", _UNKNOWN) is None
        ]
        if len(self.queue) > len(idle):
            return False
        # Place the hardest (largest-byte, then largest-cpu) needs first. A None
        # reservation/cpu (unconfined fallback worker) has no cap and fits ANY need.
        queued = sorted(
            ((self._need_for(n), self._cpu_need_for(n)) for n in self.queue),
            reverse=True,
        )
        used = [False] * len(idle)
        for need_bytes, need_cpu in queued:
            placed = False
            for i, (cap_bytes, cap_cpu) in enumerate(idle):
                if used[i]:
                    continue
                if (cap_bytes is None or cap_bytes >= need_bytes) and \
                        (cap_cpu is None or cap_cpu >= need_cpu):
                    used[i] = True
                    placed = True
                    break
            if not placed:
                return False
        return True

    def run(self, estimated_bytes, worker_count=1):
        """Slice 1's whole dispatch loop: spawn up to worker_count workers,
        pull-dispatch the queue to whichever are idle, collect results via
        select() over each worker's result pipe, until the queue is drained
        and every worker has retired. Recycle (Task 14), crash/retry (Task 15),
        the daemon-down fallback (Task 16), and the S15/S16 probe-sized pool
        growth extend this method in place."""
        # AIRA-344: the pool summary's run window and the supervisor's own CPU over it
        # (collection ran before this call and is not included).
        self._run_start_wall_us = _now_wall_us()
        cpu_start = time.process_time()
        # AIRA-372: before the first fork, so every worker's recorders find the directory.
        _ensure_measure_dir()
        self.bootstrap()
        import gc
        gc.freeze()
        self._run_estimated_bytes = estimated_bytes
        self._run_worker_count = worker_count
        if self.daemon_available:
            # Fill the pool as fast as admission allows, sizing each slot LARGEST-FIRST
            # from a probe snapshot (AIRA-235: _try_grow_one sizes to the largest ready
            # test that fits the measured headroom). _try_grow_one is LIVE-POOL SAFE: a
            # transient dial failure during a daemon restart is a skipped tick, never a
            # disable. It returns False on no-room, a skipped transient, or a terminal
            # it already drained the queue for -- any of which ends the fill; the
            # empty-pool wait below then covers the case where nothing at all got
            # admitted.
            for _ in range(worker_count):
                if self._pool_covers_the_queue():
                    break
                if not self._try_grow_one():
                    break
                # AIRA-235: dispatch BETWEEN spawns so the queue shrinks and the next
                # _try_grow_one sizes to the next-largest UNCOVERED test -- otherwise
                # every worker is over-reserved to the global-largest test (a
                # concurrency regression). _try_grow_one's own `if not self.queue`
                # guard then preserves the AIRA-37 no-surplus property.
                self._dispatch_to_idle_workers()
            # With ZERO workers admitted and queue work remaining there is no later
            # retirement to hook a retry off of (_replace_worker only fires when an
            # existing worker retires), and _try_grow_one's probe never disables -- so a
            # genuinely-down daemon has not been detected yet. Bootstrap it with a
            # BLOCKING claim sized to the SMALLEST ready test (empty pool, nothing to
            # starve): it grants once the daemon has room, rides out a restart via
            # retry-on-contended, per-nodeid-drains an exceeds-ceiling test then retries
            # the next, or disables on a true dial failure and falls through to the
            # fallback below (spec 3.7; a daemon that stays saturated forever means this
            # run genuinely waits forever, the honest outcome, never a silent degrade to
            # unconfined).
            if self.daemon_available and not self.workers and self.queue:
                self._bootstrap_from_empty_pool()
        if not self.daemon_available:
            # Cap TOTAL concurrent workers (already-admitted + fallback) at
            # the configured pool size -- min(worker_count,
            # max_workers_fallback), never NumCPU regardless of what
            # --aitest-workers actually asked for, and never on top of
            # whatever got admitted before the daemon was marked
            # unavailable mid-startup-loop.
            remaining_pool = max(0, min(worker_count, self.max_workers_fallback) - len(self.workers))
            for _ in range(remaining_pool):
                if self._pool_covers_the_queue():
                    break
                self._spawn_fallback_worker()
        self._dispatch_to_idle_workers()
        while self.workers:
            if self._queue_empty_wall_us is None and not self.queue:
                # AIRA-372 measurement: the drain runs from here to the run's end.
                self._queue_empty_wall_us = _now_wall_us()
            # AIRA-262: catch a fail-fast trip that fired late in the PREVIOUS
            # iteration -- during _dispatch_to_idle_workers' BrokenPipe give-up or
            # the end-of-queue stop broadcast -- and abort here, before this
            # iteration's blocking select(), rather than waiting a full cycle. The
            # post-service check below handles the common (result-line) trip
            # immediately; this one bounds the abort for every other trip site.
            if self.failfast_triggered is not None:
                self._abort_pool()
                break
            result_fd_owners = {
                state["result_fd"]: (pid, state) for pid, state in self.workers.items()
            }
            # AIRA-40: worker liveness, watched independently of the result
            # pipe and in the SAME select() set. A worker with no pidfd (an
            # unsupported host, see _open_pidfd) simply contributes nothing
            # here and keeps today's EOF-only behaviour.
            pidfd_owners = {
                state["pidfd"]: (pid, state)
                for pid, state in self.workers.items()
                if state.get("pidfd") is not None
            }
            # ACCEPTED, NAMED GAP (build-review, P3): select() refuses any fd
            # number >= FD_SETSIZE (1024) with a ValueError that would
            # propagate out of run() and lose the whole suite. That vector
            # predates AIRA-40, but this change does roughly double this
            # loop's fd consumption, so it is written down rather than left
            # implicit. Not fixed here: it needs the loop moved onto
            # selectors.DefaultSelector (epoll, no such limit), which this
            # module already uses for its two bounded single-fd reads, and
            # that is a hot-loop rewrite well outside a liveness fix. Reaching
            # it at all requires the pytest process to hold >1024 fds, since
            # the limit is on the NUMBER, not the count passed here.
            ready, _, _ = select.select(
                list(result_fd_owners) + list(pidfd_owners), [], [], 1.0
            )
            # AIRA-64: BEFORE the `if not ready: continue` below, so it runs on
            # every iteration rather than only on the idle branch. Its own rate
            # limit is what bounds the cost; attaching it to the timeout instead
            # made it unreachable for any suite whose tests finish in under a
            # second (Sol plan-review).
            if self._maybe_grow_pool():
                # Feed the fresh worker now rather than leaving it idle until
                # the next event: on the `not ready` path below there may not
                # BE a next event for a full tick.
                self._dispatch_to_idle_workers()
            if not ready:
                continue
            self._service_ready_workers(ready, result_fd_owners, pidfd_owners)
            if self.failfast_triggered is not None:
                # AIRA-262: a marked leg did not pass during that drain. Abort the
                # pool (kill live workers, release their leases) and stop -- no
                # further dispatch, no growth. BEFORE _dispatch_to_idle_workers so
                # nothing new starts. The post-loop tail below then synthesizes the
                # un-run queue (and any killed in-flight test) as honest unevaluated.
                self._abort_pool()
                break
            self._dispatch_to_idle_workers()
            if not self.queue and all(state["in_flight"] is None for state in self.workers.values()):
                for pid, state in list(self.workers.items()):
                    try:
                        state["dispatch_write"].write(_STOP_LINE + "\n")
                        state["dispatch_write"].flush()
                    except BrokenPipeError:
                        pass  # already dead -- nothing to signal, retire below regardless
                    self._retire_worker(pid, state)
        self._run_end_wall_us = _now_wall_us()
        self._run_cpu_s = time.process_time() - cpu_start
        # AIRA-180. After the dispatch loop, so every worker has retired and
        # folded its usage in. Fail-open: see _report_pool_usage.
        self._report_pool_usage()
        # AIRA-230 v7-4: after _report_pool_usage (every worker has folded its
        # usage in). The supervisor-peak term reads the PARENT confine scope's
        # memory.peak, which `aira confine` owns for the life of the launch, so
        # there is no scope of aitest's own to tear down first. Opt-in + fail-open.
        self._emit_measurement_report()
        self._emit_worker_trace()
        # ONE structurally complete pass, after every other path has had its
        # say -- see _synthesize_unevaluated_reports for why this is a single
        # post-run pass over items_by_nodeid rather than per-call-site fixes.
        self._synthesize_unevaluated_reports()
        return self.results
