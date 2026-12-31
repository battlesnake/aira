from lib import *
rs=runs(); S=[r for r in rs if r.en>T0 and r.book<=G]
print('small waits overall s',pct([r.wait/1e3 for r in S]))
for k,n in collections.Counter(r.reason or 'none recorded' for r in S).most_common():
    L=[r.wait/1e3 for r in S if (r.reason or 'none recorded')==k]; print(f'{k:28s} share={n/len(S):.1%} sum_h={sum(L)/3600:.0f} {pct(L)}')
print('wait > own wall:',round(sum(r.wait>r.wall for r in S)/len(S),3),' wait>10x wall:',round(sum(r.wait>10*r.wall for r in S)/len(S),3))
HE,HK=Hist(rs,'ex'),Hist(rs,'key')
def cls(r):
    b=[x for x in (HE.before(r.ex,r.enq) or HK.before(r.key,r.enq)) if not x.oom]
    return 'provisional' if not b else 'proven' if p80([x.wall for x in b])<=60000 else 'none'
D=collections.defaultdict(list)
for r in S: D[cls(r)].append(r)
own=lambda r:[x.wall for x in HE.before(r.ex,r.enq) if not x.oom]
D['proven by its own runs (may overbook)']=[r for r in S if (w:=own(r)) and p80(w)<=60000]
for k,L in D.items(): print('lane class',k,'waited s',pct([r.wait/1e3 for r in L]),'| wall s',pct([r.wall/1e3 for r in L]))
print('by day median/p90 wait'); 
import time
D=collections.defaultdict(list)
for r in S: D[time.strftime('%m-%d',time.localtime(r.enq/1e3))].append(r.wait/1e3)
for d in sorted(D): print(d,pct(D[d]))
