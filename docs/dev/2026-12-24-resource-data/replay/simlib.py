"""Discrete-event replay of confine_runs arrivals (enqueued_at_ms) and service times (wall_ms).

SIMPLIFICATIONS (stated in the report):
 - top-level jobs that ran only; nested aitest workers (not recorded in confine_runs) and jobs cancelled in the queue are absent;
 - a job's service time is its recorded wall time whatever the concurrency (no CPU slowdown model);
 - memory use of a running job is its recorded lifetime anon peak held flat for the whole run (upper bound on real use);
 - predictions use only runs whose RECORDED end precedes the job's RECORDED enqueue time;
 - order: FIFO by arrival; when the head does not fit, later jobs whose charge is <= small_max GiB may pass if they fit.
"""
import heapq, collections, bisect
GiB = float(1 << 30)

class Job(object):
    __slots__ = ("arr", "svc", "peak", "peak_adj", "cap", "booked", "cpu", "cores", "oom", "pinned", "k1", "k2",
                 "p_max", "p_p95", "tier", "nhist", "rec_wait", "rec_start", "short", "c0", "c1", "cur", "owner", "rec_end", "trig", "think")

def build_jobs(rows):
    """rows: dicts from common.load(); returns Job list sorted by arrival, with history-based predictions attached."""
    rows = [r for r in rows if r["started_at_ms"] > 0 and not r["parent_scope_id"]]
    rows.sort(key=lambda r: (r["enqueued_at_ms"], r["scope_id"]))
    jobs = []
    fin = []  # heap of (ended_ms, seq, k1, k2, sample)
    h1 = collections.defaultdict(lambda: collections.deque(maxlen=20))
    h2 = collections.defaultdict(lambda: collections.deque(maxlen=20))
    seq = 0
    for r in rows:
        t = r["enqueued_at_ms"]
        while fin and fin[0][0] <= t:
            _, _, a, b, s = heapq.heappop(fin)
            h1[a].append(s); h2[b].append(s)
        j = Job()
        j.arr = t; j.svc = r["wall_ms"]; j.peak = r["anon_peak_bytes"] / GiB; j.cap = r["cap_bytes"] / GiB
        j.booked = r["booked_bytes"] / GiB; j.cpu = r["cpu_reserved"]; j.oom = bool(r["oom_killed"])
        j.peak_adj = 1.5 * j.cap if j.oom else j.peak
        cu = (r["cpu_user_us"] or 0) + (r["cpu_sys_us"] or 0)
        j.cores = cu / 1000.0 / r["wall_ms"] if r["wall_ms"] > 0 else 0.0
        j.pinned = r["reserve_basis"].startswith("pinned")
        j.k1 = r["repo"] + "|" + r.get("argv_hash", ""); j.k2 = r["repo"] + "|" + r["command_key"]
        j.rec_wait = r["wait_ms"]; j.rec_start = r["started_at_ms"]; j.short = r["wall_ms"] < 60000
        j.owner = r["owner"]; j.rec_end = r["ended_at_ms"]; j.trig = None; j.think = 0; j.cur = 0.0
        a = h1.get(j.k1); b = h2.get(j.k2)
        if a is not None and len(a) >= 3: src = a; j.tier = "own"
        elif b is not None and len(b) >= 3: src = b; j.tier = "family"
        else: src = None; j.tier = "unseen"
        if src is not None:
            s = sorted(src); j.nhist = len(s)
            j.p_max = s[-1]
            j.p_p95 = s[min(len(s) - 1, int(round(0.95 * (len(s) - 1))))]
        else:
            j.nhist = (len(a) if a is not None else 0); j.p_max = j.p_p95 = None
        jobs.append(j)
        seq += 1
        heapq.heappush(fin, (r["ended_at_ms"], seq, j.k1, j.k2, j.peak_adj))
    return jobs

def link_triggers(jobs, max_think_ms=1800000):
    """closed-loop model: a job's trigger is the same-owner job with the latest RECORDED end before this job's recorded
    enqueue (within max_think). In a closed-loop replay the job arrives at max(recorded arrival, trigger's simulated end + think)."""
    import bisect as _b
    by = collections.defaultdict(list)
    for x in jobs: by[x.owner].append(x)
    n = 0
    for owner, L in by.items():
        ends = sorted(((x.rec_end, i) for i, x in enumerate(L)))
        et = [e[0] for e in ends]
        for x in L:
            k = _b.bisect_right(et, x.arr) - 1
            x.trig = None
            while k >= 0:
                cand = L[ends[k][1]]
                if cand is not x and cand.arr < x.arr:
                    if x.arr - cand.rec_end <= max_think_ms:
                        x.trig = cand; x.think = x.arr - cand.rec_end; n += 1
                    break
                k -= 1
    return n

def predict(j, stat, m, default, floor, respect_cap=True):
    base = j.p_max if stat == "max" else j.p_p95
    v = default if base is None else m * base
    if v < floor: v = floor
    if respect_cap and j.pinned and v > j.cap: v = j.cap   # a pinned job cannot use more than its pin: the kernel enforces it
    return v

class Hist(object):
    """time-weighted histogram at 0.125 GiB resolution"""
    def __init__(self): self.h = collections.defaultdict(float); self.mx = 0.0
    def add(self, v, dt):
        if dt <= 0: return
        self.h[int(v * 8)] += dt
        if v > self.mx: self.mx = v
    def q(self, qs):
        tot = sum(self.h.values()); out = []
        if tot <= 0: return [0.0] * len(qs)
        ks = sorted(self.h); acc = 0.0; i = 0; res = {}
        qq = sorted(qs)
        for k in ks:
            acc += self.h[k]
            while i < len(qq) and acc >= qq[i] * tot:
                res[qq[i]] = (k + 1) / 8.0; i += 1
        for x in qq[i:]: res[x] = (ks[-1] + 1) / 8.0
        return [res[x] for x in qs]
    def above(self, th):
        return sum(w for k, w in self.h.items() if k / 8.0 > th)

def simulate(jobs, mode, L, band=2.0, tau=None, cpu_slots=None, small_max=1.0, order="smallpass", lim_steps=None,
             generous_caps=False, t0=None, t1=None, pre=None, live_factor=0.66, alpha=0.75, scan=512, decay=False,
             closed_loop=False, diverge=4000, head_age_ms=600000, pin_charge=True, mach_steps=None, mach_F=None):
    """mode 'ledger': admit iff sum(charge of running) + c0(job) <= lim - band. A running job is charged c0 until age tau
       (if tau is set) and c1 afterwards.
       mode 'today': admit iff booked <= lim - (2 + 0.0625*n) - max(live_factor*sum(peaks) + ramp bookings(20 s), alpha*sum(booked)),
       and cpu slots if given.
       lim_steps: optional (times_ms, values) step function for a time-varying limit; L is then only the upper clamp.
       pre: jobs already running at the start (placed at their recorded start, not queued)."""
    ev = []  # (time, kind, seq, job) kind: 0=end 1=switch 2=limit change
    S = 0.0; PK = 0.0; N = 0; CPU = 0; CORES = 0.0; RB = 0.0
    hpk = Hist(); hcores = Hist(); hq = 0; hund = Hist(); und_max = -1e9
    seq = 0
    queue = collections.deque()
    waits = []; shortw = []
    over_admits = 0; over_time = 0.0
    lim_t = lim_v = None; li = 0
    if lim_steps:
        lim_t, lim_v = lim_steps
    def lim_at(t):
        if lim_t is None: return L
        i = bisect.bisect_right(lim_t, t) - 1
        v = lim_v[i] if i >= 0 else lim_v[0]
        return v if v < L else L
    deps = {}; running = set(); ramp = set(); diverged = None
    RAMP = 0.0; mach_now = [1e9]; mrisk = {'a66_8': 0.0, 'a66_4': 0.0, 'a66_0': 0.0, 'a100_8': 0.0, 'a100_4': 0.0, 'a100_0': 0.0, 'min66': 1e9, 'min100': 1e9}
    mach_t = mach_v = None
    if mach_steps: mach_t, mach_v = mach_steps
    def mach_at(t):
        if mach_t is None: return 1e9
        i = bisect.bisect_right(mach_t, t) - 1
        return mach_v[i] if i >= 0 else mach_v[0]
    inset = set()
    if closed_loop:
        inset = set(id(x) for x in jobs)
        if pre: inset.update(id(x) for x in pre)
        for x in jobs:
            if x.trig is not None and id(x.trig) in inset: deps.setdefault(id(x.trig), []).append(x)
    def start(j, t, started_at=None):
        nonlocal S, PK, N, CPU, CORES, RB, seq, RAMP
        s = t if started_at is None else started_at
        if closed_loop and id(j) in deps:
            for x in deps[id(j)]:
                ta2 = max(x.arr, s + j.svc + x.think)
                seq += 1; heapq.heappush(ev, (ta2, 4, seq, x))
        pk = j.peak_adj if generous_caps else j.peak
        running.add(id(j))
        if mode == "today":
            j.cur = bk(j)
            if s + 20000 > t:
                RB += bk(j); ramp.add(id(j)); seq += 1; heapq.heappush(ev, (s + 20000, 1, seq, j))
            if decay:
                if s + 180000 > t:
                    seq += 1; heapq.heappush(ev, (s + 180000, 3, seq, j))
                else:
                    j.cur = decayed(j)
        else:
            if tau is not None and s + tau > t:
                j.cur = j.c0; seq += 1; heapq.heappush(ev, (s + tau, 1, seq, j))
                RAMP += j.c0; ramp.add(id(j))
            elif tau is not None:
                j.cur = j.c1
            else:
                j.cur = j.c0
        S += j.cur
        PK += pk; N += 1; CPU += j.cpu; CORES += j.cores
        seq += 1; heapq.heappush(ev, (s + j.svc, 0, seq, j))
    def bk(j):
        return j.cap if (not pin_charge and j.pinned) else j.booked
    def decayed(j):
        # auto_resize.go: after 3 min the ledger charge drops to roundUp64M(1.35 * max observed anon), min 256 MiB, only if
        # that is >= 256 MiB smaller and <= 85% of the old charge (the final recorded peak stands in for max observed anon)
        import math
        new = max(0.25, math.ceil(1.35 * j.peak * 16) / 16.0)
        b0 = bk(j)
        if new < b0 and b0 - new >= 0.25 and new <= 0.85 * b0: return new
        return b0
    def fits(j, lim):
        if mode == "today":
            used = max(live_factor * PK + RB, alpha * S)
            if bk(j) > lim - (2.0 + 0.0625 * N) - used: return False
            if cpu_slots is not None and CPU + j.cpu > cpu_slots and N > 0: return False
            return True
        if S + j.c0 > lim - band and N > 0: return False
        if mach_F is not None and N > 0 and mach_now[0] - live_factor * PK - RAMP - j.c0 < mach_F: return False
        if cpu_slots is not None and CPU + j.cpu > cpu_slots and N > 0: return False
        return True
    def charge_of(j): return bk(j) if mode == "today" else j.c0
    def drain(t):
        nonlocal over_admits, hq
        lim = lim_at(t); mach_now[0] = mach_at(t)
        while queue:
            j = queue[0]
            if fits(j, lim):
                queue.popleft(); start(j, t); w = t - arrived[id(j)] if closed_loop else t - j.arr; waits.append(w)
                if j.short: shortw.append(w)
                if PK > lim: over_admits += 1
                continue
            if order == "strict": break
            if order == "backfill-aged" and (t - (arrived[id(j)] if closed_loop else j.arr)) > head_age_ms: break
            # head blocked: let small (or any, for backfill) later jobs pass
            k = 1; n = len(queue); admitted_any = False
            lim_scan = min(n, scan)
            idxs = []
            while k < lim_scan:
                x = queue[k]
                if (order in ("backfill", "backfill-aged") or charge_of(x) <= small_max) and fits(x, lim):
                    idxs.append(k); start(x, t); w = t - arrived[id(x)] if closed_loop else t - x.arr; waits.append(w)
                    if x.short: shortw.append(w)
                    if PK > lim: over_admits += 1
                k += 1
            if idxs:
                for k in reversed(idxs): del queue[k]
            break
        if len(queue) > hq: hq = len(queue)
    tnow = t0 if t0 is not None else (jobs[0].arr if jobs else 0)
    if pre:
        for j in pre: start(j, tnow, started_at=j.rec_start)
    if lim_t is not None:
        for x in lim_t:
            if x > tnow and (t1 is None or x < t1):
                seq += 1; heapq.heappush(ev, (x, 2, seq, None))
    arrived = {}
    if closed_loop:
        exo = [x for x in jobs if x.trig is None or id(x.trig) not in inset]
        delay_total = 0.0
    else:
        exo = jobs
    jobs_exo = exo
    if mach_t is not None and lim_t is None:
        for x in mach_t:
            if x > tnow and (t1 is None or x < t1):
                seq += 1; heapq.heappush(ev, (x, 2, seq, None))
    ai = 0; nj = len(jobs_exo)
    tlast = tnow
    def advance(t):
        nonlocal tlast, over_time
        dt = t - tlast
        if dt > 0:
            hpk.add(PK, dt); hcores.add(CORES, dt)
            u = PK - S
            hund.add(u if u > 0 else 0.0, dt)
            if mach_t is not None:
                mv = mach_at(tlast)
                a66 = mv - 0.66 * PK; a100 = mv - PK
                if a66 < 8: mrisk['a66_8'] += dt
                if a66 < 4: mrisk['a66_4'] += dt
                if a66 < 0: mrisk['a66_0'] += dt
                if a100 < 8: mrisk['a100_8'] += dt
                if a100 < 4: mrisk['a100_4'] += dt
                if a100 < 0: mrisk['a100_0'] += dt
                if a66 < mrisk['min66']: mrisk['min66'] = a66
                if a100 < mrisk['min100']: mrisk['min100'] = a100
            if PK > lim_at(tlast): over_time += dt
            tlast = t
    while ai < nj or ev:
        ta = jobs_exo[ai].arr if ai < nj else None
        te = ev[0][0] if ev else None
        if te is not None and (ta is None or te <= ta):
            t, kind, _, j = heapq.heappop(ev)
            advance(t)
            if kind == 0:
                pk = j.peak_adj if generous_caps else j.peak
                S -= j.cur
                if id(j) in ramp:
                    if mode == "today": RB -= bk(j)
                    else: RAMP -= j.c0
                    ramp.discard(id(j))
                running.discard(id(j))
                PK -= pk; N -= 1; CPU -= j.cpu; CORES -= j.cores
            elif kind == 1:
                if id(j) in running:
                    if mode == "today":
                        if id(j) in ramp:
                            RB -= bk(j); ramp.discard(id(j))
                    else:
                        S += j.c1 - j.cur; j.cur = j.c1
                        if id(j) in ramp:
                            RAMP -= j.c0; ramp.discard(id(j))
            elif kind == 4:
                arrived[id(j)] = t; queue.append(j)
            elif kind == 3:
                if id(j) in running:
                    new = decayed(j)
                    S += new - j.cur; j.cur = new
            if diverge and len(queue) > diverge:
                diverged = t; break
            drain(t)
        else:
            advance(ta)
            arrived[id(jobs_exo[ai])] = ta
            queue.append(jobs_exo[ai]); ai += 1
            drain(ta)
            if diverge and len(queue) > diverge:
                diverged = ta; break
    waits.sort(); shortw.sort()
    def pc(v, q): return v[min(len(v) - 1, int(round(q * (len(v) - 1))))] / 1000.0 if v else 0.0
    span = float(tlast - tnow) or 1.0
    q = hpk.q([.5, .99, .999]); qc = hcores.q([.5, .99]); qu = hund.q([.99, .999])
    return dict(wait_h=sum(waits) / 3.6e6, n=len(waits), p50=pc(waits, .5), p90=pc(waits, .9), p99=pc(waits, .99), wmax=pc(waits, 1.0),
                short_mean=(sum(shortw) / len(shortw) / 1000.0 if shortw else 0.0), short_p90=pc(shortw, .9), short_p99=pc(shortw, .99),
                waited_1m=sum(1 for w in waits if w >= 60000),
                pk_p50=q[0], pk_p99=q[1], pk_p999=q[2], pk_max=hpk.mx, over_h=over_time / 3.6e6, over_admits=over_admits,
                under_p99=qu[0], under_p999=qu[1], under_max=hund.mx, diverged=diverged, t_begin=tnow, mrisk=mrisk, under_p99x=qu[0], cores_p50=qc[0], cores_p99=qc[1], cores_over16_pct=100.0 * hcores.above(16.0) / span, qmax=hq, unfinished=len(queue))

HDR = "%-34s %4s | %8s %7s %7s %7s %7s | %8s %8s %8s | %7s %7s %7s %8s %7s | %6s %6s | %6s %6s %5s" % (
    "policy", "L", "wait_h", "p50_s", "p90_s", "p99_s", "max_s", "sh_mean", "sh_p90", "sh_p99", "pk_p99", "pk_p999", "pk_max", "h>L", "adm>L", "un_999", "un_max", "c_p99", "c>16%", "qmax")
def fmt(name, L, r):
    if r.get("diverged"):
        return "%-34s %4s | DIVERGES: queue passed 4000 waiting jobs after %.1f days of replay (demand exceeds what this rule admits); risk so far pk_p99 %.1f pk_max %.1f" % (
            name, L, (r["diverged"] - r["t_begin"]) / 86400e3, r["pk_p99"], r["pk_max"])
    return "%-34s %4s | %8.1f %7.1f %7.0f %7.0f %7.0f | %8.1f %8.0f %8.0f | %7.1f %7.1f %7.1f %8.2f %7d | %6.1f %6.1f | %6.1f %6.2f %5d" % (
        name, L, r["wait_h"], r["p50"], r["p90"], r["p99"], r["wmax"], r["short_mean"], r["short_p90"], r["short_p99"],
        r["pk_p99"], r["pk_p999"], r["pk_max"], r["over_h"], r["over_admits"], r["under_p999"], r["under_max"], r["cores_p99"], r["cores_over16_pct"], r["qmax"])
