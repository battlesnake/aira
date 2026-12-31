# The replay of 09 with the one lane rule it leaves out: no lane grant while the reference waiter is over 10 minutes old
# and RAM-blocked, approximated from the recorded head observations. Also average cores per eligible run.
import os
from lib import *
src=open(os.path.join(os.path.dirname(os.path.abspath(__file__)),'09_replay.py')).read().split('hrw=collections')[0]; exec(src)
P="proven (P80 wall<=60s, today's lane test)"
E=EL[P]
el=[r for r in A if r.en>T0 and E(r)]
co=[r.cpu/(r.wall/1e3) for r in el if r.wall>=1000]
print('eligible 1-slot avg cores',pct(co),' >1.5:',sum(x>1.5 for x in co),' >2:',sum(x>2 for x in co))
mis=[r for r in el if r.wall>60000]; print('misclassified avg cores',pct([r.cpu/(r.wall/1e3) for r in mis]))
ob0=c.execute("select decided_at_ms,reason,is_worker,waited_ms from confine_admit_observations where decision='queued' and decided_at_ms between ? and ? order by 1",(T0-86400000,T1)).fetchall(); ot=[o[0] for o in ob0]
def shut(t):
    i=bisect.bisect_right(ot,t)-1
    if i<0 or t-ot[i]>90000: return False
    o=ob0[i]; return (not o[2]) and 'ram' in o[1] and o[3]+t-o[0]>600000
ms=[t for t, in c.execute("select at_ms from confine_memory_samples where at_ms between ? and ?",(T0,T1))]
print('minutes',len(ms),'lane shut by an aged RAM-blocked head',round(sum(map(shut,ms))/len(ms),3))
def gated(N):
    ev=[(r.enq,1,i) for i,r in enumerate(A) if r.wait>=1000 and 'ram' not in r.reason and 'exclusive' not in r.reason and E(r)]
    ev+=[(t,2,0) for t in range(T0-86400000,T1,15000)]
    heapq.heapify(ev); q=[]; run=set(); done={}; ob=[]
    while ev:
        t=ev[0][0]
        while ev and ev[0][0]==t:
            _,k,i=heapq.heappop(ev)
            if k==1: q.append(i)
            elif k==0: run.discard(i)
        q=[i for i in q if A[i].st>t]
        if not q or shut(t): continue
        keep=[]
        for i in q:
            r=A[i]
            if len(run)<N: run.add(i); done[id(r)]=t-r.enq; ob.append((t,r)); heapq.heappush(ev,(t+r.wall+1,0,i))
            else: keep.append(i)
        q=keep
    return done,ob
s=[r for r in A if T0<=r.enq<T1]; base=sum(r.wait for r in s)
w=[r for r in s if E(r) and r.wait>=1000 and 'ram' not in r.reason and 'exclusive' not in r.reason]
for N in (2,4,8):
    d0,o0=sim(E,N=N); d1,o1=gated(N)
    for n,d,o in (('spec replay',d0,o0),('with the aged-head lane shutdown',d1,o1)):
        print(N,n,'saved',round(1-sum(d.get(id(r),r.wait) for r in s)/base,3),'overbooked',sum(t>=T0 for t,_ in o),'eligible waits s',pct([d.get(id(r),r.wait)/1e3 for r in w],(50,80,90,95,99)))
    print('  grants the spec replay makes while shut',round(sum(shut(t) for t,_ in o0 if t>=T0)/max(1,sum(t>=T0 for t,_ in o0)),3))
