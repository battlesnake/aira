# slots held (booked) against cores used, from the 30 s cpu-weight observer passes
from lib import *
import csv,time
rs=runs(); ncpu={r.scope:r.ncpu for r in rs}
book={r.scope:r.book for r in rs}
rz=collections.defaultdict(list)
for x in csv.DictReader(open(D+'cpuresize.csv')): rz[x['scope']].append((float(x['t']),int(x['new'])))
def slots(sc,t,worker):
    n=1 if worker else ncpu.get(sc,1)
    for tt,new in rz.get(sc,()):
        if tt<=t: n=new
    return n
P=[];cur=[];last=None
unk=set()
for x in csv.DictReader(open(D+'samples.csv')):
    t=float(x['t'])
    if last and t-last>5: P.append(cur); cur=[]
    last=t; cur.append((t,x['scope'],x['worker']=='true' or x['worker']=='1',x['use'],x['wait'],x['weight'],x['service']))
P.append(cur); print('passes',len(P),'from',time.strftime('%F %T',time.localtime(P[0][0][0])),'to',time.strftime('%F %T',time.localtime(P[-1][0][0])))
hr=collections.defaultdict(lambda:collections.defaultdict(float)); tot=collections.defaultdict(float); per=[]; perjobidle=[]; sm=collections.defaultdict(float)
allscopes=set()
for p in P:
    a=collections.defaultdict(float)
    for t,sc,wk,u,w,wt,svc in p:
        allscopes.add((sc,wk))
        n=slots(sc,t,wk); a['slots']+=n; a['scopes']+=1; a['w_slots']+=n*wk
        if u=='unevaluated': a['uneval_slots']+=n; continue
        u=float(u); w=0 if w=='unevaluated' else float(w); a['use']+=u; a['ev']+=n
        if n: a['use_held']+=u; a['demand']+=u+w
        if n and u<.2: a['lt02']+=n; a['lt02_w']+=n*wk
        if n and u<.05: a['lt005']+=n
        if n and u<.2 and w<.2: a['quiet']+=n
        if n and u<.2 and w>=.2: a['starved']+=n
        if n==0: a['zero']+=1; a['use_zero']+=u
        if n: sm['small' if not wk and book.get(sc,2*G)<=G else 'worker' if wk else 'large/unmatched']+=n
    h=time.localtime(p[0][0]).tm_hour; per.append(a)
    for k,v in a.items(): hr[h][k]+=v; tot[k]+=v
    hr[h]['n']+=1; tot['n']+=1
n=tot['n']; print('mean per pass:',{k:round(v/n,2) for k,v in tot.items()}); print('slot share by kind',{k:round(v/n,2) for k,v in sm.items()})
print('non-worker scopes',sum(1 for s,w in allscopes if not w),'matched to a finished run',sum(1 for s,w in allscopes if not w and s in ncpu))
for k in ('slots','lt02','lt005','quiet','starved','use'): print(k,pct([a[k] for a in per]))
F=[a for a in per if a['slots']>=30]; print('passes with >=30 slots held',len(F),'cores used',pct([a['use'] for a in F]),'lt02',pct([a['lt02'] for a in F]),'quiet',pct([a['quiet'] for a in F]))
print('hour passes slots use lt0.2 lt0.05 quiet(use<.2,wait<.2) starved(use<.2,wait>=.2) workers')
for h in range(24):
    a=hr[h]; m=max(1,a['n']); print(f"{h:02d} {int(a['n']):5d} "+' '.join(f"{a[k]/m:6.1f}" for k in ('slots','use','lt02','lt005','quiet','starved','w_slots')))
