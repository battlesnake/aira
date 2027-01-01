# AIRA-438 measurement, shared helpers. Spec: docs/plans/2026-12-31-lane-cpu-overbook.md.
# Read-only: opens the confine history database mode=ro and prints aggregates only. Scope ids, repos, command keys
# and command previews are used as sha1 hashes and are never printed.
# Run order (each under `aira confine --memory-reserve 512M --`, from any directory):
#   python3 01_journal.py   streams the daemon journal once into $AIRA_438_DATA (samples.csv, lanegrants.csv,
#                           cpuresize.csv); only 06_slots.py needs these files
#   python3 03_dist.py .. 11_total.py   in any order; 10_checks.py reuses 09_replay.py's simulator
# Inputs: AIRA_CONFINE_DB (default ~/.local/state/aira/confine.db), AIRA_438_DATA (default ~/tmp/aira-438-measure/).
# T1 below freezes the window end, so a later run reproduces the committed *.out.txt while the rows are retained.
import sqlite3,os,hashlib,collections,bisect
G=1<<30
D=os.path.join(os.path.expanduser(os.environ.get('AIRA_438_DATA','~/tmp/aira-438-measure')),'')
c=sqlite3.connect('file:'+os.path.expanduser(os.environ.get('AIRA_CONFINE_DB','~/.local/state/aira/confine.db'))+'?mode=ro',uri=True)
# frozen end of window so all scripts agree
T1=1798672500000; T0=T1-7*86400000
class R: __slots__='enq st en wait wall cpu key ex trunc book ncpu exit oom term reason basis scope peak'.split()
def h(s): return hashlib.sha1(s.encode()).hexdigest()[:16]
def runs():
    out=[]
    for (sc,repo,k,pv,enq,st,en,wait,wall,cu,cs,b,n,x,oom,term,reason,basis,peak) in c.execute("""select scope_id,repo,command_key,argv_preview,enqueued_at_ms,started_at_ms,ended_at_ms,wait_ms,wall_ms,cpu_user_us,cpu_sys_us,booked_bytes,cpu_reserved,exit_code,oom_killed,terminated_by,wait_reason,reserve_basis,cgroup_peak_bytes from confine_runs where started_at_ms>0 and ended_at_ms<=? order by ended_at_ms""",(T1,)):
        r=R(); r.enq,r.st,r.en,r.wait,r.wall=enq,st,en,wait,wall
        r.cpu=None if cu is None or cs is None else (cu+cs)/1e6
        r.key=h(repo+'|'+k); r.ex=h(repo+'|'+k+'|'+pv); r.trunc=len(pv)>=240
        r.book,r.ncpu,r.exit,r.oom,r.term,r.reason,r.basis,r.scope,r.peak=b,n,x,oom,term,reason,basis,h(sc),peak; out.append(r)
    return out
def recorded(r):
    """whether the daemon's run history has a time for this run (shouldRecordConfinePeak, internal/runner/confine_linux.go)"""
    return not r.oom and r.term=='normal' and (r.exit==0 or (r.peak or 0)>G)
def p80(v):
    v=sorted(v); return v[max(0,min(len(v)-1,(80*len(v)+99)//100-1))]
def pct(v,ps=(10,50,80,90,95,99,100)):
    v=sorted(v); 
    return 'n=0' if not v else f'n={len(v)} '+' '.join(f'p{p}={v[min(len(v)-1,int(p/100*len(v)))]:.4g}' for p in ps)
class Hist:
    """what the daemon could know at a time: runs ended before t, newest 20"""
    def __init__(s,rs,attr):
        s.d=collections.defaultdict(lambda:([],[]))
        for r in rs: a=s.d[getattr(r,attr)]; a[0].append(r.en); a[1].append(r)
    def before(s,k,t,n=20):
        a=s.d.get(k)
        if not a: return []
        i=bisect.bisect_left(a[0],t); return a[1][max(0,i-n):i]
