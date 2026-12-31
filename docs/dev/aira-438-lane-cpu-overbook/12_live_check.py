# Section 10's first-week check, after the change is live:  python3 12_live_check.py [days, default 7]
# Reads the daemon journal (or the file $AIRA_438_JOURNAL) and the run history; prints aggregates only.
# confine_memory_samples.cpu_booked is T, every granted slot; ordinary slots are full when T - P >= C, so P, the
# overbooked slots, is rebuilt here from the grant lines and each run's end. A daemon restart drops the mark, so it ends P.
# A --delegate-ram suite parent only waits for its workers, which need ordinary slots. The run history does not mark
# one; the peak history's signature does, matched on (start, wall time), or by the same command's other runs where that
# row is pruned (20 kept per signature). Pool time of a run neither settles is printed as not established.
import lib, os, re, subprocess, sys, time, bisect, collections
from lib import G, c, pct, p80, Hist, h
T1 = int(time.time()*1000); T0 = T1-int(float(sys.argv[1] if len(sys.argv) > 1 else 7)*86400000); lib.T1 = T1
GRANT = re.compile(r'small-lane grant seq=.* overbook=([01]) pool=(\d+)/(\d+) cpu=(\d+)/(\d+) scope=(\S+)')
path = os.environ.get('AIRA_438_JOURNAL')
src = open(path, errors='replace') if path else subprocess.Popen(
    ['journalctl', '--user', '-u', 'aira-daemon', '--no-pager', '-o', 'short-unix', '--since', '@%d' % (T0//1000)],
    stdout=subprocess.PIPE, text=True, errors='replace').stdout
grants, restarts, limits = [], [], collections.Counter()
for line in src:
    at = line.split(' ', 1)[0]
    if 'aira daemon: small-job lane ' in line: restarts.append(float(at)*1000)
    m = GRANT.search(line)
    if m:
        limits[(int(m[3]), int(m[5]))] += 1
        if m[1] == '1': grants.append((float(at)*1000, h(m[6])))
if not grants: sys.exit('no overbooked grant in the window: nothing to judge (unevaluated)')
print('lane grants by (N, C):', dict(limits), 'overbooked:', len(grants), 'daemon starts:', len(restarts))
N = limits.most_common(1)[0][0][0]
rs = lib.runs(); by = {r.scope: r for r in rs}; I = []
for at, scope in grants:
    r = by.get(scope)
    if r is None: continue
    k = bisect.bisect_right(restarts, at)
    I.append((at, min([r.en]+restarts[k:k+1]), max(1, r.ncpu), r))
print('without a finished run (still running, or lost):', len(grants)-len(I))
E = sorted([(a, n) for a, _, n, _ in I]+[(b, -n) for _, b, n, _ in I]); ET = [e[0] for e in E]; EP = []
for _, n in E: EP.append((EP[-1] if EP else 0)+n)
def P(t):
    i = bisect.bisect_right(ET, t)-1; return EP[i] if i >= 0 else 0
ob = c.execute("select decided_at_ms,reason,is_worker,waited_ms from confine_admit_observations where decision='queued' and decided_at_ms between ? and ? order by 1", (T0, T1)).fetchall(); ot = [o[0] for o in ob]
def shut(t):
    i = bisect.bisect_right(ot, t)-1
    return i >= 0 and t-ot[i] <= 90000 and not ob[i][2] and 'ram' in ob[i][1] and ob[i][3]+t-ot[i] > 600000
C = collections.Counter()
for t, T, total, queued in c.execute("select at_ms,cpu_booked,cpu_total,queued from confine_memory_samples where at_ms between ? and ? and queued>0", (max(T0, int(grants[0][0])), T1)):
    p = P(t); C['queued'] += 1; C['ordinary slots full'] += T-p >= total; C['pool full'] += p >= N; C['lane shut by an aged RAM-blocked head'] += shut(t)
q = max(1, C['queued']); print('share of queued minutes:', {k: round(v/q, 3) for k, v in C.items() if k != 'queued'}, 'of', C['queued'])
held = sum((b-a)*n for a, b, n, _ in I); old = sum(max(0, b-a-60000)*n for a, b, n, _ in I)
print('pool time held by leases older than 60 s:', round(old/max(1, held), 3), ' mean pool', round(held/max(1, T1-grants[0][0]), 2), 'of', N)
SP, EX = {}, collections.defaultdict(set)
for s, w, suite in c.execute("select started_at_ms,wall_ms,substr(signature,1,13)='aitest-parent' from confine_peak_history where kind='confine' and started_at_ms>0"):
    SP.setdefault((s, w), set()).add(suite)
for r in rs: EX[r.ex] |= SP.get((r.st, r.wall), set())
parent = collections.Counter()
for a, b, n, r in I:
    known = SP.get((r.st, r.wall)) or EX[r.ex]
    parent[('ordinary jobs', 'suite parents')[min(known)] if len(known) == 1 else 'not established'] += (b-a)*n
print('pool time held by:', {k: round(v/max(1, held), 3) for k, v in sorted(parent.items())})
since = grants[0][0]; live = [r for r in rs if r.enq >= since]
cpu = lambda L: sum(r.cpu for r in L if r.cpu is not None)
print('CPU-seconds of overbooked runs / all runs:', round(cpu([i[3] for i in I])/max(1, cpu([r for r in rs if r.en >= since])), 4))
HE, HK = Hist(rs, 'ex'), Hist(rs, 'key')
def short(r):
    b = [x for x in (HE.before(r.ex, r.enq) or HK.before(r.key, r.enq)) if not x.oom]; return bool(b) and p80([x.wall for x in b]) <= 60000
print('eligible jobs that waited 1 s or more, wait s:', pct([r.wait/1e3 for r in live if r.book <= G and r.wait >= 1000 and short(r)]))
D = collections.defaultdict(list)
for r in live:
    if r.book > G: D[time.strftime('%m-%d', time.localtime(r.enq/1e3))].append(r.wait/1e3)
for d in sorted(D): print('jobs over 1G, wait s', d, pct(D[d], (50, 80, 90)))
