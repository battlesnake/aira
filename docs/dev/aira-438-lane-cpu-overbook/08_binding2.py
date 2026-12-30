from lib import *
# per minute with a queue: what refused the head (daemon's own verdict), + measured anon room
ob=c.execute("select decided_at_ms,reason,is_worker from confine_admit_observations where decision='queued' and decided_at_ms between ? and ? order by 1",(T0,T1)).fetchall(); ot=[o[0] for o in ob]
ms=c.execute("select at_ms,slice_anon_bytes,mem_available_bytes,cpu_booked,cpu_total,queued from confine_memory_samples where at_ms between ? and ?",(T0,T1)).fetchall()
C=collections.Counter(); room=[];av=[]
for t,an,a,cb,ct,q in ms:
    if not q: C['no queue']+=1; continue
    i=bisect.bisect_right(ot,t)-1
    r=ob[i][1] if i>=0 and t-ot[i]<=60000 else 'no head record in 60 s'
    C[r]+=1
    if r=='cpu': room.append((50*G-an)/G if an else None); av.append(a/G if a else None)
n=sum(C.values()); print('minutes',n,[(k,v,round(v/n,3)) for k,v in C.most_common()])
print('cpu-only minutes: slice limit minus measured anon, GiB',pct([x for x in room if x is not None])); print('  MemAvailable GiB',pct([x for x in av if x is not None]))
rs=runs(); S=[r for r in rs if r.en>T0 and r.book<=G and r.wait>=15000]
t=sum(r.wait for r in S); print('small-job wait hours (waits>=15 s)',round(t/3.6e6),{k:round(sum(r.wait for r in S if r.reason==k)/t,3) for k in {r.reason for r in S}})
