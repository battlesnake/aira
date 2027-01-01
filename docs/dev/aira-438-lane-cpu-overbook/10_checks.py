import io,contextlib
from lib import *
src=open(os.path.join(os.path.dirname(os.path.abspath(__file__)),'09_replay.py')).read().split('hrw=collections')[0]; exec(src)
d=[abs(r.st-r.enq-r.wait) for r in A if r.wait>=1000]; print('|start-enqueue-wait| ms',pct(d))
# who holds the wait hours
I=[r for r in A if r.en>T0]; tot=sum(r.wait for r in I); X=collections.Counter(); N_=collections.Counter()
for r in I:
    k=('own runs short' if info[id(r)]['p80'] else 'command key short, no own runs' if info[id(r)]['fam80'] else 'no history' if info[id(r)]['fam'] else 'history long','ran<=60s' if r.wall<=60000 else 'ran>60s'); X[k]+=r.wait; N_[k]+=1
for k in X: print(k,'jobs',N_[k],'wait_h',round(X[k]/3.6e6),f'{X[k]/tot:.0%}')
E_=[r for r in I if info[id(r)]['p80']]; print('own runs short: command line longer than the 240 characters kept, so runs of others may count as its own',round(sum(r.trunc for r in E_)/len(E_),3))
for name,k in (('every earlier run','p80'),('recorded runs only','rec80')):
    s=[r for r in I if info[id(r)][k]]; l=[r for r in s if r.wall>60000]; print('short by',name,': jobs',len(s),'ran past 60 s',len(l),f'{len(l)/len(s):.1%}','of those left no recorded time',sum(not recorded(r) for r in l))
def elig_wait(done,e): 
    s=[r for r in A if T0<=r.enq<T1 and e(r) and r.wait>=1000 and 'ram' not in r.reason and 'exclusive' not in r.reason]
    return pct([r.wait/1e3 for r in s],(50,80,90,95,99)),pct([done.get(id(r),r.wait)/1e3 for r in s],(50,80,90,95,99))
for n in (2,4,8):
    done,ob=sim(EL[P],N=n); a,b=elig_wait(done,EL[P]); print('eligible waiters N',n,'before',a,'after',b)
# overbook occupancy
for n in (2,4,8):
    done,ob=sim(EL[P],N=n); o=[(t,r) for t,r in ob if t>=T0]; occ=sum(r.wall for _,r in o)/(T1-T0); lg=sum(max(0,r.wall-60000) for _,r in o)/max(1,sum(r.wall for _,r in o))
    print('N',n,'mean occupancy',round(occ,2),'share of pool time held by runs past 60 s',round(lg,2),'cpu-s total',round(sum(r.cpu for _,r in o)))
# slowdown sensitivity: overbooked runs take 1.5x / 2x as long
for f in (1.5,2,3):
    for r in A: r.wall=int(r.wall*f)
    for n in (2,4,8):
        done,ob=sim(EL[P],N=n); s=[r for r in A if T0<=r.enq<T1]; base=sum(r.wait for r in s); print('stretch',f,'N',n,'saved',round(1-sum(done.get(id(r),r.wait) for r in s)/base,3),'overbooked',sum(1 for t,_ in ob if t>=T0))
    for r in A: r.wall=int(r.wall/f)
