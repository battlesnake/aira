from lib import *
import time
ob=c.execute("select decided_at_ms,decision,reason,booked_bytes,booked_cpu,slice_limit_bytes,slice_anon_bytes,mem_available_bytes,all_booked_bytes,all_booked_cpu,is_worker from confine_admit_observations where decided_at_ms between ? and ? order by 1",(T0,T1)).fetchall()
ot=[o[0] for o in ob]; print('slice limit GB',pct([o[5]/G for o in ob if o[5]]))
def lim(t):
    i=bisect.bisect(ot,t)-1
    for j in range(i,max(-1,i-50),-1):
        if ob[j][5]: return ob[j][5]
ms=c.execute("select at_ms,mem_available_bytes,slice_anon_bytes,booked_bytes,cpu_booked,cpu_total,queued,leases from confine_memory_samples where at_ms between ? and ? order by 1",(T0,T1)).fetchall()
hr=collections.defaultdict(collections.Counter); C=collections.Counter(); over=collections.Counter()
for t,av,an,bk,cb,ct,q,l in ms:
    h=time.localtime(t/1e3).tm_hour; L=lim(t); room=(L-bk)/G if L else None
    for d in (C,hr[h]):
        d['n']+=1; d['queued']+=q>0; d['full']+=cb>=ct; d['full&q']+=(cb>=ct and q>0)
        if room is not None and q>0 and cb>=ct: d['full&q&room1']+=room>=1; d['full&q&room4']+=room>=4; d['full&q&room8']+=room>=8
        d['q_noncpu']+=(q>0 and cb<ct); d['qsum']+=q; d['anonroom']+=bool(q>0 and cb>=ct and an is not None and L and (L-an)/G>=8)
    over[max(0,cb-ct)]+=1
print('samples',len(ms),dict(C)); print('share of queued minutes with slots full',round(C['full&q']/C['queued'],3),' of those with >=1G/4G/8G unbooked:',[round(C[k]/C['full&q'],3) for k in ('full&q&room1','full&q&room4','full&q&room8')])
print('slots over the ceiling',sorted(over.items())[:8])
for h in range(24):
    d=hr[h]; print(f"{h:02d} n={d['n']} queued={d['queued']/max(1,d['n']):.2f} full&queued={d['full&q']/max(1,d['n']):.2f} ..and>=4G={d['full&q&room4']/max(1,d['n']):.2f} meanqueue={d['qsum']/max(1,d['n']):.0f}")
Q=[o for o in ob if o[1]=='queued']; print('head observations by reason, non-worker',collections.Counter(o[2] for o in Q if not o[10]).most_common(8))
D=collections.defaultdict(collections.Counter)
for t,av,an,bk,cb,ct,q,l in ms: d=D[time.strftime('%m-%d',time.localtime(t/1e3))]; d['n']+=1; d['fq']+=(cb>=ct and q>0); d['q']+=q
for k in sorted(D): print(k,f"full&queued {D[k]['fq']/D[k]['n']:.2f} mean queue {D[k]['q']/D[k]['n']:.0f} n={D[k]['n']}")
