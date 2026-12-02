"""Low-level FD I/O, cgroup reads, process reaping, and env parsing for aitest."""

import os, selectors, signal, sys, time
from aitest.worker import _DISPATCH_WAIT_TOKEN

_STOP_LINE = "__stop__"
_DENIAL_RETRY_SECONDS = _GROWTH_PROBE_INTERVAL_SECONDS = 1.0
_ADMIT_READ_GRACE_SECONDS = _REAP_TIMEOUT_SECONDS = 5.0
_ADMIT_BLOCKING_WARN_SECONDS, _BOOTSTRAP_CONNECT_RETRY_SECONDS = 30.0, 4.0
_PLACEMENT_ACK_TIMEOUT_SECONDS, _POOL_REPORT_TIMEOUT_SECONDS = 60.0, 10.0
_POOL_KEY_SEPARATOR = "\x1f"
_DEFAULT_ANNOTATION_BYTES, _DEFAULT_WORKER_OVERHEAD_BYTES = 256 << 20, 512 << 20
_DEFAULT_CPU_CORES = _DEFAULT_TIME_COST = 1
_UNKNOWN = object()


def _close_fd(fd):
    if fd is not None:
        try: os.close(fd)
        except OSError: pass

def _close_stream(s):
    if s is not None:
        try: s.close()
        except Exception: pass

def _close_proc_streams(proc):
    if proc is not None:
        for attr in ("stdin", "stdout", "stderr"): _close_stream(getattr(proc, attr, None))

def _cap_bytes(v):
    if isinstance(v, int): return v
    try: return int(str(v).strip())
    except (TypeError, ValueError): return None

def _read_cgroup_int(path):
    try:
        with open(path, encoding="ascii", errors="replace") as f:
            v = int(f.read().strip())
        return v if v >= 0 else None
    except (OSError, ValueError):
        return None

def _scope_oom_group_killed(scope):
    if not scope: return None
    try:
        with open(os.path.join(scope, "memory.events"), encoding="ascii", errors="replace") as f:
            for line in f:
                p = line.split()
                if len(p) == 2 and p[0] == "oom_group_kill":
                    return int(p[1]) > 0
    except (OSError, ValueError):
        return None
    return None

def _read_scope_stats(scope):
    return (_read_cgroup_int(os.path.join(scope, "memory.peak")), _scope_oom_group_killed(scope)) if scope else (None, None)

def _now_wall_us(): return int(time.time() * 1_000_000)
def _count_of(n, noun): return "%d %s%s" % (n, noun, "" if n == 1 else "s")

def _split_dispatch_wait(line):
    head, sep, tail = line.rpartition(" ")
    marker = _DISPATCH_WAIT_TOKEN.lstrip(" ")
    if not sep or not tail.startswith(marker): return line, None
    val = tail[len(marker):]
    return head, (int(val) if val.isascii() and val.isdigit() else None)

def _env_bytes(name, default):
    raw = os.environ.get(name, "")
    if not raw.strip(): return default
    from aitest import _parse_estimated_bytes
    val, ok = _parse_estimated_bytes(raw)
    if not ok:
        sys.stderr.write("aira aitest: %s=%r is not a valid size; using the %d-byte default (K/M/G/T are powers of 1024)\n" % (name, raw, default))
        return default
    return val

def _env_seconds(name, default):
    raw = os.environ.get(name, "")
    if not raw: return default
    try:
        val = float(raw)
    except ValueError:
        sys.stderr.write("aira aitest: %s has invalid value %r; using default %r\n" % (name, raw, default))
        return default
    if val <= 0:
        sys.stderr.write("aira aitest: %s must be positive (got %r); using default %r\n" % (name, raw, default))
        return default
    return val


def read_line_fd(fd, state=None, timeout=None, warn_every=None):
    """Unified raw-FD line reader using selectors.DefaultSelector. Returns (line, timed_out)."""
    buf = state.get("read_buffer", b"") if state is not None else b""
    start = time.monotonic()
    deadline = None if timeout is None else start + timeout
    next_warn = None if (warn_every is None or deadline is not None) else start + warn_every
    sel = None
    try:
        while b"\n" not in buf:
            if deadline is not None or next_warn is not None:
                if sel is None:
                    sel = selectors.DefaultSelector()
                    sel.register(fd, selectors.EVENT_READ)
                now = time.monotonic()
                if deadline is not None:
                    rem = deadline - now
                    if rem <= 0 or not sel.select(rem):
                        if state is not None: state["read_buffer"], state["read_timeout"] = buf, True
                        return "", True
                elif not sel.select(max(0.0, next_warn - now)):
                    sys.stderr.write("aira aitest: still waiting for worker admission (daemon reachable, waited %.0fs) -- containment preserved, not falling back to unconfined\n" % (time.monotonic() - start))
                    next_warn += warn_every
                    continue
            try: chunk = os.read(fd, 65536)
            except BlockingIOError: continue
            if not chunk:
                if state is not None: state["result_eof"] = True
                break
            buf += chunk
    finally:
        if sel is not None: sel.close()
    line, sep, rest = buf.partition(b"\n")
    if state is not None: state["read_buffer"] = rest if sep else buf
    return (line.decode("utf-8", "replace") if sep else ""), False


def drain_available_lines(fd, state):
    buf = state.get("read_buffer", b"")
    while True:
        try: chunk = os.read(fd, 65536)
        except BlockingIOError: break
        if not chunk:
            state["result_eof"] = True
            break
        buf += chunk
    lines = []
    while b"\n" in buf:
        line, _, buf = buf.partition(b"\n")
        lines.append(line.decode("utf-8", "replace"))
    state["read_buffer"] = buf
    return lines


def _terminate_process(process):
    if process is None: return
    t = _env_seconds("AIRA_AITEST_REAP_TIMEOUT", _REAP_TIMEOUT_SECONDS)
    try:
        process.wait(timeout=t)
        return
    except Exception: pass
    try: process.kill()
    except Exception: pass
    try: process.wait(timeout=t)
    except Exception: pass


def _reap_child(pid):
    """Bounded os.wait4 reap using pidfd+DefaultSelector when available; returns rusage or None."""
    timeout = _env_seconds("AIRA_AITEST_REAP_TIMEOUT", _REAP_TIMEOUT_SECONDS)
    deadline, killed, pidfd, sel = time.monotonic() + timeout, False, None, None
    opener = getattr(os, "pidfd_open", None)
    try:
        if opener is not None:
            try:
                pidfd = opener(pid)
                sel = selectors.DefaultSelector()
                sel.register(pidfd, selectors.EVENT_READ)
            except OSError:
                _close_fd(pidfd)
                pidfd = None
        while True:
            try: done, _, rusage = os.wait4(pid, os.WNOHANG)
            except ChildProcessError: return None
            if done: return rusage
            rem = deadline - time.monotonic()
            if rem <= 0:
                if killed: return None
                try: os.kill(pid, signal.SIGKILL)
                except OSError: return None
                killed, deadline = True, time.monotonic() + timeout
                continue
            sel.select(rem) if sel is not None else time.sleep(min(0.01, rem))
    finally:
        if sel is not None: sel.close()
        _close_fd(pidfd)
