# First-order replay: every recorded normal grant keeps its recorded time; overbooked jobs use a SEPARATE pool
# (not charged to the 32 slots). A waiting small job leaves the queue at its overbook grant or its recorded start.
from lib import *
import heapq,sys,time
rs=runs(); rc=[r for r in rs if r.cpu is not None]; HE,HK,HR=Hist(rc,'ex'),Hist(rc,'key'),Hist([r for r in rc if recorded(r)],'ex')
A=[r for r in rc if r.en>T0-86400000 and r.book<=G and r.ncpu==1]           # small one-slot jobs
info={}
for r in A:
    own=HE.before(r.ex,r.enq); b=[x for x in own if not x.oom]                 # the rule reads a command's own runs only
    fam=[x.wall/1e3 for x in (own or HK.before(r.key,r.enq)) if not x.oom]     # the lane's class: own, else command key
    w=[x.wall/1e3 for x in b]; cp=[x.cpu for x in b]
    rec=[x.wall/1e3 for x in HR.before(r.ex,r.enq)]                            # its own runs that the daemon records
    info[id(r)]=dict(rec80=bool(rec) and p80(rec)<=60,prov=not b,p80=bool(b) and p80(w)<=60,fam=not fam,fam80=bool(fam) and p80(fam)<=60, a30=len(b)>=3 and max(w)<=30, a60=len(b)>=3 and max(w)<=60, c10=len(b)>=3 and max(cp)<=10, c30=len(b)>=3 and max(cp)<=30,
      cores=p80([x.cpu/max(.001,x.wall/1e3) for x in b]) if b else None)
P='own runs P80 wall<=60s (the rule)'
EL={P:lambda r:info[id(r)]['p80'],'the rule over recorded runs only (the daemon)':lambda r:info[id(r)]['rec80'],'own runs, else command key (review round 3)':lambda r:info[id(r)]['fam80'],'the rule or no runs of its own':lambda r:info[id(r)]['p80'] or info[id(r)]['prov'],
 '>=3 runs all wall<=30s':lambda r:info[id(r)]['a30'],'>=3 runs all wall<=60s':lambda r:info[id(r)]['a60'],'>=3 runs all cpu<=10s':lambda r:info[id(r)]['c10'],'>=3 runs all cpu<=30s':lambda r:info[id(r)]['c30'],
 'any small job':lambda r:True,'ORACLE wall<=60s':lambda r:r.wall<=60000}
def sim(elig,N=None,X=None,age=None):
    """returns {id: new_wait_ms} and list of overbooked (start,run)"""
    ev=[(r.enq,1,i) for i,r in enumerate(A) if r.wait>=1000 and 'ram' not in r.reason and 'exclusive' not in r.reason and elig(r)]
    heapq.heapify(ev); q=[]; run=set(); done={}; ob=[]; load=0
    cost=lambda r:(info[id(r)]['cores'] if info[id(r)]['cores'] is not None else 1.0)
    while ev:
        t=ev[0][0]
        while ev and ev[0][0]==t:
            _,k,i=heapq.heappop(ev)
            if k==1: q.append(i)
            elif i in run: run.discard(i); load-=cost(A[i])
        q=[i for i in q if A[i].st>t]
        keep=[]
        for i in q:
            r=A[i]; ok=(N is None or len(run)<N) and (X is None or load+cost(r)<=X)
            if ok:
                run.add(i); load+=cost(r); done[id(r)]=t-r.enq; ob.append((t,r))
                heapq.heappush(ev,(int(t+min(r.wall,age*1000 if age else 1<<60))+1,0,i))
            else: keep.append(i)
        q=keep
    return done,ob
def report(name,done,ob,lo,hi,base):
    s=[r for r in A if lo<=r.enq<hi]; nw=[done.get(id(r),r.wait)/1e3 for r in s]
    mins=collections.Counter(); 
    for t,r in ob:
        cores=r.cpu/max(.001,r.wall/1e3); a=t
        while a<t+r.wall:
            m=a//60000; e=min((m+1)*60000,t+r.wall); mins[m]+=cores*(e-a)/1e3; a=e
    ms=[mins.get(m,0) for m in range(lo//60000,hi//60000)]
    o=[(t,r) for t,r in ob if lo<=t<hi]; L=[r.wall/1e3 for _,r in o]
    print(f"{name:52s} over={len(o):5d}({len(o)/len(s):.0%}) wait_mean={sum(nw)/len(nw):6.0f} p50={sorted(nw)[len(nw)//2]:5.0f} p80={sorted(nw)[int(.8*len(nw))]:5.0f} p90={sorted(nw)[int(.9*len(nw))]:5.0f} | saved_h={(base-sum(nw))/3600:6.0f} ({1-sum(nw)/base:.0%}) | add core-s/min mean={sum(ms)/len(ms):5.1f} p95={sorted(ms)[int(.95*len(ms))]:5.0f} max={max(ms):4.0f} | ran>60s={sum(x>60 for x in L)} beyond60_slot_h={sum(max(0,x-60) for x in L)/3600:.1f} freed_slot_h={sum(L)/3600:.0f}")
hrw=collections.Counter()
for r in A:
    if r.en>T0 and 'ram' not in r.reason: hrw[r.enq//3600000]+=r.wait
top=[h for h,_ in hrw.most_common(6)]; W=[('7 days',T0,T1)]+[(time.strftime('%m-%d %H:00',time.localtime(h*3600)),h*3600000,(h+1)*3600000) for h in top]
sims={}
for en,e in EL.items():
    for lab,kw in (('N=2',dict(N=2)),('N=4',dict(N=4)),('N=8',dict(N=8)),('X=1 core',dict(X=1.0)),('X=2 cores',dict(X=2.0)),('X=4 cores',dict(X=4.0)),('N=4 leaves count at 60s',dict(N=4,age=60))):
        if lab.startswith('X') and en!=P or 'leaves' in lab and en not in (P,'any small job'): continue
        sims[en+' '+lab]=sim(e,**kw)
for nm,lo,hi in W:
    s=[r for r in A if lo<=r.enq<hi]; base=sum(r.wait/1e3 for r in s); w=sorted(r.wait/1e3 for r in s)
    print(f"\n== {nm}: small one-slot jobs {len(s)}, recorded wait mean={base/len(s):.0f} p50={w[len(w)//2]:.0f} p80={w[int(.8*len(w))]:.0f} p90={w[int(.9*len(w))]:.0f} total_h={base/3600:.0f}")
    for k,(d,o) in sims.items():
        if nm=='7 days' or k.startswith(P) or k.startswith('any'): report(k,d,o,lo,hi,base)
